package status

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/michaelquigley/df/dd"
)

var at = time.Date(2026, 12, 9, 10, 4, 5, 250000000, time.UTC)

func ptr[T any](v T) *T { return &v }

// each type is unbound to the names a reader decodes, every one pinned here,
// and binds back to the value it came from.
func TestWireRoundTrip(t *testing.T) {
	for _, tt := range []struct {
		name  string
		value any
		keys  []string
	}{
		{"snapshot", &Snapshot{
			Version: "v0.1.x", Boot: "0a1b2c3d", StartedAt: at, UptimeS: 12.5, InFlight: 2,
			Endpoints: []Endpoint{{Name: "box", State: "healthy", Models: []string{"m"}, ModelsSource: "discovered"}},
			Models:    []Model{{ID: "m", Pool: []string{"box"}, Servable: true}},
			Hosted:    []Hosted{{Provider: "openai", State: "unavailable"}},
		}, []string{"boot", "endpoints", "hosted", "in_flight", "models", "started_at", "uptime_s", "version"}},
		{"endpoint", &Endpoint{
			Name: "box", State: "unhealthy", ProbedAt: ptr(at), ProbeS: ptr(0.25), ModelsSource: "declared",
			Models: []string{"m"}, Mismatch: &Mismatch{Missing: []string{"m"}, Extra: []string{"n"}},
		}, []string{"mismatch", "models", "models_source", "name", "probe_s", "probed_at", "state"}},
		{"who am i", &WhoAmI{Name: "alice", Level: "consumer", Models: []string{"m"}, Version: "v1.2.3", Hash: "abc1234"},
			[]string{"hash", "level", "models", "name", "version"}},
		{"mismatch", &Mismatch{Missing: []string{"m"}, Extra: []string{"n"}}, []string{"extra", "missing"}},
		{"model", &Model{ID: "m", Pool: []string{"a", "b"}, Servable: true}, []string{"id", "pool", "servable"}},
		{"hosted", &Hosted{Provider: "anthropic", State: "available", FetchedAt: ptr(at), Models: 9},
			[]string{"fetched_at", "models", "provider", "state"}},
		{"window", &Window{
			BucketS:   60,
			Endpoints: []Series{{Name: "box", Buckets: []Bucket{{Start: at, Requests: 1}}}},
			Models:    []Series{{Name: "m", Buckets: []Bucket{{Start: at, Requests: 1}}}},
			Refusals:  []RefusalBucket{{Start: at, ByReason: map[string]int{"not_found": 2}}},
			Recent:    []Refusal{{At: at, Reason: "not_found", Model: "qwen3.8-27"}},
			Health:    []Transition{{At: at, Endpoint: "box", State: "unhealthy"}},
		}, []string{"bucket_s", "endpoints", "health", "models", "recent", "refusals"}},
		{"series", &Series{Name: "m", Buckets: []Bucket{{Start: at}}}, []string{"buckets", "name"}},
		{"bucket", &Bucket{
			Start: at, Requests: 3, Errors: 1, DurationSumS: 4.5, TTFTCount: 2, TTFTSumS: 1.5,
			TPSCount: 1, TPSSum: 40, UsageCount: 2, PromptTokens: 30, CompletionTokens: 80,
		}, []string{"completion_tokens", "duration_sum_s", "errors", "prompt_tokens", "requests", "start",
			"tps_count", "tps_sum", "ttft_count", "ttft_sum_s", "usage_count"}},
		{"refusal bucket", &RefusalBucket{Start: at, ByReason: map[string]int{"unavailable": 1}}, []string{"by_reason", "start"}},
		{"refusal", &Refusal{At: at, Reason: "list_unavailable", Model: "claude-x"}, []string{"at", "model", "reason"}},
		{"transition", &Transition{At: at, Endpoint: "box", State: "healthy"}, []string{"at", "endpoint", "state"}},
		{"request page", &RequestPage{Requests: []Request{{Seq: 1, At: at}}, Next: "0a1b2c3d-1", Gap: true},
			[]string{"gap", "next", "requests"}},
		{"request", &Request{
			Seq: 7, At: at, Key: "alice", Run: "r-1", Provider: "local", Endpoint: "box", Model: "m",
			Streaming: true, UsageReported: true, PromptTokens: ptr(3), CompletionTokens: ptr(8), TotalTokens: ptr(11),
			DurationS: 4, TTFTS: ptr(1.0), TokensPerS: ptr(4.0), CompletionID: "chatcmpl-1", ErrorType: "",
		}, []string{"at", "completion_id", "completion_tokens", "duration_s", "endpoint", "error_type", "key",
			"model", "prompt_tokens", "provider", "run", "seq", "streaming", "tokens_per_s", "total_tokens",
			"ttft_s", "usage_reported"}},
		{"snapshot with hosts", &Snapshot{StartedAt: at, Endpoints: []Endpoint{}, Models: []Model{}, Hosted: []Hosted{},
			Hosts: []Host{{Name: "box", GPUs: []GPU{}, Engines: []Engine{}, Claims: []Claim{}}}},
			[]string{"boot", "endpoints", "hosted", "hosts", "in_flight", "models", "started_at", "uptime_s", "version"}},
		{"linked endpoint", &Endpoint{Name: "box", State: "loading", Engine: "box/qwen", Models: []string{"m"}},
			[]string{"engine", "models", "models_source", "name", "state"}},
		{"host", &Host{
			Name: "box", Reachable: true, PolledAt: ptr(at), GraceS: ptr(120.0),
			GPUs: []GPU{{Index: 0}}, Engines: []Engine{{Name: "qwen", GPUs: []int{0}, Endpoints: []string{"box"}}},
			Claims: []Claim{{GPU: 0, Since: at, Stopped: []string{}, Conflicts: []string{}}},
		}, []string{"claims", "engines", "gpus", "grace_s", "name", "polled_at", "reachable"}},
		{"gpu", &GPU{Index: 1, UUID: "GPU-1", Name: "fake", MemoryUsedMiB: ptr(int64(1)), MemoryTotalMiB: ptr(int64(3)),
			OtherMiB: ptr(int64(0)), UtilizationPct: ptr(0.0)},
			[]string{"index", "memory_total_mib", "memory_used_mib", "name", "other_mib", "utilization_pct", "uuid"}},
		{"engine", &Engine{Name: "qwen", GPUs: []int{0}, State: "ready", Since: ptr(at), Endpoints: []string{"box"},
			LastChange: &Change{When: at, Verb: "start", By: "michael", Why: "testing"}},
			[]string{"endpoints", "gpus", "last_change", "name", "since", "state"}},
		{"change", &Change{When: at, Verb: "start", By: "michael", Why: "testing"}, []string{"by", "verb", "when", "why"}},
		{"claim", &Claim{GPU: 0, State: "pending", Since: at, GraceUntil: ptr(at), By: ptr("michael"), Note: ptr(""),
			Stopped: []string{"qwen"}, Conflicts: []string{}},
			[]string{"by", "conflicts", "gpu", "grace_until", "note", "since", "state", "stopped"}},
		{"engine request", &EngineRequest{Why: "testing"}, []string{"why"}},
		{"claim request", &ClaimRequest{Note: "rendering", Grace: "none"}, []string{"grace", "note"}},
		{"action log", &ActionLog{Actions: []Action{{At: at}}}, []string{"actions"}},
		{"action", &Action{At: at, By: "michael", Verb: "stop", Target: "box/qwen", Why: "testing", Outcome: "failed", Error: "refused"},
			[]string{"at", "by", "error", "outcome", "target", "verb", "why"}},
		{"window with gpus", &Window{BucketS: 60, Endpoints: []Series{}, Models: []Series{}, Refusals: []RefusalBucket{},
			Recent: []Refusal{}, Health: []Transition{}, GPUs: []GPUSeries{{Name: "box/0", Buckets: []GPUBucket{{Start: at}}}}},
			[]string{"bucket_s", "endpoints", "gpus", "health", "models", "recent", "refusals"}},
		{"gpu bucket", &GPUBucket{Start: at, Samples: 2, UtilizationSum: 50, MemoryUsedSum: 9, OtherSum: 4},
			[]string{"memory_used_sum", "other_sum", "samples", "start", "utilization_sum"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			raw, err := dd.Unbind(tt.value)
			if err != nil {
				t.Fatalf("Unbind() = %v", err)
			}
			if got := sortedKeys(raw); !slices.Equal(got, tt.keys) {
				t.Errorf("keys = %v, want %v", got, tt.keys)
			}
			data, err := dd.UnbindJSON(tt.value)
			if err != nil {
				t.Fatalf("UnbindJSON() = %v", err)
			}
			back := reflect.New(reflect.TypeOf(tt.value).Elem())
			if err := dd.BindJSON(back.Interface(), data); err != nil {
				t.Fatalf("BindJSON() = %v", err)
			}
			if !reflect.DeepEqual(back.Interface(), tt.value) {
				t.Errorf("round trip = %+v, want %+v", back.Elem().Interface(), reflect.ValueOf(tt.value).Elem().Interface())
			}
		})
	}
}

