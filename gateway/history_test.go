package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openziti/llm-gateway/providers"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// manualClock is a clock a test sets by hand.
type manualClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *manualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *manualClock) set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

var historyBase = time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

// the pool's first member answers its boot probe and then refuses
// connections, so the request fails over to the second. recording the first
// member picked would name 'first'.
func TestEndpointRecordedThroughFailover(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			output := captureGatewayLogs(t, true)
			first := newCountingBackend(t)
			second := providerBackend(t, &stubStreamProvider{events: []providers.StreamEvent{
				{Chunk: &providers.StreamChunk{ID: "chatcmpl-1", Choices: []providers.Choice{{Delta: &providers.Delta{Content: "hi"}}}}},
				{Done: true},
			}})
			if !stream {
				second = providerBackend(t, &stubChatProvider{resp: &providers.ChatCompletionResponse{ID: "chatcmpl-1"}})
			}
			g := catalogGateway(t, nil,
				providers.EndpointOption{Name: "first", BaseURL: first.URL, Models: []string{"llama3"}},
				providers.EndpointOption{Name: "second", BaseURL: second.URL, Models: []string{"llama3"}},
			)
			reader := gatewayMetricReader(t, g)
			first.Close() // healthy at boot, refusing now

			if rr := postCompletion(t, g, "llama3", stream); rr.Code != http.StatusOK {
				t.Fatalf("status = %d; body %s", rr.Code, rr.Body.String())
			}

			records := usageLogs(t, output)
			if len(records) != 1 || records[0]["endpoint"] != "second" {
				t.Fatalf("usage records = %#v, want one naming 'second'", records)
			}
			page, err := g.feed.read("", 10)
			if err != nil || len(page.entries) != 1 || page.entries[0].rec.endpoint != "second" {
				t.Errorf("feed = %+v (%v), want one entry naming 'second'", page.entries, err)
			}
			requests, _ := collectGatewayMetrics(t, reader)["llm_gateway.requests"].(metricdata.Sum[int64])
			if len(requests.DataPoints) != 1 {
				t.Fatalf("request counter = %#v, want one series", requests)
			}
			if v, _ := requests.DataPoints[0].Attributes.Value("endpoint"); v.AsString() != "second" {
				t.Errorf("request counter endpoint = %q, want 'second'", v.AsString())
			}
			view := g.window.read()
			if len(view.endpoints) != 1 || view.endpoints[0].name != "second" {
				t.Errorf("window endpoints = %+v, want only 'second'", view.endpoints)
			}
			if len(view.health) != 1 || view.health[0].endpoint != "first" || view.health[0].state != "unhealthy" {
				t.Errorf("health transitions = %+v, want 'first' going unhealthy on the request path", view.health)
			}
		})
	}
}

// eventClock advances one second for each SSE event the handler has written
// to rr. the handler writes rr on the test goroutine, so the clock is read
// there too and the values are deterministic.
func eventClock(rr *httptest.ResponseRecorder) func() time.Time {
	return func() time.Time {
		return historyBase.Add(time.Duration(strings.Count(rr.Body.String(), "data: ")) * time.Second)
	}
}

func timedRequest(t *testing.T, provider providers.Provider, stream bool) (map[string]any, *Gateway) {
	t.Helper()
	output := captureGatewayLogs(t, true)
	g := gatewayForCompletion(t, provider, false)
	rr := httptest.NewRecorder()
	g.now = eventClock(rr)
	g.window.now = g.now
	g.newHandler().ServeHTTP(rr, completionRequest(stream))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d; body %s", rr.Code, rr.Body.String())
	}
	records := usageLogs(t, output)
	if len(records) != 1 {
		t.Fatalf("usage records = %#v, want one", records)
	}
	return records[0], g
}

