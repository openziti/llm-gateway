package client

import (
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	"github.com/openziti/llm-gateway/providers"
	"github.com/openziti/zrok/v2/rest_client_zrok/share"
)

func TestEveryStateIsReachedAndLeft(t *testing.T) {
	for _, tc := range []struct {
		state State
		cause func(*rig)
		fix   func(*rig)
	}{
		{NotSetUp, func(r *rig) { os.Remove(r.settingsPath) }, func(r *rig) { r.write(shareSetup) }},
		{NotSetUp, func(r *rig) { r.write("hub: {keey: x}") }, func(r *rig) { r.write(shareSetup) }},
		{NoZrokEnvironment,
			func(r *rig) { r.zrok.set(func(z *fakeZrok) { z.disabled = true }) },
			func(r *rig) { r.zrok.set(func(z *fakeZrok) { z.disabled = false }) }},
		{ShareNotFound,
			func(r *rig) { r.zrok.set(func(z *fakeZrok) { z.createErr = share.NewAccessNotFound() }) },
			func(r *rig) { r.zrok.set(func(z *fakeZrok) { z.createErr = nil }) }},
		{NotGranted,
			func(r *rig) { r.zrok.set(func(z *fakeZrok) { z.createErr = share.NewAccessUnauthorized() }) },
			func(r *rig) { r.zrok.set(func(z *fakeZrok) { z.createErr = nil }) }},
		{Connecting,
			func(r *rig) { r.zrok.set(func(z *fakeZrok) { z.createErr = errors.New("no route to host") }) },
			func(r *rig) { r.zrok.set(func(z *fakeZrok) { z.createErr = nil }) }},
		{HubUnreachable, (*rig).hubDown, (*rig).hubUp},
		{KeyRefused,
			func(r *rig) { r.hub.answer(refusing, nil) },
			func(r *rig) { r.hub.answer(nil, nil) }},
	} {
		t.Run(string(tc.state), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newRig(t)
				tc.cause(r)
				r.start()
				r.want(tc.state)
				time.Sleep(10 * time.Minute)
				got := r.want(tc.state)
				if strings.Contains(got.Detail, "lab-share") || strings.Contains(got.Detail, clientKey) {
					t.Fatalf("the detail carries a secret: %s", got.Detail)
				}

				tc.fix(r)
				time.Sleep(retryMost)
				who := r.want(Connected).WhoAmI
				if who == nil || who.Name != "owner" || who.Level != "root" || who.Version != "v9.9.9" || !slices.Equal(who.Models, []string{"qwen"}) {
					t.Fatalf("connected as %+v", who)
				}

				// and from connected, once the next check has run.
				tc.cause(r)
				if tc.state == NotSetUp || tc.state == HubUnreachable || tc.state == KeyRefused {
					if tc.state == HubUnreachable {
						r.conn.current().client.CloseIdleConnections()
					}
					time.Sleep(checkInterval)
					r.want(tc.state)
				}
			})
		})
	}
}

func TestChangedSettingsReplaceTheTransport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t)
		r.start()
		r.want(Connected)
		r.write(strings.ReplaceAll(shareSetup, "lab-share", "other-share"))
		time.Sleep(checkInterval)
		r.want(Connected)
		if made, live, deletes := r.zrok.state(); made != 2 || !slices.Equal(live, []string{"access-2"}) || !slices.Equal(deletes, []string{"access-1/lab-share"}) {
			t.Fatalf("made %d, live %v, deletes %v", made, live, deletes)
		}
	})
}

// afterSleep is a reading taken after the machine slept: the wall clock has
// moved by wall, and the monotonic clock, which stops meanwhile, by awake.
func afterSleep(t *testing.T, from time.Time, wall, awake time.Duration) time.Time {
	t.Helper()
	slept := from.Add(wall)
	ext := reflect.ValueOf(&slept).Elem().FieldByName("ext")
	*(*int64)(unsafe.Pointer(ext.UnsafeAddr())) -= int64(wall - awake)
	// what a detector that subtracts two readings would see, and what it should.
	if got := slept.Sub(from); got != awake {
		t.Fatalf("the monotonic clock moved by %s, want %s", got, awake)
	}
	if got := slept.Round(0).Sub(from.Round(0)); got != wall {
		t.Fatalf("the wall clock moved by %s, want %s", got, wall)
	}
	return slept
}

