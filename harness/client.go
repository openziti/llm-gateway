package harness

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/michaelquigley/df/dd"
	"github.com/openziti/llm-gateway/providers"
)

const (
	stateTimeout = 5 * time.Second
	// VerbTimeout bounds a verb, since the harness answers a release only once
	// systemd has started its engines.
	VerbTimeout = 150 * time.Second
)

type Client struct {
	http *http.Client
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
	return &Client{http: &http.Client{Transport: transport}}, nil
}

func (c *Client) State(ctx context.Context) (*State, error) {
	return c.do(ctx, stateTimeout, http.MethodGet, statePath, nil)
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
	req, err := http.NewRequestWithContext(ctx, method, "http://harness"+path, body)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("reach harness: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if envelope, err := dd.NewJSONReader[providers.ErrorResponse](resp.Body); err == nil && envelope.Error.Message != "" {
			return nil, fmt.Errorf("harness answered HTTP %d: %s", resp.StatusCode, envelope.Error.Message)
		}
		return nil, fmt.Errorf("harness answered HTTP %d", resp.StatusCode)
	}
	state, err := dd.NewJSONReader[State](resp.Body)
	if err != nil {
		return nil, fmt.Errorf("decode harness state: %w", err)
	}
	return state, nil
}
