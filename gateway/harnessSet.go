package gateway

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/michaelquigley/df/dl"
	"github.com/openziti/llm-gateway/harness"
	"github.com/openziti/llm-gateway/providers"
)

const (
	harnessPollEvery   = 3 * time.Second // each under the client's five-second timeout
	harnessReportEvery = time.Second
	harnessZrokBaseURL = "http://harness" // nominal: the zrok transport dials the share whatever the url
)

// the states the hub adds to the ones a harness reports.
const (
	engineReady        = "ready"
	engineLoading      = "loading"
	engineUnresponsive = "unresponsive"
	engineDraining     = "draining"
	engineUnknown      = "unknown"
)

// harnessSet is the hub's view of its inference hosts. it polls each host's
// harness, keeps the last answer, and from that takes endpoints in and out of
// rotation and reports engines idle to a pending claim. it holds no claim state
// of its own: everything is worked out again from each answer. the one thing it
// keeps is a plain stop waiting for its engine to drain, which is lost when the
// hub restarts. nothing on the inference path waits on it.
type harnessSet struct {
	catalog *providers.Catalog // nil without a local provider, and then nothing is linked
	hosts   []*harnessHost     // config order
	now     func() time.Time
	sample  func(at time.Time, name string, gpu harness.GPU)
	cancel  context.CancelFunc
	running sync.WaitGroup
}

// harnessHost is one harness and the endpoints linked to its engines.
type harnessHost struct {
	name   string
	client *harness.Client
	links  []engineLink // endpoint config order

	// one poll at a time, so that an older answer is never kept over a newer.
	// taken before mu, and held while the harness answers.
	polling sync.Mutex

	mu       sync.Mutex
	state    *harness.State // the last answer, never changed once kept; nil before one
	askedAt  time.Time      // when the poll that brought it was sent
	polledAt time.Time      // when it arrived
	down     bool           // the last poll failed
	missing  map[string]bool
	reported map[idleKey]time.Time  // when each idle report was last answered
	stops    map[string]*engineStop // plain stops under way, by engine
}

// engineStop is a plain stop: the hub drains the engine and then asks the
// harness to stop it.
type engineStop struct {
	action   harness.EngineAction
	until    time.Time   // when the host's grace ends
	asked    bool        // the harness has been asked
	finished func(error) // told what came of it
}

type engineLink struct{ engine, endpoint string }

// idleKey is one engine's idleness under one claim.
type idleKey struct {
	gpu    int
	since  time.Time
	engine string
}

// initHarnesses builds a client for each declared harness and starts polling.
func (g *Gateway) initHarnesses() error {
	if len(g.cfg.Harnesses) == 0 {
		return nil
	}
	set := &harnessSet{catalog: g.catalog, now: g.clock, sample: g.window.recordGPU}
	for i, cfg := range g.cfg.Harnesses {
		baseURL := cfg.BaseURL
		var client *http.Client
		if cfg.ZrokShareToken != "" {
			access, err := g.newAccess(cfg.Name, cfg.ZrokShareToken)
			if err != nil {
				return fmt.Errorf("failed to create zrok access for harness '%s': %w", cfg.Name, err)
			}
			g.accesses = append(g.accesses, access)
			baseURL, client = harnessZrokBaseURL, access.HTTPClient()
			dl.Infof("initialized harness '%s' via zrok", cfg.Name)
		} else {
			var err error
			if client, err = trustingClient(fmt.Sprintf("harnesses[%d].ca_cert", i), cfg.CACert); err != nil {
				return err
			}
			dl.Infof("initialized harness '%s' at '%s'", cfg.Name, cfg.BaseURL)
		}
		set.add(cfg.Name, harness.NewClient(baseURL, cfg.Token, client), g.cfg.engineLinks(cfg.Name))
	}
	set.start()
	g.harnesses = set
	return nil
}

