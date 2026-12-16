package providers

import (
	"context"
	"errors"
	"io"
	"net"
	"slices"
	"sync"
	"time"
)

// endpoint is one local backend: what it serves, where that came from, and
// its health. its models are its declaration when it has one, and otherwise
// the last list a probe saw.
type endpoint struct {
	name     string
	local    *Local
	weight   int
	declared []string // nil when the endpoint is discovered

	mu               sync.RWMutex
	healthy          bool
	consecutiveFails int
	nextCheck        time.Time
	listed           []Model // last successful listing, kept while unhealthy
	probing          bool
	probedAt         time.Time
	probeTook        time.Duration
	healthyAt        time.Time // when the last successful probe was sent
	mismatch         *Mismatch
	out              *Out // nil while in rotation
	inFlight         int  // attempts sent and not yet finished with
}

// the reasons an endpoint is out of rotation.
const (
	OutDraining = "draining"
	OutStopped  = "stopped"
	OutClaimed  = "claimed"
	OutFailed   = "failed"
)

// Out says why an endpoint is out of rotation. it is sent nothing, whatever its
// health.
type Out struct {
	Reason string
	Since  time.Time // for OutClaimed, when the claim was made
}

func (o *Out) equal(other *Out) bool {
	if o == nil || other == nil {
		return o == other
	}
	return o.Reason == other.Reason && o.Since.Equal(other.Since)
}

// setOut takes the endpoint out of rotation, or puts it back with nil, and
// reports whether that changed anything.
func (e *endpoint) setOut(out *Out) (changed bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	changed = !e.out.equal(out)
	e.out = out
	return changed
}

// admit counts one attempt in flight on the endpoint, or returns why it is out
// of rotation. the check and the count share setOut's lock, so once an endpoint
// is out nothing more is sent to it. an admitted attempt is ended with finish.
func (e *endpoint) admit() *Out {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.out == nil {
		e.inFlight++
	}
	return e.out
}

func (e *endpoint) finish() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.inFlight--
}

// isServable reports whether the endpoint is healthy and in rotation.
func (e *endpoint) isServable() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.healthy && e.out == nil
}

// Mismatch is a declared endpoint's disagreement with its own listing.
type Mismatch struct {
	Missing []string // declared ids the listing lacks
	Extra   []string // listed ids the declaration lacks
}

func (e *endpoint) isHealthy() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.healthy
}

// setHealthy records health and reports whether it flipped. callers go through
// Catalog.setHealthy, which logs a flip and reports it.
func (e *endpoint) setHealthy(healthy bool) (flipped bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	flipped = e.healthy != healthy
	e.healthy = healthy
	return flipped
}

// beginProbe claims the endpoint's one probe. it is false while another has it.
func (e *endpoint) beginProbe() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.probing {
		return false
	}
	e.probing = true
	return true
}

func (e *endpoint) endProbe() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.probing = false
}

// modelIDs returns the ids the endpoint serves: its declaration, or its last
// listing.
func (e *endpoint) modelIDs() []string {
	if e.declared != nil {
		return e.declared
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	ids := make([]string, 0, len(e.listed))
	for _, m := range e.listed {
		ids = append(ids, m.ID)
	}
	return ids
}

// models returns the endpoint's models as /v1/models lists them. a declared
// model is the gateway's own entry; a discovered one is what its backend said.
func (e *endpoint) models() []Model {
	if e.declared != nil {
		models := make([]Model, 0, len(e.declared))
		for _, id := range e.declared {
			models = append(models, Model{ID: id, Object: "model", OwnedBy: "local"})
		}
		return models
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	return slices.Clone(e.listed)
}

// currentMismatch returns the endpoint's declaration mismatch, or nil. an
// endpoint that has not listed since boot has none.
func (e *endpoint) currentMismatch() *Mismatch {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.mismatch
}

// recordListing keeps a successful probe's listing. it reports whether the
// endpoint's model set changed, and returns the new mismatch when that changed
// (nil, false when it did not).
func (e *endpoint) recordListing(listed []Model) (modelsChanged bool, mismatch *Mismatch, mismatchChanged bool) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.declared == nil {
		modelsChanged = !sameIDs(e.listed, listed)
	}
	e.listed = listed

	if e.declared == nil {
		return modelsChanged, nil, false
	}
	next := computeMismatch(e.declared, listed)
	if equalMismatch(e.mismatch, next) {
		return modelsChanged, nil, false
	}
	e.mismatch = next
	return modelsChanged, next, true
}

func sameIDs(a, b []Model) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID {
			return false
		}
	}
	return true
}

func computeMismatch(declared []string, listed []Model) *Mismatch {
	listedIDs := make(map[string]bool, len(listed))
	for _, m := range listed {
		listedIDs[m.ID] = true
	}
	declaredIDs := make(map[string]bool, len(declared))
	var mm Mismatch
	for _, id := range declared {
		declaredIDs[id] = true
		if !listedIDs[id] {
			mm.Missing = append(mm.Missing, id)
		}
	}
	for _, m := range listed {
		if !declaredIDs[m.ID] {
			mm.Extra = append(mm.Extra, m.ID)
		}
	}
	if len(mm.Missing) == 0 && len(mm.Extra) == 0 {
		return nil
	}
	return &mm
}

func equalMismatch(a, b *Mismatch) bool {
	if a == nil || b == nil {
		return a == b
	}
	return slices.Equal(a.Missing, b.Missing) && slices.Equal(a.Extra, b.Extra)
}

// isNetworkError returns true for errors that indicate the endpoint is down,
// not application-level errors.
func isNetworkError(err error) bool {
	if err == nil {
		return false
	}
	// a cancellation or an exhausted request deadline is a property of the
	// request, not the endpoint; don't fail over. both arrive wrapped in a
	// net.Error, but retrying an already-doomed request just re-expires and
	// marks every endpoint unhealthy. a genuine endpoint dial timeout is a
	// net.Error that is not the context.DeadlineExceeded sentinel, so it still
	// fails over below. errors.Is handles the wrapped forms.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	// a dropped connection mid-response surfaces as EOF, and any transport-level
	// net.Error (connection refused, timeout, DNS) is an endpoint failure that
	// should fail over; application errors are not. errors.As unwraps, so no
	// manual unwrap recursion is needed.
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr)
}
