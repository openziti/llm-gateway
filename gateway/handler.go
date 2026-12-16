package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/michaelquigley/df/dl"
	"github.com/openziti/llm-gateway/keys"
	"github.com/openziti/llm-gateway/providers"
	"github.com/openziti/llm-gateway/routing"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

func (g *Gateway) newHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/models", g.handleModels)
	mux.HandleFunc("POST /v1/chat/completions", g.handleChatCompletions)
	mux.HandleFunc("GET /health", g.handleHealth)
	statusPaths := append(g.registerStatusRoutes(mux), g.registerControlRoutes(mux)...)
	if g.metricsHandler != nil {
		mux.Handle("GET /metrics", g.metricsHandler)
		mux.HandleFunc("/metrics", providers.HandleMethodNotAllowed)
	}

	// the mux's built-in 404/405 responses are plain text; every client-visible
	// error stays OpenAI-shaped instead.
	mux.HandleFunc("/", providers.HandleNotFound)
	for _, path := range append([]string{"/v1/models", "/v1/chat/completions", "/health"}, statusPaths...) {
		mux.HandleFunc(path, providers.HandleMethodNotAllowed)
	}

	if g.keyStore != nil {
		return g.keyStore.Middleware(mux)
	}
	return mux
}

func (g *Gateway) handleModels(w http.ResponseWriter, r *http.Request) {
	// every model the catalog holds, servable or not, then the hosted lists.
	allModels := g.router.Models()

	if g.semanticRouter != nil && g.semanticRouter.Enabled() {
		allModels = append(allModels, providers.Model{
			ID: "auto", Object: "model", OwnedBy: "llm-gateway",
		})
	}

	resp := providers.ModelsResponse{
		Object: "list",
		Data:   allModels,
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

func (g *Gateway) handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"status":"ok"}`))
}

func (g *Gateway) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	start := g.clock()
	run := runID(r)

	g.inFlight.Add(1)
	defer g.inFlight.Add(-1)
	if g.meters != nil {
		g.meters.inflight.Add(ctx, 1)
		defer g.meters.inflight.Add(ctx, -1)
	}

	var req providers.ChatCompletionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		providers.WriteError(w, providers.ErrInvalidJSON, http.StatusBadRequest)
		return
	}

	if len(req.Messages) == 0 {
		providers.WriteError(w, providers.ErrMessagesRequired, http.StatusBadRequest)
		return
	}

	if g.cfg.Tracing != nil && g.cfg.Tracing.Enabled {
		g.logRequest(&req)
	}

	// clear virtual model name to trigger semantic routing
	if req.Model == "auto" {
		req.Model = ""
	}

	keyEntry := keys.FromContext(ctx)
	keyName := ""
	if keyEntry != nil {
		keyName = keyEntry.Name
	}

	capabilityResolved := false
	if routing.IsCapabilityModel(req.Model) {
		if g.semanticRouter == nil || !g.semanticRouter.Enabled() {
			providers.WriteError(w, providers.NewAPIError("capability resolution is not configured", providers.ErrorTypeInvalidRequest), http.StatusBadRequest)
			return
		}
		if !g.semanticRouter.AllowsExplicitModel() {
			providers.WriteError(w, providers.NewAPIError("capability models are disabled by routing.allow_explicit_model=false", providers.ErrorTypeInvalidRequest), http.StatusBadRequest)
			return
		}
		decision, err := g.semanticRouter.ResolveCapabilityModel(req.Model)
		if err != nil {
			providers.WriteError(w, providers.NewAPIError(err.Error(), providers.ErrorTypeInvalidRequest), http.StatusBadRequest)
			return
		}
		if g.logAndAuthorizeDecision(ctx, w, keyEntry, decision, &req) {
			return
		}
		capabilityResolved = true
	}

	// semantic routing: select model if not explicitly provided (or override if configured)
	if !capabilityResolved && g.semanticRouter != nil && g.semanticRouter.Enabled() {
		info := buildRequestInfo(&req)
		decision, err := g.semanticRouter.Route(ctx, info)
		if err != nil {
			dl.Errorf("semantic routing error: %v", err)
			// fall through to normal routing
		} else if decision.Model != "" {
			if g.logAndAuthorizeDecision(ctx, w, keyEntry, decision, &req) {
				return
			}
		}
	}

	if req.Model == "" {
		providers.WriteError(w, providers.ErrModelRequired, http.StatusBadRequest)
		return
	}

	if keyEntry != nil && !keyEntry.AllowsModel(req.Model) {
		dl.Infof("key '%s' denied access to model '%s'", keyEntry.Name, req.Model)
		providers.WriteError(w,
			providers.NewAPIError(fmt.Sprintf("model '%s' is not allowed for this API key", req.Model), providers.ErrorTypePermission),
			http.StatusForbidden,
		)
		return
	}

	// a refusal is the hub's own answer, written before dispatch; like every
	// other pre-dispatch rejection it writes no usage record. it is counted in
	// the window by reason.
	route, refusal := g.router.Route(req.Model)
	if refusal != nil {
		dl.Infof("refused model '%s': %s", req.Model, refusal.Err.Message)
		providers.WriteError(w, refusal.Err, providers.StatusCodeForError(refusal.Err.Type))
		g.window.recordRefusal(g.clock(), refusal.Reason, req.Model)
		return
	}

	defer route.Done()

	dl.Infof("routing model '%s' to %s", req.Model, route.Type)

	var result completionResult
	if req.Stream {
		result = g.handleStreamingCompletion(ctx, w, route, &req)
	} else {
		result = g.handleNonStreamingCompletion(ctx, w, route, &req)
	}
	if result.unavailable {
		// the exhausted pool is the third refusal: an attempt was made, but no
		// member answered, so there is nothing to meter.
		g.window.recordRefusal(g.clock(), "unavailable", req.Model)
		return
	}
	end := g.clock()
	g.meterCompletion(ctx, end, usageRecord{
		key: keyName, run: run, provider: string(route.Type), endpoint: route.Endpoint(), model: req.Model,
		streaming: req.Stream, duration: end.Sub(start),
	}, result)
}

// completer is what a completion is dispatched through: a route, in practice.
type completer interface {
	ChatCompletion(ctx context.Context, req *providers.ChatCompletionRequest) (*providers.ChatCompletionResponse, error)
	ChatCompletionStream(ctx context.Context, req *providers.ChatCompletionRequest) (<-chan providers.StreamEvent, error)
}

// writeUnavailable answers an exhausted pool with the hub's 503. it is a
// refusal, not a provider error: no member answered.
func writeUnavailable(w http.ResponseWriter, err error) bool {
	var unavailable *providers.UnavailableError
	if !errors.As(err, &unavailable) {
		return false
	}
	dl.Infof("refused: %v", unavailable)
	apiErr := unavailable.APIError()
	providers.WriteError(w, apiErr, providers.StatusCodeForError(apiErr.Type))
	return true
}

// logAndAuthorizeDecision is the single owner of key->route authorization for
// both the capability and semantic-routing paths. it logs the decision line and
// the routing meter, then — for a decision that actually selected a route
// (Route != "", which excludes explicit-model passthrough) — denies with a 403
// when the key may not use that route, returning true. on success it binds the
// resolved model onto req and returns false.
func (g *Gateway) logAndAuthorizeDecision(ctx context.Context, w http.ResponseWriter, keyEntry *keys.Record, decision *routing.Decision, req *providers.ChatCompletionRequest) (denied bool) {
	keyName := ""
	if keyEntry != nil {
		keyName = keyEntry.Name
	}
	// log the decision before applying restrictions, so denied requests leave a
	// cascade trail too.
	dl.Infof("semantic routing: key='%s' method=%s route='%s' model='%s' confidence=%.2f latency=%dms cascade=[%s]",
		keyName, decision.Method, decision.Route, decision.Model, decision.Confidence, decision.LatencyMs, strings.Join(decision.Cascade, ","))
	if g.meters != nil {
		g.meters.routingDecisions.Add(ctx, 1, metric.WithAttributes(attribute.String("method", string(decision.Method))))
	}
	// route restrictions apply only to a decision that selected a route; an
	// explicit-model passthrough has no route (Route == "") and is governed by
	// the resolved-model check downstream.
	if keyEntry != nil && decision.Route != "" && !keyEntry.AllowsRoute(decision.Route) {
		dl.Infof("key '%s' denied access to route '%s'", keyEntry.Name, decision.Route)
		providers.WriteError(w,
			providers.NewAPIError(fmt.Sprintf("route '%s' is not allowed for this API key", decision.Route), providers.ErrorTypePermission),
			http.StatusForbidden,
		)
		return true
	}
	req.Model = decision.Model
	return false
}

func (g *Gateway) handleNonStreamingCompletion(ctx context.Context, w http.ResponseWriter, provider completer, req *providers.ChatCompletionRequest) completionResult {
	resp, err := provider.ChatCompletion(ctx, req)
	if err != nil {
		if writeUnavailable(w, err) {
			return completionResult{unavailable: true}
		}
		return completionResult{errorType: g.writeProviderError(w, err)}
	}

	// the reported model is the gateway's binding, not the upstream's self-report
	// (a dated snapshot or server-side alias); log a differing upstream string so
	// provider-side aliasing stays visible rather than silently normalized.
	if resp.Model != "" && resp.Model != req.Model {
		dl.Infof("upstream reported '%s' for binding '%s'", resp.Model, req.Model)
	}
	resp.Model = req.Model
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
	return completionResult{usage: resp.Usage, id: resp.ID}
}

func (g *Gateway) handleStreamingCompletion(ctx context.Context, w http.ResponseWriter, provider completer, req *providers.ChatCompletionRequest) completionResult {
	sse := providers.NewSSEWriter(w)
	if sse == nil {
		providers.WriteError(w, providers.NewAPIError("streaming not supported", providers.ErrorTypeServer), http.StatusInternalServerError)
		return completionResult{errorType: providers.ErrorTypeServer}
	}

	// time to first token runs from here, so failover attempts fall inside it.
	dispatched := g.clock()
	events, err := provider.ChatCompletionStream(ctx, req)
	if err != nil {
		if writeUnavailable(w, err) {
			return completionResult{unavailable: true}
		}
		return completionResult{errorType: g.writeProviderError(w, err)}
	}

	sse.WriteHeaders()

	loggedUpstreamModel := false
	var result completionResult
	var firstOutput time.Time
	for event := range events {
		if event.Err != nil {
			dl.Errorf("stream error: %v", event.Err)
			sse.WriteError(providers.ErrProviderError(event.Err.Error()))
			result.errorType = providers.ErrorTypeServer
			return result
		}

		if event.Usage != nil {
			result.usage = event.Usage
			continue
		}

		if event.Done {
			result.tps = decodeRate(result.usage, firstOutput, g.clock())
			sse.WriteDone()
			return result
		}

		if event.Chunk != nil {
			if result.id == "" {
				result.id = event.Chunk.ID
			}
			// the reported model is the gateway's binding; log a differing
			// upstream self-report once per stream so aliasing stays visible.
			if !loggedUpstreamModel && event.Chunk.Model != "" && event.Chunk.Model != req.Model {
				dl.Infof("upstream reported '%s' for binding '%s'", event.Chunk.Model, req.Model)
				loggedUpstreamModel = true
			}
			event.Chunk.Model = req.Model
			if firstOutput.IsZero() && carriesOutput(event.Chunk) {
				firstOutput = g.clock()
				ttft := firstOutput.Sub(dispatched)
				result.ttft = &ttft
			}
			if err := sse.WriteChunk(event.Chunk); err != nil {
				dl.Errorf("error writing chunk: %v", err)
				return result
			}
		}
	}

	// the channel closed without a terminal Done or Err event; surface the
	// truncation rather than letting the client read it as completion.
	dl.Error("stream ended without a terminal event")
	sse.WriteError(providers.ErrProviderError("upstream stream ended unexpectedly"))
	result.errorType = providers.ErrorTypeServer
	return result
}

// carriesOutput reports whether a chunk carries output: a delta with content
// or any tool calls. a role-only opening chunk does not.
func carriesOutput(chunk *providers.StreamChunk) bool {
	for _, c := range chunk.Choices {
		if c.Delta != nil && (c.Delta.Content != "" || len(c.Delta.ToolCalls) > 0) {
			return true
		}
	}
	return false
}

// decodeRate is completion tokens over the seconds from the first output chunk
// to [DONE]. it exists only for a stream that reported usage, produced output,
// and spent a non-zero interval doing it; otherwise it is absent, not zero.
func decodeRate(usage *providers.Usage, firstOutput, done time.Time) *float64 {
	if usage == nil || firstOutput.IsZero() {
		return nil
	}
	interval := done.Sub(firstOutput).Seconds()
	if interval <= 0 {
		return nil
	}
	rate := float64(usage.CompletionTokens) / interval
	return &rate
}

func buildRequestInfo(req *providers.ChatCompletionRequest) *routing.RequestInfo {
	info := &routing.RequestInfo{
		Model:     req.Model,
		MaxTokens: req.MaxTokens,
		HasTools:  len(req.Tools) > 0,
	}

	for _, msg := range req.Messages {
		content := extractMessageContent(msg.Content)
		info.Messages = append(info.Messages, routing.MessageInfo{
			Role:    msg.Role,
			Content: content,
		})
	}

	return info
}

// extractMessageContent extracts string content from a message's Content field,
// which may be a string or []ContentPart.
func extractMessageContent(content any) string {
	switch v := content.(type) {
	case string:
		return v
	case []interface{}:
		var parts []string
		for _, part := range v {
			if m, ok := part.(map[string]interface{}); ok {
				if t, ok := m["text"].(string); ok {
					parts = append(parts, t)
				}
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

func (g *Gateway) logRequest(req *providers.ChatCompletionRequest) {
	maxLen := 200
	if g.cfg.Tracing.MaxContentLength > 0 {
		maxLen = g.cfg.Tracing.MaxContentLength
	}

	dl.Infof("trace: model='%s' messages=%d stream=%v tools=%d", req.Model, len(req.Messages), req.Stream, len(req.Tools))
	for i, msg := range req.Messages {
		content := extractMessageContent(msg.Content)
		if len(content) > maxLen {
			content = content[:maxLen] + "..."
		}
		// collapse newlines for single-line log output
		content = strings.ReplaceAll(content, "\n", "\\n")
		dl.Infof("trace:   [%d] role='%s' content='%s'", i, msg.Role, content)
	}
}

func (g *Gateway) writeProviderError(w http.ResponseWriter, err error) string {
	if apiErr, ok := err.(*providers.APIError); ok {
		if apiErr.Type == "" {
			normalized := *apiErr
			normalized.Type = providers.ErrorTypeServer
			apiErr = &normalized
		}
		if g.meters != nil {
			g.meters.providerErrors.Add(context.Background(), 1,
				metric.WithAttributes(attribute.String("error_type", apiErr.Type)),
			)
		}
		statusCode := providers.StatusCodeForError(apiErr.Type)
		providers.WriteError(w, apiErr, statusCode)
		return apiErr.Type
	}

	if g.meters != nil {
		g.meters.providerErrors.Add(context.Background(), 1,
			metric.WithAttributes(attribute.String("error_type", "unknown")),
		)
	}
	dl.Errorf("provider error: %v", err)
	apiErr := providers.ErrProviderError(err.Error())
	providers.WriteError(w, apiErr, http.StatusInternalServerError)
	return providers.ErrorTypeServer
}