func TestTimingHostileToZero(t *testing.T) {
	content := func(s string) providers.StreamEvent {
		return providers.StreamEvent{Chunk: &providers.StreamChunk{ID: "chatcmpl-1", Choices: []providers.Choice{{Delta: &providers.Delta{Content: s}}}}}
	}
	roleOnly := providers.StreamEvent{Chunk: &providers.StreamChunk{ID: "chatcmpl-1", Choices: []providers.Choice{{Delta: &providers.Delta{Role: "assistant"}}}}}

	t.Run("stream", func(t *testing.T) {
		// events written: role (1), hello (2), world (3), [DONE] (4). the
		// first output is taken before 'hello' is written, at 1s; [DONE]
		// arrives at 3s. a role-only chunk starting the clock would give a
		// ttft of 0 and a rate of 8/3.
		record, g := timedRequest(t, &stubStreamProvider{events: []providers.StreamEvent{
			roleOnly, content("hello"), content(" world"),
			{Usage: &providers.Usage{PromptTokens: 3, CompletionTokens: 8, TotalTokens: 11}},
			{Done: true},
		}}, true)
		for name, want := range map[string]float64{"ttft_s": 1, "tokens_per_s": 4, "duration_s": 4} {
			if record[name] != want {
				t.Errorf("record[%s] = %v, want %v", name, record[name], want)
			}
		}
		b := g.window.read().models[0].buckets[0]
		if b.ttftN != 1 || b.ttftSum != 1 || b.tpsN != 1 || b.tpsSum != 4 {
			t.Errorf("window bucket = %+v, want one ttft of 1s and one rate of 4", b)
		}
	})

	t.Run("not streamed", func(t *testing.T) {
		record, g := timedRequest(t, &stubChatProvider{resp: &providers.ChatCompletionResponse{ID: "chatcmpl-1",
			Usage: &providers.Usage{PromptTokens: 3, CompletionTokens: 8, TotalTokens: 11}}}, false)
		for _, name := range []string{"ttft_s", "tokens_per_s"} {
			if v, found := record[name]; found {
				t.Errorf("non-streamed record carries %s=%v", name, v)
			}
		}
		page, _ := g.feed.read("", 10)
		if r := page.entries[0].rec.result; r.ttft != nil || r.tps != nil {
			t.Errorf("non-streamed feed entry carries timing: ttft=%v tps=%v", r.ttft, r.tps)
		}
		if b := g.window.read().models[0].buckets[0]; b.ttftN != 0 || b.ttftSum != 0 || b.tpsN != 0 {
			t.Errorf("window bucket = %+v, want no timing measured", b)
		}
	})

	t.Run("stream without usage", func(t *testing.T) {
		record, _ := timedRequest(t, &stubStreamProvider{events: []providers.StreamEvent{
			content("hello"), {Done: true},
		}}, true)
		if v, found := record["tokens_per_s"]; found {
			t.Errorf("record carries tokens_per_s=%v with no usage reported", v)
		}
		if record["ttft_s"] != 0.0 {
			// 'hello' is the first event written, so its clock reads 0s: a
			// measured zero, present in the record.
			t.Errorf("record[ttft_s] = %v, want a measured 0", record["ttft_s"])
		}
	})
}

func TestRefusalsAreCountedAndWriteNoRecord(t *testing.T) {
	for _, tt := range []struct {
		name   string
		reason string
		status int
		build  func(t *testing.T) *Gateway
	}{
		{"not found", "not_found", http.StatusNotFound, func(t *testing.T) *Gateway {
			return catalogGateway(t, nil)
		}},
		{"list unavailable", "list_unavailable", http.StatusServiceUnavailable, func(t *testing.T) *Gateway {
			return catalogGateway(t, map[providers.ProviderType]providers.Provider{
				providers.ProviderOpenAI: &failingProvider{t: t, listErr: errors.New("unreachable")},
			})
		}},
		{"exhausted pool", "unavailable", http.StatusServiceUnavailable, func(t *testing.T) *Gateway {
			return catalogGateway(t, nil, providers.EndpointOption{Name: "box", BaseURL: deadURL(t), Models: []string{"qwen3.8-27"}})
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			output := captureGatewayLogs(t, true)
			g := tt.build(t)
			if rr := postCompletion(t, g, "qwen3.8-27", false); rr.Code != tt.status {
				t.Fatalf("status = %d, want %d; body %s", rr.Code, tt.status, rr.Body.String())
			}
			if records := usageLogs(t, output); len(records) != 0 {
				t.Errorf("refusal wrote usage: %#v", records)
			}
			view := g.window.read()
			counts := map[string]int{}
			for _, b := range view.refusals {
				for reason, n := range b.byReason {
					counts[reason] += n
				}
			}
			if len(counts) != 1 || counts[tt.reason] != 1 {
				t.Errorf("refusal counts = %v, want one %s", counts, tt.reason)
			}
			if len(view.recent) != 1 || view.recent[0].model != "qwen3.8-27" || view.recent[0].reason != tt.reason {
				t.Errorf("recent refusals = %+v", view.recent)
			}
			if len(view.models) != 0 {
				t.Errorf("a refused name made a series: %+v", view.models)
			}
		})
	}
}