// engineLinks returns the endpoints linked to one harness's engines.
func (c *Config) engineLinks(harnessName string) []engineLink {
	var links []engineLink
	if c.Providers != nil && c.Providers.Local != nil {
		for _, ep := range c.Providers.Local.Endpoints {
			if ep.Harness == harnessName {
				links = append(links, engineLink{engine: ep.Engine, endpoint: ep.Name})
			}
		}
	}
	return links
}

func (s *harnessSet) add(name string, client *harness.Client, links []engineLink) *harnessHost {
	h := &harnessHost{name: name, client: client, links: links,
		missing: make(map[string]bool), reported: make(map[idleKey]time.Time), stops: make(map[string]*engineStop)}
	s.hosts = append(s.hosts, h)
	return h
}

// start gives each host its own two loops, so one that hangs holds up only
// itself.
func (s *harnessSet) start() {
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	every := func(interval time.Duration, do func(context.Context, *harnessHost), h *harnessHost) {
		s.running.Go(func() {
			tick := time.NewTicker(interval)
			defer tick.Stop()
			for {
				do(ctx, h)
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
				}
			}
		})
	}
	for _, h := range s.hosts {
		every(harnessPollEvery, s.poll, h)
		every(harnessReportEvery, s.coordinate, h)
	}
}

// coordinate does what waits on an engine's requests finishing.
func (s *harnessSet) coordinate(ctx context.Context, h *harnessHost) {
	s.endDrains(ctx, h)
	s.reportIdle(ctx, h)
}

// close stops both loops of every host, and forgets any stop under way. it is
// safe on a nil set.
func (s *harnessSet) close() {
	if s == nil || s.cancel == nil {
		return
	}
	s.cancel()
	s.running.Wait()
}

// poll asks a harness for its state once and acts on the answer, or on there
// being none.
func (s *harnessSet) poll(ctx context.Context, h *harnessHost) {
	h.polling.Lock()
	defer h.polling.Unlock()
	asked := s.now()
	state, err := h.client.State(ctx)
	if ctx.Err() != nil {
		return // the hub is closing
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if err != nil {
		if !h.down {
			dl.Warnf("harness '%s' is unreachable: %v", h.name, err)
		}
		h.down = true
		// with no harness to ask, an endpoint is judged by its own health alone.
		for _, link := range h.links {
			s.catalog.SetOut(link.endpoint, nil)
		}
		return
	}
	if h.down {
		dl.Infof("harness '%s' is reachable again", h.name)
	}
	h.down, h.state, h.askedAt, h.polledAt = false, state, asked, s.now()
	for _, gpu := range state.GPUs {
		s.sample(h.polledAt, fmt.Sprintf("%s/%d", h.name, gpu.Index), gpu)
	}
	s.applyLinks(h)
}

// applyLinks settles every linked endpoint against the state just read. the
// caller holds h.mu.
func (s *harnessSet) applyLinks(h *harnessHost) {
	if len(h.links) == 0 {
		return
	}
	for _, link := range h.links {
		engine := findEngine(h.state, link.engine)
		if engine == nil {
			if !h.missing[link.engine] {
				dl.Warnf("harness '%s' does not declare engine '%s', which endpoint '%s' names", h.name, link.engine, link.endpoint)
			}
			h.missing[link.engine] = true
			s.catalog.SetOut(link.endpoint, nil)
			continue
		}
		delete(h.missing, link.engine)
		// before the endpoint can go back in, so that health from an engine's
		// last run never routes a request to this one.
		if engine.State == harness.Running && engine.Since != nil {
			s.catalog.EngineStarted(link.endpoint, *engine.Since)
		}
		s.catalog.SetOut(link.endpoint, engineOut(h.state, engine, h.stops[engine.Name] != nil))
	}
	endpoints := s.endpoints()
	for _, link := range h.links {
		if engine := findEngine(h.state, link.engine); engine != nil && endpointState(h.state, engine, h.stops[engine.Name] != nil, endpoints[link.endpoint]) == engineLoading {
			s.catalog.ProbeNow(link.endpoint)
		}
	}
}

func (s *harnessSet) endpoints() map[string]providers.EndpointState {
	byName := make(map[string]providers.EndpointState)
	if s.catalog != nil {
		for _, ep := range s.catalog.Endpoints() {
			byName[ep.Name] = ep
		}
	}
	return byName
}

// reportIdle tells a harness which engines a pending claim is waiting on have
// nothing in flight, so it can stop them ahead of the grace. an engine with no
// endpoint is never reported, since the hub cannot see who is using it. each is
// reported once, and again only if a later poll finds it still running under a
// claim still pending.
func (s *harnessSet) reportIdle(ctx context.Context, h *harnessHost) {
	for _, key := range s.idleEngines(h) {
		err := h.client.Idle(ctx, key.gpu, &harness.IdleReport{
			EngineAction: harness.EngineAction{By: "llm-gateway", Why: "no requests in flight"},
			Engines:      []string{key.engine},
		})
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			dl.Warnf("harness '%s': reporting engine '%s' idle: %v", h.name, key.engine, err)
		} else {
			dl.Infof("harness '%s': reported engine '%s' idle for the claim on gpu %d", h.name, key.engine, key.gpu)
		}
		h.mu.Lock()
		h.reported[key] = s.now()
		h.mu.Unlock()
	}
}

