package tui

import (
	"context"
	"testing"
	"time"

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

// drainPointer returns the sequence View offered since the last drain, if any.
func drainPointer(m ClientModel) []string {
	select {
	case seq := <-m.mustPointerShape().out:
		return []string{seq}
	default:
		return nil
	}
}

// TestPointerShape_EmitOnlyOnChange pins that OSC 22 leaves View through the
// pointer outbox — never inside the frame, which Bubble Tea v2's cell
// renderer would not pass through — and only when the shape changes.
func TestPointerShape_EmitOnlyOnChange(t *testing.T) {
	m := newTestModel()
	m = clientUpdate(m, tea.WindowSizeMsg{Width: 80, Height: 24})
	m = clientUpdate(m, LogEntryMsg(domain.LogEntry{
		Process: "web", Line: "hello",
	}))
	cache := m.mustPointerShape()
	cache.record = true

	frame := m.View().Content
	assert.NotContains(t, frame, osc22Prefix)
	// First frame with no mouse position resolves the unset shape to default.
	assert.Equal(t, []string{osc22Default}, drainPointer(m))
	hits := m.mustHits()
	require.NotEmpty(t, hits.menuCells)
	cell := hits.menuCells[0]

	step := func(msg tea.Msg) []string {
		t.Helper()
		m = clientUpdate(m, msg)
		frame := m.View().Content
		assert.NotContains(t, frame, osc22Prefix, "OSC 22 must never ride in the frame")
		return drainPointer(m)
	}

	// First explicit hover emits pointer once.
	assert.Equal(t, []string{osc22Pointer}, step(motionAt(cell.Rect.X, cell.Rect.Y)))

	// Repeated hover over the same target: no new emission.
	assert.Empty(t, step(motionAt(cell.Rect.X+1, cell.Rect.Y)), "still pointer — dedup")

	// Leave menu bar → default once.
	assert.Equal(t, []string{osc22Default}, step(motionAt(40, 15)))

	// Stay over content: no further emissions.
	assert.Empty(t, step(motionAt(41, 16)))

	// Re-enter menu cell → pointer again.
	assert.Equal(t, []string{osc22Pointer}, step(motionAt(cell.Rect.X, cell.Rect.Y)))
	assert.Equal(t, []string{osc22Default, osc22Pointer, osc22Default, osc22Pointer}, cache.emissions)
}

// TestPointerShape_JudgedAgainstNewFrame pins that the shape is chosen from
// the frame View just rendered, not the previous one: a key that opens a
// dropdown under a resting pointer turns it into a hand at once, with no
// further mouse message (CodeRabbit, PR #127).
func TestPointerShape_JudgedAgainstNewFrame(t *testing.T) {
	m := newTestModel()
	m = clientUpdate(m, tea.WindowSizeMsg{Width: 80, Height: 24})

	// Learn where the View dropdown's activatable rows land, then close it.
	m = clientUpdate(m, keyRune('v'))
	_ = m.View()
	var row menuRowHit
	found := false
	for _, r := range m.mustHits().dropdown.Rows {
		if r.Index >= 0 {
			row, found = r, true
			break
		}
	}
	require.True(t, found)
	m = clientUpdate(m, tea.KeyPressMsg{Code: tea.KeyEscape})
	require.False(t, m.menuOpen())

	// Rest the pointer there while the menu is closed: plain content.
	m = clientUpdate(m, motionAt(row.Rect.X, row.Rect.Y))
	_ = m.View()
	drainPointer(m)
	require.Equal(t, cursorShapeDefault, m.mustPointerShape().current)

	// Open the menu by key; the very next frame must switch to the hand.
	m = clientUpdate(m, keyRune('v'))
	_ = m.View()
	assert.Equal(t, []string{osc22Pointer}, drainPointer(m))
}

// TestPointerShape_OfferKeepsNewest pins the outbox's newest-wins contract:
// a superseded shape still waiting for the pump is dropped, so the terminal
// always ends on the shape the cache records.
func TestPointerShape_OfferKeepsNewest(t *testing.T) {
	c := newPointerShapeCache()
	c.offer(osc22Pointer)
	c.offer(osc22Default)
	assert.Equal(t, osc22Default, <-c.out)
	select {
	case seq := <-c.out:
		t.Fatalf("stale sequence %q left in the outbox", seq)
	default:
	}
}

// TestPumpPointerShapes_ForwardsInOrderAndStops pins that the single pump
// goroutine delivers sequences as tea.RawMsg in offer order and exits on
// cancel.
func TestPumpPointerShapes_ForwardsInOrderAndStops(t *testing.T) {
	c := newPointerShapeCache()
	ctx, cancel := context.WithCancel(context.Background())
	got := make(chan tea.Msg)
	done := make(chan struct{})
	go func() {
		pumpPointerShapes(ctx, c, func(msg tea.Msg) { got <- msg })
		close(done)
	}()

	for _, seq := range []string{osc22Pointer, osc22Default, osc22Pointer} {
		c.offer(seq)
		select {
		case msg := <-got:
			assert.Equal(t, tea.RawMsg{Msg: seq}, msg)
		case <-time.After(2 * time.Second):
			t.Fatal("pump did not forward the sequence")
		}
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("pump did not stop on cancel")
	}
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
