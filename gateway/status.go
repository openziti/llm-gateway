package gateway

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/michaelquigley/df/dd"
	"github.com/michaelquigley/df/dl"
	"github.com/openziti/llm-gateway/build"
	"github.com/openziti/llm-gateway/harness"
	"github.com/openziti/llm-gateway/keys"
	"github.com/openziti/llm-gateway/providers"
	"github.com/openziti/llm-gateway/status"
)

// the status surface lives beside /v1 on the same listeners and behind the
// same key middleware. it is not OpenAI-shaped, but its errors are APIErrors
// through WriteError, so the whole binary has one error shape.
const (
	statusSnapshotPath = "/gateway/v1/snapshot"
	statusWindowPath   = "/gateway/v1/window"
	statusRequestsPath = "/gateway/v1/requests"
	statusWhoAmIPath   = "/gateway/v1/whoami"

	requestPageDefault = 100
	requestPageMax     = 1000
)

func (g *Gateway) registerStatusRoutes(mux *http.ServeMux) []string {
	mux.HandleFunc("GET "+statusSnapshotPath, g.gated(keys.LevelReadOnly, g.handleSnapshot))
	mux.HandleFunc("GET "+statusWindowPath, g.gated(keys.LevelReadOnly, g.handleWindow))
	mux.HandleFunc("GET "+statusRequestsPath, g.gated(keys.LevelRoot, g.handleRequests))
	mux.HandleFunc("GET "+statusWhoAmIPath, g.handleWhoAmI) // any valid key
	return []string{statusSnapshotPath, statusWindowPath, statusRequestsPath, statusWhoAmIPath}
}

// statusLevel is the level a status request reads at. with keys disabled the
// gateway is open and every caller is read-only.
func (g *Gateway) statusLevel(r *http.Request) keys.Level {
	if g.keyStore == nil {
		return keys.LevelReadOnly
	}
	record := keys.FromContext(r.Context())
	if record == nil {
		return keys.LevelConsumer
	}
	return record.Level
}

// gated serves a status route only to a key at or above need.
func (g *Gateway) gated(need keys.Level, serve http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if have := g.statusLevel(r); have < need {
			providers.WriteError(w,
				providers.NewAPIError(fmt.Sprintf("level '%s' does not permit %s; it needs '%s'", have, r.URL.Path, need), providers.ErrorTypePermission),
				http.StatusForbidden,
			)
			return
		}
		serve(w, r)
	}
}

func writeStatus(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	if err := dd.UnbindJSONWriter(body, w); err != nil {
		dl.Errorf("writing status response: %v", err)
		providers.WriteError(w, providers.NewAPIError("status response could not be written", providers.ErrorTypeServer), http.StatusInternalServerError)
	}
}

func (g *Gateway) handleSnapshot(w http.ResponseWriter, r *http.Request) {
	writeStatus(w, g.snapshot(g.statusLevel(r)))
}

func (g *Gateway) handleWindow(w http.ResponseWriter, _ *http.Request) {
	writeStatus(w, mapWindow(g.window.read()))
}

func (g *Gateway) handleRequests(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	limit := requestPageDefault
	if value := query.Get("limit"); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 {
			providers.WriteError(w, providers.NewAPIError("limit must be a positive integer", providers.ErrorTypeInvalidRequest), http.StatusBadRequest)
			return
		}
		limit = min(n, requestPageMax)
	}
	page, err := g.feed.read(query.Get("after"), limit)
	if errors.Is(err, errBadPosition) {
		providers.WriteError(w, providers.NewAPIError("after is not a position this hub wrote", providers.ErrorTypeInvalidRequest), http.StatusBadRequest)
		return
	}
	writeStatus(w, mapRequestPage(page))
}

// handleWhoAmI tells a key its level and the models it may use, so a client
// need not find either out by being refused.
func (g *Gateway) handleWhoAmI(w http.ResponseWriter, r *http.Request) {
	out := status.WhoAmI{
		Level:   g.statusLevel(r).String(),
		Models:  []string{},
		Version: build.Version,
		Hash:    build.Hash,
	}
	record := keys.FromContext(r.Context())
	if record != nil {
		out.Name = record.Name
	}
	for _, m := range g.router.Models() {
		if record == nil || record.AllowsModel(m.ID) {
			out.Models = append(out.Models, m.ID)
		}
	}
	writeStatus(w, out)
}

// utc converts an optional time. the mapping below puts every time the status
// surface sends into utc, so nothing that keeps one has to care for its zone.
func utc(at *time.Time) *time.Time {
	if at == nil {
		return nil
	}
	converted := at.UTC()
	return &converted
}

