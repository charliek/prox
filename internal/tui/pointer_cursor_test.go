package tui

import (
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/charliek/prox/internal/domain"
)

func TestOSC22_StringWidthZero(t *testing.T) {
	for _, seq := range []string{osc22Pointer, osc22Default} {
		assert.Equal(t, 0, ansi.StringWidth(seq), "OSC-22 must be zero-width: %q", seq)
	}
}

// osc22Prefix opens every OSC 22 pointer-shape sequence.
const osc22Prefix = "\x1b]22;"

// rawSeqs runs cmd and returns the payloads of the tea.RawMsg values it
// produces (looking through a tea.BatchMsg).
func rawSeqs(t *testing.T, cmd tea.Cmd) []string {
	t.Helper()
	if cmd == nil {
		return nil
	}
	var out []string
	for _, msg := range runCmdMsgs(t, cmd) {
		if raw, ok := msg.(tea.RawMsg); ok {
			out = append(out, raw.Msg.(string))
		}
	}
	return out
}

// TestPointerShape_EmitOnlyOnChange pins that OSC 22 travels as a tea.Raw
// command from Update — never inside the frame, which Bubble Tea v2's cell
// renderer would not pass through — and only when the shape changes.
func TestPointerShape_EmitOnlyOnChange(t *testing.T) {
	m := newTestModel()
	m = clientUpdate(m, tea.WindowSizeMsg{Width: 80, Height: 24})
	m = clientUpdate(m, LogEntryMsg(domain.LogEntry{
		Process: "web", Line: "hello",
	}))
	cache := m.mustPointerShape()
	// The first Update already resolved the unset shape to default.
	require.Equal(t, cursorShapeDefault, cache.current)
	cache.record = true
	_ = m.View() // record hit rects for the frame "on screen"
	hits := m.mustHits()
	require.NotEmpty(t, hits.menuCells)
	cell := hits.menuCells[0]

	step := func(msg tea.Msg) []string {
		t.Helper()
		next, cmd := m.Update(msg)
		m = next.(ClientModel)
		frame := m.View().Content
		assert.NotContains(t, frame, osc22Prefix, "OSC 22 must never ride in the frame")
		return rawSeqs(t, cmd)
	}

	// First explicit hover emits pointer once, as a Raw command.
	assert.Equal(t, []string{osc22Pointer}, step(motionAt(cell.Rect.X, cell.Rect.Y)))
	require.Len(t, cache.emissions, 1)

	// Repeated hover over the same target: no new emission.
	assert.Empty(t, step(motionAt(cell.Rect.X+1, cell.Rect.Y)), "still pointer — dedup")
	assert.Len(t, cache.emissions, 1)

	// Leave menu bar → default once.
	assert.Equal(t, []string{osc22Default}, step(motionAt(40, 15)))

	// Stay over content: no further emissions.
	assert.Empty(t, step(motionAt(41, 16)))

	// Re-enter menu cell → pointer again.
	assert.Equal(t, []string{osc22Pointer}, step(motionAt(cell.Rect.X, cell.Rect.Y)))
	assert.Equal(t, []string{osc22Pointer, osc22Default, osc22Pointer}, cache.emissions)
}

func TestPointerShape_DropdownActivatableOnly(t *testing.T) {
	m := newTestModel()
	m = clientUpdate(m, tea.WindowSizeMsg{Width: 80, Height: 24})
	m = clientUpdate(m, keyRune('v'))
	_ = m.View()
	hits := m.mustHits()
	require.True(t, hits.hasDropdown)

	var sep, activatable menuRowHit
	foundSep := false
	for _, row := range hits.dropdown.Rows {
		if row.Index < 0 {
			sep = row
			foundSep = true
		}
		if row.Index >= 0 {
			activatable = row
		}
	}
	require.True(t, foundSep, "need a non-activatable row")
	require.GreaterOrEqual(t, activatable.Index, 0)

	cache := m.mustPointerShape()
	cache.record = true

	m = clientUpdate(m, motionAt(activatable.Rect.X, activatable.Rect.Y))
	_ = m.View()
	require.NotEmpty(t, cache.emissions)
	assert.Equal(t, osc22Pointer, cache.emissions[len(cache.emissions)-1])

	before := len(cache.emissions)
	m = clientUpdate(m, motionAt(sep.Rect.X, sep.Rect.Y))
	_ = m.View()
	require.Greater(t, len(cache.emissions), before)
	assert.Equal(t, osc22Default, cache.emissions[len(cache.emissions)-1])
}

func TestPointerShape_ProcessChipHover(t *testing.T) {
	m := newTestModel()
	m.settings.ProcessPanel = true
	m.processes = []domain.ProcessInfo{{Name: "web", State: domain.ProcessStateRunning}}
	m = clientUpdate(m, tea.WindowSizeMsg{Width: 80, Height: 24})
	_ = m.View()
	hits := m.mustHits()
	require.NotEmpty(t, hits.chips)
	chip := hits.chips[0]

	cache := m.mustPointerShape()
	cache.record = true
	m = clientUpdate(m, motionAt(chip.Rect.X, chip.Rect.Y))
	_ = m.View()
	require.NotEmpty(t, cache.emissions)
	assert.Equal(t, osc22Pointer, cache.emissions[len(cache.emissions)-1])
}

func TestPointerShape_HelpModalNoPointer(t *testing.T) {
	m := newTestModel()
	m = clientUpdate(m, tea.WindowSizeMsg{Width: 80, Height: 24})
	m = clientUpdate(m, keyRune('?'))
	require.Equal(t, ModeHelp, m.mode)
	_ = m.View()

	cache := m.mustPointerShape()
	cache.record = true
	// Motion over help body (not a menu/chip target).
	m = clientUpdate(m, motionAt(40, 12))
	_ = m.View()
	// Either no emission (still default/unset) or default — never pointer.
	for _, seq := range cache.emissions {
		assert.NotEqual(t, osc22Pointer, seq)
	}

	// Motion over a menu-bar cell while help is open: the click would be a
	// modal no-op, so the shape must stay default (no false affordance).
	mustMenuBarCell := m.mustHits().menuCells
	require.NotEmpty(t, mustMenuBarCell)
	cell := mustMenuBarCell[0]
	m = clientUpdate(m, motionAt(cell.Rect.X, cell.Rect.Y))
	_ = m.View()
	for _, seq := range cache.emissions {
		assert.NotEqual(t, osc22Pointer, seq, "menu cell under modal must not show pointer")
	}
}
