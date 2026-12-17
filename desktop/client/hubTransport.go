package client

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/michaelquigley/df/dd"
	"github.com/openziti/llm-gateway/providers"
	"github.com/openziti/llm-gateway/status"
)

const (
	whoAmIPath    = "/gateway/v1/whoami"
	whoAmIMaxBody = 8 << 20
)

// hubTransport is one way to the hub, with a context of its own that every
// request sent through it carries. retiring it ends them all, whatever closing
// the client underneath would do.
type hubTransport struct {
	client *http.Client
	base   *url.URL
	key    string     // the client's own, sent only by ask
	access zrokAccess // nil for a hub reached by URL
	ctx    context.Context
	cancel context.CancelFunc
}

// newHubTransport gives the client's transport a connection pool of its own,
// since the one it comes with may be go's shared default, and a replacement
// must not inherit a dead connection.
func newHubTransport(ctx context.Context, client *http.Client, base *url.URL, key string, access zrokAccess) *hubTransport {
	shared, ok := client.Transport.(*http.Transport)
	if !ok {
		shared = http.DefaultTransport.(*http.Transport)
	}
	own := shared.Clone()
	own.DisableCompression = true // it would ask for gzip and undo it unseen
	t := &hubTransport{
		client: &http.Client{
			Transport: own,
			// following a redirect is a request the caller did not make.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		base:   base,
		key:    key,
		access: access,
	}
	t.ctx, t.cancel = context.WithCancel(ctx)
	return t
}

// join returns a context that ends with the parent or with the transport.
func (t *hubTransport) join(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(t.ctx, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

// urlFor puts a path and query, as they came, behind the hub's base.
func (t *hubTransport) urlFor(u *url.URL) *url.URL {
	out := *t.base
	out.Path = strings.TrimRight(t.base.Path, "/") + u.Path
	out.RawPath = strings.TrimRight(t.base.EscapedPath(), "/") + u.EscapedPath()
	out.RawQuery = u.RawQuery
	out.ForceQuery = u.ForceQuery
	return &out
}

// ask sends a request of the client's own, with its key. the door's requests
// never come this way.
func (t *hubTransport) ask(ctx context.Context, method string, target *url.URL, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, t.base.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.URL = t.urlFor(target)
	req.Header.Set("Authorization", "Bearer "+t.key)
	return t.client.Do(req)
}

// whoAmI asks the hub what the client's key is, and returns the status code it
// answered with. an error means the hub was not reached. an answer other than
// an identity comes back as its description, with neither.
func (t *hubTransport) whoAmI(timeout time.Duration) (*status.WhoAmI, int, string, error) {
	ctx, cancel := context.WithTimeout(t.ctx, timeout)
	defer cancel()
	resp, err := t.ask(ctx, http.MethodGet, &url.URL{Path: whoAmIPath}, nil)
	if err != nil {
		return nil, 0, "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, whoAmIMaxBody))
	if err != nil {
		return nil, 0, "", err
	}
	if resp.StatusCode == http.StatusOK {
		who, err := dd.NewJSON[status.WhoAmI](body)
		if err != nil || who.Level == "" {
			return nil, resp.StatusCode, "the hub's answer to 'whoami' was not understood", nil
		}
		return who, resp.StatusCode, "", nil
	}
	answer := fmt.Sprintf("the hub answered %d", resp.StatusCode)
	if envelope, err := dd.NewJSON[providers.ErrorResponse](body); err == nil && envelope.Error.Message != "" {
		answer += ": " + envelope.Error.Message
	}
	return nil, resp.StatusCode, answer, nil
}

// close ends what retiring left behind, and deletes the access at zrok.
func (t *hubTransport) close() error {
	t.cancel()
	t.client.CloseIdleConnections()
	if t.access == nil {
		return nil
	}
	return t.access.Close()
}
