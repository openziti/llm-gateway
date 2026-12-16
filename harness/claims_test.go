package harness

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/michaelquigley/df/dd"
)

// fakeHost plays systemd for a set of units and records every start and stop.
type fakeHost struct {
	mu     sync.Mutex
	units  map[string]string // unit to its ActiveState
	calls  []string
	refuse map[string]bool          // a call in here fails and changes nothing
	block  map[string]chan struct{} // a call in here waits for its channel
	dirty  map[string]bool          // a unit in here ends up failed when it is stopped
}

func newFakeHost(units map[string]string) *fakeHost {
	return &fakeHost{units: units, refuse: make(map[string]bool), block: make(map[string]chan struct{}), dirty: make(map[string]bool)}
}

func (h *fakeHost) exec(_ context.Context, name string, args ...string) ([]byte, error) {
	if name != "systemctl" {
		return nil, errors.New("unexpected command " + name)
	}
	verb, unit := args[1], args[len(args)-1]
	h.mu.Lock()
	defer h.mu.Unlock()
	if verb == "show" {
		return fmt.Appendf(nil, "LoadState=loaded\nActiveState=%s\n", h.units[unit]), nil
	}
	call := verb + " " + unit
	h.calls = append(h.calls, call)
	if wait := h.block[call]; wait != nil {
		h.mu.Unlock()
		<-wait
		h.mu.Lock()
	}
	if h.refuse[call] {
		return []byte("job for " + unit + " failed"), errors.New("exit status 1")
	}
	h.units[unit] = map[string]string{"start": "active", "stop": "inactive"}[verb]
	if verb == "stop" && h.dirty[unit] {
		h.units[unit] = "failed"
	}
	return nil, nil
}

func (h *fakeHost) set(unit, state string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.units[unit] = state
}

// took returns the starts and stops since it was last asked, sorted, since a
// claim stops its engines side by side.
func (h *fakeHost) took() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	calls := h.calls
	h.calls = nil
	slices.Sort(calls)
	return calls
}

func onGPU(name string, gpus ...int) EngineConfig {
	return EngineConfig{Name: name, GPUs: gpus, Systemd: &SystemdConfig{Units: []string{name + ".service"}}}
}

