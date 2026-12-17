package client

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/michaelquigley/df/dd"
	"github.com/openziti/llm-gateway/providers"
	zrokEnvironment "github.com/openziti/zrok/v2/rest_client_zrok/environment"
)

var windowRoutes = []struct{ method, target string }{
	{"GET", "/"},
	{"GET", "/api/state"},
	{"GET", "/api/hub/snapshot"},
	{"GET", "/api/hub/window"},
	{"GET", "/api/hub/requests?after=x-1&limit=5"},
	{"GET", "/api/hub/actions"},
	{"POST", "/api/hub/hosts/box/engines/qwen/start"},
	{"POST", "/api/hub/hosts/box/engines/qwen/stop"},
	{"POST", "/api/hub/hosts/box/gpus/0/claim"},
	{"POST", "/api/hub/hosts/box/gpus/0/release"},
	{"POST", "/api/setup"},
	{"POST", "/api/settings"},
}

// page is a request as the window's own page makes it.
func page(method, target, body string) *http.Request {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Host = windowAt
	if method != "GET" {
		req.Header.Set("Origin", "http://"+windowAt)
	}
	return req
}

// see puts one request through the window's server.
func (r *rig) see(req *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r.window.ServeHTTP(w, req)
	return w
}

func (r *rig) pageState() *windowState {
	r.t.Helper()
	w := r.see(page("GET", "/api/state", ""))
	if w.Code != http.StatusOK {
		r.t.Fatalf("the state was answered %d %s", w.Code, w.Body)
	}
	state, err := dd.NewJSON[windowState](w.Body.Bytes())
	if err != nil {
		r.t.Fatal(err)
	}
	return state
}

func wantSecretFree(t *testing.T, what string, w *httptest.ResponseRecorder) {
	t.Helper()
	whole := fmt.Sprint(w.Result().Header) + w.Body.String()
	for _, secret := range []string{clientKey, "lab-share"} {
		if strings.Contains(whole, secret) {
			t.Errorf("%s: the answer carries '%s': %s", what, secret, whole)
		}
	}
}

func TestTheKeyStaysInTheDaemon(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t)
		r.start()
		r.want(Connected)
		r.ask(request("GET", "/v1/models", callerKey))
		for _, route := range windowRoutes {
			wantSecretFree(t, route.method+" "+route.target, r.see(page(route.method, route.target, "{}")))
		}
		// settings that cannot be read are explained in the state.
		for _, broken := range []string{
			"hub: " + clientKey,
			clientKey,
			"hub: {zrok_share_token: lab-share, key: [" + clientKey + "]}",
			"hub: {zrok_share_token: lab-share, key: {a: " + clientKey + "}}",
			"hub: {zrok_share_token: lab-share, key: " + clientKey + "\n",
			"hub: {zrok_share_token: lab-share, key: '" + clientKey + " '}",
			"door: {port: " + clientKey + "}",
		} {
			r.write(broken)
			signal(r.conn.checkNow)
			r.want(NotSetUp)
			wantSecretFree(t, "broken settings", r.see(page("GET", "/api/state", "")))
		}
		for _, req := range r.hub.requests() {
			if req.URL.Path == "/v1/models" && strings.Contains(fmt.Sprint(req.Header), clientKey) {
				t.Error("the client's key is on a request that came through the door")
			}
		}
	})
}

func TestTheRelayReshapesNothing(t *testing.T) {
	const strange = "{\"hosts\": [ {\"engines\":[{\"state\":\"hibernating\",\"moon\":1.50}]} ],\n\t\"new_field\": null}"
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t)
		r.hub.answerGateway(func(w http.ResponseWriter, req *http.Request) {
			switch req.URL.Path {
			case "/gateway/v1/snapshot":
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, strange)
			case "/gateway/v1/requests":
				http.Redirect(w, req, "/gateway/v1/elsewhere", http.StatusTemporaryRedirect)
			default:
				body, _ := io.ReadAll(req.Body)
				providers.WriteError(w, providers.NewAPIError("level 'read-only' does not permit it: "+string(body), providers.ErrorTypePermission), http.StatusForbidden)
			}
		})
		r.start()
		r.want(Connected)

		w := r.see(page("GET", "/api/hub/snapshot", ""))
		if w.Code != http.StatusOK || w.Body.String() != strange || w.Header().Get("Content-Type") != "application/json" {
			t.Fatalf("answered %d %q", w.Code, w.Body)
		}
		// with a read-only key, a control sent by hand is the hub's to refuse.
		w = r.see(page("POST", "/api/hub/hosts/box%2Fa/gpus/0/claim", `{"note":"mine"}`))
		wantAPIError(t, w, http.StatusForbidden, providers.ErrorTypePermission, `does not permit it: {"note":"mine"}`)
		w = r.see(page("GET", "/api/hub/requests?after=3f9a-1&limit=5", ""))
		if w.Code != http.StatusTemporaryRedirect {
			t.Fatalf("a redirect was answered %d", w.Code)
		}

		seen := r.hub.requests()
		if len(seen) != 3 {
			t.Fatalf("the hub saw %d requests, want 3", len(seen))
		}
		for i, want := range []string{
			"GET /gateway/v1/snapshot",
			"POST /gateway/v1/hosts/box%2Fa/gpus/0/claim",
			"GET /gateway/v1/requests?after=3f9a-1&limit=5",
		} {
			if got := seen[i].Method + " " + seen[i].URL.RequestURI(); got != want {
				t.Errorf("the hub was asked for %q, want %q", got, want)
			}
			if got := seen[i].Header.Get("Authorization"); got != "Bearer "+clientKey {
				t.Errorf("%s was sent with %q", want, got)
			}
		}
	})
}

