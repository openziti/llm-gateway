package providers

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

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

// servable reports whether some member is healthy and in rotation.
func (p *pool) servable() bool {
	for _, ep := range p.members {
		if ep.isServable() {
			return true
		}
	}
	return false
}

// dispatch tries each member at most once, walking the weighted rotation and
// skipping members that are unhealthy or out of rotation. a network error marks
// the member unhealthy and moves on; any other error returns at once. when no
// member in rotation is healthy, one attempt goes to the first of them. it
// returns the member that answered, success or application error, with the
// attempt still counted in flight on it; the caller ends that with finish. when
// every attempt fails with a network error, or every member is out of rotation
// and none is made, there is no member and the answer is an *UnavailableError.
func (p *pool) dispatch(attempt func(*endpoint) error) (*endpoint, error) {
	n := len(p.rotation)
	start := int(p.counter.Add(1) - 1)
	tried := make(map[*endpoint]bool, len(p.members))
	for i := range n {
		ep := p.rotation[(start+i)%n]
		if tried[ep] || !ep.isHealthy() || ep.admit() != nil {
			continue
		}
		tried[ep] = true
		err := attempt(ep)
		if !isNetworkError(err) {
			return ep, err
		}
		ep.finish()
		p.markDown(ep, err)
	}

	if len(tried) == 0 {
		// no member in rotation is healthy: health marks can lag recovery, so
		// make one best-effort attempt before refusing. a member that is out is
		// known not to be serving, so it does not get one.
		var outs []*Out
		for _, ep := range p.members {
			if out := ep.admit(); out != nil {
				outs = append(outs, out)
				continue
			}
			err := attempt(ep)
			if !isNetworkError(err) {
				return ep, err
			}
			ep.finish()
			p.markDown(ep, err)
			break
		}
		if len(outs) == len(p.members) {
			return nil, &UnavailableError{Model: p.model, Reason: outReason(outs)}
		}
	}

	return nil, &UnavailableError{Model: p.model, Reason: "no endpoint serving it could be reached"}
}

// outReason says why a pool whose every member is out of rotation cannot serve.
// a claim, the earliest if there are several, wins over any other reason, and
// otherwise the first member's is given.
func outReason(outs []*Out) string {
	var claimed *Out
	for _, out := range outs {
		if out.Reason == OutClaimed && (claimed == nil || out.Since.Before(claimed.Since)) {
			claimed = out
		}
	}
	if claimed != nil {
		return fmt.Sprintf("its GPU is claimed since %s", claimed.Since.UTC().Format(time.RFC3339))
	}
	switch outs[0].Reason {
	case OutDraining:
		return "its engine is stopping"
	case OutFailed:
		return "its engine has failed"
	default:
		return "its engine is stopped"
	}
}

func (p *pool) markDown(ep *endpoint, err error) {
	dl.Errorf("endpoint '%s' network error: %v", ep.name, err)
	p.catalog.setHealthy(ep, false)
}

// chatCompletion dispatches a completion and returns the member that answered,
// as dispatch does.
func (p *pool) chatCompletion(ctx context.Context, req *ChatCompletionRequest) (*ChatCompletionResponse, *endpoint, error) {
	var resp *ChatCompletionResponse
	ep, err := p.dispatch(func(ep *endpoint) error {
		r, err := ep.local.ChatCompletion(ctx, req)
		resp = r
		return err
	})
	if err != nil {
		return nil, ep, err
	}
	return resp, ep, nil
}

// chatCompletionStream dispatches a streamed completion and returns the member
// that answered, as dispatch does.
func (p *pool) chatCompletionStream(ctx context.Context, req *ChatCompletionRequest) (<-chan StreamEvent, *endpoint, error) {
	var events <-chan StreamEvent
	ep, err := p.dispatch(func(ep *endpoint) error {
		ch, err := ep.local.ChatCompletionStream(ctx, req)
		events = ch
		return err
	})
	if err != nil {
		return nil, ep, err
	}
	return events, ep, nil
}
