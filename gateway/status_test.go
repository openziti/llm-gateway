package gateway

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/michaelquigley/df/dd"
	"github.com/openziti/llm-gateway/build"
	"github.com/openziti/llm-gateway/harness"
	"github.com/openziti/llm-gateway/keys"
	"github.com/openziti/llm-gateway/providers"
	"github.com/openziti/llm-gateway/status"
)

func getStatus(t *testing.T, g *Gateway, target, key string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, target, nil)
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	rr := httptest.NewRecorder()
	g.newHandler().ServeHTTP(rr, r)
	return rr
}

// wireBody asserts a 200 and decodes the body generically, as the wire
// carries it.
func wireBody(t *testing.T, rr *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d; body %s", rr.Code, rr.Body.String())
	}
	if ct := rr.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("content type = %q", ct)
	}
	var body map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not JSON: %v; %s", err, rr.Body.String())
	}
	return body
}

func postAs(t *testing.T, g *Gateway, key, model string, stream bool) *httptest.ResponseRecorder {
	t.Helper()
	body := `{"model":"` + model + `","messages":[{"role":"user","content":"hi"}],"stream":` + map[bool]string{true: "true", false: "false"}[stream] + `}`
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+key)
	rr := httptest.NewRecorder()
	g.newHandler().ServeHTTP(rr, r)
	return rr
}

func withKeys(t *testing.T, g *Gateway, entries ...keys.EntryConfig) *Gateway {
	t.Helper()
	g.keyStore = mustKeyStore(t, entries)
	t.Cleanup(func() { g.keyStore.Close() })
	return g
}

func TestStatusGates(t *testing.T) {
	g := withKeys(t, catalogGateway(t, nil),
		keys.EntryConfig{Name: "guest", Key: "sk-consumer"},
		keys.EntryConfig{Name: "watcher", Key: "sk-reader", Level: "read-only"},
		keys.EntryConfig{Name: "michael", Key: "sk-owner", Level: "root"},
	)
	open := catalogGateway(t, nil)
	routes := []string{statusSnapshotPath, statusWindowPath, statusRequestsPath}
	needs := []string{"read-only", "read-only", "root"}

	for _, tt := range []struct {
		name string
		g    *Gateway
		key  string
		want []int
	}{
		{"consumer", g, "sk-consumer", []int{403, 403, 403}},
		{"read-only", g, "sk-reader", []int{200, 200, 403}},
		{"root", g, "sk-owner", []int{200, 200, 200}},
		{"no key", g, "", []int{401, 401, 401}},
		{"keys disabled", open, "", []int{200, 200, 403}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for i, route := range routes {
				rr := getStatus(t, tt.g, route, tt.key)
				if rr.Code != tt.want[i] {
					t.Errorf("%s = %d, want %d; body %s", route, rr.Code, tt.want[i], rr.Body.String())
					continue
				}
				if rr.Code == http.StatusForbidden {
					apiErr := assertRefusal(t, rr, http.StatusForbidden, providers.ErrorTypePermission)
					if !strings.Contains(apiErr.Message, "needs '"+needs[i]+"'") {
						t.Errorf("%s 403 = %q, want it to name the level needed, '%s'", route, apiErr.Message, needs[i])
					}
				}
			}
		})
	}

	t.Run("wrong method", func(t *testing.T) {
		for _, route := range routes {
			rr := httptest.NewRecorder()
			open.newHandler().ServeHTTP(rr, httptest.NewRequest(http.MethodPost, route, nil))
			assertRefusal(t, rr, http.StatusMethodNotAllowed, providers.ErrorTypeInvalidRequest)
		}
	})
}

