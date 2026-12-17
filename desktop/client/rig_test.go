package client

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/michaelquigley/df/dd"
	"github.com/openziti/llm-gateway/providers"
	"github.com/openziti/llm-gateway/status"
	"github.com/openziti/zrok/v2/rest_client_zrok/share"
)

const (
	clientKey  = "sk-client-marker"
	callerKey  = "sk-caller"
	doorAt     = "127.0.0.1:8484"
	windowAt   = "127.0.0.1:41234"
	shareSetup = "hub:\n  zrok_share_token: lab-share\n  key: " + clientKey + "\n"
)

// pipeNet is a network in memory, so that a stepped clock can run over it.
type pipeNet struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeNet() *pipeNet {
	return &pipeNet{conns: make(chan net.Conn), closed: make(chan struct{})}
}

func (p *pipeNet) Accept() (net.Conn, error) {
	select {
	case conn := <-p.conns:
		return conn, nil
	case <-p.closed:
		return nil, net.ErrClosed
	}
}

func (p *pipeNet) Close() error {
	p.once.Do(func() { close(p.closed) })
	return nil
}

func (p *pipeNet) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8484} }

func (p *pipeNet) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	near, far := net.Pipe()
	select {
	case p.conns <- far:
		return near, nil
	case <-p.closed:
		return nil, errors.New("connection refused")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// serve answers handler on a new network until the test ends.
func serve(t *testing.T, handler http.Handler) *pipeNet {
	t.Helper()
	network := newPipeNet()
	server := &http.Server{Handler: handler}
	go server.Serve(network)
	t.Cleanup(func() { server.Close() })
	return network
}

// fakeHub accepts the client's key and the caller's, and records everything it
// is sent.
type fakeHub struct {
	mu      sync.Mutex
	seen    []*http.Request
	whoAmI  http.HandlerFunc // replaces the answer to whoami
	v1      http.HandlerFunc // replaces the answer under /v1
	gateway http.HandlerFunc // replaces the answer under /gateway/v1, but for whoami
}

func (h *fakeHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	who, v1, gateway := h.whoAmI, h.v1, h.gateway
	if r.URL.Path != whoAmIPath {
		h.seen = append(h.seen, r)
	}
	h.mu.Unlock()
	key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	switch {
	case r.URL.Path == whoAmIPath && who != nil:
		who(w, r)
	case key != clientKey && key != callerKey:
		providers.WriteError(w, providers.ErrUnauthorized, http.StatusUnauthorized)
	case r.URL.Path == whoAmIPath:
		body, err := dd.UnbindJSON(&status.WhoAmI{Name: "owner", Level: "root", Models: []string{"qwen"}, Version: "v9.9.9"})
		if err != nil {
			panic(err)
		}
		w.Write(body)
	case strings.HasPrefix(r.URL.Path, hubPrefix) && gateway != nil:
		gateway(w, r)
	case strings.HasPrefix(r.URL.Path, "/v1") && v1 != nil:
		v1(w, r)
	default:
		fmt.Fprint(w, "served")
	}
}

func (h *fakeHub) answer(whoAmI, v1 http.HandlerFunc) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.whoAmI, h.v1 = whoAmI, v1
}

func (h *fakeHub) answerGateway(gateway http.HandlerFunc) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.gateway = gateway
}

func (h *fakeHub) requests() []*http.Request {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.seen)
}

// silent holds a request open and says nothing, as a dead connection does.
func silent(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }

func refusing(w http.ResponseWriter, _ *http.Request) {
	providers.WriteError(w, providers.ErrUnauthorized, http.StatusUnauthorized)
}

// fakeZrok hands out accesses that dial network, which is nil while nothing is
// behind the share.
type fakeZrok struct {
	mu        sync.Mutex
	network   *pipeNet
	disabled  bool
	createErr error
	deleteErr error
	enableErr error
	address   string   // the service the machine is enabled on
	enables   []string // every enabling asked for, as token@service
	made      int
	live      []string // access tokens registered and not deleted
	deletes   []string // every deletion asked for, as access/share
	onNew     func()
}

func (z *fakeZrok) set(change func(*fakeZrok)) {
	z.mu.Lock()
	defer z.mu.Unlock()
	change(z)
}

func (z *fakeZrok) enabled() (bool, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	return !z.disabled, nil
}

func (z *fakeZrok) service() (string, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	return z.address, nil
}

func (z *fakeZrok) enable(accountToken, service string) error {
	z.mu.Lock()
	defer z.mu.Unlock()
	z.enables = append(z.enables, accountToken+"@"+service)
	if z.enableErr != nil {
		return z.enableErr
	}
	z.disabled, z.address = false, service
	return nil
}

func (z *fakeZrok) newAccess(shareToken string) (zrokAccess, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	if z.onNew != nil {
		z.onNew()
	}
	if z.createErr != nil {
		return nil, fmt.Errorf("failed to create access: %w", z.createErr)
	}
	z.made++
	access := &fakeAccess{zrok: z, token: fmt.Sprintf("access-%d", z.made), shareToken: shareToken}
	z.live = append(z.live, access.token)
	return access, nil
}

