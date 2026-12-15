package harness

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/michaelquigley/df/dd"
	"github.com/michaelquigley/df/dl"
	"github.com/openziti/llm-gateway/providers"
)

const statePath = "/harness/v1/state"
const enginePath = "/harness/v1/engines/"

type Server struct {
	token   [sha256.Size]byte
	grace   time.Duration
	engines []*engine
	byName  map[string]*engine
	sampler gpuSampler
	store   *store
}

type engine struct {
	name   string
	gpus   []int
	units  []string
	runner Runner
	mu     sync.Mutex // serialize verbs and their last-change writes for this engine
}

func NewServer(ctx context.Context, cfg *Config) (*Server, error) {
	return newServer(ctx, cfg, runCommand, os.ReadFile)
}

func newServer(ctx context.Context, cfg *Config, exec execCommand, readFile func(string) ([]byte, error)) (*Server, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	store, err := openStore(cfg.State)
	if err != nil {
		return nil, err
	}
	s := &Server{
		token: sha256.Sum256([]byte("Bearer " + cfg.Token)), grace: defaultGrace,
		byName:  make(map[string]*engine, len(cfg.Engines)),
		sampler: gpuSampler{exec: exec, readFile: readFile}, store: store,
	}
	if cfg.Grace != nil {
		s.grace = *cfg.Grace
	}
	for _, config := range cfg.Engines {
		runner, err := newSystemdRunner(ctx, config.Systemd.Units, exec)
		if err != nil {
			return nil, fmt.Errorf("engine %q: %w", config.Name, err)
		}
		engine := &engine{name: config.Name, gpus: slices.Clone(config.GPUs), units: runner.units, runner: runner}
		s.engines = append(s.engines, engine)
		s.byName[engine.name] = engine
		s.sampler.runners = append(s.sampler.runners, runner)
	}
	return s, nil
}

// Serve runs the authenticated listeners supplied by the command and the
// account's local socket, with no token on the latter.
func (s *Server) Serve(ctx context.Context, listeners ...net.Listener) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	remote := &http.Server{Handler: s.handler(false), ReadHeaderTimeout: 5 * time.Second}
	local := &http.Server{Handler: s.handler(true), ReadHeaderTimeout: 5 * time.Second}
	socket, err := listenSocket()
	if err != nil {
		return err
	}
	errCh := make(chan error, len(listeners)+1)
	for _, listener := range listeners {
		go func() { errCh <- remote.Serve(listener) }()
	}
	if socket != nil {
		defer socket.Close()
		go func() { errCh <- local.Serve(socket) }()
	}
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		s.sampler.run(ctx)
	}()
	select {
	case <-ctx.Done():
	case err = <-errCh:
	}
	cancel()
	// close both listeners before waiting for any in-flight verb.
	shutdownCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	remoteDone := make(chan error, 1)
	go func() { remoteDone <- remote.Shutdown(shutdownCtx) }()
	localErr := local.Shutdown(shutdownCtx)
	remoteErr := <-remoteDone
	<-sampled
	return errors.Join(err, localErr, remoteErr)
}

func socketPath() string {
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		return filepath.Join(dir, "llm-gateway", "harness.sock")
	}
	return ""
}

