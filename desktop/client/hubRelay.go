package client

import (
	"io"
	"maps"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/openziti/llm-gateway/providers"
)

const (
	relayPrefix    = "/api/hub/"
	hubPrefix      = "/gateway/v1/"
	relayHold      = time.Second
	requestMaxBody = 64 << 10
)

// hubRelay carries the window's status and control to the hub with the client's
// own key, and brings back what the hub says as it said it.
type hubRelay struct {
	hub *connection

	mu   sync.Mutex
	held map[heldKey]*heldAnswer
}

// heldKey names the transport too, so that nothing outlives a change of key.
type heldKey struct {
	transport *hubTransport
	uri       string
}

// heldAnswer is one answer for every window that asks in the same moment.
type heldAnswer struct {
	done    chan struct{} // closed once the rest is set
	expires time.Time     // under the relay's lock; zero until then
	code    int
	header  http.Header
	body    []byte
	failed  State // why there is no answer, when there is none
}

func newHubRelay(hub *connection) *hubRelay {
	return &hubRelay{hub: hub, held: map[heldKey]*heldAnswer{}}
}

// read relays one of the hub's status routes, asking the hub at most once a
// second however many windows are open.
func (h *hubRelay) read(w http.ResponseWriter, r *http.Request) {
	target, ok := hubTarget(r.URL)
	if !ok {
		providers.HandleNotFound(w, r)
		return
	}
	t, state := h.hub.ready()
	if t == nil {
		writeUnreachable(w, state)
		return
	}
	answer := h.hold(t, target)
	select {
	case <-answer.done:
		answer.write(w)
	case <-r.Context().Done():
	}
}

func (h *hubRelay) hold(t *hubTransport, target *url.URL) *heldAnswer {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	maps.DeleteFunc(h.held, func(_ heldKey, a *heldAnswer) bool { return !a.expires.IsZero() && !now.Before(a.expires) })
	key := heldKey{transport: t, uri: target.RequestURI()}
	if answer, ok := h.held[key]; ok {
		return answer
	}
	answer := &heldAnswer{done: make(chan struct{})}
	h.held[key] = answer
	go func() {
		// not the asking window's context, since another may be waiting too.
		resp, err := t.ask(t.ctx, http.MethodGet, target, nil)
		h.fill(answer, t, resp, err)
		h.mu.Lock()
		answer.expires = time.Now().Add(relayHold)
		h.mu.Unlock()
		close(answer.done)
	}()
	return answer
}

// control relays one of the hub's control routes. whether the key may is for
// the hub to say.
func (h *hubRelay) control(w http.ResponseWriter, r *http.Request) {
	target, ok := hubTarget(r.URL)
	if !ok {
		providers.HandleNotFound(w, r)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, requestMaxBody))
	if err != nil {
		providers.WriteError(w, providers.NewAPIError("the request body cannot be read", providers.ErrorTypeInvalidRequest), http.StatusBadRequest)
		return
	}
	t, state := h.hub.ready()
	if t == nil {
		writeUnreachable(w, state)
		return
	}
	ctx, done := t.join(r.Context())
	defer done()
	resp, err := t.ask(ctx, http.MethodPost, target, body)
	// what was held is from before this.
	h.mu.Lock()
	h.held = map[heldKey]*heldAnswer{}
	h.mu.Unlock()
	if err != nil && r.Context().Err() != nil {
		return
	}
	answer := &heldAnswer{}
	h.fill(answer, t, resp, err)
	answer.write(w)
}

func (h *hubRelay) fill(answer *heldAnswer, t *hubTransport, resp *http.Response, err error) {
	if err == nil {
		defer resp.Body.Close()
		answer.body, err = io.ReadAll(resp.Body)
	}
	if err != nil {
		answer.failed = h.hub.requestFailed(t)
		return
	}
	answer.code, answer.header = resp.StatusCode, resp.Header
}

func (a *heldAnswer) write(w http.ResponseWriter) {
	if a.failed != "" {
		writeUnreachable(w, a.failed)
		return
	}
	copyResponseHeader(w.Header(), a.header)
	w.WriteHeader(a.code)
	_, _ = w.Write(a.body)
}

// hubTarget is the hub's route behind one of the window's, escaped as it came.
// one that climbs out of the prefix is none of the relay's.
func hubTarget(u *url.URL) (*url.URL, bool) {
	plain, ok := strings.CutPrefix(u.Path, relayPrefix)
	escaped, escapedOK := strings.CutPrefix(u.EscapedPath(), relayPrefix)
	if !ok || !escapedOK || path.Clean(u.Path) != u.Path {
		return nil, false
	}
	return &url.URL{Path: hubPrefix + plain, RawPath: hubPrefix + escaped, RawQuery: u.RawQuery}, true
}

func writeUnreachable(w http.ResponseWriter, state State) {
	apiErr := unreachableError(state)
	providers.WriteError(w, apiErr, providers.StatusCodeForError(apiErr.Type))
}
