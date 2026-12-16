package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openziti/llm-gateway/keys"
	"github.com/openziti/llm-gateway/providers"
)

func TestLoadConfigLocalCatalog(t *testing.T) {
	for _, tt := range []struct {
		name    string
		local   string
		wantErr string
		check   func(*testing.T, *LocalConfig)
	}{
		{
			name: "omitted models discovers",
			local: `    endpoints:
      - name: a
        base_url: http://10.0.0.1:8000
`,
			check: func(t *testing.T, l *LocalConfig) {
				if l.Endpoints[0].Models != nil {
					t.Errorf("models = %#v, want nil (discovered)", l.Endpoints[0].Models)
				}
			},
		},
		{
			name: "declared models bind",
			local: `    endpoints:
      - name: a
        base_url: http://10.0.0.1:8000
        models: [qwen3.8-27b]
`,
			check: func(t *testing.T, l *LocalConfig) {
				if len(l.Endpoints[0].Models) != 1 || l.Endpoints[0].Models[0] != "qwen3.8-27b" {
					t.Errorf("models = %#v, want the declaration", l.Endpoints[0].Models)
				}
			},
		},
		{
			name: "empty models fails",
			local: `    endpoints:
      - name: a
        base_url: http://10.0.0.1:8000
        models: []
`,
			wantErr: "providers.local.endpoints[0].models is empty",
		},
		{
			name: "empty name fails",
			local: `    endpoints:
      - base_url: http://10.0.0.1:8000
`,
			wantErr: "providers.local.endpoints[0].name is required",
		},
		{
			name: "duplicate name fails",
			local: `    endpoints:
      - name: a
        base_url: http://10.0.0.1:8000
      - name: a
        base_url: http://10.0.0.2:8000
`,
			wantErr: "providers.local.endpoints[1].name 'a' is already used by providers.local.endpoints[0]",
		},
		{
			name: "empty id fails",
			local: `    endpoints:
      - name: a
        base_url: http://10.0.0.1:8000
        models: [qwen, "  "]
`,
			wantErr: "providers.local.endpoints[0].models[1] is empty",
		},
		{
			name: "top-level models in multi-endpoint mode fails",
			local: `    models: [qwen]
    endpoints:
      - name: a
        base_url: http://10.0.0.1:8000
`,
			wantErr: "providers.local.models is ignored in multi-endpoint mode; move it onto an endpoint",
		},
		{
			name: "top-level base_url in multi-endpoint mode fails",
			local: `    base_url: http://10.0.0.9:8000
    endpoints:
      - name: a
        base_url: http://10.0.0.1:8000
`,
			wantErr: "providers.local.base_url is ignored in multi-endpoint mode; move it onto an endpoint",
		},
		{
			name: "single form declares",
			local: `    base_url: http://10.0.0.1:8000
    models: [qwen]
`,
			check: func(t *testing.T, l *LocalConfig) {
				if len(l.Models) != 1 {
					t.Errorf("models = %#v, want the declaration", l.Models)
				}
			},
		},
		{
			name: "single form empty models fails",
			local: `    base_url: http://10.0.0.1:8000
    models: []
`,
			wantErr: "providers.local.models is empty",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := LoadConfig(writeTestConfig(t, "providers:\n  local:\n"+tt.local))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("LoadConfig() = %v, want error containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("LoadConfig() = %v", err)
			}
			tt.check(t, cfg.Providers.Local)
		})
	}
}

func TestSingleFormIsPoolNamedLocal(t *testing.T) {
	output := captureGatewayLogs(t)
	var probes atomic.Int64
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probes.Add(1)
		io.WriteString(w, `{"object":"list","data":[{"id":"llama3","object":"model"}]}`)
	}))
	defer backend.Close()

	g := &Gateway{cfg: &Config{Providers: &ProvidersConfig{Local: &LocalConfig{BaseURL: backend.URL}}}, providers: map[providers.ProviderType]providers.Provider{}}
	if err := g.initProviders(); err != nil {
		t.Fatal(err)
	}
	defer g.cleanup()
	if probes.Load() == 0 {
		t.Error("the single base_url form was not health-checked at boot")
	}
	if !g.catalog.Holds("llama3") {
		t.Errorf("catalog = %v, want the discovered model", g.catalog.Models())
	}
	if !strings.Contains(output.String(), "initialized local endpoint 'local' at") {
		t.Errorf("pool of one is not named 'local'; log:\n%s", output.String())
	}
}

