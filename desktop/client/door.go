package client

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/textproto"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/openziti/llm-gateway/providers"
)

const (
	doorHost    = "127.0.0.1" // loopback only, and not a setting
	doorHistory = 200
)

// how a request through the door ended, as far as can be told without reading
// a body.
const (
	endedCompleted   = "completed"
	endedInterrupted = "interrupted" // cut short after its answer had begun
	endedFailed      = "failed"      // never sent, or never answered
)

// doorRequest is one line of the door's own list.
type doorRequest struct {
	At       time.Time
	Method   string
	Path     string
	Status   int // what it was answered with; 0 for a caller that left first
	Ended    string
	Duration time.Duration
}

// door carries /v1 to the hub and back, each request with the key it came with
// and no other.
type door struct {
	hub     *connection
	address string

	mu     sync.Mutex
	recent []doorRequest // oldest first
}

func newDoor(hub *connection, address string) *door {
	return &door{hub: hub, address: address}
}

func (d *door) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	began := time.Now()
	status, ended, abort := d.serve(w, r)
	d.record(doorRequest{
		At:       began.UTC(),
		Method:   r.Method,
		Path:     r.URL.Path,
		Status:   status,
		Ended:    ended,
		Duration: time.Since(began),
	})
	if abort {
		// returning would end a chunked body as if it were whole.
		panic(http.ErrAbortHandler)
	}
}

// serve answers one request, and returns its status, how it ended, and whether
// the caller's connection has to be cut to show that.
func (d *door) serve(w http.ResponseWriter, r *http.Request) (int, string, bool) {
	if reason := refuseForeign(r, d.address); reason != "" {
		return refuse(w, http.StatusForbidden, providers.NewAPIError(reason, providers.ErrorTypePermission), endedCompleted)
	}
	if !underV1(r.URL.Path) || !underV1(path.Clean(r.URL.Path)) {
		providers.HandleNotFound(w, r)
		return http.StatusNotFound, endedCompleted, false
	}

	t, state := d.hub.acquire(r.Context())
	if t == nil {
		return d.unreachable(w, r, state)
	}
	ctx, done := t.join(r.Context())
	defer done()
	// the hub may answer while the last of the request is still being read, and
	// the server would otherwise close it then and break the answer.
	_ = http.NewResponseController(w).EnableFullDuplex()
	body := r.Body
	if r.ContentLength == 0 {
		body = nil
	}
	out, err := http.NewRequestWithContext(ctx, r.Method, t.base.String(), body)
	if err != nil {
		apiErr := providers.NewAPIError("the request cannot be forwarded", providers.ErrorTypeInvalidRequest)
		return refuse(w, http.StatusBadRequest, apiErr, endedFailed)
	}
	out.URL = t.urlFor(r.URL)
	out.ContentLength = r.ContentLength
	copyHeader(out.Header, r.Header)
	if _, named := out.Header["User-Agent"]; !named {
		out.Header.Set("User-Agent", "") // keeps go from naming itself
	}

	resp, err := t.client.Do(out)
	if err != nil {
		if r.Context().Err() != nil {
			return 0, endedFailed, false
		}
		return d.unreachable(w, r, d.hub.requestFailed(t))
	}
	defer resp.Body.Close()
	if mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type")); err == nil && mediaType == "text/event-stream" {
		return d.relayStream(w, r, t, resp)
	}
	return d.relayBody(w, r, t, resp)
}

func refuse(w http.ResponseWriter, code int, apiErr *providers.APIError, ended string) (int, string, bool) {
	providers.WriteError(w, apiErr, code)
	return code, ended, false
}

func (d *door) unreachable(w http.ResponseWriter, r *http.Request, state State) (int, string, bool) {
	if r.Context().Err() != nil {
		return 0, endedFailed, false
	}
	apiErr := unreachableError(state)
	return refuse(w, providers.StatusCodeForError(apiErr.Type), apiErr, endedFailed)
}

func unreachableError(state State) *providers.APIError {
	return providers.NewAPIError(fmt.Sprintf("the hub cannot be reached: %s", state), providers.ErrorTypeServiceUnavailable)
}

// relayBody copies a response as it comes.
func (d *door) relayBody(w http.ResponseWriter, r *http.Request, t *hubTransport, resp *http.Response) (int, string, bool) {
	copyResponseHeader(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	flusher := http.NewResponseController(w)
	buf := make([]byte, 32<<10)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return resp.StatusCode, endedInterrupted, true
			}
			_ = flusher.Flush()
		}
		if errors.Is(err, io.EOF) {
			return resp.StatusCode, endedCompleted, false
		}
		if err != nil {
			if r.Context().Err() == nil {
				d.hub.requestFailed(t)
			}
			return resp.StatusCode, endedInterrupted, true
		}
	}
}

