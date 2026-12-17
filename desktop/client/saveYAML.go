package client

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/michaelquigley/df/dd"
)

// saveYAML replaces a file whole, readable by this account only, as everything
// the client keeps has to be.
func saveYAML(path string, value any) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".*.yaml")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	writeErr := dd.UnbindYAMLWriter(value, f)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
