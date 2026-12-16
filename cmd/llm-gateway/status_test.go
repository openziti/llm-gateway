package main

import (
	"bytes"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/michaelquigley/df/dd"
	"github.com/openziti/llm-gateway/providers"
	"github.com/openziti/llm-gateway/status"
)

var hubStart = time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

func ptr[T any](v T) *T { return &v }

// testHub plays a gateway's status surface. a request whose bearer key is not
// level's own is answered as the gateway answers a key below the route's need.
func testHub(t *testing.T, newServer func(http.Handler) *httptest.Server, rootKey, readKey string) *httptest.Server {
	t.Helper()
	now := hubStart.Add(90 * time.Minute)
	snapshot := &status.Snapshot{
		Version: "v9.9.9", Boot: "0a1b2c3d", StartedAt: hubStart, UptimeS: 5400, InFlight: 2,
		Endpoints: []status.Endpoint{
			{Name: "box-3090", State: "healthy", ProbedAt: ptr(now.Add(-20 * time.Second)), ProbeS: ptr(0.012),
				ModelsSource: "discovered", Models: []string{"qwen3.8-27b"}},
			{Name: "box-5090", State: "unhealthy", ModelsSource: "declared", Models: []string{"qwen3.8-27b"},
				Mismatch: &status.Mismatch{Extra: []string{"qwen3.8-27b-fp8"}}},
		},
		Models: []status.Model{{ID: "qwen3.8-27b", Pool: []string{"box-3090", "box-5090"}, Servable: true}},
	}
	window := &status.Window{
		BucketS: 60,
		Models: []status.Series{{Name: "qwen3.8-27b", Buckets: []status.Bucket{
			// outside the fifteen minutes: must not count.
			{Start: now.Add(-30 * time.Minute), Requests: 100, Errors: 100, DurationSumS: 1000},
			{Start: now.Add(-5 * time.Minute), Requests: 4, Errors: 1, DurationSumS: 8, TTFTCount: 2, TTFTSumS: 1, TPSCount: 2, TPSSum: 80},
		}}},
		Recent: []status.Refusal{{At: now.Add(-time.Minute), Reason: "not_found", Model: "qwen3.8-27"}},
	}
	page := &status.RequestPage{Next: "0a1b2c3d-7", Requests: []status.Request{{
		Seq: 7, At: now, Key: "alice", Provider: "local", Endpoint: "box-3090", Model: "qwen3.8-27b",
		Streaming: true, DurationS: 2, TTFTS: ptr(0.5), TokensPerS: ptr(40.0), TotalTokens: ptr(90),
	}}}

	write := func(w http.ResponseWriter, body any) {
		if err := dd.UnbindJSONWriter(body, w); err != nil {
			t.Error(err)
		}
	}
	gate := func(need string, body any) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			have := "consumer"
			switch r.Header.Get("Authorization") {
			case "Bearer " + rootKey:
				have = "root"
			case "Bearer " + readKey:
				have = "read-only"
			}
			if need == "root" && have != "root" || need == "read-only" && have == "consumer" {
				providers.WriteError(w, providers.NewAPIError("level '"+have+"' does not permit "+r.URL.Path+"; it needs '"+need+"'", providers.ErrorTypePermission), http.StatusForbidden)
				return
			}
			write(w, body)
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /gateway/v1/snapshot", gate("read-only", snapshot))
	mux.HandleFunc("GET /gateway/v1/window", gate("read-only", window))
	mux.HandleFunc("GET /gateway/v1/requests", gate("root", page))
	server := newServer(mux)
	t.Cleanup(server.Close)
	return server
}

func runStatus(t *testing.T, args ...string) (string, error) {
	t.Helper()
	t.Setenv(statusKeyEnv, "")
	sc := newStatusCommand()
	var out bytes.Buffer
	sc.cmd.SetOut(&out)
	sc.cmd.SetErr(&bytes.Buffer{})
	sc.cmd.SetArgs(args)
	err := sc.cmd.Execute()
	return out.String(), err
}

func TestStatusRendersSnapshot(t *testing.T) {
	hub := testHub(t, httptest.NewServer, "root-key", "read-key")
	out, err := runStatus(t, "--url", hub.URL, "--key", "read-key")
	if err != nil {
		t.Fatalf("status = %v", err)
	}
	for _, want := range []string{
		"llm-gateway v9.9.9, up 1h30m0s, 2 in flight",
		"box-3090", "healthy", "probed 20s ago in 0.01s", "discovered",
		"box-5090", "unhealthy", "never probed", "declared",
		"box-5090 mismatch, listed but not declared: qwen3.8-27b-fp8\n",
		"servable", "box-3090, box-5090",
		"last 15 minutes",
		// four requests in the fifteen minutes: one error, mean 2s, ttft 0.5s, 40 tok/s.
		"qwen3.8-27b  4         1       2.00s          0.50s      40.0",
		"not_found", "qwen3.8-27\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "104") || strings.Contains(out, "recent requests") {
		t.Errorf("output counts a bucket outside the fifteen minutes, or shows requests unasked:\n%s", out)
	}
}