func claimServer(t *testing.T, cfg *Config, host *fakeHost) *Server {
	t.Helper()
	server, err := newServer(t.Context(), cfg, host.exec, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := server.claims.resume(t.Context()); err != nil {
		t.Fatal(err)
	}
	synctest.Wait()
	return server
}

// post sends a verb, requires its status, and lets whatever it began settle.
func post(t *testing.T, server *Server, path, body string, want int) string {
	t.Helper()
	response := send(server.handler(false), http.MethodPost, "/harness/v1/"+path, testToken, body)
	if response.Code != want {
		t.Fatalf("%s: got %d, want %d: %s", path, response.Code, want, response.Body)
	}
	synctest.Wait()
	return response.Body.String()
}

func readState(t *testing.T, server *Server) *State {
	t.Helper()
	response := send(server.handler(false), http.MethodGet, statePath, testToken, "")
	if response.Code != http.StatusOK {
		t.Fatalf("state returned %d: %s", response.Code, response.Body)
	}
	state, err := dd.NewJSON[State](response.Body.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func wantCalls(t *testing.T, host *fakeHost, want ...string) {
	t.Helper()
	if got := host.took(); !slices.Equal(got, want) {
		t.Fatalf("got calls %q, want %q", got, want)
	}
}

func wantClaim(t *testing.T, server *Server, state ClaimState, stopped, conflicts []string) Claim {
	t.Helper()
	claims := readState(t, server).Claims
	if len(claims) != 1 {
		t.Fatalf("got %d claims, want one: %+v", len(claims), claims)
	}
	claim := claims[0]
	slices.Sort(claim.Stopped)
	if claim.State != state || !slices.Equal(claim.Stopped, stopped) || !slices.Equal(claim.Conflicts, conflicts) {
		t.Fatalf("got claim %+v, want %s, stopped %q, conflicts %q", claim, state, stopped, conflicts)
	}
	if (claim.GraceUntil != nil) != (state == ClaimPending) {
		t.Fatalf("%s claim has grace_until %v", state, claim.GraceUntil)
	}
	return claim
}

func engineStates(t *testing.T, server *Server) map[string]RunState {
	t.Helper()
	states := make(map[string]RunState)
	for _, engine := range readState(t, server).Engines {
		states[engine.Name] = engine.State
	}
	return states
}

func TestClaimGrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := newFakeHost(map[string]string{"routed.service": "active", "whisper.service": "active", "elsewhere.service": "active"})
		server := claimServer(t, testConfig(t, onGPU("routed", 0), onGPU("whisper", 0), onGPU("elsewhere", 1)), host)

		post(t, server, "gpus/0/claim", `{"by":"alice","note":"a game","grace":"host"}`, http.StatusOK)
		claim := wantClaim(t, server, ClaimPending, nil, nil)
		if claim.By != "alice" || claim.Note != "a game" || claim.GraceUntil.Sub(claim.Since) != defaultGrace {
			t.Fatalf("unexpected claim: %+v", claim)
		}
		wantCalls(t, host)

		post(t, server, "gpus/0/idle", `{"by":"hub","why":"idle","engines":["routed"]}`, http.StatusNoContent)
		wantCalls(t, host, "stop routed.service")
		wantClaim(t, server, ClaimPending, []string{"routed"}, nil)
		if states := engineStates(t, server); states["routed"] != Claimed || states["whisper"] != Running {
			t.Fatalf("unexpected engine states while pending: %v", states)
		}
		// a repeated report, and one for an engine on another GPU, do nothing.
		post(t, server, "gpus/0/idle", `{"engines":["routed","elsewhere"]}`, http.StatusNoContent)

		time.Sleep(defaultGrace - time.Second)
		synctest.Wait()
		wantCalls(t, host)
		wantClaim(t, server, ClaimPending, []string{"routed"}, nil)

		time.Sleep(time.Second)
		synctest.Wait()
		wantCalls(t, host, "stop whisper.service")
		wantClaim(t, server, ClaimHeld, []string{"routed", "whisper"}, nil)
		change := readState(t, server).Engines[1].LastChange
		if change == nil || change.Verb != "stop" || change.By != "alice" || change.Why != "gpu 0 claimed: a game" {
			t.Fatalf("unexpected last change: %+v", change)
		}
		post(t, server, "gpus/0/idle", `{"engines":["whisper"]}`, http.StatusConflict)
	})
}

func TestClaimWithoutGrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := newFakeHost(map[string]string{"one.service": "active", "two.service": "active"})
		// the second engine omits gpus, which is every GPU.
		every := onGPU("two")
		server := claimServer(t, testConfig(t, onGPU("one", 0), every), host)
		began := time.Now()
		post(t, server, "gpus/0/claim", `{"by":"alice","grace":"none"}`, http.StatusOK)
		wantCalls(t, host, "stop one.service", "stop two.service")
		wantClaim(t, server, ClaimHeld, []string{"one", "two"}, nil)
		if !time.Now().Equal(began) {
			t.Fatal("a claim with no grace waited")
		}
	})
}

