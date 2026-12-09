package providers

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

// mockProvider is a minimal Provider implementation for testing. its list is
// models, or listErr when set, and it counts how often it is asked.
type mockProvider struct {
	models  []Model
	listErr error
	lists   atomic.Int64
}

func (m *mockProvider) ChatCompletion(ctx context.Context, req *ChatCompletionRequest) (*ChatCompletionResponse, error) {
	return nil, nil
}

func (m *mockProvider) ChatCompletionStream(ctx context.Context, req *ChatCompletionRequest) (<-chan StreamEvent, error) {
	return nil, nil
}

func (m *mockProvider) ListModels(ctx context.Context) ([]Model, error) {
	m.lists.Add(1)
	if m.listErr != nil {
		return nil, m.listErr
	}
	return m.models, nil
}

func listing(ids ...string) []Model {
	var models []Model
	for _, id := range ids {
		models = append(models, Model{ID: id, Object: "model", OwnedBy: "hosted"})
	}
	return models
}

// testLists builds the hosted lists and closes them when the test ends.
func testLists(t *testing.T, hosted map[ProviderType]Provider) []*ModelList {
	t.Helper()
	lists := NewModelLists(hosted)
	t.Cleanup(func() {
		for _, l := range lists {
			l.Close()
		}
	})
	return lists
}

func TestRouterRoute(t *testing.T) {
	local := newFakeBackend(t, "llama3", "gpt-oss:20b")
	catalog := testCatalog(t, EndpointOption{Name: "ep", BaseURL: local.URL})
	router := NewRouter(catalog, testLists(t, map[ProviderType]Provider{
		ProviderOpenAI:    &mockProvider{models: listing("gpt-4", "mistral-large")},
		ProviderAnthropic: &mockProvider{models: listing("claude-sonnet-4-6")},
	}))

	tests := []struct {
		model        string
		wantProvider ProviderType
	}{
		// the catalog first, whatever the name
		{"llama3", ProviderLocal},
		{"gpt-oss:20b", ProviderLocal},

		// then the provider whose list holds it, whatever the name
		{"gpt-4", ProviderOpenAI},
		{"mistral-large", ProviderOpenAI},
		{"claude-sonnet-4-6", ProviderAnthropic},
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

// the prefix decides nothing: a name that looks hosted and is on no list is
// the hub's 404, and ids match exactly.
func TestRouterRefusals(t *testing.T) {
	local := newFakeBackend(t, "llama3")
	catalog := testCatalog(t, EndpointOption{Name: "ep", BaseURL: local.URL})
	router := NewRouter(catalog, testLists(t, map[ProviderType]Provider{
		ProviderOpenAI:    &mockProvider{models: listing("gpt-4")},
		ProviderAnthropic: &mockProvider{models: listing("claude-sonnet-4-6")},
	}))

	for _, model := range []string{
		"llama",
		"LLAMA3",
		"GPT-4",
		"gpt-oss:20b",
		"o1-mini",
		"claude-nonexistent",
		"mistral",
	} {
		t.Run(model, func(t *testing.T) {
			route, refusal := router.Route(model)
			if refusal == nil {
				t.Fatalf("Route(%q) = %v, want a refusal", model, route.Type)
			}
			if refusal.Reason != "not_found" || StatusCodeForError(refusal.Err.Type) != http.StatusNotFound {
				t.Errorf("refusal = %s %d, want not_found 404", refusal.Reason, StatusCodeForError(refusal.Err.Type))
			}
		})
	}
	if local.chats.Load() != 0 {
		t.Error("a refused name reached an endpoint")
	}
}

// while a configured list cannot be had, a name nothing else holds is a 503
// naming that provider; what the catalog and the held lists hold still routes.
func TestRouterListUnavailable(t *testing.T) {
	local := newFakeBackend(t, "llama3")
	catalog := testCatalog(t, EndpointOption{Name: "ep", BaseURL: local.URL})
	router := NewRouter(catalog, testLists(t, map[ProviderType]Provider{
		ProviderOpenAI:    &mockProvider{listErr: errors.New("unreachable")},
		ProviderAnthropic: &mockProvider{models: listing("claude-sonnet-4-6")},
	}))

	route, refusal := router.Route("gpt-oss:20b")
	if refusal == nil {
		t.Fatalf("Route = %v, want a refusal", route.Type)
	}
	if refusal.Reason != "list_unavailable" || StatusCodeForError(refusal.Err.Type) != http.StatusServiceUnavailable {
		t.Errorf("refusal = %s %d, want list_unavailable 503", refusal.Reason, StatusCodeForError(refusal.Err.Type))
	}
	if !strings.Contains(refusal.Err.Message, "'openai'") || strings.Contains(refusal.Err.Message, "anthropic") {
		t.Errorf("message %q must name the unavailable provider and only it", refusal.Err.Message)
	}

	for model, want := range map[string]ProviderType{"llama3": ProviderLocal, "claude-sonnet-4-6": ProviderAnthropic} {
		if route, refusal := router.Route(model); refusal != nil || route.Type != want {
			t.Errorf("Route(%q) = %+v %+v, want %v", model, route, refusal, want)
		}
	}
}

func TestRouterWithoutCatalog(t *testing.T) {
	router := NewRouter(nil, testLists(t, map[ProviderType]Provider{ProviderOpenAI: &mockProvider{models: listing("gpt-4")}}))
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
	openai := &mockProvider{models: listing("shared", "gpt-4")}
	anthropic := &mockProvider{models: listing("gpt-4", "claude-sonnet-4-6")}
	router := NewRouter(catalog, testLists(t, map[ProviderType]Provider{
		ProviderOpenAI:    openai,
		ProviderAnthropic: anthropic,
	}))

	for range 3 {
		models := router.Models()
		var ids []string
		for _, m := range models {
			ids = append(ids, m.ID)
		}
		if strings.Join(ids, ",") != "shared,local-only,gpt-4,claude-sonnet-4-6" {
			t.Fatalf("models = %v, want catalog first, then openai, then anthropic, deduplicated", ids)
		}
		if models[0].OwnedBy != "fake" {
			t.Errorf("shared model owned by %q, want the local entry to shadow the hosted one", models[0].OwnedBy)
		}
	}
	if openai.lists.Load() != 1 || anthropic.lists.Load() != 1 {
		t.Errorf("hosted lists fetched %d and %d times, want once each at boot and never per call", openai.lists.Load(), anthropic.lists.Load())
	}
}