// the client's key must not be spent on anything but status and control.
func TestTheRelayCarriesOnlyItsRoutes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t)
		r.start()
		r.want(Connected)
		for _, route := range []struct{ method, target string }{
			{"GET", "/api/hub/whoami"},
			{"GET", "/api/hub/hosts/box"},
			{"POST", "/api/hub/snapshot"},
			{"DELETE", "/api/hub/hosts/box/gpus/0/claim"},
			{"POST", "/api/hub/v1/chat/completions"},
			{"POST", "/api/hub/hosts/%2e%2e/%2e%2e/%2e%2e/v1/chat/completions"},
			{"POST", "/api/hub/hosts/..%2f..%2f..%2fv1/chat/completions"},
			{"GET", "/api/nothing"},
		} {
			w := r.see(page(route.method, route.target, "{}"))
			wantAPIError(t, w, http.StatusNotFound, providers.ErrorTypeNotFound, "unknown path")
		}
		r.see(page("POST", "/api/hub/hosts/../../../v1/chat/completions", "{}"))
		if seen := r.hub.requests(); len(seen) != 0 {
			t.Fatalf("the hub saw %s", seen[0].URL)
		}
	})
}

func TestTheWindowRefusesWhatIsNotItsOwn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t)
		r.start()
		r.want(Connected)
		before, err := os.ReadFile(r.settingsPath)
		if err != nil {
			t.Fatal(err)
		}
		for _, route := range windowRoutes {
			for _, foreign := range []struct{ host, origin string }{
				{"rebound.example:41234", ""},
				{doorAt, ""},
				{windowAt, "https://page.example"},
				{windowAt, "http://" + doorAt},
				{windowAt, "null"},
			} {
				req := page(route.method, route.target, `{"key":"stolen","zrok_share_token":"theirs"}`)
				req.Host = foreign.host
				req.Header.Del("Origin")
				if foreign.origin != "" {
					req.Header.Set("Origin", foreign.origin)
				}
				wantAPIError(t, r.see(req), http.StatusForbidden, providers.ErrorTypePermission, "")
			}
		}
		if seen := r.hub.requests(); len(seen) != 0 {
			t.Fatalf("the hub saw %s", seen[0].URL)
		}
		if after, err := os.ReadFile(r.settingsPath); err != nil || string(after) != string(before) {
			t.Fatalf("the settings changed to %s, %v", after, err)
		}

		for _, route := range windowRoutes {
			w := r.see(page(route.method, route.target, "{}"))
			if w.Code == http.StatusForbidden {
				t.Errorf("the page's own %s %s was refused", route.method, route.target)
			}
			for name := range w.Header() {
				if strings.HasPrefix(name, "Access-Control-") {
					t.Errorf("%s %s sent %s", route.method, route.target, name)
				}
			}
		}
	})
}

func TestTwoWindowsCostOneRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t)
		r.hub.answerGateway(func(w http.ResponseWriter, req *http.Request) {
			time.Sleep(100 * time.Millisecond) // long enough for both to be waiting
			fmt.Fprint(w, "served")
		})
		r.start()
		r.want(Connected)
		time.Sleep(10 * time.Minute)
		if seen := r.hub.requests(); len(seen) != 0 {
			t.Fatalf("with no page open the hub was asked for %s", seen[0].URL)
		}

		poll := func() {
			done := make(chan string, 2)
			for range 2 {
				go func() { done <- r.see(page("GET", "/api/hub/snapshot", "")).Body.String() }()
			}
			for range 2 {
				if got := <-done; got != "served" {
					t.Errorf("a window was answered %q", got)
				}
			}
		}
		wantSeen := func(want int) {
			t.Helper()
			if seen := r.hub.requests(); len(seen) != want {
				t.Fatalf("the hub saw %d requests, want %d", len(seen), want)
			}
		}
		poll()
		wantSeen(1)
		time.Sleep(relayHold - time.Millisecond)
		poll()
		wantSeen(1)
		time.Sleep(time.Millisecond)
		poll()
		wantSeen(2)
		// a position is a question of its own, and what a control changed is
		// read again at once.
		r.see(page("GET", "/api/hub/requests?after=a", ""))
		r.see(page("GET", "/api/hub/requests?after=b", ""))
		wantSeen(4)
		r.see(page("POST", "/api/hub/hosts/box/gpus/0/claim", ""))
		poll()
		wantSeen(6)
	})
}

