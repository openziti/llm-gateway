package harness

import (
	"context"
	"fmt"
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