func TestWhoAmI(t *testing.T) {
	version, hash := build.Version, build.Hash
	build.Version, build.Hash = "v9.8.7", "abc1234"
	t.Cleanup(func() { build.Version, build.Hash = version, hash })

	hosted := map[providers.ProviderType]providers.Provider{
		providers.ProviderOpenAI:    &failingProvider{t: t, models: hostedListing("gpt-4o", "gpt-5")},
		providers.ProviderAnthropic: &failingProvider{t: t, models: hostedListing("claude-x")},
	}
	endpoints := []providers.EndpointOption{
		{Name: "down", BaseURL: deadURL(t), Models: []string{"llama3"}}, // not servable, and still the key's to use
		{Name: "spare", BaseURL: deadURL(t), Models: []string{"qwen3"}},
	}
	all := []string{"llama3", "qwen3", "gpt-4o", "gpt-5", "claude-x"}
	g := withKeys(t, catalogGateway(t, hosted, endpoints...),
		keys.EntryConfig{Name: "guest", Key: "sk-guest", AllowedModels: []string{"llama*", "gpt-4o"}},
		keys.EntryConfig{Name: "nobody", Key: "sk-nobody", AllowedModels: []string{"no-such-model"}},
		keys.EntryConfig{Name: "watcher", Key: "sk-reader", Level: "read-only"},
		keys.EntryConfig{Name: "michael", Key: "sk-owner", Level: "root"},
	)
	open := catalogGateway(t, hosted, endpoints...)

	for _, tt := range []struct {
		name string
		g    *Gateway
		key  string
		want status.WhoAmI
	}{
		{"restricted consumer", g, "sk-guest", status.WhoAmI{Name: "guest", Level: "consumer", Models: []string{"llama3", "gpt-4o"}}},
		{"consumer allowed nothing", g, "sk-nobody", status.WhoAmI{Name: "nobody", Level: "consumer", Models: []string{}}},
		{"read-only", g, "sk-reader", status.WhoAmI{Name: "watcher", Level: "read-only", Models: all}},
		{"root", g, "sk-owner", status.WhoAmI{Name: "michael", Level: "root", Models: all}},
		{"keys disabled", open, "", status.WhoAmI{Level: "read-only", Models: all}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rr := getStatus(t, tt.g, statusWhoAmIPath, tt.key)
			if models, ok := wireBody(t, rr)["models"].([]any); !ok {
				t.Errorf("models = %v on the wire, want a list", models)
			}
			var got status.WhoAmI
			if err := dd.BindJSON(&got, rr.Body.Bytes()); err != nil {
				t.Fatal(err)
			}
			tt.want.Version, tt.want.Hash = "v9.8.7", "abc1234"
			slices.Sort(got.Models)
			slices.Sort(tt.want.Models)
			if got.Name != tt.want.Name || got.Level != tt.want.Level || !slices.Equal(got.Models, tt.want.Models) ||
				got.Version != tt.want.Version || got.Hash != tt.want.Hash {
				t.Errorf("whoami = %+v, want %+v", got, tt.want)
			}
		})
	}

	for _, key := range []string{"", "sk-unknown"} {
		assertRefusal(t, getStatus(t, g, statusWhoAmIPath, key), http.StatusUnauthorized, providers.ErrorTypeAuthentication)
	}
	rr := httptest.NewRecorder()
	open.newHandler().ServeHTTP(rr, httptest.NewRequest(http.MethodPost, statusWhoAmIPath, nil))
	assertRefusal(t, rr, http.StatusMethodNotAllowed, providers.ErrorTypeInvalidRequest)
}

// a key's name reaches the hub's history through its traffic, so a read-only
// body that carried it anywhere would fail here. the feed, root's alone,
// carries it, which is what shows the fixture has something to leak.
func TestNoKeyNamesBelowRoot(t *testing.T) {
	const secret = "alice-secret-name"
	backend := providerBackend(t, &stubChatProvider{resp: &providers.ChatCompletionResponse{ID: "chatcmpl-1",
		Usage: &providers.Usage{PromptTokens: 3, CompletionTokens: 4, TotalTokens: 7}}})
	g := withKeys(t, catalogGateway(t, nil, providers.EndpointOption{Name: "box", BaseURL: backend.URL, Models: []string{"llama3"}}),
		keys.EntryConfig{Name: secret, Key: "sk-alice"},
		keys.EntryConfig{Name: "watcher", Key: "sk-reader", Level: "read-only"},
		keys.EntryConfig{Name: "michael", Key: "sk-owner", Level: "root"},
	)
	if rr := postAs(t, g, "sk-alice", "llama3", false); rr.Code != http.StatusOK {
		t.Fatalf("completion = %d; %s", rr.Code, rr.Body.String())
	}
	if rr := postAs(t, g, "sk-alice", "qwen3.8-27", false); rr.Code != http.StatusNotFound {
		t.Fatalf("refusal = %d; %s", rr.Code, rr.Body.String())
	}

	for _, route := range []string{statusSnapshotPath, statusWindowPath} {
		for _, key := range []string{"sk-reader", "sk-owner"} {
			rr := getStatus(t, g, route, key)
			wireBody(t, rr)
			if strings.Contains(rr.Body.String(), secret) {
				t.Errorf("%s read with %s carries the key name: %s", route, key, rr.Body.String())
			}
		}
	}
	if rr := getStatus(t, g, statusRequestsPath, "sk-owner"); !strings.Contains(rr.Body.String(), secret) {
		t.Fatalf("the feed does not name the key; the fixture proves nothing: %s", rr.Body.String())
	}
}

