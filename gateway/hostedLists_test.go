package gateway

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openziti/llm-gateway/providers"
)

// deadURL is an address nothing listens on, so a request to it is refused.
func deadURL(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := "http://" + l.Addr().String()
	l.Close()
	return addr
}

func hostedListing(ids ...string) []providers.Model {
	var models []providers.Model
	for _, id := range ids {
		models = append(models, providers.Model{ID: id, Object: "model", OwnedBy: "openai"})
	}
	return models
}

func assertRefusal(t *testing.T, rr *httptest.ResponseRecorder, status int, errType string) providers.APIError {
	t.Helper()
	if rr.Code != status {
		t.Fatalf("status = %d, want %d; body %s", rr.Code, status, rr.Body.String())
	}
	var resp providers.ErrorResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil || resp.Error.Type != errType {
		t.Fatalf("body = %s, want an OpenAI-shaped %s", rr.Body.String(), errType)
	}
	return resp.Error
}

// the catalog has lost a local name (its host is down since boot), and a
// hosted provider is configured: the name is not on that provider's list, so
// the prompt never leaves the lab.
func TestNothingLeavesForANameTheCatalogLacks(t *testing.T) {
	down := providers.EndpointOption{Name: "box-4090", BaseURL: deadURL(t)}

	t.Run("list held", func(t *testing.T) {
		openai := &failingProvider{t: t, models: hostedListing("gpt-4o")}
		g := catalogGateway(t, map[providers.ProviderType]providers.Provider{providers.ProviderOpenAI: openai}, down)
		if g.catalog.Holds("gpt-oss:20b") {
			t.Fatal("catalog holds the name; the fixture needs it lost")
		}
		for _, stream := range []bool{false, true} {
			assertRefusal(t, postCompletion(t, g, "gpt-oss:20b", stream), http.StatusNotFound, providers.ErrorTypeNotFound)
		}
	})

	t.Run("list unavailable", func(t *testing.T) {
		openai := &failingProvider{t: t, listErr: errors.New("unreachable")}
		g := catalogGateway(t, map[providers.ProviderType]providers.Provider{providers.ProviderOpenAI: openai}, down)
		for _, stream := range []bool{false, true} {
			apiErr := assertRefusal(t, postCompletion(t, g, "gpt-oss:20b", stream), http.StatusServiceUnavailable, providers.ErrorTypeServiceUnavailable)
			if !strings.Contains(apiErr.Message, "'openai'") {
				t.Errorf("message %q does not name the provider whose list is unavailable", apiErr.Message)
			}
		}
	})
}

// a name declared on a local endpoint and also on OpenAI's list: the stub
// serves its list and fails the test on any completion, so only local-first
// passes. with the pool exhausted, the hub's 503 is the answer and nothing
// crosses to hosted.
func TestLocalFirstWhenNamesCollide(t *testing.T) {
	t.Run("pool up", func(t *testing.T) {
		local := newCountingBackend(t)
		openai := &failingProvider{t: t, models: hostedListing("gpt-4o")}
		g := catalogGateway(t, map[providers.ProviderType]providers.Provider{providers.ProviderOpenAI: openai},
			providers.EndpointOption{Name: "box", BaseURL: local.URL, Models: []string{"gpt-4o"}},
		)
		for _, stream := range []bool{false, true} {
			if rr := postCompletion(t, g, "gpt-4o", stream); rr.Code != http.StatusOK {
				t.Fatalf("stream=%v: %d %s", stream, rr.Code, rr.Body.String())
			}
		}
		if local.chats.Load() != 2 {
			t.Errorf("local endpoint served %d, want 2", local.chats.Load())
		}
	})

	t.Run("pool exhausted", func(t *testing.T) {
		openai := &failingProvider{t: t, models: hostedListing("gpt-4o")}
		g := catalogGateway(t, map[providers.ProviderType]providers.Provider{providers.ProviderOpenAI: openai},
			providers.EndpointOption{Name: "box", BaseURL: deadURL(t), Models: []string{"gpt-4o"}},
		)
		for _, stream := range []bool{false, true} {
			assertRefusal(t, postCompletion(t, g, "gpt-4o", stream), http.StatusServiceUnavailable, providers.ErrorTypeServiceUnavailable)
		}
	})
}

func TestModelsFromHeldLists(t *testing.T) {
	local := newCountingBackend(t, "shared")
	openai := &failingProvider{t: t, models: hostedListing("shared", "gpt-4o")}
	g := catalogGateway(t, map[providers.ProviderType]providers.Provider{providers.ProviderOpenAI: openai},
		providers.EndpointOption{Name: "box", BaseURL: local.URL},
	)

	for range 3 {
		rr := httptest.NewRecorder()
		g.newHandler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
		var resp providers.ModelsResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		if len(resp.Data) != 2 || resp.Data[0].ID != "shared" || resp.Data[0].OwnedBy == "openai" || resp.Data[1].ID != "gpt-4o" {
			t.Fatalf("models = %+v, want the local 'shared' shadowing OpenAI's, then gpt-4o", resp.Data)
		}
	}
	if openai.lists.Load() != 1 {
		t.Errorf("OpenAI's list fetched %d times, want once at boot and never per request", openai.lists.Load())
	}
}