func TestSleepReplacesTheAccessBeforeTheNextRequest(t *testing.T) {
	for _, tc := range []struct {
		name string
		wake time.Duration // how long after waking the request comes
	}{
		{"before the first tick", 0},
		{"after the first tick", sleepTick},
	} {
		t.Run(tc.name, func(t *testing.T) {
			real := time.Now() // a stepped clock's readings have no monotonic part
			synctest.Test(t, func(t *testing.T) {
				r := newRig(t)
				stepped := time.Now()
				slept := make(chan struct{})
				r.hub.answer(nil, func(w http.ResponseWriter, _ *http.Request) {
					made, live, _ := r.zrok.state()
					fmt.Fprintf(w, "%d %v", made, live)
				})
				r.start(func(c *connection) {
					c.now = func() time.Time {
						awake := time.Since(stepped)
						select {
						case <-slept:
							return afterSleep(t, real, awake+time.Minute, awake)
						default:
							return real.Add(awake)
						}
					}
				})
				r.want(Connected)
				time.Sleep(12 * time.Second) // ticks that are not a sleep
				synctest.Wait()
				if made, _, _ := r.zrok.state(); made != 1 {
					t.Fatalf("%d accesses were made while awake", made)
				}
				close(slept)
				time.Sleep(tc.wake)
				synctest.Wait()
				if w := r.ask(request("GET", "/v1/models", callerKey)); w.Body.String() != "2 [access-2]" {
					t.Fatalf("the request was served with accesses %s", w.Body)
				}
			})
		})
	}
}

// a connection can die without closing. nothing then ends but the check's own
// deadline, and everything stuck has to end with it.
func TestSilentTransportIsReplaced(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t)
		r.hub.answer(nil, silent)
		r.start()
		r.want(Connected)

		began := time.Now()
		stuck := httptest.NewRecorder()
		finished := make(chan time.Duration, 1)
		go func() {
			r.door.ServeHTTP(stuck, request("POST", "/v1/chat/completions", callerKey))
			finished <- time.Since(began)
		}()
		synctest.Wait()
		r.hub.answer(silent, silent)

		time.Sleep(checkInterval + whoAmITimeout - time.Second)
		r.want(Connected)
		time.Sleep(time.Second)
		r.want(HubUnreachable)
		if took := <-finished; took != checkInterval+whoAmITimeout {
			t.Fatalf("the stuck request ended after %s", took)
		}
		wantAPIError(t, stuck, http.StatusServiceUnavailable, providers.ErrorTypeServiceUnavailable, "hub unreachable")

		r.hub.answer(nil, nil)
		time.Sleep(retryFirst)
		r.want(Connected)
		if made, live, _ := r.zrok.state(); made != 2 || len(live) != 1 {
			t.Fatalf("made %d, live %v", made, live)
		}
	})
}

func TestStreamOutlivesTheCheckDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t)
		r.hub.answer(nil, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			for range 100 {
				fmt.Fprint(w, firstEvent)
				w.(http.Flusher).Flush()
				time.Sleep(3 * time.Second)
			}
			fmt.Fprint(w, "data: [DONE]\n\n")
		})
		r.start()
		r.want(Connected)
		contents, done, err := readThroughDoor(t, r)
		if len(contents) != 100 || !done || err != nil {
			t.Fatalf("read %d chunks, done %v, %v", len(contents), done, err)
		}
	})
}