func TestWindow(t *testing.T) {
	clock := &manualClock{now: historyBase}
	completion := func(model string, usage *providers.Usage) usageRecord {
		return usageRecord{model: model, endpoint: "box", duration: time.Second, result: completionResult{usage: usage}}
	}

	t.Run("buckets roll over and the sixty-first minute drops the first", func(t *testing.T) {
		w := newWindow(clock.Now)
		w.recordCompletion(historyBase, completion("m", nil))
		w.recordCompletion(historyBase.Add(time.Minute+30*time.Second), completion("m", nil))
		clock.set(historyBase.Add(59 * time.Minute))
		if got := len(w.read().models[0].buckets); got != 2 {
			t.Fatalf("buckets = %d, want 2", got)
		}
		w.recordCompletion(historyBase.Add(60*time.Minute), completion("m", nil))
		clock.set(historyBase.Add(60 * time.Minute))
		buckets := w.read().models[0].buckets
		if len(buckets) != 2 || !buckets[0].start.Equal(historyBase.Add(time.Minute)) || buckets[1].requests != 1 {
			t.Errorf("buckets = %+v, want minute 1 then minute 60, the first dropped", buckets)
		}
	})

	t.Run("a model idle for an hour is gone", func(t *testing.T) {
		w := newWindow(clock.Now)
		w.recordCompletion(historyBase, completion("idle", nil))
		w.recordCompletion(historyBase.Add(30*time.Minute), completion("busy", nil))
		clock.set(historyBase.Add(59 * time.Minute))
		if got := len(w.read().models); got != 2 {
			t.Fatalf("models = %d before the hour, want 2", got)
		}
		clock.set(historyBase.Add(60 * time.Minute))
		view := w.read()
		if len(view.models) != 1 || view.models[0].name != "busy" {
			t.Errorf("models = %+v, want only 'busy'", view.models)
		}
		if len(w.models) != 1 {
			t.Errorf("idle series still held: %d", len(w.models))
		}
	})

	t.Run("rings stay at their bounds", func(t *testing.T) {
		w := newWindow(clock.Now)
		for i := range windowRefusals + 25 {
			w.recordRefusal(historyBase, "not_found", fmt.Sprintf("m%d", i))
		}
		for i := range windowTransitions + 25 {
			w.recordTransition(fmt.Sprintf("e%d", i), i%2 == 0, historyBase)
		}
		view := w.read()
		if len(view.recent) != windowRefusals || view.recent[len(view.recent)-1].model != fmt.Sprintf("m%d", windowRefusals+24) {
			t.Errorf("recent refusals = %d ending %+v, want %d ending with the newest", len(view.recent), view.recent[len(view.recent)-1], windowRefusals)
		}
		if len(view.health) != windowTransitions || view.health[0].endpoint != "e25" {
			t.Errorf("transitions = %d starting %+v, want %d starting at e25", len(view.health), view.health[0], windowTransitions)
		}
	})

	t.Run("usage count covers only completions that reported", func(t *testing.T) {
		clock.set(historyBase)
		w := newWindow(clock.Now)
		w.recordCompletion(historyBase, completion("m", &providers.Usage{PromptTokens: 10, CompletionTokens: 5}))
		w.recordCompletion(historyBase, completion("m", nil))
		b := w.read().models[0].buckets[0]
		if b.requests != 2 || b.usageN != 1 || b.promptTokens != 10 || b.completionTokens != 5 {
			t.Errorf("bucket = %+v, want 2 requests, usage count 1, and only the first's tokens", b)
		}
	})
}

