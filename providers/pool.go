package providers

import (
	"context"
	"sync/atomic"

	"github.com/michaelquigley/df/dl"
)

// pool is the set of endpoints serving one model id. inside a pool, weighted
// rotation, health, and failover on network errors work as they always have,
// scoped to the pool's members.
type pool struct {
	catalog  *Catalog // health changes are reported through it
	model    string
	members  []*endpoint // unique, config order
	rotation []*endpoint // weighted expansion of members
	counter  atomic.Uint64
}

func newPool(c *Catalog, model string, members []*endpoint) *pool {
	p := &pool{catalog: c, model: model, members: members}
	for _, ep := range members {
		for range ep.weight {
			p.rotation = append(p.rotation, ep)
		}
	}
	return p
}

// servable reports whether some member is healthy.
func (p *pool) servable() bool {
	for _, ep := range p.members {
		if ep.isHealthy() {
			return true
		}
	}
	return false
}

// dispatch tries each member at most once, walking the weighted rotation and
// skipping unhealthy members. a network error marks the member unhealthy and
// moves on; any other error returns at once. when no member is healthy, one
// attempt goes to the first member. it returns the member that answered,
// success or application error; when every attempt fails with a network
// error, there is none and the answer is an *UnavailableError.
func (p *pool) dispatch(attempt func(*endpoint) error) (*endpoint, error) {
	n := len(p.rotation)
	start := int(p.counter.Add(1) - 1)
	tried := make(map[*endpoint]bool, len(p.members))
	for i := range n {
		ep := p.rotation[(start+i)%n]
		if tried[ep] || !ep.isHealthy() {
			continue
		}
		tried[ep] = true
		err := attempt(ep)
		if !isNetworkError(err) {
			return ep, err
		}
		p.markDown(ep, err)
	}

	if len(tried) == 0 {
		// no member is healthy: health marks can lag recovery, so make one
		// best-effort attempt before refusing.
		ep := p.members[0]
		err := attempt(ep)
		if !isNetworkError(err) {
			return ep, err
		}
		p.markDown(ep, err)
	}

	return nil, &UnavailableError{Model: p.model, Reason: "no endpoint serving it could be reached"}
}

func (p *pool) markDown(ep *endpoint, err error) {
	dl.Errorf("endpoint '%s' network error: %v", ep.name, err)
	p.catalog.setHealthy(ep, false)
}

// chatCompletion dispatches a completion and names the member that answered.
func (p *pool) chatCompletion(ctx context.Context, req *ChatCompletionRequest) (*ChatCompletionResponse, string, error) {
	var resp *ChatCompletionResponse
	ep, err := p.dispatch(func(ep *endpoint) error {
		r, err := ep.local.ChatCompletion(ctx, req)
		resp = r
		return err
	})
	if err != nil {
		return nil, endpointName(ep), err
	}
	return resp, ep.name, nil
}

// chatCompletionStream dispatches a streamed completion and names the member
// that answered.
func (p *pool) chatCompletionStream(ctx context.Context, req *ChatCompletionRequest) (<-chan StreamEvent, string, error) {
	var events <-chan StreamEvent
	ep, err := p.dispatch(func(ep *endpoint) error {
		ch, err := ep.local.ChatCompletionStream(ctx, req)
		events = ch
		return err
	})
	if err != nil {
		return nil, endpointName(ep), err
	}
	return events, ep.name, nil
}

func endpointName(ep *endpoint) string {
	if ep == nil {
		return ""
	}
	return ep.name
}