func TestReleaseStartsOnlyWhatTheClaimStopped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := newFakeHost(map[string]string{
			"live.service": "active", "idle.service": "inactive", "broken.service": "failed",
			// one live unit beside a failed one is a running engine.
			"half-a.service": "failed", "half-b.service": "active",
		})
		half := EngineConfig{Name: "half", GPUs: []int{0}, Systemd: &SystemdConfig{Units: []string{"half-a.service", "half-b.service"}}}
		server := claimServer(t, testConfig(t, onGPU("live", 0), onGPU("idle", 0), onGPU("broken", 0), half), host)

		post(t, server, "gpus/0/claim", `{"by":"alice","grace":"none"}`, http.StatusOK)
		wantCalls(t, host, "stop half-a.service", "stop half-b.service", "stop live.service")
		wantClaim(t, server, ClaimHeld, []string{"half", "live"}, nil)
		want := map[string]RunState{"live": Claimed, "idle": Stopped, "broken": Failed, "half": Claimed}
		if states := engineStates(t, server); !reflect.DeepEqual(states, want) {
			t.Fatalf("got states %v, want %v", states, want)
		}

		post(t, server, "gpus/0/release", `{"by":"bob","why":"done"}`, http.StatusOK)
		wantCalls(t, host, "start half-a.service", "start half-b.service", "start live.service")
		state := readState(t, server)
		if len(state.Claims) != 0 {
			t.Fatalf("claim survived its release: %+v", state.Claims)
		}
		if change := state.Engines[0].LastChange; change == nil || change.Verb != "start" || change.By != "bob" || change.Why != "gpu 0 released: done" {
			t.Fatalf("unexpected last change: %+v", change)
		}
	})
}

func TestReleaseDuringGrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := newFakeHost(map[string]string{"one.service": "active", "two.service": "active"})
		server := claimServer(t, testConfig(t, onGPU("one", 0), onGPU("two", 0)), host)
		post(t, server, "gpus/0/claim", `{}`, http.StatusOK)
		post(t, server, "gpus/0/idle", `{"engines":["one"]}`, http.StatusNoContent)
		wantCalls(t, host, "stop one.service")
		post(t, server, "gpus/0/release", `{}`, http.StatusOK)
		time.Sleep(2 * defaultGrace)
		synctest.Wait()
		wantCalls(t, host, "start one.service") // and the grace stopped nothing
	})
}

// an engine told to stop may exit non-zero, and systemd then calls it failed.
func TestAnEngineThatFailsAsTheClaimStopsItIsClaimed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := newFakeHost(map[string]string{"model.service": "active", "broken.service": "failed"})
		host.dirty["model.service"] = true
		server := claimServer(t, testConfig(t, onGPU("model", 0), onGPU("broken", 0)), host)
		want := func(model RunState) {
			t.Helper()
			if states := engineStates(t, server); states["model"] != model || states["broken"] != Failed {
				t.Fatalf("got %v, want model %s, and broken failed from before the claim", states, model)
			}
		}
		post(t, server, "gpus/0/claim", `{}`, http.StatusOK)
		want(Running)
		post(t, server, "gpus/0/idle", `{"engines":["model"]}`, http.StatusNoContent)
		want(Claimed)

		// release cannot start it, and that is a failure.
		host.refuse["start model.service"] = true
		post(t, server, "gpus/0/release", `{}`, http.StatusOK)
		want(Failed)

		// up again, by hand, and nothing has read its state since: the route would,
		// in answering. the claim that stops it now is the reason it is down.
		host.set("model.service", "active")
		if err := server.claims.claim(t.Context(), 0, &ClaimRequest{Grace: GraceNone}); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		want(Claimed)
	})
}

// the claim is still there while release starts its engines one by one.
func TestAFailedStartShowsBeforeTheClaimIsGone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := newFakeHost(map[string]string{"bad.service": "active", "slow.service": "active"})
		server := claimServer(t, testConfig(t, onGPU("bad", 0), onGPU("slow", 0)), host)
		post(t, server, "gpus/0/claim", `{"grace":"none"}`, http.StatusOK)
		host.refuse["start bad.service"] = true
		started := make(chan struct{})
		host.block["start slow.service"] = started
		released := make(chan struct{})
		go func() {
			defer close(released)
			send(server.handler(false), http.MethodPost, "/harness/v1/gpus/0/release", testToken, `{}`)
		}()
		synctest.Wait()
		if states := engineStates(t, server); states["bad"] != Failed || states["slow"] != Claimed {
			t.Fatalf("got %v mid-release, want bad failed and slow still claimed", states)
		}
		close(started)
		<-released
	})
}

func TestReleaseReportsAnEngineThatWillNotStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := newFakeHost(map[string]string{"model.service": "active"})
		server := claimServer(t, testConfig(t, onGPU("model", 0)), host)
		post(t, server, "gpus/0/claim", `{"grace":"none"}`, http.StatusOK)
		// as with a masked unit, systemd refuses and still calls it inactive.
		host.refuse["start model.service"] = true
		post(t, server, "gpus/0/release", `{}`, http.StatusOK)
		state := readState(t, server)
		if len(state.Claims) != 0 || state.Engines[0].State != Failed {
			t.Fatalf("got claims %+v and engine %s, want none and failed", state.Claims, state.Engines[0].State)
		}
		delete(host.refuse, "start model.service")
		post(t, server, "engines/model/start", `{}`, http.StatusNoContent)
		post(t, server, "engines/model/stop", `{}`, http.StatusNoContent)
		if states := engineStates(t, server); states["model"] != Stopped {
			t.Fatalf("got %s after a good start and stop, want stopped", states["model"])
		}
	})
}

func TestClaimRefusals(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := newFakeHost(map[string]string{"busy.service": "active", "other.service": "inactive", "free.service": "inactive"})
		server := claimServer(t, testConfig(t, onGPU("busy", 0), onGPU("other", 0), onGPU("free", 1)), host)

		for path, want := range map[string]int{
			"gpus/7/claim": http.StatusNotFound, "gpus/-1/claim": http.StatusNotFound, "gpus/00/claim": http.StatusNotFound,
			"gpus/busy.service/release": http.StatusNotFound, "gpus/0;id/idle": http.StatusNotFound,
			"gpus/0/release": http.StatusConflict, "gpus/0/idle": http.StatusConflict,
		} {
			post(t, server, path, `{}`, want)
		}
		post(t, server, "gpus/0/claim", `{"grace":"forever"}`, http.StatusBadRequest)
		post(t, server, "gpus/0/claim", `{"gracee":"none"}`, http.StatusBadRequest)
		for _, verb := range []string{"claim", "release", "idle"} {
			if response := send(server.handler(false), http.MethodPost, "/harness/v1/gpus/0/"+verb, "wrong", `{}`); response.Code != http.StatusUnauthorized {
				t.Fatalf("%s with a wrong token: got %d", verb, response.Code)
			}
		}

		post(t, server, "gpus/0/claim", `{"by":"alice"}`, http.StatusOK)
		post(t, server, "gpus/0/idle", `{"engines":["busy.service"]}`, http.StatusNotFound)
		for _, state := range []ClaimState{ClaimPending, ClaimHeld} {
			wantClaim(t, server, state, map[ClaimState][]string{ClaimHeld: {"busy"}}[state], nil)
			for _, path := range []string{"engines/other/start", "gpus/0/claim"} {
				if body := post(t, server, path, `{"by":"bob"}`, http.StatusConflict); !strings.Contains(body, `gpu 0 is claimed by \"alice\"`) {
					t.Fatalf("refusal does not name the claim: %s", body)
				}
			}
			time.Sleep(defaultGrace)
			synctest.Wait()
		}
		wantCalls(t, host, "stop busy.service")

		// nothing runs on the other GPU, so the claim simply reserves it.
		post(t, server, "gpus/1/claim", `{}`, http.StatusOK)
		if claims := readState(t, server).Claims; len(claims) != 2 || claims[1].State != ClaimHeld || len(claims[1].Stopped) != 0 {
			t.Fatalf("unexpected claims: %+v", claims)
		}
		post(t, server, "engines/free/start", `{}`, http.StatusConflict)
		wantCalls(t, host)
	})
}

