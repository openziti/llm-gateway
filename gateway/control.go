package gateway

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/michaelquigley/df/dd"
	"github.com/michaelquigley/df/dl"
	"github.com/openziti/llm-gateway/harness"
	"github.com/openziti/llm-gateway/keys"
	"github.com/openziti/llm-gateway/providers"
	"github.com/openziti/llm-gateway/status"
)

// control is what a root key may ask of an inference host, on the same door as
// the status surface. a request names a harness and one of its engines or GPUs,
// which must be one the harness has reported, and carries a verb.
const (
	controlEnginePath  = "/gateway/v1/hosts/{harness}/engines/{engine}/"
	controlGPUPath     = "/gateway/v1/hosts/{harness}/gpus/{index}/"
	controlActionsPath = "/gateway/v1/actions"

	controlMaxBody = 64 << 10
	actionEntries  = 100
)

func (g *Gateway) registerControlRoutes(mux *http.ServeMux) []string {
	verbs := map[string]http.HandlerFunc{
		controlEnginePath + "start": g.handleStart,
		controlEnginePath + "stop":  g.handleStop,
		controlGPUPath + "claim":    g.handleClaim,
		controlGPUPath + "release":  g.handleRelease,
	}
	paths := []string{controlActionsPath}
	mux.HandleFunc("GET "+controlActionsPath, g.gated(keys.LevelRoot, g.handleActions))
	for path, handle := range verbs {
		mux.HandleFunc("POST "+path, g.gated(keys.LevelRoot, handle))
		paths = append(paths, path)
	}
	return paths
}

func (g *Gateway) handleStart(w http.ResponseWriter, r *http.Request) {
	var request status.EngineRequest
	if !readControl(w, r, &request) {
		return
	}
	engine := r.PathValue("engine")
	g.control(w, r, "start", engine, request.Why, func(ctx context.Context, h *harnessHost, action harness.EngineAction, finished func(error)) error {
		h.mu.Lock()
		err := h.checkEngine(engine)
		h.mu.Unlock()
		if err != nil {
			return err
		}
		if err := h.client.Start(ctx, engine, &action); err != nil {
			return h.verbError(err)
		}
		// the poll first: it tells the endpoints that this is a new run.
		g.harnesses.poll(ctx, h)
		for _, endpoint := range h.endpointsOf(engine) {
			g.catalog.ProbeNow(endpoint)
		}
		finished(nil)
		return nil
	})
}

// handleStop answers once the engine has begun to drain. how the stop itself
// ends is told in the actions log.
func (g *Gateway) handleStop(w http.ResponseWriter, r *http.Request) {
	var request status.EngineRequest
	if !readControl(w, r, &request) {
		return
	}
	engine := r.PathValue("engine")
	g.control(w, r, "stop", engine, request.Why, func(_ context.Context, h *harnessHost, action harness.EngineAction, finished func(error)) error {
		return g.harnesses.stopEngine(h, engine, action, finished)
	})
}

func (g *Gateway) handleClaim(w http.ResponseWriter, r *http.Request) {
	var request status.ClaimRequest
	if !readControl(w, r, &request) {
		return
	}
	g.controlGPU(w, r, "claim", request.Note, func(ctx context.Context, h *harnessHost, gpu int, action harness.EngineAction) error {
		_, err := h.client.Claim(ctx, gpu, &harness.ClaimRequest{By: action.By, Note: action.Why, Grace: request.Grace})
		return err
	})
}

func (g *Gateway) handleRelease(w http.ResponseWriter, r *http.Request) {
	g.controlGPU(w, r, "release", "", func(ctx context.Context, h *harnessHost, gpu int, action harness.EngineAction) error {
		_, err := h.client.Release(ctx, gpu, &action)
		return err
	})
}

func (g *Gateway) controlGPU(w http.ResponseWriter, r *http.Request, verb, why string, ask func(context.Context, *harnessHost, int, harness.EngineAction) error) {
	index := r.PathValue("index")
	g.control(w, r, verb, index, why, func(ctx context.Context, h *harnessHost, action harness.EngineAction, finished func(error)) error {
		gpu, err := h.checkGPU(index)
		if err != nil {
			return err
		}
		if err := ask(ctx, h, gpu, action); err != nil {
			return h.verbError(err)
		}
		g.harnesses.poll(ctx, h)
		finished(nil)
		return nil
	})
}

// control runs one verb against a host, records it, and answers with the host as
// the next snapshot would show it. run returns an error, or sees to it that
// finished is called when the verb has ended, which may be after the answer.
func (g *Gateway) control(w http.ResponseWriter, r *http.Request, verb, on, why string,
	run func(ctx context.Context, h *harnessHost, action harness.EngineAction, finished func(error)) error) {
	name := r.PathValue("harness")
	action := harness.EngineAction{By: keys.FromContext(r.Context()).Name, Why: why} // root, so there is a key
	finished := g.actions.begin(g.clock(), verb, name+"/"+on, action)

	var err error
	if h := g.harnesses.host(name); h == nil {
		err = notFound("unknown harness '%s'", name)
	} else {
		// a caller that goes away must not leave a verb half done.
		err = run(context.WithoutCancel(r.Context()), h, action, finished)
	}
	if err != nil {
		finished(err)
		var refused *controlError
		if !errors.As(err, &refused) {
			refused = &controlError{http.StatusInternalServerError, providers.ErrProviderError(err.Error())}
		}
		providers.WriteError(w, refused.api, refused.code)
		return
	}
	hosts, _ := mapHosts(g.harnesses.read(), g.endpointStates(), g.statusLevel(r))
	writeStatus(w, hosts[slices.IndexFunc(hosts, func(host status.Host) bool { return host.Name == name })])
}

