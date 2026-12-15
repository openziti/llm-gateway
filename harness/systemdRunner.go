package harness

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

const showProperties = "Id,LoadState,CanStart,CanStop,ActiveState,InactiveExitTimestamp,InactiveEnterTimestamp,ControlGroup"

type systemdRunner struct {
	units []string
	ids   []string // systemd's own name for each unit, which an alias hides
	exec  execCommand
}

func newSystemdRunner(ctx context.Context, units []string, exec execCommand) (*systemdRunner, error) {
	runner := &systemdRunner{units: slices.Clone(units), exec: exec}
	for _, name := range runner.units {
		unit, err := runner.show(ctx, name)
		if state := unit["LoadState"]; state != "" && state != "loaded" {
			return nil, fmt.Errorf("systemd unit %q reported LoadState=%s, expected loaded", name, state)
		}
		if err != nil {
			return nil, err
		}
		for _, property := range []string{"CanStart", "CanStop"} {
			if unit[property] == "no" {
				return nil, fmt.Errorf("systemd unit %q reported %s=no, so the harness could never %s it",
					name, property, strings.ToLower(strings.TrimPrefix(property, "Can")))
			}
		}
		runner.ids = append(runner.ids, cmp.Or(unit["Id"], name))
	}
	return runner, nil
}

func (r *systemdRunner) State(ctx context.Context) (RunState, time.Time, error) {
	state := Stopped
	var latestExit, latestEnter time.Time
	for _, name := range r.units {
		unit, err := r.show(ctx, name)
		if err != nil {
			return "", time.Time{}, err
		}
		switch unit["ActiveState"] {
		case "active", "activating", "deactivating":
			state = Running
			if ts := systemdTimestamp(unit["InactiveExitTimestamp"]); ts.After(latestExit) {
				latestExit = ts
			}
		case "failed":
			if state == Stopped {
				state = Failed
			}
		}
		if ts := systemdTimestamp(unit["InactiveEnterTimestamp"]); ts.After(latestEnter) {
			latestEnter = ts
		}
	}
	if state == Running {
		return state, latestExit, nil
	}
	return state, latestEnter, nil
}

func (r *systemdRunner) Start(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	for _, name := range r.units {
		if output, err := r.exec(ctx, "systemctl", "--user", "start", name); err != nil {
			return commandError(output, err)
		}
	}
	return nil
}

func (r *systemdRunner) Stop(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	for i := len(r.units) - 1; i >= 0; i-- {
		if output, err := r.exec(ctx, "systemctl", "--user", "stop", r.units[i]); err != nil {
			return commandError(output, err)
		}
	}
	return nil
}

func (r *systemdRunner) show(ctx context.Context, name string) (map[string]string, error) {
	output, err := r.exec(ctx, "systemctl", "--user", "show", "--timestamp=unix", "-p", showProperties, name)
	fields := make(map[string]string)
	for _, line := range strings.Split(string(output), "\n") {
		if key, value, ok := strings.Cut(line, "="); ok {
			fields[key] = value
		}
	}
	if err != nil {
		return fields, fmt.Errorf("systemctl show %q: %w", name, commandError(output, err))
	}
	if fields["LoadState"] == "" {
		return nil, fmt.Errorf("systemctl show %q did not report LoadState", name)
	}
	return fields, nil
}

func systemdTimestamp(value string) time.Time {
	seconds, err := strconv.ParseInt(strings.TrimPrefix(value, "@"), 10, 64)
	if err != nil || seconds <= 0 {
		return time.Time{}
	}
	return time.Unix(seconds, 0).UTC()
}
