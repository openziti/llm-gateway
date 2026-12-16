package harness

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/michaelquigley/df/dl"
)

// claims holds at most one claim per GPU. mu is never held while an engine
// starts or stops. an engine's own lock is taken before mu, so code that
// already holds mu may only try that lock.
type claims struct {
	engines []*engine
	store   *store
	grace   time.Duration
	mu      sync.Mutex
	byGPU   map[int]*claim
}

type claim struct {
	Claim
	waiting   []string // engines still to be stopped
	releasing bool
	timer     *time.Timer // ends a pending claim's grace
}

// refusedError is a verb the claims refuse, answered as a conflict.
type refusedError string

func (e refusedError) Error() string { return string(e) }

func newClaims(engines []*engine, store *store, grace time.Duration) *claims {
	c := &claims{engines: engines, store: store, grace: grace, byGPU: make(map[int]*claim)}
	for _, saved := range store.claims() {
		c.byGPU[saved.GPU] = &claim{Claim: saved}
	}
	return c
}

// resume picks the saved claims back up at startup. an engine running on a held
// claim's GPU is stopped, and a pending claim waits out what is left of its
// grace.
func (c *claims) resume(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for gpu, entry := range c.byGPU {
		running, err := c.runningOn(ctx, gpu)
		if err != nil {
			return err
		}
		entry.waiting = running
		if entry.State == ClaimHeld {
			c.stopEngines(entry, running)
			continue
		}
		entry.settle()
		c.arm(entry)
	}
	return c.save()
}

func (c *claims) claim(ctx context.Context, gpu int, request *ClaimRequest) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry := c.byGPU[gpu]; entry != nil {
		return refusedError(entry.describe())
	}
	running, err := c.runningOn(ctx, gpu)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	until := now
	if request.Grace != GraceNone {
		until = now.Add(c.grace)
	}
	entry := &claim{
		Claim:   Claim{GPU: gpu, State: ClaimPending, Since: now, GraceUntil: &until, By: request.By, Note: request.Note},
		waiting: running,
	}
	entry.settle()
	c.byGPU[gpu] = entry
	if err := c.save(); err != nil {
		delete(c.byGPU, gpu)
		c.logSave() // take it back out of the store as well
		return err
	}
	c.arm(entry)
	return nil
}

// idle stops the named engines ahead of the grace. one the claim is not waiting
// on is already stopped, or was never running, and needs nothing.
func (c *claims) idle(gpu int, names []string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.byGPU[gpu]
	if entry == nil || entry.State != ClaimPending {
		return refusedError(fmt.Sprintf("gpu %d has no pending claim", gpu))
	}
	c.stopEngines(entry, names)
	return nil
}

// release starts what the claim stopped and then removes it. the claim goes
// last, so a harness that dies part way still knows what to start.
func (c *claims) release(ctx context.Context, gpu int, action EngineAction) error {
	c.mu.Lock()
	entry := c.byGPU[gpu]
	if entry == nil || entry.releasing {
		c.mu.Unlock()
		return refusedError(fmt.Sprintf("gpu %d has no claim to release", gpu))
	}
	entry.releasing = true // no further stop begins
	if entry.timer != nil {
		entry.timer.Stop()
	}
	names := slices.Clone(entry.Stopped)
	c.mu.Unlock()

	action.Why = reason(fmt.Sprintf("gpu %d released", gpu), action.Why)
	var starts sync.WaitGroup
	for _, name := range names {
		starts.Go(func() { c.restart(ctx, entry, name, action) })
	}
	starts.Wait()

	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.byGPU, gpu)
	return c.save()
}

func (c *claims) restart(ctx context.Context, entry *claim, name string, action EngineAction) {
	engine := c.engine(name)
	if engine == nil {
		dl.Warnf("harness release gpu %d: engine %q is no longer declared", entry.GPU, name)
		return
	}
	engine.mu.Lock() // waits for a stop still under way
	defer engine.mu.Unlock()
	if other := c.blocking(engine, entry); other != "" {
		dl.Warnf("harness release gpu %d: engine %q left stopped: %s", entry.GPU, name, other)
		return
	}
	err := engine.runner.Start(ctx)
	engine.startFailed.Store(err != nil)
	c.finish(engine, "start", action, err)
}

// stopEngines stops, in the background, each named engine the claim is still
// waiting on. the caller holds mu.
func (c *claims) stopEngines(entry *claim, names []string) {
	for _, name := range names {
		if slices.Contains(entry.waiting, name) {
			go c.stop(entry, c.engine(name))
		}
	}
}

