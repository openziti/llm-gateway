package harness

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestSystemdState(t *testing.T) {
	for _, test := range []struct {
		first, second string
		want          RunState
		since         int64
	}{
		{"inactive", "inactive", Stopped, 48},
		{"inactive", "failed", Failed, 48},
		{"failed", "active", Running, 62},
		{"active", "failed", Running, 61},
		{"active", "activating", Running, 62},
		{"deactivating", "inactive", Running, 61},
		{"activating", "inactive", Running, 61},
	} {
		t.Run(test.first+"+"+test.second, func(t *testing.T) {
			units := []string{"first.service", "second.service"}
			exec := func(_ context.Context, name string, args ...string) ([]byte, error) {
				if name != "systemctl" || len(args) != 6 || args[1] != "show" || args[2] != "--timestamp=unix" || args[4] != showProperties {
					t.Fatalf("unexpected command: %s %v", name, args)
				}
				var active string
				var exit, enter int
				switch args[5] {
				case units[0]:
					active, exit, enter = test.first, 61, 47
				case units[1]:
					active, exit, enter = test.second, 62, 48
				default:
					t.Fatalf("unexpected unit: %s", args[5])
				}
				return fmt.Appendf(nil, "LoadState=loaded\nActiveState=%s\nInactiveExitTimestamp=@%d\nInactiveEnterTimestamp=@%d\nActiveEnterTimestamp=@30\n", active, exit, enter), nil
			}
			runner, err := newSystemdRunner(t.Context(), units, exec)
			if err != nil {
				t.Fatal(err)
			}
			state, since, err := runner.State(t.Context())
			if err != nil || state != test.want || !since.Equal(time.Unix(test.since, 0)) {
				t.Fatalf("want %s since %d, got %s since %v (%v)", test.want, test.since, state, since, err)
			}
		})
	}
}

// units are told apart by the name systemd gives them, not the one declared.
func TestDuplicateUnits(t *testing.T) {
	exec := func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name != "systemctl" || args[1] != "show" {
			t.Fatalf("unexpected command: %s %v", name, args)
		}
		id := args[len(args)-1]
		switch {
		case id == "alias.service":
			id = "real.service"
		case !strings.HasSuffix(id, ".service") && !strings.HasSuffix(id, ".timer"):
			id += ".service"
		}
		return fmt.Appendf(nil, "Id=%s\nLoadState=loaded\nActiveState=inactive\n", id), nil
	}
	for _, test := range []struct {
		name     string
		one, two []string
		want     string // empty when the units are distinct
	}{
		{"same name", []string{"own.service", "real.service"}, []string{"real.service"},
			`engines "one" and "two" both declare systemd unit "real.service"`},
		{"alias", []string{"real.service"}, []string{"alias.service"},
			`engines "one" and "two" both declare systemd unit "real.service", as "real.service" and "alias.service"`},
		{"alias first", []string{"alias.service"}, []string{"real.service"},
			`engines "one" and "two" both declare systemd unit "real.service", as "alias.service" and "real.service"`},
		{"short name", []string{"real"}, []string{"real.service"},
			`engines "one" and "two" both declare systemd unit "real.service", as "real" and "real.service"`},
		{"twice in one engine", []string{"real.service", "own.service", "real.service"}, []string{"other.service"},
			`engine "one" declares systemd unit "real.service" twice`},
		{"alias in one engine", []string{"real.service", "alias.service"}, []string{"other.service"},
			`engine "one" declares systemd unit "real.service" twice, as "real.service" and "alias.service"`},
		{"timer and its namesake service", []string{"x.timer"}, []string{"x.timer.service"}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := newServer(t.Context(), testConfig(t,
				EngineConfig{Name: "one", GPUs: []int{0}, Systemd: &SystemdConfig{Units: test.one}},
				EngineConfig{Name: "two", GPUs: []int{1}, Systemd: &SystemdConfig{Units: test.two}}), exec, nil)
			if got := fmt.Sprint(err); test.want == "" && err != nil || test.want != "" && got != test.want {
				t.Fatalf("got %s, want %q", got, test.want)
			}
		})
	}
}

func TestUnitsThatRefuseVerbsFailBoot(t *testing.T) {
	for _, test := range []struct{ start, stop, want string }{
		{"yes", "yes", ""},
		{"no", "yes", `engine "model": systemd unit "model.service" reported CanStart=no, so the harness could never start it`},
		{"yes", "no", `engine "model": systemd unit "model.service" reported CanStop=no, so the harness could never stop it`},
	} {
		t.Run("start "+test.start+" stop "+test.stop, func(t *testing.T) {
			exec := func(context.Context, string, ...string) ([]byte, error) {
				return fmt.Appendf(nil, "Id=model.service\nLoadState=loaded\nCanStart=%s\nCanStop=%s\nActiveState=inactive\n", test.start, test.stop), nil
			}
			_, err := newServer(t.Context(), testConfig(t, EngineConfig{Name: "model", Systemd: &SystemdConfig{Units: []string{"model.service"}}}), exec, nil)
			if got := fmt.Sprint(err); test.want == "" && err != nil || test.want != "" && got != test.want {
				t.Fatalf("got %s, want %q", got, test.want)
			}
		})
	}
}