// the serving endpoint is known to the hub, and a completion's body does not
// carry it or any field naming it.
func TestFrontDoorCarriesNoEndpoint(t *testing.T) {
	const name = "box-front-door"
	for _, stream := range []bool{false, true} {
		var provider providers.Provider = &stubChatProvider{resp: &providers.ChatCompletionResponse{ID: "chatcmpl-1"}}
		if stream {
			provider = &stubStreamProvider{events: []providers.StreamEvent{
				{Chunk: &providers.StreamChunk{ID: "chatcmpl-1", Choices: []providers.Choice{{Delta: &providers.Delta{Content: "hi"}}}}},
				{Done: true},
			}}
		}
		g := catalogGateway(t, nil, providers.EndpointOption{Name: name, BaseURL: providerBackend(t, provider).URL, Models: []string{"llama3"}})
		rr := postCompletion(t, g, "llama3", stream)
		if rr.Code != http.StatusOK {
			t.Fatalf("stream=%v: status = %d; %s", stream, rr.Code, rr.Body.String())
		}
		if body := rr.Body.String(); strings.Contains(body, name) || strings.Contains(body, `"endpoint"`) {
			t.Errorf("stream=%v: completion body carries the endpoint: %s", stream, body)
		}
		if page, _ := g.feed.read("", 1); len(page.entries) != 1 || page.entries[0].rec.endpoint != name {
			t.Fatalf("stream=%v: the hub did not record '%s' as serving; the fixture proves nothing", stream, name)
		}
	}
}

