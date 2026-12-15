package harness

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/michaelquigley/df/dd"
	"github.com/openziti/llm-gateway/providers"
)

const testToken = "harness-test-token"

func testConfig(t *testing.T, engines ...EngineConfig) *Config {
	t.Helper()
	return &Config{Listen: "127.0.0.1:0", Token: testToken, State: filepath.Join(t.TempDir(), "state.json"), Engines: engines}
}

func send(handler http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func TestEngineVerbsUseOnlyDeclaredUnits(t *testing.T) {
	var calls []string
	exec := func(_ context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, strings.Join(append([]string{name}, args...), " "))
		return []byte("LoadState=loaded\nActiveState=inactive\n"), nil
	}
	cfg := testConfig(t, EngineConfig{Name: "model", Systemd: &SystemdConfig{Units: []string{"first.service", "second.service"}}})
	server, err := newServer(t.Context(), cfg, exec, nil)
	if err != nil {
		t.Fatal(err)
	}
	handler := server.handler(false)
	calls = nil // start measuring after boot's unit checks
	for _, name := range []string{"undeclared", "first.service", "model;id", "model%20space", "..", "--all"} {
		for _, verb := range []string{"start", "stop"} {
			response := send(handler, http.MethodPost, enginePath+name+"/"+verb, testToken, `{"by":"fixture","why":"test"}`)
			if response.Code != http.StatusNotFound {
				t.Fatalf("%s %s: got %d: %s", verb, name, response.Code, response.Body)
			}
		}
	}
	if len(calls) != 0 {
		t.Fatalf("unknown engine triggered commands: %v", calls)
	}
	for _, verb := range []string{"start", "stop"} {
		response := send(handler, http.MethodPost, enginePath+"model/"+verb, testToken, `{"by":"fixture","why":"test"}`)
		if response.Code != http.StatusNoContent {
			t.Fatalf("%s: got %d: %s", verb, response.Code, response.Body)
		}
	}
	want := []string{"systemctl --user start first.service", "systemctl --user start second.service", "systemctl --user stop second.service", "systemctl --user stop first.service"}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("got commands %v, want %v", calls, want)
	}
	restarted, err := newServer(t.Context(), cfg, exec, nil)
	if err != nil {
		t.Fatal(err)
	}
	response := send(restarted.handler(false), http.MethodGet, statePath, testToken, "")
	if response.Code != http.StatusOK {
		t.Fatalf("state returned %d: %s", response.Code, response.Body)
	}
	state, err := dd.NewJSON[State](response.Body.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	change := state.Engines[0].LastChange
	if change == nil || change.Verb != "stop" || change.By != "fixture" || change.Why != "test" || change.When.IsZero() {
		t.Fatalf("unexpected persisted change: %+v", change)
	}
}

func TestTokenAndLocalSocket(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	exec := func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "nvidia-smi" {
			return nil, os.ErrNotExist
		}
		if name == "systemctl" && args[1] == "show" {
			return []byte("LoadState=loaded\nActiveState=inactive\n"), nil
		}
		t.Errorf("unexpected command: %s %v", name, args)
		return nil, errors.New("unexpected command")
	}
	cfg := testConfig(t, EngineConfig{Name: "model", Systemd: &SystemdConfig{Units: []string{"model.service"}}})
	server, err := newServer(t.Context(), cfg, exec, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{"", "wrong"} {
		for _, route := range []struct{ method, path string }{
			{http.MethodGet, statePath}, {http.MethodPost, enginePath + "model/start"}, {http.MethodPost, enginePath + "model/stop"},
		} {
			response := send(server.handler(false), route.method, route.path, token, "{}")
			if response.Code != http.StatusUnauthorized {
				t.Fatalf("%s with token %q: got %d: %s", route.path, token, response.Code, response.Body)
			}
			if envelope, err := dd.NewJSON[providers.ErrorResponse](response.Body.Bytes()); err != nil || envelope.Error.Type != providers.ErrorTypeAuthentication {
				t.Fatalf("unexpected error envelope: %s (%v)", response.Body, err)
			}
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	listener, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- server.Serve(ctx, listener) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
		listener.Close()
		if _, err := os.Stat(socketPath()); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("socket left behind: %v", err)
		}
	})
	client, err := NewLocalClient()
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		state, err := client.State(t.Context())
		if err == nil {
			if len(state.Engines) != 1 || state.Engines[0].State != Stopped {
				t.Fatalf("unexpected local state: %+v", state)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("local status did not connect: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	for path, want := range map[string]os.FileMode{socketPath(): 0o600, filepath.Dir(socketPath()): 0o700} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if mode := info.Mode().Perm(); mode != want {
			t.Errorf("%s has permissions %o, want %o", path, mode, want)
		}
	}
}

func TestStateReadsUnitMaskedAfterBoot(t *testing.T) {
	loadState := "loaded"
	exec := func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name != "systemctl" || len(args) != 6 || args[1] != "show" || args[5] != "model.service" {
			t.Fatalf("unexpected command: %s %v", name, args)
		}
		return []byte("LoadState=" + loadState + "\nActiveState=inactive\n"), nil
	}
	cfg := testConfig(t, EngineConfig{Name: "model", Systemd: &SystemdConfig{Units: []string{"model.service"}}})
	server, err := newServer(t.Context(), cfg, exec, nil)
	if err != nil {
		t.Fatal(err)
	}
	loadState = "masked"
	response := send(server.handler(false), http.MethodGet, statePath, testToken, "")
	if response.Code != http.StatusOK {
		t.Fatalf("state returned %d: %s", response.Code, response.Body)
	}
	state, err := dd.NewJSON[State](response.Body.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Engines) != 1 || state.Engines[0].State != Stopped {
		t.Fatalf("unexpected engine state: %s", response.Body)
	}
}
