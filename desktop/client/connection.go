package client

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/michaelquigley/df/dl"
	"github.com/openziti/llm-gateway/gateway"
	"github.com/openziti/llm-gateway/status"
)

const (
	checkInterval = 30 * time.Second // between checks while all is well
	whoAmITimeout = 10 * time.Second
	retryFirst    = 2 * time.Second // the backoff after a failure
	retryMost     = 30 * time.Second
	requestWait   = 5 * time.Second // how long a request waits for the hub
	sleepTick     = 5 * time.Second
	sleepGap      = 15 * time.Second // more wall time than this between looks is a sleep
)

// a hub reached over zrok has no URL. nothing dials this name: the share is in
// the transport.
const zrokHubURL = "http://hub"

var errNotEnabled = errors.New("this machine is not enabled with zrok")

// connection owns the transport to the hub and the client's state. one loop
// builds the transport, asks the hub who the client is, and keeps asking.
type connection struct {
	settingsPath  string
	zrok          zrokOps
	registrations *registrations   // the loop's own
	hub           HubSettings      // the loop's own: what the transport was built from
	now           func() time.Time // read for its wall clock only
	whoAmITimeout time.Duration

	checkNow chan struct{} // a reason not to wait for the next check
	wanted   chan struct{} // a request has begun waiting
	stopped  chan struct{} // no request will be served any more
	done     chan struct{} // and the access is closed too

	mu        sync.Mutex
	status    Status
	changed   chan struct{}   // closed and replaced when the status changes
	transport *hubTransport   // nil while there is none
	retired   []*hubTransport // out of use, for the loop to close
	waiting   int             // requests waiting for the hub
	looked    time.Time       // the wall clock when last compared
}

func newConnection(settingsPath string, zrok zrokOps, registrations *registrations) *connection {
	return &connection{
		settingsPath:  settingsPath,
		zrok:          zrok,
		registrations: registrations,
		now:           time.Now,
		whoAmITimeout: whoAmITimeout,
		checkNow:      make(chan struct{}, 1),
		wanted:        make(chan struct{}, 1),
		stopped:       make(chan struct{}),
		done:          make(chan struct{}),
		status:        Status{State: Connecting},
		changed:       make(chan struct{}),
	}
}

// run keeps the client connected until ctx ends, then deletes its access.
func (c *connection) run(ctx context.Context) {
	defer func() {
		c.mu.Lock()
		c.detachLocked()
		c.mu.Unlock()
		close(c.stopped)
		c.closeRetired()
		close(c.done)
	}()
	go c.watchForSleep(ctx)

	if enabled, err := c.zrok.enabled(); err == nil && enabled {
		c.registrations.sweep(c.zrok)
	}
	backoff := retryFirst
	for {
		ok := c.pass(ctx)
		if ctx.Err() != nil {
			return
		}
		delay := checkInterval
		if ok {
			backoff = retryFirst
		} else {
			delay = backoff
			backoff = min(2*backoff, retryMost)
		}
		if restart := c.pause(ctx, delay, !ok); restart {
			backoff = retryFirst
		}
		if ctx.Err() != nil {
			return
		}
	}
}

// pause waits for the next pass. after a failure it waits no longer than the
// first backoff while a request is waiting, and then says to start the backoff
// over.
func (c *connection) pause(ctx context.Context, delay time.Duration, failed bool) bool {
	began := time.Now()
	timer := time.NewTimer(delay)
	defer timer.Stop()
	restart := false
	if failed && c.hasWaiting() {
		restart = true
		timer.Reset(retryFirst)
	}
	for {
		select {
		case <-ctx.Done():
			return restart
		case <-timer.C:
			return restart
		case <-c.checkNow:
			return restart
		case <-c.wanted:
			if failed && !restart {
				restart = true
				timer.Reset(min(delay, retryFirst) - time.Since(began))
			}
		}
	}
}

// pass brings the transport in line with the settings and asks the hub who the
// client is. it reports whether the client is connected.
func (c *connection) pass(ctx context.Context) bool {
	c.closeRetired()
	settings, err := loadSettings(c.settingsPath)
	if err != nil {
		c.hub = HubSettings{}
		c.retire(NotSetUp, err.Error())
		c.closeRetired()
		return false
	}
	if settings.Hub != c.hub {
		c.hub = settings.Hub
		c.retire(Connecting, "")
		c.closeRetired()
	}

	t := c.current()
	if t == nil {
		var state State
		if t, state, err = c.build(ctx); err != nil {
			c.retire(state, c.redact(err))
			return false
		}
		c.mu.Lock()
		c.transport = t
		c.mu.Unlock()
	}

	who, code, answer, err := t.whoAmI(c.whoAmITimeout)
	switch {
	case ctx.Err() != nil:
		return false
	case err != nil:
		c.mu.Lock()
		if c.transport == t { // else a sleep retired it, and has set the state
			c.detachLocked()
			c.setLocked(Status{State: HubUnreachable, Detail: c.redact(err)})
		}
		c.mu.Unlock()
		c.closeRetired()
		return false
	case who == nil:
		// the hub answered, so the transport works and the requests on it stay.
		c.settle(t, Status{State: KeyRefused, Detail: answer, Answer: code})
		return false
	default:
		c.settle(t, Status{State: Connected, WhoAmI: who})
		return true
	}
}