func TestSnapshot(t *testing.T) {
	declared := newCountingBackend(t, "m", "x")
	discovered := newCountingBackend(t, "d")
	g := catalogGateway(t, map[providers.ProviderType]providers.Provider{
		providers.ProviderOpenAI:    &failingProvider{t: t, models: hostedListing("gpt-4o")},
		providers.ProviderAnthropic: &failingProvider{t: t, listErr: errUnreachable},
	},
		providers.EndpointOption{Name: "declared", BaseURL: declared.URL, Models: []string{"m", "y"}},
		providers.EndpointOption{Name: "discovered", BaseURL: discovered.URL},
		providers.EndpointOption{Name: "down", BaseURL: deadURL(t), Models: []string{"m"}},
	)
	g.startedAt = historyBase
	g.now = func() time.Time { return historyBase.Add(90 * time.Second) }
	g.inFlight.Add(2)

	rr := getStatus(t, g, statusSnapshotPath, "")
	raw := wireBody(t, rr)
	var s status.Snapshot
	if err := dd.BindJSON(&s, rr.Body.Bytes()); err != nil {
		t.Fatal(err)
	}

	if s.Version != build.String() || s.Boot != g.feed.boot || !s.StartedAt.Equal(historyBase) || s.UptimeS != 90 || s.InFlight != 2 {
		t.Errorf("header = %q %q %v %v %v", s.Version, s.Boot, s.StartedAt, s.UptimeS, s.InFlight)
	}

	if len(s.Endpoints) != 3 {
		t.Fatalf("endpoints = %+v", s.Endpoints)
	}
	for i, want := range []struct {
		name, state, source, models string
		mismatch                    *status.Mismatch
	}{
		{"declared", "healthy", "declared", "[m y]", &status.Mismatch{Missing: []string{"y"}, Extra: []string{"x"}}},
		{"discovered", "healthy", "discovered", "[d]", nil},
		{"down", "unhealthy", "declared", "[m]", nil}, // down since boot: nothing to compare
	} {
		ep := s.Endpoints[i]
		if ep.Name != want.name || ep.State != want.state || ep.ModelsSource != want.source || strings.Join(ep.Models, " ") != strings.Trim(want.models, "[]") {
			t.Errorf("endpoint %d = %+v, want %+v", i, ep, want)
		}
		if (ep.Mismatch == nil) != (want.mismatch == nil) ||
			(ep.Mismatch != nil && (strings.Join(ep.Mismatch.Missing, ",") != strings.Join(want.mismatch.Missing, ",") ||
				strings.Join(ep.Mismatch.Extra, ",") != strings.Join(want.mismatch.Extra, ","))) {
			t.Errorf("endpoint %s mismatch = %+v, want %+v", ep.Name, ep.Mismatch, want.mismatch)
		}
		if ep.ProbedAt == nil || ep.ProbeS == nil {
			t.Errorf("endpoint %s has no probe; every endpoint is probed at boot", ep.Name)
		}
	}
	if _, found := raw["endpoints"].([]any)[2].(map[string]any)["mismatch"]; found {
		t.Error("an endpoint with no mismatch carries the key")
	}

	models := map[string]status.Model{}
	for _, m := range s.Models {
		models[m.ID] = m
	}
	if len(s.Models) != 3 || s.Models[0].ID != "m" ||
		strings.Join(models["m"].Pool, ",") != "declared,down" || !models["m"].Servable ||
		strings.Join(models["d"].Pool, ",") != "discovered" || models["x"].ID != "" {
		t.Errorf("models = %+v, want m (declared, down), y, d, and no listed-only x", s.Models)
	}

	if len(s.Hosted) != 2 ||
		s.Hosted[0].Provider != "openai" || s.Hosted[0].State != "available" || s.Hosted[0].FetchedAt == nil || s.Hosted[0].Models != 1 ||
		s.Hosted[1].Provider != "anthropic" || s.Hosted[1].State != "unavailable" || s.Hosted[1].FetchedAt != nil {
		t.Errorf("hosted = %+v", s.Hosted)
	}
}

var errUnreachable = &providers.APIError{Message: "unreachable", Type: providers.ErrorTypeServer}

// alternatingUsage reports usage on every other completion, starting with the
// first.
type alternatingUsage struct {
	stubChatProvider
	calls atomic.Int64
}

func (p *alternatingUsage) ChatCompletion(_ context.Context, _ *providers.ChatCompletionRequest) (*providers.ChatCompletionResponse, error) {
	resp := &providers.ChatCompletionResponse{ID: "chatcmpl-1"}
	if p.calls.Add(1)%2 == 1 {
		resp.Usage = &providers.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}
	}
	return resp, nil
}

// stage 3 asserted these on window.read(); here they are asserted on what the
// route serializes.
func TestWindowAtTheWire(t *testing.T) {
	clock := &manualClock{now: historyBase}
	g := catalogGateway(t, nil, providers.EndpointOption{Name: "box", BaseURL: providerBackend(t, &alternatingUsage{}).URL, Models: []string{"llama3"}})
	g.now = clock.Now
	g.window.now = clock.Now

	for range 2 {
		if rr := postCompletion(t, g, "llama3", false); rr.Code != http.StatusOK {
			t.Fatalf("completion = %d; %s", rr.Code, rr.Body.String())
		}
	}
	postCompletion(t, g, "qwen3.8-27", false)

	w := wireBody(t, getStatus(t, g, statusWindowPath, ""))
	if w["bucket_s"] != 60.0 {
		t.Errorf("bucket_s = %v", w["bucket_s"])
	}
	models := w["models"].([]any)
	if len(models) != 1 {
		t.Fatalf("models = %v", models)
	}
	b := models[0].(map[string]any)["buckets"].([]any)[0].(map[string]any)
	if b["requests"] != 2.0 || b["usage_count"] != 1.0 || b["prompt_tokens"] != 10.0 || b["completion_tokens"] != 5.0 {
		t.Errorf("bucket = %v, want 2 requests, usage_count 1, and only the first one's tokens", b)
	}
	if eps := w["endpoints"].([]any); len(eps) != 1 || eps[0].(map[string]any)["name"] != "box" {
		t.Errorf("endpoints = %v", eps)
	}
	refusals := w["refusals"].([]any)
	if len(refusals) != 1 || refusals[0].(map[string]any)["by_reason"].(map[string]any)["not_found"] != 1.0 {
		t.Errorf("refusals = %v", refusals)
	}
	if recent := w["recent"].([]any); len(recent) != 1 || recent[0].(map[string]any)["model"] != "qwen3.8-27" {
		t.Errorf("recent = %v", recent)
	}

	clock.set(historyBase.Add(time.Hour))
	w = wireBody(t, getStatus(t, g, statusWindowPath, ""))
	for _, name := range []string{"models", "endpoints", "refusals"} {
		if list, ok := w[name].([]any); !ok || len(list) != 0 {
			t.Errorf("%s = %v an hour later, want an empty list", name, w[name])
		}
	}
}