// readControl binds a verb's body, and answers the request itself when it
// cannot. a field it does not know is refused, since a misspelled grace would
// otherwise be the host's. a verb given no body has nothing to say.
func readControl(w http.ResponseWriter, r *http.Request, request any) bool {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, controlMaxBody))
	if err == nil && len(bytes.TrimSpace(body)) > 0 {
		err = dd.BindJSON(request, body, dd.Strict())
	}
	if err != nil {
		providers.WriteError(w, providers.NewAPIError(fmt.Sprintf("request body: %v", err), providers.ErrorTypeInvalidRequest), http.StatusBadRequest)
		return false
	}
	return true
}

// controlError is a verb that was not done, with the status it is answered with.
type controlError struct {
	code int
	api  *providers.APIError
}

func (e *controlError) Error() string { return e.api.Message }

func notFound(format string, args ...any) error {
	return &controlError{http.StatusNotFound, providers.NewAPIError(fmt.Sprintf(format, args...), providers.ErrorTypeNotFound)}
}

// host finds a host by name. it is safe on a nil set.
func (s *harnessSet) host(name string) *harnessHost {
	if s != nil {
		for _, h := range s.hosts {
			if h.name == name {
				return h
			}
		}
	}
	return nil
}

// checkReachable says whether the harness can be asked for anything. the caller
// holds mu.
func (h *harnessHost) checkReachable() error {
	if h.down || h.state == nil {
		return h.unreachable("its state could not be read")
	}
	return nil
}

func (h *harnessHost) unreachable(why string) error {
	return &controlError{http.StatusServiceUnavailable,
		providers.NewAPIError(fmt.Sprintf("harness '%s' cannot be reached: %s", h.name, why), providers.ErrorTypeServiceUnavailable)}
}

// checkEngine says whether an engine can be started or stopped: its harness
// answers and has it, and no plain stop of it is under way. the caller holds mu.
func (h *harnessHost) checkEngine(engine string) error {
	if err := h.checkReachable(); err != nil {
		return err
	}
	if findEngine(h.state, engine) == nil {
		return notFound("harness '%s' has no engine '%s'", h.name, engine)
	}
	if h.stops[engine] != nil {
		return &controlError{http.StatusConflict,
			providers.NewAPIError(fmt.Sprintf("engine '%s' is already being stopped", engine), providers.ErrorTypeInvalidRequest)}
	}
	return nil
}

// checkGPU finds one of the host's GPUs by the index a request spelled.
func (h *harnessHost) checkGPU(index string) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.checkReachable(); err != nil {
		return 0, err
	}
	for _, gpu := range h.state.GPUs {
		if strconv.Itoa(gpu.Index) == index {
			return gpu.Index, nil
		}
	}
	return 0, notFound("harness '%s' has no gpu '%s'", h.name, index)
}

// verbError is what a caller is told of a verb the harness did not do: the
// harness's own answer, when it gave one. a refused token is not the caller's,
// so it reads as a harness that cannot be reached, as it does to a poll.
func (h *harnessHost) verbError(err error) error {
	if err == nil {
		return nil
	}
	var answer *harness.StatusError
	if errors.As(err, &answer) && answer.API.Message != "" && answer.Code != http.StatusUnauthorized {
		return &controlError{answer.Code, &answer.API}
	}
	return h.unreachable(err.Error())
}

// what came of a control action.
const (
	actionPending = "pending"
	actionOK      = "ok"
	actionFailed  = "failed"
)

// actionLog is the most recent control actions, held in memory and lost on
// restart.
type actionLog struct {
	mu      sync.Mutex
	entries ring[*actionEntry]
}

type actionEntry struct {
	at           time.Time
	verb, target string
	harness.EngineAction
	outcome, err string
}

func newActionLog() *actionLog {
	return &actionLog{entries: newRing[*actionEntry](actionEntries)}
}

// begin records an action as it is asked for, and returns what to call with how
// it ended.
func (l *actionLog) begin(at time.Time, verb, target string, action harness.EngineAction) func(error) {
	entry := &actionEntry{at: at, verb: verb, target: target, EngineAction: action, outcome: actionPending}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries.push(entry)
	return func(err error) {
		l.mu.Lock()
		defer l.mu.Unlock()
		if err != nil {
			entry.outcome, entry.err = actionFailed, err.Error()
			dl.Warnf("control: %s %q by %q why %q: %v", verb, target, action.By, action.Why, err)
			return
		}
		entry.outcome = actionOK
		dl.Infof("control: %s %q by %q why %q: ok", verb, target, action.By, action.Why)
	}
}

// read returns the actions held, oldest first.
func (l *actionLog) read() []actionEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	entries := make([]actionEntry, 0, l.entries.len())
	for _, entry := range l.entries.all() {
		entries = append(entries, *entry)
	}
	return entries
}

func (g *Gateway) handleActions(w http.ResponseWriter, _ *http.Request) {
	out := status.ActionLog{Actions: []status.Action{}}
	for _, e := range g.actions.read() {
		out.Actions = append(out.Actions, status.Action{
			At: e.at.UTC(), By: e.By, Verb: e.verb, Target: e.target, Why: e.Why, Outcome: e.outcome, Error: e.err,
		})
	}
	writeStatus(w, out)
}
