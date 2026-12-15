package main

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/openziti/llm-gateway/harness"
)

// fakeSystemctl plays systemctl for the units that have a file in $FAKE_UNITS,
// using only shell builtins, so a test's PATH can hold nothing else.
const fakeSystemctl = `#!/bin/sh
for unit; do :; done
echo "$2 $unit" >> "$FAKE_UNITS/calls"
case "$2" in
show) read -r state < "$FAKE_UNITS/$unit"; echo LoadState=loaded; echo "ActiveState=$state" ;;
start) echo active > "$FAKE_UNITS/$unit" ;;
stop) [ -e "$FAKE_UNITS/refuse" ] && exit 1; echo inactive > "$FAKE_UNITS/$unit" ;;
esac
`

func TestHarnessClaimAndRelease(t *testing.T) {
	bin, units := t.TempDir(), t.TempDir()
	// the real systemctl and nvidia-smi are out of reach on this PATH.
	t.Setenv("PATH", bin)
	t.Setenv("FAKE_UNITS", units)
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	for path, content := range map[string]string{filepath.Join(bin, "systemctl"): fakeSystemctl, filepath.Join(units, "model.service"): "active\n"} {
		if err := os.WriteFile(path, []byte(content), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	server, err := harness.NewServer(t.Context(), &harness.Config{
		Listen: "127.0.0.1:0", Token: "test", State: filepath.Join(t.TempDir(), "state.json"),
		Engines: []harness.EngineConfig{{Name: "model", GPUs: []int{0}, Systemd: &harness.SystemdConfig{Units: []string{"model.service"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx, listener) }()
	t.Cleanup(func() { // t.Context is canceled before cleanups run
		if err := <-done; err != nil {
			t.Error(err)
		}
	})

	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		cmd := newHarnessCommand()
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(args)
		err := cmd.ExecuteContext(ctx)
		if strings.Contains(out.String(), "Usage:") {
			t.Errorf("%v buried its error in usage text: %s", args, &out)
		}
		return out.String(), err
	}
	waitFor := func(want string) string {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			out, err := run("status")
			if err == nil && strings.Contains(out, want) {
				return out
			}
			if time.Now().After(deadline) {
				t.Fatalf("status never showed %q: %s (%v)", want, out, err)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitFor("model  running")

	account, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	out, err := run("claim", "0", "--note", "a game")
	if err != nil || !strings.Contains(out, "gpu 0  pending") || !strings.Contains(out, "grace until") ||
		!strings.Contains(out, `by "`+account.Username+`"  note "a game"`) {
		t.Fatalf("unexpected claim output: %s (%v)", out, err)
	}
	if _, err := run("claim", "0"); err == nil || !strings.Contains(err.Error(), "HTTP 409: gpu 0 is claimed") {
		t.Fatalf("second claim: %v", err)
	}
	if out, err := run("release", "0"); err != nil || strings.Contains(out, "claims") {
		t.Fatalf("unexpected release output: %s (%v)", out, err)
	}
	if calls, err := os.ReadFile(filepath.Join(units, "calls")); err != nil || strings.Contains(string(calls), "stop") || strings.Contains(string(calls), "start") {
		t.Fatalf("a claim released in its grace touched the engine: %s (%v)", calls, err)
	}

	// with no grace the command waits, and succeeds only on a free GPU.
	if out, err := run("claim", "0", "--now"); err != nil || !strings.Contains(out, "gpu 0  held") ||
		!strings.Contains(out, "model  claimed") || !strings.Contains(out, "restarts on release model") {
		t.Fatalf("unexpected claim output: %s (%v)", out, err)
	}
	if out, err := run("release", "0"); err != nil || !strings.Contains(out, "model  running") {
		t.Fatalf("unexpected release output: %s (%v)", out, err)
	}
	if err := os.WriteFile(filepath.Join(units, "refuse"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := run("claim", "0", "--now"); err == nil || err.Error() != "gpu 0 is not free: its claim is held, with model still running" ||
		!strings.Contains(out, "gpu 0  held") || !strings.Contains(out, "still running model") {
		t.Fatalf("unexpected output for a refused stop: %s (%v)", out, err)
	}
	for _, args := range [][]string{{"claim", "gpu0"}, {"release", "7"}, {"status", "extra"}, {"run", "missing.yaml"}} {
		if _, err := run(args...); err == nil {
			t.Fatalf("%v succeeded", args)
		}
	}
}

// the claim is read from a scripted harness, so the limit passes in stepped time.
func TestAwaitHeld(t *testing.T) {
	since := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	state := func(claim harness.ClaimState, engine harness.RunState) *harness.State {
		return &harness.State{
			Engines: []harness.Engine{{Name: "model", GPUs: []int{0}, State: engine}, {Name: "elsewhere", GPUs: []int{1}, State: harness.Running}},
			Claims:  []harness.Claim{{GPU: 0, State: claim, Since: since}},
		}
	}
	replaced := state(harness.ClaimHeld, harness.Claimed)
	replaced.Claims[0].Since = since.Add(time.Second)
	for _, test := range []struct {
		name  string
		after *harness.State // what the harness reports from the third read on
		fail  error
		took  time.Duration
		want  string
	}{
		{"held", state(harness.ClaimHeld, harness.Claimed), nil, 3 * time.Second, ""},
		{"held with an engine running", state(harness.ClaimHeld, harness.Running), nil, 3 * time.Second, "gpu 0 is not free: its claim is held, with model still running"},
		{"never held", state(harness.ClaimPending, harness.Running), nil, harness.VerbTimeout, "gpu 0 is not free: its claim is still pending, with model still running"},
		{"released", &harness.State{}, nil, 3 * time.Second, "released before its claim was held"},
		{"claimed again by someone else", replaced, nil, 3 * time.Second, "released before its claim was held"},
		{"harness gone", nil, errors.New("connection refused"), 3 * time.Second, "connection refused"},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				began, reads := time.Now(), 0
				pending := state(harness.ClaimPending, harness.Running)
				got, err := awaitHeld(t.Context(), pending, 0, func(context.Context) (*harness.State, error) {
					if reads++; reads < 3 {
						return pending, nil
					}
					return test.after, test.fail
				})
				if (err == nil) != (test.want == "") || err != nil && !strings.Contains(err.Error(), test.want) {
					t.Fatalf("got error %v, want %q", err, test.want)
				}
				if took := time.Since(began); took != test.took {
					t.Fatalf("took %s, want %s", took, test.took)
				}
				if want := test.after; want != nil && got != want || got == nil {
					t.Fatalf("got state %+v, want %+v", got, want)
				}
			})
		})
	}
}
