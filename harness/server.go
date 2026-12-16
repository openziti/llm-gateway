package harness

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/michaelquigley/df/dd"
	"github.com/michaelquigley/df/dl"
	"github.com/openziti/llm-gateway/providers"
)

const statePath = "/harness/v1/state"
const enginePath = "/harness/v1/engines/"
const gpuPath = "/harness/v1/gpus/"

type Server struct {
	token   [sha256.Size]byte
	grace   time.Duration
	engines []*engine
	byName  map[string]*engine
	sampler gpuSampler
	store   *store
	claims  *claims
}

type engine struct {
	name   string
	gpus   []int
	units  []string
	runner Runner
	mu     sync.Mutex // serialize verbs and their last-change writes for this engine

	// a release could not start it. the runner alone may still say stopped, as
	// it does for a masked unit.
	startFailed atomic.Bool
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
	declared := make(map[string]declaredUnit) // by systemd's name
	for _, config := range cfg.Engines {
		runner, err := newSystemdRunner(ctx, config.Systemd.Units, exec)
		if err != nil {
			return nil, fmt.Errorf("engine %q: %w", config.Name, err)
		}
		for i, id := range runner.ids {
			unit := declaredUnit{engine: config.Name, name: runner.units[i]}
			if first, ok := declared[id]; ok {
				return nil, duplicateUnit(id, first, unit)
			}
			declared[id] = unit
		}
		engine := &engine{name: config.Name, gpus: slices.Clone(config.GPUs), units: runner.units, runner: runner}
		s.engines = append(s.engines, engine)
		s.byName[engine.name] = engine
		s.sampler.runners = append(s.sampler.runners, runner)
	}
	s.claims = newClaims(s.engines, store, s.grace)
	return s, nil
}

type declaredUnit struct{ engine, name string }