// snapshot maps the catalog, the hosted lists, the hosts, and the gateway's own
// counters into the present tense. nothing in it is broken down by key. what
// names a person on a host is left out below root.
func (g *Gateway) snapshot(level keys.Level) status.Snapshot {
	now := g.clock()
	s := status.Snapshot{
		Version:   build.String(),
		Boot:      g.feed.boot,
		StartedAt: g.startedAt.UTC(),
		UptimeS:   now.Sub(g.startedAt).Seconds(),
		InFlight:  g.inFlight.Load(),
	}
	endpoints := g.endpointStates()
	hosts, linked := mapHosts(g.harnesses.read(), endpoints, level)
	s.Hosts = hosts
	for _, ep := range endpoints {
		out := status.Endpoint{
			Name:         ep.Name,
			State:        healthState(ep.Healthy),
			ModelsSource: "discovered",
			Models:       ep.Models,
		}
		if link, ok := linked[ep.Name]; ok {
			out.Engine = link.engine
			if link.state != engineUnknown {
				out.State = link.state
			}
		}
		if !ep.ProbedAt.IsZero() {
			took := ep.ProbeTook.Seconds()
			out.ProbedAt, out.ProbeS = utc(&ep.ProbedAt), &took
		}
		if ep.Declared {
			out.ModelsSource = "declared"
		}
		if ep.Mismatch != nil {
			out.Mismatch = &status.Mismatch{Missing: ep.Mismatch.Missing, Extra: ep.Mismatch.Extra}
		}
		s.Endpoints = append(s.Endpoints, out)
	}
	if g.catalog != nil {
		for _, p := range g.catalog.Pools() {
			s.Models = append(s.Models, status.Model{ID: p.Model, Pool: p.Members, Servable: p.Servable})
		}
	}
	for _, l := range g.hostedLists {
		state := l.State()
		out := status.Hosted{Provider: string(state.Provider), State: "unavailable", Models: state.Models}
		if state.Available {
			out.State, out.FetchedAt = "available", utc(&state.FetchedAt)
		}
		s.Hosted = append(s.Hosted, out)
	}
	return s
}

// linkedEndpoint is what an endpoint takes from the engine behind it.
type linkedEndpoint struct {
	engine string // "<harness>/<engine>"
	state  string
}

// mapHosts maps the hosts, joining each engine with its endpoints, and returns
// what each linked endpoint takes from its engine.
func mapHosts(views []hostView, endpoints []providers.EndpointState, level keys.Level) ([]status.Host, map[string]linkedEndpoint) {
	byName := make(map[string]providers.EndpointState, len(endpoints))
	for _, ep := range endpoints {
		byName[ep.Name] = ep
	}
	linked := make(map[string]linkedEndpoint)
	hosts := make([]status.Host, 0, len(views))
	for _, view := range views {
		host := status.Host{Name: view.name, Reachable: !view.down, GPUs: []status.GPU{}, Engines: []status.Engine{}, Claims: []status.Claim{}}
		if !view.polledAt.IsZero() {
			host.PolledAt = utc(&view.polledAt)
		}
		if host.Reachable {
			host.GraceS = &view.state.GraceS
			for _, gpu := range view.state.GPUs {
				host.GPUs = append(host.GPUs, status.GPU(gpu))
			}
			for _, claim := range view.state.Claims {
				host.Claims = append(host.Claims, mapClaim(claim, level))
			}
		}

		// what the harness lists, then whatever the config names that it does not.
		known := make(map[string]bool)
		if view.state != nil {
			for i := range view.state.Engines {
				engine := &view.state.Engines[i]
				known[engine.Name] = true
				host.Engines = append(host.Engines, mapEngine(view, engine, byName, linked, level))
			}
		}
		for _, link := range view.links {
			if !known[link.engine] {
				known[link.engine] = true
				host.Engines = append(host.Engines, mapEngine(view, &harness.Engine{Name: link.engine, State: engineUnknown}, byName, linked, level))
			}
		}
		hosts = append(hosts, host)
	}
	return hosts, linked
}

func mapEngine(view hostView, engine *harness.Engine, byName map[string]providers.EndpointState, linked map[string]linkedEndpoint, level keys.Level) status.Engine {
	out := status.Engine{Name: engine.Name, GPUs: append([]int{}, engine.GPUs...), State: engineUnknown, Endpoints: []string{}}
	var endpoints []providers.EndpointState
	for _, link := range view.links {
		if link.engine != engine.Name {
			continue
		}
		ep := byName[link.endpoint]
		state := engineUnknown
		if !view.down {
			state = endpointState(view.state, engine, view.stopping[engine.Name], ep)
		}
		linked[link.endpoint] = linkedEndpoint{engine: view.name + "/" + engine.Name, state: state}
		out.Endpoints = append(out.Endpoints, link.endpoint)
		endpoints = append(endpoints, ep)
	}
	if view.down {
		return out
	}
	out.State, out.Since = engineState(view.state, engine, view.stopping[engine.Name], endpoints), utc(engine.Since)
	if change := engine.LastChange; change != nil && level >= keys.LevelRoot {
		out.LastChange = &status.Change{When: change.When.UTC(), Verb: change.Verb, By: change.By, Why: change.Why}
	}
	return out
}

