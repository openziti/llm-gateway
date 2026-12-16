package harness

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// handlerTransport answers a client straight from a handler, with no network,
// so a test's stepped clock keeps stepping.
type handlerTransport struct{ http.Handler }

func (h handlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	rr := httptest.NewRecorder()
	if r.Body == nil {
		r.Body = http.NoBody
	}
	h.ServeHTTP(rr, r)
	return rr.Result(), nil
}

// the hub's client against the real handler: its token is asked for, and an
// idle report stops the engine ahead of a grace that has an hour to run.
func TestClientOverTheNetworkHandler(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := newFakeHost(map[string]string{"model.service": "active"})
		grace := time.Hour
		server := claimServer(t, &Config{Listen: "x", Token: testToken, Grace: &grace, State: t.TempDir() + "/state.json",
			Engines: []EngineConfig{onGPU("model", 0)}}, host)
		over := &http.Client{Transport: handlerTransport{server.handler(false)}}

		if _, err := NewClient("http://box/", "wrong", over).State(t.Context()); err == nil || !strings.Contains(err.Error(), "401") {
			t.Fatalf("State() with a wrong token = %v, want a 401", err)
		}
		client := NewClient("http://box/", testToken, over)
		if err := client.Idle(t.Context(), 0, &IdleReport{Engines: []string{"model"}}); err == nil || !strings.Contains(err.Error(), "409") {
			t.Fatalf("Idle() with no claim = %v, want a 409", err)
		}
		if _, err := client.Claim(t.Context(), 0, &ClaimRequest{By: "test"}); err != nil {
			t.Fatal(err)
		}
		if err := client.Idle(t.Context(), 0, &IdleReport{Engines: []string{"model"}}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		state, err := client.State(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if state.Claims[0].State != ClaimHeld || state.Engines[0].State != Claimed {
			t.Errorf("after the idle report: %+v", state)
		}
		var refused *StatusError
		if err := client.Start(t.Context(), "model", &EngineAction{}); !errors.As(err, &refused) || refused.Code != http.StatusConflict || !strings.Contains(refused.API.Message, "gpu 0 is claimed") {
			t.Errorf("Start() on a claimed GPU = %v, want the harness's 409", err)
		}
		if _, err := client.Release(t.Context(), 0, &EngineAction{}); err != nil {
			t.Fatal(err)
		}

		if err := client.Stop(t.Context(), "model", &EngineAction{By: "michael", Why: "testing"}); err != nil {
			t.Fatal(err)
		}
		if state, err = client.State(t.Context()); err != nil {
			t.Fatal(err)
		}
		if engine := state.Engines[0]; engine.State != Stopped || engine.LastChange.Verb != "stop" || engine.LastChange.By != "michael" {
			t.Errorf("after the stop: %+v", engine)
		}
		if err := client.Start(t.Context(), "model", &EngineAction{}); err != nil {
			t.Error(err)
		}
		if err := client.Stop(t.Context(), "model/../model", &EngineAction{}); !errors.As(err, &refused) || refused.Code != http.StatusNotFound {
			t.Errorf("Stop() of an undeclared name = %v, want a 404", err)
		}
	})
}
