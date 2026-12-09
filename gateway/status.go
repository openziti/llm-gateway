package gateway

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/michaelquigley/df/dd"
	"github.com/michaelquigley/df/dl"
	"github.com/openziti/llm-gateway/build"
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

	requestPageDefault = 100
	requestPageMax     = 1000
)

func (g *Gateway) registerStatusRoutes(mux *http.ServeMux) []string {
	mux.HandleFunc("GET "+statusSnapshotPath, g.gated(keys.LevelReadOnly, g.handleSnapshot))
	mux.HandleFunc("GET "+statusWindowPath, g.gated(keys.LevelReadOnly, g.handleWindow))
	mux.HandleFunc("GET "+statusRequestsPath, g.gated(keys.LevelRoot, g.handleRequests))
	return []string{statusSnapshotPath, statusWindowPath, statusRequestsPath}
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

func (g *Gateway) handleSnapshot(w http.ResponseWriter, _ *http.Request) {
	writeStatus(w, g.snapshot())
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

// snapshot maps the catalog, the hosted lists, and the gateway's own counters
// into the present tense. nothing in it is broken down by key.
func (g *Gateway) snapshot() status.Snapshot {
	now := g.clock()
	s := status.Snapshot{
		Version:   build.String(),
		Boot:      g.feed.boot,
		StartedAt: g.startedAt,
		UptimeS:   now.Sub(g.startedAt).Seconds(),
		InFlight:  g.inFlight.Load(),
	}
	for _, ep := range g.endpointStates() {
		out := status.Endpoint{
			Name:         ep.Name,
			State:        healthState(ep.Healthy),
			ModelsSource: "discovered",
			Models:       ep.Models,
		}
		if !ep.ProbedAt.IsZero() {
			probedAt, took := ep.ProbedAt, ep.ProbeTook.Seconds()
			out.ProbedAt, out.ProbeS = &probedAt, &took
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
			fetchedAt := state.FetchedAt
			out.State, out.FetchedAt = "available", &fetchedAt
		}
		s.Hosted = append(s.Hosted, out)
	}
	return s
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
		out.Refusals = append(out.Refusals, status.RefusalBucket{Start: b.start, ByReason: b.byReason})
	}
	for _, e := range view.recent {
		out.Recent = append(out.Recent, status.Refusal{At: e.at, Reason: e.reason, Model: e.model})
	}
	for _, e := range view.health {
		out.Health = append(out.Health, status.Transition{At: e.at, Endpoint: e.endpoint, State: e.state})
	}
	return out
}

func mapSeries(views []seriesView) []status.Series {
	out := make([]status.Series, 0, len(views))
	for _, v := range views {
		s := status.Series{Name: v.name}
		for _, b := range v.buckets {
			s.Buckets = append(s.Buckets, status.Bucket{
				Start:            b.start,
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
		At:            e.at,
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
