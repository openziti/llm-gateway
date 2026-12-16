package providers

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

// eventually waits for something a background probe brings about.
func eventually(t *testing.T, what string, met func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !met(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("never happened: %s", what)
		}
	}
}

func unavailableReason(t *testing.T, err error) string {
	t.Helper()
	var unavailable *UnavailableError
	if !errors.As(err, &unavailable) {
		t.Fatalf("error = %v, want *UnavailableError", err)
	}
	return unavailable.Reason
}

// every member is healthy and would answer, so only being out keeps a request
// from it.
func TestPoolWithEveryMemberOutFailsFast(t *testing.T) {
	noon := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	for _, tt := range []struct {
		name string
		outs []Out
		want string
	}{
		{"stopped", []Out{{Reason: OutStopped}}, "its engine is stopped"},
		{"draining", []Out{{Reason: OutDraining}}, "its engine is stopping"},
		{"failed", []Out{{Reason: OutFailed}}, "its engine has failed"},
		{"claimed", []Out{{Reason: OutClaimed, Since: noon}}, "its GPU is claimed since 2026-12-15T12:00:00Z"},
		{"a claim wins", []Out{{Reason: OutFailed}, {Reason: OutClaimed, Since: noon}}, "its GPU is claimed since 2026-12-15T12:00:00Z"},
		{"the earliest claim", []Out{{Reason: OutClaimed, Since: noon.Add(time.Hour)}, {Reason: OutClaimed, Since: noon}}, "its GPU is claimed since 2026-12-15T12:00:00Z"},
		{"otherwise the first", []Out{{Reason: OutDraining}, {Reason: OutStopped}}, "its engine is stopping"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var backends []*fakeBackend
			var opts []EndpointOption
			names := []string{"secret-a", "secret-b"}
			for i := range tt.outs {
				b := newFakeBackend(t, "m")
				backends = append(backends, b)
				opts = append(opts, EndpointOption{Name: names[i], BaseURL: b.URL, Models: []string{"m"}})
			}
			c := testCatalog(t, opts...)
			for i := range tt.outs {
				c.SetOut(names[i], &tt.outs[i])
			}

			for _, stream := range []bool{false, true} {
				err := chat(t, c, "m", stream)
				if got := unavailableReason(t, err); got != tt.want {
					t.Errorf("stream=%v: reason = %q, want %q", stream, got, tt.want)
				}
				if strings.Contains(err.Error(), "secret") {
					t.Errorf("stream=%v: refusal names an endpoint: %v", stream, err)
				}
			}
			if _, err := c.HTTPClient("m").Post("http://catalog.local/api/embed", "application/json", strings.NewReader(`{}`)); err == nil {
				t.Error("the catalog's client reached a pool that is out")
			}
			for i, b := range backends {
				if n := b.chats.Load() + b.other.Load(); n != 0 {
					t.Errorf("member %d received %d requests while out", i, n)
				}
			}
			if c.Pools()[0].Servable {
				t.Error("a pool that is out shows as servable")
			}
		})
	}
}

func TestPoolWithSomeMembersOut(t *testing.T) {
	t.Run("a healthy member in rotation serves", func(t *testing.T) {
		out, in := newFakeBackend(t, "m"), newFakeBackend(t, "m")
		c := testCatalog(t, EndpointOption{Name: "out", BaseURL: out.URL}, EndpointOption{Name: "in", BaseURL: in.URL})
		c.SetOut("out", &Out{Reason: OutStopped})
		for range 10 {
			if err := chat(t, c, "m", false); err != nil {
				t.Fatal(err)
			}
		}
		if out.chats.Load() != 0 || in.chats.Load() != 10 || !c.Pools()[0].Servable {
			t.Errorf("out served %d, in served %d, servable %v", out.chats.Load(), in.chats.Load(), c.Pools()[0].Servable)
		}

		c.SetOut("out", nil)
		for range 10 {
			if err := chat(t, c, "m", false); err != nil {
				t.Fatal(err)
			}
		}
		if out.chats.Load() != 5 {
			t.Errorf("put back, it served %d of 10, want 5", out.chats.Load())
		}
	})

	t.Run("the best-effort attempt goes past one that is out", func(t *testing.T) {
		// the second is answering again, and its health mark has not caught up.
		out, lagging := newFakeBackend(t, "m"), newFakeBackend(t, "m")
		c := testCatalog(t, EndpointOption{Name: "out", BaseURL: out.URL}, EndpointOption{Name: "lagging", BaseURL: lagging.URL})
		c.SetOut("out", &Out{Reason: OutClaimed, Since: time.Now()})
		c.endpoints[1].setHealthy(false)
		if err := chat(t, c, "m", false); err != nil {
			t.Fatalf("no best-effort attempt: %v", err)
		}
		if out.chats.Load() != 0 || lagging.chats.Load() != 1 {
			t.Errorf("out served %d, lagging served %d, want 0 and 1", out.chats.Load(), lagging.chats.Load())
		}
	})

	t.Run("an attempt that failed keeps the hub's usual reason", func(t *testing.T) {
		c := testCatalog(t, EndpointOption{Name: "out", BaseURL: deadURL(t), Models: []string{"m"}},
			EndpointOption{Name: "dead", BaseURL: deadURL(t), Models: []string{"m"}})
		c.SetOut("out", &Out{Reason: OutStopped})
		if got := unavailableReason(t, chat(t, c, "m", false)); got != "no endpoint serving it could be reached" {
			t.Errorf("reason = %q", got)
		}
	})
}

