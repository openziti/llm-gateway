package providers

import (
	"context"
	"sync"
	"time"

	"github.com/michaelquigley/df/dl"
)

const (
	modelListTimeout = 15 * time.Second // each fetch, the first included
	modelListRetry   = 30 * time.Second // between fetches while the list is unavailable
	modelListRefresh = 10 * time.Minute // between fetches once it has been had
)

// ModelList holds one hosted provider's model list, fetched and kept current
// in the background. requests read it; they never fetch it.
type ModelList struct {
	provider ProviderType
	source   Provider
	timeout  time.Duration
	retry    time.Duration
	refresh  time.Duration

	mu        sync.RWMutex
	models    []Model
	byID      map[string]struct{} // nil until the first fetch succeeds
	fetchedAt time.Time

	cancel context.CancelFunc
	done   chan struct{}
}

// NewModelLists builds a list for each configured hosted provider, openai then
// anthropic, running their first fetches concurrently. it returns once each
// has answered or timed out; a failed first fetch is logged and leaves that
// list unavailable, retried in the background.
func NewModelLists(hosted map[ProviderType]Provider) []*ModelList {
	var lists []*ModelList
	for _, pt := range []ProviderType{ProviderOpenAI, ProviderAnthropic} {
		if p, ok := hosted[pt]; ok {
			lists = append(lists, newModelList(pt, p, modelListTimeout, modelListRetry, modelListRefresh))
		}
	}
	var wg sync.WaitGroup
	for _, l := range lists {
		wg.Add(1)
		go func() {
			defer wg.Done()
			l.fetch(context.Background())
		}()
	}
	wg.Wait()
	for _, l := range lists {
		l.start()
	}
	return lists
}

func newModelList(provider ProviderType, source Provider, timeout, retry, refresh time.Duration) *ModelList {
	return &ModelList{
		provider: provider,
		source:   source,
		timeout:  timeout,
		retry:    retry,
		refresh:  refresh,
		done:     make(chan struct{}),
	}
}

// Holds reports whether the list holds model. known is false until the first
// fetch succeeds; after that a failed refresh keeps the last list.
func (l *ModelList) Holds(model string) (held, known bool) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if l.byID == nil {
		return false, false
	}
	_, held = l.byID[model]
	return held, true
}

// Models returns the held list, or nil while it is unavailable.
func (l *ModelList) Models() []Model {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if l.byID == nil {
		return nil
	}
	out := make([]Model, len(l.models))
	copy(out, l.models)
	return out
}

// ListState is a hosted list as it stands: whether it has been had, when it
// was last fetched, and how many models it holds.
type ListState struct {
	Provider  ProviderType
	Available bool
	FetchedAt time.Time // zero until the first fetch succeeds
	Models    int
}

// State returns the list's current state.
func (l *ModelList) State() ListState {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return ListState{Provider: l.provider, Available: l.byID != nil, FetchedAt: l.fetchedAt, Models: len(l.models)}
}

func (l *ModelList) known() bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.byID != nil
}

// fetch asks the provider for its list under the fetch timeout and keeps it
// on success. a failure leaves whatever was held.
func (l *ModelList) fetch(parent context.Context) {
	ctx, cancel := context.WithTimeout(parent, l.timeout)
	defer cancel()
	models, err := l.source.ListModels(ctx)
	if parent.Err() != nil {
		return // closing
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	if err != nil {
		if l.byID == nil {
			dl.Errorf("model list for '%s' is unavailable: %v", l.provider, err)
		} else {
			dl.Warnf("refreshing model list for '%s' failed, keeping the last list: %v", l.provider, err)
		}
		return
	}
	if l.byID == nil {
		dl.Infof("model list for '%s' holds %d models", l.provider, len(models))
	}
	byID := make(map[string]struct{}, len(models))
	for _, m := range models {
		byID[m.ID] = struct{}{}
	}
	l.models = models
	l.byID = byID
	l.fetchedAt = time.Now()
}

// start keeps the list current: retried while unavailable, refreshed once had.
func (l *ModelList) start() {
	ctx, cancel := context.WithCancel(context.Background())
	l.cancel = cancel
	go func() {
		defer close(l.done)
		for {
			wait := l.refresh
			if !l.known() {
				wait = l.retry
			}
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
				l.fetch(ctx)
			}
		}
	}()
}

// Close stops the background fetches.
func (l *ModelList) Close() error {
	if l.cancel != nil {
		l.cancel()
		<-l.done
	}
	return nil
}
