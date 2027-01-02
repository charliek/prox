package skill

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/charliek/prox/internal/version"
)

// What is at the skill's place. These names are part of the JSON output.
const (
	stateManaged   = "managed"   // a directory with prox's marker
	stateMissing   = "missing"   // nothing
	stateUnmanaged = "unmanaged" // something prox didn't write
)

// Report is the result of Status.
type Report struct {
	CLI     string   `json:"cli"`
	Version string   `json:"version"`
	Scope   string   `json:"scope"`
	Skills  []Entry  `json:"skills"`
	Update  []string `json:"update"`
	Remove  []string `json:"remove"`
}

// Entry is one skill in a Report. Copy is set when prox manages it.
type Entry struct {
	Skill string `json:"skill"`
	State string `json:"state"`
	Dir   string `json:"dir"`
	Link  string `json:"link,omitempty"`
	*Copy
}

// Copy compares a managed copy with its marker and with this binary.
type Copy struct {
	Version string `json:"installed_version"`
	// Edited is nil, and null in JSON, when nothing shows what was written.
	Edited *bool `json:"edited"`
	// Outdated says that this binary ships other files than it last wrote.
	Outdated bool `json:"outdated"`
}

// Removal is the result of Uninstall.
type Removal struct {
	CLI     string    `json:"cli"`
	Version string    `json:"version"`
	Scope   string    `json:"scope"`
	Skills  []Removed `json:"skills"`
	Note    string    `json:"note,omitempty"`
}

// Removed is one skill in a Removal.
type Removed struct {
	Skill  string `json:"skill"`
	Status string `json:"status"`
	Dir    string `json:"dir"`
	Link   string `json:"link,omitempty"`
}

// Status reads what is installed and changes nothing.
func Status(base string, project bool) (Report, error) {
	dir, link, err := destinations(base, project)
	if err != nil {
		return Report{}, err
	}
	entry := Entry{Skill: "prox", Dir: dir.path}
	entry.State, entry.Copy, err = dir.inspectCopy()
	if err != nil {
		return Report{}, err
	}
	if link.leadsTo(dir) && dir.before != nil {
		entry.Link = link.path
	}
	r := Report{
		CLI: "prox", Version: version.Version, Scope: scopeName(project), Skills: []Entry{entry},
		Update: []string{"prox", "skill", "install"},
		Remove: []string{"prox", "skill", "uninstall"},
	}
	if project {
		r.Update = append(r.Update, "--project")
		r.Remove = append(r.Remove, "--project")
	}
	// Installing again should leave the link as it is, made or not.
	switch linked := entry.Link != ""; {
	case project && linked:
		r.Update = append(r.Update, "--claude")
	case !project && !linked && entry.State != stateMissing:
		r.Update = append(r.Update, "--no-claude")
	}
	return r, nil
}

// Uninstall removes prox's copy and the Claude link to it. It looks at both
// before it changes either, and never removes what prox didn't write.
func Uninstall(base string, project, force bool) (res Removal, err error) {
	dir, link, err := destinations(base, project)
	if err != nil {
		return res, err
	}
	gone := Removed{Skill: "prox", Status: "absent", Dir: dir.path}
	res = Removal{CLI: "prox", Version: version.Version, Scope: scopeName(project)}
	var pending []*destination
	if dir.before != nil {
		if _, err := dir.removable(force); err != nil {
			return res, err
		}
		pending = append(pending, dir)
	}
	if link.leadsTo(dir) {
		gone.Link = link.path
		pending = append(pending, link)
	}
	if len(pending) > 0 {
		gone.Status = "removed"
	}
	res.Skills = []Removed{gone}

	for _, d := range pending {
		if err := d.prepare(); err != nil {
			return res, err
		}
		defer d.finish(&err, &res.Note)
	}
	for _, d := range pending {
		if err := d.moveAside(); err != nil {
			return res, err
		}
	}
	// An edit can land between the first look and the move.
	if dir.saved {
		old := destination{path: filepath.Join(dir.root.Name(), dir.work, "old"), before: dir.before}
		if dir.checked, err = old.removable(force); err != nil {
			return res, fmt.Errorf("%s changed while prox was removing it", dir.path)
		}
	}
	return res, nil
}

func (e Entry) String() string {
	switch e.State {
	case stateMissing:
		return fmt.Sprintf("prox skill is not installed at %s", e.Dir)
	case stateUnmanaged:
		return fmt.Sprintf("%s was not written by prox", e.Dir)
	}
	text := fmt.Sprintf("prox skill %s at %s", e.Version, e.Dir)
	if e.Outdated {
		text += ", outdated"
	}
	if e.Edited == nil {
		text += ", possibly edited"
	} else if *e.Edited {
		text += ", edited"
	}
	if e.Link != "" {
		text += fmt.Sprintf("\nlinked at %s", e.Link)
	}
	return text
}

func (r Removed) String() string {
	if r.Status == "absent" {
		return fmt.Sprintf("prox skill is not installed at %s", r.Dir)
	}
	text := "removed " + r.Dir
	if r.Link != "" {
		text += "\nremoved " + r.Link
	}
	return text
}

func scopeName(project bool) string {
	if project {
		return "project"
	}
	return "user"
}

