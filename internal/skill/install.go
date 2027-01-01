// Package skill installs the bundled prox skill without contacting a daemon.
package skill

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/charliek/prox"
	"github.com/charliek/prox/internal/version"
)

const marker = ".prox-managed"

const (
	markerPrefix = "managed by prox skill install ("
	markerSuffix = ")\n"
)

type Options struct {
	Project, Link, Force bool
}

type Result struct {
	Skill   string   `json:"skill"`
	Version string   `json:"version"`
	Scope   string   `json:"scope"`
	Status  string   `json:"status"`
	Dir     string   `json:"dir"`
	Link    string   `json:"link,omitempty"`
	Target  string   `json:"target,omitempty"`
	Files   []string `json:"files"`
	Note    string   `json:"note,omitempty"`
}

// Install checks both destinations before creating even their parent directories.
func Install(base string, opts Options) (Result, error) {
	res := Result{Skill: "prox", Version: version.Version, Scope: "user", Status: "unchanged"}
	if opts.Project {
		res.Scope = "project"
	}
	if !filepath.IsAbs(base) {
		return res, fmt.Errorf("%s installation requires an absolute base directory", res.Scope)
	}
	files, names, err := bundled()
	if err != nil {
		return res, err
	}
	res.Files = names

	dir, err := inspectDestination(base, ".agents", opts.Project)
	if err != nil {
		return res, err
	}
	res.Dir = dir.path
	var link *destination
	if opts.Link {
		link, err = inspectDestination(base, ".claude", opts.Project)
		if err != nil {
			return res, err
		}
		if overlap(dir, link) || overlap(link, dir) {
			return res, fmt.Errorf("%s and %s overlap, try --no-claude", dir.path, link.path)
		}
		res.Link = link.path
		res.Target, err = filepath.Rel(link.parent, dir.physical())
		if err != nil {
			return res, err
		}
	}

	managed, current := dir.inspectFiles(files)
	if dir.before != nil && !managed && !opts.Force {
		return res, dir.conflict()
	}
	if link != nil && link.before != nil {
		target, err := os.Readlink(link.path)
		valid := err == nil && ((managed && sameDir(link.path, dir.path)) ||
			(dir.before == nil && link.pointsTo(target, dir)))
		if !valid && !opts.Force {
			return res, link.conflict()
		}
		link.skip = valid && target == res.Target
	}
	if link != nil && !opts.Project && pluginEnabled(base) {
		res.Note = "Claude Code also enables the prox plugin. To avoid duplicate /prox and /prox:prox entries, remove the prox skill symlink and use --no-claude on future installs, or uninstall the plugin."
	}
	dir.skip = current
	if current && (link == nil || link.skip) {
		return res, nil
	}
	res.Status = "updated"
	if dir.before == nil && (link == nil || link.before == nil) {
		res.Status = "installed"
	}
	err = commit(dir, link, files, &res, opts.Force)
	return res, err
}

// bundled returns what an install writes, the marker included, and the names
// of the skill's own files.
func bundled() (files map[string][]byte, names []string, err error) {
	const root = "skills/prox"
	files = make(map[string][]byte)
	sums := make(map[string][sha256.Size]byte)
	err = fs.WalkDir(prox.Skills, root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		name := strings.TrimPrefix(path, root+"/")
		names = append(names, name)
		files[name], err = prox.Skills.ReadFile(path)
		sums[name] = sha256.Sum256(files[name])
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	files[marker] = []byte(markerPrefix + version.Version + markerSuffix + fingerprintLine(fingerprint(sums)))
	return files, names, nil
}

// Resolve only the parents. Following an existing leaf here would mistake
// the intended Claude symlink for two destinations occupying the same slot.
func inspectDestination(base, dot string, project bool) (*destination, error) {
	d := &destination{path: filepath.Join(base, dot, "skills", "prox"), project: project}
	parent, err := filepath.EvalSymlinks(base)
	if err != nil {
		return nil, err
	}
	for _, part := range []string{dot, "skills"} {
		parent = filepath.Join(parent, part)
		info, err := os.Lstat(parent)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			if project {
				return nil, fmt.Errorf("refusing symlinked project parent %s", parent)
			}
			parent, err = filepath.EvalSymlinks(parent)
			if err != nil {
				return nil, err
			}
			info, err = os.Stat(parent)
			if err != nil {
				return nil, err
			}
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("%s is not a directory", parent)
		}
	}
	d.parent = parent
	d.before, err = os.Lstat(d.path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return d, nil
}

func sameDir(a, b string) bool {
	x, err := os.Stat(a)
	if err != nil || !x.IsDir() {
		return false
	}
	y, err := os.Stat(b)
	return err == nil && os.SameFile(x, y)
}

func overlap(a, b *destination) bool {
	if a.parent == b.parent || sameDir(a.parent, b.parent) {
		return true
	}
	for p := b.parent; ; p = filepath.Dir(p) {
		if p == a.physical() || (a.before != nil && a.before.IsDir() && sameDir(a.path, p)) {
			return true
		}
		if filepath.Dir(p) == p {
			return false
		}
	}
}

// For a dangling link, only accept a direct path to the missing slot.
// Cleaning missing/../prox could otherwise misclassify a foreign link.
func (d *destination) pointsTo(target string, dir *destination) bool {
	if filepath.Clean(target) != target {
		return false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(d.parent, target)
	}
	return target == dir.physical() || target == dir.path
}

func (d *destination) conflict() error {
	return fmt.Errorf("%s is unmanaged or contains unexpected files, use --force to replace it", d.path)
}

// Only marked trees containing expected regular files and directories are
// ours. Missing or changed files (including a stale version) need a refresh.
func (d *destination) inspectFiles(files map[string][]byte) (managed, current bool) {
	if d.before == nil || !d.before.IsDir() {
		return false, false
	}
	dirs := make(map[string]bool)
	for name := range files {
		for parent := filepath.Dir(name); parent != "."; parent = filepath.Dir(parent) {
			dirs[parent] = true
		}
	}
	matched := 0
	err := filepath.WalkDir(d.path, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || path == d.path {
			return err
		}
		name := strings.TrimPrefix(path, d.path+string(os.PathSeparator))
		if entry.IsDir() && dirs[name] {
			return nil
		}
		want, ok := files[name]
		if !ok || !entry.Type().IsRegular() {
			return d.conflict()
		}
		got, err := readRegular(path, 4<<20, syscall.O_NOFOLLOW)
		if err != nil {
			return err
		}
		if name == marker {
			managed = ownMarker(got)
		}
		if bytes.Equal(got, want) {
			matched++
		}
		return nil
	})
	return managed && err == nil, err == nil && matched == len(files)
}

func ownMarker(data []byte) bool {
	return bytes.HasPrefix(data, []byte(markerPrefix)) && bytes.HasSuffix(data, []byte(markerSuffix))
}

func readRegular(path string, limit int64, flags int) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|flags, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, fmt.Errorf("expected a regular file up to %d bytes", limit)
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("file grew beyond %d bytes", limit)
	}
	return data, err
}

func pluginEnabled(home string) bool {
	data, err := readRegular(filepath.Join(home, ".claude", "settings.json"), 1<<20, 0)
	if err != nil {
		return false
	}
	var settings struct {
		EnabledPlugins map[string]bool `json:"enabledPlugins"`
	}
	if json.Unmarshal(data, &settings) != nil {
		return false
	}
	for id, enabled := range settings.EnabledPlugins {
		name, _, _ := strings.Cut(id, "@")
		if enabled && name == "prox" {
			return true
		}
	}
	return false
}
