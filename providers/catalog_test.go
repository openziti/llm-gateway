package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/michaelquigley/df/dl"
)

func TestIsNetworkError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"eof", io.EOF, true},
		{"unexpected eof wrapped", fmt.Errorf("read: %w", io.ErrUnexpectedEOF), true},
		{"net timeout wrapped in url.Error", &url.Error{Op: "Get", Err: netTimeout{}}, true},
		{"context canceled", context.Canceled, false},
		{"context canceled wrapped in url.Error", &url.Error{Op: "Get", Err: context.Canceled}, false},
		{"context deadline exceeded", context.DeadlineExceeded, false},
		{"context deadline exceeded wrapped in url.Error", &url.Error{Op: "Get", Err: context.DeadlineExceeded}, false},
		{"application error", fmt.Errorf("model not found"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isNetworkError(tt.err); got != tt.want {
				t.Errorf("isNetworkError(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

// netTimeout is a minimal net.Error for exercising the transport-failure branch.
type netTimeout struct{}

func (netTimeout) Error() string   { return "i/o timeout" }
func (netTimeout) Timeout() bool   { return true }
func (netTimeout) Temporary() bool { return true }

var _ net.Error = netTimeout{}

// fakeBackend is an OpenAI-compatible httptest backend that lists the models
// it is given, answers 200 to a completion for any model, and counts what it
// receives.
type fakeBackend struct {
	*httptest.Server
	models []string
	down   atomic.Bool  // listing and completions answer 503
	status atomic.Int32 // completion status when not 0 or 200
	chats  atomic.Int64
	lists  atomic.Int64
	other  atomic.Int64
}

func newFakeBackend(t *testing.T, models ...string) *fakeBackend {
	t.Helper()
	b := &fakeBackend{models: models}
	b.Server = httptest.NewServer(http.HandlerFunc(b.serve))
	t.Cleanup(b.Close)
	return b
}

func (b *fakeBackend) serve(w http.ResponseWriter, r *http.Request) {
	if b.down.Load() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	switch r.URL.Path {
	case "/v1/models":
		b.lists.Add(1)
		var resp ModelsResponse
		resp.Object = "list"
		for _, id := range b.models {
			resp.Data = append(resp.Data, Model{ID: id, Object: "model", OwnedBy: "fake"})
		}
		json.NewEncoder(w).Encode(resp)
	case "/v1/chat/completions":
		b.chats.Add(1)
		if status := int(b.status.Load()); status != 0 && status != http.StatusOK {
			w.WriteHeader(status)
			io.WriteString(w, `{"error":{"message":"model not found","type":"not_found_error"}}`)
			return
		}
		var req ChatCompletionRequest
		json.NewDecoder(r.Body).Decode(&req)
		if req.Stream {
			sse := NewSSEWriter(w)
			sse.WriteHeaders()
			sse.WriteChunk(&StreamChunk{ID: "c1", Choices: []Choice{{Index: 0, Delta: &Delta{Content: "ok"}}}})
			sse.WriteDone()
			return
		}
		json.NewEncoder(w).Encode(ChatCompletionResponse{ID: "c1", Model: req.Model})
	default:
		b.other.Add(1)
		w.Write([]byte(`{"ok":true}`))
	}
}

// deadURL returns the address of a listener that has been closed, so a dial to
// it is refused.
func deadURL(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	return "http://" + addr
}

// testCatalog builds a catalog and runs its boot pass without starting the
// background loop, so a test drives every later probe pass itself.
func testCatalog(t *testing.T, opts ...EndpointOption) *Catalog {
	t.Helper()
	c := newCatalog(opts, time.Hour, 2*time.Second)
	c.bootPass()
	return c
}

func chat(t *testing.T, c *Catalog, model string, stream bool) error {
	t.Helper()
	p := c.pool(model)
	if p == nil {
		t.Fatalf("catalog does not hold '%s'", model)
	}
	route := &Route{Type: ProviderLocal, pool: p}
	req := &ChatCompletionRequest{Model: model, Messages: []Message{{Role: "user", Content: "hi"}}}
	if !stream {
		_, err := route.ChatCompletion(context.Background(), req)
		return err
	}
	events, err := route.ChatCompletionStream(context.Background(), req)
	if err != nil {
		return err
	}
	for range events {
	}
	return nil
}

func TestCatalogSelectsByModel(t *testing.T) {
	// both backends answer 200 to any model, so only selection keeps a request
	// for 'a' off the endpoint that serves 'b'.
	a := newFakeBackend(t, "a")
	b := newFakeBackend(t, "b")
	c := testCatalog(t,
		EndpointOption{Name: "ep-a", BaseURL: a.URL},
		EndpointOption{Name: "ep-b", BaseURL: b.URL},
	)

	for i := range 100 {
		if err := chat(t, c, "a", i%2 == 0); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	client := c.HTTPClient("a")
	for _, path := range []string{"/api/embed", "/v1/chat/completions"} { // embedding, classifier
		resp, err := client.Post("http://catalog.local"+path, "application/json", strings.NewReader(`{"model":"a"}`))
		if err != nil {
			t.Fatalf("catalog client %s: %v", path, err)
		}
		resp.Body.Close()
	}

	if got := a.chats.Load(); got != 101 {
		t.Errorf("endpoint serving 'a' received %d completions, want 101", got)
	}
	if got := a.other.Load(); got != 1 {
		t.Errorf("endpoint serving 'a' received %d embedding calls, want 1", got)
	}
	if got := b.chats.Load() + b.other.Load(); got != 0 {
		t.Errorf("endpoint serving only 'b' received %d requests for 'a'", got)
	}
}

func TestCatalogWeightsInsidePool(t *testing.T) {
	light := newFakeBackend(t, "m")
	heavy := newFakeBackend(t, "m")
	other := newFakeBackend(t, "other")
	c := testCatalog(t,
		EndpointOption{Name: "light", BaseURL: light.URL, Weight: 1},
		EndpointOption{Name: "heavy", BaseURL: heavy.URL, Weight: 3},
		EndpointOption{Name: "other", BaseURL: other.URL, Weight: 5},
	)
	for i := range 400 {
		if err := chat(t, c, "m", false); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	if light.chats.Load() != 100 || heavy.chats.Load() != 300 {
		t.Errorf("weights 1:3 gave %d:%d, want 100:300", light.chats.Load(), heavy.chats.Load())
	}
	if other.chats.Load() != 0 {
		t.Errorf("endpoint serving another model received %d requests", other.chats.Load())
	}
}

func TestCatalogFailover(t *testing.T) {
	t.Run("refused connection fails over", func(t *testing.T) {
		live := newFakeBackend(t, "m")
		c := testCatalog(t,
			EndpointOption{Name: "dead", BaseURL: deadURL(t), Models: []string{"m"}},
			EndpointOption{Name: "live", BaseURL: live.URL, Models: []string{"m"}},
		)
		for _, stream := range []bool{false, true} {
			// the boot pass found 'dead' down; mark it healthy so the rotation
			// reaches it, as it would between probes.
			c.endpoints[0].setHealthy(true)
			c.pool("m").counter.Store(0) // start the walk at 'dead'
			if err := chat(t, c, "m", stream); err != nil {
				t.Fatalf("stream=%v: %v", stream, err)
			}
			if c.endpoints[0].isHealthy() {
				t.Errorf("stream=%v: refusing member still healthy", stream)
			}
		}
		if live.chats.Load() != 2 {
			t.Errorf("live member served %d, want 2", live.chats.Load())
		}
	})

	t.Run("application error is not retried", func(t *testing.T) {
		first := newFakeBackend(t, "m")
		second := newFakeBackend(t, "m")
		first.status.Store(http.StatusNotFound)
		c := testCatalog(t,
			EndpointOption{Name: "first", BaseURL: first.URL},
			EndpointOption{Name: "second", BaseURL: second.URL},
		)
		c.pool("m").counter.Store(0)
		err := chat(t, c, "m", false)
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Type != ErrorTypeNotFound {
			t.Fatalf("error = %v, want the member's not_found_error", err)
		}
		if second.chats.Load() != 0 || !c.endpoints[0].isHealthy() {
			t.Errorf("a 404 was retried (%d) or marked its member down", second.chats.Load())
		}
	})

	t.Run("cancelled context fails over nowhere", func(t *testing.T) {
		first := newFakeBackend(t, "m")
		second := newFakeBackend(t, "m")
		c := testCatalog(t,
			EndpointOption{Name: "first", BaseURL: first.URL},
			EndpointOption{Name: "second", BaseURL: second.URL},
		)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		route := &Route{Type: ProviderLocal, pool: c.pool("m")}
		_, err := route.ChatCompletion(ctx, &ChatCompletionRequest{Model: "m"})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
		for _, ep := range c.endpoints {
			if !ep.isHealthy() {
				t.Errorf("cancellation marked '%s' unhealthy", ep.name)
			}
		}
		if first.chats.Load()+second.chats.Load() != 0 {
			t.Error("a cancelled request reached a member")
		}
	})
}

func TestCatalogOneAttemptThenUnavailable(t *testing.T) {
	var attempts atomic.Int64
	dead := deadURL(t)
	counting := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/v1/chat/completions" {
			attempts.Add(1)
		}
		return http.DefaultTransport.RoundTrip(r)
	})}
	c := testCatalog(t, EndpointOption{Name: "secret-host", BaseURL: dead, HTTPClient: counting, Models: []string{"m"}})
	if c.endpoints[0].isHealthy() {
		t.Fatal("boot pass left a refusing endpoint healthy")
	}

	err := chat(t, c, "m", false)
	var unavailable *UnavailableError
	if !errors.As(err, &unavailable) {
		t.Fatalf("error = %v, want *UnavailableError", err)
	}
	if attempts.Load() != 1 {
		t.Errorf("unhealthy pool got %d attempts, want exactly 1", attempts.Load())
	}
	msg := unavailable.APIError().Message
	if !strings.Contains(msg, "'m'") || strings.Contains(msg, "secret-host") || strings.Contains(msg, dead) {
		t.Errorf("message %q must name the model and no endpoint", msg)
	}
	if unavailable.APIError().Type != ErrorTypeServiceUnavailable {
		t.Errorf("type = %q, want service_unavailable", unavailable.APIError().Type)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCatalogDeclaredAndDiscovered(t *testing.T) {
	t.Run("declaration replaces listing", func(t *testing.T) {
		b := newFakeBackend(t, "listed")
		c := testCatalog(t, EndpointOption{Name: "ep", BaseURL: b.URL, Models: []string{"declared"}})
		if !c.Holds("declared") || c.Holds("listed") {
			t.Errorf("catalog holds %v, want only the declaration", c.Models())
		}
	})

	t.Run("discovered endpoint keeps its last list while down", func(t *testing.T) {
		b := newFakeBackend(t, "m")
		c := testCatalog(t, EndpointOption{Name: "ep", BaseURL: b.URL})
		b.down.Store(true)
		c.checkAll()
		if c.endpoints[0].isHealthy() || !c.Holds("m") {
			t.Errorf("down endpoint: healthy=%v holds=%v, want unhealthy and still held", c.endpoints[0].isHealthy(), c.Holds("m"))
		}
	})

	t.Run("down since boot contributes nothing", func(t *testing.T) {
		c := testCatalog(t, EndpointOption{Name: "ep", BaseURL: deadURL(t)})
		if len(c.Models()) != 0 {
			t.Errorf("catalog holds %v, want nothing", c.Models())
		}
	})

	t.Run("mismatch shows both lists and logs once", func(t *testing.T) {
		output := captureLogs(t)
		b := newFakeBackend(t, "listed-only", "both")
		c := testCatalog(t, EndpointOption{Name: "ep", BaseURL: b.URL, Models: []string{"both", "declared-only"}})
		for range 3 {
			c.checkAll()
		}
		mm := c.endpoints[0].currentMismatch()
		if mm == nil || !slices.Equal(mm.Missing, []string{"declared-only"}) || !slices.Equal(mm.Extra, []string{"listed-only"}) {
			t.Fatalf("mismatch = %+v, want missing [declared-only] and extra [listed-only]", mm)
		}
		if n := strings.Count(output.String(), "declares models its listing lacks"); n != 1 {
			t.Errorf("mismatch logged %d times across identical probes, want 1", n)
		}
	})

	t.Run("a failing probe is an error once", func(t *testing.T) {
		output := captureLogs(t)
		b := newFakeBackend(t, "m")
		c := testCatalog(t, EndpointOption{Name: "ep", BaseURL: b.URL})
		b.Close()
		for range 2 {
			for range 3 {
				c.probe(c.endpoints[0], time.Now())
			}
			c.setHealthy(c.endpoints[0], true) // up again, and off again
		}
		errors, downs := strings.Count(output.String(), "health check 'ep' failed"), strings.Count(output.String(), "is now unhealthy")
		if errors != 2 || downs != 2 {
			t.Errorf("logged %d failures and %d changes above debug, want one of each for each time it went down:\n%s", errors, downs, output)
		}
	})

	t.Run("declared endpoint down since boot has no mismatch", func(t *testing.T) {
		c := testCatalog(t, EndpointOption{Name: "ep", BaseURL: deadURL(t), Models: []string{"m"}})
		if mm := c.endpoints[0].currentMismatch(); mm != nil {
			t.Errorf("mismatch = %+v, want none before any listing", mm)
		}
		if !c.Holds("m") {
			t.Error("a declared model must stay in the catalog while its endpoint is down")
		}
	})
}

func TestCatalogBoot(t *testing.T) {
	t.Run("discovered model routable at return", func(t *testing.T) {
		b := newFakeBackend(t, "m")
		c := NewCatalog([]EndpointOption{{Name: "ep", BaseURL: b.URL}}, time.Hour, 2*time.Second, nil)
		defer c.Close()
		if !c.Holds("m") {
			t.Fatal("NewCatalog returned before the discovered model was held")
		}
	})

	t.Run("slow endpoint holds boot no longer than the timeout", func(t *testing.T) {
		release := make(chan struct{})
		slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		defer slow.Close()
		defer close(release)
		fast := newFakeBackend(t, "m")

		began := time.Now()
		c := NewCatalog([]EndpointOption{
			{Name: "slow", BaseURL: slow.URL},
			{Name: "fast", BaseURL: fast.URL},
		}, time.Hour, 300*time.Millisecond, nil)
		defer c.Close()
		if took := time.Since(began); took > 2*time.Second {
			t.Errorf("boot took %s, want about one 300ms timeout", took)
		}
		if !c.Holds("m") || c.endpoints[0].isHealthy() {
			t.Errorf("boot: holds m=%v, slow healthy=%v", c.Holds("m"), c.endpoints[0].isHealthy())
		}
	})
}

func captureLogs(t *testing.T) *syncBuffer {
	t.Helper()
	output := &syncBuffer{}
	opts := dl.DefaultOptions()
	opts.UseColor = false
	opts.Output = output
	dl.Init(opts)
	t.Cleanup(func() { dl.Init() })
	return output
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestCatalogTransportReplaysFullBodyOnFailover(t *testing.T) {
	var received []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			io.WriteString(w, `{"object":"list","data":[]}`)
			return
		}
		received, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	// the dead endpoint refuses connections; the walk starts there and must
	// fail over to the live endpoint with the body intact.
	c := testCatalog(t,
		EndpointOption{Name: "dead", BaseURL: deadURL(t), Models: []string{"test"}},
		EndpointOption{Name: "live", BaseURL: srv.URL, Models: []string{"test"}},
	)
	c.endpoints[0].setHealthy(true)
	c.pool("test").counter.Store(0)

	body := `{"model":"test","input":["hello world"]}`
	resp, err := c.HTTPClient("test").Post("http://catalog.local/api/embed", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("failover round trip failed: %v", err)
	}
	resp.Body.Close()

	if string(received) != body {
		t.Errorf("failover delivered body %q, want %q", received, body)
	}
}

// bodyReadErrorTransport returns valid headers but a body that fails mid-read,
// simulating a connection dropped after headers arrive.
type bodyReadErrorTransport struct{}

func (bodyReadErrorTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF)),
	}, nil
}

func TestCatalogTransportFailsOverOnBodyReadError(t *testing.T) {
	var served bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served = true
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	// the flaky endpoint returns headers then a body that dies with
	// ErrUnexpectedEOF; that read failure must fail over, not reach the caller.
	c := testCatalog(t,
		EndpointOption{Name: "flaky", BaseURL: "http://flaky.local", HTTPClient: &http.Client{Transport: bodyReadErrorTransport{}}, Models: []string{"m"}},
		EndpointOption{Name: "live", BaseURL: srv.URL, Models: []string{"m"}},
	)
	c.endpoints[0].setHealthy(true)
	c.pool("m").counter.Store(0)
	served = false

	resp, err := c.HTTPClient("m").Post("http://catalog.local/api/embed", "application/json", strings.NewReader(`{"input":["x"]}`))
	if err != nil {
		t.Fatalf("expected failover to succeed, got %v", err)
	}
	got, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("body read after failover failed: %v", err)
	}
	if !served || string(got) != `{"ok":true}` {
		t.Errorf("failover did not reach the live endpoint; served=%v body=%q", served, got)
	}
}

