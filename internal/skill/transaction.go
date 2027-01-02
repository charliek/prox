package skill

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
)

// Each destination gets a private workspace beside the physical skills
// directory. Scanners never see a partial skill or a previous backup.
type destination struct {
	path, parent string // logical leaf and physical skills directory
	project      bool
	before       os.FileInfo
	skip         bool

	root       *os.Root
	work, slot string // relative to root
	saved      bool
	installed  os.FileInfo
	// checked is all that an uninstall may delete of the saved copy: what
	// its last look found there. Nil means everything.
	checked []string
}

func (d *destination) physical() string { return filepath.Join(d.parent, "prox") }

func commit(dir, link *destination, files map[string][]byte, res *Result, force bool) (err error) {
	var pending []*destination
	for _, d := range []*destination{dir, link} {
		if d == nil || d.skip {
			continue
		}
		if err := d.prepare(); err != nil {
			return err
		}
		defer d.finish(&err, &res.Note)
		pending = append(pending, d)
		next := filepath.Join(d.work, "new")
		if d == dir {
			err = d.stage(next, files)
		} else {
			err = d.root.Symlink(res.Target, next)
		}
		if err != nil {
			return err
		}
	}
	for _, d := range pending {
		if err := d.swap(); err != nil {
			return err
		}
	}
	if res.Link != "" && !sameDir(res.Dir, res.Link) {
		return fmt.Errorf("%s does not resolve to %s", res.Link, res.Dir)
	}
	// A writer can add a file after preflight without changing the directory
	// inode. Check the tree we actually moved before discarding either backup.
	if dir.saved && !force {
		old := destination{path: filepath.Join(dir.root.Name(), dir.work, "old"), before: dir.before}
		if managed, _ := old.inspectFiles(files); !managed {
			return dir.conflict()
		}
	}
	return nil
}

func (d *destination) prepare() error {
	// Pin writes beneath the checkout even if a project parent changes
	// after preflight. User dotfiles may deliberately live elsewhere.
	base := filepath.Dir(d.parent)
	if d.project {
		project, err := os.OpenRoot(filepath.Dir(base))
		if err != nil {
			return err
		}
		defer project.Close()
		if err := project.MkdirAll(filepath.Base(base), 0o755); err != nil {
			return err
		}
		d.root, err = project.OpenRoot(filepath.Base(base))
		if err != nil {
			return err
		}
	} else {
		if err := os.MkdirAll(base, 0o755); err != nil {
			return err
		}
		var err error
		d.root, err = os.OpenRoot(base)
		if err != nil {
			return err
		}
	}
	skills := filepath.Base(d.parent)
	d.slot = filepath.Join(skills, "prox")
	d.work = ".prox-install-" + rand.Text()
	if err := d.root.MkdirAll(skills, 0o755); err != nil {
		_ = d.root.Close()
		return err
	}
	if err := d.root.Mkdir(d.work, 0o700); err != nil {
		_ = d.root.Close()
		return err
	}
	return nil
}

func (d *destination) stage(next string, files map[string][]byte) error {
	for name, data := range files {
		path := filepath.Join(next, name)
		if err := d.root.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := d.root.WriteFile(path, data, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func (d *destination) swap() error {
	if err := d.moveAside(); err != nil {
		return err
	}
	next := filepath.Join(d.work, "new")
	staged, err := d.root.Lstat(next)
	if err != nil {
		return err
	}
	if err := d.root.Rename(next, d.slot); err != nil {
		return err
	}
	d.installed = staged
	actual, err := os.Lstat(d.path)
	if err != nil || !os.SameFile(actual, staged) {
		return fmt.Errorf("cannot verify installed entry at %s", d.path)
	}
	return nil
}

// moveAside takes the entry seen before out of the skills directory, if there
// was one, and checks that it is still that entry.
func (d *destination) moveAside() error {
	info, err := d.root.Lstat(d.slot)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if d.before == nil {
		if info != nil {
			return fmt.Errorf("%s appeared while prox was changing it", d.path)
		}
		return nil
	}
	if info == nil || !os.SameFile(d.before, info) {
		return fmt.Errorf("%s changed while prox was changing it", d.path)
	}
	if err := d.root.Rename(d.slot, filepath.Join(d.work, "old")); err != nil {
		return err
	}
	d.saved = true
	return nil
}

// finish runs in reverse order. Never clean up a workspace containing the
// only remaining copy of a previous install after a failed restore.
func (d *destination) finish(opErr *error, note *string) {
	defer d.root.Close()
	work := filepath.Join(d.root.Name(), d.work)
	if *opErr != nil {
		if err := d.restore(); err != nil {
			*opErr = errors.Join(*opErr, fmt.Errorf("rollback failed for %s, recover from %s: %w", d.path, work, err))
			return
		}
	}
	if err := d.cleanUp(); err != nil {
		warning := fmt.Errorf("cannot clean up %s: %w", work, err)
		if *opErr != nil {
			*opErr = errors.Join(*opErr, warning)
		} else {
			if *note != "" {
				*note += " "
			}
			*note += warning.Error()
		}
	}
}

// cleanUp deletes the workspace. A program that still has the saved copy open
// can add a file to it after the last look. Deleting only what was seen then
// leaves that file, because its directory isn't empty.
func (d *destination) cleanUp() error {
	if d.checked == nil {
		return d.root.RemoveAll(d.work)
	}
	// A root of its own, so that nothing swapped for a symlink in there leads
	// out of the copy. There is no copy left after a rollback.
	backup := filepath.Join(d.work, "old")
	old, err := d.root.OpenRoot(backup)
	if err == nil {
		defer func() { _ = old.Close() }()
		for _, path := range slices.Backward(d.checked) {
			if err := old.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		err = d.root.Remove(backup)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return d.root.Remove(d.work)
}

func (d *destination) restore() error {
	if d.installed != nil {
		actual, err := d.root.Lstat(d.slot)
		if err == nil && !os.SameFile(actual, d.installed) {
			return fmt.Errorf("destination changed after install")
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := d.root.Rename(d.slot, filepath.Join(d.work, "new")); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if d.saved {
		// Renaming a link replaces a file. Something that appeared here since
		// is not ours to replace.
		if _, err := d.root.Lstat(d.slot); err == nil {
			return fmt.Errorf("something else is at the destination now")
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return d.root.Rename(filepath.Join(d.work, "old"), d.slot)
	}
	return nil
}
