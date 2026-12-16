package gateway

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/michaelquigley/df/dd"
	"github.com/openziti/llm-gateway/harness"
	"github.com/openziti/llm-gateway/keys"
	"github.com/openziti/llm-gateway/providers"
	"github.com/openziti/llm-gateway/status"
)

const (
	startQwen   = "/gateway/v1/hosts/box/engines/qwen/start"
	stopQwen    = "/gateway/v1/hosts/box/engines/qwen/stop"
	claimGPU0   = "/gateway/v1/hosts/box/gpus/0/claim"
	releaseGPU0 = "/gateway/v1/hosts/box/gpus/0/release"
)

func postControl(t *testing.T, g *Gateway, path, key, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	rr := httptest.NewRecorder()
	g.newHandler().ServeHTTP(rr, r)
	return rr
}

// controlled is a successful verb's answer.
func controlled(t *testing.T, g *Gateway, path, body string) status.Host {
	t.Helper()
	rr := postControl(t, g, path, "sk-owner", body)
	wireBody(t, rr)
	var host status.Host
	if err := dd.BindJSON(&host, rr.Body.Bytes()); err != nil {
		t.Fatal(err)
	}
	return host
}

func readActions(t *testing.T, g *Gateway) []status.Action {
	t.Helper()
	rr := getStatus(t, g, controlActionsPath, "sk-owner")
	wireBody(t, rr)
	var log status.ActionLog
	if err := dd.BindJSON(&log, rr.Body.Bytes()); err != nil {
		t.Fatal(err)
	}
	return log.Actions
}

// controlGateway is a hostGateway with a root key, michael's, whose harness has
// been polled once: qwen, on gpu 0, running since an hour ago unless the test
// says otherwise.
func controlGateway(t *testing.T, state harness.State, links []engineLink, opts ...providers.EndpointOption) (*Gateway, *harnessHost, *fakeHarness) {
	t.Helper()
	state.GPUs = []harness.GPU{{Index: 0}}
	if state.Engines == nil {
		state.Engines = []harness.Engine{qwen(harness.Running, time.Now().Add(-time.Hour))}
	}
	if state.GraceS == 0 {
		state.GraceS = 3600
	}
	f := newFakeHarness(t, state)
	g, h := hostGateway(t, f, links, opts...)
	withKeys(t, g,
		keys.EntryConfig{Name: "guest", Key: "sk-consumer"},
		keys.EntryConfig{Name: "watcher", Key: "sk-reader", Level: "read-only"},
		keys.EntryConfig{Name: "michael", Key: "sk-owner", Level: "root"},
	)
	g.harnesses.poll(t.Context(), h)
	return g, h, f
}

// tick is one turn of the coordinator, with any stop it began seen through.
func (s *harnessSet) tick(t *testing.T, h *harnessHost) {
	t.Helper()
	s.coordinate(t.Context(), h)
	s.running.Wait()
}

func TestControlGates(t *testing.T) {
	g, _, f := controlGateway(t, harness.State{}, nil)
	open, openHost := hostGateway(t, f, nil)
	open.harnesses.poll(t.Context(), openHost)

	for _, tt := range []struct {
		name, key string
		g         *Gateway
		want      int
	}{
		{"consumer", "sk-consumer", g, http.StatusForbidden},
		{"read-only", "sk-reader", g, http.StatusForbidden},
		{"no key", "", g, http.StatusUnauthorized},
		{"keys disabled", "", open, http.StatusForbidden},
		{"keys disabled, a key given", "sk-owner", open, http.StatusForbidden},
	} {
		answers := map[string]*httptest.ResponseRecorder{"actions": getStatus(t, tt.g, controlActionsPath, tt.key)}
		for _, path := range []string{startQwen, stopQwen, claimGPU0, releaseGPU0} {
			answers[path] = postControl(t, tt.g, path, tt.key, `{}`)
		}
		for path, rr := range answers {
			if rr.Code != tt.want {
				t.Errorf("%s: %s = %d, want %d; %s", tt.name, path, rr.Code, tt.want, rr.Body.String())
			} else if tt.want == http.StatusForbidden {
				if apiErr := assertRefusal(t, rr, tt.want, providers.ErrorTypePermission); !strings.Contains(apiErr.Message, "needs 'root'") {
					t.Errorf("%s: %s = %q, want the level it needs", tt.name, path, apiErr.Message)
				}
			}
		}
	}
	if given := f.given(); len(given) != 0 {
		t.Errorf("the harness was given %q by callers below root", given)
	}
	if actions := readActions(t, g); len(actions) != 0 {
		t.Errorf("actions = %+v, want none of the refused callers'", actions)
	}
	for _, path := range []string{startQwen, stopQwen, claimGPU0, releaseGPU0} {
		assertRefusal(t, getStatus(t, g, path, "sk-owner"), http.StatusMethodNotAllowed, providers.ErrorTypeInvalidRequest)
	}
}