func (z *fakeZrok) deleteAccess(accessToken, shareToken string) error {
	z.mu.Lock()
	defer z.mu.Unlock()
	z.deletes = append(z.deletes, accessToken+"/"+shareToken)
	if z.deleteErr != nil {
		return z.deleteErr
	}
	if !slices.Contains(z.live, accessToken) {
		return fmt.Errorf("error deleting access: %w", share.NewUnaccessNotFound())
	}
	z.live = slices.DeleteFunc(z.live, func(token string) bool { return token == accessToken })
	return nil
}

func (z *fakeZrok) state() (made int, live, deletes []string) {
	z.mu.Lock()
	defer z.mu.Unlock()
	return z.made, slices.Clone(z.live), slices.Clone(z.deletes)
}

type fakeAccess struct {
	zrok              *fakeZrok
	token, shareToken string
}

func (a *fakeAccess) HTTPClient() *http.Client {
	return &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		a.zrok.mu.Lock()
		behind := a.zrok.network
		a.zrok.mu.Unlock()
		if behind == nil {
			return nil, fmt.Errorf("service '%s' has no terminators", a.shareToken)
		}
		return behind.dial(ctx, network, addr)
	}}}
}

func (a *fakeAccess) Token() string      { return a.token }
func (a *fakeAccess) ShareToken() string { return a.shareToken }
func (a *fakeAccess) Close() error       { return a.zrok.deleteAccess(a.token, a.shareToken) }

// rig is a client over a fake zrok and a fake hub.
type rig struct {
	t            *testing.T
	settingsPath string
	accessPath   string
	zrok         *fakeZrok
	hub          *fakeHub
	behind       *pipeNet // the hub's network, for putting back
	conn         *connection
	door         *door
	window       *windowServer
}

func newRig(t *testing.T) *rig {
	t.Helper()
	dir := t.TempDir()
	r := &rig{
		t:            t,
		settingsPath: filepath.Join(dir, "settings.yaml"),
		accessPath:   filepath.Join(dir, "runtime", "access.yaml"),
		hub:          &fakeHub{},
	}
	r.behind = serve(t, r.hub)
	r.zrok = &fakeZrok{network: r.behind}
	r.write(shareSetup)
	return r
}

func (r *rig) write(settings string) {
	r.t.Helper()
	if err := os.WriteFile(r.settingsPath, []byte(settings), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

// start runs the connection until the test ends.
func (r *rig) start(prepare ...func(*connection)) {
	r.conn = newConnection(r.settingsPath, r.zrok, newRegistrations(r.accessPath))
	for _, p := range prepare {
		p(r.conn)
	}
	r.door = newDoor(r.conn, doorAt)
	r.window = newWindowServer(r.conn, r.door, windowAt, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "the page")
	}))
	ctx, cancel := context.WithCancel(context.Background())
	go r.conn.run(ctx)
	r.t.Cleanup(func() {
		cancel()
		<-r.conn.done
	})
}

func (r *rig) hubDown() { r.zrok.set(func(z *fakeZrok) { z.network = nil }) }
func (r *rig) hubUp()   { r.zrok.set(func(z *fakeZrok) { z.network = r.behind }) }

func (r *rig) want(state State) Status {
	r.t.Helper()
	synctest.Wait()
	got := r.conn.read()
	if got.State != state {
		r.t.Fatalf("state = %q (%s), want %q", got.State, got.Detail, state)
	}
	return got
}

// remembered reads the registration list from disk.
func (r *rig) remembered() []registration {
	r.t.Helper()
	var file registrationFile
	if err := dd.BindYAMLFile(&file, r.accessPath); err != nil {
		r.t.Fatal(err)
	}
	return file.Accesses
}

func request(method, target, key string) *http.Request {
	req := httptest.NewRequest(method, target, nil)
	req.Host = doorAt
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	return req
}

// ask puts one request through the door.
func (r *rig) ask(req *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r.door.ServeHTTP(w, req)
	return w
}

func (r *rig) wantEnded(status int, ended string) {
	r.t.Helper()
	synctest.Wait() // a request is listed once its handler is done
	list := r.door.requests()
	if len(list) == 0 {
		r.t.Fatal("the door's list is empty")
	}
	if last := list[len(list)-1]; last.Status != status || last.Ended != ended {
		r.t.Fatalf("listed as %d %q, want %d %q", last.Status, last.Ended, status, ended)
	}
}

func wantAPIError(t *testing.T, w *httptest.ResponseRecorder, status int, errType, message string) {
	t.Helper()
	envelope, err := dd.NewJSON[providers.ErrorResponse](w.Body.Bytes())
	if err != nil {
		t.Fatalf("body %q: %v", w.Body, err)
	}
	if w.Code != status || envelope.Error.Type != errType || !strings.Contains(envelope.Error.Message, message) {
		t.Fatalf("answered %d %+v, want %d %s naming %q", w.Code, envelope.Error, status, errType, message)
	}
}

func mustParse(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}