func mapClaim(claim harness.Claim, level keys.Level) status.Claim {
	out := status.Claim{
		GPU: claim.GPU, State: string(claim.State), Since: claim.Since.UTC(), GraceUntil: utc(claim.GraceUntil),
		Stopped: append([]string{}, claim.Stopped...), Conflicts: append([]string{}, claim.Conflicts...),
	}
	if level >= keys.LevelRoot {
		out.By, out.Note = &claim.By, &claim.Note
	}
	return out
}

func healthState(healthy bool) string {
	if healthy {
		return "healthy"
	}
	return "unhealthy"
}

func mapWindow(view windowView) status.Window {
	out := status.Window{
		BucketS:   windowBucket.Seconds(),
		Endpoints: mapSeries(view.endpoints),
		Models:    mapSeries(view.models),
	}
	for _, b := range view.refusals {
		out.Refusals = append(out.Refusals, status.RefusalBucket{Start: b.start.UTC(), ByReason: b.byReason})
	}
	for _, e := range view.recent {
		out.Recent = append(out.Recent, status.Refusal{At: e.at.UTC(), Reason: e.reason, Model: e.model})
	}
	for _, e := range view.health {
		out.Health = append(out.Health, status.Transition{At: e.at.UTC(), Endpoint: e.endpoint, State: e.state})
	}
	for _, v := range view.gpus {
		s := status.GPUSeries{Name: v.name}
		for _, b := range v.buckets {
			s.Buckets = append(s.Buckets, status.GPUBucket{
				Start:          b.start.UTC(),
				Samples:        b.samples,
				UtilizationSum: b.utilizationSum,
				MemoryUsedSum:  b.memoryUsedSum,
				OtherSum:       b.otherSum,
			})
		}
		out.GPUs = append(out.GPUs, s)
	}
	return out
}

func mapSeries(views []seriesView[bucket]) []status.Series {
	out := make([]status.Series, 0, len(views))
	for _, v := range views {
		s := status.Series{Name: v.name}
		for _, b := range v.buckets {
			s.Buckets = append(s.Buckets, status.Bucket{
				Start:            b.start.UTC(),
				Requests:         b.requests,
				Errors:           b.errors,
				DurationSumS:     b.durationSum,
				TTFTCount:        b.ttftN,
				TTFTSumS:         b.ttftSum,
				TPSCount:         b.tpsN,
				TPSSum:           b.tpsSum,
				UsageCount:       b.usageN,
				PromptTokens:     b.promptTokens,
				CompletionTokens: b.completionTokens,
			})
		}
		out = append(out, s)
	}
	return out
}

func mapRequestPage(page feedPage) status.RequestPage {
	out := status.RequestPage{Next: page.next, Gap: page.gap}
	for _, e := range page.entries {
		out.Requests = append(out.Requests, mapRequest(e))
	}
	return out
}

// mapRequest carries what the entry's usage record carries, and leaves out
// what the record leaves out: tokens when usage was not reported, and timing
// when it was not measured.
func mapRequest(e feedEntry) status.Request {
	rec := e.rec
	out := status.Request{
		Seq:           e.seq,
		At:            e.at.UTC(),
		Key:           rec.key,
		Run:           rec.run,
		Provider:      rec.provider,
		Endpoint:      rec.endpoint,
		Model:         rec.model,
		Streaming:     rec.streaming,
		UsageReported: rec.result.usage != nil,
		DurationS:     rec.duration.Seconds(),
		CompletionID:  rec.result.id,
		ErrorType:     rec.result.errorType,
	}
	if u := rec.result.usage; u != nil {
		prompt, completion, total := u.PromptTokens, u.CompletionTokens, u.TotalTokens
		out.PromptTokens, out.CompletionTokens, out.TotalTokens = &prompt, &completion, &total
	}
	if rec.result.ttft != nil {
		ttft := rec.result.ttft.Seconds()
		out.TTFTS = &ttft
	}
	if rec.result.tps != nil {
		tps := *rec.result.tps
		out.TokensPerS = &tps
	}
	return out
}