// build makes a transport from the settings, or names the state that kept it
// from being made.
func (c *connection) build(ctx context.Context) (*hubTransport, State, error) {
	if c.hub.BaseURL != "" {
		base, err := url.Parse(c.hub.BaseURL)
		if err != nil {
			return nil, NotSetUp, err
		}
		client, err := gateway.NewTrustingClient(c.hub.CACert)
		if err != nil {
			return nil, NotSetUp, err
		}
		return newHubTransport(ctx, client, base, c.hub.Key, nil), "", nil
	}

	enabled, err := c.zrok.enabled()
	if err != nil {
		return nil, NoZrokEnvironment, err
	}
	if !enabled {
		return nil, NoZrokEnvironment, errNotEnabled
	}
	base, err := url.Parse(zrokHubURL)
	if err != nil {
		return nil, Connecting, err
	}
	c.registrations.sweep(c.zrok)
	access, err := c.zrok.newAccess(c.hub.ZrokShareToken)
	if err != nil {
		return nil, accessRefusal(err), err
	}
	c.registrations.add(registration{AccessToken: access.Token(), ShareToken: access.ShareToken()})
	return newHubTransport(ctx, access.HTTPClient(), base, c.hub.Key, access), "", nil
}

// retire takes the transport out of use, if there is one, and moves the state.
func (c *connection) retire(state State, detail string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.detachLocked()
	c.setLocked(Status{State: state, Detail: detail})
}

// detachLocked ends every request on the transport. closing it can wait on
// zrok, so that is left to the loop.
func (c *connection) detachLocked() {
	if c.transport == nil {
		return
	}
	c.transport.cancel()
	c.retired = append(c.retired, c.transport)
	c.transport = nil
}

// settle records what the hub answered, unless the transport that asked has
// been retired since.
func (c *connection) settle(t *hubTransport, status Status) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.transport == t {
		c.setLocked(status)
	}
}

func (c *connection) setLocked(next Status) {
	if next.State != c.status.State || next.Detail != c.status.Detail {
		logStatus(next)
	}
	c.status = next
	close(c.changed)
	c.changed = make(chan struct{})
}

func logStatus(s Status) {
	switch {
	case s.WhoAmI != nil:
		dl.Infof("%s: level '%s', %s", s.State, s.WhoAmI.Level, hubVersion(s.WhoAmI))
	case s.Detail != "":
		dl.Warnf("%s: %s", s.State, s.Detail)
	default:
		dl.Infof("%s", s.State)
	}
}

func hubVersion(who *status.WhoAmI) string {
	if who.Version == "" {
		return "hub is a developer build"
	}
	return "hub version " + who.Version
}

func (c *connection) closeRetired() {
	c.mu.Lock()
	retired := c.retired
	c.retired = nil
	c.mu.Unlock()
	for _, t := range retired {
		err := t.close()
		if t.access != nil && (err == nil || accessIsGone(err)) {
			c.registrations.remove(registration{AccessToken: t.access.Token(), ShareToken: t.access.ShareToken()})
		}
	}
}

func (c *connection) current() *hubTransport {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.transport
}

func (c *connection) read() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.status
}

func (c *connection) hasWaiting() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.waiting > 0
}

// redact keeps the share's token, which a failed dial names, out of the detail.
func (c *connection) redact(err error) string {
	if c.hub.ZrokShareToken == "" {
		return err.Error()
	}
	return strings.ReplaceAll(err.Error(), c.hub.ZrokShareToken, "<token>")
}

// acquire returns the transport to send a request on. while the hub cannot be
// reached it waits a few seconds for that to change, then returns the state in
// the transport's place.
func (c *connection) acquire(ctx context.Context) (*hubTransport, State) {
	c.noticeSleep()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.transport != nil && c.status.State.reachesHub() {
		return c.transport, c.status.State
	}

	c.waiting++
	defer func() { c.waiting-- }()
	signal(c.wanted)
	timer := time.NewTimer(requestWait)
	defer timer.Stop()
	for expired := false; !expired; {
		changed := c.changed
		c.mu.Unlock()
		select {
		case <-changed:
		case <-timer.C:
			expired = true
		case <-ctx.Done():
			expired = true
		case <-c.stopped:
			expired = true
		}
		c.mu.Lock()
		if c.transport != nil && c.status.State.reachesHub() {
			return c.transport, c.status.State
		}
	}
	return nil, c.status.State
}

// ready returns the transport without waiting for one, or the state in its
// place. the window asks again in a moment, so nothing is held back for it.
func (c *connection) ready() (*hubTransport, State) {
	c.noticeSleep()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.transport != nil && c.status.State.reachesHub() {
		return c.transport, c.status.State
	}
	return nil, c.status.State
}

// requestFailed has the hub checked at once when a request on the live
// transport failed at the network, and returns the state to tell the caller.
func (c *connection) requestFailed(t *hubTransport) State {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.transport == t {
		signal(c.checkNow)
	}
	if c.status.State.reachesHub() {
		return HubUnreachable // it was, for this request
	}
	return c.status.State
}

func (c *connection) watchForSleep(ctx context.Context) {
	c.noticeSleep()
	ticker := time.NewTicker(sleepTick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.noticeSleep()
		}
	}
}

// noticeSleep retires the transport when more wall-clock time has passed since
// the last look than the ticker allows. the monotonic clock stops while the
// machine sleeps, so Round(0) strips it from the comparison. a request looks
// too, because it can come before the first tick after a wake.
func (c *connection) noticeSleep() {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now().Round(0)
	gap := now.Sub(c.looked)
	first := c.looked.IsZero()
	c.looked = now
	if first || gap <= sleepGap {
		return
	}
	dl.Infof("the machine seems to have slept for %s", gap.Round(time.Second))
	if c.transport != nil {
		c.detachLocked()
		c.setLocked(Status{State: Connecting})
	}
	signal(c.checkNow)
}

// signal leaves a message for the loop without waiting for it to be read.
func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}