func TestStatusKeyFromEnvironmentAndRequests(t *testing.T) {
	hub := testHub(t, httptest.NewServer, "root-key", "read-key")
	sc := newStatusCommand()
	var out bytes.Buffer
	sc.cmd.SetOut(&out)
	sc.cmd.SetArgs([]string{"--url", hub.URL, "--requests", "5"})
	t.Setenv(statusKeyEnv, "root-key")
	if err := sc.cmd.Execute(); err != nil {
		t.Fatalf("status = %v", err)
	}
	for _, want := range []string{"recent requests", "alice", "box-3090", "2.00s", "ttft 0.50s", "40.0 tok/s", "90 tokens"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
}

func TestStatusForbiddenNamesNeededLevel(t *testing.T) {
	hub := testHub(t, httptest.NewServer, "root-key", "read-key")
	for _, tt := range []struct {
		name string
		args []string
		want string
	}{
		{"consumer reads the snapshot", []string{"--key", "consumer-key"}, "it needs 'read-only'"},
		{"read-only reads the feed", []string{"--key", "read-key", "--requests", "3"}, "it needs 'root'"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, err := runStatus(t, append([]string{"--url", hub.URL}, tt.args...)...)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("status = %v, want error containing %q", err, tt.want)
			}
			if out != "" {
				t.Errorf("printed output before failing:\n%s", out)
			}
		})
	}
}

func TestStatusRefusesNegativeRequests(t *testing.T) {
	hub := testHub(t, httptest.NewServer, "root-key", "read-key")
	out, err := runStatus(t, "--url", hub.URL, "--key", "root-key", "--requests", "-3")
	if err == nil || !strings.Contains(err.Error(), "--requests must not be negative") {
		t.Fatalf("status = %v, want a refusal", err)
	}
	if out != "" {
		t.Errorf("printed output before failing:\n%s", out)
	}
}

func TestStatusJSONIsAsSent(t *testing.T) {
	hub := testHub(t, httptest.NewServer, "root-key", "read-key")
	out, err := runStatus(t, "--url", hub.URL, "--key", "read-key", "--json")
	if err != nil {
		t.Fatalf("status = %v", err)
	}
	doc, err := dd.DecodeStrictJSON([]byte(out))
	if err != nil {
		t.Fatalf("--json output is not one JSON document: %v\n%s", err, out)
	}
	snapshot, _ := doc["snapshot"].(map[string]any)
	window, _ := doc["window"].(map[string]any)
	if snapshot["version"] != "v9.9.9" || window == nil {
		t.Fatalf("--json output = %s", out)
	}
	if _, ok := doc["requests"]; ok {
		t.Fatalf("--json carries requests unasked")
	}
}

func TestStatusTrustsCACert(t *testing.T) {
	hub := testHub(t, httptest.NewTLSServer, "root-key", "read-key")
	caPath := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: hub.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := runStatus(t, "--url", hub.URL, "--key", "read-key"); err == nil {
		t.Fatalf("reached a TLS hub without --ca-cert; the fixture proves nothing")
	}
	out, err := runStatus(t, "--url", hub.URL, "--key", "read-key", "--ca-cert", caPath)
	if err != nil {
		t.Fatalf("status --ca-cert = %v", err)
	}
	if !strings.Contains(out, "v9.9.9") {
		t.Fatalf("output = %s", out)
	}
}

func TestStatusRendersHosts(t *testing.T) {
	snap := &status.Snapshot{StartedAt: hubStart, UptimeS: 600}
	now := hubStart.Add(10 * time.Minute)
	render := func() string {
		var out bytes.Buffer
		renderStatus(&out, snap, &status.Window{}, nil)
		return out.String()
	}
	if strings.Contains(render(), "hosts") {
		t.Error("a hub with no harness prints hosts")
	}

	claim := status.Claim{GPU: 0, State: "held", Since: now.Add(-2 * time.Minute), Conflicts: []string{"qwen"}}
	snap.Hosts = []status.Host{
		{Name: "box-5090", Reachable: true, PolledAt: ptr(now),
			GPUs: []status.GPU{{Index: 0, Name: "fake 5090", MemoryUsedMiB: ptr(int64(900)), MemoryTotalMiB: ptr(int64(32000)),
				OtherMiB: ptr(int64(700)), UtilizationPct: ptr(35.0)}, {Index: 1}},
			Engines: []status.Engine{{Name: "qwen", State: "draining", Since: ptr(now.Add(-time.Hour))},
				{Name: "gemma", State: "stopped", Since: ptr(now.Add(-time.Minute))}},
			Claims: []status.Claim{claim}},
		{Name: "box-3090", PolledAt: ptr(now.Add(-time.Minute)), Engines: []status.Engine{{Name: "qwen", State: "unknown"}}},
		{Name: "box-4090"},
	}
	out := render()
	for _, want := range []string{
		"box-5090  reachable\n", "fake 5090", "900/32000 MiB", "35% busy", "700 MiB held by something else",
		"engine qwen   draining  up 1h0m0s", "engine gemma  stopped   for 1m0s", "claim on gpu 0  held  made 2m0s ago\n", "still running qwen",
		"box-3090  unreachable, last answered 1m0s ago", "unknown", "box-4090  unreachable, never answered",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}

	snap.Hosts[0].Claims[0].By, snap.Hosts[0].Claims[0].Note = ptr("michael"), ptr("rendering")
	if out := render(); !strings.Contains(out, `made 2m0s ago  by "michael"  note "rendering"`) {
		t.Errorf("a root key's claim lacks who and why:\n%s", out)
	}
}