func TestCatalogTransportRefusesUnheldModel(t *testing.T) {
	b := newFakeBackend(t, "m")
	c := testCatalog(t, EndpointOption{Name: "ep", BaseURL: b.URL})
	if _, err := c.HTTPClient("absent").Get("http://catalog.local/v1/models"); err == nil {
		t.Fatal("a model the catalog does not hold must be an error from the transport")
	}
	if b.other.Load() != 0 {
		t.Error("a request for an unheld model reached an endpoint")
	}
}

// every health flip reaches the transition hook from the probe loop: an
// endpoint found down at boot, one that goes down, and one that comes back.
// the request path's report is covered through the gateway.
func TestCatalogTransitionHookFromProbe(t *testing.T) {
	type flip struct {
		endpoint string
		healthy  bool
	}
	var mu sync.Mutex
	var flips []flip
	up := newFakeBackend(t, "m")
	c := newCatalog([]EndpointOption{
		{Name: "up", BaseURL: up.URL},
		{Name: "dead", BaseURL: deadURL(t)},
	}, time.Hour, 2*time.Second)
	c.onTransition = func(endpoint string, healthy bool, _ time.Time) {
		mu.Lock()
		defer mu.Unlock()
		flips = append(flips, flip{endpoint, healthy})
	}
	got := func() []flip {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(flips)
	}

	c.bootPass()
	if f := got(); !slices.Equal(f, []flip{{"dead", false}}) {
		t.Fatalf("after boot: %v, want only 'dead' going unhealthy", f)
	}
	up.down.Store(true)
	c.checkAll()
	up.down.Store(false)
	c.endpoints[0].mu.Lock()
	c.endpoints[0].nextCheck = time.Time{} // skip the backoff
	c.endpoints[0].mu.Unlock()
	c.checkAll()
	if f := got(); !slices.Equal(f, []flip{{"dead", false}, {"up", false}, {"up", true}}) {
		t.Errorf("flips = %v, want 'up' down and back after boot's 'dead'", f)
	}
}