func TestClaimsSurviveARestart(t *testing.T) {
	config := func(t *testing.T) (*Config, *fakeHost) {
		host := newFakeHost(map[string]string{"model.service": "active", "late.service": "inactive"})
		return testConfig(t, onGPU("model", 0), onGPU("late", 0)), host
	}
	t.Run("held", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cfg, host := config(t)
			post(t, claimServer(t, cfg, host), "gpus/0/claim", `{"by":"alice","grace":"none"}`, http.StatusOK)
			// a reboot brings back both the engine the claim stopped and one it did not.
			host.set("model.service", "active")
			host.set("late.service", "active")
			host.took()
			server := claimServer(t, cfg, host)
			wantCalls(t, host, "stop late.service", "stop model.service")
			wantClaim(t, server, ClaimHeld, []string{"late", "model"}, nil)
		})
	})
	t.Run("pending", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cfg, host := config(t)
			now := time.Now().UTC()
			until := now.Add(time.Minute)
			saved := savedState{Claims: []Claim{{GPU: 0, State: ClaimPending, Since: now, GraceUntil: &until, By: "alice"}}}
			if err := dd.UnbindJSONFile(saved, cfg.State); err != nil {
				t.Fatal(err)
			}
			time.Sleep(30 * time.Second)
			server := claimServer(t, cfg, host)
			wantCalls(t, host)
			time.Sleep(30*time.Second - 1)
			synctest.Wait()
			wantCalls(t, host)
			time.Sleep(1)
			synctest.Wait()
			wantCalls(t, host, "stop model.service")
			wantClaim(t, server, ClaimHeld, []string{"model"}, nil)
		})
	})
	t.Run("pending past its grace", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cfg, host := config(t)
			until := time.Now().UTC()
			saved := savedState{Claims: []Claim{{GPU: 0, State: ClaimPending, Since: until, GraceUntil: &until, By: "alice"}}}
			if err := dd.UnbindJSONFile(saved, cfg.State); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Hour)
			server := claimServer(t, cfg, host)
			wantCalls(t, host, "stop model.service")
			wantClaim(t, server, ClaimHeld, []string{"model"}, nil)
		})
	})
	t.Run("during a stop", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cfg, host := config(t)
			wait := make(chan struct{})
			host.block["stop model.service"] = wait
			post(t, claimServer(t, cfg, host), "gpus/0/claim", `{"grace":"none"}`, http.StatusOK)
			// the first harness never learns that its stop went through.
			host.set("model.service", "inactive")
			server := claimServer(t, cfg, host)
			wantClaim(t, server, ClaimHeld, []string{"model"}, nil)
			host.took()
			post(t, server, "gpus/0/release", `{}`, http.StatusOK)
			wantCalls(t, host, "start model.service")
			close(wait)
			synctest.Wait() // the first harness still has its state to write
		})
	})
}

func TestClaimConflicts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := newFakeHost(map[string]string{"stubborn.service": "active", "manual.service": "inactive"})
		host.refuse["stop stubborn.service"] = true
		server := claimServer(t, testConfig(t, onGPU("stubborn", 0), onGPU("manual", 0)), host)
		post(t, server, "gpus/0/claim", `{"grace":"none"}`, http.StatusOK)
		wantClaim(t, server, ClaimHeld, []string{"stubborn"}, []string{"stubborn"})
		host.took()
		host.set("manual.service", "active")
		wantClaim(t, server, ClaimHeld, []string{"stubborn"}, []string{"stubborn", "manual"})
		time.Sleep(time.Hour)
		synctest.Wait()
		wantCalls(t, host)
		if states := engineStates(t, server); states["stubborn"] != Running || states["manual"] != Running {
			t.Fatalf("unexpected engine states: %v", states)
		}
	})
}

// a start already under way when the claim arrives passed its own check, so the
// claim has to stop the engine once it is up.
func TestClaimCatchesAStartUnderWay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := newFakeHost(map[string]string{"model.service": "inactive"})
		wait := make(chan struct{})
		host.block["start model.service"] = wait
		server := claimServer(t, testConfig(t, onGPU("model", 0)), host)
		go send(server.handler(false), http.MethodPost, enginePath+"model/start", testToken, `{}`)
		synctest.Wait()
		// the claim's stop now queues behind the start on the engine's lock,
		// which synctest.Wait cannot see past until the start is let go.
		if response := send(server.handler(false), http.MethodPost, gpuPath+"0/claim", testToken, `{"grace":"none"}`); response.Code != http.StatusOK {
			t.Fatalf("claim: got %d: %s", response.Code, response.Body)
		}
		wantClaim(t, server, ClaimPending, nil, nil)
		close(wait)
		synctest.Wait()
		wantCalls(t, host, "start model.service", "stop model.service")
		wantClaim(t, server, ClaimHeld, []string{"model"}, nil)
	})
}