func TestPlainStopDrainsFirst(t *testing.T) {
	for _, tt := range []struct {
		name         string
		graceElapses bool
	}{{"the stream finishes", false}, {"the grace passes", true}} {
		t.Run(tt.name, func(t *testing.T) {
			engine := newGatedStream()
			end := sync.OnceFunc(func() { close(engine.end) })
			close(engine.open)
			upstream := providerBackend(t, engine)
			t.Cleanup(end) // so a failure does not leave the backend waiting
			g, h, f := controlGateway(t, harness.State{GraceS: 30}, qwenLink, serving("box-ep", upstream.URL))
			clock := &manualClock{now: time.Now()}
			g.harnesses.now = clock.Now

			finished := make(chan *httptest.ResponseRecorder, 1)
			go func() { finished <- postAs(t, g, "sk-owner", "m", true) }()
			<-engine.entered

			host := controlled(t, g, stopQwen, `{"why":"testing"}`)
			if host.Name != "box" || host.Engines[0].State != "draining" {
				t.Errorf("answer = %+v, want box with qwen draining", host)
			}
			clock.set(clock.Now().Add(29 * time.Second))
			for range 3 {
				g.harnesses.tick(t, h)
				g.harnesses.poll(t.Context(), h) // which still finds it running
			}
			if given := f.given(); len(given) != 0 {
				t.Fatalf("the harness was given %q with a stream open and the grace not over", given)
			}
			if rr := postAs(t, g, "sk-owner", "m", false); rr.Code != http.StatusServiceUnavailable || !strings.Contains(rr.Body.String(), "its engine is stopping") {
				t.Errorf("a new request while draining = %d; %s", rr.Code, rr.Body.String())
			}
			if actions := readActions(t, g); len(actions) != 1 || actions[0].Outcome != "pending" {
				t.Errorf("actions = %+v, want the one stop pending", actions)
			}

			if tt.graceElapses {
				clock.set(clock.Now().Add(time.Second))
			} else {
				end()
				if rr := <-finished; rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "[DONE]") {
					t.Errorf("the stream in flight = %d; %s", rr.Code, rr.Body.String())
				}
			}
			for range 3 {
				g.harnesses.tick(t, h)
			}
			if given := f.given(); !slices.Equal(given, []string{"engines/qwen/stop by michael testing"}) {
				t.Errorf("the harness was given %q, want the one stop", given)
			}
			if s := g.readSnapshot(t, "sk-owner"); s.Endpoints[0].State != "stopped" {
				t.Errorf("endpoint = %q, want stopped", s.Endpoints[0].State)
			}
			if actions := readActions(t, g); len(actions) != 1 || actions[0].Outcome != "ok" {
				t.Errorf("actions = %+v, want the one stop ok", actions)
			}
		})
	}
}