// countingBackend is an OpenAI-compatible backend serving models, answering
// 200 to a completion for any model, and counting every request it receives.
type countingBackend struct {
	*httptest.Server
	requests atomic.Int64
	chats    atomic.Int64
}

func newCountingBackend(t *testing.T, models ...string) *countingBackend {
	t.Helper()
	b := &countingBackend{}
	b.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.requests.Add(1)
		if r.URL.Path == "/v1/models" {
			resp := providers.ModelsResponse{Object: "list"}
			for _, id := range models {
				resp.Data = append(resp.Data, providers.Model{ID: id, Object: "model"})
			}
			json.NewEncoder(w).Encode(resp)
			return
		}
		b.chats.Add(1)
		var req providers.ChatCompletionRequest
		json.NewDecoder(r.Body).Decode(&req)
		json.NewEncoder(w).Encode(providers.ChatCompletionResponse{ID: "chatcmpl-local", Model: req.Model})
	}))
	t.Cleanup(b.Close)
	return b
}

// failingProvider fails the test if a completion reaches it. its list is
// models, or listErr when set, and it counts how often it is asked.
type failingProvider struct {
	t       *testing.T
	models  []providers.Model
	listErr error
	lists   atomic.Int64
}

func (p *failingProvider) ChatCompletion(context.Context, *providers.ChatCompletionRequest) (*providers.ChatCompletionResponse, error) {
	p.t.Error("a completion reached the hosted provider")
	return nil, providers.ErrProviderError("unexpected")
}

func (p *failingProvider) ChatCompletionStream(context.Context, *providers.ChatCompletionRequest) (<-chan providers.StreamEvent, error) {
	p.t.Error("a streamed completion reached the hosted provider")
	return nil, providers.ErrProviderError("unexpected")
}

func (p *failingProvider) ListModels(context.Context) ([]providers.Model, error) {
	p.lists.Add(1)
	if p.listErr != nil {
		return nil, p.listErr
	}
	return p.models, nil
}

func catalogGateway(t *testing.T, hosted map[providers.ProviderType]providers.Provider, opts ...providers.EndpointOption) *Gateway {
	t.Helper()
	history := newWindow(time.Now)
	catalog := providers.NewCatalog(opts, time.Hour, 2*time.Second, history.recordTransition)
	t.Cleanup(func() { catalog.Close() })
	if hosted == nil {
		hosted = map[providers.ProviderType]providers.Provider{}
	}
	lists := providers.NewModelLists(hosted)
	t.Cleanup(func() {
		for _, l := range lists {
			l.Close()
		}
	})
	return &Gateway{cfg: &Config{}, providers: hosted, hostedLists: lists, catalog: catalog, router: providers.NewRouter(catalog, lists), window: history, feed: newRequestFeed(), actions: newActionLog()}
}

func postCompletion(t *testing.T, g *Gateway, model string, stream bool) *httptest.ResponseRecorder {
	t.Helper()
	body := `{"model":"` + model + `","messages":[{"role":"user","content":"hi"}]`
	if stream {
		body += `,"stream":true`
	}
	rr := httptest.NewRecorder()
	g.newHandler().ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body+"}")))
	return rr
}

func TestLocalFirstWhateverTheName(t *testing.T) {
	local := newCountingBackend(t, "gpt-oss:20b")
	g := catalogGateway(t,
		map[providers.ProviderType]providers.Provider{providers.ProviderOpenAI: &failingProvider{t: t}},
		providers.EndpointOption{Name: "box", BaseURL: local.URL},
	)
	for _, stream := range []bool{false, true} {
		if rr := postCompletion(t, g, "gpt-oss:20b", stream); rr.Code != http.StatusOK {
			t.Fatalf("stream=%v: %d %s", stream, rr.Code, rr.Body.String())
		}
	}
	if local.chats.Load() != 2 {
		t.Errorf("local endpoint served %d, want 2", local.chats.Load())
	}
}

