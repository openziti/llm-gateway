package harness

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/michaelquigley/df/dd"
	"github.com/openziti/llm-gateway/providers"
)

const (
	stateTimeout = 5 * time.Second
	// VerbTimeout bounds a verb, since the harness answers one only once systemd
	// has started or stopped the engines.
	VerbTimeout = 150 * time.Second
)

type Client struct {
	http    *http.Client
	baseURL string
	token   string // empty over the local socket, which needs none
}

// NewClient reaches a harness at baseURL through client, which carries the
// transport: plain, trusting a named authority, or over an overlay.
func NewClient(baseURL, token string, client *http.Client) *Client {
	return &Client{http: client, baseURL: strings.TrimRight(baseURL, "/"), token: token}
}

func NewLocalClient() (*Client, error) {
	path := socketPath()
	if path == "" {
		return nil, fmt.Errorf("harness local socket is unavailable: XDG_RUNTIME_DIR is unset")
	}
	dialer := &net.Dialer{}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", path)
		},
	}
	return &Client{http: &http.Client{Transport: transport}, baseURL: "http://harness"}, nil
}

func (c *Client) State(ctx context.Context) (*State, error) {
	return c.do(ctx, stateTimeout, http.MethodGet, statePath, nil)
}

// Start starts an engine, and returns once its runner has.
func (c *Client) Start(ctx context.Context, engine string, action *EngineAction) error {
	_, err := c.do(ctx, VerbTimeout, http.MethodPost, enginePath+url.PathEscape(engine)+"/start", action)
	return err
}

// Stop stops an engine now, and returns once its runner has.
func (c *Client) Stop(ctx context.Context, engine string, action *EngineAction) error {
	_, err := c.do(ctx, VerbTimeout, http.MethodPost, enginePath+url.PathEscape(engine)+"/stop", action)
	return err
}

// Claim claims a GPU and returns the host as the claim left it. a claim that
// has engines to stop comes back pending.
func (c *Client) Claim(ctx context.Context, gpu int, request *ClaimRequest) (*State, error) {
	return c.do(ctx, VerbTimeout, http.MethodPost, fmt.Sprintf("%s%d/claim", gpuPath, gpu), request)
}

// Release releases a GPU and returns the host once its engines were started.
func (c *Client) Release(ctx context.Context, gpu int, action *EngineAction) (*State, error) {
	return c.do(ctx, VerbTimeout, http.MethodPost, fmt.Sprintf("%s%d/release", gpuPath, gpu), action)
}

// Idle reports engines on a pending claim's GPU that have nothing in flight, so
// the harness can stop them ahead of the grace. it is answered before they stop.
func (c *Client) Idle(ctx context.Context, gpu int, report *IdleReport) error {
	_, err := c.do(ctx, stateTimeout, http.MethodPost, fmt.Sprintf("%s%d/idle", gpuPath, gpu), report)
	return err
}

// do returns the host's state, or nil for a verb that is answered without one.
func (c *Client) do(ctx context.Context, timeout time.Duration, method, path string, request any) (*State, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var body io.Reader
	if request != nil {
		data, err := dd.UnbindJSON(request)
		if err != nil {
			return nil, fmt.Errorf("encode harness request: %w", err)
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return nil, err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("reach harness: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		answer := &StatusError{Code: resp.StatusCode}
		if envelope, err := dd.NewJSONReader[providers.ErrorResponse](resp.Body); err == nil {
			answer.API = envelope.Error
		}
		return nil, answer
	}
	state, err := dd.NewJSONReader[State](resp.Body)
	if err != nil {
		return nil, fmt.Errorf("decode harness state: %w", err)
	}
	return state, nil
}
