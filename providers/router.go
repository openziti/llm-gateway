package providers

import (
	"context"
	"strings"

	"github.com/michaelquigley/df/dl"
)

// ProviderType identifies a provider backend.
type ProviderType string

const (
	ProviderOpenAI    ProviderType = "openai"
	ProviderAnthropic ProviderType = "anthropic"
	ProviderLocal     ProviderType = "local"
)

// Router decides where a model lives: the local catalog first, then a hosted
// provider, and otherwise the hub refuses the request itself.
type Router struct {
	catalog *Catalog // nil without a local provider
	hosted  []hostedRoute
}

type hostedRoute struct {
	typ      ProviderType
	provider Provider
}

// NewRouter creates a Router over the catalog (nil when no local provider is
// configured) and the configured hosted providers.
func NewRouter(catalog *Catalog, hosted map[ProviderType]Provider) *Router {
	r := &Router{catalog: catalog}
	for _, pt := range []ProviderType{ProviderOpenAI, ProviderAnthropic} {
		if p, ok := hosted[pt]; ok {
			r.hosted = append(r.hosted, hostedRoute{typ: pt, provider: p})
		}
	}
	return r
}

// Route is one request's destination: a local model's pool, or a hosted
// provider.
type Route struct {
	Type     ProviderType
	provider Provider // hosted
	pool     *pool    // local
}

// ChatCompletion dispatches a completion along the route.
func (r *Route) ChatCompletion(ctx context.Context, req *ChatCompletionRequest) (*ChatCompletionResponse, error) {
	if r.pool != nil {
		return r.pool.chatCompletion(ctx, req)
	}
	return r.provider.ChatCompletion(ctx, req)
}

// ChatCompletionStream dispatches a streamed completion along the route.
func (r *Route) ChatCompletionStream(ctx context.Context, req *ChatCompletionRequest) (<-chan StreamEvent, error) {
	if r.pool != nil {
		return r.pool.chatCompletionStream(ctx, req)
	}
	return r.provider.ChatCompletionStream(ctx, req)
}

// Refusal is the hub's own answer for a model it will not dispatch.
type Refusal struct {
	Reason string // "not_found", or "not_configured" for a hosted prefix with no provider
	Err    *APIError
}

// Route decides where model goes. the catalog holding it sends it to that
// model's pool. a name carrying a hosted provider's prefix goes to that
// provider. anything else is refused with a 404 and touches no endpoint.
func (r *Router) Route(model string) (*Route, *Refusal) {
	if r.catalog != nil {
		if p := r.catalog.pool(model); p != nil {
			return &Route{Type: ProviderLocal, pool: p}, nil
		}
	}

	if pt, ok := hostedPrefix(model); ok {
		for _, h := range r.hosted {
			if h.typ == pt {
				return &Route{Type: pt, provider: h.provider}, nil
			}
		}
		return nil, &Refusal{Reason: "not_configured", Err: ErrProviderNotConfigured(string(pt))}
	}

	return nil, &Refusal{Reason: "not_found", Err: ErrModelNotFound(model)}
}

// hostedPrefix maps a model name to the hosted provider its prefix names.
func hostedPrefix(model string) (ProviderType, bool) {
	lower := strings.ToLower(model)
	if strings.HasPrefix(lower, "gpt-") ||
		strings.HasPrefix(lower, "o1-") ||
		strings.HasPrefix(lower, "o3-") {
		return ProviderOpenAI, true
	}
	if strings.HasPrefix(lower, "claude-") {
		return ProviderAnthropic, true
	}
	return "", false
}

// Models lists every model the catalog holds, servable or not, then each
// hosted provider's list. a local model shadows a hosted one of the same name.
func (r *Router) Models(ctx context.Context) []Model {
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
	for _, h := range r.hosted {
		list, err := h.provider.ListModels(ctx)
		if err != nil {
			dl.Errorf("error listing models from %s: %v", h.typ, err)
			continue
		}
		add(list)
	}
	return models
}