// stopEngine begins a plain stop: the engine's endpoints go out of rotation now,
// and the harness is asked to stop it once they have nothing in flight, or once
// the host's grace has passed. finished is told what came of that.
func (s *harnessSet) stopEngine(h *harnessHost, engine string, action harness.EngineAction, finished func(error)) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.checkEngine(engine); err != nil {
		return err
	}
	grace := time.Duration(h.state.GraceS * float64(time.Second))
	h.stops[engine] = &engineStop{action: action, until: s.now().Add(grace), finished: finished}
	s.applyLinks(h)
	return nil
}

// endDrains asks the harness to stop each engine whose drain is over. each is
// asked for on its own, since a stop answers only once systemd has.
func (s *harnessSet) endDrains(ctx context.Context, h *harnessHost) {
	for engine, stop := range s.drained(h) {
		s.running.Go(func() {
			err := h.client.Stop(ctx, engine, &stop.action)
			// the endpoints stay out until a poll has shown how the engine was left.
			s.poll(ctx, h)
			h.mu.Lock()
			delete(h.stops, engine)
			if !h.down {
				s.applyLinks(h)
			}
			h.mu.Unlock()
			stop.finished(h.verbError(err))
		})
	}
}

// drained returns the stops due now, and marks them asked. an engine with no
// endpoint has nothing the hub can wait for. while the harness cannot be reached
// the endpoints are back in rotation, so only the grace ends a drain.
func (s *harnessSet) drained(h *harnessHost) map[string]*engineStop {
	h.mu.Lock()
	defer h.mu.Unlock()
	due := make(map[string]*engineStop)
	for engine, stop := range h.stops {
		if !stop.asked && (!h.down && !s.busy(h.endpointsOf(engine)) || !s.now().Before(stop.until)) {
			stop.asked = true
			due[engine] = stop
		}
	}
	return due
}

// busy reports whether any of the endpoints has a request in flight.
func (s *harnessSet) busy(endpoints []string) bool {
	return slices.ContainsFunc(endpoints, func(name string) bool { return s.catalog.InFlight(name) > 0 })
}

// idleEngines returns the reports due to a harness now.
func (s *harnessSet) idleEngines(h *harnessHost) []idleKey {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.state == nil || h.down {
		return nil
	}
	var due []idleKey
	pending := make(map[idleKey]bool)
	for _, claim := range h.state.Claims {
		if claim.State != harness.ClaimPending {
			continue
		}
		for _, engine := range h.state.Engines {
			endpoints := h.endpointsOf(engine.Name)
			if engine.State != harness.Running || !slices.Contains(engine.GPUs, claim.GPU) || len(endpoints) == 0 {
				continue
			}
			if h.stops[engine.Name] != nil {
				continue // its own stop is under way
			}
			key := idleKey{gpu: claim.GPU, since: claim.Since, engine: engine.Name}
			pending[key] = true
			// the poll that showed this claim also took these endpoints out of
			// rotation, so a count that reaches zero stays there.
			if at, sent := h.reported[key]; !s.busy(endpoints) && (!sent || h.askedAt.After(at)) {
				due = append(due, key)
			}
		}
	}
	for key := range h.reported {
		if !pending[key] {
			delete(h.reported, key)
		}
	}
	return due
}