func (c *claims) stop(entry *claim, engine *engine) {
	engine.mu.Lock()
	defer engine.mu.Unlock()
	ctx := context.Background() // outlives the request that asked
	state, _, err := engine.runner.State(ctx)
	running := err != nil || state == Running

	c.mu.Lock()
	if entry.releasing || !slices.Contains(entry.waiting, engine.name) {
		c.mu.Unlock()
		return
	}
	// saved before the stop. a harness that dies during it, or a stop that only
	// half succeeds, would otherwise leave an engine release never restarts.
	if running && !slices.Contains(entry.Stopped, engine.name) {
		entry.Stopped = append(entry.Stopped, engine.name)
		c.logSave()
	}
	action := EngineAction{By: entry.By, Why: reason(fmt.Sprintf("gpu %d claimed", entry.GPU), entry.Note)}
	c.mu.Unlock()

	if running {
		engine.startFailed.Store(false) // whatever went wrong before, it was up when the claim came
		c.finish(engine, "stop", action, engine.runner.Stop(ctx))
	}
	c.stopped(engine.name)
}

// stopped tells every claim that nothing more will be done to stop the engine.
// one that would not stop is reported as a conflict from here on.
func (c *claims) stopped(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, entry := range c.byGPU {
		if i := slices.Index(entry.waiting, name); i >= 0 {
			entry.waiting = slices.Delete(slices.Clone(entry.waiting), i, i+1)
			entry.settle()
			c.logSave()
		}
	}
}

// finish records a start or stop made for a claim, and logs how it went.
func (c *claims) finish(engine *engine, verb string, action EngineAction, err error) {
	if err == nil {
		err = c.store.record(engine.name, Change{When: time.Now().UTC(), Verb: verb, EngineAction: action})
	}
	logVerb(verb, fmt.Sprintf("engine %q", engine.name), action, err)
}

// blocking describes a claim, other than except, on a GPU the engine occupies.
// it is empty when there is none.
func (c *claims) blocking(engine *engine, except *claim) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, gpu := range slices.Sorted(maps.Keys(c.byGPU)) {
		if entry := c.byGPU[gpu]; entry != except && engine.occupies(gpu) {
			return entry.describe()
		}
	}
	return ""
}

// snapshot returns the claims in GPU order, without their conflicts.
func (c *claims) snapshot() []Claim {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.list()
}

func (c *claims) list() []Claim {
	list := make([]Claim, 0, len(c.byGPU))
	for _, gpu := range slices.Sorted(maps.Keys(c.byGPU)) {
		entry := c.byGPU[gpu].Claim
		entry.Stopped = append([]string{}, entry.Stopped...)
		entry.Conflicts = []string{}
		list = append(list, entry)
	}
	return list
}

// runningOn names the engines running on a GPU. the caller holds mu, so no
// start can pass its claim check meanwhile. an engine whose lock is taken has a
// verb under way and counts as running; stop looks at it again.
func (c *claims) runningOn(ctx context.Context, gpu int) ([]string, error) {
	var names []string
	for _, engine := range c.engines {
		if !engine.occupies(gpu) {
			continue
		}
		if !engine.mu.TryLock() {
			names = append(names, engine.name)
			continue
		}
		state, _, err := engine.runner.State(ctx)
		engine.mu.Unlock()
		if err != nil {
			return nil, fmt.Errorf("read engine %q: %s", engine.name, engine.runnerMessage(err))
		}
		if state == Running {
			names = append(names, engine.name)
		}
	}
	return names, nil
}

func (c *claims) arm(entry *claim) {
	if entry.State != ClaimPending {
		return
	}
	entry.timer = time.AfterFunc(time.Until(*entry.GraceUntil), func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.stopEngines(entry, entry.waiting)
	})
}

func (c *claims) engine(name string) *engine {
	for _, engine := range c.engines {
		if engine.name == name {
			return engine
		}
	}
	return nil
}

func (c *claims) save() error { return c.store.setClaims(c.list()) }

func (c *claims) logSave() {
	if err := c.save(); err != nil {
		dl.Errorf("harness claims: %v", err)
	}
}

// settle holds a pending claim once it waits on nothing.
func (c *claim) settle() {
	if c.State != ClaimPending || len(c.waiting) != 0 {
		return
	}
	c.State, c.GraceUntil = ClaimHeld, nil
	if c.timer != nil {
		c.timer.Stop()
	}
}

func (c *claim) describe() string {
	return fmt.Sprintf("gpu %d is claimed by %q since %s", c.GPU, c.By, c.Since.Format(time.RFC3339))
}

func reason(what, why string) string {
	if why == "" {
		return what
	}
	return what + ": " + why
}