// the same through the real client for a hub reached by URL, whose closing ends
// only idle connections. real sockets do not run on a stepped clock, so the
// deadline is shortened instead.
func TestSilentHubByURL(t *testing.T) {
	for _, withCA := range []bool{true, false} {
		t.Run(fmt.Sprintf("ca_cert %v", withCA), func(t *testing.T) {
			hub := &fakeHub{}
			server := httptest.NewUnstartedServer(hub)
			setup := "hub:\n  key: " + clientKey + "\n  base_url: "
			if withCA {
				server.EnableHTTP2 = true
				server.StartTLS()
				ca := filepath.Join(t.TempDir(), "ca.pem")
				block := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
				if err := os.WriteFile(ca, block, 0o600); err != nil {
					t.Fatal(err)
				}
				setup += server.URL + "\n  ca_cert: " + ca + "\n"
			} else {
				server.Start()
				setup += server.URL + "\n"
			}
			defer server.Close()
			hub.answer(nil, silent)

			r := &rig{t: t, zrok: &fakeZrok{disabled: true}, hub: hub}
			dir := t.TempDir()
			r.settingsPath, r.accessPath = filepath.Join(dir, "settings.yaml"), filepath.Join(dir, "access.yaml")
			r.write(setup)
			r.start(func(c *connection) { c.whoAmITimeout = 200 * time.Millisecond })
			await := func(state State) {
				t.Helper()
				for deadline := time.Now().Add(10 * time.Second); r.conn.read().State != state; time.Sleep(5 * time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatalf("state = %+v, want %q", r.conn.read(), state)
					}
				}
			}
			await(Connected)
			first := r.conn.current()

			stuck := httptest.NewRecorder()
			finished := make(chan struct{})
			go func() {
				defer close(finished)
				r.door.ServeHTTP(stuck, request("POST", "/v1/chat/completions", callerKey))
			}()
			for len(hub.requests()) == 0 {
				time.Sleep(time.Millisecond)
			}
			hub.answer(silent, silent)
			signal(r.conn.checkNow)
			select {
			case <-finished:
			case <-time.After(10 * time.Second):
				t.Fatal("the stuck request never ended")
			}
			wantAPIError(t, stuck, http.StatusServiceUnavailable, providers.ErrorTypeServiceUnavailable, "hub unreachable")

			hub.answer(nil, nil)
			await(Connected)
			if r.conn.current() == first {
				t.Fatal("the transport was not replaced")
			}
		})
	}
}

func TestRegistrationsAreCleanedUp(t *testing.T) {
	leftBehind := "accesses:\n  - access_token: killed\n    share_token: old-share\n"
	prepare := func(r *rig, live ...string) {
		r.t.Helper()
		if err := os.MkdirAll(filepath.Dir(r.accessPath), 0o700); err != nil {
			r.t.Fatal(err)
		}
		if err := os.WriteFile(r.accessPath, []byte(leftBehind), 0o600); err != nil {
			r.t.Fatal(err)
		}
		r.zrok.live = live
	}

	t.Run("a killed client's, before a new access and on its own share", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newRig(t)
			prepare(r, "killed")
			r.zrok.onNew = func() {
				if slices.Contains(r.zrok.live, "killed") {
					t.Error("a new access was made while the old one was still there")
				}
			}
			r.start()
			r.want(Connected)
			_, live, deletes := r.zrok.state()
			if !slices.Equal(live, []string{"access-1"}) || !slices.Equal(deletes, []string{"killed/old-share"}) {
				t.Fatalf("live %v, deletes %v", live, deletes)
			}
			if got := r.remembered(); !slices.Equal(got, []registration{{"access-1", "lab-share"}}) {
				t.Fatalf("remembered %v", got)
			}
			info, err := os.Stat(r.accessPath)
			if err != nil || info.Mode().Perm() != 0o600 {
				t.Fatalf("the list is readable by others: %v, %v", info.Mode(), err)
			}
		})
	})

	t.Run("one that cannot be deleted yet", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newRig(t)
			prepare(r, "killed")
			r.zrok.deleteErr = errors.New("no route to host")
			r.start()
			r.want(Connected)
			want := []registration{{"killed", "old-share"}, {"access-1", "lab-share"}}
			if got := r.remembered(); !slices.Equal(got, want) {
				t.Fatalf("remembered %v, want %v", got, want)
			}

			// the access in use cannot be deleted either when it is replaced.
			r.hubDown()
			r.conn.current().client.CloseIdleConnections()
			time.Sleep(checkInterval)
			r.want(HubUnreachable)
			r.zrok.set(func(z *fakeZrok) { z.deleteErr = nil })
			r.hubUp()
			time.Sleep(retryMost)
			r.want(Connected)
			_, live, _ := r.zrok.state()
			if len(live) != 1 {
				t.Fatalf("still registered: %v", live)
			}
			if got := r.remembered(); !slices.Equal(got, []registration{{live[0], "lab-share"}}) {
				t.Fatalf("remembered %v", got)
			}
		})
	})

	t.Run("one zrok no longer has", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newRig(t)
			prepare(r)
			r.start()
			r.want(Connected)
			if got := r.remembered(); !slices.Equal(got, []registration{{"access-1", "lab-share"}}) {
				t.Fatalf("remembered %v", got)
			}
		})
	})
}
