package gateway

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/michaelquigley/df/dd"
	"github.com/openziti/llm-gateway/harness"
	"github.com/openziti/llm-gateway/keys"
	"github.com/openziti/llm-gateway/providers"
	"github.com/openziti/llm-gateway/status"
)

const testHarnessToken = "harness-token"

// fakeHarness plays a host's harness: it answers with the state a test gives
// it, and an idle report stops the engines named, as the real one does. so do a
// start, a stop, a claim, and a release, unless the test has them fail.
type fakeHarness struct {
	*httptest.Server
	mu     sync.Mutex
	state  harness.State
	idle   []harness.IdleReport
	ignore bool          // accept an idle report and stop nothing
	verbs  []string      // every other verb it was given, with who asked and why
	fail   string        // refuse every other verb with a 500 saying this
	hang   chan struct{} // while set, every request waits on it
}

func newFakeHarness(t *testing.T, state harness.State) *fakeHarness {
	t.Helper()
	f := &fakeHarness{state: state}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		hang := f.hang
		f.mu.Unlock()
		if hang != nil {
			io.Copy(io.Discard, r.Body) // the server sees a client leave only once its body is read
			select {
			case <-hang:
			case <-r.Context().Done():
			}
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+testHarnessToken {
			providers.WriteError(w, providers.ErrUnauthorized, http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.Method + " " + r.URL.Path {
		case "GET /harness/v1/state":
			if err := dd.UnbindJSONWriter(f.state, w); err != nil {
				t.Error(err)
			}
		case "POST /harness/v1/gpus/0/idle":
			report, err := dd.NewJSONReader[harness.IdleReport](r.Body, dd.Strict())
			if err != nil {
				t.Error(err)
				return
			}
			f.idle = append(f.idle, *report)
			if !f.ignore {
				f.stop(report.Engines)
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			if r.Method != http.MethodPost || !f.verb(t, w, r) {
				t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			}
		}
	}))
	t.Cleanup(f.Close)
	return f
}

// verb answers a start or stop of qwen, or a claim or release of gpu 0. the
// caller holds mu.
func (f *fakeHarness) verb(t *testing.T, w http.ResponseWriter, r *http.Request) bool {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		t.Error(err)
	}
	var action harness.EngineAction
	var claim harness.ClaimRequest
	path := strings.TrimPrefix(r.URL.Path, "/harness/v1/")
	if path == "gpus/0/claim" {
		err = dd.BindJSON(&claim, body, dd.Strict())
		action = harness.EngineAction{By: claim.By, Why: claim.Note}
	} else {
		err = dd.BindJSON(&action, body, dd.Strict())
	}
	if err != nil {
		t.Errorf("%s: %v", path, err)
	}
	f.verbs = append(f.verbs, strings.TrimSpace(path+" by "+action.By+" "+action.Why))
	if f.fail != "" {
		providers.WriteError(w, providers.ErrProviderError(f.fail), http.StatusInternalServerError)
		return true
	}
	now := time.Now()
	set := func(state harness.RunState) {
		f.state.Engines = slices.Clone(f.state.Engines)
		f.state.Engines[0].State, f.state.Engines[0].Since = state, &now
	}
	switch path {
	case "engines/qwen/start":
		if len(f.state.Claims) > 0 {
			providers.WriteError(w, providers.NewAPIError("gpu 0 is claimed by \"alice\" since noon", providers.ErrorTypeInvalidRequest), http.StatusConflict)
			return true
		}
		set(harness.Running)
		w.WriteHeader(http.StatusNoContent)
	case "engines/qwen/stop":
		set(harness.Stopped)
		w.WriteHeader(http.StatusNoContent)
	case "gpus/0/claim":
		f.state.Claims = []harness.Claim{{GPU: 0, State: harness.ClaimPending, Since: now, By: claim.By, Note: claim.Note}}
		dd.UnbindJSONWriter(f.state, w)
	case "gpus/0/release":
		f.state.Claims = nil
		set(harness.Running)
		dd.UnbindJSONWriter(f.state, w)
	default:
		return false
	}
	return true
}

func (f *fakeHarness) given() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.verbs)
}

// stop claims the named engines, and holds the claims once none is running.
func (f *fakeHarness) stop(names []string) {
	running := false
	for i := range f.state.Engines {
		engine := &f.state.Engines[i]
		if slices.Contains(names, engine.Name) {
			engine.State = harness.Claimed
		}
		running = running || engine.State == harness.Running
	}
	if !running {
		for i := range f.state.Claims {
			f.state.Claims[i].State = harness.ClaimHeld
		}
	}
}

func (f *fakeHarness) change(edit func(*harness.State)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	edit(&f.state)
}

