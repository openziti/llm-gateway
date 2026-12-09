package providers

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// scriptedSource answers ListModels from fail: a failure while it is set,
// otherwise its models.
type scriptedSource struct {
	mockProvider
	mu   sync.Mutex
	fail bool
}

func (s *scriptedSource) setFail(fail bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fail = fail
}

func (s *scriptedSource) ListModels(ctx context.Context) ([]Model, error) {
	s.lists.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail {
		return nil, errors.New("unreachable")
	}
	return s.models, nil
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestModelList(t *testing.T) {
	src := &scriptedSource{mockProvider: mockProvider{models: listing("gpt-4")}, fail: true}
	l := newModelList(ProviderOpenAI, src, time.Second, 10*time.Millisecond, 10*time.Millisecond)
	l.fetch(context.Background())
	l.start()
	t.Cleanup(func() { l.Close() })

	// unavailable until the first success.
	if held, known := l.Holds("gpt-4"); held || known {
		t.Fatalf("after a failed first fetch: held=%v known=%v, want unavailable", held, known)
	}
	if l.Models() != nil {
		t.Errorf("unavailable list lists %v", l.Models())
	}

	// retried while unavailable.
	waitFor(t, "a retry", func() bool { return src.lists.Load() >= 3 })
	src.setFail(false)
	waitFor(t, "the list to be had", func() bool { _, known := l.Holds("gpt-4"); return known })
	if held, _ := l.Holds("gpt-4"); !held {
		t.Error("list does not hold what was fetched")
	}
	if held, known := l.Holds("gpt-5"); held || !known {
		t.Errorf("a name the list lacks: held=%v known=%v, want known and not held", held, known)
	}

	// the last list is kept across a failed refresh.
	src.setFail(true)
	calls := src.lists.Load()
	waitFor(t, "failed refreshes", func() bool { return src.lists.Load() >= calls+2 })
	if held, known := l.Holds("gpt-4"); !held || !known {
		t.Errorf("after failed refreshes: held=%v known=%v, want the last list kept", held, known)
	}
}

func TestModelListsBootConcurrently(t *testing.T) {
	slow := &slowSource{delay: 200 * time.Millisecond}
	began := time.Now()
	lists := testLists(t, map[ProviderType]Provider{ProviderOpenAI: slow, ProviderAnthropic: slow})
	if took := time.Since(began); took >= 2*slow.delay {
		t.Errorf("two first fetches took %s, want them concurrent", took)
	}
	if len(lists) != 2 || lists[0].provider != ProviderOpenAI || lists[1].provider != ProviderAnthropic {
		t.Fatalf("lists = %v, want openai then anthropic", lists)
	}
	for _, l := range lists {
		if _, known := l.Holds("x"); !known {
			t.Errorf("'%s' not had at return", l.provider)
		}
	}
}

type slowSource struct {
	mockProvider
	delay time.Duration
}

func (s *slowSource) ListModels(ctx context.Context) ([]Model, error) {
	time.Sleep(s.delay)
	return listing("x"), nil
}
