package gateway

import (
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	windowBucket      = time.Minute
	windowBuckets     = 60
	windowRefusals    = 50  // recent refusals kept
	windowTransitions = 100 // recent health transitions kept
)

// window is the hub's bounded history, held in memory and lost on restart: an
// hour of one-minute buckets per local endpoint and per dispatched model,
// refusal counts by reason, and rings of recent refusals and health
// transitions. it is fed only by meterCompletion, the refusal path, and the
// catalog's transition hook, and knows nothing of how it is served.
type window struct {
	mu        sync.Mutex
	now       func() time.Time
	endpoints map[string]*series // local endpoints, by name
	models    map[string]*series // every dispatched model, local and hosted
	refusals  [windowBuckets]refusalBucket
	recent    ring[refusalEvent]
	health    ring[transitionEvent]
}

// bucket is one minute of one series. sums sit beside counts so a reader can
// combine buckets; a timing or token value that was not measured adds to
// neither, so a zero count is how a bucket says nothing was measured.
type bucket struct {
	start            time.Time
	requests, errors int
	durationSum      float64
	ttftN            int
	ttftSum          float64
	tpsN             int
	tpsSum           float64
	usageN           int // completions that reported usage; the token sums cover only these
	promptTokens     int64
	completionTokens int64
}

type series struct {
	buckets [windowBuckets]bucket
	newest  time.Time // start of the newest bucket written
}

type refusalBucket struct {
	start    time.Time
	byReason map[string]int
}

type refusalEvent struct {
	at     time.Time
	reason string
	model  string
}

type transitionEvent struct {
	at       time.Time
	endpoint string
	state    string // "healthy" or "unhealthy"
}

func newWindow(now func() time.Time) *window {
	return &window{
		now:       now,
		endpoints: make(map[string]*series),
		models:    make(map[string]*series),
		recent:    newRing[refusalEvent](windowRefusals),
		health:    newRing[transitionEvent](windowTransitions),
	}
}

// slot is where the minute starting at m lives in a series' buckets.
func slot(m time.Time) int {
	return int((m.Unix() / int64(windowBucket/time.Second)) % windowBuckets)
}

// cutoff is the start of the newest minute that has left the window at now: a
// bucket is inside the window when its start is after it.
func cutoff(now time.Time) time.Time {
	return now.Truncate(windowBucket).Add(-windowBuckets * windowBucket)
}

// recordCompletion adds a metered completion to its model's series and, when a
// local endpoint served it, to that endpoint's series.
func (w *window) recordCompletion(at time.Time, rec usageRecord) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.prune(at)
	w.seriesFor(w.models, rec.model).add(at, rec)
	if rec.endpoint != "" {
		w.seriesFor(w.endpoints, rec.endpoint).add(at, rec)
	}
}

// recordRefusal counts a refusal by reason and keeps it among the recent ones.
// a refused name never makes a series.
func (w *window) recordRefusal(at time.Time, reason, model string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	m := at.Truncate(windowBucket)
	b := &w.refusals[slot(m)]
	if !b.start.Equal(m) {
		*b = refusalBucket{start: m, byReason: make(map[string]int)}
	}
	b.byReason[reason]++
	w.recent.push(refusalEvent{at: at, reason: reason, model: model})
}

// recordTransition keeps an endpoint's health flip among the recent ones. it
// is the catalog's transition hook.
func (w *window) recordTransition(endpoint string, healthy bool, at time.Time) {
	state := "unhealthy"
	if healthy {
		state = "healthy"
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.health.push(transitionEvent{at: at, endpoint: endpoint, state: state})
}

func (w *window) seriesFor(set map[string]*series, name string) *series {
	s, ok := set[name]
	if !ok {
		s = &series{}
		set[name] = s
	}
	return s
}

// prune drops every series whose newest bucket has left the window, which is
// what bounds the series held: the endpoints in config and the models
// dispatched in the last hour.
func (w *window) prune(now time.Time) {
	edge := cutoff(now)
	for _, set := range []map[string]*series{w.endpoints, w.models} {
		for name, s := range set {
			if !s.newest.After(edge) {
				delete(set, name)
			}
		}
	}
}

func (s *series) add(at time.Time, rec usageRecord) {
	m := at.Truncate(windowBucket)
	b := &s.buckets[slot(m)]
	if !b.start.Equal(m) {
		// a reused slot holds a minute that has left the window.
		*b = bucket{start: m}
	}
	if m.After(s.newest) {
		s.newest = m
	}

	b.requests++
	if rec.result.errorType != "" {
		b.errors++
	}
	b.durationSum += rec.duration.Seconds()
	if rec.result.ttft != nil {
		b.ttftN++
		b.ttftSum += rec.result.ttft.Seconds()
	}
	if rec.result.tps != nil {
		b.tpsN++
		b.tpsSum += *rec.result.tps
	}
	if u := rec.result.usage; u != nil {
		b.usageN++
		b.promptTokens += int64(u.PromptTokens)
		b.completionTokens += int64(u.CompletionTokens)
	}
}

// windowView is the window as read at one moment: only buckets inside the
// window, oldest first, and series sorted by name.
type windowView struct {
	endpoints []seriesView
	models    []seriesView
	refusals  []refusalBucket
	recent    []refusalEvent
	health    []transitionEvent
}

type seriesView struct {
	name    string
	buckets []bucket
}

func (w *window) read() windowView {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.now()
	w.prune(now)
	edge := cutoff(now)

	view := windowView{
		endpoints: readSeries(w.endpoints, edge),
		models:    readSeries(w.models, edge),
		recent:    w.recent.all(),
		health:    w.health.all(),
	}
	for _, b := range w.refusals {
		if b.start.After(edge) {
			counts := make(map[string]int, len(b.byReason))
			for reason, n := range b.byReason {
				counts[reason] = n
			}
			view.refusals = append(view.refusals, refusalBucket{start: b.start, byReason: counts})
		}
	}
	slices.SortFunc(view.refusals, func(a, b refusalBucket) int { return a.start.Compare(b.start) })
	return view
}

func readSeries(set map[string]*series, edge time.Time) []seriesView {
	views := make([]seriesView, 0, len(set))
	for name, s := range set {
		v := seriesView{name: name}
		for _, b := range s.buckets {
			if b.start.After(edge) {
				v.buckets = append(v.buckets, b)
			}
		}
		slices.SortFunc(v.buckets, func(a, b bucket) int { return a.start.Compare(b.start) })
		views = append(views, v)
	}
	slices.SortFunc(views, func(a, b seriesView) int { return strings.Compare(a.name, b.name) })
	return views
}