// the route has answered by the time the harness refuses, so the log is the only
// place the failure can be told. the engine is still up, and goes back to work.
func TestAStopThatFailsAfterTheDrain(t *testing.T) {
	g, h, f := controlGateway(t, harness.State{}, qwenLink, serving("box-ep", newEngineBackend(t).URL))
	f.fail = "Job for unit failed"
	controlled(t, g, stopQwen, ``)
	g.harnesses.tick(t, h)
	actions := readActions(t, g)
	if len(actions) != 1 || actions[0].Outcome != "failed" || actions[0].Error != "Job for unit failed" {
		t.Errorf("actions = %+v, want the stop failed with the harness's reason", actions)
	}
	if s := g.readSnapshot(t, "sk-owner"); s.Endpoints[0].State != "ready" {
		t.Errorf("endpoint = %q, want ready again", s.Endpoints[0].State)
	}
	if rr := postAs(t, g, "sk-owner", "m", false); rr.Code != http.StatusOK {
		t.Errorf("completion = %d; %s", rr.Code, rr.Body.String())
	}
}

// with the harness gone the endpoints are back in rotation, so nothing in flight
// for a moment does not mean drained. the grace still ends it.
func TestAStopWhoseHarnessGoesAway(t *testing.T) {
	g, h, f := controlGateway(t, harness.State{GraceS: 30}, qwenLink, serving("box-ep", newEngineBackend(t).URL))
	clock := &manualClock{now: time.Now()}
	g.harnesses.now = clock.Now
	controlled(t, g, stopQwen, ``)
	f.Close()
	g.harnesses.poll(t.Context(), h)
	g.harnesses.tick(t, h)
	if actions := readActions(t, g); actions[0].Outcome != "pending" {
		t.Errorf("action = %+v before the grace is over, want it pending", actions[0])
	}
	if rr := postAs(t, g, "sk-owner", "m", false); rr.Code != http.StatusOK {
		t.Errorf("completion = %d; an unreachable harness must put nothing out", rr.Code)
	}
	clock.set(clock.Now().Add(30 * time.Second))
	g.harnesses.tick(t, h)
	if actions := readActions(t, g); actions[0].Outcome != "failed" || !strings.Contains(actions[0].Error, "harness 'box' cannot be reached") {
		t.Errorf("action = %+v after the grace, want it failed, naming the harness", actions[0])
	}
}

func TestStopOfAnEngineWithNoEndpoint(t *testing.T) {
	g, h, f := controlGateway(t, harness.State{}, nil)
	if host := controlled(t, g, stopQwen, ``); host.Engines[0].State != "running" {
		t.Errorf("engine = %q; with no endpoint it is never draining", host.Engines[0].State)
	}
	g.harnesses.tick(t, h)
	if given := f.given(); len(given) != 1 {
		t.Errorf("the harness was given %q, want the stop without waiting for the grace", given)
	}
}

// qwen is being stopped when its GPU is claimed. it is the owner's stop that ends
// it, so that the claim does not count it as its own and start it on release.
func TestAStopUnderWayIsNotReportedIdle(t *testing.T) {
	g, h, f := controlGateway(t, harness.State{}, qwenLink, serving("box-ep", newEngineBackend(t).URL))
	controlled(t, g, stopQwen, ``)
	controlled(t, g, claimGPU0, ``)
	g.harnesses.tick(t, h)
	if reports, given := f.reports(), f.given(); len(reports) != 0 || len(given) != 2 {
		t.Errorf("reported idle %q, given %q; want the stop alone", reports, given)
	}
}

