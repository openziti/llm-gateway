package client

import (
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/michaelquigley/df/dd"
	"github.com/michaelquigley/df/dl"
)

// registration is one access at zrok, by the two tokens that delete it.
type registration struct {
	AccessToken string `dd:"access_token,+secret"`
	ShareToken  string `dd:"share_token,+secret"`
}

type registrationFile struct {
	Accesses []registration
}

// registrations remembers every access the client has created and not yet seen
// deleted, so that one left behind by a kill or by being offline is deleted
// later. only the connection's loop uses it.
type registrations struct {
	path string
	file registrationFile
}

func newRegistrations(path string) *registrations {
	r := &registrations{path: path}
	if err := dd.BindYAMLFile(&r.file, path); err != nil && !errors.Is(err, os.ErrNotExist) {
		dl.Errorf("cannot read the remembered zrok accesses: %v", err)
		r.file = registrationFile{}
	}
	return r
}

func (r *registrations) add(entry registration) {
	r.file.Accesses = append(r.file.Accesses, entry)
	r.save()
}

func (r *registrations) remove(entry registration) {
	r.file.Accesses = slices.DeleteFunc(r.file.Accesses, func(e registration) bool { return e == entry })
	r.save()
}

// sweep tries to delete every remembered access. one that fails stays for the
// next pass, and one zrok no longer has is forgotten.
func (r *registrations) sweep(zrok zrokOps) {
	for _, entry := range slices.Clone(r.file.Accesses) {
		if err := zrok.deleteAccess(entry.AccessToken, entry.ShareToken); err != nil && !accessIsGone(err) {
			dl.Warnf("could not delete a zrok access left behind, and will try again: %v", err)
			continue
		}
		dl.Info("deleted a zrok access left behind")
		r.remove(entry)
	}
}

// save logs a failure and goes on, since the list in memory still serves this
// run.
func (r *registrations) save() {
	if err := r.write(); err != nil {
		dl.Errorf("cannot save the remembered zrok accesses: %v", err)
	}
}

func (r *registrations) write() error {
	dir := filepath.Dir(r.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".access-*.yaml")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	writeErr := dd.UnbindYAMLWriter(r.file, f)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), r.path)
}
