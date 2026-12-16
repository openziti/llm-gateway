package providers

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/michaelquigley/df/dl"
)

// EndpointOption configures one local endpoint of the catalog.
type EndpointOption struct {
	Name       string
	BaseURL    string
	HTTPClient *http.Client // nil for default
	Weight     int          // rotation weight inside each pool (default: 1)
	Models     []string     // nil: discovered; non-nil: declared
}

// Catalog is the hub's record of which local endpoint serves which model id,
// and the only way a request reaches a local endpoint. the endpoints serving a
// model form that model's pool.
type Catalog struct {
	endpoints    []*endpoint // config order
	index        atomic.Pointer[catalogIndex]
	interval     time.Duration
	timeout      time.Duration
	onTransition func(endpoint string, healthy bool, at time.Time) // nil for none

	lastCheckAt time.Time // when the last probe pass ran (detects VM sleep)
	ctx         context.Context
	cancel      context.CancelFunc
	background  sync.WaitGroup // the probe loop, and every ProbeNow under way
	rebuild     sync.Mutex     // probes finish side by side; the last index built is the newest
}

// catalogIndex is immutable and swapped whole.
type catalogIndex struct {
	pools  map[string]*pool // by exact model id
	models []Model          // listing order: endpoint config order, first occurrence wins
}

// NewCatalog builds the catalog, runs the first probe of every endpoint
// concurrently, and returns once all have answered or timed out, so the
// catalog is filled before any listener opens. later probe passes run in the
// background every interval. onTransition, when not nil, is called whenever an
// endpoint's health flips, from the probe loop and the request path alike; it
// is set before the first probe, so an endpoint found down at boot is reported.
func NewCatalog(opts []EndpointOption, interval, timeout time.Duration, onTransition func(endpoint string, healthy bool, at time.Time)) *Catalog {
	c := newCatalog(opts, interval, timeout)
	c.onTransition = onTransition
	c.bootPass()
	c.start()
	return c
}

func newCatalog(opts []EndpointOption, interval, timeout time.Duration) *Catalog {
	ctx, cancel := context.WithCancel(context.Background())
	c := &Catalog{
		interval: interval,
		timeout:  timeout,
		ctx:      ctx,
		cancel:   cancel,
	}
	for _, opt := range opts {
		var l *Local
		if opt.HTTPClient != nil {
			l = NewLocalWithClient(opt.BaseURL, opt.HTTPClient)
		} else {
			l = NewLocal(opt.BaseURL)
		}
		weight := opt.Weight
		if weight <= 0 {
			weight = 1
		}
		c.endpoints = append(c.endpoints, &endpoint{
			name:     opt.Name,
			local:    l,
			weight:   weight,
			declared: opt.Models,
			healthy:  true,
		})
	}
	c.rebuildIndex()
	return c
}

// rebuildIndex derives the pools and the listing from every endpoint's
// current models.
func (c *Catalog) rebuildIndex() {
	c.rebuild.Lock()
	defer c.rebuild.Unlock()
	idx := &catalogIndex{pools: make(map[string]*pool)}
	members := make(map[string][]*endpoint)
	var order []string
	for _, ep := range c.endpoints {
		for _, m := range ep.models() {
			if _, seen := members[m.ID]; !seen {
				order = append(order, m.ID)
				idx.models = append(idx.models, m)
			}
			members[m.ID] = append(members[m.ID], ep)
		}
	}
	for _, id := range order {
		idx.pools[id] = newPool(c, id, members[id])
	}
	c.index.Store(idx)
}

// pool returns the pool serving model, or nil when the catalog does not hold
// it. ids match exactly.
func (c *Catalog) pool(model string) *pool {
	return c.index.Load().pools[model]
}

// Holds reports whether the catalog holds model.
func (c *Catalog) Holds(model string) bool {
	return c.pool(model) != nil
}