func TestControlRefusals(t *testing.T) {
	claimed := harness.State{Engines: []harness.Engine{qwen(harness.Claimed, time.Now())}, Claims: []harness.Claim{claimOn0(harness.ClaimHeld, time.Now())}}
	for _, tt := range []struct {
		name, path, body string
		state            harness.State
		before           func(t *testing.T, g *Gateway, h *harnessHost, f *fakeHarness)
		code             int
		message          string
		asked            int // how many verbs reach the harness
	}{
		{name: "a claim refuses a start", path: startQwen, state: claimed, code: 409, message: `gpu 0 is claimed by "alice" since noon`, asked: 1},
		{name: "a runner that fails", path: startQwen, code: 500, message: "Unit not found", asked: 1,
			before: func(_ *testing.T, _ *Gateway, _ *harnessHost, f *fakeHarness) { f.fail = "Unit not found" }},
		{name: "unknown harness", path: "/gateway/v1/hosts/bax/engines/qwen/start", code: 404, message: "unknown harness 'bax'"},
		{name: "unknown engine to start", path: "/gateway/v1/hosts/box/engines/qwen.service/start", code: 404, message: "no engine 'qwen.service'"},
		{name: "unknown engine to stop", path: "/gateway/v1/hosts/box/engines/..%2Fqwen/stop", code: 404, message: "no engine '../qwen'"},
		{name: "unknown gpu", path: "/gateway/v1/hosts/box/gpus/1/claim", code: 404, message: "no gpu '1'"},
		{name: "a gpu that is not an index", path: "/gateway/v1/hosts/box/gpus/00/release", code: 404, message: "no gpu '00'"},
		{name: "misspelled field", path: claimGPU0, body: `{"grce":"none"}`, code: 400, message: "grce"},
		{name: "not json", path: stopQwen, body: `why not`, code: 400, message: "request body"},
		{name: "a second stop", path: stopQwen, code: 409, message: "engine 'qwen' is already being stopped",
			before: func(t *testing.T, g *Gateway, _ *harnessHost, _ *fakeHarness) { controlled(t, g, stopQwen, ``) }},
		{name: "a start during a stop", path: startQwen, code: 409, message: "engine 'qwen' is already being stopped",
			before: func(t *testing.T, g *Gateway, _ *harnessHost, _ *fakeHarness) { controlled(t, g, stopQwen, ``) }},
		{name: "harness down since a poll", path: claimGPU0, code: 503, message: "harness 'box' cannot be reached",
			before: func(t *testing.T, g *Gateway, h *harnessHost, f *fakeHarness) {
				f.Close()
				g.harnesses.poll(t.Context(), h)
			}},
		{name: "harness gone since a poll", path: startQwen, code: 503, message: "harness 'box' cannot be reached",
			before: func(_ *testing.T, _ *Gateway, _ *harnessHost, f *fakeHarness) { f.Close() }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g, h, f := controlGateway(t, tt.state, qwenLink, serving("box-ep", newEngineBackend(t).URL))
			if tt.before != nil {
				tt.before(t, g, h, f)
			}
			held := len(readActions(t, g))
			rr := postControl(t, g, tt.path, "sk-owner", tt.body)
			var envelope providers.ErrorResponse
			if err := dd.BindJSON(&envelope, rr.Body.Bytes()); err != nil {
				t.Fatal(err)
			}
			if rr.Code != tt.code || !strings.Contains(envelope.Error.Message, tt.message) {
				t.Errorf("answer = %d %q, want %d %q", rr.Code, envelope.Error.Message, tt.code, tt.message)
			}
			if given := f.given(); len(given) != tt.asked {
				t.Errorf("the harness was given %q, want %d verbs", given, tt.asked)
			}
			actions := readActions(t, g)[held:]
			if tt.code == http.StatusBadRequest {
				if len(actions) != 0 {
					t.Errorf("actions = %+v for a request that was never a verb", actions)
				}
				return
			}
			if len(actions) != 1 || actions[0].Outcome != "failed" || actions[0].Error != envelope.Error.Message {
				t.Errorf("actions = %+v, want one entry failed as the caller was told", actions)
			}
		})
	}

	t.Run("a hub with no harness", func(t *testing.T) {
		g := withKeys(t, catalogGateway(t, nil), keys.EntryConfig{Name: "michael", Key: "sk-owner", Level: "root"})
		assertRefusal(t, postControl(t, g, claimGPU0, "sk-owner", ``), http.StatusNotFound, providers.ErrorTypeNotFound)
	})
}

