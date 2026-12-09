package providers

import (
	"context"
	"net/http"
	"testing"
)

// mockProvider is a minimal Provider implementation for testing.
type mockProvider struct {
	name   string
	models []Model
}

func (m *mockProvider) ChatCompletion(ctx context.Context, req *ChatCompletionRequest) (*ChatCompletionResponse, error) {
	return nil, nil
}

func (m *mockProvider) ChatCompletionStream(ctx context.Context, req *ChatCompletionRequest) (<-chan StreamEvent, error) {
	return nil, nil
}

func (m *mockProvider) ListModels(ctx context.Context) ([]Model, error) {
	return m.models, nil
}

func TestRouterRoute(t *testing.T) {
	local := newFakeBackend(t, "llama3", "gpt-oss:20b")
	catalog := testCatalog(t, EndpointOption{Name: "ep", BaseURL: local.URL})
	openai := &mockProvider{name: "openai"}
	anthropic := &mockProvider{name: "anthropic"}
	router := NewRouter(catalog, map[ProviderType]Provider{
		ProviderOpenAI:    openai,
		ProviderAnthropic: anthropic,
	})

	tests := []struct {
		model        string
		wantProvider ProviderType
	}{
		// the catalog first, whatever the name
		{"llama3", ProviderLocal},
		{"gpt-oss:20b", ProviderLocal},

		// hosted prefixes, until hosted routing goes by list
		{"gpt-4", ProviderOpenAI},
		{"GPT-4", ProviderOpenAI},
		{"o1-mini", ProviderOpenAI},
		{"o3-mini", ProviderOpenAI},
		{"claude-3-5-sonnet-20241022", ProviderAnthropic},
		{"CLAUDE-3-opus", ProviderAnthropic},
	}
	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			route, refusal := router.Route(tt.model)
			if refusal != nil {
				t.Fatalf("Route(%q) refused: %s", tt.model, refusal.Err.Message)
			}
			if route.Type != tt.wantProvider {
				t.Errorf("Route(%q) = %v, want %v", tt.model, route.Type, tt.wantProvider)
			}
		})
	}
}

func TestRouterRefusals(t *testing.T) {
	local := newFakeBackend(t, "llama3")
	catalog := testCatalog(t, EndpointOption{Name: "ep", BaseURL: local.URL})
	router := NewRouter(catalog, nil)

	for _, tt := range []struct {
		model      string
		wantReason string
		wantStatus int
	}{
		{"llama", "not_found", http.StatusNotFound},
		{"LLAMA3", "not_found", http.StatusNotFound}, // catalog ids match exactly
		{"mistral", "not_found", http.StatusNotFound},
		{"gpt-4", "not_configured", http.StatusBadRequest},
		{"claude-3-opus", "not_configured", http.StatusBadRequest},
	} {
		t.Run(tt.model, func(t *testing.T) {
			route, refusal := router.Route(tt.model)
			if refusal == nil {
				t.Fatalf("Route(%q) = %v, want a refusal", tt.model, route.Type)
			}
			if refusal.Reason != tt.wantReason || StatusCodeForError(refusal.Err.Type) != tt.wantStatus {
				t.Errorf("refusal = %s %d, want %s %d", refusal.Reason, StatusCodeForError(refusal.Err.Type), tt.wantReason, tt.wantStatus)
			}
		})
	}
	if local.chats.Load() != 0 {
		t.Error("a refused name reached an endpoint")
	}

	// a prefixed name names the provider it needs.
	_, refusal := router.Route("gpt-4")
	if refusal.Err.Message != "provider 'openai' is not configured" {
		t.Errorf("message = %q, want the provider named", refusal.Err.Message)
	}
}

func TestRouterWithoutCatalog(t *testing.T) {
	router := NewRouter(nil, map[ProviderType]Provider{ProviderOpenAI: &mockProvider{}})
	if _, refusal := router.Route("llama3"); refusal == nil || refusal.Reason != "not_found" {
		t.Errorf("no local provider: refusal = %+v, want not_found", refusal)
	}
	if route, refusal := router.Route("gpt-4"); refusal != nil || route.Type != ProviderOpenAI {
		t.Errorf("no local provider: gpt-4 = %+v %+v, want openai", route, refusal)
	}
}

func TestRouterModels(t *testing.T) {
	local := newFakeBackend(t, "shared", "local-only")
	catalog := testCatalog(t, EndpointOption{Name: "ep", BaseURL: local.URL})
	router := NewRouter(catalog, map[ProviderType]Provider{
		ProviderOpenAI: &mockProvider{models: []Model{{ID: "shared", OwnedBy: "openai"}, {ID: "gpt-4", OwnedBy: "openai"}}},
	})
	models := router.Models(context.Background())
	var ids []string
	for _, m := range models {
		ids = append(ids, m.ID)
	}
	if len(ids) != 3 || ids[0] != "shared" || ids[1] != "local-only" || ids[2] != "gpt-4" {
		t.Fatalf("models = %v, want catalog first, then hosted, deduplicated", ids)
	}
	if models[0].OwnedBy != "fake" {
		t.Errorf("shared model owned by %q, want the local entry to shadow the hosted one", models[0].OwnedBy)
	}
}