// Models returns every model the catalog holds, servable or not.
func (c *Catalog) Models() []Model {
	models := c.index.Load().models
	out := make([]Model, len(models))
	copy(out, models)
	return out
}

// EndpointState is one endpoint as it stands: its health, its last probe, what
// it serves and where that came from, and any declaration mismatch.
type EndpointState struct {
	Name      string
	Healthy   bool
	ProbedAt  time.Time // zero before the first probe
	HealthyAt time.Time // the last successful probe; zero before one
	ProbeTook time.Duration
	Declared  bool     // models come from a declaration, not the listing
	Models    []string // the declaration, or the last listing
	Mismatch  *Mismatch
}

// Endpoints returns every endpoint's current state, in config order.
func (c *Catalog) Endpoints() []EndpointState {
	states := make([]EndpointState, 0, len(c.endpoints))
	for _, ep := range c.endpoints {
		models := slices.Clone(ep.modelIDs())
		ep.mu.RLock()
		state := EndpointState{
			Name:      ep.name,
			Healthy:   ep.healthy,
			ProbedAt:  ep.probedAt,
			HealthyAt: ep.healthyAt,
			ProbeTook: ep.probeTook,
			Declared:  ep.declared != nil,
			Models:    models,
			Mismatch:  ep.mismatch,
		}
		ep.mu.RUnlock()
		states = append(states, state)
	}
	return states
}

// PoolState is one model the catalog holds: the endpoints serving it, in
// config order, and whether any of them is healthy and in rotation.
type PoolState struct {
	Model    string
	Members  []string
	Servable bool
}

// Pools returns every model the catalog holds, servable or not, in listing
// order.
func (c *Catalog) Pools() []PoolState {
	idx := c.index.Load()
	states := make([]PoolState, 0, len(idx.models))
	for _, m := range idx.models {
		p := idx.pools[m.ID]
		members := make([]string, 0, len(p.members))
		for _, ep := range p.members {
			members = append(members, ep.name)
		}
		states = append(states, PoolState{Model: m.ID, Members: members, Servable: p.servable()})
	}
	return states
}

// setHealthy records an endpoint's health. when it flips, the change is logged
// and reported to onTransition. every health change goes through here.
func (c *Catalog) setHealthy(ep *endpoint, healthy bool) {
	if !ep.setHealthy(healthy) {
		return
	}
	if healthy {
		dl.Infof("endpoint '%s' is now healthy", ep.name)
	} else {
		dl.Infof("endpoint '%s' is now unhealthy", ep.name)
	}
	if c.onTransition != nil {
		c.onTransition(ep.name, healthy, time.Now())
	}
}

func (c *Catalog) endpoint(name string) *endpoint {
	for _, ep := range c.endpoints {
		if ep.name == name {
			return ep
		}
	}
	return nil
}

// SetOut takes an endpoint out of rotation, whatever its health, or puts it
// back with a nil out. requests already in flight on it are left to finish.
func (c *Catalog) SetOut(endpoint string, out *Out) {
	ep := c.endpoint(endpoint)
	if ep == nil || !ep.setOut(out) {
		return
	}
	if out == nil {
		dl.Infof("endpoint '%s' is back in rotation", ep.name)
	} else {
		dl.Infof("endpoint '%s' is out of rotation: %s", ep.name, out.Reason)
	}
}

// InFlight returns how many attempts sent to an endpoint are not finished with:
// one waiting for its answer, or a stream still being read.
func (c *Catalog) InFlight(endpoint string) int {
	ep := c.endpoint(endpoint)
	if ep == nil {
		return 0
	}
	ep.mu.RLock()
	defer ep.mu.RUnlock()
	return ep.inFlight
}

// EngineStarted says when the engine behind an endpoint began its current run.
// health from before then belonged to an earlier run and says nothing about
// this one, so the endpoint is marked unhealthy and probed now.
func (c *Catalog) EngineStarted(endpoint string, since time.Time) {
	ep := c.endpoint(endpoint)
	if ep == nil {
		return
	}
	ep.mu.RLock()
	stale := ep.healthy && ep.healthyAt.Before(since)
	ep.mu.RUnlock()
	if stale {
		c.setHealthy(ep, false)
		c.ProbeNow(endpoint)
	}
}