func (f *fakeHarness) hangAll() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hang = make(chan struct{})
}

func (f *fakeHarness) reports() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var names []string
	for _, report := range f.idle {
		names = append(names, report.Engines...)
	}
	return names
}

// engineBackend is a local endpoint whose listing a test can fail, counting the
// completions it receives.
type engineBackend struct {
	*httptest.Server
	down  atomic.Bool
	chats atomic.Int64
}

func newEngineBackend(t *testing.T) *engineBackend {
	t.Helper()
	b := &engineBackend{}
	b.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" && r.URL.Path != "/v1/chat/completions" || b.down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.URL.Path == "/v1/models" {
			io.WriteString(w, `{"object":"list","data":[{"id":"m","object":"model"}]}`)
			return
		}
		b.chats.Add(1)
		io.WriteString(w, `{"id":"chatcmpl-1","object":"chat.completion","choices":[]}`)
	}))
	t.Cleanup(b.Close)
	return b
}

func serving(name, url string) providers.EndpointOption {
	return providers.EndpointOption{Name: name, BaseURL: url, Models: []string{"m"}}
}

// hostGateway is a gateway with one harness, 'box', whose polls and reports the
// test drives by hand.
func hostGateway(t *testing.T, f *fakeHarness, links []engineLink, opts ...providers.EndpointOption) (*Gateway, *harnessHost) {
	t.Helper()
	g := catalogGateway(t, nil, opts...)
	g.harnesses = &harnessSet{catalog: g.catalog, now: g.clock, sample: g.window.recordGPU}
	client := &http.Client{Timeout: 200 * time.Millisecond} // a hanging harness must not hold the test up
	return g, g.harnesses.add("box", harness.NewClient(f.URL+"/", testHarnessToken, client), links)
}

func (g *Gateway) readSnapshot(t *testing.T, key string) status.Snapshot {
	t.Helper()
	rr := getStatus(t, g, statusSnapshotPath, key)
	wireBody(t, rr)
	var s status.Snapshot
	if err := dd.BindJSON(&s, rr.Body.Bytes()); err != nil {
		t.Fatal(err)
	}
	return s
}

func wantStates(t *testing.T, g *Gateway, endpoint, engine string) {
	t.Helper()
	s := g.readSnapshot(t, "")
	if got := s.Endpoints[0].State; got != endpoint {
		t.Errorf("endpoint = %q, want %q", got, endpoint)
	}
	if got := s.Hosts[0].Engines[0].State; got != engine {
		t.Errorf("engine = %q, want %q", got, engine)
	}
}

func eventually(t *testing.T, what string, met func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !met(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("never happened: %s", what)
		}
	}
}

func ref[T any](v T) *T { return &v }

func qwen(state harness.RunState, since time.Time) harness.Engine {
	return harness.Engine{Name: "qwen", GPUs: []int{0}, State: state, Since: &since}
}

func claimOn0(state harness.ClaimState, since time.Time) harness.Claim {
	return harness.Claim{GPU: 0, State: state, Since: since}
}

var qwenLink = []engineLink{{engine: "qwen", endpoint: "box-ep"}}