func TestUnknownNameRefusedAtHub(t *testing.T) {
	output := captureGatewayLogs(t, true)
	a := newCountingBackend(t, "llama3")
	b := newCountingBackend(t, "qwen3.8-27b")
	g := catalogGateway(t, nil,
		providers.EndpointOption{Name: "a", BaseURL: a.URL},
		providers.EndpointOption{Name: "b", BaseURL: b.URL},
	)
	before := a.requests.Load() + b.requests.Load()

	rr := postCompletion(t, g, "qwen3.8-27", false)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body %s", rr.Code, rr.Body.String())
	}
	var resp providers.ErrorResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil || resp.Error.Type != providers.ErrorTypeNotFound {
		t.Errorf("body = %s, want an OpenAI-shaped not_found_error", rr.Body.String())
	}
	if after := a.requests.Load() + b.requests.Load(); after != before {
		t.Errorf("endpoints received %d requests for an unknown name", after-before)
	}
	if records := usageLogs(t, output); len(records) != 0 {
		t.Errorf("refusal wrote usage: %#v", records)
	}
}

func TestExhaustedPoolIsUnavailable(t *testing.T) {
	output := captureGatewayLogs(t, true)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := "http://" + l.Addr().String()
	l.Close()
	g := catalogGateway(t, nil, providers.EndpointOption{Name: "secret-host", BaseURL: dead, Models: []string{"llama3"}})
	reader := gatewayMetricReader(t, g)

	for _, stream := range []bool{false, true} {
		rr := postCompletion(t, g, "llama3", stream)
		if rr.Code != http.StatusServiceUnavailable {
			t.Fatalf("stream=%v: status = %d, want 503; body %s", stream, rr.Code, rr.Body.String())
		}
		var resp providers.ErrorResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil || resp.Error.Type != providers.ErrorTypeServiceUnavailable {
			t.Errorf("stream=%v: body = %s, want service_unavailable", stream, rr.Body.String())
		}
		if !strings.Contains(resp.Error.Message, "'llama3'") || strings.Contains(resp.Error.Message, "secret-host") {
			t.Errorf("stream=%v: message %q must name the model and no endpoint", stream, resp.Error.Message)
		}
	}
	if records := usageLogs(t, output); len(records) != 0 {
		t.Errorf("exhausted pool wrote usage: %#v", records)
	}
	if _, found := collectGatewayMetrics(t, reader)["llm_gateway.provider.errors"]; found {
		t.Error("exhausted pool counted as a provider error")
	}
}

func TestModelsListedFromCatalog(t *testing.T) {
	up := newCountingBackend(t, "discovered")
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := "http://" + l.Addr().String()
	l.Close()
	g := catalogGateway(t, nil,
		providers.EndpointOption{Name: "up", BaseURL: up.URL},
		providers.EndpointOption{Name: "down", BaseURL: dead, Models: []string{"declared-down"}},
	)
	g.keyStore = mustKeyStore(t, []keys.EntryConfig{{Name: "agent", Key: "sk-gw-test"}})
	t.Cleanup(func() { g.keyStore.Close() })
	before := up.requests.Load()

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer sk-gw-test")
	rr := httptest.NewRecorder()
	g.newHandler().ServeHTTP(rr, req)
	var resp providers.ModelsResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	ids := map[string]providers.Model{}
	for _, m := range resp.Data {
		ids[m.ID] = m
	}
	if _, ok := ids["discovered"]; !ok {
		t.Errorf("models %v lack the discovered model", resp.Data)
	}
	if m, ok := ids["declared-down"]; !ok || m.OwnedBy != "local" || m.Object != "model" {
		t.Errorf("models %v lack the unservable declared model as the gateway's own entry", resp.Data)
	}
	if after := up.requests.Load(); after != before {
		t.Errorf("/v1/models made %d requests to an endpoint between probes", after-before)
	}
}
