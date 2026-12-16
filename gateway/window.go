package gateway

import (
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/openziti/llm-gateway/harness"
)

const (
	windowBucket      = time.Minute
	windowBuckets     = 60
	windowRefusals    = 50  // recent refusals kept
	windowTransitions = 100 // recent health transitions kept
)

// window is the hub's bounded history, held in memory and lost on restart: an
// hour of one-minute buckets per local endpoint, per dispatched model, and per
// GPU, refusal counts by reason, and rings of recent refusals and health
// transitions. it is fed only by meterCompletion, the refusal path, the
// catalog's transition hook, and the harness polls, and knows nothing of how it
// is served.
type window struct {
	mu        sync.Mutex
	now       func() time.Time
	endpoints map[string]*series[bucket]    // local endpoints, by name
	models    map[string]*series[bucket]    // every dispatched model, local and hosted
	gpus      map[string]*series[gpuBucket] // by "<harness>/<index>"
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

func (b bucket) begins() time.Time { return b.start }

// gpuBucket is one minute of one GPU. each sample carries every figure.
type gpuBucket struct {
	start          time.Time
	samples        int
	utilizationSum float64
	memoryUsedSum  int64
	otherSum       int64
}

func (b gpuBucket) begins() time.Time { return b.start }

// timed is a bucket that knows the minute it covers.
type timed interface{ begins() time.Time }

type series[B timed] struct {
	buckets [windowBuckets]B
	newest  time.Time // start of the newest bucket written
}

// minute returns the bucket starting at m, which is empty when its slot still
// holds a minute that has left the window.
func (s *series[B]) minute(m time.Time, empty B) *B {
	b := &s.buckets[slot(m)]
	if !(*b).begins().Equal(m) {
		*b = empty
	}
	if m.After(s.newest) {
		s.newest = m
	}
	return b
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
		endpoints: make(map[string]*series[bucket]),
		models:    make(map[string]*series[bucket]),
		gpus:      make(map[string]*series[gpuBucket]),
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
	addCompletion(seriesFor(w.models, rec.model), at, rec)
	if rec.endpoint != "" {
		addCompletion(seriesFor(w.endpoints, rec.endpoint), at, rec)
	}
}

// recordGPU adds one sample of a GPU to its series. a GPU that reported no
// figures adds none.
func (w *window) recordGPU(at time.Time, name string, gpu harness.GPU) {
	if gpu.UtilizationPct == nil || gpu.MemoryUsedMiB == nil || gpu.OtherMiB == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.prune(at)
	m := at.Truncate(windowBucket)
	b := seriesFor(w.gpus, name).minute(m, gpuBucket{start: m})
	b.samples++
	b.utilizationSum += *gpu.UtilizationPct
	b.memoryUsedSum += *gpu.MemoryUsedMiB
	b.otherSum += *gpu.OtherMiB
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

func seriesFor[B timed](set map[string]*series[B], name string) *series[B] {
	s, ok := set[name]
	if !ok {
		s = &series[B]{}
		set[name] = s
	}
	return s
}

// prune drops every series whose newest bucket has left the window, which is
// what bounds the series held: the endpoints in config, the models dispatched
// in the last hour, and the GPUs that reported in it.
func (w *window) prune(now time.Time) {
	edge := cutoff(now)
	pruneSeries(w.endpoints, edge)
	pruneSeries(w.models, edge)
	pruneSeries(w.gpus, edge)
}

func pruneSeries[B timed](set map[string]*series[B], edge time.Time) {
	for name, s := range set {
		if !s.newest.After(edge) {
			delete(set, name)
		}
	}
}

func addCompletion(s *series[bucket], at time.Time, rec usageRecord) {
	m := at.Truncate(windowBucket)
	b := s.minute(m, bucket{start: m})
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
	endpoints []seriesView[bucket]
	models    []seriesView[bucket]
	gpus      []seriesView[gpuBucket]
	refusals  []refusalBucket
	recent    []refusalEvent
	health    []transitionEvent
}

type seriesView[B timed] struct {
	name    string
	buckets []B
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
		gpus:      readSeries(w.gpus, edge),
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

func readSeries[B timed](set map[string]*series[B], edge time.Time) []seriesView[B] {
	views := make([]seriesView[B], 0, len(set))
	for name, s := range set {
		v := seriesView[B]{name: name}
		for _, b := range s.buckets {
			if b.begins().After(edge) {
				v.buckets = append(v.buckets, b)
			}
		}
		slices.SortFunc(v.buckets, func(a, b B) int { return a.begins().Compare(b.begins()) })
		views = append(views, v)
	}
	slices.SortFunc(views, func(a, b seriesView[B]) int { return strings.Compare(a.name, b.name) })
	return views
}