// every verb once through, each answered with the host as it leaves it.
func TestControlEndToEnd(t *testing.T) {
	backend := newEngineBackend(t)
	g, h, f := controlGateway(t, harness.State{}, qwenLink, serving("box-ep", backend.URL))

	controlled(t, g, stopQwen, `{"why":"maintenance"}`)
	g.harnesses.tick(t, h)

	backend.down.Store(true) // it has to load
	if host := controlled(t, g, startQwen, `{"why":"done"}`); host.Engines[0].State != "loading" {
		t.Errorf("after the start, engine = %q, want loading", host.Engines[0].State)
	}
	backend.down.Store(false)
	eventually(t, "ready", func() bool {
		g.harnesses.poll(t.Context(), h)
		return g.readSnapshot(t, "sk-owner").Endpoints[0].State == "ready"
	})

	host := controlled(t, g, claimGPU0, `{"note":"rendering","grace":"none"}`)
	if len(host.Claims) != 1 || host.Claims[0].By == nil || *host.Claims[0].By != "michael" || *host.Claims[0].Note != "rendering" || host.Engines[0].State != "draining" {
		t.Errorf("after the claim, host = %+v", host)
	}
	if rr := postAs(t, g, "sk-owner", "m", false); rr.Code != http.StatusServiceUnavailable {
		t.Errorf("completion on a claimed gpu = %d, with no poll between", rr.Code)
	}
	if rr := postControl(t, g, startQwen, "sk-owner", ``); rr.Code != http.StatusConflict {
		t.Errorf("start on a claimed gpu = %d", rr.Code)
	}
	if host := controlled(t, g, releaseGPU0, ``); len(host.Claims) != 0 || host.Engines[0].State == "draining" {
		t.Errorf("after the release, host = %+v", host)
	}

	want := []string{
		"michael stop box/qwen 'maintenance' ok ",
		"michael start box/qwen 'done' ok ",
		"michael claim box/0 'rendering' ok ",
		`michael start box/qwen '' failed gpu 0 is claimed by "alice" since noon`,
		"michael release box/0 '' ok ",
	}
	var got []string
	for _, a := range readActions(t, g) {
		if a.At.IsZero() {
			t.Errorf("%s %s has no time", a.Verb, a.Target)
		}
		got = append(got, fmt.Sprintf("%s %s %s '%s' %s %s", a.By, a.Verb, a.Target, a.Why, a.Outcome, a.Error))
	}
	if !slices.Equal(got, want) {
		t.Errorf("actions = %q, want %q", got, want)
	}
	if given := f.given(); len(given) != 5 {
		t.Errorf("the harness was given %q", given)
	}
}

// an engine healthy on its last run is restarted through the hub, and nothing
// reaches it on the strength of that run.
func TestAStartedEngineIsProbedBeforeItIsUsed(t *testing.T) {
	backend := newEngineBackend(t)
	g, h, _ := controlGateway(t, harness.State{}, qwenLink, serving("box-ep", backend.URL), serving("other", newEngineBackend(t).URL))
	controlled(t, g, stopQwen, ``)
	g.harnesses.tick(t, h)
	backend.down.Store(true)
	controlled(t, g, startQwen, ``)
	for range 10 {
		if rr := postAs(t, g, "sk-owner", "m", false); rr.Code != http.StatusOK {
			t.Fatalf("completion = %d; %s", rr.Code, rr.Body.String())
		}
	}
	if n := backend.chats.Load(); n != 0 {
		t.Errorf("the loading engine received %d of 10", n)
	}
	// up again, and probed by the start alone: no poll, and the next regular
	// probe is an hour off.
	backend.down.Store(false)
	controlled(t, g, startQwen, ``)
	eventually(t, "a probe", func() bool { return g.catalog.Endpoints()[0].Healthy })
}

func TestActionLogIsBounded(t *testing.T) {
	log := newActionLog()
	for i := range actionEntries + 5 {
		log.begin(time.Now(), "start", fmt.Sprint(i), harness.EngineAction{})(nil)
	}
	if held := log.read(); len(held) != actionEntries || held[0].target != "5" {
		t.Errorf("held %d from %q, want %d from 5", len(held), held[0].target, actionEntries)
	}
}
