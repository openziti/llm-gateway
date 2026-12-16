package client

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/openziti/llm-gateway/providers"
)

func TestDoorAddsNoKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t)
		r.start()
		r.want(Connected)

		w := r.ask(request("POST", "/v1/chat/completions", ""))
		wantAPIError(t, w, http.StatusUnauthorized, providers.ErrorTypeAuthentication, "invalid API key")
		if w = r.ask(request("POST", "/v1/chat/completions?beta=1", callerKey)); w.Code != http.StatusOK || w.Body.String() != "served" {
			t.Fatalf("answered %d %q", w.Code, w.Body)
		}

		seen := r.hub.requests()
		if len(seen) != 2 {
			t.Fatalf("hub saw %d requests, want 2", len(seen))
		}
		if got := seen[0].Header.Values("Authorization"); len(got) != 0 {
			t.Fatalf("a request with no key reached the hub with %q", got)
		}
		if got := seen[1].Header.Values("Authorization"); len(got) != 1 || got[0] != "Bearer "+callerKey {
			t.Fatalf("a request with a key reached the hub with %q", got)
		}
		if got := seen[1].URL.RequestURI(); got != "/v1/chat/completions?beta=1" {
			t.Fatalf("the hub was asked for %q", got)
		}
		for _, req := range seen {
			for name, values := range req.Header {
				if strings.Contains(strings.Join(values, " "), clientKey) {
					t.Fatalf("the client's key is in %s", name)
				}
			}
			// nothing else is added either: go would name itself and ask for gzip.
			if req.Header.Get("User-Agent") != "" || req.Header.Get("Accept-Encoding") != "" {
				t.Fatalf("headers were added: %v", req.Header)
			}
		}
	})
}

func TestDoorCarriesOnlyV1(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t)
		r.start()
		r.want(Connected)
		for _, target := range []string{
			"/gateway/v1/snapshot", "/metrics", "/", "/v1beta/models",
			"/v1/../gateway/v1/snapshot", "/v1/%2e%2e/gateway/v1/snapshot", "/v1/..%2fmetrics",
		} {
			w := r.ask(request("GET", target, clientKey))
			wantAPIError(t, w, http.StatusNotFound, providers.ErrorTypeNotFound, "unknown path")
		}
		if seen := r.hub.requests(); len(seen) != 0 {
			t.Fatalf("the hub saw %s", seen[0].URL)
		}
	})
}

func TestDoorReturnsARedirectAsItCame(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t)
		r.hub.answer(nil, func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path == "/v1/models" {
				w.Header().Set("Location", "/gateway/v1/snapshot")
				w.WriteHeader(http.StatusTemporaryRedirect)
			}
		})
		r.start()
		r.want(Connected)
		w := r.ask(request("GET", "/v1/models", callerKey))
		if w.Code != http.StatusTemporaryRedirect || w.Header().Get("Location") != "/gateway/v1/snapshot" {
			t.Fatalf("answered %d to %q", w.Code, w.Header().Get("Location"))
		}
		if seen := r.hub.requests(); len(seen) != 1 {
			t.Fatalf("the hub saw %d requests, want 1", len(seen))
		}
	})
}

func TestDoorRefusesWhatIsNotItsOwn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t)
		// a hub that lets any page in must not make the door do so.
		r.hub.answer(nil, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			fmt.Fprint(w, "served")
		})
		r.start()
		r.want(Connected)
		for _, tc := range []struct {
			host, origin string
			want         int
		}{
			{"127.0.0.1:8484", "", 200},
			{"localhost:8484", "", 200},
			{"LocalHost:8484", "http://127.0.0.1:8484", 200},
			{"rebound.example:8484", "", 403},
			{"localhost:9999", "", 403},
			{"localhost", "", 403},
			{"192.168.1.20:8484", "", 403},
			{"", "", 403},
			{"localhost:8484", "https://page.example", 403},
			{"localhost:8484", "http://localhost:3000", 403},
			{"localhost:8484", "https://localhost:8484", 403},
			{"localhost:8484", "null", 403},
		} {
			before := len(r.hub.requests())
			req := request("POST", "/v1/chat/completions", callerKey)
			req.Host = tc.host
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			w := r.ask(req)
			if w.Code != tc.want {
				t.Errorf("host %q origin %q: %d, want %d", tc.host, tc.origin, w.Code, tc.want)
			}
			for name := range w.Header() {
				if strings.HasPrefix(name, "Access-Control-") {
					t.Errorf("host %q origin %q: answered with %s", tc.host, tc.origin, name)
				}
			}
			if tc.want == 403 {
				wantAPIError(t, w, 403, providers.ErrorTypePermission, "")
				if len(r.hub.requests()) != before {
					t.Errorf("host %q origin %q: the hub saw it", tc.host, tc.origin)
				}
			}
		}
	})
}

const (
	firstEvent  = `data: {"id":"c","choices":[{"index":0,"delta":{"content":"one"}}]}` + "\n\n"
	secondEvent = `data: {"id":"c","choices":[{"index":0,"delta":{"content":"two"}}]}` + "\n\n"
	halfEvent   = `data: {"id":"c","choices":[{"index":0,"delta":{"content":"thr`
)

