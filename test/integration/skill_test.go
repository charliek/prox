package integration

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSkillCLI(t *testing.T) {
	startTest(t, defaultTestBudget)
	binary := buildBinary(t)
	home, project := t.TempDir(), t.TempDir()
	run := func(code int, args ...string) (string, string) {
		t.Helper()
		ctx, cancel := cliContext(t)
		defer cancel()
		cmd := boundedCommand(ctx, project, binary, append([]string{"skill"}, args...)...)
		cmd.Env = append(cmd.Environ(), "HOME="+home)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		if code == 0 {
			require.NoError(t, err, stderr.String())
		} else {
			var exit *exec.ExitError
			require.ErrorAs(t, err, &exit)
			require.Equal(t, code, exit.ExitCode(), stderr.String())
		}
		return stdout.String(), stderr.String()
	}
	object := func(code int, args ...string) map[string]any {
		t.Helper()
		out, stderr := run(code, append(args, "--json")...)
		require.Empty(t, stderr)
		require.NotContains(t, out, "secret")
		var result map[string]any
		require.NoError(t, json.Unmarshal([]byte(out), &result), out)
		return result
	}
	help, _ := run(0)
	require.Contains(t, help, "install")
	for _, args := range [][]string{{"secret"}, {"install", "secret"}, {"install", "--secret"}, {"install", "--project=secret"}, {"install", "--claude", "--no-claude"}, {"status", "secret"}, {"status", "--force"}, {"uninstall", "secret"}} {
		out, stderr := run(2, args...)
		require.NotContains(t, out+stderr, "secret")
		failure := object(2, args...)
		require.Equal(t, "usage", failure["error"].(map[string]any)["kind"])
	}
	for _, args := range [][]string{{"--bad", "--json=true"}, {"install", "--bad", "--json=1"}} {
		out, stderr := run(2, args...)
		require.Empty(t, stderr)
		require.True(t, json.Valid([]byte(out)))
		require.Contains(t, out, `"kind":"usage"`)
	}
	for _, args := range [][]string{{"install", "--bad", "--", "--json"}, {"install", "--json", "--bad", "--json=false"}} {
		out, stderr := run(2, args...)
		require.Empty(t, out)
		require.Contains(t, stderr, "invalid flags")
	}
	require.NoDirExists(t, filepath.Join(home, ".agents"))
	first := object(0, "install", "--no-claude")
	require.Equal(t, "installed", first["status"])
	require.Equal(t, "prox", first["skill"])
	require.NotEmpty(t, first["version"])
	require.Equal(t, "user", first["scope"])
	require.Equal(t, filepath.Join(home, ".agents", "skills", "prox"), first["dir"])
	require.Equal(t, []any{"SKILL.md", "references/api.md", "references/configuration.md"}, first["files"])
	require.NotContains(t, first, "link")
	require.NotContains(t, first, "target")
	require.NoDirExists(t, filepath.Join(home, ".claude"))
	withLink := object(0, "install")
	require.Equal(t, "updated", withLink["status"])
	require.Equal(t, "../../.agents/skills/prox", withLink["target"])
	require.Equal(t, filepath.Join(home, ".claude", "skills", "prox"), withLink["link"])
	require.Equal(t, "unchanged", object(0, "install")["status"])

	local := object(0, "install", "--project")
	require.Equal(t, "project", local["scope"])
	require.NotContains(t, local, "link")
	require.NotContains(t, local, "target")
	require.FileExists(t, filepath.Join(project, ".agents", "skills", "prox", "SKILL.md"))
	require.NoDirExists(t, filepath.Join(project, ".claude"))
	require.Equal(t, "updated", object(0, "install", "--project", "--claude")["status"])
	require.FileExists(t, filepath.Join(project, ".claude", "skills", "prox", "references", "api.md"))

	extra := filepath.Join(home, ".agents", "skills", "prox", "mine")
	require.NoError(t, os.WriteFile(extra, nil, 0o600))
	conflict := object(1, "install")["error"].(map[string]any)
	require.Equal(t, "internal", conflict["kind"])
	require.Contains(t, conflict["message"], "--force")
	require.FileExists(t, extra)
	out, _ := run(0, "install", "--force")
	require.Contains(t, out, "updated")
	require.NoFileExists(t, extra)

	reported := func(args ...string) map[string]any {
		t.Helper()
		report := object(0, append([]string{"status"}, args...)...)
		require.Equal(t, "prox", report["cli"])
		return report["skills"].([]any)[0].(map[string]any)
	}
	entry := reported()
	require.Equal(t, "managed", entry["state"])
	require.Equal(t, false, entry["edited"])
	require.Equal(t, false, entry["outdated"])
	require.Equal(t, first["version"], entry["installed_version"])
	require.Equal(t, withLink["link"], entry["link"])
	require.Equal(t, "project", object(0, "status", "--project")["scope"])

	require.NoError(t, os.WriteFile(filepath.Join(home, ".agents", "skills", "prox", "SKILL.md"), []byte("mine"), 0o600))
	require.Equal(t, true, reported()["edited"])
	out, _ = run(0, "status")
	require.Contains(t, out, "edited")
	conflict = object(1, "uninstall")["error"].(map[string]any)
	require.Contains(t, conflict["message"], "--force")
	gone := object(0, "uninstall", "--force")["skills"].([]any)[0].(map[string]any)
	require.Equal(t, "removed", gone["status"])
	require.Equal(t, withLink["link"], gone["link"])
	require.Equal(t, "missing", reported()["state"])
	require.NotContains(t, reported(), "edited")
	out, _ = run(0, "uninstall")
	require.Contains(t, out, "not installed")
	require.Equal(t, "managed", reported("--project")["state"])
	object(0, "uninstall", "--project")
	require.NoFileExists(t, filepath.Join(project, ".agents", "skills", "prox", "SKILL.md"))
}
