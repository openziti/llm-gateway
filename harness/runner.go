package harness

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

type Runner interface {
	State(ctx context.Context) (RunState, time.Time, error)
	Start(ctx context.Context) error
	Stop(ctx context.Context) error
}

type RunState string

const (
	Running RunState = "running"
	Stopped RunState = "stopped"
	Failed  RunState = "failed"
)

type execCommand func(context.Context, string, ...string) ([]byte, error)

func runCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

func commandError(output []byte, err error) error {
	if message := strings.TrimSpace(string(output)); message != "" {
		return fmt.Errorf("%s: %w", message, err)
	}
	return err
}