// ProbeNow forgets an endpoint's backoff and probes it once, in the background.
// it does nothing more while a probe of that endpoint is already under way.
func (c *Catalog) ProbeNow(endpoint string) {
	ep := c.endpoint(endpoint)
	if ep == nil || c.ctx.Err() != nil {
		return
	}
	ep.mu.Lock()
	ep.consecutiveFails, ep.nextCheck = 0, time.Time{}
	ep.mu.Unlock()
	c.background.Go(func() {
		if c.probe(ep, time.Now()) {
			c.rebuildIndex()
		}
	})
}

// PrimaryBaseURL returns the first endpoint's base URL, for the routing
// clients; the catalog's transport replaces scheme and host on every request.
func (c *Catalog) PrimaryBaseURL() string {
	return c.endpoints[0].local.baseURL
}

func (c *Catalog) bootPass() {
	now := time.Now()
	c.lastCheckAt = now
	var wg sync.WaitGroup
	for _, ep := range c.endpoints {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.probe(ep, now)
		}()
	}
	wg.Wait()
	c.rebuildIndex()
}

func (c *Catalog) start() {
	c.background.Go(func() {
		ticker := time.NewTicker(c.interval)
		defer ticker.Stop()
		for {
			select {
			case <-c.ctx.Done():
				return
			case <-ticker.C:
				c.checkAll()
			}
		}
	})
}

const (
	maxBackoffMultiplier = 10              // cap backoff at 10x the base interval
	staggerDelay         = 5 * time.Second // delay between endpoint checks after VM wake
)

// checkAll runs one sequential probe pass. failing endpoints are rechecked
// with exponential backoff (up to 10x the base interval) to avoid hammering
// infrastructure that is rate-limiting.
func (c *Catalog) checkAll() {
	now := time.Now()

	// detect VM sleep: if elapsed time since last check is more than 2x the
	// interval, the system likely slept and all zrok sessions are stale.
	// stagger the checks to avoid flooding the controller with re-auth requests.
	stagger := !c.lastCheckAt.IsZero() && now.Sub(c.lastCheckAt) > c.interval*2
	if stagger {
		dl.Infof("detected long gap since last health check (%s), staggering endpoint checks", now.Sub(c.lastCheckAt).Round(time.Second))
	}
	c.lastCheckAt = now

	changed := false
	for i, ep := range c.endpoints {
		if stagger && i > 0 {
			time.Sleep(staggerDelay)
		}

		ep.mu.RLock()
		skip := now.Before(ep.nextCheck)
		ep.mu.RUnlock()
		if skip {
			continue
		}

		if c.probe(ep, now) {
			changed = true
		}
	}
	if changed {
		c.rebuildIndex()
	}
}

// probe asks one endpoint for its model list under the probe timeout. healthy
// means the list came back; the list becomes the endpoint's listing. it reports
// whether the endpoint's model set changed. an endpoint has at most one probe
// at a time, so an older one cannot report over a newer, and a second is
// dropped.
func (c *Catalog) probe(ep *endpoint, now time.Time) (modelsChanged bool) {
	if !ep.beginProbe() {
		return false
	}
	defer ep.endProbe()
	ctx, cancel := context.WithTimeout(c.ctx, c.timeout)
	defer cancel()

	began := time.Now()
	listed, err := ep.local.ListModels(ctx)
	if c.ctx.Err() != nil {
		return false // the catalog is closing, which says nothing about the endpoint
	}
	took := time.Since(began)
	healthy := err == nil

	ep.mu.Lock()
	ep.probedAt = began
	ep.probeTook = took
	if healthy {
		ep.healthyAt = began
		ep.consecutiveFails = 0
		ep.nextCheck = time.Time{}
	} else {
		ep.consecutiveFails++
		backoff := min(ep.consecutiveFails, maxBackoffMultiplier)
		ep.nextCheck = now.Add(time.Duration(backoff) * c.interval)
	}
	ep.mu.Unlock()

	if healthy {
		var mismatch *Mismatch
		var mismatchChanged bool
		modelsChanged, mismatch, mismatchChanged = ep.recordListing(listed)
		if mismatchChanged {
			logMismatch(ep.name, mismatch)
		}
	} else {
		log := dl.Debugf // a repeat says nothing new
		if ep.isHealthy() {
			log = dl.Errorf
		}
		log("health check '%s' failed: %v", ep.name, err)
	}

	c.setHealthy(ep, healthy)
	return modelsChanged
}