// breakingStream sends two events and half a third, then drops the connection.
func breakingStream(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	for _, part := range []string{firstEvent, secondEvent, halfEvent} {
		fmt.Fprint(w, part)
		w.(http.Flusher).Flush()
	}
	panic(http.ErrAbortHandler)
}

// readThroughDoor reads a completion through a served door with the gateway's
// own reader for an OpenAI stream.
func readThroughDoor(t *testing.T, r *rig) (contents []string, done bool, err error) {
	t.Helper()
	front := serve(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		req.Header.Set("Authorization", "Bearer "+callerKey)
		r.door.ServeHTTP(w, req)
	}))
	transport := &http.Transport{DialContext: front.dial}
	t.Cleanup(transport.CloseIdleConnections)
	reader := providers.NewLocalWithClient("http://"+doorAt, &http.Client{Transport: transport})
	events, err := reader.ChatCompletionStream(context.Background(), &providers.ChatCompletionRequest{Model: "qwen"})
	if err != nil {
		return nil, false, err
	}
	for event := range events {
		switch {
		case event.Err != nil:
			err = event.Err
		case event.Done:
			done = true
		case event.Chunk != nil && len(event.Chunk.Choices) > 0:
			contents = append(contents, fmt.Sprint(event.Chunk.Choices[0].Delta.Content))
		}
	}
	return contents, done, err
}

func TestBrokenStreamEndsWithAnErrorEvent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t)
		r.hub.answer(nil, breakingStream)
		r.start()
		r.want(Connected)

		contents, done, err := readThroughDoor(t, r)
		if len(contents) != 2 || contents[0] == contents[1] || done {
			t.Fatalf("read %q, done %v", contents, done)
		}
		var apiErr *providers.APIError
		if !asAPIError(err, &apiErr) || apiErr.Type != providers.ErrorTypeServiceUnavailable {
			t.Fatalf("the stream ended with %v, want the door's error", err)
		}
		r.wantEnded(200, endedInterrupted)

		// and in bytes: whole events, then one error, with none of the third.
		w := r.ask(request("POST", "/v1/chat/completions", callerKey))
		rest, ok := strings.CutPrefix(w.Body.String(), firstEvent+secondEvent)
		if !ok || !strings.HasPrefix(rest, `data: {"error":`) || strings.Count(rest, "\n\n") != 1 || strings.Contains(rest, "thr") {
			t.Fatalf("the door sent %q", w.Body)
		}
	})
}

func TestStreamIsForwardedAsItCame(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t)
		const sent = ": keepalive\n\nevent: x\r\ndata: a\r\ndata: b\r\n\r\n" + firstEvent + "data: [DONE]\n\n"
		r.hub.answer(nil, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			for i := range len(sent) {
				fmt.Fprint(w, sent[i:i+1])
				w.(http.Flusher).Flush()
			}
		})
		r.start()
		r.want(Connected)
		if w := r.ask(request("POST", "/v1/chat/completions", callerKey)); w.Body.String() != sent {
			t.Fatalf("the door sent %q", w.Body)
		}
		r.wantEnded(200, endedCompleted)
	})
}

func TestEachEventIsPassedOnWhenItIsWhole(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t)
		r.hub.answer(nil, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			for _, part := range []string{firstEvent, halfEvent, "ee\"}}]}\n\n"} {
				fmt.Fprint(w, part)
				w.(http.Flusher).Flush()
				time.Sleep(3 * time.Second)
			}
		})
		r.start()
		r.want(Connected)
		began := time.Now()
		resp := throughDoor(t, r, "POST", "/v1/chat/completions")
		for i, want := range []struct {
			event string
			after time.Duration
		}{
			{firstEvent, 0},
			{halfEvent + "ee\"}}]}\n\n", 6 * time.Second}, // none of it before all of it
		} {
			buf := make([]byte, 1024)
			n, err := resp.Body.Read(buf)
			if got := string(buf[:n]); got != want.event || time.Since(began) != want.after {
				t.Fatalf("read %d: %q after %s, %v", i, got, time.Since(began), err)
			}
		}
		time.Sleep(4 * time.Second) // the hub's last pause
	})
}

// throughDoor sends one request to the door over a connection of its own.
func throughDoor(t *testing.T, r *rig, method, path string) *http.Response {
	t.Helper()
	front := serve(t, r.door)
	transport := &http.Transport{DialContext: front.dial}
	t.Cleanup(transport.CloseIdleConnections)
	req, err := http.NewRequest(method, "http://"+doorAt+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+callerKey)
	resp, err := (&http.Client{Transport: transport}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

// a body cut short must not reach the caller looking whole.
func TestBrokenBodyIsCut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t)
		r.hub.answer(nil, func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, `{"half":`)
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		})
		r.start()
		r.want(Connected)
		resp := throughDoor(t, r, "GET", "/v1/models")
		if body, err := io.ReadAll(resp.Body); err == nil {
			t.Fatalf("read %q as a whole body", body)
		}
		r.wantEnded(200, endedInterrupted)
	})
}