func (h *harnessHost) endpointsOf(engine string) []string {
	var names []string
	for _, link := range h.links {
		if link.engine == engine {
			names = append(names, link.endpoint)
		}
	}
	return names
}

func findEngine(state *harness.State, name string) *harness.Engine {
	for i := range state.Engines {
		if state.Engines[i].Name == name {
			return &state.Engines[i]
		}
	}
	return nil
}

// engineOut says whether an engine's endpoints are out of rotation, and why.
// stopping means that a plain stop of it is under way. a held claim on a GPU it
// occupies overrides the engine's own state: the engine may be running, started
// by hand or refusing to stop, and is still sent nothing.
func engineOut(state *harness.State, engine *harness.Engine, stopping bool) *providers.Out {
	var claimed, pending *harness.Claim
	for i := range state.Claims {
		claim := &state.Claims[i]
		if !slices.Contains(engine.GPUs, claim.GPU) {
			continue
		}
		if claim.State == harness.ClaimHeld || engine.State == harness.Claimed {
			if claimed == nil || claim.Since.Before(claimed.Since) {
				claimed = claim
			}
		} else {
			pending = claim
		}
	}
	switch {
	case claimed != nil:
		return &providers.Out{Reason: providers.OutClaimed, Since: claimed.Since}
	case engine.State == harness.Failed:
		return &providers.Out{Reason: providers.OutFailed}
	case engine.State != harness.Running:
		return &providers.Out{Reason: providers.OutStopped}
	case pending != nil || stopping:
		return &providers.Out{Reason: providers.OutDraining}
	}
	return nil
}

// endpointState joins an engine's state on its host with the hub's view of one
// endpoint it stands behind.
func endpointState(state *harness.State, engine *harness.Engine, stopping bool, ep providers.EndpointState) string {
	switch {
	case engine.State != harness.Running:
		return string(engine.State)
	case engineOut(state, engine, stopping) != nil:
		return engineDraining
	case ep.Healthy:
		return engineReady
	case ep.HealthyAt.IsZero() || engine.Since != nil && ep.HealthyAt.Before(*engine.Since):
		return engineLoading
	default:
		return engineUnresponsive
	}
}

// engineState is an engine's joined state. one with no endpoint is whatever its
// runner says. one with several is ready when they all are, and otherwise takes
// the state of the first that is not.
func engineState(state *harness.State, engine *harness.Engine, stopping bool, endpoints []providers.EndpointState) string {
	joined := string(engine.State)
	for _, ep := range endpoints {
		if joined = endpointState(state, engine, stopping, ep); joined != engineReady {
			break
		}
	}
	return joined
}

// hostView is one host as it stands, for the snapshot.
type hostView struct {
	name     string
	links    []engineLink
	state    *harness.State  // nil when the harness has never answered
	stopping map[string]bool // engines with a plain stop under way
	polledAt time.Time       // zero then
	down     bool            // it did not answer last time, or has not been asked yet
}

// read returns every host's view, in config order. it is safe on a nil set.
func (s *harnessSet) read() []hostView {
	if s == nil {
		return nil
	}
	views := make([]hostView, 0, len(s.hosts))
	for _, h := range s.hosts {
		h.mu.Lock()
		stopping := make(map[string]bool, len(h.stops))
		for engine := range h.stops {
			stopping[engine] = true
		}
		views = append(views, hostView{name: h.name, links: h.links, state: h.state, stopping: stopping, polledAt: h.polledAt, down: h.down || h.state == nil})
		h.mu.Unlock()
	}
	return views
}