// stage 3 asserted positions on requestFeed.read and errBadPosition; here they
// are asserted on the route, with the absent timing checked on the entry.
func TestRequestFeedAtTheWire(t *testing.T) {
	plain := providerBackend(t, &stubChatProvider{resp: &providers.ChatCompletionResponse{ID: "chatcmpl-plain"}})
	stream := providerBackend(t, &stubStreamProvider{events: []providers.StreamEvent{
		{Chunk: &providers.StreamChunk{ID: "chatcmpl-stream", Choices: []providers.Choice{{Delta: &providers.Delta{Content: "hi"}}}}},
		{Usage: &providers.Usage{PromptTokens: 2, CompletionTokens: 6, TotalTokens: 8}},
		{Done: true},
	}})
	g := withKeys(t, catalogGateway(t, nil,
		providers.EndpointOption{Name: "plain", BaseURL: plain.URL, Models: []string{"llama3"}},
		providers.EndpointOption{Name: "streamer", BaseURL: stream.URL, Models: []string{"streamed"}},
	), keys.EntryConfig{Name: "michael", Key: "sk-owner", Level: "root"})
	if rr := postAs(t, g, "sk-owner", "llama3", false); rr.Code != http.StatusOK {
		t.Fatalf("plain = %d; %s", rr.Code, rr.Body.String())
	}
	if rr := postAs(t, g, "sk-owner", "streamed", true); rr.Code != http.StatusOK {
		t.Fatalf("streamed = %d; %s", rr.Code, rr.Body.String())
	}

	page := wireBody(t, getStatus(t, g, statusRequestsPath, "sk-owner"))
	requests := page["requests"].([]any)
	if len(requests) != 2 || page["gap"] != false {
		t.Fatalf("page = %v", page)
	}
	first, second := requests[0].(map[string]any), requests[1].(map[string]any)
	if first["completion_id"] != "chatcmpl-plain" || first["endpoint"] != "plain" || first["key"] != "michael" || first["usage_reported"] != false {
		t.Errorf("first entry = %v", first)
	}
	for _, absent := range []string{"ttft_s", "tokens_per_s", "prompt_tokens", "completion_tokens", "total_tokens"} {
		if v, found := first[absent]; found {
			t.Errorf("non-streamed entry without usage carries %s=%v", absent, v)
		}
	}
	for _, present := range []string{"ttft_s", "tokens_per_s", "prompt_tokens"} {
		if _, found := second[present]; !found {
			t.Errorf("streamed entry with usage lacks %s: %v", present, second)
		}
	}

	next := page["next"].(string)
	page = wireBody(t, getStatus(t, g, statusRequestsPath+"?after="+next, "sk-owner"))
	if len(page["requests"].([]any)) != 0 || page["gap"] != false || page["next"] != next {
		t.Errorf("after the newest = %v, want nothing new at the same position", page)
	}

	page = wireBody(t, getStatus(t, g, statusRequestsPath+"?after=zzzzzzzz-1", "sk-owner"))
	if page["gap"] != true || len(page["requests"].([]any)) != 2 {
		t.Errorf("foreign boot = %v, want a gap from the oldest held", page)
	}

	page = wireBody(t, getStatus(t, g, statusRequestsPath+"?limit=1", "sk-owner"))
	if requests := page["requests"].([]any); len(requests) != 1 || requests[0].(map[string]any)["model"] != "streamed" {
		t.Errorf("limit=1 = %v, want the newest", page)
	}
	wireBody(t, getStatus(t, g, statusRequestsPath+"?limit=5000", "sk-owner")) // clamped, not refused

	for _, bad := range []string{"?after=nonsense", "?after=abc-x", "?limit=0", "?limit=ten"} {
		assertRefusal(t, getStatus(t, g, statusRequestsPath+bad, "sk-owner"), http.StatusBadRequest, providers.ErrorTypeInvalidRequest)
	}
}

