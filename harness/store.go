package harness

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sync"

	"github.com/michaelquigley/df/dd"
)

type savedState struct {
	EngineChanges map[string]Change
}

type store struct {
	path string
	mu   sync.RWMutex
	data savedState
}

func openStore(path string) (*store, error) {
	var data savedState
	if err := dd.BindJSONFile(&data, path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read harness state %q: %w", path, err)
	}
	s := &store{path: path, data: data}
	if err := s.write(data); err != nil {
		return nil, fmt.Errorf("initialize harness state %q: %w", path, err)
	}
	return s, nil
}

func (s *store) changes() map[string]Change {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return maps.Clone(s.data.EngineChanges)
}

func (s *store) record(name string, change Change) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	next := savedState{EngineChanges: make(map[string]Change, len(s.data.EngineChanges)+1)}
	maps.Copy(next.EngineChanges, s.data.EngineChanges)
	next.EngineChanges[name] = change
	if err := s.write(next); err != nil {
		return fmt.Errorf("save harness state %q: %w", s.path, err)
	}
	s.data = next
	return nil
}

func (s *store) write(data savedState) error {
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".harness-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	writeErr := dd.UnbindJSONWriter(data, f)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), s.path)
}