func TestDoorListSaysHowARequestEnded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t)
		r.start()
		r.want(Connected)
		r.ask(request("GET", "/v1/models", callerKey))
		r.wantEnded(200, endedCompleted)
		r.ask(request("GET", "/v1/models", "wrong"))
		r.wantEnded(401, endedCompleted)
		r.hub.answer(nil, breakingStream)
		r.ask(request("GET", "/v1/models", callerKey))
		r.wantEnded(200, endedInterrupted)
		r.hubDown()
		r.conn.current().client.CloseIdleConnections()
		r.ask(request("GET", "/v1/models", callerKey))
		r.wantEnded(503, endedFailed)

		for range doorHistory + 5 {
			r.ask(request("GET", "/elsewhere", ""))
		}
		if list := r.door.requests(); len(list) != doorHistory || list[0].Path != "/elsewhere" {
			t.Fatalf("the list holds %d, the oldest %+v", len(list), list[0])
		}
	})
}

func TestRequestWaitsForTheHub(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t)
		r.hubDown()
		r.start()
		time.Sleep(5 * time.Minute) // long enough for the backoff to be at its most
		r.want(HubUnreachable)

		began := time.Now()
		w := r.ask(request("GET", "/v1/models", callerKey))
		wantAPIError(t, w, http.StatusServiceUnavailable, providers.ErrorTypeServiceUnavailable, "hub unreachable")
		if strings.Contains(w.Body.String(), "lab-share") {
			t.Fatal("the answer carries the share's token")
		}
		if waited := time.Since(began); waited != requestWait {
			t.Fatalf("refused after %s, want %s", waited, requestWait)
		}

		for _, back := range []time.Duration{2 * time.Second, 3 * time.Second} {
			r.hubDown()
			r.conn.mu.Lock()
			if r.conn.transport != nil {
				r.conn.transport.client.CloseIdleConnections()
			}
			r.conn.mu.Unlock()
			time.Sleep(5*time.Minute + 7*time.Second) // between two checks
			r.want(HubUnreachable)
			began = time.Now()
			time.AfterFunc(back, r.hubUp)
			if w := r.ask(request("GET", "/v1/models", callerKey)); w.Code != http.StatusOK {
				t.Fatalf("answered %d with the hub back after %s", w.Code, back)
			}
			if waited := time.Since(began); waited < back || waited >= requestWait {
				t.Fatalf("served after %s with the hub back after %s", waited, back)
			}
		}
	})
}

// the client's own key being refused holds nobody else back, and the checks
// that find it refused leave a completion in progress alone.
func TestRefusedKeyHoldsNoRequestBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t)
		r.hub.answer(refusing, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			for range 60 {
				fmt.Fprint(w, firstEvent)
				w.(http.Flusher).Flush()
				time.Sleep(2 * time.Second)
			}
			fmt.Fprint(w, "data: [DONE]\n\n")
		})
		r.start()
		r.want(KeyRefused)
		began := time.Now()
		w := r.ask(request("POST", "/v1/chat/completions", callerKey))
		if took := time.Since(began); took != 2*time.Minute {
			t.Fatalf("the completion took %s", took)
		}
		if w.Body.String() != strings.Repeat(firstEvent, 60)+"data: [DONE]\n\n" {
			t.Fatalf("the completion was interrupted: ...%s", w.Body.String()[max(0, w.Body.Len()-200):])
		}
		r.want(KeyRefused)
		if made, _, _ := r.zrok.state(); made != 1 {
			t.Fatalf("%d accesses were made, want 1", made)
		}
	})
}

func asAPIError(err error, target **providers.APIError) bool {
	apiErr, ok := err.(*providers.APIError)
	*target = apiErr
	return ok
}

// the hub may answer before the request has finished arriving.
func TestAnswerAheadOfTheRequestIsNotBroken(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRig(t)
		r.hub.answer(nil, func(w http.ResponseWriter, req *http.Request) {
			_ = http.NewResponseController(w).EnableFullDuplex()
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, firstEvent)
			w.(http.Flusher).Flush()
			n, err := io.Copy(io.Discard, req.Body)
			fmt.Fprintf(w, "data: %d %v\n\n", n, err)
		})
		r.start()
		r.want(Connected)
		front := serve(t, r.door)
		transport := &http.Transport{DialContext: front.dial}
		defer transport.CloseIdleConnections()
		sending, rest := io.Pipe()
		req, err := http.NewRequest("POST", "http://"+doorAt+"/v1/chat/completions", sending)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+callerKey)
		go func() {
			fmt.Fprint(rest, "first")
			time.Sleep(time.Second)
			fmt.Fprint(rest, "second")
			rest.Close()
		}()
		resp, err := (&http.Client{Transport: transport}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if body, err := io.ReadAll(resp.Body); err != nil || string(body) != firstEvent+"data: 11 <nil>\n\n" {
			t.Fatalf("read %q, %v", body, err)
		}
	})
}