// relayStream passes on whole events only. half an event closed off would be
// truncated JSON to the reader, which then never sees the error behind it.
func (d *door) relayStream(w http.ResponseWriter, r *http.Request, t *hubTransport, resp *http.Response) (int, string, bool) {
	sse := providers.NewSSEWriter(w)
	if sse == nil {
		apiErr := providers.NewAPIError("streaming is not supported on this connection", providers.ErrorTypeServer)
		return refuse(w, providers.StatusCodeForError(apiErr.Type), apiErr, endedFailed)
	}
	copyResponseHeader(w.Header(), resp.Header)
	w.Header().Del("Content-Length") // an error event would not fit it
	w.WriteHeader(resp.StatusCode)
	flusher := http.NewResponseController(w)
	_ = flusher.Flush()

	reader := bufio.NewReader(resp.Body)
	var event []byte
	for {
		line, err := reader.ReadBytes('\n')
		event = append(event, line...)
		if err == nil {
			if len(bytes.TrimRight(line, "\r\n")) > 0 {
				continue
			}
			if _, err := w.Write(event); err != nil {
				return resp.StatusCode, endedInterrupted, false
			}
			if err := flusher.Flush(); err != nil {
				return resp.StatusCode, endedInterrupted, false
			}
			event = event[:0]
			continue
		}
		if errors.Is(err, io.EOF) && len(event) == 0 {
			return resp.StatusCode, endedCompleted, false
		}
		if r.Context().Err() != nil {
			return resp.StatusCode, endedInterrupted, false
		}
		state := d.hub.requestFailed(t)
		_ = sse.WriteError(providers.NewAPIError(
			fmt.Sprintf("the hub's answer broke off before it was finished: %s", state),
			providers.ErrorTypeServiceUnavailable,
		))
		return resp.StatusCode, endedInterrupted, false
	}
}

func (d *door) record(request doorRequest) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.recent) == doorHistory {
		d.recent = slices.Delete(d.recent, 0, 1)
	}
	d.recent = append(d.recent, request)
}

// requests returns the door's recent requests, oldest first.
func (d *door) requests() []doorRequest {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.recent)
}

func underV1(p string) bool {
	return p == "/v1" || strings.HasPrefix(p, "/v1/")
}

// refuseForeign says why a request is not for the listener at address, or
// nothing. a Host that is some other name is what a rebinding attack looks
// like, and an Origin of elsewhere is a browser acting for another site's page.
func refuseForeign(r *http.Request, address string) string {
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		return "this listener has no loopback address"
	}
	var own []string
	for _, host := range []string{doorHost, "localhost"} {
		own = append(own, net.JoinHostPort(host, port))
		if port == "80" {
			own = append(own, host)
		}
	}
	isOwn := func(hostport string) bool {
		return slices.ContainsFunc(own, func(o string) bool { return strings.EqualFold(o, hostport) })
	}
	if !isOwn(r.Host) {
		return "this request is not addressed to this machine's loopback address"
	}
	for _, origin := range r.Header.Values("Origin") {
		if host, ok := strings.CutPrefix(origin, "http://"); !ok || !isOwn(host) {
			return "requests from web pages are refused here"
		}
	}
	return ""
}

// hopHeaders belong to one connection and not to the message, as
// net/http/httputil lists them.
var hopHeaders = []string{
	"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization",
	"Te", "Trailer", "Transfer-Encoding", "Upgrade",
}

func copyHeader(to, from http.Header) {
	drop := slices.Clone(hopHeaders)
	for _, value := range from.Values("Connection") {
		for name := range strings.SplitSeq(value, ",") {
			drop = append(drop, textproto.CanonicalMIMEHeaderKey(strings.TrimSpace(name)))
		}
	}
	for name, values := range from {
		if !slices.Contains(drop, name) {
			to[name] = slices.Clone(values)
		}
	}
}

// copyResponseHeader also leaves out any leave for a web page to read the
// answer, which the door never gives.
func copyResponseHeader(to, from http.Header) {
	copyHeader(to, from)
	for name := range to {
		if strings.HasPrefix(name, "Access-Control-") {
			delete(to, name)
		}
	}
}