// an engine stopped by request during the grace was not stopped by the claim.
func TestStopDuringGraceIsNotTheClaims(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := newFakeHost(map[string]string{"model.service": "active"})
		server := claimServer(t, testConfig(t, onGPU("model", 0)), host)
		post(t, server, "gpus/0/claim", `{}`, http.StatusOK)
		post(t, server, "engines/model/stop", `{}`, http.StatusNoContent)
		wantClaim(t, server, ClaimHeld, nil, nil)
		host.took()
		post(t, server, "gpus/0/release", `{}`, http.StatusOK)
		wantCalls(t, host)
	})
}

func TestReleaseLeavesAnEngineOnAnotherClaimedGPU(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := newFakeHost(map[string]string{"wide.service": "active"})
		server := claimServer(t, testConfig(t, onGPU("wide", 0, 1)), host)
		post(t, server, "gpus/0/claim", `{"grace":"none"}`, http.StatusOK)
		post(t, server, "gpus/1/claim", `{"grace":"none"}`, http.StatusOK)
		host.took()
		post(t, server, "gpus/0/release", `{}`, http.StatusOK)
		wantCalls(t, host)
	})
}

// a stop that is queued behind a start when the claim is released must not go
// ahead: nothing would start the engine again.
func TestReleaseCancelsAQueuedStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := newFakeHost(map[string]string{"model.service": "inactive"})
		wait := make(chan struct{})
		host.block["start model.service"] = wait
		server := claimServer(t, testConfig(t, onGPU("model", 0)), host)
		go send(server.handler(false), http.MethodPost, enginePath+"model/start", testToken, `{}`)
		synctest.Wait()
		for _, verb := range []string{"claim", "release"} {
			if response := send(server.handler(false), http.MethodPost, gpuPath+"0/"+verb, testToken, `{}`); response.Code != http.StatusOK {
				t.Fatalf("%s: got %d: %s", verb, response.Code, response.Body)
			}
			if verb == "claim" {
				server.claims.mu.Lock()
				entry := server.claims.byGPU[0]
				server.claims.stopEngines(entry, entry.waiting)
				server.claims.mu.Unlock()
			}
		}
		close(wait)
		synctest.Wait()
		wantCalls(t, host, "start model.service")
	})
}

// a refused stop can leave an engine whole or half down. release asks for both
// back, and the claim goes either way.
func TestReleaseAfterARefusedStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := newFakeHost(map[string]string{"stubborn.service": "active", "half-a.service": "active", "half-b.service": "active"})
		host.refuse["stop stubborn.service"] = true
		host.refuse["stop half-a.service"] = true // after half-b has stopped
		half := EngineConfig{Name: "half", GPUs: []int{0}, Systemd: &SystemdConfig{Units: []string{"half-a.service", "half-b.service"}}}
		server := claimServer(t, testConfig(t, onGPU("stubborn", 0), half), host)
		post(t, server, "gpus/0/claim", `{"grace":"none"}`, http.StatusOK)
		wantClaim(t, server, ClaimHeld, []string{"half", "stubborn"}, []string{"stubborn", "half"})
		host.took()

		post(t, server, "gpus/0/release", `{}`, http.StatusOK)
		wantCalls(t, host, "start half-a.service", "start half-b.service", "start stubborn.service")
		if claims := readState(t, server).Claims; len(claims) != 0 {
			t.Fatalf("claim survived its release: %+v", claims)
		}
		for unit, state := range host.units {
			if state != "active" {
				t.Errorf("%s is %s after release", unit, state)
			}
		}
	})
}
