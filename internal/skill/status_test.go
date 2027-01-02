package skill

import (
	"crypto/sha256"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

const oldMarker = "managed by prox skill install (0.5.1)\n"

func status(t *testing.T, base string, project bool) (Report, Entry) {
	t.Helper()
	r, err := Status(base, project)
	require.NoError(t, err)
	require.Len(t, r.Skills, 1)
	return r, r.Skills[0]
}

// The vector in the shared convention, so every CLI computes the same one.
func TestFingerprintVector(t *testing.T) {
	const want = "fbd45a481ea0fd73ae4a10f6ad7ecec299c21f96c1cd2a0f27bdb5cf9bfaa297"
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "references"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("hello\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "references", "a.md"), []byte("world\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, marker), []byte(oldMarker), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "references", ".DS_Store"), nil, 0o644))
	got, _, err := readTree(dir)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.Equal(t, want, fingerprint(map[string][sha256.Size]byte{
		"references/a.md": sha256.Sum256([]byte("world\n")), "SKILL.md": sha256.Sum256([]byte("hello\n")),
	}))
	require.NoError(t, os.Symlink("SKILL.md", filepath.Join(dir, "link")))
	got, _, err = readTree(dir)
	require.NoError(t, err)
	require.Empty(t, got)
}

func TestStatus(t *testing.T) {
	home := t.TempDir()
	r, e := status(t, home, false)
	require.Equal(t, stateMissing, e.State)
	require.Nil(t, e.Copy)
	require.Equal(t, []string{"prox", "skill", "install"}, r.Update)
	require.NoDirExists(t, filepath.Join(home, ".agents"))

	res := install(t, home, Options{Link: true}, "installed")
	r, e = status(t, home, false)
	require.Equal(t, stateManaged, e.State)
	require.Equal(t, res.Dir, e.Dir)
	require.Equal(t, res.Link, e.Link)
	require.Equal(t, res.Version, e.Version)
	require.False(t, *e.Edited)
	require.False(t, e.Outdated)
	require.Equal(t, []string{"prox", "skill", "install"}, r.Update)

	mark := filepath.Join(res.Dir, marker)
	current, err := os.ReadFile(mark)
	require.NoError(t, err)
	require.True(t, ownMarker(current))
	skillFile := filepath.Join(res.Dir, "SKILL.md")
	original, err := os.ReadFile(skillFile)
	require.NoError(t, err)

	// Edited, added and missing files, one at a time.
	require.NoError(t, os.WriteFile(skillFile, []byte("mine"), 0o644))
	_, e = status(t, home, false)
	require.True(t, *e.Edited)
	require.False(t, e.Outdated)
	require.NoError(t, os.Remove(skillFile))
	_, e = status(t, home, false)
	require.True(t, *e.Edited)
	require.NoError(t, os.WriteFile(skillFile, original, 0o644))
	extra := filepath.Join(res.Dir, "mine")
	require.NoError(t, os.WriteFile(extra, nil, 0o644))
	_, e = status(t, home, false)
	require.True(t, *e.Edited)
	require.NoError(t, os.Remove(extra))

	// An earlier version's files, as that version wrote them.
	require.NoError(t, os.WriteFile(skillFile, []byte("earlier"), 0o644))
	sum, _, err := readTree(res.Dir)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(mark, []byte(oldMarker+fingerprintLine(sum)), 0o644))
	_, e = status(t, home, false)
	require.Equal(t, "0.5.1", e.Version)
	require.False(t, *e.Edited)
	require.True(t, e.Outdated)

	// Markers from before the fingerprint.
	require.NoError(t, os.WriteFile(mark, []byte(oldMarker), 0o644))
	_, e = status(t, home, false)
	require.Nil(t, e.Edited)
	require.True(t, e.Outdated)
	out, err := json.Marshal(e)
	require.NoError(t, err)
	require.Contains(t, string(out), `"edited":null`)
	require.NoError(t, os.WriteFile(skillFile, original, 0o644))
	_, e = status(t, home, false)
	require.False(t, *e.Edited)
	require.False(t, e.Outdated)

	require.NoError(t, os.Remove(res.Link))
	r, e = status(t, home, false)
	require.Empty(t, e.Link)
	require.Equal(t, []string{"prox", "skill", "install", "--no-claude"}, r.Update)

	require.NoError(t, os.Remove(mark))
	_, e = status(t, home, false)
	require.Equal(t, stateUnmanaged, e.State)
	out, err = json.Marshal(e)
	require.NoError(t, err)
	require.NotContains(t, string(out), "edited")
}

