package tui

import (
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Bubble Tea v2 delivers a bracketed paste as tea.PasteMsg rather than as a
// key carrying runes. These pin that a paste still goes through the text
// bars' live-apply path, exactly like typing the same text.

func TestPaste_SearchBarLiveApplies(t *testing.T) {
	m := newLogsModel(10, []string{"alpha", "needle here", "omega"})
	m = clientUpdate(m, keyRune('/'))
	require.Equal(t, ModeSearch, m.mode)

	m = clientUpdate(m, tea.PasteMsg{Content: "needle"})
	assert.Equal(t, "needle", m.textInput.Value(), "the paste lands in the bar")
	assert.Equal(t, "needle", m.logSearchQuery, "the pasted term is applied live, not only on Enter")
}

func TestPaste_StringFilterLiveApplies(t *testing.T) {
	m := newLogsModel(10, []string{"alpha", "beta"})
	m = clientUpdate(m, keyRune('s'))
	require.Equal(t, ModeStringFilter, m.mode)

	m = clientUpdate(m, tea.PasteMsg{Content: "beta"})
	assert.Equal(t, "beta", m.textInput.Value())
	assert.Equal(t, "beta", m.logsFilter.RawQuery, "the pasted query is reparsed live")
}

func TestPaste_IgnoredOutsideTextModes(t *testing.T) {
	m := newLogsModel(10, []string{"alpha"})
	require.Equal(t, ModeNormal, m.mode)

	m = clientUpdate(m, tea.PasteMsg{Content: "q?/s"})
	assert.Equal(t, ModeNormal, m.mode, "pasted text is not replayed as keystrokes")
	assert.Empty(t, m.textInput.Value())
	assert.Empty(t, m.logSearchQuery)
}

func TestPaste_DroppedWhileMenuOpen(t *testing.T) {
	m := newLogsModel(10, []string{"alpha"})
	m = clientUpdate(m, keyRune('/'))
	m = clientUpdate(m, keyRune('v')) // typed into the bar, not a menu opener
	require.Equal(t, ModeSearch, m.mode)
	m.openMenu = int(MenuView)
	require.True(t, m.menuOpen())

	m = clientUpdate(m, tea.PasteMsg{Content: "zzz"})
	assert.Equal(t, "v", m.textInput.Value(), "an open menu captures input, as it did for v1 paste keys")
}
