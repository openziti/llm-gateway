package providers

import (
	"context"
	"fmt"
	"strings"
)

// ProviderType identifies a provider backend.
type ProviderType string

const (
	ProviderOpenAI    ProviderType = "openai"
	ProviderAnthropic ProviderType = "anthropic"
	ProviderLocal     ProviderType = "local"
)

// Router decides where a model lives: the local catalog first, then a hosted
// provider whose list holds it, and otherwise the hub refuses the request
// itself. a name's prefix decides nothing.
type Router struct {
	catalog *Catalog     // nil without a local provider
	hosted  []*ModelList // openai, then anthropic, as configured
}

// NewRouter creates a Router over the catalog (nil when no local provider is
// configured) and the configured hosted providers' lists.
func NewRouter(catalog *Catalog, hosted []*ModelList) *Router {
	return &Router{catalog: catalog, hosted: hosted}
}

// Route is one request's destination: a local model's pool, or a hosted
// provider. a route is made per request, so the endpoint that served is held
// on it.
type Route struct {
	Type     ProviderType
	provider Provider  // hosted
	pool     *pool     // local
	endpoint *endpoint // set by a local dispatch: the member that answered
	done     bool
}

// ChatCompletion dispatches a completion along the route.
func (r *Route) ChatCompletion(ctx context.Context, req *ChatCompletionRequest) (*ChatCompletionResponse, error) {
	if r.pool != nil {
		resp, endpoint, err := r.pool.chatCompletion(ctx, req)
		r.endpoint = endpoint
		return resp, err
	}
	return r.provider.ChatCompletion(ctx, req)
}

// ChatCompletionStream dispatches a streamed completion along the route.
func (r *Route) ChatCompletionStream(ctx context.Context, req *ChatCompletionRequest) (<-chan StreamEvent, error) {
	if r.pool != nil {
		events, endpoint, err := r.pool.chatCompletionStream(ctx, req)
		r.endpoint = endpoint
		return events, err
	}
	return r.provider.ChatCompletionStream(ctx, req)
}

// Endpoint names the local endpoint that produced the final answer, success
// or application error. it is empty for a hosted route, before a local
// dispatch has answered, and for a pool that was exhausted.
func (r *Route) Endpoint() string {
	if r.endpoint == nil {
		return ""
	}
	return r.endpoint.name
}

// Done says that the request is finished with: a stream has been read to its
// end, or given up on. until then it counts as in flight on the endpoint that
// answered it. calling it again, or on a route nothing local answered, does
// nothing.
func (r *Route) Done() {
	if r.endpoint == nil || r.done {
		return
	}
	r.done = true
	r.endpoint.finish()
}

// Refusal is the hub's own answer for a model it will not dispatch. the
// handler adds a third reason, "unavailable", for an exhausted pool.
type Refusal struct {
	Reason string // "not_found" or "list_unavailable"
	Err    *APIError
}

// Route decides where model goes. the catalog holding it sends it to that
// model's pool. otherwise the first hosted provider whose list holds it gets
// it. otherwise, while any configured hosted list cannot be had, the hub cannot
// tell whether that provider serves the name and refuses with a 503 rather than
// guess; and when every list is held, the name is nobody's and is a 404.
func (r *Router) Route(model string) (*Route, *Refusal) {
	if r.catalog != nil {
		if p := r.catalog.pool(model); p != nil {
			return &Route{Type: ProviderLocal, pool: p}, nil
		}
	}

	var unavailable []string
	for _, l := range r.hosted {
		held, known := l.Holds(model)
		if held {
			return &Route{Type: l.provider, provider: l.source}, nil
		}
		if !known {
			unavailable = append(unavailable, string(l.provider))
		}
	}
	if len(unavailable) > 0 {
		return nil, &Refusal{Reason: "list_unavailable", Err: errListUnavailable(model, unavailable)}
	}

	return nil, &Refusal{Reason: "not_found", Err: ErrModelNotFound(model)}
}

func errListUnavailable(model string, providers []string) *APIError {
	return NewAPIError(
		fmt.Sprintf("model '%s' cannot be routed: the model list for '%s' is unavailable", model, strings.Join(providers, "', '")),
		ErrorTypeServiceUnavailable,
	)
}

// Models lists every model the catalog holds, servable or not, then each
// held hosted list in order. a model already listed shadows a later one of
// the same name, so a local model shadows a hosted one. nothing is fetched.
func (r *Router) Models() []Model {
	var models []Model
	seen := make(map[string]bool)
	add := func(list []Model) {
		for _, m := range list {
			if !seen[m.ID] {
				seen[m.ID] = true
				models = append(models, m)
			}
		}
	}
	if r.catalog != nil {
		add(r.catalog.Models())
	}
	for _, l := range r.hosted {
		add(l.Models())
	}
	return models
}