// duplicateUnit describes a unit declared twice. shared between engines, it
// would let a start of one put the other back on a claimed GPU.
func duplicateUnit(id string, first, second declaredUnit) error {
	message := fmt.Sprintf("engines %q and %q both declare systemd unit %q", first.engine, second.engine, id)
	if first.engine == second.engine {
		message = fmt.Sprintf("engine %q declares systemd unit %q twice", first.engine, id)
	}
	if first.name != id || second.name != id {
		message += fmt.Sprintf(", as %q and %q", first.name, second.name)
	}
	return errors.New(message)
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
	if socket != nil {
		defer socket.Close()
	}
	// after the socket, which a second harness on this account cannot open, and
	// before anything can be asked of this one.
	if err := s.claims.resume(ctx); err != nil {
		return fmt.Errorf("resume claims: %w", err)
	}
	errCh := make(chan error, len(listeners)+1)
	for _, listener := range listeners {
		go func() { errCh <- remote.Serve(listener) }()
	}
	if socket != nil {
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
		if tail, ok := strings.CutPrefix(path, gpuPath); ok {
			index, verb, _ := strings.Cut(tail, "/")
			if verb == "claim" || verb == "release" || verb == "idle" {
				if r.Method != http.MethodPost {
					w.Header().Set("Allow", http.MethodPost)
					providers.HandleMethodNotAllowed(w, r)
					return
				}
				index, _ = url.PathUnescape(index)
				s.handleGPUVerb(w, r, index, verb)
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

// hostGPUs are the GPUs nvidia-smi reports, and any others an engine declares
// or a claim names. a claim's GPU stays listed when nvidia-smi stops answering.
func (s *Server) hostGPUs(claims []Claim) []GPU {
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
	for _, claim := range claims {
		if _, ok := byIndex[claim.GPU]; !ok {
			byIndex[claim.GPU] = GPU{Index: claim.GPU}
		}
	}
	gpus := make([]GPU, 0, len(byIndex))
	for _, index := range slices.Sorted(maps.Keys(byIndex)) {
		gpus = append(gpus, byIndex[index])
	}
	return gpus
}

func (s *Server) state(ctx context.Context) (*State, error) {
	// claims before engines. a claim read after an engine it has just stopped
	// would report that engine as running on a held GPU.
	claims := s.claims.snapshot()
	gpus := s.hostGPUs(claims)
	indices := make([]int, 0, len(gpus))
	for _, gpu := range gpus {
		indices = append(indices, gpu.Index)
	}
	state := &State{GraceS: s.grace.Seconds(), GPUs: gpus, Engines: make([]Engine, 0, len(s.engines)), Claims: claims}
	changes := s.store.changes()
	for _, engine := range s.engines {
		status, since, err := engine.runner.State(ctx)
		if err != nil {
			return nil, fmt.Errorf("read engine %q: %s", engine.name, engine.runnerMessage(err))
		}
		if status == Running {
			engine.startFailed.Store(false)
		}
		startFailed := engine.startFailed.Load()
		if startFailed {
			status = Failed
		}
		for i := range claims {
			claim := &claims[i]
			if status == Running && claim.State == ClaimHeld && engine.occupies(claim.GPU) {
				claim.Conflicts = append(claim.Conflicts, engine.name)
			}
			// whatever its runner says: an engine told to stop may well exit
			// non-zero. one that release tried to start and could not has failed.
			if status != Running && !startFailed && slices.Contains(claim.Stopped, engine.name) {
				status = Claimed
			}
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
		if claim := s.claims.blocking(engine, nil); claim != "" {
			err := refusedError(claim)
			logVerb(verb, fmt.Sprintf("engine %q", name), *action, err)
			writeVerbError(w, err)
			return
		}
		err = engine.runner.Start(r.Context())
	} else {
		err = engine.runner.Stop(r.Context())
		if err == nil {
			s.claims.stopped(name)
		}
	}
	if err == nil {
		engine.startFailed.Store(false)
		err = s.store.record(name, Change{When: time.Now().UTC(), Verb: verb, EngineAction: *action})
	}
	logVerb(verb, fmt.Sprintf("engine %q", name), *action, err)
	if err != nil {
		providers.WriteError(w, providers.ErrProviderError(engine.runnerMessage(err)), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleGPUVerb answers a claim or a release with the host's state.
func (s *Server) handleGPUVerb(w http.ResponseWriter, r *http.Request, name, verb string) {
	gpu, err := strconv.Atoi(name)
	known := err == nil && strconv.Itoa(gpu) == name &&
		slices.ContainsFunc(s.hostGPUs(s.claims.snapshot()), func(host GPU) bool { return host.Index == gpu })
	if !known {
		dl.Infof("harness %s gpu %q: unknown GPU", verb, name)
		providers.WriteError(w, providers.NewAPIError(fmt.Sprintf("unknown GPU %q", name), providers.ErrorTypeNotFound), http.StatusNotFound)
		return
	}
	var action EngineAction
	var run func() error
	body := http.MaxBytesReader(w, r.Body, 64<<10)
	switch verb {
	case "claim":
		var request *ClaimRequest
		if request, err = dd.NewJSONReader[ClaimRequest](body, dd.Strict()); err == nil {
			if request.Grace != "" && request.Grace != GraceHost && request.Grace != GraceNone {
				dl.Infof("harness claim gpu %d: unknown grace %q", gpu, request.Grace)
				providers.WriteError(w, providers.NewAPIError(fmt.Sprintf("unknown grace %q (expected host or none)", request.Grace),
					providers.ErrorTypeInvalidRequest), http.StatusBadRequest)
				return
			}
			action = EngineAction{By: request.By, Why: request.Note}
			run = func() error { return s.claims.claim(r.Context(), gpu, request) }
		}
	case "release":
		var request *EngineAction
		if request, err = dd.NewJSONReader[EngineAction](body, dd.Strict()); err == nil {
			action = *request
			// a caller that goes away must not leave a release half done.
			run = func() error { return s.claims.release(context.WithoutCancel(r.Context()), gpu, action) }
		}
	case "idle":
		var report *IdleReport
		if report, err = dd.NewJSONReader[IdleReport](body, dd.Strict()); err == nil {
			for _, engine := range report.Engines {
				if s.byName[engine] == nil {
					dl.Infof("harness idle gpu %d: unknown engine %q", gpu, engine)
					providers.WriteError(w, providers.NewAPIError(fmt.Sprintf("unknown engine %q", engine), providers.ErrorTypeNotFound), http.StatusNotFound)
					return
				}
			}
			action = report.EngineAction
			run = func() error { return s.claims.idle(gpu, report.Engines) }
		}
	}
	if err != nil {
		dl.Infof("harness %s gpu %d: invalid request body", verb, gpu)
		providers.WriteError(w, providers.ErrInvalidJSON, http.StatusBadRequest)
		return
	}
	err = run()
	logVerb(verb, fmt.Sprintf("gpu %d", gpu), action, err)
	if err != nil {
		writeVerbError(w, err)
		return
	}
	if verb == "idle" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	s.handleState(w, r)
}

func writeVerbError(w http.ResponseWriter, err error) {
	if _, refused := err.(refusedError); refused {
		providers.WriteError(w, providers.NewAPIError(err.Error(), providers.ErrorTypeInvalidRequest), http.StatusConflict)
		return
	}
	providers.WriteError(w, providers.ErrProviderError(err.Error()), http.StatusInternalServerError)
}

func logVerb(verb, target string, action EngineAction, err error) {
	if err != nil {
		dl.Warnf("harness %s %s by %q why %q: %v", verb, target, action.By, action.Why, err)
		return
	}
	dl.Infof("harness %s %s by %q why %q: ok", verb, target, action.By, action.Why)
}

// occupies reports whether the engine uses a GPU. an engine that omitted gpus
// uses them all.
func (e *engine) occupies(gpu int) bool {
	return e.gpus == nil || slices.Contains(e.gpus, gpu)
}

func (e *engine) runnerMessage(err error) string {
	message := err.Error()
	for _, unit := range e.units {
		message = strings.ReplaceAll(message, unit, "unit")
	}
	return message
}
