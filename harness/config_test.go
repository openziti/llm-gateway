package harness

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func loadTestConfig(t *testing.T, yaml string) (*Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "harness.yaml")
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	return LoadConfig(path)
}

func TestConfigRejectsUnsupportedSettings(t *testing.T) {
	for _, test := range []struct{ name, config, want string }{
		{"typo", "listen: ':8090'\ntoken: token\nengines: [{name: test, gpu: [0], systemd: {units: [test.service]}}]", "gpu"},
		{"missing token", "listen: ':8090'", "token is required"},
		{"empty token expansion", "listen: ':8090'\ntoken: '${HARNESS_EMPTY_TOKEN}'", "token is required"},
		{"token ending in a newline", "listen: ':8090'\ntoken: \"test\\n\"", "token ends in whitespace"},
		{"token ending in a space", "listen: ':8090'\ntoken: 'test '", "token ends in whitespace"},
		{"negative grace", "listen: ':8090'\ntoken: test\ngrace: -2m", "grace -2m0s is negative"},
		{"another account's home", "listen: ':8090'\ntoken: test\nstate: ~other/harness.json", `state "~other/harness.json" names another account's home`},
		{"no listener", "token: test", "requires listen"},
		{"tls without listen", "token: test\ntls: {cert: cert, key: key}\nzrok: {share: {enabled: true}}", "tls requires listen"},
		{"public", "token: test\nzrok: {share: {enabled: true, mode: public}}", "public zrok share"},
		{"duplicate", "listen: ':8090'\ntoken: test\nengines: [{name: test, systemd: {units: [test.service]}}, {name: test, systemd: {units: [test.service]}}]", "duplicate engine"},
		{"negative gpu", "listen: ':8090'\ntoken: test\nengines: [{name: test, gpus: [-1], systemd: {units: [test.service]}}]", "negative GPU index"},
		{"missing runner", "listen: ':8090'\ntoken: test\nengines: [{name: test}]", "requires systemd.units"},
		{"unit glob", "listen: ':8090'\ntoken: test\nengines: [{name: test, systemd: {units: ['*.service']}}]", "invalid systemd unit"},
		{"unit option", "listen: ':8090'\ntoken: test\nengines: [{name: test, systemd: {units: ['--all']}}]", "invalid systemd unit"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("HARNESS_EMPTY_TOKEN", "")
			_, err := loadTestConfig(t, test.config)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("want %q in error, got %v", test.want, err)
			}
		})
	}
}

func TestConfigExpansion(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("HARNESS_TEST_TOKEN", "${ONCE}")
	t.Setenv("HARNESS_TEST_SHARE", "share-token")
	t.Setenv("HARNESS_TEST_STATE", "data/state.json")
	cfg, err := loadTestConfig(t, `token: '${HARNESS_TEST_TOKEN}'
state: ~/${HARNESS_TEST_STATE}
grace: 45s
zrok: {share: {enabled: true, token: '${HARNESS_TEST_SHARE}'}}
`)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Token != "${ONCE}" || cfg.State != filepath.Join(home, "data/state.json") ||
		cfg.Grace == nil || *cfg.Grace != 45*time.Second || cfg.Zrok.Share.Token != "share-token" {
		t.Fatalf("unexpected resolved config: %+v", cfg)
	}
}

func TestUnitMustBeLoadedAtBoot(t *testing.T) {
	for _, state := range []string{"not-found", "masked", "bad-setting"} {
		t.Run(state, func(t *testing.T) {
			cfg := testConfig(t, EngineConfig{Name: "model", Systemd: &SystemdConfig{Units: []string{"model.service"}}})
			_, err := newServer(t.Context(), cfg, func(_ context.Context, name string, args ...string) ([]byte, error) {
				if name != "systemctl" || strings.Join(args, " ") != "--user show --timestamp=unix -p "+showProperties+" model.service" {
					t.Fatalf("unexpected command: %s %v", name, args)
				}
				output := []byte("LoadState=" + state + "\nActiveState=inactive\n")
				if state == "not-found" {
					return output, errors.New("exit status 1")
				}
				return output, nil
			}, nil)
			if err == nil || !strings.Contains(err.Error(), `"model.service"`) || !strings.Contains(err.Error(), "LoadState="+state) {
				t.Fatalf("boot error must name model.service and LoadState=%s, got %v", state, err)
			}
		})
	}
}

func TestUnwritableStatePathFailsBoot(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("requires Unix directory permissions enforced for an unprivileged user")
	}
	for _, test := range []struct {
		name   string
		exists bool
	}{
		{name: "missing state file"},
		{name: "existing readable state file", exists: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := testConfig(t)
			if test.exists {
				if err := os.WriteFile(cfg.State, []byte(`{"engine_changes":{}}`), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			dir := filepath.Dir(cfg.State)
			if err := os.Chmod(dir, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.Chmod(dir, 0o700); err != nil {
					t.Error(err)
				}
			})
			_, err := newServer(t.Context(), cfg, nil, nil)
			if !errors.Is(err, os.ErrPermission) || !strings.Contains(err.Error(), "initialize harness state") || !strings.Contains(err.Error(), cfg.State) {
				t.Fatalf("want a boot write error naming %s, got %v", cfg.State, err)
			}
		})
	}
}

func TestConfigAcceptsNoGrace(t *testing.T) {
	cfg, err := loadTestConfig(t, "listen: ':8090'\ntoken: test\ngrace: 0s")
	if err != nil || cfg.Grace == nil || *cfg.Grace != 0 {
		t.Fatalf("grace: 0s: got %+v, %v", cfg, err)
	}
}