func TestRequestFeedPositions(t *testing.T) {
	f := newRequestFeed()
	add := func(n int) {
		for range n {
			f.add(historyBase, usageRecord{model: "m"})
		}
	}
	seqs := func(p feedPage) []uint64 {
		var out []uint64
		for _, e := range p.entries {
			out = append(out, e.seq)
		}
		return out
	}
	pos := func(seq uint64) string { return fmt.Sprintf("%s-%d", f.boot, seq) }

	add(5)
	page, err := f.read(pos(3), 100)
	if err != nil || page.gap || fmt.Sprint(seqs(page)) != "[4 5]" || page.next != pos(5) {
		t.Errorf("after 3: %v next %s gap %v err %v, want [4 5] next %s", seqs(page), page.next, page.gap, err, pos(5))
	}
	page, _ = f.read(pos(5), 100)
	if len(page.entries) != 0 || page.gap || page.next != pos(5) {
		t.Errorf("after the newest: %v next %s gap %v, want nothing, same position", seqs(page), page.next, page.gap)
	}

	add(feedEntries) // seqs 6..1005 held; 1..5 dropped
	page, _ = f.read(pos(2), 3)
	if !page.gap || fmt.Sprint(seqs(page)) != "[6 7 8]" || page.next != pos(8) {
		t.Errorf("dropped position: %v gap %v next %s, want gap from 6", seqs(page), page.gap, page.next)
	}
	page, _ = f.read(pos(5), 1)
	if page.gap || fmt.Sprint(seqs(page)) != "[6]" {
		t.Errorf("position just before the oldest: %v gap %v, want [6] and no gap", seqs(page), page.gap)
	}
	page, _ = f.read("00000000-900", 2)
	if !page.gap || fmt.Sprint(seqs(page)) != "[6 7]" {
		t.Errorf("foreign boot: %v gap %v, want gap from the oldest", seqs(page), page.gap)
	}
	page, _ = f.read("", 3)
	if page.gap || fmt.Sprint(seqs(page)) != "[1003 1004 1005]" || page.next != pos(1005) {
		t.Errorf("no position: %v next %s, want the latest three", seqs(page), page.next)
	}
	for _, bad := range []string{"nonsense", "abc-x", "-4", "abc--4"} {
		if _, err := f.read(bad, 10); !errors.Is(err, errBadPosition) {
			t.Errorf("read(%q) = %v, want errBadPosition", bad, err)
		}
	}
}

func TestHealthGaugeReadsCatalog(t *testing.T) {
	up := newCountingBackend(t, "m")
	g := catalogGateway(t, nil,
		providers.EndpointOption{Name: "up", BaseURL: up.URL},
		providers.EndpointOption{Name: "down", BaseURL: deadURL(t)},
	)
	reader := gatewayMetricReader(t, g)
	gauge, ok := collectGatewayMetrics(t, reader)["llm_gateway.endpoint.healthy"].(metricdata.Gauge[int64])
	if !ok {
		t.Fatal("health gauge not collected")
	}
	got := map[string]int64{}
	for _, dp := range gauge.DataPoints {
		v, _ := dp.Attributes.Value(attribute.Key("endpoint"))
		got[v.AsString()] = dp.Value
	}
	if len(got) != 2 || got["up"] != 1 || got["down"] != 0 {
		t.Errorf("gauge = %v, want up=1 down=0", got)
	}
}

func TestInFlightCount(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	g := gatewayForCompletion(t, &blockingProvider{entered: entered, release: release}, false)
	done := make(chan struct{})
	go func() {
		defer close(done)
		g.newHandler().ServeHTTP(httptest.NewRecorder(), completionRequest(false))
	}()
	<-entered
	if n := g.inFlight.Load(); n != 1 {
		t.Errorf("in flight = %d during a request, want 1", n)
	}
	close(release)
	<-done
	if n := g.inFlight.Load(); n != 0 {
		t.Errorf("in flight = %d after, want 0", n)
	}
}

// blockingProvider holds a completion until released.
type blockingProvider struct {
	stubChatProvider
	entered, release chan struct{}
}

func (p *blockingProvider) ChatCompletion(ctx context.Context, _ *providers.ChatCompletionRequest) (*providers.ChatCompletionResponse, error) {
	close(p.entered)
	<-p.release
	return &providers.ChatCompletionResponse{ID: "chatcmpl-1"}, nil
}