func TestTheWindowIsToldTheHubIsAway(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t)
		r.hubDown()
		r.start()
		r.want(HubUnreachable)
		began := time.Now()
		for _, req := range []*http.Request{page("GET", "/api/hub/snapshot", ""), page("POST", "/api/hub/hosts/box/gpus/0/claim", "")} {
			wantAPIError(t, r.see(req), http.StatusServiceUnavailable, providers.ErrorTypeServiceUnavailable, "hub unreachable")
		}
		if took := time.Since(began); took != 0 {
			t.Fatalf("the window was held for %s", took)
		}
	})
}

func TestTheStateThePageReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t)
		r.start()
		r.want(Connected)
		r.ask(request("GET", "/v1/models", callerKey))
		got := r.pageState()
		if got.State != Connected || got.Level != "root" || got.Name != "owner" || got.HubVersion != "v9.9.9" ||
			!slices.Equal(got.Models, []string{"qwen"}) || !got.ZrokEnabled || got.Door.URL != "http://"+doorAt+"/v1" {
			t.Fatalf("state = %+v", got)
		}
		if len(got.Door.Requests) != 1 || got.Door.Requests[0].Path != "/v1/models" || got.Door.Requests[0].Ended != endedCompleted {
			t.Fatalf("the door's requests = %+v", got.Door.Requests)
		}

		// the page says to check the key for a 401 and for nothing else.
		for code, answer := range map[int]http.HandlerFunc{
			401: refusing,
			404: http.NotFound,
			502: func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "bad gateway", 502) },
			200: func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "<html>") },
		} {
			r.hub.answer(answer, nil)
			signal(r.conn.checkNow)
			r.want(KeyRefused)
			if got := r.pageState(); got.State != KeyRefused || got.HubAnswer != code || got.Detail == "" || got.Level != "" {
				t.Errorf("answered %d, state = %+v", code, got)
			}
		}
	})
}