func TestStatusProject(t *testing.T) {
	base := t.TempDir()
	install(t, base, Options{Project: true}, "installed")
	r, _ := status(t, base, true)
	require.Equal(t, "project", r.Scope)
	require.Equal(t, []string{"prox", "skill", "install", "--project"}, r.Update)
	require.Equal(t, []string{"prox", "skill", "uninstall", "--project"}, r.Remove)
	install(t, base, Options{Project: true, Link: true}, "updated")
	r, _ = status(t, base, true)
	require.Equal(t, []string{"prox", "skill", "install", "--project", "--claude"}, r.Update)
}

func TestUninstall(t *testing.T) {
	remove := func(t *testing.T, home string, force bool, want string) Removed {
		t.Helper()
		res, err := Uninstall(home, false, force)
		require.NoError(t, err)
		require.Empty(t, res.Note)
		require.Equal(t, want, res.Skills[0].Status)
		_, err = os.Lstat(res.Skills[0].Dir)
		require.ErrorIs(t, err, os.ErrNotExist)
		noTemps(t, home)
		return res.Skills[0]
	}
	home := t.TempDir()
	remove(t, home, false, "absent")
	require.NoDirExists(t, filepath.Join(home, ".agents"))

	res := install(t, home, Options{Link: true}, "installed")
	require.Equal(t, res.Link, remove(t, home, false, "removed").Link)
	_, err := os.Lstat(res.Link)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.DirExists(t, filepath.Dir(res.Dir))
	remove(t, home, false, "absent")

	// A link to where the copy was is still prox's.
	install(t, home, Options{Link: true}, "installed")
	require.NoError(t, os.RemoveAll(res.Dir))
	require.Equal(t, res.Link, remove(t, home, false, "removed").Link)

	// A link that leads elsewhere isn't.
	install(t, home, Options{}, "installed")
	require.NoError(t, os.Symlink(home, res.Link))
	require.Empty(t, remove(t, home, false, "removed").Link)
	target, err := os.Readlink(res.Link)
	require.NoError(t, err)
	require.Equal(t, home, target)
	require.NoError(t, os.Remove(res.Link))

	for name, change := range map[string]func(){
		"edited": func() { require.NoError(t, os.WriteFile(filepath.Join(res.Dir, "SKILL.md"), []byte("mine"), 0o644)) },
		"added":  func() { require.NoError(t, os.WriteFile(filepath.Join(res.Dir, "mine"), nil, 0o644)) },
		"maybe older": func() {
			require.NoError(t, os.WriteFile(filepath.Join(res.Dir, marker), []byte(oldMarker), 0o644))
			require.NoError(t, os.Remove(filepath.Join(res.Dir, "references", "api.md")))
		},
	} {
		t.Run(name, func(t *testing.T) {
			install(t, home, Options{Link: true}, "installed")
			change()
			_, err := Uninstall(home, false, false)
			require.ErrorContains(t, err, "--force")
			require.True(t, sameDir(res.Dir, res.Link))
			noTemps(t, home)
			remove(t, home, true, "removed")
		})
	}

	// With --force, a file that can't be read is no reason to keep the copy.
	install(t, home, Options{}, "installed")
	require.NoError(t, os.WriteFile(filepath.Join(res.Dir, "locked"), nil, 0))
	_, err = Uninstall(home, false, false)
	require.Error(t, err)
	remove(t, home, true, "removed")

	require.NoError(t, os.MkdirAll(res.Dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(res.Dir, "SKILL.md"), []byte("theirs"), 0o644))
	for _, force := range []bool{false, true} {
		_, err := Uninstall(home, false, force)
		require.ErrorContains(t, err, "not written by prox")
		require.FileExists(t, filepath.Join(res.Dir, "SKILL.md"))
	}
	noTemps(t, home)
}

