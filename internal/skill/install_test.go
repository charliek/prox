package skill

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/charliek/prox"
	"github.com/stretchr/testify/require"
)

func install(t *testing.T, base string, opts Options, status string) Result {
	t.Helper()
	res, err := Install(base, opts)
	require.NoError(t, err)
	require.Equal(t, status, res.Status)
	require.Equal(t, opts.Link, res.Link != "")
	if opts.Link {
		target, err := os.Readlink(res.Link)
		require.NoError(t, err)
		require.False(t, filepath.IsAbs(target))
		require.Equal(t, res.Target, target)
		require.True(t, sameDir(res.Dir, res.Link))
	}
	for _, name := range res.Files {
		want, err := prox.Skills.ReadFile("skills/prox/" + name)
		require.NoError(t, err)
		got, err := os.ReadFile(filepath.Join(res.Dir, name))
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	noTemps(t, base)
	return res
}

func noTemps(t *testing.T, base string) {
	t.Helper()
	require.NoError(t, filepath.WalkDir(base, func(path string, entry fs.DirEntry, err error) error {
		require.False(t, strings.HasPrefix(filepath.Base(path), ".prox-install-"), path)
		return err
	}))
}

func TestRefresh(t *testing.T) {
	home := t.TempDir()
	opts := Options{Link: true}
	first := install(t, home, opts, "installed")
	require.Equal(t, "../../.agents/skills/prox", first.Target)
	info, err := os.Stat(first.Dir)
	require.NoError(t, err)
	install(t, home, opts, "unchanged")
	after, err := os.Stat(first.Dir)
	require.NoError(t, err)
	require.True(t, os.SameFile(info, after))
	for _, name := range []string{"SKILL.md", "references/api.md", marker} {
		require.NoError(t, os.WriteFile(filepath.Join(first.Dir, name), []byte("managed by prox skill install (old)\n"), 0o644))
		install(t, home, opts, "updated")
		install(t, home, opts, "unchanged")
	}
	require.NoError(t, os.RemoveAll(first.Dir))
	install(t, home, opts, "updated")
	require.NoError(t, os.Remove(first.Link))
	install(t, home, opts, "updated")
}

func TestConflicts(t *testing.T) {
	for _, dot := range []string{".agents", ".claude"} {
		for _, kind := range []string{"file", "directory", "unmarked", "symlink", "dangling", "oversized", "extra", "fifo"} {
			t.Run(dot+"/"+kind, func(t *testing.T) {
				home := t.TempDir()
				path := filepath.Join(home, dot, "skills", "prox")
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				foreign := filepath.Join(home, "mine")
				require.NoError(t, os.WriteFile(foreign, []byte("keep"), 0o600))
				switch kind {
				case "file":
					require.NoError(t, os.WriteFile(path, []byte("custom"), 0o600))
				case "symlink":
					require.NoError(t, os.Symlink(foreign, path))
				case "dangling":
					require.NoError(t, os.Symlink("../../.agents/skills/missing/../prox", path))
				default:
					require.NoError(t, os.Mkdir(path, 0o755))
					if kind != "unmarked" && kind != "directory" {
						require.NoError(t, os.WriteFile(filepath.Join(path, marker), []byte("managed by prox skill install (old)\n"), 0o644))
					}
					file := filepath.Join(path, "SKILL.md")
					switch kind {
					case "fifo":
						require.NoError(t, syscall.Mkfifo(file, 0o600))
					case "unmarked", "oversized":
						require.NoError(t, os.WriteFile(file, []byte("mine"), 0o600))
						if kind == "oversized" {
							require.NoError(t, os.Truncate(file, 5<<20))
						}
					case "extra":
						require.NoError(t, os.WriteFile(filepath.Join(path, "extra"), nil, 0o644))
					}
				}
				_, err := Install(home, Options{Link: true})
				require.ErrorContains(t, err, "--force")
				_, err = os.Lstat(path)
				require.NoError(t, err)
				if dot == ".claude" {
					require.NoDirExists(t, filepath.Join(home, ".agents"))
				}
				install(t, home, Options{Link: true, Force: true}, "updated")
				got, err := os.ReadFile(foreign)
				require.NoError(t, err)
				require.Equal(t, "keep", string(got))
			})
		}
	}
}

func TestDotfilesAndPlugin(t *testing.T) {
	home := t.TempDir()
	dot := filepath.Join(home, "dotfiles", "nested", "claude")
	require.NoError(t, os.MkdirAll(dot, 0o755))
	require.NoError(t, os.Symlink(dot, filepath.Join(home, ".claude")))
	settings := filepath.Join(home, "settings")
	require.NoError(t, os.WriteFile(settings, []byte(`{"enabledPlugins":{"prox@prox":true}}`), 0o600))
	require.NoError(t, os.Symlink(settings, filepath.Join(dot, "settings.json")))
	opts := Options{Link: true}
	res := install(t, home, opts, "installed")
	require.Contains(t, res.Note, "--no-claude")
	require.Empty(t, install(t, home, Options{}, "unchanged").Note)
	require.NoError(t, os.Remove(settings))
	require.NoError(t, syscall.Mkfifo(settings, 0o600))
	require.Empty(t, install(t, home, opts, "unchanged").Note)
	require.NoError(t, os.RemoveAll(res.Dir))
	install(t, home, opts, "updated")
}

func TestOverlap(t *testing.T) {
	for _, suffix := range []string{"", "prox", "prox/nested"} {
		for _, reverse := range []bool{false, true} {
			home := t.TempDir()
			a, b := filepath.Join(home, ".agents"), filepath.Join(home, ".claude")
			if reverse {
				a, b = b, a
			}
			target := filepath.Join(a, "skills", suffix)
			require.NoError(t, os.MkdirAll(target, 0o755))
			require.NoError(t, os.Mkdir(b, 0o755))
			require.NoError(t, os.Symlink(target, filepath.Join(b, "skills")))
			_, err := Install(home, Options{Link: true, Force: true})
			require.ErrorContains(t, err, "overlap")
			require.DirExists(t, target)
			noTemps(t, home)
		}
	}
}

func TestParents(t *testing.T) {
	for _, part := range []string{".agents", ".agents/skills", ".claude", ".claude/skills"} {
		base, outside := t.TempDir(), t.TempDir()
		parent := filepath.Join(base, part)
		require.NoError(t, os.MkdirAll(filepath.Dir(parent), 0o755))
		require.NoError(t, os.Symlink(outside, parent))
		_, err := Install(base, Options{Project: true, Link: true, Force: true})
		require.ErrorContains(t, err, "symlink")
		entries, err := os.ReadDir(outside)
		require.NoError(t, err)
		require.Empty(t, entries)
		require.NoError(t, os.Remove(parent))
		require.NoError(t, os.WriteFile(parent, nil, 0o600))
		_, err = Install(base, Options{Link: true, Force: true})
		require.ErrorContains(t, err, "not a directory")
	}
}

func TestRollback(t *testing.T) {
	for _, existing := range []bool{false, true} {
		home := t.TempDir()
		for _, dot := range []string{".agents", ".claude"} {
			if existing {
				parent := filepath.Join(home, dot, "skills")
				require.NoError(t, os.MkdirAll(parent, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(parent, "prox"), []byte(dot), 0o600))
			}
		}
		dir, err := inspectDestination(home, ".agents", false)
		require.NoError(t, err)
		link, err := inspectDestination(home, ".claude", false)
		require.NoError(t, err)
		// Fail verification after both real renames have succeeded.
		res := Result{Dir: dir.path, Link: link.path, Target: "wrong"}
		err = commit(dir, link, map[string][]byte{"SKILL.md": []byte("new")}, &res, true)
		require.ErrorContains(t, err, "does not resolve")
		for _, dot := range []string{".agents", ".claude"} {
			got, err := os.ReadFile(filepath.Join(home, dot, "skills", "prox"))
			if existing {
				require.NoError(t, err)
				require.Equal(t, dot, string(got))
			} else {
				require.ErrorIs(t, err, os.ErrNotExist)
			}
		}
		noTemps(t, home)
	}
}

func TestRollbackPreservesBackupOnConflict(t *testing.T) {
	base := t.TempDir()
	res := install(t, base, Options{Project: true}, "installed")
	d, err := inspectDestination(base, ".agents", true)
	require.NoError(t, err)
	require.NoError(t, d.prepare())
	require.NoError(t, d.stage(filepath.Join(d.work, "new"), map[string][]byte{"SKILL.md": []byte("new")}))
	require.NoError(t, d.swap())

	// Another writer replaced our entry. Restoring over it would lose data.
	require.NoError(t, os.Rename(d.path, filepath.Join(base, "moved")))
	require.NoError(t, os.WriteFile(d.path, []byte("other"), 0o600))
	err = os.ErrInvalid
	d.finish(&err, &res.Note)
	require.ErrorIs(t, err, os.ErrInvalid)
	require.ErrorContains(t, err, "rollback failed")
	backup := filepath.Join(base, ".agents", d.work)
	require.ErrorContains(t, err, backup)
	require.FileExists(t, filepath.Join(backup, "old", marker))
	got, readErr := os.ReadFile(d.path)
	require.NoError(t, readErr)
	require.Equal(t, "other", string(got))
}

func TestRefreshRechecksSavedTree(t *testing.T) {
	base := t.TempDir()
	res := install(t, base, Options{}, "installed")
	dir, err := inspectDestination(base, ".agents", false)
	require.NoError(t, err)
	link, err := inspectDestination(base, ".claude", false)
	require.NoError(t, err)
	res.Link, res.Target = link.path, "../../.agents/skills/prox"
	files := map[string][]byte{marker: []byte("managed by prox skill install (next)\n")}
	for _, name := range res.Files {
		files[name], err = prox.Skills.ReadFile("skills/prox/" + name)
		require.NoError(t, err)
	}
	managed, current := dir.inspectFiles(files)
	require.True(t, managed)
	require.False(t, current)

	// A file added after preflight leaves the directory inode unchanged.
	custom := filepath.Join(res.Dir, "custom")
	require.NoError(t, os.WriteFile(custom, []byte("mine"), 0o600))
	err = commit(dir, link, files, &res, false)
	require.ErrorContains(t, err, "--force")
	got, err := os.ReadFile(custom)
	require.NoError(t, err)
	require.Equal(t, "mine", string(got))
	_, err = os.Lstat(res.Link)
	require.ErrorIs(t, err, os.ErrNotExist)
	noTemps(t, base)
}