func TestSetup(t *testing.T) {
	const given = `{"zrok_share_token":" lab-share\n","key":"` + clientKey + `\n"`
	for _, tc := range []struct {
		name    string
		saved   string // the settings before, if any
		zrok    func(*fakeZrok)
		body    string
		code    int
		message string
		enables []string
		state   State
	}{
		{"a machine already enabled", "", nil, given + "}", 204, "", nil, Connected},
		{"settings that cannot be read", "hub: [", nil, given + "}", 204, "", nil, Connected},
		{"a machine to enable", "", func(z *fakeZrok) { z.disabled = true },
			given + `,"zrok_account_token":" acct "}`, 204, "", []string{"acct@"}, Connected},
		{"a machine to enable on a service of one's own", "", func(z *fakeZrok) { z.disabled = true },
			given + `,"zrok_account_token":"acct","zrok_service":"https://zrok.lan/"}`, 204, "", []string{"acct@https://zrok.lan"}, Connected},
		{"settings written by hand, and a machine to enable", shareSetup, func(z *fakeZrok) { z.disabled = true },
			`{"zrok_account_token":"acct"}`, 204, "", []string{"acct@"}, Connected},
		{"enabled on the service asked for", "", func(z *fakeZrok) { z.address = "https://zrok.lan" },
			given + `,"zrok_service":"https://ZROK.lan/"}`, 204, "", nil, Connected},
		{"enabled on another service", "", func(z *fakeZrok) { z.address = "https://api-v2.zrok.io" },
			given + `,"zrok_account_token":"acct","zrok_service":"https://zrok.lan"}`, 409, "already enabled on another zrok service, 'https://api-v2.zrok.io'", nil, NotSetUp},
		{"no account token", "", func(z *fakeZrok) { z.disabled = true }, given + "}", 400, "needs your zrok account's token", nil, NotSetUp},
		{"an account token zrok refuses", "",
			func(z *fakeZrok) { z.disabled, z.enableErr = true, zrokEnvironment.NewEnableUnauthorized() },
			given + `,"zrok_account_token":"acct"}`, 400, "zrok refused the account token", []string{"acct@"}, NotSetUp},
		{"zrok not answering", "",
			func(z *fakeZrok) { z.disabled, z.enableErr = true, errors.New("connection refused") },
			given + `,"zrok_account_token":"acct"}`, 503, "connection refused", []string{"acct@"}, NotSetUp},
		{"a service that is not a URL", "", func(z *fakeZrok) { z.disabled = true },
			given + `,"zrok_account_token":"acct","zrok_service":"zrok.lan"}`, 400, "not an http or https URL", nil, NotSetUp},
		{"no key", "", nil, `{"zrok_share_token":"lab-share"}`, 400, "hub.key is missing", nil, NotSetUp},
		{"a field it does not know", "", nil, given + `,"token":"x"}`, 400, "not a JSON object", nil, NotSetUp},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newRig(t)
				if tc.saved == "" {
					if err := os.Remove(r.settingsPath); err != nil {
						t.Fatal(err)
					}
				} else {
					r.write(tc.saved)
				}
				if tc.zrok != nil {
					r.zrok.set(tc.zrok)
				}
				r.start()
				synctest.Wait()
				before, _ := os.ReadFile(r.settingsPath)

				w := r.see(page("POST", "/api/setup", tc.body))
				if w.Code != tc.code || tc.message != "" && !strings.Contains(w.Body.String(), tc.message) {
					t.Fatalf("answered %d %s", w.Code, w.Body)
				}
				wantSecretFree(t, "setup", w)
				r.want(tc.state)
				if !slices.Equal(r.zrok.enables, tc.enables) {
					t.Fatalf("enabled with %v, want %v", r.zrok.enables, tc.enables)
				}
				after, _ := os.ReadFile(r.settingsPath)
				if tc.code != 204 {
					if string(after) != string(before) {
						t.Fatalf("a refused setup left %s", after)
					}
					return
				}
				if strings.Contains(string(after), "acct") {
					t.Fatalf("the zrok account's token was kept: %s", after)
				}
				info, err := os.Stat(r.settingsPath)
				if err != nil || info.Mode().Perm() != 0o600 {
					t.Fatalf("the settings are readable by others: %v, %v", info.Mode(), err)
				}
			})
		})
	}
}

func TestSettingsFromThePage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t)
		r.write(shareSetup + "door: {port: 9000}\n")
		r.start()
		desktop := &fakeDesktop{}
		r.window.desktop = desktop
		r.want(Connected)
		if w := r.see(page("POST", "/api/settings", `{"start_at_login":true}`)); w.Code != http.StatusNoContent {
			t.Fatalf("answered %d %s", w.Code, w.Body)
		}
		settings, err := loadSettings(r.settingsPath)
		if err != nil {
			t.Fatal(err)
		}
		want := Settings{Hub: HubSettings{ZrokShareToken: "lab-share", Key: clientKey}, Door: DoorSettings{Port: 9000}, StartAtLogin: true}
		if *settings != want || !r.pageState().Settings.StartAtLogin || !desktop.login {
			t.Fatalf("settings = %+v", settings)
		}
		if w := r.see(page("POST", "/api/settings", `{"start_at_login":false}`)); w.Code != http.StatusNoContent || desktop.login {
			t.Fatalf("disabling login answered %d %s, login = %v", w.Code, w.Body, desktop.login)
		}
		synctest.Wait()
		if made, _, _ := r.zrok.state(); made != 1 {
			t.Fatal("a setting that is not the hub's replaced the connection")
		}
		if err := os.Remove(r.settingsPath); err != nil {
			t.Fatal(err)
		}
		wantAPIError(t, r.see(page("POST", "/api/settings", "{}")), http.StatusConflict, providers.ErrorTypeInvalidRequest, "not set up yet")
		for _, test := range []struct {
			body       string
			integrated bool
		}{
			{`{"desktop_integrated":true}`, true},
			{`{"desktop_integrated":false}`, false},
		} {
			w := r.see(page("POST", "/api/settings", test.body))
			if w.Code != http.StatusNoContent || r.pageState().Settings.DesktopIntegrated != test.integrated {
				t.Fatalf("integration %s answered %d %s, integrated = %v", test.body, w.Code, w.Body, desktop.integrated)
			}
		}
	})
}

type fakeDesktop struct{ integrated, login bool }

func (d *fakeDesktop) Integrated() bool { return d.integrated }
func (d *fakeDesktop) SetIntegrated(enabled bool) error {
	d.integrated = enabled
	return nil
}
func (d *fakeDesktop) SetStartAtLogin(enabled bool) error {
	d.login = enabled
	return nil
}