func logMismatch(name string, mm *Mismatch) {
	if mm == nil {
		dl.Infof("endpoint '%s' now lists what it declares", name)
		return
	}
	dl.Warnf("endpoint '%s' declares models its listing lacks [%s] and lists models it does not declare [%s]; routing keeps to the declaration",
		name, strings.Join(mm.Missing, ", "), strings.Join(mm.Extra, ", "))
}

// HTTPClient returns a client whose transport dispatches each request to the
// pool for model, chosen at request time, with the same per-pool failover. it
// serves the calls the hub makes on its own behalf: semantic routing's
// embeddings and classifier.
func (c *Catalog) HTTPClient(model string) *http.Client {
	return &http.Client{Transport: &catalogTransport{catalog: c, model: model}}
}

// catalogTransport retargets each request at the chosen member's base URL over
// that member's own transport.
type catalogTransport struct {
	catalog *Catalog
	model   string
}

func (t *catalogTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	p := t.catalog.pool(t.model)
	if p == nil {
		return nil, fmt.Errorf("model '%s' is not served by any local endpoint", t.model)
	}
	var resp *http.Response
	attempts := 0
	ep, err := p.dispatch(func(ep *endpoint) error {
		// a consumed body without GetBody cannot be replayed safely; fail
		// rather than send a drained reader to the next endpoint.
		if attempts > 0 && req.Body != nil && req.GetBody == nil {
			return fmt.Errorf("request body cannot be replayed to another endpoint")
		}
		attempts++
		r, err := doWithEndpoint(ep, req)
		resp = r
		return err
	})
	if ep != nil {
		ep.finish() // doWithEndpoint has read the whole body
	}
	if err != nil {
		return nil, err
	}
	return resp, nil
}

func doWithEndpoint(ep *endpoint, origReq *http.Request) (*http.Response, error) {
	epURL, err := url.Parse(ep.local.baseURL)
	if err != nil {
		return nil, fmt.Errorf("bad endpoint URL: %w", err)
	}

	req := origReq.Clone(origReq.Context())
	req.URL.Scheme = epURL.Scheme
	req.URL.Host = epURL.Host
	req.Host = epURL.Host

	// Clone shares the Body reader; give each attempt a fresh one so a
	// failed-over request never sends a drained reader.
	if origReq.GetBody != nil {
		body, err := origReq.GetBody()
		if err != nil {
			return nil, fmt.Errorf("recreate request body: %w", err)
		}
		req.Body = body
	}

	transport := ep.local.client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return nil, err
	}

	// buffer the body here so a mid-read network failure (the connection ending
	// with io.ErrUnexpectedEOF after headers arrived) is caught in the retry
	// loop rather than surfacing to the caller once RoundTrip has "succeeded".
	// this transport serves only the non-streaming embedding/classifier clients,
	// which read the whole body anyway, so buffering costs nothing extra.
	body, readErr := io.ReadAll(resp.Body)
	resp.Body.Close()
	if readErr != nil {
		return nil, readErr
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return resp, nil
}

// Close stops every probe and waits for them.
func (c *Catalog) Close() error {
	c.cancel()
	c.background.Wait()
	return nil
}