func TestInFlightThroughFailover(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	live := newFakeBackend(t, "m")
	c := testCatalog(t,
		EndpointOption{Name: "dead", BaseURL: deadURL(t), Models: []string{"m"}},
		EndpointOption{Name: "live", BaseURL: live.URL, Models: []string{"m"}, HTTPClient: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/v1/chat/completions" {
					close(entered)
					<-release
				}
				return http.DefaultTransport.RoundTrip(r)
			})}},
	)
	c.endpoints[0].setHealthy(true)
	c.pool("m").counter.Store(0) // start the walk at 'dead'

	route := &Route{Type: ProviderLocal, pool: c.pool("m")}
	done := make(chan error)
	go func() {
		_, err := route.ChatCompletion(context.Background(), &ChatCompletionRequest{Model: "m"})
		done <- err
	}()
	<-entered
	if dead, live := c.InFlight("dead"), c.InFlight("live"); dead != 0 || live != 1 {
		t.Errorf("before any answer: dead %d, live %d, want 0 and 1", dead, live)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n := c.InFlight("live"); n != 1 {
		t.Errorf("answered and not done: %d, want 1", n)
	}
	route.Done()
	route.Done()
	if n := c.InFlight("live"); n != 0 {
		t.Errorf("after Done twice: %d, want 0", n)
	}
	(&Route{Type: ProviderOpenAI}).Done() // nothing local answered it
}

// an application error is an answer: the member keeps its count until Done. the
// catalog's own client reads the whole body, and has no Done to wait for.
func TestInFlightOnErrorAndCatalogClient(t *testing.T) {
	b := newFakeBackend(t, "m")
	c := testCatalog(t, EndpointOption{Name: "ep", BaseURL: b.URL})
	b.status.Store(http.StatusNotFound)
	route := &Route{Type: ProviderLocal, pool: c.pool("m")}
	if _, err := route.ChatCompletion(context.Background(), &ChatCompletionRequest{Model: "m"}); err == nil {
		t.Fatal("the fixture answered without an error")
	}
	if n := c.InFlight("ep"); n != 1 {
		t.Errorf("after an application error: %d, want 1", n)
	}
	route.Done()
	resp, err := c.HTTPClient("m").Post("http://catalog.local/api/embed", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if n := c.InFlight("ep"); n != 0 {
		t.Errorf("after the catalog's client: %d, want 0", n)
	}
}

func TestProbeNow(t *testing.T) {
	b := newFakeBackend(t, "m")
	b.down.Store(true)
	c := testCatalog(t, EndpointOption{Name: "ep", BaseURL: b.URL, Models: []string{"m"}})
	defer c.Close()
	b.down.Store(false)
	c.checkAll()
	if c.endpoints[0].isHealthy() {
		t.Fatal("the endpoint has no backoff; the fixture proves nothing")
	}
	c.ProbeNow("ep")
	eventually(t, "the probe past the backoff", c.endpoints[0].isHealthy)
	if at := c.Endpoints()[0]; at.HealthyAt.IsZero() || !at.HealthyAt.Equal(at.ProbedAt) {
		t.Errorf("healthy at %v, probed at %v", at.HealthyAt, at.ProbedAt)
	}
	c.ProbeNow("nobody")
}

func TestProbeNowOneAtATime(t *testing.T) {
	entered, release := make(chan struct{}, 10), make(chan struct{})
	b := newFakeBackend(t, "m")
	c := newCatalog([]EndpointOption{{Name: "ep", BaseURL: b.URL, HTTPClient: &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			entered <- struct{}{}
			<-release
			return http.DefaultTransport.RoundTrip(r)
		})}}}, time.Hour, 5*time.Second)
	c.ProbeNow("ep")
	<-entered
	for range 5 {
		c.ProbeNow("ep")
	}
	c.checkAll()
	close(release)
	eventually(t, "the probe's answer", func() bool { return c.Holds("m") })
	c.Close()
	if n := len(entered); n != 0 {
		t.Errorf("%d more probes ran beside the first", n)
	}
}

// health from before an engine's current run is not this run's.
func TestEngineStarted(t *testing.T) {
	b := newFakeBackend(t, "m")
	c := testCatalog(t, EndpointOption{Name: "ep", BaseURL: b.URL, Models: []string{"m"}})
	defer c.Close()
	healthyAt := c.Endpoints()[0].HealthyAt

	c.EngineStarted("ep", healthyAt.Add(-time.Second))
	if !c.endpoints[0].isHealthy() {
		t.Error("health from this run was thrown away")
	}
	b.down.Store(true)
	c.EngineStarted("ep", healthyAt.Add(time.Nanosecond))
	if c.endpoints[0].isHealthy() {
		t.Error("health from the last run survived into this one")
	}
}