// a measurement that was not taken is absent from the wire, never a zero.
func TestAbsentMeasurementsAreOmitted(t *testing.T) {
	for _, tt := range []struct {
		name   string
		value  any
		absent []string
	}{
		{"request", &Request{Seq: 1, At: at}, []string{"completion_tokens", "prompt_tokens", "tokens_per_s", "total_tokens", "ttft_s"}},
		{"endpoint", &Endpoint{Name: "box"}, []string{"mismatch", "probe_s", "probed_at"}},
		{"hosted", &Hosted{Provider: "openai", State: "unavailable"}, []string{"fetched_at"}},
		{"host", &Host{Name: "box"}, []string{"grace_s", "polled_at"}},
		{"gpu", &GPU{Index: 0}, []string{"memory_total_mib", "memory_used_mib", "other_mib", "utilization_pct"}},
		{"engine", &Engine{Name: "qwen"}, []string{"last_change", "since"}},
		{"claim", &Claim{GPU: 0, Since: at}, []string{"by", "grace_until", "note"}},
		{"action", &Action{At: at}, []string{"error"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			raw, err := dd.Unbind(tt.value)
			if err != nil {
				t.Fatal(err)
			}
			for _, key := range tt.absent {
				if v, found := raw[key]; found {
					t.Errorf("%s present as %v, want absent", key, v)
				}
			}
		})
	}
}

// a newer hub's fields are ignored by an older reader's forgiving bind.
func TestReaderIgnoresUnknownFields(t *testing.T) {
	var s Snapshot
	if err := dd.BindJSON(&s, []byte(`{"version":"v9","hosts":[{"name":"box"}],"in_flight":3}`)); err != nil {
		t.Fatalf("BindJSON() = %v, want nil", err)
	}
	if s.Version != "v9" || s.InFlight != 3 {
		t.Errorf("snapshot = %+v", s)
	}
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