// One folder of skills for every agent: the Claude path is the copy itself.
func TestUninstallSharedFolder(t *testing.T) {
	home := t.TempDir()
	res := install(t, home, Options{}, "installed")
	require.NoError(t, os.Mkdir(filepath.Join(home, ".claude"), 0o755))
	require.NoError(t, os.Symlink(filepath.Dir(res.Dir), filepath.Join(home, ".claude", "skills")))
	r, e := status(t, home, false)
	require.Empty(t, e.Link)
	require.Contains(t, r.Update, "--no-claude")
	_, err := Uninstall(home, false, false)
	require.NoError(t, err)
	require.NoDirExists(t, res.Dir)
	require.DirExists(t, filepath.Dir(res.Dir))
}

// Without the link, install never looks at .claude. Neither may these fail on it.
func TestUnusableClaudeLayout(t *testing.T) {
	base, outside := t.TempDir(), t.TempDir()
	theirs := filepath.Join(outside, "skills", "prox")
	require.NoError(t, os.MkdirAll(filepath.Dir(theirs), 0o755))
	require.NoError(t, os.Symlink(filepath.Join(base, ".agents", "skills", "prox"), theirs))
	require.NoError(t, os.Symlink(outside, filepath.Join(base, ".claude")))
	res := install(t, base, Options{Project: true}, "installed")
	_, e := status(t, base, true)
	require.Equal(t, stateManaged, e.State)
	require.Empty(t, e.Link)
	_, err := Uninstall(base, true, false)
	require.NoError(t, err)
	require.NoDirExists(t, res.Dir)
	_, err = os.Lstat(theirs)
	require.NoError(t, err, "removed a link outside the project")
}

func TestUninstallRollback(t *testing.T) {
	home := t.TempDir()
	res := install(t, home, Options{Link: true}, "installed")
	dir, link, err := destinations(home, false)
	require.NoError(t, err)
	for _, d := range []*destination{dir, link} {
		require.NoError(t, d.prepare())
		require.NoError(t, d.moveAside())
	}
	failed := os.ErrInvalid
	var note string
	link.finish(&failed, &note)
	dir.finish(&failed, &note)
	require.ErrorIs(t, failed, os.ErrInvalid)
	require.Empty(t, note)
	require.True(t, sameDir(res.Dir, res.Link))
	noTemps(t, home)
	install(t, home, Options{Link: true}, "unchanged")
}

// A program with the folder open can add a file after the last look at it.
func TestUninstallKeepsWhatCameLate(t *testing.T) {
	for _, late := range []bool{false, true} {
		home := t.TempDir()
		res := install(t, home, Options{}, "installed")
		// Neither counts as an edit, so both go with the copy.
		require.NoError(t, os.WriteFile(filepath.Join(res.Dir, "references", ".DS_Store"), nil, 0o644))
		require.NoError(t, os.Mkdir(filepath.Join(res.Dir, "empty"), 0o755))
		dir, _, err := destinations(home, false)
		require.NoError(t, err)
		require.NoError(t, dir.prepare())
		require.NoError(t, dir.moveAside())
		work := filepath.Join(dir.root.Name(), dir.work)
		old := destination{path: filepath.Join(work, "old"), before: dir.before}
		dir.checked, err = old.removable(false)
		require.NoError(t, err)
		notes := filepath.Join(old.path, "references", "notes")
		outside := filepath.Join(home, ".agents", "references")
		if late {
			require.NoError(t, os.WriteFile(notes, []byte("keep"), 0o644))
			// Nor does a link that came late lead out of the copy.
			require.NoError(t, os.Mkdir(outside, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(outside, ".DS_Store"), nil, 0o644))
			require.NoError(t, os.Remove(filepath.Join(old.path, "empty")))
			require.NoError(t, os.Symlink(outside, filepath.Join(old.path, "empty")))
			dir.checked = append(dir.checked, "empty/.DS_Store")
		}
		var note string
		dir.finish(&err, &note)
		require.NoError(t, err)
		if late {
			require.Contains(t, note, work)
			require.FileExists(t, notes)
			require.FileExists(t, filepath.Join(outside, ".DS_Store"))
		} else {
			require.Empty(t, note)
			noTemps(t, home)
		}
	}
}