func listenSocket() (*net.UnixListener, error) {
	path := socketPath()
	if path == "" {
		dl.Warn("harness local socket disabled: XDG_RUNTIME_DIR is unset")
		return nil, nil
	}
	dir := filepath.Dir(path)
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("create harness socket directory: %w", err)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, fmt.Errorf("check harness socket directory: %w", err)
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 {
		return nil, fmt.Errorf("harness socket directory %q must be a directory with mode 0700", dir)
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("listen on harness socket: %w", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		listener.Close()
		return nil, fmt.Errorf("set harness socket permissions: %w", err)
	}
	return listener, nil
}

func (s *Server) handler(local bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !local {
			credential := sha256.Sum256([]byte(r.Header.Get("Authorization")))
			if subtle.ConstantTimeCompare(s.token[:], credential[:]) != 1 {
				providers.WriteError(w, providers.ErrUnauthorized, http.StatusUnauthorized)
				return
			}
		}
		path := r.URL.EscapedPath()
		if path == statePath {
			if r.Method != http.MethodGet {
				w.Header().Set("Allow", http.MethodGet)
				providers.HandleMethodNotAllowed(w, r)
				return
			}
			s.handleState(w, r)
			return
		}
		if tail, ok := strings.CutPrefix(path, enginePath); ok {
			name, verb, _ := strings.Cut(tail, "/")
			if verb == "start" || verb == "stop" {
				if r.Method != http.MethodPost {
					w.Header().Set("Allow", http.MethodPost)
					providers.HandleMethodNotAllowed(w, r)
					return
				}
				name, _ = url.PathUnescape(name)
				s.handleVerb(w, r, name, verb)
				return
			}
		}
		providers.HandleNotFound(w, r)
	})
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	state, err := s.state(r.Context())
	if err != nil {
		providers.WriteError(w, providers.ErrProviderError(err.Error()), http.StatusInternalServerError)
		return
	}
	body, err := dd.UnbindJSON(state)
	if err != nil {
		providers.WriteError(w, providers.ErrProviderError(err.Error()), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(body)
}

func (s *Server) state(ctx context.Context) (*State, error) {
	byIndex := make(map[int]GPU)
	for _, gpu := range s.sampler.snapshot() {
		byIndex[gpu.Index] = gpu
	}
	for _, engine := range s.engines {
		for _, index := range engine.gpus {
			if _, ok := byIndex[index]; !ok {
				byIndex[index] = GPU{Index: index}
			}
		}
	}
	indices := make([]int, 0, len(byIndex))
	for index := range byIndex {
		indices = append(indices, index)
	}
	slices.Sort(indices)
	state := &State{GraceS: s.grace.Seconds(), GPUs: make([]GPU, 0, len(indices)), Engines: make([]Engine, 0, len(s.engines))}
	for _, index := range indices {
		state.GPUs = append(state.GPUs, byIndex[index])
	}
	changes := s.store.changes()
	for _, engine := range s.engines {
		status, since, err := engine.runner.State(ctx)
		if err != nil {
			return nil, fmt.Errorf("read engine %q: %s", engine.name, engine.runnerMessage(err))
		}
		row := Engine{Name: engine.name, GPUs: engine.gpus, State: status}
		if row.GPUs == nil {
			row.GPUs = indices
		}
		if !since.IsZero() {
			row.Since = &since
		}
		if change, ok := changes[engine.name]; ok {
			row.LastChange = &change
		}
		state.Engines = append(state.Engines, row)
	}
	return state, nil
}

func (s *Server) handleVerb(w http.ResponseWriter, r *http.Request, name, verb string) {
	engine, exists := s.byName[name]
	if !exists {
		dl.Infof("harness %s engine %q: unknown engine", verb, name)
		providers.WriteError(w, providers.NewAPIError(fmt.Sprintf("unknown engine %q", name), providers.ErrorTypeNotFound), http.StatusNotFound)
		return
	}
	action, err := dd.NewJSONReader[EngineAction](http.MaxBytesReader(w, r.Body, 64<<10), dd.Strict())
	if err != nil {
		dl.Infof("harness %s engine %q: invalid request body", verb, name)
		providers.WriteError(w, providers.ErrInvalidJSON, http.StatusBadRequest)
		return
	}
	engine.mu.Lock()
	defer engine.mu.Unlock()
	if verb == "start" {
		err = engine.runner.Start(r.Context())
	} else {
		err = engine.runner.Stop(r.Context())
	}
	if err == nil {
		err = s.store.record(name, Change{When: time.Now().UTC(), Verb: verb, EngineAction: *action})
	}
	if err != nil {
		dl.Warnf("harness %s engine %q by %q why %q: %v", verb, name, action.By, action.Why, err)
		providers.WriteError(w, providers.ErrProviderError(engine.runnerMessage(err)), http.StatusInternalServerError)
		return
	}
	dl.Infof("harness %s engine %q by %q why %q: ok", verb, name, action.By, action.Why)
	w.WriteHeader(http.StatusNoContent)
}

func (e *engine) runnerMessage(err error) string {
	message := err.Error()
	for _, unit := range e.units {
		message = strings.ReplaceAll(message, unit, "unit")
	}
	return message
}