func destinations(base string, project bool) (dir, link *destination, err error) {
	if !filepath.IsAbs(base) {
		return nil, nil, fmt.Errorf("%s scope requires an absolute base directory", scopeName(project))
	}
	if dir, err = inspectDestination(base, ".agents", project); err != nil {
		return nil, nil, err
	}
	// An install without the link never looks at .claude, so a layout there
	// that prox can't use must not stand in the way of its own copy.
	if link, err = inspectDestination(base, ".claude", project); err != nil {
		link = &destination{}
	}
	return dir, link, nil
}

// leadsTo reports whether d is a link to dir, or to where dir would be.
func (d *destination) leadsTo(dir *destination) bool {
	if d.before == nil || d.before.Mode()&os.ModeSymlink == 0 {
		return false
	}
	target, err := os.Readlink(d.path)
	return err == nil && ((dir.before != nil && sameDir(d.path, dir.path)) ||
		(dir.before == nil && d.pointsTo(target, dir)))
}

// removable returns an error unless the copy at d may be removed. Without
// force it returns what is in the copy, so that nothing more than that goes.
// With force the marker alone decides and everything goes, files that can't be
// read too.
func (d *destination) removable(force bool) ([]string, error) {
	mark, err := d.readMarker()
	if err != nil {
		return nil, err
	}
	if mark == nil {
		return nil, fmt.Errorf("%s was not written by prox, so it stays", d.path)
	}
	if force {
		return nil, nil
	}
	now, paths, err := readTree(d.path)
	if err != nil {
		return nil, err
	}
	found, err := compareCopy(mark, now)
	switch {
	case err != nil:
		return nil, err
	case found.Edited == nil:
		return nil, fmt.Errorf("%s may have been edited since prox wrote it, use --force to remove it", d.path)
	case *found.Edited:
		return nil, fmt.Errorf("%s was edited since prox wrote it, use --force to remove it", d.path)
	}
	return paths, nil
}

// inspectCopy says what is at d, and how it compares with its marker and
// with what this binary would write.
func (d *destination) inspectCopy() (string, *Copy, error) {
	if d.before == nil {
		return stateMissing, nil, nil
	}
	mark, err := d.readMarker()
	if err != nil {
		return "", nil, err
	}
	if mark == nil {
		return stateUnmanaged, nil, nil
	}
	now, _, err := readTree(d.path)
	if err != nil {
		return "", nil, err
	}
	found, err := compareCopy(mark, now)
	if err != nil {
		return "", nil, err
	}
	return stateManaged, found, nil
}

// readMarker returns the marker of the copy at d, or nil when prox didn't
// write what is there.
func (d *destination) readMarker() ([]byte, error) {
	if !d.before.IsDir() {
		return nil, nil
	}
	mark, err := readRegular(filepath.Join(d.path, marker), 4<<20, syscall.O_NOFOLLOW)
	if errors.Is(err, fs.ErrPermission) {
		return nil, err
	}
	if err != nil || !ownMarker(mark) {
		return nil, nil
	}
	return mark, nil
}

// compareCopy compares a copy, which has the fingerprint now, with its marker
// and with what this binary would write.
func compareCopy(mark []byte, now string) (*Copy, error) {
	files, _, err := bundled()
	if err != nil {
		return nil, err
	}
	ours := markedFingerprint(files[marker])
	wrote := markedFingerprint(mark)
	head, _, _ := strings.Cut(string(mark), "\n")
	found := &Copy{Version: strings.TrimSuffix(strings.TrimPrefix(head, markerPrefix), ")")}
	switch {
	case wrote != "":
		edited := now != wrote
		found.Edited, found.Outdated = &edited, wrote != ours
	case now == ours:
		found.Edited = new(bool)
	default:
		found.Outdated = true
	}
	return found, nil
}

// The marker's last line fingerprints the files written beside it. It ends
// like the first line does, because earlier versions check how a marker ends.
var fingerprintRE = regexp.MustCompile(`(?m)^files sha256 \(([0-9a-f]{64})\)$`)

func fingerprintLine(sum string) string { return "files sha256 (" + sum + ")\n" }

func markedFingerprint(mark []byte) string {
	if m := fingerprintRE.FindSubmatch(mark); m != nil {
		return string(m[1])
	}
	return ""
}

// fingerprint is the SHA-256 of what sha256sum prints for the files, in the
// order of their paths. Other CLIs and skills managers compute the same one.
func fingerprint(sums map[string][sha256.Size]byte) string {
	var lines bytes.Buffer
	for _, name := range slices.Sorted(maps.Keys(sums)) {
		fmt.Fprintf(&lines, "%x  %s\n", sums[name], name)
	}
	return fmt.Sprintf("%x", sha256.Sum256(lines.Bytes()))
}

// readTree returns the fingerprint of the files under root, or "" when
// something there is not a plain file that prox could have written. paths is
// everything it found, relative to root and with root itself as ".", each
// directory before what it holds.
func readTree(root string) (sum string, paths []string, err error) {
	sums := make(map[string][sha256.Size]byte)
	foreign := errors.New("not a plain file")
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		paths = append(paths, name)
		if entry.IsDir() || name == marker || (entry.Name() == ".DS_Store" && entry.Type().IsRegular()) {
			return nil
		}
		data, err := readRegular(path, 4<<20, syscall.O_NOFOLLOW)
		if errors.Is(err, fs.ErrPermission) {
			return err
		}
		if err != nil {
			return foreign
		}
		sums[filepath.ToSlash(name)] = sha256.Sum256(data)
		return nil
	})
	if errors.Is(err, foreign) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	return fingerprint(sums), paths, nil
}
