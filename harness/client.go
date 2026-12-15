package harness

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/michaelquigley/df/dd"
	"github.com/openziti/llm-gateway/providers"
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
	return &Client{http: &http.Client{Transport: transport, Timeout: 5 * time.Second}}, nil
}

func (c *Client) State(ctx context.Context) (*State, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://harness"+statePath, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("read harness state: %w", err)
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
