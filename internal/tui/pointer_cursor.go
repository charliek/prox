package tui

import (
	"context"
	"os"

	tea "charm.land/bubbletea/v2"
)

// OSC 22 mouse pointer shapes (strix parity — ../strix/src/terminal.rs).
// Terminals that support OSC 22 (kitty, WezTerm, Alacritty, Ghostty, …)
// honour the CSS cursor names; others ignore the sequence harmlessly.
const (
	osc22Pointer = "\x1b]22;pointer\x1b\\"
	osc22Default = "\x1b]22;default\x1b\\"
)

type cursorShape int

const (
	cursorShapeUnset cursorShape = iota
	cursorShapeDefault
	cursorShapePointer
)

// pointerShapeCache tracks the last emitted OSC-22 shape behind a shared
// pointer (the model is a value type — plan 023 C17 / value-copy law).
//
// View decides the shape after render has recorded the frame's hit rects and
// offers a change on out; pumpPointerShapes forwards it to the program. The
// sequence cannot ride inside the frame: Bubble Tea v2's cell renderer parses
// frame content and drops unknown OSC. Nor can it be a tea.Raw command per
// change: v2 runs every command on its own goroutine, so two changes could
// reach the terminal in either order and leave the wrong shape showing.
type pointerShapeCache struct {
	current cursorShape
	// out holds at most one pending sequence, newest wins (see offer).
	out chan string
	// emissions records every sequence returned from takeSequence when record
	// is set (test seam — off in prod so long sessions don't accumulate).
	record    bool
	emissions []string
}

func (c *pointerShapeCache) takeSequence(want cursorShape) string {
	if c.current == want {
		return ""
	}
	c.current = want
	seq := osc22ForShape(want)
	if c.record {
		c.emissions = append(c.emissions, seq)
	}
	return seq
}

// newPointerShapeCache returns a cache with its one-slot outbox.
func newPointerShapeCache() *pointerShapeCache {
	return &pointerShapeCache{out: make(chan string, 1)}
}

// offer queues seq for the pump, replacing any sequence still pending: only
// the newest shape matters, and dropping a superseded one means the terminal
// always ends on the shape the cache records. Never blocks — View calls it.
// Only View sends (from the event loop goroutine), so the drain-then-send
// loop cannot spin.
func (c *pointerShapeCache) offer(seq string) {
	for {
		select {
		case c.out <- seq:
			return
		default:
		}
		select {
		case <-c.out:
		default:
		}
	}
}

// pumpPointerShapes forwards offered sequences to the program as tea.RawMsg,
// one at a time from this single goroutine, so they arrive in offer order.
// It returns when ctx is cancelled.
func pumpPointerShapes(ctx context.Context, c *pointerShapeCache, send func(tea.Msg)) {
	for {
		select {
		case <-ctx.Done():
			return
		case seq := <-c.out:
			send(tea.RawMsg{Msg: seq})
		}
	}
}

func osc22ForShape(shape cursorShape) string {
	switch shape {
	case cursorShapePointer:
		return osc22Pointer
	case cursorShapeDefault:
		return osc22Default
	default: // cursorShapeUnset is never a `want`
		return ""
	}
}

func (b *BaseModel) mustPointerShape() *pointerShapeCache {
	if b.pointerShape == nil {
		panic("tui: pointerShape is nil; construct via newBaseModel or newTestBaseModel")
	}
	return b.pointerShape
}

// noteMousePosition records the last pointer cell for cursor-shape computation
// in View. Updated on every mouse message before routing handlers.
func (b *BaseModel) noteMousePosition(x, y int) {
	b.lastMouseX = x
	b.lastMouseY = y
}

// desiredCursorShape returns the OSC-22 shape for the current hover state.
// Activatable targets only: menu-bar cells, dropdown rows with Index >= 0,
// and process chips. Everything else (separators, overflow indicators, help
// box, content rows) stays default.
func (b *BaseModel) desiredCursorShape() cursorShape {
	// Modal modes make chrome clicks no-ops — a hand there is a false
	// affordance (pin's help-box rationale covers chrome under the modal).
	if b.mode == ModeHelp {
		return cursorShapeDefault
	}
	x, y := b.lastMouseX, b.lastMouseY
	if x < 0 || y < 0 {
		return cursorShapeDefault
	}

	hits := b.mustHits()

	if b.settings.MenuBar {
		for _, h := range hits.menuCells {
			if h.Rect.Contains(x, y) {
				return cursorShapePointer
			}
		}
	}

	if hits.hasDropdown && b.menuOpen() && MenuID(b.openMenu) == hits.dropdown.Menu {
		for _, row := range hits.dropdown.Rows {
			if row.Rect.Contains(x, y) && row.Index >= 0 {
				return cursorShapePointer
			}
		}
	}

	// Chips are clickable only in normal mode (text-entry modes drop the
	// press); menu cells above stay activatable in every mode.
	if b.mode == ModeNormal && b.processPanelHit(x, y) >= 0 {
		return cursorShapePointer
	}

	return cursorShapeDefault
}

// offerPointerShape queues an OSC-22 change when the hover state calls for a
// different shape than the one last sent. Called by View after render.
func (b *BaseModel) offerPointerShape() {
	c := b.mustPointerShape()
	if seq := c.takeSequence(b.desiredCursorShape()); seq != "" {
		c.offer(seq)
	}
}

// resetTerminalPointer restores the default mouse pointer after the TUI exits.
// Called from RunClient's defer — outside bubbletea, direct to os.Stdout.
func resetTerminalPointer() {
	_, _ = os.Stdout.WriteString(osc22Default)
}
