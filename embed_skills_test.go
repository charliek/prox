package prox

import (
	"bytes"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

func TestEmbeddedSkill(t *testing.T) {
	for _, name := range []string{"SKILL.md", "references/api.md", "references/configuration.md"} {
		data, err := Skills.ReadFile("skills/prox/" + name)
		require.NoError(t, err)
		require.NotEmpty(t, bytes.TrimSpace(data), name)
	}
	data, err := Skills.ReadFile("skills/prox/SKILL.md")
	require.NoError(t, err)
	header, body, ok := bytes.Cut(data, []byte("\n---\n"))
	require.True(t, ok && bytes.HasPrefix(header, []byte("---\n")))
	require.NotEmpty(t, bytes.TrimSpace(body))
	var meta struct{ Name, Description string }
	require.NoError(t, yaml.Unmarshal(header, &meta))
	require.Equal(t, "prox", meta.Name)
	require.NotEmpty(t, meta.Description)
	require.LessOrEqual(t, utf8.RuneCountInString(meta.Description), 1024)
}
