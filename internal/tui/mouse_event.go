package tui

import (
	tea "charm.land/bubbletea/v2"
)

// mouseAction is what a mouse message did, independent of which button.
//
// Bubble Tea v2 split v1's single MouseMsg struct (Action + Button + X/Y)
// into one message type per action. The TUI's routing (menu, help modal,
// content) was written against the action/button pair, and it is easier to
// audit as one decision table than as a type switch repeated per handler, so
// every v2 mouse message is folded back into a mouseEvent exactly once, at the
// top of Update.
type mouseAction int

const (
	// mouseActionPress is a button press or a wheel step. v1 reported wheel
	// notches as presses of a wheel "button"; keeping that lets the handlers
	// test wheel and click with the same action guard.
	mouseActionPress mouseAction = iota
	mouseActionRelease
	// mouseActionMotion carries Button == tea.MouseNone for free motion and the
	// held button for a drag.
	mouseActionMotion
)

// mouseEvent is the TUI's normalised mouse input.
type mouseEvent struct {
	X, Y   int
	Button tea.MouseButton
	Action mouseAction
}

// toMouseEvent folds a v2 mouse message into a mouseEvent. ok is false for a
// MouseMsg implementation the TUI does not know (none exist in v2.2.0; the
// guard keeps a future addition from being misread as a press).
func toMouseEvent(msg tea.MouseMsg) (ev mouseEvent, ok bool) {
	m := msg.Mouse()
	ev = mouseEvent{X: m.X, Y: m.Y, Button: m.Button}
	switch msg.(type) {
	case tea.MouseClickMsg, tea.MouseWheelMsg:
		ev.Action = mouseActionPress
	case tea.MouseReleaseMsg:
		ev.Action = mouseActionRelease
	case tea.MouseMotionMsg:
		ev.Action = mouseActionMotion
	default:
		return mouseEvent{}, false
	}
	return ev, true
}