func TestHarnessConfig(t *testing.T) {
	const declared = `harnesses:
  - {name: box, base_url: "http://10.0.0.50:8090", token: "${TEST_HARNESS_TOKEN}"}
`
	endpoint := func(link string) string {
		return declared + `providers:
  local:
    endpoints:
      - {name: ep, base_url: "http://10.0.0.50:9000"` + link + `}
`
	}
	t.Setenv("TEST_HARNESS_TOKEN", "expanded")
	for _, tt := range []struct{ name, yaml, wantErr string }{
		{"linked", endpoint(`, models: [m], harness: box, engine: qwen`), ""},
		{"unknown harness", endpoint(`, models: [m], harness: bx, engine: qwen`), "harness 'bx' is not declared"},
		{"only engine", endpoint(`, models: [m], engine: qwen`), ".engine is set but"},
		{"only harness", endpoint(`, models: [m], harness: box`), ".harness is set but"},
		{"no models", endpoint(`, harness: box, engine: qwen`), "must declare its models"},
		{"no name", `harnesses: [{base_url: "http://a", token: t}]`, "harnesses[0].name is required"},
		{"duplicate name", `harnesses: [{name: a, base_url: "http://a", token: t}, {name: a, base_url: "http://b", token: t}]`, "already used by harnesses[0]"},
		{"no token", `harnesses: [{name: a, base_url: "http://a"}]`, "token is required"},
		{"unset token", `harnesses: [{name: a, base_url: "http://a", token: "${TEST_UNSET_TOKEN}"}]`, "harnesses[0].token resolves empty"},
		{"token no request can carry", `harnesses: [{name: a, base_url: "http://a", token: "t\n"}]`, "harnesses[0].token: "},
		{"both transports", `harnesses: [{name: a, base_url: "http://a", zrok_share_token: s, token: t}]`, "exactly one of"},
		{"neither transport", `harnesses: [{name: a, token: t}]`, "exactly one of"},
		{"not a url", `harnesses: [{name: a, base_url: "10.0.0.50:8090", token: t}]`, "must be an absolute HTTP(S) URL"},
		{"ca_cert over http", `harnesses: [{name: a, base_url: "http://a", ca_cert: /ca.pem, token: t}]`, "is not https"},
		{"ca_cert over zrok", `harnesses: [{name: a, zrok_share_token: s, ca_cert: /ca.pem, token: t}]`, "ca_cert cannot be used with"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := LoadConfig(writeTestConfig(t, tt.yaml))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				if links := cfg.engineLinks("box"); cfg.Harnesses[0].Token != "expanded" || len(links) != 1 || links[0] != (engineLink{"qwen", "ep"}) {
					t.Errorf("harnesses = %+v, links = %+v", cfg.Harnesses, links)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("LoadConfig() = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestPublicShareRefusedWithHarnesses(t *testing.T) {
	// no zrok environment here, so asking zrok about a token fails, and the test
	// can never reach the real service.
	t.Setenv("HOME", t.TempDir())
	withShare := func(share *ZrokShareConfig) *Config {
		return &Config{Zrok: &ZrokConfig{Share: share}, Harnesses: []HarnessConfig{{Name: "a", BaseURL: "http://127.0.0.1:1", Token: "t"}}}
	}
	if _, err := New(withShare(&ZrokShareConfig{Enabled: true, Mode: "public"})); err == nil || !strings.Contains(err.Error(), "'public' cannot be used with harnesses") {
		t.Errorf("New() with a public share = %v", err)
	}
	if _, err := New(withShare(&ZrokShareConfig{Enabled: true, Token: "persistent"})); err == nil || !strings.Contains(err.Error(), "zrok.share.token, with harnesses configured") {
		t.Errorf("New() with a share token whose mode cannot be read = %v", err)
	}

	asked := func(mode string) func(string) error {
		return func(token string) error {
			return requirePrivateShare(nil, token, &fakeZrokShareOps{mode: mode})
		}
	}
	attached := withShare(&ZrokShareConfig{Enabled: true, Token: "persistent"})
	if err := attached.refusePublicShare(asked("public")); err == nil || !strings.Contains(err.Error(), "mode is 'public'") {
		t.Errorf("a token naming a public share = %v", err)
	}
	if err := attached.refusePublicShare(asked("private")); err != nil {
		t.Errorf("a token naming a private share = %v", err)
	}
	attached.Harnesses = nil
	if err := attached.refusePublicShare(func(string) error { t.Error("zrok was asked with no harness configured"); return nil }); err != nil {
		t.Error(err)
	}
}

// the hub's zrok branch carries the overlay in the client, like an endpoint's.
func TestHarnessReachedOverZrok(t *testing.T) {
	f := newFakeHarness(t, harness.State{GraceS: 7})
	g := catalogGateway(t, nil)
	g.cfg.Harnesses = []HarnessConfig{{Name: "box", ZrokShareToken: "share", Token: testHarnessToken}}
	g.createAccess = func(label, token string) (*Access, error) {
		if label != "box" || token != "share" {
			t.Errorf("access for %q with %q", label, token)
		}
		return &Access{httpClient: &http.Client{Transport: keySourceRoundTripper(func(r *http.Request) (*http.Response, error) {
			r = r.Clone(r.Context())
			r.URL.Host = strings.TrimPrefix(f.URL, "http://") // the share leads to its harness whatever the url says
			return http.DefaultTransport.RoundTrip(r)
		})}}, nil
	}
	if err := g.initHarnesses(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.harnesses.close)
	eventually(t, "a poll over the share", func() bool { return !g.harnesses.read()[0].down })
}

func TestJoinedStates(t *testing.T) {
	long := time.Now().Add(-time.Hour)
	for _, tt := range []struct {
		name             string
		state            harness.State
		unlinked         bool
		neverUp, wentOff bool // the endpoint: down since boot, or down after a healthy probe
		endpoint, engine string
	}{
		{name: "failed", state: harness.State{Engines: []harness.Engine{qwen(harness.Failed, long)}}, endpoint: "failed", engine: "failed"},
		{name: "stopped", state: harness.State{Engines: []harness.Engine{qwen(harness.Stopped, long)}}, endpoint: "stopped", engine: "stopped"},
		{name: "claimed", state: harness.State{Engines: []harness.Engine{qwen(harness.Claimed, long)}, Claims: []harness.Claim{claimOn0(harness.ClaimHeld, long)}}, endpoint: "claimed", engine: "claimed"},
		{name: "running, no endpoint", state: harness.State{Engines: []harness.Engine{qwen(harness.Running, long)}}, unlinked: true, endpoint: "healthy", engine: "running"},
		{name: "running, no endpoint, claim pending", state: harness.State{Engines: []harness.Engine{qwen(harness.Running, long)}, Claims: []harness.Claim{claimOn0(harness.ClaimPending, long)}}, unlinked: true, endpoint: "healthy", engine: "running"},
		{name: "claim pending", state: harness.State{Engines: []harness.Engine{qwen(harness.Running, long)}, Claims: []harness.Claim{claimOn0(harness.ClaimPending, long)}}, endpoint: "draining", engine: "draining"},
		{name: "claim held", state: harness.State{Engines: []harness.Engine{qwen(harness.Running, long)}, Claims: []harness.Claim{claimOn0(harness.ClaimHeld, long)}}, endpoint: "draining", engine: "draining"},
		{name: "claim on another gpu", state: harness.State{Engines: []harness.Engine{qwen(harness.Running, long)}, Claims: []harness.Claim{{GPU: 1, State: harness.ClaimHeld, Since: long}}}, endpoint: "ready", engine: "ready"},
		{name: "ready", state: harness.State{Engines: []harness.Engine{qwen(harness.Running, long)}}, endpoint: "ready", engine: "ready"},
		{name: "loading", state: harness.State{Engines: []harness.Engine{qwen(harness.Running, long)}}, neverUp: true, endpoint: "loading", engine: "loading"},
		{name: "unresponsive", state: harness.State{Engines: []harness.Engine{qwen(harness.Running, long)}}, wentOff: true, endpoint: "unresponsive", engine: "unresponsive"},
		{name: "unknown to its harness", state: harness.State{}, endpoint: "healthy", engine: "unknown"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			backend := newEngineBackend(t)
			backend.down.Store(tt.neverUp)
			links := qwenLink
			if tt.unlinked {
				links = nil
			}
			g, h := hostGateway(t, newFakeHarness(t, tt.state), links, serving("box-ep", backend.URL))
			if tt.wentOff {
				backend.down.Store(true)
				g.catalog.ProbeNow("box-ep")
				eventually(t, "the failing probe", func() bool { return !g.catalog.Endpoints()[0].Healthy })
			}
			g.harnesses.poll(t.Context(), h)
			wantStates(t, g, tt.endpoint, tt.engine)
			s := g.readSnapshot(t, "")
			if linked := s.Endpoints[0].Engine; linked != map[bool]string{false: "box/qwen"}[tt.unlinked] {
				t.Errorf("endpoint names engine %q", linked)
			}
			if got := s.Hosts[0].Engines[0].Endpoints; len(got) == 1 == tt.unlinked {
				t.Errorf("engine names endpoints %q", got)
			}
		})
	}

	t.Run("unreachable", func(t *testing.T) {
		backend := newEngineBackend(t)
		f := newFakeHarness(t, harness.State{GPUs: []harness.GPU{{Index: 0}}, Engines: []harness.Engine{qwen(harness.Stopped, long)}})
		g, h := hostGateway(t, f, qwenLink, serving("box-ep", backend.URL))
		wantStates(t, g, "healthy", "unknown") // never asked

		g.harnesses.poll(t.Context(), h)
		wantStates(t, g, "stopped", "stopped")
		f.Close()
		g.harnesses.poll(t.Context(), h)
		wantStates(t, g, "healthy", "unknown")
		if host := g.readSnapshot(t, "").Hosts[0]; host.Reachable || host.PolledAt == nil || host.GraceS != nil || len(host.GPUs) != 0 {
			t.Errorf("unreachable host = %+v", host)
		}
		if rr := postCompletion(t, g, "m", false); rr.Code != http.StatusOK {
			t.Errorf("completion = %d; an unreachable harness must put nothing out", rr.Code)
		}
	})

	t.Run("one engine behind two endpoints", func(t *testing.T) {
		up, off := newEngineBackend(t), newEngineBackend(t)
		off.down.Store(true)
		g, h := hostGateway(t, newFakeHarness(t, harness.State{Engines: []harness.Engine{qwen(harness.Running, long)}}),
			[]engineLink{{"qwen", "up"}, {"qwen", "off"}}, serving("up", up.URL), serving("off", off.URL))
		g.harnesses.poll(t.Context(), h)
		wantStates(t, g, "ready", "loading")
	})
}

// the endpoint passed its boot probe, which was an earlier run of the engine.
// it must get nothing until a probe of this run succeeds.
func TestHealthDoesNotCarryIntoTheNextRun(t *testing.T) {
	restarted, other := newEngineBackend(t), newEngineBackend(t)
	f := newFakeHarness(t, harness.State{})
	g, h := hostGateway(t, f, qwenLink, serving("box-ep", restarted.URL), serving("other", other.URL))
	if !g.catalog.Endpoints()[0].Healthy {
		t.Fatal("the endpoint is not healthy from its last run; the fixture proves nothing")
	}
	restarted.down.Store(true)
	f.change(func(s *harness.State) { s.Engines = []harness.Engine{qwen(harness.Running, time.Now())} })

	g.harnesses.poll(t.Context(), h)
	wantStates(t, g, "loading", "loading")
	for range 10 {
		if rr := postCompletion(t, g, "m", false); rr.Code != http.StatusOK {
			t.Fatalf("completion = %d; %s", rr.Code, rr.Body.String())
		}
	}
	if restarted.chats.Load() != 0 || other.chats.Load() != 10 {
		t.Errorf("loading engine received %d of 10", restarted.chats.Load())
	}
	if health := g.window.read().health; len(health) != 1 || health[0].endpoint != "box-ep" || health[0].state != "unhealthy" {
		t.Errorf("window health = %+v, want the one transition", health)
	}

	restarted.down.Store(false)
	eventually(t, "ready", func() bool {
		g.harnesses.poll(t.Context(), h)
		return g.readSnapshot(t, "").Endpoints[0].State == "ready"
	})
	if at := g.catalog.Endpoints()[0].HealthyAt; at.Before(*f.state.Engines[0].Since) {
		t.Errorf("ready on a probe at %v, from before this run", at)
	}
}

func TestHeldClaimKeepsARunningEngineOut(t *testing.T) {
	since := time.Date(2026, 12, 15, 9, 30, 0, 0, time.UTC)
	backend := newEngineBackend(t)
	claim := claimOn0(harness.ClaimHeld, since)
	claim.By, claim.Note, claim.Conflicts = "alice-secret-name", "secret-note", []string{"qwen"}
	g, h := hostGateway(t, newFakeHarness(t, harness.State{Engines: []harness.Engine{qwen(harness.Running, since.Add(time.Minute))}, Claims: []harness.Claim{claim}}),
		qwenLink, serving("box-ep", backend.URL))
	g.harnesses.poll(t.Context(), h)

	for _, stream := range []bool{false, true} {
		rr := postCompletion(t, g, "m", stream)
		apiErr := assertRefusal(t, rr, http.StatusServiceUnavailable, providers.ErrorTypeServiceUnavailable)
		if apiErr.Message != "model 'm' is unavailable: its GPU is claimed since 2026-12-15T09:30:00Z" {
			t.Errorf("stream=%v: message = %q", stream, apiErr.Message)
		}
		for _, secret := range []string{"box", "alice", "secret"} {
			if strings.Contains(rr.Body.String(), secret) {
				t.Errorf("stream=%v: refusal carries %q: %s", stream, secret, rr.Body.String())
			}
		}
	}
	if n := backend.chats.Load(); n != 0 {
		t.Errorf("the engine on the claimed GPU received %d requests", n)
	}
	wantStates(t, g, "draining", "draining")
	s := g.readSnapshot(t, "")
	if s.Models[0].Servable || !slices.Equal(s.Hosts[0].Claims[0].Conflicts, []string{"qwen"}) {
		t.Errorf("models = %+v, claims = %+v", s.Models, s.Hosts[0].Claims)
	}
	if view := g.window.read(); len(view.refusals) != 1 || view.refusals[0].byReason["unavailable"] != 2 || len(view.models) != 0 {
		t.Errorf("refusals = %+v, models = %+v, want two unavailable and no usage", view.refusals, view.models)
	}
}

// the real harness runs here over a systemctl of the test's own, the only
// program on its path, whose unit ends up failed when it is stopped.
func TestAnEngineThatFailsAsItIsStoppedShowsClaimed(t *testing.T) {
	bin := t.TempDir()
	unit := filepath.Join(bin, "unit")
	script := `#!/bin/sh
case "$2" in
show) read -r state < "` + unit + `"; printf 'LoadState=loaded\nActiveState=%s\n' "$state" ;;
stop) echo failed > "` + unit + `" ;;
*) exit 1 ;;
esac
`
	if err := errors.Join(os.WriteFile(unit, []byte("active\n"), 0o600), os.WriteFile(filepath.Join(bin, "systemctl"), []byte(script), 0o700)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("XDG_RUNTIME_DIR", "")
	server, err := harness.NewServer(t.Context(), &harness.Config{Listen: "127.0.0.1:0", Token: testHarnessToken, State: filepath.Join(t.TempDir(), "state.json"),
		Engines: []harness.EngineConfig{{Name: "qwen", GPUs: []int{0}, Systemd: &harness.SystemdConfig{Units: []string{"fake.service"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	ctx, stop := context.WithCancel(t.Context())
	go func() { served <- server.Serve(ctx, listener) }()
	t.Cleanup(func() { stop(); <-served })

	g := catalogGateway(t, nil, serving("box-ep", newEngineBackend(t).URL))
	g.harnesses = &harnessSet{catalog: g.catalog, now: g.clock, sample: g.window.recordGPU}
	url := "http://" + listener.Addr().String()
	h := g.harnesses.add("box", harness.NewClient(url, testHarnessToken, &http.Client{Timeout: 5 * time.Second}), qwenLink)
	g.harnesses.poll(t.Context(), h)
	wantStates(t, g, "ready", "ready")

	r, _ := http.NewRequest(http.MethodPost, url+"/harness/v1/gpus/0/claim", strings.NewReader(`{"grace":"none"}`))
	r.Header.Set("Authorization", "Bearer "+testHarnessToken)
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	eventually(t, "the claim held", func() bool {
		g.harnesses.poll(t.Context(), h)
		claims := g.readSnapshot(t, "").Hosts[0].Claims
		return len(claims) == 1 && claims[0].State == "held"
	})
	if state, _ := os.ReadFile(unit); string(state) != "failed\n" {
		t.Fatalf("the unit is %q, so this shows nothing", state)
	}
	wantStates(t, g, "claimed", "claimed")
}

// the real loops run here. the hub has drained the endpoint for a pending claim
// when the harness stops answering, and inference goes on as if it had none.
func TestInferenceDoesNotWaitOnAHarness(t *testing.T) {
	backend := newEngineBackend(t)
	f := newFakeHarness(t, harness.State{Engines: []harness.Engine{qwen(harness.Running, time.Now().Add(-time.Hour))},
		Claims: []harness.Claim{claimOn0(harness.ClaimPending, time.Now())}})
	f.ignore = true
	g, _ := hostGateway(t, f, qwenLink, serving("box-ep", backend.URL))
	g.harnesses.start()
	t.Cleanup(g.harnesses.close)
	eventually(t, "the drain", func() bool { return postCompletion(t, g, "m", false).Code == http.StatusServiceUnavailable })

	f.hangAll()
	eventually(t, "requests flowing again", func() bool { return postCompletion(t, g, "m", false).Code == http.StatusOK })
	if g.readSnapshot(t, "").Hosts[0].Reachable {
		t.Error("a hanging harness shows as reachable")
	}
	for range 20 {
		began := time.Now()
		if rr := postCompletion(t, g, "m", false); rr.Code != http.StatusOK || time.Since(began) > 150*time.Millisecond {
			t.Fatalf("completion = %d in %s with the harness hanging", rr.Code, time.Since(began))
		}
	}
}

// gatedStream opens its stream, and ends it, when the test says so.
type gatedStream struct {
	stubChatProvider
	entered, open, end chan struct{}
	fail               bool
}

func newGatedStream() *gatedStream {
	return &gatedStream{entered: make(chan struct{}), open: make(chan struct{}), end: make(chan struct{})}
}

func (p *gatedStream) ChatCompletion(context.Context, *providers.ChatCompletionRequest) (*providers.ChatCompletionResponse, error) {
	close(p.entered)
	<-p.end
	return &providers.ChatCompletionResponse{ID: "chatcmpl-1"}, nil
}

func (p *gatedStream) ChatCompletionStream(context.Context, *providers.ChatCompletionRequest) (<-chan providers.StreamEvent, error) {
	close(p.entered)
	<-p.open
	events := make(chan providers.StreamEvent)
	go func() {
		defer close(events)
		events <- providers.StreamEvent{Chunk: &providers.StreamChunk{ID: "chatcmpl-1", Choices: []providers.Choice{{Delta: &providers.Delta{Content: "hi"}}}}}
		<-p.end
		if !p.fail {
			events <- providers.StreamEvent{Done: true}
		}
	}()
	return events, nil
}

func TestCooperatingWithAPendingClaim(t *testing.T) {
	for _, tt := range []struct {
		name   string
		stream bool
		opened bool // the stream's headers and first chunk have arrived
		fail   bool // and it breaks off rather than ending
	}{
		{"a stream held open", true, true, false},
		{"a stream that breaks", true, true, true},
		{"a stream waiting for its headers", true, false, false},
		{"a completion waiting for its answer", false, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			engine := newGatedStream()
			engine.fail = tt.fail
			upstream := providerBackend(t, engine)
			open, end := sync.OnceFunc(func() { close(engine.open) }), sync.OnceFunc(func() { close(engine.end) })
			t.Cleanup(func() { open(); end() }) // so a failure does not leave the backend waiting
			whisper := harness.Engine{Name: "whisper", GPUs: []int{0}, State: harness.Running}
			f := newFakeHarness(t, harness.State{Engines: []harness.Engine{qwen(harness.Running, time.Now().Add(-time.Hour)), whisper}})
			g, h := hostGateway(t, f, qwenLink, serving("box-ep", upstream.URL))
			ctx := t.Context()

			finished := make(chan *httptest.ResponseRecorder, 1)
			go func() { finished <- postCompletion(t, g, "m", tt.stream) }()
			<-engine.entered
			if tt.opened {
				open()
			}
			if n := g.catalog.InFlight("box-ep"); n != 1 {
				t.Fatalf("in flight = %d before any answer, want 1", n)
			}

			f.change(func(s *harness.State) { s.Claims = []harness.Claim{claimOn0(harness.ClaimPending, time.Now())} })
			for range 3 {
				g.harnesses.poll(ctx, h)
				g.harnesses.reportIdle(ctx, h)
			}
			if got := f.reports(); len(got) != 0 {
				t.Fatalf("reported %q idle with a request in flight", got)
			}
			if rr := postCompletion(t, g, "m", false); rr.Code != http.StatusServiceUnavailable || !strings.Contains(rr.Body.String(), "its engine is stopping") {
				t.Errorf("a new request while draining = %d; %s", rr.Code, rr.Body.String())
			}

			open()
			end()
			if rr := <-finished; rr.Code != http.StatusOK {
				t.Errorf("the request in flight = %d; %s", rr.Code, rr.Body.String())
			}
			if n := g.catalog.InFlight("box-ep"); n != 0 {
				t.Errorf("in flight = %d once finished, want 0", n)
			}
			for range 3 {
				g.harnesses.reportIdle(ctx, h)
				g.harnesses.poll(ctx, h)
			}
			if got := f.reports(); !slices.Equal(got, []string{"qwen"}) {
				t.Errorf("reports = %q, want qwen once and whisper, which has no endpoint, never", got)
			}
		})
	}

	t.Run("repeated only when a later poll still shows it running", func(t *testing.T) {
		f := newFakeHarness(t, harness.State{Engines: []harness.Engine{qwen(harness.Running, time.Now().Add(-time.Hour))},
			Claims: []harness.Claim{claimOn0(harness.ClaimPending, time.Now())}})
		f.ignore = true
		g, h := hostGateway(t, f, qwenLink, serving("box-ep", newEngineBackend(t).URL))
		g.harnesses.poll(t.Context(), h)
		for range 5 {
			g.harnesses.reportIdle(t.Context(), h)
		}
		if n := len(f.reports()); n != 1 {
			t.Errorf("%d reports off one poll, want 1", n)
		}
		g.harnesses.poll(t.Context(), h)
		g.harnesses.reportIdle(t.Context(), h)
		if n := len(f.reports()); n != 2 {
			t.Errorf("%d reports after a second poll, want 2", n)
		}
	})
}

// everything here goes through New, over a harness that was holding a claim
// before this hub existed.
func TestNewGatewayFindsAHeldClaim(t *testing.T) {
	since := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	claimed, other := newEngineBackend(t), newEngineBackend(t)
	f := newFakeHarness(t, harness.State{GraceS: 120, GPUs: []harness.GPU{{Index: 0, Name: "fake"}},
		Engines: []harness.Engine{qwen(harness.Claimed, since)}, Claims: []harness.Claim{claimOn0(harness.ClaimHeld, since)}})
	g := bootFromYAML(t, `harnesses:
  - {name: box, base_url: "`+f.URL+`", token: `+testHarnessToken+`}
providers:
  local:
    endpoints:
      - {name: box-ep, base_url: "`+claimed.URL+`", models: [m, only-here], harness: box, engine: qwen}
      - {name: other, base_url: "`+other.URL+`", models: [m]}
`)
	eventually(t, "the first poll", func() bool { return g.readSnapshot(t, "").Hosts[0].Reachable })
	s := g.readSnapshot(t, "")
	host := s.Hosts[0]
	if len(host.Claims) != 1 || host.Claims[0].State != "held" || !host.Claims[0].Since.Equal(since) || *host.GraceS != 120 || host.GPUs[0].Name != "fake" {
		t.Errorf("host = %+v", host)
	}
	if s.Endpoints[0].State != "claimed" || s.Endpoints[1].State != "healthy" || !s.Models[0].Servable || s.Models[1].Servable {
		t.Errorf("endpoints = %+v, models = %+v", s.Endpoints, s.Models)
	}
	for range 10 {
		if rr := postCompletion(t, g, "m", false); rr.Code != http.StatusOK {
			t.Fatalf("completion = %d; %s", rr.Code, rr.Body.String())
		}
	}
	if claimed.chats.Load() != 0 || other.chats.Load() != 10 {
		t.Errorf("claimed engine served %d, other %d", claimed.chats.Load(), other.chats.Load())
	}
	if rr := postCompletion(t, g, "only-here", false); !strings.Contains(rr.Body.String(), "its GPU is claimed since "+since.Format(time.RFC3339)) {
		t.Errorf("only-here = %d; %s", rr.Code, rr.Body.String())
	}
}

func TestNoHostNamesBelowRoot(t *testing.T) {
	secrets := []string{"alice-secret-name", "secret-note", "bob-secret-name", "secret-why"}
	engine := qwen(harness.Stopped, time.Now())
	engine.LastChange = &harness.Change{When: time.Now(), Verb: "stop", EngineAction: harness.EngineAction{By: secrets[2], Why: secrets[3]}}
	claim := claimOn0(harness.ClaimHeld, time.Now())
	claim.By, claim.Note = secrets[0], secrets[1]
	state := harness.State{Engines: []harness.Engine{engine}, Claims: []harness.Claim{claim}}
	entries := []keys.EntryConfig{{Name: "watcher", Key: "sk-reader", Level: "read-only"}, {Name: "michael", Key: "sk-owner", Level: "root"}}

	g, h := hostGateway(t, newFakeHarness(t, state), nil)
	withKeys(t, g, entries...)
	g.harnesses.poll(t.Context(), h)
	open, openHost := hostGateway(t, newFakeHarness(t, state), nil)
	open.harnesses.poll(t.Context(), openHost)

	for _, tt := range []struct {
		name, key string
		g         *Gateway
		want      bool
	}{{"read-only", "sk-reader", g, false}, {"keys disabled", "", open, false}, {"root", "sk-owner", g, true}} {
		rr := getStatus(t, tt.g, statusSnapshotPath, tt.key)
		wireBody(t, rr)
		for _, secret := range secrets {
			if strings.Contains(rr.Body.String(), secret) != tt.want {
				t.Errorf("%s: snapshot carries %q = %v, want %v", tt.name, secret, !tt.want, tt.want)
			}
		}
		if s := tt.g.readSnapshot(t, tt.key); len(s.Hosts[0].Claims) != 1 || s.Hosts[0].Claims[0].Since.IsZero() {
			t.Errorf("%s: claims = %+v, want the claim and its since", tt.name, s.Hosts[0].Claims)
		}
	}
}

func TestWindowGPUs(t *testing.T) {
	clock := &manualClock{now: historyBase}
	f := newFakeHarness(t, harness.State{GPUs: []harness.GPU{
		{Index: 0, MemoryUsedMiB: ref(int64(100)), MemoryTotalMiB: ref(int64(1000)), OtherMiB: ref(int64(40)), UtilizationPct: ref(25.0)},
		{Index: 1}, // no figures
	}})
	g, h := hostGateway(t, f, nil)
	g.now, g.window.now = clock.Now, clock.Now
	g.harnesses.poll(t.Context(), h)
	f.change(func(s *harness.State) { s.GPUs[0].UtilizationPct = ref(75.0) })
	g.harnesses.poll(t.Context(), h)

	w := wireBody(t, getStatus(t, g, statusWindowPath, ""))
	gpus := w["gpus"].([]any)
	if len(gpus) != 1 || gpus[0].(map[string]any)["name"] != "box/0" {
		t.Fatalf("gpus = %v, want box/0 alone", gpus)
	}
	b := gpus[0].(map[string]any)["buckets"].([]any)[0].(map[string]any)
	if b["samples"] != 2.0 || b["utilization_sum"] != 100.0 || b["memory_used_sum"] != 200.0 || b["other_sum"] != 80.0 {
		t.Errorf("bucket = %v", b)
	}
	clock.set(historyBase.Add(time.Hour))
	if _, found := wireBody(t, getStatus(t, g, statusWindowPath, ""))["gpus"]; found {
		t.Error("a series an hour old is still there")
	}
}

func TestUnknownEngineLoggedOnce(t *testing.T) {
	output := captureGatewayLogs(t)
	g, h := hostGateway(t, newFakeHarness(t, harness.State{}), qwenLink, serving("box-ep", newEngineBackend(t).URL))
	for range 3 {
		g.harnesses.poll(t.Context(), h)
	}
	if n := strings.Count(output.String(), "does not declare engine 'qwen'"); n != 1 {
		t.Errorf("logged %d times, want once", n)
	}
}