// the package's tests run off utc wherever they are run, so a time that reaches
// the wire unconverted shows.
func TestMain(m *testing.M) {
	time.Local = time.FixedZone("off-utc", -5*60*60)
	os.Exit(m.Run())
}

func TestEveryStatusTimeIsUTC(t *testing.T) {
	local := historyBase.In(time.Local)
	claim := claimOn0(harness.ClaimPending, local)
	claim.GraceUntil = &local
	engine := qwen(harness.Running, local)
	engine.LastChange = &harness.Change{When: local, Verb: "start"}
	f := newFakeHarness(t, harness.State{
		GPUs:    []harness.GPU{{Index: 0, MemoryUsedMiB: ref(int64(1)), MemoryTotalMiB: ref(int64(2)), OtherMiB: ref(int64(1)), UtilizationPct: ref(1.0)}},
		Engines: []harness.Engine{engine}, Claims: []harness.Claim{claim},
	})
	g := catalogGateway(t, map[providers.ProviderType]providers.Provider{providers.ProviderOpenAI: &failingProvider{t: t, models: []providers.Model{{ID: "gpt"}}}},
		serving("box-ep", providerBackend(t, &alternatingUsage{}).URL), providers.EndpointOption{Name: "spare", BaseURL: "http://127.0.0.1:1"})
	g.startedAt = time.Now()
	withKeys(t, g, keys.EntryConfig{Name: "michael", Key: "sk-owner", Level: "root"})
	if rr := postAs(t, g, "sk-owner", "m", false); rr.Code != http.StatusOK {
		t.Fatalf("completion = %d; %s", rr.Code, rr.Body.String())
	}
	postAs(t, g, "sk-owner", "no-such-model", false)
	g.harnesses = &harnessSet{catalog: g.catalog, now: g.clock, sample: g.window.recordGPU}
	g.harnesses.poll(t.Context(), g.harnesses.add("box", harness.NewClient(f.URL, testHarnessToken, &http.Client{Timeout: 5 * time.Second}), qwenLink))

	postControl(t, g, "/gateway/v1/hosts/box/gpus/1/release", "sk-owner", ``)

	found := make(map[string]bool)
	var walk func(path string, value any)
	walk = func(path string, value any) {
		switch value := value.(type) {
		case map[string]any:
			for name, field := range value {
				walk(path+"."+name, field)
			}
		case []any:
			for _, item := range value {
				walk(path, item)
			}
		case string:
			if _, err := time.Parse(time.RFC3339Nano, value); err == nil {
				found[path] = true
				if !strings.HasSuffix(value, "Z") {
					t.Errorf("%s = %s, want utc", path, value)
				}
			}
		}
	}
	for _, route := range []string{statusSnapshotPath, statusWindowPath, statusRequestsPath, controlActionsPath} {
		walk(strings.TrimPrefix(route, "/gateway/v1/"), wireBody(t, getStatus(t, g, route, "sk-owner")))
	}
	want := []string{
		"actions.actions.at", "requests.requests.at", "snapshot.endpoints.probed_at", "snapshot.hosted.fetched_at", "snapshot.hosts.claims.grace_until",
		"snapshot.hosts.claims.since", "snapshot.hosts.engines.last_change.when", "snapshot.hosts.engines.since",
		"snapshot.hosts.polled_at", "snapshot.started_at", "window.endpoints.buckets.start", "window.gpus.buckets.start",
		"window.health.at", "window.models.buckets.start", "window.recent.at", "window.refusals.start",
	}
	if got := slices.Sorted(maps.Keys(found)); !slices.Equal(got, want) {
		t.Errorf("times on the wire = %q, want %q", got, want)
	}
}
