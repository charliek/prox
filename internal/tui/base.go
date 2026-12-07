package tui

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"charm.land/bubbles/v2/textinput"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/charliek/prox/internal/constants"
	"github.com/charliek/prox/internal/domain"
	"github.com/charliek/prox/internal/proxy"
	"github.com/charliek/prox/internal/stream"
)

// Mode represents the current TUI mode
type Mode int

const (
	ModeNormal Mode = iota
	ModeSearch
	ModeStringFilter
	ModeHelp
)

// ViewMode represents which content is being displayed
type ViewMode int

const (
	ViewModeLogs ViewMode = iota
	ViewModeRequests
	ViewModeRequestDetail
)

// logRowSpan is the inclusive display-row range an entry occupies in the logs
// viewport after soft-wrap (plan 021 WS4 / Codex #2). When wrap is off,
// First == Last (identity mapping).
type logRowSpan struct {
	First, Last int
}

// maxLogEntries is the maximum number of log entries to keep in memory
const maxLogEntries = 1000

// maxPinnedLogEntries bounds the pinned head of the log ring (the session
// preamble — see pinLogEntry). The real preamble is a handful of lines; this is
// only here so a pathological caller cannot hand over a preamble large enough to
// crowd out the live log stream it sits above.
const maxPinnedLogEntries = 32

// maxRequestHistory is the maximum number of proxy requests the TUI keeps in
// memory. DEFINED as the server's retention (constants.MaxProxyRequests), not
// as the sync fetch size: scroll-back (D11) pages the ring in
// TUIRequestsSyncLimit-sized steps, so a user who keeps paging can legitimately
// end up holding the WHOLE server ring — a display cap tied to one page's size
// would throw away history the moment the second page landed. Cap ==
// retention means paging can never be starved by the display ring, and the
// trim (keeping newest) only ever discards what the server has itself evicted.
const maxRequestHistory = constants.MaxProxyRequests

// maxErrorDisplayLen is the maximum length of error messages in the status bar
const maxErrorDisplayLen = 60

// HelpConfig carries the per-mode wording for quitting: the help modal's title
// suffix and quit line, and the footer strip's quit hint. The two callers of
// this one TUI mean OPPOSITE things by `q` — `prox up` owns the processes and
// takes them down with it, `prox attach` leaves a daemon running — while the
// screens are otherwise identical, so this wording is the only thing that tells
// a user which of the two they are looking at (plan 026 §3.2).
type HelpConfig struct {
	// TitleSuffix is appended to "Prox - Process Manager" (e.g., "(Client Mode)")
	TitleSuffix string
	// QuitMessage describes what happens on quit (e.g., "Quit (stops processes)"
	// or "Quit (daemon continues running)")
	QuitMessage string
	// QuitNote is an optional second help-modal line under the quit binding,
	// rendered in the description column. Owner mode names `prox up -d` +
	// `prox attach` there as the way to keep processes running past quit;
	// attach mode leaves it empty, having nothing to qualify.
	QuitNote string
	// QuitHint is the footer strip's label for the q key, rendered as
	// `q <QuitHint>`. Empty → "quit". Owner mode passes "stop": the footer is
	// always on screen, so it is where the two modes have to be distinguishable
	// without opening help.
	QuitHint string
}

// BaseModel contains shared fields for both Model and ClientModel
type BaseModel struct {
	// State
	processes     []domain.ProcessInfo
	logEntries    []domain.LogEntry
	proxyRequests []proxy.RequestRecord

	// pinnedLogEntries is how many of the leading logEntries are exempt from the
	// front-eviction ring: the session preamble the caller handed over
	// (ClientOptions.Preamble), appended at construction. They are pinned
	// because they are a GUARANTEE — the server-side ring that would otherwise
	// carry them is shared with process output and can be flooded empty of them
	// before this model ever connects. See pinLogEntry.
	pinnedLogEntries int

	// preambleEcho counts, per line, how many server-delivered copies of a
	// pinned preamble line are still to be swallowed. The caller writes the same
	// lines to the supervisor's system log (so `prox logs` and the daemon log
	// have them too), and the first backfill hands them straight back — without
	// this the pane would show prox's own session info twice on every session
	// whose ring had NOT overflowed. Each pinned line absorbs exactly one echo;
	// the CLI writes each of them exactly once per session.
	preambleEcho map[string]int

	// UI components
	viewport  viewport.Model
	textInput textinput.Model

	// Mode
	mode     Mode
	viewMode ViewMode // Logs or Requests view

	// Filtering
	soloProcess string // Single process to show (1-9 keys)

	// Per-view s-bar filter state (plan 021 WS6 / Codex #3). Grammars are
	// mutually incompatible, so each view keeps its own {RawQuery,LastGood,
	// ParseErr}. Filters persist across Tab; `/` search is untouched and
	// composes within the filtered list.
	logsFilter     logsFilterState
	requestsFilter requestsFilterState

	// requestSearchQuery is the requests-view `/` search term. It is DELIBERATELY
	// separate from the `s` filter: in the requests view `/` navigates (jumps the
	// cursor to matches) rather than filtering, so it composes with — never
	// overwrites — an active filter. Match state is never stored; n/N rescan
	// the filtered list at keypress time (D12/D13).
	requestSearchQuery string

	// logSearchQuery is the logs-view `/` search term. Like requestSearchQuery
	// (and unlike the `s` filter) it NAVIGATES rather than filters: `/` jumps
	// the logs cursor to the first matching line and n/N cycle, leaving every
	// line visible. Match state is never stored; the seek helpers rescan
	// filteredEntries() at keypress time (D6-D8).
	logSearchQuery string

	// searchSession is the open `/` bar's origin — where the view sat when `/`
	// was pressed — so every live keystroke seeks from there instead of from
	// the previous keystroke's landing (plan 030 WS1). Zero value = no bar
	// open; see searchSession and captureSearchSession.
	searchSession searchSession

	// logSeq is a session-local monotonic counter stamped onto each ingested
	// LogEntry.DisplaySeq. The logs cursor is anchored by DisplaySeq, not index,
	// so it rides the 1000-entry front-eviction ring without drifting (a bare
	// index would shift when old entries are dropped — see LogEntry.DisplaySeq).
	// This is unrelated to LogEntry.Seq, the server ingest sequence (D7).
	logSeq int64

	// Logs-view search cursor (DisplaySeq-anchored). logCursorSeq names the line
	// the cursor sits on; logCursorIdx is its index in the filtered list. Both are
	// mutated ONLY through setLogCursor so they can never disagree. logCursorSeq
	// 0 is the explicit no-cursor sentinel (stamped DisplaySeqs are always >= 1), and
	// logCursorIdx -1 pairs with it. Unlike the requests cursor, this one exists
	// only while a `/`-search is active and is not scroll-coupled: j/k keep
	// scrolling the viewport, and resolveLogCursor only re-derives the marker
	// index — the scroll-to-match is a one-shot from the /,n,N handlers (D8/D9).
	logCursorSeq int64
	logCursorIdx int

	// Auto-scroll
	followMode bool // Auto-scroll to bottom on new logs

	// Requests-view cursor (ID-anchored). cursorID names the row the cursor
	// sits on; cursorIdx is its index in the filtered list. Both are mutated
	// ONLY through setRequestCursor so they can never disagree. cursorID "" is
	// the explicit no-cursor sentinel (production record IDs are always
	// non-empty — both proxy paths mint them), and cursorIdx -1 pairs with it.
	cursorID  string
	cursorIdx int

	// Last restart result for feedback
	lastRestartProcess string
	lastRestartError   error

	// statusFlash is a short-lived typed footer message (theme cycle, copy,
	// settings-save failures). Class separates settings-save from transient
	// flashes for B2 precedence (plan 023).
	statusFlash      footerMsg
	statusFlashClass flashClass
	// statusFlashSeq is the flash generation: incremented by setStatusFlash
	// so a stale clear timer can't erase a newer flash (CodeRabbit PR #102).
	statusFlashSeq int

	// settings are persisted at ~/.prox/tui/config.toml (WS2). View bools drive
	// chrome (ProcessPanel/MenuBar) and log rendering (Timestamps/Wrap) — C4.
	settings Settings

	// projectName is shown in the menu bar (WS3). Set from ClientOptions or
	// resolved to the cwd base in RunClient.
	projectName string

	// proxyConfigured / captureEnabled mirror the ClientOptions fields of the
	// same name: the resolved runtime state of the proxy path behind this
	// session (see ClientOptions.ProxyConfigured). They live on BaseModel
	// because both readers do — the requests empty state and the request
	// detail's capture note. Static for the session; nothing mutates them
	// after construction.
	proxyConfigured bool
	captureEnabled  bool

	// Menu bar open state (WS3). openMenu is -1 when closed, otherwise a MenuID.
	// menuHighlight is the full-list index of the highlighted dropdown row.
	// menuWindow is the first visible item index — reset on open/sibling slide,
	// follows the highlight (see deriveMenuWindowStart).
	// hoveredMenuCell is the closed-bar cell under the pointer (-1 = none).
	// Set by free motion when no menu is open; cleared on leave, open, close,
	// bar hide, resize, and help capture (plan 023 B3).
	// Hit-rects live in hits (shared across View value-copies — plan 022 WS0)
	// and are cleared on close (strix stale-rect discipline / Codex #1).
	// themeMenuNames caches AvailableThemes for the lifetime of an open Theme
	// dropdown (plan 023 C14); refreshed on every Theme open path.
	openMenu        int
	menuHighlight   int
	menuWindow      int
	hoveredMenuCell int
	themeMenuNames  []string
	hits            *hitRegistry

	// lastMouseX/Y are the most recent pointer cell coordinates (-1 = none).
	// Used by desiredCursorShape in View (plan 023 C17).
	lastMouseX int
	lastMouseY int
	// pointerShape caches the last emitted OSC-22 shape (shared pointer).
	pointerShape *pointerShapeCache

	// logRowSpans maps DisplaySeq → display-row span in the logs viewport
	// content. Rebuilt every updateViewport (plan 021 WS4 / Codex #2): when wrap
	// is off the span is identity (entry i → {i,i} in filtered order); when wrap
	// is on a long line spans multiple rows. Search origin and cursor visibility
	// translate through these spans so 1-entry==1-row is no longer assumed.
	logRowSpans map[int64]logRowSpan

	// logMeta caches ingest-time level + JSON shape per DisplaySeq (plan 021 WS7).
	// Pruned in appendLogEntry when the ring drops entries (Codex #11).
	logMeta map[int64]logMeta

	// Request detail view
	selectedRequestID string
	requestDetail     *RequestDetailData
	detailLoading     bool
	detailError       error
	// detailRefreshFailed marks a live-refresh attempt (attach mode only —
	// D16) that failed while a snapshot was already on screen: the snapshot
	// is kept rather than replaced by the error view, and
	// formatRequestDetail swaps the "(request in flight...)" note for a
	// refresh-failed one instead. Cleared on any successful detail apply and
	// on leaving the detail view (esc).
	detailRefreshFailed bool

	// Requests scroll-back pagination (D11). The state machine lives in
	// requests_paging.go; the fields live here because handleRequestsSync — a
	// BaseModel method — installs them on every completed sync.
	//
	// pagingCursor is the before_id for the next older page; it is meaningful
	// only while pagingPhase is pagingReady or pagingLoading. pagingGen is
	// bumped by every completed sync, which is what makes an in-flight page
	// result from a superseded generation droppable. pagingErr holds the last
	// transient page failure for the status segment and is cleared by the next
	// trigger or sync.
	pagingCursor string
	pagingPhase  pagingPhase
	pagingGen    int
	pagingErr    error

	// Per-stream health. streamHealth holds the last status reported for each
	// stream; a stream with no entry has reported nothing and renders nothing.
	// streamDropped latches a stream that has been seen reconnecting, so the
	// Syncing that follows a drop keeps rendering as "reconnecting…" while a
	// first-connect Syncing stays silent (see handleStreamStatus).
	streamHealth  map[StreamID]stream.Status
	streamDropped map[StreamID]bool

	// Dimensions
	width  int
	height int
	ready  bool

	// Help configuration
	helpConfig HelpConfig

	// Mouse double-click on a requests row (plan 021 WS11 / Codex #5).
	lastRequestClickIdx int
	lastRequestClickAt  time.Time

	// helpOffset scrolls the help modal body when it exceeds the modal inner
	// height (clampHelpOffset on the real model; reset on open/close).
	helpOffset int

	// helpMemo caches the wrapped help body across ClientModel copies (plan 023 B5).
	helpMemo *helpMemoCache
}

// newBaseModel creates a new BaseModel with the given help configuration
func newBaseModel(helpConfig HelpConfig) BaseModel {
	ti := textinput.New()
	ti.Placeholder = "Type to filter..."
	ti.CharLimit = 100
	ti.SetWidth(40)
	applyTextInputTheme(&ti)

	b := BaseModel{
		processes:           make([]domain.ProcessInfo, 0),
		logEntries:          make([]domain.LogEntry, 0),
		proxyRequests:       make([]proxy.RequestRecord, 0),
		textInput:           ti,
		mode:                ModeNormal,
		viewMode:            ViewModeLogs,
		streamHealth:        make(map[StreamID]stream.Status),
		streamDropped:       make(map[StreamID]bool),
		followMode:          true,
		logCursorIdx:        -1, // no-cursor sentinel (pairs with logCursorSeq 0)
		lastRequestClickIdx: -1,
		helpConfig:          helpConfig,
		settings:            DefaultSettings(),
		openMenu:            -1, // closed
		hoveredMenuCell:     -1,
		hits:                &hitRegistry{},
		helpMemo:            &helpMemoCache{},
		pointerShape:        newPointerShapeCache(),
		lastMouseX:          -1,
		lastMouseY:          -1,
	}
	b.viewport.MouseWheelEnabled = false // TUI owns all wheel routing (Codex #5)
	return b
}

// applyTextInputTheme sets prompt/cursor/text styles from the active theme.
// FooterBG is carried on every style so the filter/search input paints the
// footer band (plan 024 F3) — FG stays theme FG for contrast on light FooterBG.
func applyTextInputTheme(ti *textinput.Model) {
	th := CurrentTheme()
	if th == nil {
		return
	}
	bg := th.FooterBG
	state := textinput.StyleState{
		Prompt:      lipgloss.NewStyle().Foreground(th.FooterKey).Background(bg),
		Text:        lipgloss.NewStyle().Foreground(th.FG).Background(bg),
		Placeholder: lipgloss.NewStyle().Foreground(th.Dim).Background(bg),
		Suggestion:  lipgloss.NewStyle().Foreground(th.Dim).Background(bg),
	}
	// The input is only ever rendered focused, but Blurred mirrors Focused so
	// a blur never repaints the footer band without its BG. The cursor is
	// static: bubbles v2's virtual cursor gives no way to style its blink-off
	// cell, which would punch a hole in the footer BG on every blink.
	ti.SetStyles(textinput.Styles{
		Focused: state,
		Blurred: state,
		Cursor:  textinput.CursorStyle{Color: th.Cursor, Shape: tea.CursorBlock, Blink: false},
	})
}

// handleWindowSize handles window resize messages.
func (b *BaseModel) handleWindowSize(msg tea.WindowSizeMsg) {
	// Invalidate hit-rects on the real model before relayout — resize can
	// leave stale coordinates until the next View (plan 023 A1 / T3).
	b.mustHits().resetFrame()
	b.hoveredMenuCell = -1
	b.width = msg.Width
	b.height = msg.Height
	b.relayout()
	b.clampMenuWindow()
	// Clamp help on resize so the first k after a shrink works immediately
	// (plan 022 WS4 / PR #102 lesson — never clamp only in View).
	if b.mode == ModeHelp {
		b.refreshHelpMemo()
		b.clampHelpOffset()
	} else {
		b.invalidateHelpMemo()
	}
}

// chromeAbove is the number of rows above the viewport (menu bar + process
// panel + dead-stack banner). Derived from ACTUAL enabled chrome — not fixed
// reservations (Codex #8).
func (b *BaseModel) chromeAbove() int {
	return b.fixedChromeAbove() + b.deadStackBannerRows()
}

// fixedChromeAbove is the settings-driven part of chromeAbove: the rows that
// change only on a WindowSizeMsg or a visibility toggle. Split out because the
// dead-stack banner's own room check (showDeadStackBanner) needs the chrome
// around it and would otherwise recurse through chromeAbove into itself.
func (b *BaseModel) fixedChromeAbove() int {
	h := 0
	if b.settings.MenuBar {
		h++ // menu bar row
	}
	if b.settings.ProcessPanel {
		h += 2 // content line + spacer (Header MarginBottom, or Base blank row)
	}
	return h
}

// chromeBelow is the merged footer row (status + hints — plan 023 B2).
func (b *BaseModel) chromeBelow() int {
	return 1
}

// chromeHeight is the total non-viewport chrome.
func (b *BaseModel) chromeHeight() int {
	return b.chromeAbove() + b.chromeBelow()
}

// defaultChromeHeight is chrome under DefaultSettings (menu+panel on).
// Test helpers that size a WindowSizeMsg for a target viewport height use
// defaultChromeHeight()+defaultPanelBorder() so the panel inset is included.
func defaultChromeHeight() int {
	s := DefaultSettings()
	h := 1 // merged footer
	if s.MenuBar {
		h++
	}
	if s.ProcessPanel {
		h += 2
	}
	return h
}

// defaultPanelBorder is the viewport panel cost (2) under sizes where the
// panel fits. Paired with defaultChromeHeight for WindowSizeMsg sizing:
// Height = viewportHeight + defaultChromeHeight() + defaultPanelBorder().
func defaultPanelBorder() int { return 2 }

// contentRect is the outer content band between chromeAbove and chromeBelow
// (plan 023 B2). The viewport panel (C7) draws inside this rect when it fits
// — viewport geometry is inset by panelBorder()/2 on each edge. C11's requests
// header row sits INSIDE this rect (below the panel top border, above the
// scrolling viewport) via requestsHeaderRows() — chromeAbove stays
// viewMode-independent so the panel frame does not jump on view switch.
func (b *BaseModel) contentRect() HitRect {
	y := b.chromeAbove()
	h := b.height - b.chromeHeight()
	if h < 1 {
		h = 1 // match relayout's minimum viewport
	}
	w := b.width
	if w < 0 {
		w = 0
	}
	return HitRect{X: 0, Y: y, W: w, H: h}
}

// requestsHeaderRows is the fixed column-label row in the requests view (plan
// 023 B6 / C11): viewport-external chrome inside the panel content area. Returns
// 0 outside requests view, or when the content band cannot fit header + ≥1
// viewport row after the panel border (avoids frame overflow on tight heights).
func (b *BaseModel) requestsHeaderRows() int {
	if b.viewMode != ViewModeRequests {
		return 0
	}
	rH := b.height - b.chromeHeight()
	if rH-b.panelBorder() < 2 {
		return 0
	}
	return 1
}

// defaultRequestsHeaderRows is the requests header cost under roomy frames
// (always 1). Test helpers that size a WindowSizeMsg for a target requests
// viewport height add this on top of defaultChromeHeight+defaultPanelBorder.
func defaultRequestsHeaderRows() int { return 1 }

// viewportOrigin is the top-left of the viewport content (frame coordinates),
// inset by the panel border when drawn, and shifted down by the requests
// header row when present (C11).
func (b *BaseModel) viewportOrigin() (x, y int) {
	r := b.contentRect()
	inset := b.panelBorder() / 2
	return r.X + inset, r.Y + inset + b.requestsHeaderRows()
}

// footerRowY is the frame Y of the merged footer band.
func (b *BaseModel) footerRowY() int {
	return b.height - b.chromeBelow()
}

// isFooterY reports whether frame Y falls on the footer band.
func (b *BaseModel) isFooterY(y int) bool {
	return y >= b.footerRowY() && y < b.height
}

// relayout derives viewport geometry from enabled chrome rows. Called on
// WindowSizeMsg, every visibility toggle (a toggle emits no resize, so
// without this the viewport keeps stale geometry — Codex #8), and view-mode
// switches (C11 requests header changes viewport height). C4 flips
// ProcessPanel and calls relayout the same way. Plan 028 C4 adds the one DATA
// -driven caller: the dead-stack banner appears and disappears on a
// ProcessesMsg, so that handler compares showDeadStackBanner across the
// assignment and relayouts when it flips. Panel border (C7) insets the
// viewport by panelBorder() rows/cols when contentRect is large enough; the
// requests header (C11) further shrinks height and shifts YPosition.
func (b *BaseModel) relayout() {
	if b.width <= 0 || b.height <= 0 {
		return
	}
	r := b.contentRect()
	border := b.panelBorder()
	header := b.requestsHeaderRows()
	vpH := r.H - border - header
	if vpH < 1 {
		vpH = 1
	}
	vpW := r.W - border
	if vpW < 1 {
		vpW = 1
	}
	inset := border / 2
	yPos := r.Y + inset + header
	if !b.ready {
		b.viewport = viewport.New(viewport.WithWidth(vpW), viewport.WithHeight(vpH))
		b.viewport.YPosition = yPos
		b.ready = true
	} else {
		b.viewport.SetWidth(vpW)
		b.viewport.SetHeight(vpH)
		b.viewport.YPosition = yPos
	}
	b.viewport.MouseWheelEnabled = false // TUI owns wheel routing (Codex #5)
}

// handleLogEntry handles a new log entry message: one append followed by one
// render.
func (b *BaseModel) handleLogEntry(entry domain.LogEntry) {
	// Check if we're at/near bottom BEFORE adding new content
	wasNearBottom := b.isNearBottom()
	b.appendLogEntry(entry)
	b.renderAfterLogEntries(wasNearBottom)
}

// appendLogEntry stamps one entry and appends it to the ring WITHOUT
// rendering. Split out of handleLogEntry so a sync batch (C9) can apply a
// thousand entries and render once; every arrival path — live entry, batch
// entry, synthetic notice — goes through here, so the DisplaySeq stamping, the
// preamble echo suppression and the eviction trim are identical for all of them.
func (b *BaseModel) appendLogEntry(entry domain.LogEntry) {
	if b.swallowPreambleEcho(entry) {
		return
	}
	b.storeLogEntry(entry)
}

// storeLogEntry is the raw append: stamp, ingest meta, evict. It bypasses the
// echo suppression above because it is also how the pinned preamble itself is
// seeded — a preamble line must never be mistaken for its own echo.
func (b *BaseModel) storeLogEntry(entry domain.LogEntry) {
	// Stamp a session-local monotonic DisplaySeq so the logs search cursor can
	// anchor to this line's identity across the front-eviction ring below. This
	// overwrites nothing on the wire: the server's LogEntry.Seq is a separate
	// field and is left untouched (D7).
	b.logSeq++
	entry.DisplaySeq = b.logSeq

	if b.logMeta == nil {
		b.logMeta = make(map[int64]logMeta)
	}
	// One Unmarshal feeds level + cached JSON pairs (plan 023 C14).
	b.logMeta[entry.DisplaySeq] = ingestLogMeta(entry.Line)

	b.logEntries = append(b.logEntries, entry)
	// Keep only last entries - create new slice to release memory from old
	// entries. The pinned head (pinnedLogEntries, normally 0) is kept on top of
	// the cap rather than counted against it: eviction is a bound on the LIVE
	// stream, and the preamble is not part of it.
	if len(b.logEntries)-b.pinnedLogEntries > maxLogEntries {
		// Drop meta for evicted entries before the slice copy (Codex #11).
		drop := b.logEntries[b.pinnedLogEntries : len(b.logEntries)-maxLogEntries]
		for _, e := range drop {
			delete(b.logMeta, e.DisplaySeq)
		}
		newEntries := make([]domain.LogEntry, 0, b.pinnedLogEntries+maxLogEntries)
		newEntries = append(newEntries, b.logEntries[:b.pinnedLogEntries]...)
		newEntries = append(newEntries, b.logEntries[len(b.logEntries)-maxLogEntries:]...)
		b.logEntries = newEntries
	}
}

// pinLogEntry seeds one line of the caller's startup preamble at the pinned head
// of the log ring. Only valid at construction, before any other entry exists —
// the pinned head is a prefix, not a set — and capped at maxPinnedLogEntries.
//
// Pinning is the whole point of ClientOptions.Preamble: these lines say where
// the user's app is listening, and they must still be there after a startup that
// emitted more log output than either ring can hold.
func (b *BaseModel) pinLogEntry(entry domain.LogEntry) {
	if len(b.logEntries) != b.pinnedLogEntries || b.pinnedLogEntries >= maxPinnedLogEntries {
		return
	}
	b.storeLogEntry(entry)
	b.pinnedLogEntries++
	if b.preambleEcho == nil {
		b.preambleEcho = make(map[string]int)
	}
	b.preambleEcho[entry.Line]++
}

// retirePreambleEcho drops every outstanding echo credit. Called once the first
// backfill has been applied — see handleLogsSync for why credits must not
// outlive it.
func (b *BaseModel) retirePreambleEcho() {
	b.preambleEcho = nil
}

// swallowPreambleEcho reports whether entry is the server's own copy of a line
// this model already pinned, and consumes the credit if so. Matching is on the
// system process, the stdout stream and the exact line — i.e. exactly what
// supervisor.SystemLog writes for a preamble line and nothing else.
//
// A process CAN legitimately be named "system", so this match is not by itself
// proof of an echo; what makes it safe is that credits live only until the first
// backfill lands (retirePreambleEcho), which is the only window in which the
// server's copies can arrive.
func (b *BaseModel) swallowPreambleEcho(entry domain.LogEntry) bool {
	if len(b.preambleEcho) == 0 ||
		entry.Process != systemProcessName || entry.Stream != domain.StreamStdout {
		return false
	}
	remaining, ok := b.preambleEcho[entry.Line]
	if !ok {
		return false
	}
	if remaining <= 1 {
		delete(b.preambleEcho, entry.Line)
	} else {
		b.preambleEcho[entry.Line] = remaining - 1
	}
	return true
}

// renderAfterLogEntries is the shared render tail for log arrivals — one live
// entry or a whole sync batch. wasNearBottom is the viewport's position
// sampled BEFORE the entries were appended (its meaning is lost afterwards).
// Batches deliberately share it so a 1000-entry replay costs exactly one
// render, mirroring renderAfterProxyRequests.
func (b *BaseModel) renderAfterLogEntries(wasNearBottom bool) {
	b.updateViewport()

	// If user was at bottom, re-enable follow mode and stay at bottom — UNLESS an
	// active logs search has parked the cursor off the newest row. landLogSearchJump
	// deliberately disengages follow on an off-newest match; with a short/full
	// viewport that match is still "near bottom", so a streaming arrival would
	// otherwise silently flip follow back on and let resolveLogCursor drag the ❯
	// marker off the match (search position lost mid-stream). While a search is
	// parked (query set, follow off), leave follow disengaged.
	searchParked := b.logSearchQuery != "" && !b.followMode
	if wasNearBottom && !searchParked {
		b.followMode = true
		b.viewport.GotoBottom()
	} else if b.followMode {
		b.viewport.GotoBottom()
	}
}

// handleLogsSync applies one completed logs-stream synchronization (C9): the
// optional notice line first, then the batch entries oldest-first, then ONE
// render.
//
// The handler is deliberately dumb — append, don't merge. All the hard parts
// (which entries to fetch, epoch changes, dropping entries this model has
// already been shown) live in the sync layer, which excludes overlap by
// cursor BEFORE delivery (logs_sync.go). Log lines have no identity to merge
// on the way proxy requests do (the same line can legitimately repeat), so a
// model-side dedupe is not available even in principle.
//
// Entries that predate an epoch change stay in the list as history: they are
// what the previous daemon run printed, and the notice line marks the seam.
func (b *BaseModel) handleLogsSync(msg LogsSyncMsg) {
	if msg.Notice == "" && len(msg.Entries) == 0 {
		// Retire BEFORE returning. A first sync that comes back empty is still a
		// sync — the server's copies of the preamble were never coming — so
		// leaving credits armed here would let them survive indefinitely and
		// later swallow real output from a process named `system` (CodeRabbit,
		// PR #106). See the retire call at the end of this function.
		b.retirePreambleEcho()
		return // nothing changed: a caught-up reconnect must not force a render
	}

	wasNearBottom := b.isNearBottom()
	if msg.Notice != "" {
		b.appendLogEntry(systemLogEntry(msg.Notice))
	}
	for _, entry := range msg.Entries {
		b.appendLogEntry(entry)
	}
	// The server's copies of the preamble were written to the log manager before
	// this model existed, so they can only arrive in a backfill — and the first
	// one has now been applied. Retire the credits here rather than letting them
	// sit indefinitely: "system" is a legal process name
	// (config.ValidateProcessName rejects only empty and whitespace/separator
	// names), so a credit that outlives the backfill could later swallow the real
	// output of a process actually called `system` that happens to print the same
	// text. An unredeemed credit (its copy evicted from the server ring before we
	// fetched) must expire for the same reason (codex review finding).
	b.retirePreambleEcho()
	b.renderAfterLogEntries(wasNearBottom)
}

// handleProxyRequest handles a new proxy request message: one monotonic merge
// followed by one render.
func (b *BaseModel) handleProxyRequest(req proxy.RequestRecord) {
	b.mergeProxyRequest(req)
	b.renderAfterProxyRequests()
}

// mergeProxyRequest applies one record to the list as a monotonic two-state
// transition keyed by ID, mirroring proxy.Upsert's table:
//
//	absent                            → append (with the eviction trim)
//	existing in-flight, incoming any  → replace in place
//	existing final                    → no-op (final is terminal)
//
// The one deliberate difference from proxy.Upsert is the in-flight → in-flight
// row: the ring no-ops it as a duplicate delivery, while the list takes the
// newer copy. Both are correct (the two copies differ in nothing that matters),
// and taking it keeps the display tracking the freshest server view.
//
// The terminal-final row is what makes replaying a snapshot alongside live
// events safe in any interleaving (C6): a snapshot's stale in-flight copy can
// never regress a completion that already arrived live, and a duplicate final
// can never re-render one. In-place replacement keeps every other row's index
// stable, and the ID-anchored cursor (resolveRequestCursor) rides along on its
// row regardless.
//
// Records with no ID (never produced by either proxy path) always append: they
// have no identity to merge on.
func (b *BaseModel) mergeProxyRequest(req proxy.RequestRecord) {
	if b.upsertExistingRequest(req) {
		return
	}

	b.proxyRequests = append(b.proxyRequests, req)
	b.trimRequestHistory()
}

// upsertExistingRequest applies the monotonic rule to an ALREADY-PRESENT row and
// reports whether it found one. Split out of mergeProxyRequest so the
// scroll-back page apply (prependOlderRequests) resolves overlaps by exactly the
// same rule while placing its NOVEL records at the front rather than the end.
// The scan runs newest-first, since that's where a live in-flight row lives.
func (b *BaseModel) upsertExistingRequest(req proxy.RequestRecord) bool {
	if req.ID == "" {
		return false // no identity to merge on
	}
	for i := len(b.proxyRequests) - 1; i >= 0; i-- {
		if b.proxyRequests[i].ID != req.ID {
			continue
		}
		b.applyMonotonicAt(i, req)
		return true
	}
	return false
}

// applyMonotonicAt is the two-state transition itself, at a known index.
func (b *BaseModel) applyMonotonicAt(i int, req proxy.RequestRecord) {
	b.proxyRequests[i] = monotonicWinner(b.proxyRequests[i], req)
}

// monotonicWinner is the rule two copies of the same request resolve by: an
// in-flight incumbent yields to the incoming copy, a final one is terminal. Free
// function so it also serves records not yet in the list (a scroll-back page's
// own block — see spliceOlderRequests).
func monotonicWinner(existing, incoming proxy.RequestRecord) proxy.RequestRecord {
	if existing.InFlight {
		return incoming
	}
	return existing
}

// trimRequestHistory enforces the display cap, KEEPING THE NEWEST records — the
// eviction semantics of every growth path (live arrival, sync batch,
// scroll-back page).
func (b *BaseModel) trimRequestHistory() {
	b.keepNewestRequests(maxRequestHistory)
}

// keepNewestRequests is the list's single front-eviction primitive: it shrinks
// proxyRequests to its newest n records. Both callers that drop from the front
// go through it (the cap trim above and D12's drop-on-resync).
//
// The retained records slide down inside the EXISTING array and the vacated
// tail is cleared, which releases the dropped records (their URL strings and
// detail pointers) without releasing the array itself. Keeping the array is
// what makes eviction at the cap cheap: proxyRequests holds up to
// maxRequestHistory == constants.MaxProxyRequests records, so reallocating the
// whole list on every arrival past the cap — and again on the append that
// follows, since a right-sized copy leaves no spare capacity — would turn a
// steady request stream into megabytes of garbage per request, and a sync batch
// into a quadratic one.
func (b *BaseModel) keepNewestRequests(n int) {
	dropped := len(b.proxyRequests) - n
	if dropped <= 0 {
		return
	}
	copy(b.proxyRequests, b.proxyRequests[dropped:])
	clear(b.proxyRequests[n:])
	b.proxyRequests = b.proxyRequests[:n]
}

// renderAfterProxyRequests is the shared render tail for request arrivals —
// one live record or a whole sync batch. Batches deliberately share it so a
// 1000-record replay costs exactly one render.
func (b *BaseModel) renderAfterProxyRequests() {
	// In the detail view an arrival updates only the list data: the viewport is
	// showing the open detail, so re-rendering/scrolling it would yank the
	// reader (today's GotoBottom wart). No follow change either. C4 layers the
	// in-place detail refresh on top of this guard.
	if b.viewMode == ViewModeRequestDetail {
		return
	}

	// In the requests view, follow re-engagement is cursor-based, never
	// isNearBottom-based: with a short list that fits the viewport AtBottom()
	// is ALWAYS true, so consulting it would re-engage follow on every arrival
	// and yank the cursor off the row the user navigated to. Arrivals never
	// change followMode here; updateViewport re-resolves the cursor and, per
	// D7, either GotoBottom (follow on) or keeps the cursor row visible.
	if b.viewMode == ViewModeRequests {
		b.updateViewport()
		return
	}

	// Logs view: the requests list isn't on screen, so keep today's
	// isNearBottom follow semantics for the (logs) viewport untouched.
	wasNearBottom := b.isNearBottom()
	b.updateViewport()
	if wasNearBottom {
		b.followMode = true
		b.viewport.GotoBottom()
	} else if b.followMode {
		b.viewport.GotoBottom()
	}
}

// handleRequestsSync applies one completed stream synchronization (C6) by
// REBUILDING the list from the sync payload: the REST snapshot oldest-first,
// then the events buffered during the fetch in arrival order, through the
// monotonic merge — so any interleaving of {snapshot copy, live copy,
// completion} converges on the final record with no duplicate rows and no
// regressions. Nothing from before the sync survives it.
//
// Rebuild — not merge-into-the-old-list-and-cut — is D12's drop-on-resync.
// Requests carry no sequence numbers (unlike logs), so a client cannot prove
// contiguity across a reconnect gap; the only list whose ordering is
// KNOWN-correct is the sync payload itself, which the server produced in one
// coherent pass. Cutting the merged list at the snapshot's oldest record was
// tried first and is unsound three ways (cursor review, C7): an empty
// snapshot wiped the buffered live events merged just before it; a
// snapshot-oldest that was NOVEL to the list appended at the back, so the cut
// deleted every older-but-retained row in front of it; and a cap trim could
// evict the anchor entirely, turning the cut into a silent no-op that left a
// hole for the next page to prepend across.
//
// The rebuild also subsumes the prior-epoch stale sweep this used to run: a
// pre-sync row the server no longer has is now DROPPED rather than kept and
// marked stale — the server we just synchronized against has no record of it,
// so showing it at all would be showing a dead epoch. requestIsStale keeps
// only the age-based rule (D8, #53).
//
// The cost is deliberate: a reconnect discards paged-in history and the user
// re-pages it (the server retains constants.MaxProxyRequests; reconnects are
// rare). An EMPTY snapshot plus no buffered events yields an empty list — a
// fresh or replaced daemon, and a cleared view is the truth.
//
// Everything renders ONCE at the end: a full 1000-record ring replay must not
// re-render a thousand times. The cursor is ID-anchored, so a user parked on a
// row keeps it when the row survives the rebuild and falls back by index when
// it does not (resolveRequestCursor); follow mode re-pins to the newest row.
// The pagination install is unconditional and last (D11): the cursor and
// generation must describe THIS payload's window.
func (b *BaseModel) handleRequestsSync(msg RequestsSyncMsg) {
	b.proxyRequests = nil
	for _, req := range msg.Snapshot {
		b.mergeProxyRequest(req)
	}
	for _, req := range msg.Buffered {
		b.mergeProxyRequest(req)
	}

	b.installRequestsPaging(msg.NextBeforeID)
	b.renderAfterProxyRequests()
}

// requestIsStale reports whether a row renders as stale (D8, #53): it has been
// in-flight past constants.InFlightStaleAfter. Final records are never stale.
// (Prior-epoch in-flight rows — ones the server lost across a reconnect — are
// dropped by handleRequestsSync's rebuild rather than marked; the age rule is
// the one staleness signal left.)
func (b *BaseModel) requestIsStale(req proxy.RequestRecord) bool {
	if !req.InFlight {
		return false
	}
	return req.StaleAt(time.Now())
}

// searchSession is one open `/` bar: where the view sat when `/` was pressed
// (plan 030 WS1). Live search is restore-then-seek — every keystroke puts the
// view back here before scanning — so shrinking a term or fixing a typo finds
// matches an earlier keystroke had already scrolled past, instead of the classic
// broken-incsearch feel of seeking from the previous landing.
//
// Every anchor is an IDENTITY, never a raw index or viewport offset: entries and
// records stream in and evict while the bar is open, so an offset captured at
// press time decays into a different row mid-typing. Logs anchor by DisplaySeq
// (the same idiom as logCursorSeq), requests by record ID with the index as the
// eviction fallback. The zero value (active false) means no bar is open, and
// every restore against it is a no-op.
type searchSession struct {
	active bool
	// view is the view `/` was pressed in. The bar cannot change views (tab is
	// consumed as text), so this is also the view every live apply writes to.
	view ViewMode
	// followMode as of the press. Restoring it takes PRECEDENCE over the
	// positional anchors: a session that started under follow re-lands on
	// newest, which is where follow would have dragged the view anyway.
	followMode bool

	// Logs origin. logCursorSeq is any cursor a PRIOR search had parked (0 when
	// there was none); logAnchorSeq is the scroll anchor — the newest entry
	// under follow, else the top visible row. Seq alone, with no paired index:
	// an evicted logs anchor resolves to the oldest retained line, never to a
	// remembered index (see sessionLogOriginIdx).
	logCursorSeq int64
	logAnchorSeq int64

	// Requests origin: the cursor row's identity ("" / -1 on an empty list).
	requestCursorID  string
	requestCursorIdx int
}

// captureSearchSession records the active view's origin at the moment `/` is
// pressed. It must run BEFORE anything the `/` handler does that could move the
// view, since the origin is precisely the pre-search position.
func (b *BaseModel) captureSearchSession() {
	s := searchSession{active: true, view: b.viewMode, followMode: b.followMode}
	switch b.viewMode {
	case ViewModeRequests:
		s.requestCursorID = b.cursorID
		s.requestCursorIdx = b.cursorIdx
	default:
		entries := b.filteredEntries()
		s.logCursorSeq = b.logCursorSeq
		s.logAnchorSeq = b.logScrollAnchor(entries)
	}
	b.searchSession = s
}

// logScrollAnchor is the DisplaySeq of the entry the logs viewport is anchored
// on: the newest entry under follow (the row follow keeps pinned — resolved AT
// THE PRESS, not re-resolved later against whatever has streamed in since), else
// the top visible row. Returns 0, the no-entry sentinel, for an empty list.
func (b *BaseModel) logScrollAnchor(entries []domain.LogEntry) int64 {
	n := len(entries)
	if n == 0 {
		return 0
	}
	idx := n - 1
	if !b.followMode {
		idx = b.entryIndexContainingRow(entries, b.viewport.YOffset())
	}
	return entries[idx].DisplaySeq
}

// restoreSearchOrigin puts cursor, scroll and follow state back to the open
// session's origin. Live search calls it before every seek; the empty-bar path
// calls it to preview a cleared search. It is deliberately standalone — the same
// restore, with the same fallbacks, serves both.
//
// Restores are best-effort against a list that streamed and evicted while the
// bar was open — the per-view helpers below carry the index fallbacks. A
// restored followMode of true wins over the positional anchors. Without an open
// session this is a no-op.
func (b *BaseModel) restoreSearchOrigin() {
	s := b.searchSession
	if !s.active {
		return
	}
	switch s.view {
	case ViewModeRequests:
		b.restoreRequestSearchOrigin(s)
	default:
		b.restoreLogSearchOrigin(s)
	}
}

// restoreRequestSearchOrigin re-anchors the requests cursor on the session's
// origin row — the same anchoring resolveRequestCursor does at render time, but
// against the SESSION's identity rather than the live one. There is no scroll to
// restore: updateViewport's ensure-visible clamp derives YOffset from the
// cursor, so cursor identity plus follow fully determine the restored view.
func (b *BaseModel) restoreRequestSearchOrigin(s searchSession) {
	b.followMode = s.followMode
	b.anchorRequestCursor(b.filteredProxyRequests(), s.requestCursorID, s.requestCursorIdx)
}

// restoreLogSearchOrigin re-anchors the logs cursor and scroll on the session's
// origin. A session that began with no parked cursor restores to the no-cursor
// sentinel, so an empty bar renders exactly like no search at all.
func (b *BaseModel) restoreLogSearchOrigin(s searchSession) {
	entries := b.filteredEntries()
	b.followMode = s.followMode
	if s.logCursorSeq != 0 {
		// An evicted origin cursor lands on the oldest retained line — where the
		// origin now sits relative to everything left — matching the scroll
		// anchor's fallback rather than logIndexForSeq's mid-list clamp.
		b.setLogCursor(entries, max(entryIndexOfSeq(entries, s.logCursorSeq), 0))
	} else {
		b.setLogCursor(nil, 0) // resets to the no-cursor sentinel
	}
	b.restoreLogSearchScroll()
}

// restoreLogSearchScroll re-applies the session's logs scroll anchor (follow
// wins; else the anchor's row). It is split out of restoreLogSearchOrigin
// because the offset is derived from logRowSpans, which every render rebuilds:
// the ""↔non-empty query transition adds or removes the 2-column marker prefix
// and so MOVES wrap points, leaving an offset computed against the previous
// render's spans a few rows off. Paths that end with the query cleared re-apply
// it after updateViewport, against fresh spans; paths that land a match need no
// re-apply because ensureLogCursorVisible corrects them.
func (b *BaseModel) restoreLogSearchScroll() {
	s := b.searchSession
	if !s.active {
		return
	}
	if s.followMode {
		b.viewport.GotoBottom()
		return
	}
	b.viewport.SetYOffset(b.logOriginOffset(b.filteredEntries(), s.logAnchorSeq))
}

// logOriginOffset is the viewport row offset that restores the logs scroll
// anchor stamped anchorSeq. Row spans are rebuilt by every render, so this
// translates the anchor's DisplaySeq through the LAST render's spans: exact
// while the bar sits over a settled view, and self-correcting on the next render
// otherwise. An evicted anchor falls back to the oldest retained line.
func (b *BaseModel) logOriginOffset(entries []domain.LogEntry, anchorSeq int64) int {
	if len(entries) == 0 || anchorSeq == 0 {
		return 0
	}
	idx := entryIndexOfSeq(entries, anchorSeq)
	if idx < 0 {
		return 0 // anchor evicted: oldest retained line
	}
	if sp, ok := b.logRowSpans[anchorSeq]; ok {
		return sp.First
	}
	return idx // spans missing (no render yet): 1-entry==1-row
}

// sessionLogOriginIdx resolves the session's logs origin to an index in the
// current filtered list: the cursor a prior search had parked, else the scroll
// anchor. Both are press-time identities, so entries arriving while the bar is
// open never move the origin — they only shift its index.
//
// An origin that is GONE resolves to 0, the oldest retained line, and so does an
// origin that never existed (empty list at the press). Both say the same thing:
// the ring evicts from the front and nothing arrives before the press, so every
// line still retained is at-or-after the origin — starting anywhere else would
// skip the true first match. This is deliberately NOT logIndexForSeq's clamped
// last-known index, which for a front-evicted anchor points mid-list.
func (b *BaseModel) sessionLogOriginIdx(entries []domain.LogEntry) int {
	s := b.searchSession
	if !s.active {
		// No open bar: the ordinary cursor-derived origin, which is what n/N use.
		return b.logSearchOriginIdx(entries)
	}
	seq := s.logCursorSeq
	if seq == 0 {
		seq = s.logAnchorSeq
	}
	if seq == 0 {
		return 0 // nothing on screen at the press: everything arrived after it
	}
	if i := entryIndexOfSeq(entries, seq); i >= 0 {
		return i
	}
	return 0 // origin evicted: it sat before the oldest line still retained
}

// liveApplySearch applies the `/` bar's current value to the ACTIVE view on
// every keystroke (plan 030 WS1). It writes the committed query field, so every
// existing consumer — inline highlight, row marker, selection band, the
// follow-park guard, the footer indicator — works unmodified, and then
// restore-then-seeks from the session origin.
//
// An empty value previews a cleared search: no query, no cursor, view back at
// the origin — visually identical to never having searched.
//
// Callers MUST gate this on the input value actually changing: cursor-movement
// keys (left/right/home/end) leave the term alone and must not re-run the scan
// or re-seek (see handleSearchKey).
//
// The view is taken from the SESSION, not from b.viewMode, so the query this
// writes and the origin restoreSearchOrigin puts back can never name different
// views — Esc clearing one view's search while restoring the other's position
// is the failure that makes structural. Nothing can switch views while the bar
// is open today (tab is consumed as text, non-menu mouse is ignored, a menu
// open commits the bar first); this stops that from being load-bearing. Without
// an active session — a caller that set ModeSearch directly — there is no
// press-time view to honor, so the live one stands.
func (b *BaseModel) liveApplySearch(value string) {
	view := b.viewMode
	if b.searchSession.active {
		view = b.searchSession.view
	}
	if view == ViewModeRequests {
		b.requestSearchQuery = value
		b.restoreSearchOrigin()
		if value != "" {
			// Seek from the SESSION origin, not from the just-restored cursor:
			// under follow the restore pins that cursor to the CURRENT newest
			// row — right for the view — while the search must still start on
			// the row `/` was pressed on, or records arriving mid-typing would
			// flip the landing from keystroke to keystroke (D12).
			requests := b.filteredProxyRequests()
			b.seekRequestSearchMatchFrom(requests, b.sessionRequestOriginIdx(requests), 0)
		}
		b.updateViewport()
		return
	}
	b.logSearchQuery = value
	b.restoreSearchOrigin()
	if value == "" {
		// An empty bar leaves NO parked cursor behind: the marker is not
		// rendered without a query anyway, but a lingering anchor would keep `y`
		// copying a row nothing shows as selected. The session still holds the
		// origin, so typing again re-anchors from it.
		b.setLogCursor(nil, 0)
		b.updateViewport()
		// Dropping the query dropped the marker columns with it, so re-apply the
		// scroll against the spans that render just rebuilt (see
		// restoreLogSearchScroll).
		b.restoreLogSearchScroll()
		return
	}
	// Seek from the SESSION origin rather than seekLogSearchMatch's
	// cursor-derived one: a session that started with no parked cursor restores
	// none to seek from, and under follow the origin is the row that was newest
	// AT THE PRESS, not whatever has streamed in since.
	entries := b.filteredEntries()
	b.seekLogSearchMatchFrom(entries, b.sessionLogOriginIdx(entries), 0)
	b.updateViewport()
	// One-shot scroll to the landed match (no-op on the no-cursor sentinel),
	// mirroring the n/N handlers.
	b.ensureLogCursorVisible()
}

// sessionRequestOriginIdx resolves the session's requests origin to an index in
// the current filtered list: the press-time cursor RECORD, falling back to its
// clamped index when that row is gone (trimmed or filtered out) and to the
// oldest row when there was no cursor at all — an empty list at the press means
// everything now on screen arrived after it. Falls back to the live cursor when
// no bar is open.
func (b *BaseModel) sessionRequestOriginIdx(requests []proxy.RequestRecord) int {
	n := len(requests)
	if n == 0 {
		return 0
	}
	s := b.searchSession
	if !s.active {
		return clampIndex(b.cursorIdx, n)
	}
	if s.requestCursorID == "" {
		return 0
	}
	if i := requestIndexOfID(requests, s.requestCursorID); i >= 0 {
		return i
	}
	return clampIndex(s.requestCursorIdx, n)
}

// cancelLiveSearch ends a `/` session DISCARDING it (Esc in the bar, plan 030
// WS3): the ACTIVE view's query and cursor go away and the view returns to the
// origin — scroll row, cursor row and follow as of the `/` press, with the same
// eviction fallbacks every other restore uses (logs anchor gone → oldest
// retained; requests record gone → nearest index; restored follow wins and
// re-lands newest).
//
// It IS the empty-bar live preview, made permanent: running through
// liveApplySearch("") is what keeps cancel and backspacing-to-nothing one
// behavior rather than two that drift. Clearing the query before that path's
// render also matters — the marker columns must be gone from the wrap math
// before the spans the scroll restore reads are rebuilt.
//
// Scoped to the active view: the other view's search survives, mirroring the `s`
// bar's Esc. Normal-mode Esc, which clears BOTH views, is untouched.
func (b *BaseModel) cancelLiveSearch() {
	b.liveApplySearch("")
	b.mode = ModeNormal
	b.textInput.Blur()
	b.searchSession = searchSession{}
}

// commitLiveSearch ends a `/` session KEEPING the live-applied query, then exits
// the bar. The re-apply is the true mirror of the `s` bar's Enter: idempotent
// once every keystroke has gone through liveApplySearch, but it guarantees a
// value that reached the textinput without per-keystroke handling still commits
// with its jump. Enter and a mouse menu-open (which blurs the bar) share it.
func (b *BaseModel) commitLiveSearch() {
	b.liveApplySearch(b.textInput.Value())
	b.mode = ModeNormal
	b.textInput.Blur()
	b.searchSession = searchSession{}
}

// handleSearchKey handles keys in search mode. The `/` bar is LIVE (plan 030):
// every keystroke that changes the term applies it and jumps the cursor, Enter
// keeps the live result and exits, and Esc cancels — clearing the active view's
// search and putting the view back where `/` was pressed.
func (b *BaseModel) handleSearchKey(msg tea.KeyPressMsg) (bool, tea.Cmd) {
	switch msg.String() {
	case "esc":
		// Cancel: the search is undone, not merely left as typed (WS3). A
		// previously committed query for this view goes with it — accepted and
		// user-pinned: with the bar seeded from that query, "keep the old
		// search" is Enter.
		b.cancelLiveSearch()
		return true, nil

	case "enter":
		// `/` is navigation, not filtration, in BOTH views (D6/D8/D12): the
		// query lands in logSearchQuery / requestSearchQuery and the `s` filter
		// is untouched. commitLiveSearch routes by view.
		b.commitLiveSearch()
		return true, nil
	}

	return true, b.applySearchInput(msg)
}

// applySearchInput feeds msg (a key press, or a bracketed paste — Bubble Tea
// v2 delivers those as tea.PasteMsg, not as a key) to the `/` bar and
// live-applies the term when it changed.
func (b *BaseModel) applySearchInput(msg tea.Msg) tea.Cmd {
	before := b.textInput.Value()
	var cmd tea.Cmd
	b.textInput, cmd = b.textInput.Update(msg)
	if value := b.textInput.Value(); value != before {
		b.liveApplySearch(value)
	}
	return cmd
}

// handleStringFilterKey handles keys in string filter mode. Esc clears the
// ACTIVE view's filter (raw + expr) and exits; Enter exits keeping the query;
// every other key live-reparses the active RawQuery (plan 021 WS6 / Codex #3).
func (b *BaseModel) handleStringFilterKey(msg tea.KeyPressMsg) (bool, tea.Cmd) {
	switch msg.String() {
	case "esc":
		b.mode = ModeNormal
		b.textInput.Blur()
		b.clearActiveFilter()
		b.updateViewport()
		return true, nil

	case "enter":
		// Keep the query already applied by live-reparse; just exit the bar.
		b.applyActiveFilterQuery(b.textInput.Value())
		b.mode = ModeNormal
		b.textInput.Blur()
		b.updateViewport()
		return true, nil
	}

	return true, b.applyStringFilterInput(msg)
}

// applyStringFilterInput feeds msg (a key press or a tea.PasteMsg) to the `s`
// bar and live-reparses the active filter.
func (b *BaseModel) applyStringFilterInput(msg tea.Msg) tea.Cmd {
	var cmd tea.Cmd
	b.textInput, cmd = b.textInput.Update(msg)
	b.applyActiveFilterQuery(b.textInput.Value())
	b.updateViewport()
	return cmd
}

// applyActiveFilterQuery sets the active view's RawQuery and live-reparses.
// On success LastGood updates; on ParseErr LastGood is retained so mid-typing
// invalid queries keep the prior filter applied.
func (b *BaseModel) applyActiveFilterQuery(q string) {
	switch b.viewMode {
	case ViewModeRequests, ViewModeRequestDetail:
		b.requestsFilter.RawQuery = q
		expr, err := ParseRequestsFilter(q)
		b.requestsFilter.ParseErr = err
		if err == nil {
			b.requestsFilter.LastGood = expr
		}
	default:
		b.logsFilter.RawQuery = q
		expr, err := ParseLogsFilter(q)
		b.logsFilter.ParseErr = err
		if err == nil {
			b.logsFilter.LastGood = expr
		}
	}
}

// clearActiveFilter clears the active view's filter state (Esc inside the s bar).
func (b *BaseModel) clearActiveFilter() {
	switch b.viewMode {
	case ViewModeRequests, ViewModeRequestDetail:
		b.requestsFilter = requestsFilterState{}
	default:
		b.logsFilter = logsFilterState{}
	}
}

// clearAllFilters clears both views' s-bar filters (normal-mode Esc).
func (b *BaseModel) clearAllFilters() {
	b.logsFilter = logsFilterState{}
	b.requestsFilter = requestsFilterState{}
}

// activeFilterRaw returns the active view's RawQuery (for status / seeding).
func (b *BaseModel) activeFilterRaw() string {
	if b.viewMode == ViewModeRequests || b.viewMode == ViewModeRequestDetail {
		return b.requestsFilter.RawQuery
	}
	return b.logsFilter.RawQuery
}

// activeSearchQuery returns the active view's committed `/` term — what `/`
// seeds its bar with (plan 030 WS4), mirroring activeFilterRaw for the `s` bar.
func (b *BaseModel) activeSearchQuery() string {
	if b.viewMode == ViewModeRequests || b.viewMode == ViewModeRequestDetail {
		return b.requestSearchQuery
	}
	return b.logSearchQuery
}

// activeFilterParseErr returns the active view's ParseErr.
func (b *BaseModel) activeFilterParseErr() error {
	if b.viewMode == ViewModeRequests || b.viewMode == ViewModeRequestDetail {
		return b.requestsFilter.ParseErr
	}
	return b.logsFilter.ParseErr
}

// setLogsFilterQuery is a test/helper path that applies a logs filter as if the
// s bar had accepted q (updates RawQuery + LastGood, clears ParseErr on success).
func (b *BaseModel) setLogsFilterQuery(q string) {
	b.logsFilter.RawQuery = q
	expr, err := ParseLogsFilter(q)
	b.logsFilter.ParseErr = err
	if err == nil {
		b.logsFilter.LastGood = expr
	}
}

// setRequestsFilterQuery is the requests-view counterpart of setLogsFilterQuery.
func (b *BaseModel) setRequestsFilterQuery(q string) {
	b.requestsFilter.RawQuery = q
	expr, err := ParseRequestsFilter(q)
	b.requestsFilter.ParseErr = err
	if err == nil {
		b.requestsFilter.LastGood = expr
	}
}

// handleHelpKey handles keys in help mode. ModeHelp captures all keys except
// ctrl+c (which quits globally before mode dispatch — plan 023 A3): scroll
// keys scroll; esc/?/q/enter close; anything else is swallowed. q closes help
// without quitting. Intentional divergence from strix (dismiss-on-any-key):
// ours stays scrollable.
func (b *BaseModel) handleHelpKey(msg tea.KeyPressMsg) bool {
	switch msg.String() {
	case "esc", "?", "q", "enter":
		b.exitHelp()
		return true
	case "j", "down":
		b.helpOffset++
	case "k", "up":
		b.helpOffset--
	case "pgdown":
		b.helpOffset += b.helpPageStep()
	case "pgup":
		b.helpOffset -= b.helpPageStep()
	case "g", "home":
		b.helpOffset = 0
	case "G", "end":
		b.helpOffset = b.helpMaxOffset()
	}
	b.clampHelpOffset()
	return true
}

// cycleTheme advances the active theme via the same path as the Theme menu
// (WS5 — one mutate+persist pair, no behavior duplication).
func (b *BaseModel) cycleTheme() tea.Cmd {
	return b.setThemeByName(nextThemeName(CurrentThemeName()))
}

// setThemeByName resolves name, installs the theme, persists, flashes, and
// re-renders. Canonical name and ResolveTheme warnings are surfaced in the
// status flash (WS2/WS5).
func (b *BaseModel) setThemeByName(name string) tea.Cmd {
	canonical, warnings := SetThemeByName(name)
	b.settings.Theme = canonical

	var msg footerMsg
	var class flashClass
	if err := SaveSettingsChanged(b.settings, settingTheme); err != nil {
		msg = footerError(formatSettingsSaveError(err))
		class = flashSettingsSave
	} else {
		msg = footerInfo(themeFlashMessage(canonical, warnings))
		class = flashTransient
	}
	applyTextInputTheme(&b.textInput)
	b.updateViewport()
	if b.mode == ModeHelp {
		b.refreshHelpMemo()
		b.clampHelpOffset()
	}
	return b.setStatusFlash(msg, class, statusFlashClearDelay)
}

func themeFlashMessage(canonical string, warnings []string) string {
	msg := "theme: " + canonical
	if len(warnings) > 0 {
		msg += " — " + warnings[0]
	}
	return msg
}

// setViewMode switches the active view and tears down detail state when leaving
// detail (Codex #4 — that cleanup lived only in the Esc branch before). Tab,
// menu radios, and Esc all route through here.
func (b *BaseModel) setViewMode(mode ViewMode) {
	if b.viewMode == mode {
		return
	}
	if b.viewMode == ViewModeRequestDetail && mode != ViewModeRequestDetail {
		b.selectedRequestID = ""
		b.requestDetail = nil
		b.detailError = nil
		b.detailRefreshFailed = false
		b.detailLoading = false
	}
	b.viewMode = mode
	// Relayout before updateViewport: requests header (C11) changes viewport
	// height/origin, and SetContent must see the post-switch geometry.
	b.relayout()
	b.updateViewport()
	if b.mode == ModeHelp {
		b.refreshHelpMemo()
		b.clampHelpOffset()
	}
}

// toggleFollow is the shared Follow toggle used by the F key and the View menu
// check (WS3 — no behavior duplication).
func (b *BaseModel) toggleFollow() {
	if b.viewMode == ViewModeRequests {
		b.followMode = !b.followMode
		if b.followMode {
			requests := b.filteredProxyRequests()
			b.setRequestCursor(requests, len(requests)-1)
		}
		b.updateViewport()
		return
	}
	b.followMode = !b.followMode
	if b.followMode {
		b.viewport.GotoBottom()
	}
}

// toggleProcessPanel flips settings.ProcessPanel, persists, and relayouts
// (viewport height changes by ±2 — plan 021 WS4 / Codex #8).
func (b *BaseModel) toggleProcessPanel() tea.Cmd {
	b.settings.ProcessPanel = !b.settings.ProcessPanel
	b.relayout()
	if err := SaveSettingsChanged(b.settings, settingViewProcessPanel); err != nil {
		return b.setStatusFlash(footerError(formatSettingsSaveError(err)), flashSettingsSave, statusFlashClearDelay)
	}
	return nil
}

// toggleTimestamps flips settings.Timestamps, persists, and re-renders (log
// lines are cached styled strings — plan 021 WS4).
func (b *BaseModel) toggleTimestamps() tea.Cmd {
	b.settings.Timestamps = !b.settings.Timestamps
	var cmd tea.Cmd
	if err := SaveSettingsChanged(b.settings, settingViewTimestamps); err != nil {
		cmd = b.setStatusFlash(footerError(formatSettingsSaveError(err)), flashSettingsSave, statusFlashClearDelay)
	}
	b.updateViewport()
	return cmd
}

// toggleWrap flips settings.Wrap, persists, and re-renders with DisplaySeq
// top-anchor preservation when not following (plan 021 WS4 / Codex #2).
func (b *BaseModel) toggleWrap() tea.Cmd {
	var anchorSeq int64
	if !b.followMode && b.viewMode == ViewModeLogs {
		anchorSeq = b.displaySeqAtYOffset(b.viewport.YOffset())
	}
	b.settings.Wrap = !b.settings.Wrap
	var cmd tea.Cmd
	if err := SaveSettingsChanged(b.settings, settingViewWrap); err != nil {
		cmd = b.setStatusFlash(footerError(formatSettingsSaveError(err)), flashSettingsSave, statusFlashClearDelay)
	}
	b.updateViewport()
	if b.viewMode == ViewModeLogs {
		if b.followMode {
			b.viewport.GotoBottom()
		} else if anchorSeq != 0 {
			if sp, ok := b.logRowSpans[anchorSeq]; ok {
				b.viewport.SetYOffset(sp.First)
			}
		}
	}
	return cmd
}

// displaySeqAtYOffset returns the DisplaySeq of the entry whose span contains
// display row y, or 0 when unknown (no spans / empty). Used as the wrap-toggle
// top anchor (Codex #2).
func (b *BaseModel) displaySeqAtYOffset(y int) int64 {
	for seq, sp := range b.logRowSpans {
		if y >= sp.First && y <= sp.Last {
			return seq
		}
	}
	return 0
}

// handleNavigationKey handles common navigation keys.
// Returns whether the key was handled and an optional command.
func (b *BaseModel) handleNavigationKey(msg tea.KeyPressMsg) (bool, tea.Cmd) {
	switch msg.String() {
	case "t":
		return true, b.cycleTheme()

	case "m":
		// Toggle menu bar visibility and persist (WS3).
		return true, b.toggleMenuBar()

	case "p":
		// Process panel visibility (WS4). Textinput modes never reach here
		// (Codex #4 routing); verified free in discovery.
		return true, b.toggleProcessPanel()

	case "T":
		// Timestamps in log lines (WS4). Distinct from `t` (theme cycle).
		return true, b.toggleTimestamps()

	case "w":
		// Soft-wrap log lines (WS4 / Codex #2).
		return true, b.toggleWrap()

	case "v":
		// Open the View menu when the bar is visible. `v` was free; Theme has
		// no mnemonic (`t` stays cycle — panel B1). Keyboard path to Theme:
		// open View then Right/Tab sibling-switch.
		if b.settings.MenuBar {
			b.openMenuFirst(MenuView)
		}
		return true, nil

	case "f":
		// Open the Filter menu when the bar is visible (WS8 / panel S3). Consumed
		// no-op when hidden; textinput modes never reach here (Codex #4).
		if b.settings.MenuBar {
			b.openMenuFirst(MenuFilter)
		}
		return true, nil

	case "tab":
		// Toggle between Logs and Requests views (only if not in detail view)
		switch b.viewMode {
		case ViewModeLogs:
			b.setViewMode(ViewModeRequests)
		case ViewModeRequests:
			b.setViewMode(ViewModeLogs)
		}
		// In detail view, tab does nothing
		return true, nil

	case "?":
		// Text modes never reach here (consume ? as text). Opens help from
		// Normal only; menu-open ? is special-cased in handleMenuKey (WS4).
		b.enterHelp()
		return true, nil

	case "/":
		if b.viewMode != ViewModeRequestDetail {
			// ORDER IS LOAD-BEARING (plan 030 WS1/WS4): capture the origin, then
			// seed, then apply. The search is live from here on and the seed
			// applies ITSELF — an origin captured after that apply would be the
			// seed's landing rather than the pre-search position, and every
			// later keystroke would seek from there.
			b.captureSearchSession()
			b.mode = ModeSearch
			seed := b.activeSearchQuery()
			b.textInput.SetValue(seed)
			b.textInput.CursorEnd()
			b.textInput.Focus()
			if seed != "" {
				// Reopening shows the seeded term's live state at once. The seek
				// is at-or-after an origin that INCLUDES any cursor the term
				// parked, so reopening over a match lands back on it and the view
				// does not move. It can move when the prior search ended
				// no-match: that cleared the cursor, so this seeks from the
				// viewport instead and entries streamed in since may now match —
				// accepted, and arguably what the user wants to see.
				b.liveApplySearch(seed)
			}
			// An empty seed applies nothing at all: no render, no cursor touch —
			// opening a fresh bar must be visually inert.
		}
		return true, nil

	case "s":
		if b.viewMode != ViewModeRequestDetail {
			b.mode = ModeStringFilter
			// Seed from the active view's RawQuery so edits resume mid-query
			// (plan 021 WS6 / Codex #3).
			b.textInput.SetValue(b.activeFilterRaw())
			b.textInput.Focus()
		}
		return true, nil

	case "n", "N":
		// Search navigation: n jumps to the next match strictly after the
		// cursor, N to the previous, both wrapping. Handled in the requests view
		// (D13) and the logs view (D8); a no-op query in either view leaves the
		// cursor put. Unhandled in the detail view.
		dir := 1
		if msg.String() == "N" {
			dir = -1
		}
		switch b.viewMode {
		case ViewModeRequests:
			b.cycleRequestSearchMatch(dir)
			b.updateViewport()
			return true, nil
		case ViewModeLogs:
			// One-shot scroll to the landed match, after the re-render (updateViewport
			// deliberately never scrolls the logs viewport — see seekLogSearchMatch).
			b.seekLogSearchMatch(dir)
			b.updateViewport()
			b.ensureLogCursorVisible()
			return true, nil
		}
		return false, nil

	case "1", "2", "3", "4", "5", "6", "7", "8", "9":
		// Solo process in logs view only (1-9 keys do nothing in requests view)
		if b.viewMode == ViewModeLogs {
			idx := int(msg.String()[0] - '1')
			if idx < len(b.processes) {
				name := b.processes[idx].Name
				if b.soloProcess == name {
					// Toggle off
					b.soloProcess = ""
				} else {
					b.soloProcess = name
				}
				b.updateViewport()
			}
		}
		return true, nil

	case "esc":
		// In detail view, go back to requests list (via setViewMode so detail
		// teardown lives in one place — Codex #4).
		if b.viewMode == ViewModeRequestDetail {
			b.setViewMode(ViewModeRequests)
			return true, nil
		}
		// Clear both views' filters and both views' search queries (D13/D8,
		// Codex #3). Resetting the logs cursor to the no-cursor sentinel makes
		// the next `/` seed its origin from the viewport again rather than the
		// stale prior match.
		b.soloProcess = ""
		b.clearAllFilters()
		b.requestSearchQuery = ""
		b.logSearchQuery = ""
		b.logCursorSeq = 0
		b.logCursorIdx = -1
		b.updateViewport()
		return true, nil

	case "up", "k":
		if b.viewMode == ViewModeRequests {
			b.moveRequestCursor(-1)
			return true, nil
		}
		b.viewport.ScrollUp(1)
		b.followMode = false
		return true, nil

	case "down", "j":
		if b.viewMode == ViewModeRequests {
			b.moveRequestCursor(1)
			return true, nil
		}
		b.viewport.ScrollDown(1)
		return true, nil

	case "pgup":
		if b.viewMode == ViewModeRequests {
			b.moveRequestCursor(-b.halfPageStep())
			return true, nil
		}
		b.viewport.HalfPageUp()
		b.followMode = false
		return true, nil

	case "pgdown":
		if b.viewMode == ViewModeRequests {
			b.moveRequestCursor(b.halfPageStep())
			return true, nil
		}
		b.viewport.HalfPageDown()
		return true, nil

	case "home", "g":
		if b.viewMode == ViewModeRequests {
			requests := b.filteredProxyRequests()
			b.setRequestCursor(requests, 0)
			b.followMode = false
			b.updateViewport()
			return true, nil
		}
		b.viewport.GotoTop()
		b.followMode = false
		return true, nil

	case "end", "G":
		if b.viewMode == ViewModeRequests {
			requests := b.filteredProxyRequests()
			b.followMode = true
			b.setRequestCursor(requests, len(requests)-1)
			b.updateViewport()
			return true, nil
		}
		b.viewport.GotoBottom()
		b.followMode = true
		return true, nil

	case "F":
		b.toggleFollow()
		return true, nil
	}

	return false, nil
}

// moveRequestCursor moves the requests-view cursor by delta rows (negative =
// up, positive = down) through the sole mutator, then re-renders. The follow
// rule is sign-driven and matches the per-key semantics exactly: upward
// movement (k/pgup) disengages follow, while downward movement (j/pgdown)
// re-engages follow only when the cursor lands on the last (newest) row — the
// cursor analog of "scrolled back to the bottom".
func (b *BaseModel) moveRequestCursor(delta int) {
	requests := b.filteredProxyRequests()
	b.setRequestCursor(requests, b.cursorIdx+delta)
	if delta < 0 {
		b.followMode = false
	} else if len(requests) > 0 && b.cursorIdx == len(requests)-1 {
		b.followMode = true
	}
	b.updateViewport()
}

// halfPageStep is the cursor step for pgup/pgdown in the requests view: half a
// viewport page, matching the logs view's HalfView semantics, and never less
// than one row so paging always makes progress on a tiny viewport.
func (b *BaseModel) halfPageStep() int {
	step := b.viewport.Height() / 2
	if step < 1 {
		step = 1
	}
	return step
}

// requestMatchesSearch reports whether a request matches the requests-view `/`
// query: a case-insensitive substring over the text of currently visible
// columns only (plan 023 B7). URL is always searchable; copy keys are
// unaffected by column visibility.
func (b *BaseModel) requestMatchesSearch(req proxy.RequestRecord, query string) bool {
	cols := b.settings.RequestsColumns
	if cols.Time && containsIgnoreCase(req.Timestamp.Format("15:04:05"), query) {
		return true
	}
	if cols.Host && containsIgnoreCase(req.Subdomain, query) {
		return true
	}
	if cols.Method && containsIgnoreCase(req.Method, query) {
		return true
	}
	if cols.Status && containsIgnoreCase(fmt.Sprintf("%d", req.StatusCode), query) {
		return true
	}
	if cols.Duration && containsIgnoreCase(requestDurationSearchText(req, b.requestIsStale(req)), query) {
		return true
	}
	if cols.ID && containsIgnoreCase(strings.TrimSpace(shortRequestID(req.ID)), query) {
		return true
	}
	return containsIgnoreCase(req.URL, query)
}

// requestDurationSearchText is the plain duration-column text used by `/`
// search (mirrors formatProxyRequest glyphs without padding/styles).
func requestDurationSearchText(req proxy.RequestRecord, stale bool) string {
	durationMs := req.Duration.Milliseconds()
	switch {
	case stale:
		return "stale?"
	case req.InFlight:
		return "...ms"
	case durationMs > 9999:
		return "9999+ms"
	default:
		return fmt.Sprintf("%dms", durationMs)
	}
}

// cycleRequestSearchMatch moves the cursor to the next (dir +1) or previous
// (dir -1) matching row STRICTLY past the current cursor, wrapping (D13).
func (b *BaseModel) cycleRequestSearchMatch(dir int) {
	b.seekRequestSearchMatch(dir)
}

// seekRequestSearchMatch scans the filtered list for a matching row and moves
// the cursor to it, starting from the CURSOR (the n/N origin). dir 0 =
// at-or-after the cursor, dir +1/-1 = strictly next/previous. Derived at
// keypress time — no match list is ever stored (D13).
func (b *BaseModel) seekRequestSearchMatch(dir int) {
	if b.requestSearchQuery == "" {
		return
	}
	requests := b.filteredProxyRequests()
	if len(requests) == 0 {
		return
	}
	b.seekRequestSearchMatchFrom(requests, b.cursorIdx, dir)
}

// seekRequestSearchMatchFrom is seekRequestSearchMatch's scan with an EXPLICIT
// start index — live search (plan 030) seeks from the session origin, so a
// second keystroke does not start where the first one landed.
//
// dir 0 is at-or-after start, wrapping, and includes start's own row: a fresh
// search may already sit on the best match; n advances (D12). No-op when the
// query is empty or nothing matches (cursor unmoved). A match disengages follow
// so the jump sticks (resolveRequestCursor would otherwise re-pin to the newest
// row); it never RE-engages follow — a search jump is positioning, not scrolling
// intent (D13).
func (b *BaseModel) seekRequestSearchMatchFrom(requests []proxy.RequestRecord, start, dir int) {
	if b.requestSearchQuery == "" {
		return
	}
	n := len(requests)
	if n == 0 {
		return
	}
	start = clampIndex(start, n)
	if dir == 0 {
		// At-or-after: offsets 0..n-1 forward, cursor row first.
		for i := 0; i < n; i++ {
			idx := (start + i) % n
			if b.requestMatchesSearch(requests[idx], b.requestSearchQuery) {
				b.landSearchJump(requests, idx, n)
				return
			}
		}
		return
	}
	// Strictly past the cursor: offsets 1..n-1 in dir, wrapping. The cursor's
	// own row is never revisited, so n/N are no-ops when it is the sole match.
	for i := 1; i < n; i++ {
		idx := ((start+dir*i)%n + n) % n
		if b.requestMatchesSearch(requests[idx], b.requestSearchQuery) {
			b.landSearchJump(requests, idx, n)
			return
		}
	}
}

// landSearchJump places the cursor on a search match. Follow mode is
// disengaged only when the jump moves the cursor off the newest row — a jump
// must stick against follow's pin-to-newest, but a match landing ON the
// newest row leaves follow untouched (never re-engaged either; search jumps
// are positioning, not scrolling intent).
func (b *BaseModel) landSearchJump(requests []proxy.RequestRecord, idx, n int) {
	if idx != n-1 {
		b.followMode = false
	}
	b.setRequestCursor(requests, idx)
}

// requestSearchMatchInfo derives the status-bar match indicator for the current
// requestSearchQuery over requests (the filtered list): total match count, and
// the cursor's 1-based position among matches (0 when the cursor is not on a
// match). Never stored — recomputed for the status bar (D13). requests is
// passed in rather than recomputed here so statusBar can share a single
// filteredProxyRequests() scan with the visible/total count.
func (b *BaseModel) requestSearchMatchInfo(requests []proxy.RequestRecord) (position, total int) {
	if b.requestSearchQuery == "" {
		return 0, 0
	}
	for i, req := range requests {
		if b.requestMatchesSearch(req, b.requestSearchQuery) {
			total++
			if i == b.cursorIdx {
				position = total
			}
		}
	}
	return position, total
}

// logMatchesSearch reports whether a log line matches the logs-view `/` query:
// a case-insensitive substring over the line text (D8).
func logMatchesSearch(entry domain.LogEntry, query string) bool {
	return containsIgnoreCase(entry.Line, query)
}

// seekLogSearchMatch scans the filtered log entries for a matching line and
// moves the logs cursor to it. dir 0 = at-or-after the origin (the `/`-commit
// jump, includes the origin row); dir +1/-1 = strictly next/previous (n/N),
// wrapping. Mirrors seekRequestSearchMatch: derived at keypress time, no match
// list is ever stored (D8).
func (b *BaseModel) seekLogSearchMatch(dir int) {
	if b.logSearchQuery == "" {
		return
	}
	entries := b.filteredEntries()
	b.seekLogSearchMatchFrom(entries, b.logSearchOriginIdx(entries), dir)
}

// seekLogSearchMatchFrom is seekLogSearchMatch's scan with an EXPLICIT start
// index. Live search (plan 030) seeks from the session origin rather than from
// the parked cursor, so a second keystroke does not start where the first one
// landed; the n/N path keeps the cursor-derived origin. It owns the empty-list
// and empty-query guards for both paths, so start may be any int (it is clamped
// here) and callers need not pre-check the slice.
func (b *BaseModel) seekLogSearchMatchFrom(entries []domain.LogEntry, start, dir int) {
	n := len(entries)
	if b.logSearchQuery == "" || n == 0 {
		return
	}
	start = clampIndex(start, n)
	if dir == 0 {
		// At-or-after: offsets 0..n-1 forward, origin row first.
		for i := 0; i < n; i++ {
			idx := (start + i) % n
			if logMatchesSearch(entries[idx], b.logSearchQuery) {
				b.landLogSearchJump(entries, idx, n)
				return
			}
		}
		// No match: clear any cursor a PRIOR search left, so a stale ❯ marker
		// doesn't linger on a non-matching row while the status shows "(0 matches)"
		// (CodeRabbit). setLogCursor(nil, ...) resets to the no-cursor sentinel.
		b.setLogCursor(nil, 0)
		return
	}
	// Strictly past the cursor: offsets 1..n-1 in dir, wrapping. The origin row
	// is never revisited, so n/N are no-ops when it is the sole match.
	for i := 1; i < n; i++ {
		idx := ((start+dir*i)%n + n) % n
		if logMatchesSearch(entries[idx], b.logSearchQuery) {
			b.landLogSearchJump(entries, idx, n)
			return
		}
	}
}

// logSearchOriginIdx returns the index in entries from which a seek should
// begin. With a cursor already anchored (logCursorSeq set), it re-resolves that
// DisplaySeq to its current index — surviving the eviction ring — and clamps the
// last-known index when the anchored line has been evicted. On the FIRST search
// (no cursor yet), it seeds from what the user is looking at: the newest row
// under follow, else the top visible row derived from the viewport offset, so
// `/` searches from the region on screen (D8).
func (b *BaseModel) logSearchOriginIdx(entries []domain.LogEntry) int {
	n := len(entries)
	if b.logCursorSeq != 0 {
		return logIndexForSeq(entries, b.logCursorSeq, b.logCursorIdx)
	}
	if b.followMode {
		return n - 1
	}
	// YOffset is a display row, not an entry index — translate through spans
	// (Codex #2). When wrap is off spans are identity, so this matches the
	// pre-C4 clampIndex(YOffset, n) behavior.
	return b.entryIndexContainingRow(entries, b.viewport.YOffset())
}

// entryIndexContainingRow returns the filtered-list index of the entry whose
// display-row span contains row. Falls back to clamping row as an entry index
// when spans are missing (should not happen after updateViewport).
func (b *BaseModel) entryIndexContainingRow(entries []domain.LogEntry, row int) int {
	n := len(entries)
	if n == 0 {
		return 0
	}
	for i, e := range entries {
		sp, ok := b.logRowSpans[e.DisplaySeq]
		if !ok {
			continue
		}
		if row >= sp.First && row <= sp.Last {
			return i
		}
	}
	return clampIndex(row, n)
}

// logIndexForSeq resolves a DisplaySeq to its current index in entries — the
// anchor surviving the eviction ring — and falls back to the clamped last-known
// index when the line itself has been evicted. That fallback is bounded DRIFT,
// not a position: it keeps the LIVE cursor in range (its only requirement) and
// is wrong for a press-time anchor, which must resolve to the oldest retained
// line instead (see sessionLogOriginIdx). An empty list yields 0, which every
// caller feeds to setLogCursor, i.e. the no-cursor sentinel.
func logIndexForSeq(entries []domain.LogEntry, seq int64, fallbackIdx int) int {
	n := len(entries)
	if n == 0 {
		return 0
	}
	if i := entryIndexOfSeq(entries, seq); i >= 0 {
		return i
	}
	return clampIndex(fallbackIdx, n)
}

// entryIndexOfSeq returns the index of the entry stamped with seq, or -1 when
// that line is no longer retained. Callers that have a fallback index want
// logIndexForSeq; this raw form is for the ones that must distinguish "evicted".
func entryIndexOfSeq(entries []domain.LogEntry, seq int64) int {
	for i, e := range entries {
		if e.DisplaySeq == seq {
			return i
		}
	}
	return -1
}

// clampIndex clamps idx into [0, n-1] for a non-empty n (callers guard n > 0).
func clampIndex(idx, n int) int {
	if idx < 0 {
		return 0
	}
	if idx > n-1 {
		return n - 1
	}
	return idx
}

// landLogSearchJump places the logs cursor on a search match. Mirrors
// landSearchJump: follow is disengaged only when the jump moves the cursor off
// the newest row — a jump must stick against resolveLogCursor's pin-to-newest
// and handleLogEntry's auto-GotoBottom, but a match landing ON the newest row
// leaves follow untouched (never re-engaged; a search jump is positioning, not
// scrolling intent).
func (b *BaseModel) landLogSearchJump(entries []domain.LogEntry, idx, n int) {
	if idx != n-1 {
		b.followMode = false
	}
	b.setLogCursor(entries, idx)
}

// setLogCursor is the SOLE mutator of the logs-view search cursor. It clamps
// idx into [0, len(entries)-1] and updates logCursorIdx and logCursorSeq
// together so the pair can never disagree; an empty list resets to the
// no-cursor sentinel (logCursorIdx -1, logCursorSeq 0). Mirrors setRequestCursor.
func (b *BaseModel) setLogCursor(entries []domain.LogEntry, idx int) {
	if len(entries) == 0 {
		b.logCursorIdx = -1
		b.logCursorSeq = 0
		return
	}
	idx = clampIndex(idx, len(entries))
	b.logCursorIdx = idx
	b.logCursorSeq = entries[idx].DisplaySeq
}

// resolveLogCursor re-anchors the logs search cursor against the current
// filtered list at render time (called from updateViewport only while a search
// is active), so the row marker stays on the searched-to line as entries stream
// in and the eviction ring shifts indices. Mirrors resolveRequestCursor but
// anchors by DisplaySeq (logs have no ID) and NEVER scrolls — the logs viewport scroll
// stays owned by j/k, follow, and the one-shot ensureLogCursorVisible.
//
// Unlike the requests cursor (which always exists), the logs cursor is
// search-scoped: logCursorSeq 0 means no jump has landed (fresh search with no
// match, or a cleared one), so there is NO marker — we return the sentinel
// rather than manufacturing a row-0 cursor. Precedence when a cursor DOES exist:
//   - follow mode pins the cursor to the newest (last) row;
//   - else if logCursorSeq is still present, its current index;
//   - else the stale logCursorIdx is clamped and re-anchored (line evicted).
func (b *BaseModel) resolveLogCursor(entries []domain.LogEntry) {
	if b.logCursorSeq == 0 {
		b.logCursorIdx = -1 // no active cursor: sentinel, no marker
		return
	}
	if len(entries) == 0 {
		b.setLogCursor(entries, 0) // resets to the no-cursor sentinel
		return
	}
	if b.followMode {
		b.setLogCursor(entries, len(entries)-1)
		return
	}
	// Present: its current index; evicted: the clamped last-known index.
	b.setLogCursor(entries, logIndexForSeq(entries, b.logCursorSeq, b.logCursorIdx))
}

// ensureLogCursorVisible scrolls the logs viewport the minimum amount needed to
// bring the cursor entry's display-row span on-screen. Called ONLY from the
// /,n,N handlers as a one-shot (mirrors ensureCursorVisible but is deliberately
// NOT wired into updateViewport, so streaming re-renders and free j/k scroll
// are never yanked). Translates through logRowSpans (Codex #2 / adversarial B3).
func (b *BaseModel) ensureLogCursorVisible() {
	if b.logCursorIdx < 0 {
		return // no-cursor sentinel (empty list or no active search)
	}
	// A grown viewport (or shrunk list) can leave YOffset past the last valid
	// offset. Reclamp before the minimal-scroll branches.
	if maxOffset := b.viewport.TotalLineCount() - b.viewport.Height(); b.viewport.YOffset() > maxOffset {
		b.viewport.SetYOffset(max(0, maxOffset))
	}
	sp, ok := b.logRowSpans[b.logCursorSeq]
	if !ok {
		// Spans missing (should not happen after updateViewport): fall back to
		// the pre-C4 1-entry==1-row math.
		if b.logCursorIdx < b.viewport.YOffset() {
			b.viewport.SetYOffset(b.logCursorIdx)
		} else if b.logCursorIdx >= b.viewport.YOffset()+b.viewport.Height() {
			b.viewport.SetYOffset(b.logCursorIdx - b.viewport.Height() + 1)
		}
		return
	}
	if sp.Last < b.viewport.YOffset() {
		b.viewport.SetYOffset(sp.First)
	} else if sp.First >= b.viewport.YOffset()+b.viewport.Height() {
		// A wrapped entry taller than the viewport must anchor at its START
		// (the match/cursor row) — aligning the tail would scroll the cursor
		// itself off-screen (CodeRabbit PR #102).
		if sp.Last-sp.First+1 >= b.viewport.Height() {
			b.viewport.SetYOffset(sp.First)
		} else {
			b.viewport.SetYOffset(sp.Last - b.viewport.Height() + 1)
		}
	}
}

// logSearchMatchInfo derives the status-bar match indicator for the current
// logSearchQuery over entries (the filtered list): total match count and the
// cursor's 1-based position among matches (0 when the cursor is off any match).
// Mirrors requestSearchMatchInfo; entries is passed in so statusBar shares one
// filteredEntries() scan with the visible/total count (D10).
func (b *BaseModel) logSearchMatchInfo(entries []domain.LogEntry) (position, total int) {
	if b.logSearchQuery == "" {
		return 0, 0
	}
	for i, entry := range entries {
		if logMatchesSearch(entry, b.logSearchQuery) {
			total++
			if i == b.logCursorIdx {
				position = total
			}
		}
	}
	return position, total
}

// nearBottomThreshold is the scroll percentage (0.0-1.0) at which we consider
// the viewport to be "near" the bottom for auto-follow purposes.
const nearBottomThreshold = 0.98

// isNearBottom checks if the viewport is at or near the bottom
func (b *BaseModel) isNearBottom() bool {
	if b.viewport.AtBottom() {
		return true
	}
	return b.viewport.ScrollPercent() >= nearBottomThreshold
}

// setRequestCursor is the SOLE mutator of the requests-view cursor. It clamps
// idx into [0, len(requests)-1] and updates cursorIdx and cursorID together so
// the pair can never disagree; an empty list resets to the no-cursor sentinel
// (cursorIdx -1, cursorID ""). Every mover — nav keys and resolveRequestCursor —
// goes through here.
func (b *BaseModel) setRequestCursor(requests []proxy.RequestRecord, idx int) {
	if len(requests) == 0 {
		b.cursorIdx = -1
		b.cursorID = ""
		return
	}
	if idx < 0 {
		idx = 0
	}
	if idx > len(requests)-1 {
		idx = len(requests) - 1
	}
	b.cursorIdx = idx
	b.cursorID = requests[idx].ID
}

// requestIndexOfID returns the index of the record carrying id, or -1 when that
// row is no longer in the list (trimmed, or filtered out). "" is the no-cursor
// sentinel — never a real ID — and reports -1 like any other absent row.
func requestIndexOfID(requests []proxy.RequestRecord, id string) int {
	if id == "" {
		return -1
	}
	for i, req := range requests {
		if req.ID == id {
			return i
		}
	}
	return -1
}

// resolveRequestCursor re-anchors the cursor against the current filtered list
// at the render choke point, so every mutation source (upsert, append+trim,
// live filter keystrokes, esc clear, follow toggles, view transitions) lands
// with a coherent cursor. Precedence:
//   - follow mode pins the cursor to the newest (last) row;
//   - else if cursorID is still present, its current index (in-place upserts and
//     appends never move the cursor off its row);
//   - else the stale cursorIdx is clamped and re-anchored to whatever row now
//     sits at that index (trim/filter removed the old row; empty→non-empty with
//     follow off lands on row 0).
func (b *BaseModel) resolveRequestCursor(requests []proxy.RequestRecord) {
	b.anchorRequestCursor(requests, b.cursorID, b.cursorIdx)
}

// anchorRequestCursor is the cursor-anchoring rule itself, applied to an
// (id, idx) pair: follow first, then the ID if that row is still present, then
// the clamped last-known index. Shared by the render-time resolve (the live
// cursor) and the `/` session restore (the press-time origin), which differ only
// in whose identity they anchor on.
func (b *BaseModel) anchorRequestCursor(requests []proxy.RequestRecord, id string, idx int) {
	if len(requests) == 0 {
		b.setRequestCursor(requests, 0) // resets to the no-cursor sentinel
		return
	}
	if b.followMode {
		b.setRequestCursor(requests, len(requests)-1)
		return
	}
	if i := requestIndexOfID(requests, id); i >= 0 {
		b.setRequestCursor(requests, i)
		return
	}
	// Row gone (filtered/trimmed away) or first anchor with follow off: clamp
	// the last-known index and re-anchor to the row now there.
	b.setRequestCursor(requests, idx)
}

// ensureCursorVisible scrolls the viewport the minimum amount needed to bring
// the cursor row on-screen. Called from updateViewport (the SetContent choke
// point) so the marker is visible after EVERY transition — tab-in from a
// scrolled logs view, resize, append/trim, filter edit, detail-return — not
// just after a keypress.
func (b *BaseModel) ensureCursorVisible() {
	if b.cursorIdx < 0 {
		return // no-cursor sentinel (empty list)
	}
	// A grown viewport (or shrunk list) can leave YOffset past the last valid
	// offset — the cursor then sits "in range" of a window that shows blank
	// overscroll. Reclamp before the minimal-scroll branches.
	if maxOffset := b.viewport.TotalLineCount() - b.viewport.Height(); b.viewport.YOffset() > maxOffset {
		b.viewport.SetYOffset(max(0, maxOffset))
	}
	if b.cursorIdx < b.viewport.YOffset() {
		b.viewport.SetYOffset(b.cursorIdx)
	} else if b.cursorIdx >= b.viewport.YOffset()+b.viewport.Height() {
		b.viewport.SetYOffset(b.cursorIdx - b.viewport.Height() + 1)
	}
}

// clampViewportToContent pulls the viewport back when a content replacement
// left the scroll offset past the end — a capture-disabled final detail can be
// SHORTER than the in-flight view it replaces (the in-flight note vanishes and
// no body sections take its place), stranding a bottom-scrolled reader on
// blank overscroll.
func (b *BaseModel) clampViewportToContent() {
	if maxOffset := b.viewport.TotalLineCount() - b.viewport.Height(); b.viewport.YOffset() > maxOffset {
		b.viewport.SetYOffset(max(0, maxOffset))
	}
}

// requestsEmptyHint explains an empty requests pane. The pane being empty is
// almost never the interesting fact — WHY it is empty is — and every answer
// here is either actionable or a promise the session can actually keep.
//
// Priority matters. An active filter wins outright: the user narrowed the list
// themselves, so reporting the project's proxy configuration would be answering
// a question nobody asked (and a filter can hide requests that plainly exist).
// Below that, "no proxy" outranks the capture note, because capture is
// meaningless without a proxy to capture from.
//
// EVERY BRANCH IS A TRUTH CLAIM, and getting one wrong is the bug this exists
// to fix (#92), so two of them are worded carefully:
//
//   - The no-proxy branch says "no proxy running", not "no proxy configured".
//     It fires for three different states — no proxy: block at all, one that is
//     `enabled: false`, and `--no-proxy` on the command line — and only the
//     first is fixed by adding a block. What is true in all three is that this
//     SESSION has no proxy, so that is what it says.
//   - Capture being off does NOT keep this list empty. Both proxy paths still
//     publish a metadata-only record when capture is disabled (see the brw
//     branch in internal/proxy/proxy.go, which Upserts with nil details), so
//     rows DO arrive — they simply carry no headers or bodies. Saying "capture
//     is disabled" on its own would imply nothing will ever show up, which is
//     the same class of untruth as the unconditional hint this replaced. So the
//     branch keeps the promise of traffic and qualifies what will land.
func (b *BaseModel) requestsEmptyHint() string {
	switch {
	case !b.requestsFilter.LastGood.IsEmpty():
		return "No lines match " + b.requestsFilter.LastGood.Serialize()
	case !b.proxyConfigured:
		return "No proxy running — enable a proxy: block in prox.yaml to capture requests"
	case !b.captureEnabled:
		return "No requests yet — capture is off, so rows will show metadata only"
	default:
		return "No requests yet — traffic through the proxy appears here"
	}
}

// updateViewport updates the viewport content
func (b *BaseModel) updateViewport() {
	var lines []string

	switch b.viewMode {
	case ViewModeRequestDetail:
		b.logRowSpans = nil
		lines = b.formatRequestDetail()
	case ViewModeRequests:
		b.logRowSpans = nil
		requests := b.filteredProxyRequests()
		// Resolve the cursor against the just-computed filtered list BEFORE
		// formatting so the marker (baked into content below) and the scroll
		// invariant agree within this single render (D6/D8).
		b.resolveRequestCursor(requests)
		if len(requests) == 0 {
			hint := b.requestsEmptyHint()
			lines = centeredHint(hint, styles.Dim, b.viewport.Width(), b.viewport.Height())
		} else {
			for i, req := range requests {
				// Prefix the cursor row with a styled marker and every other row
				// with two spaces so columns stay aligned (D10). FullFill
				// cursor rows rebuild segments with SelectionBG (plan 023 E1).
				selected := i == b.cursorIdx
				var line string
				withSelectionStyles(selected, func() {
					marker := styles.Base.Render("  ")
					if selected {
						marker = styles.Cursor.Render("❯ ")
					}
					line = marker + b.formatProxyRequest(req)
				})
				lines = append(lines, line)
			}
		}
	default: // ViewModeLogs
		entries := b.filteredEntries()
		if len(entries) == 0 {
			b.logRowSpans = nil
			hint := "No log output yet"
			if !b.logsFilter.LastGood.IsEmpty() {
				hint = "No lines match " + b.logsFilter.LastGood.Serialize()
			}
			lines = centeredHint(hint, styles.Dim, b.viewport.Width(), b.viewport.Height())
			break
		}
		// A `/`-search adds a cursor row marker (mirroring the requests block).
		// Resolve the Seq-anchored cursor against the just-computed list BEFORE
		// formatting so the marker index and formatLogEntry's inline highlight
		// agree within this single render. No cursor/marker without a search:
		// the marker prefix would otherwise shift every log line for no reason.
		searching := b.logSearchQuery != ""
		if searching {
			b.resolveLogCursor(entries)
		}
		// Rebuild DisplaySeq→row spans every render (Codex #2). Wrap is isolated
		// so the no-wrap path stays byte-identical to pre-C4.
		b.logRowSpans = make(map[int64]logRowSpan, len(entries))
		row := 0
		wrapOn := b.settings.Wrap
		wrapWidth := b.viewport.Width()
		for i, entry := range entries {
			selected := searching && i == b.logCursorIdx
			var line string
			var parts []string
			withSelectionStyles(selected, func() {
				line = b.formatLogEntry(entry)
				if searching {
					marker := styles.Base.Render("  ")
					if selected {
						marker = styles.Cursor.Render("❯ ")
					}
					line = marker + line
				}
				if wrapOn && wrapWidth > 0 {
					// Hang-indent continuations (plan 024 F5): wrap CONTENT at
					// logContentWidth (same P3 width chain as the first row) and
					// prepend Base-painted prefix-width spaces so the
					// timestamp/process gutter is preserved. Runs inside
					// withSelectionStyles so fillPad carries SelectionBG on the
					// band. Span math uses the same parts slice.
					contentW := b.logContentWidth(entry)
					prefixW := wrapWidth - contentW
					if prefixW < 0 {
						prefixW = 0
					}
					totalW := ansi.StringWidth(line)
					prefix := ansi.Cut(line, 0, prefixW)
					content := ansi.Cut(line, prefixW, totalW)
					parts = hangIndentWrap(prefix, content, contentW, wrapWidth, prefixW)
				}
			})
			if wrapOn && wrapWidth > 0 {
				first := row
				for _, p := range parts {
					lines = append(lines, p)
					row++
				}
				b.logRowSpans[entry.DisplaySeq] = logRowSpan{First: first, Last: row - 1}
			} else {
				lines = append(lines, line)
				b.logRowSpans[entry.DisplaySeq] = logRowSpan{First: row, Last: row}
				row++
			}
		}
	}

	content := strings.Join(lines, "\n")
	b.viewport.SetContent(content)

	// Cursor visibility invariant for the requests view (D7). Runs after
	// SetContent so the marker is on-screen after every transition, not just
	// keypresses. Follow mode overrides to the bottom.
	//
	// Logs follow also GotoBottoms here (Codex #2): pre-C4 this was requests-
	// only and renderAfterLogEntries covered live arrivals, but wrap makes the
	// gap visible — SetContent can leave YOffset off the true bottom.
	switch b.viewMode {
	case ViewModeRequests:
		if b.followMode {
			b.viewport.GotoBottom()
		} else {
			b.ensureCursorVisible()
		}
	case ViewModeLogs:
		if b.followMode {
			b.viewport.GotoBottom()
		}
	}
}

// renderDetailFromTop re-renders the viewport and scrolls it to the top. It is
// the shared tail of both models' Enter-into-detail transitions: a detail
// opened from deep in the list would otherwise inherit the list's YOffset. The
// GotoTop must follow updateViewport (the detail-view render deliberately never
// touches YOffset) and must stay out of updateViewport itself, which also runs
// on background arrivals where re-scrolling would yank the reader.
func (b *BaseModel) renderDetailFromTop() {
	b.updateViewport()
	b.viewport.GotoTop()
}

// formatRequestDetail formats the request detail view
func (b *BaseModel) formatRequestDetail() []string {
	var lines []string

	if b.detailLoading {
		lines = append(lines, styles.Base.Render("Loading request details..."))
		return lines
	}

	if b.detailError != nil {
		lines = append(lines, styles.Err.Render("Error: "+b.detailError.Error()))
		return lines
	}

	if b.requestDetail == nil {
		lines = append(lines, styles.Base.Render("No request selected"))
		return lines
	}

	d := b.requestDetail

	// Title: t.Title+bold (plan 023 B6 — was Header band misuse).
	lines = append(lines, styles.DetailTitle.Render(fmt.Sprintf("Request: %s", d.ID)))
	lines = append(lines, "")
	lines = append(lines, styles.Bold.Render(d.Method)+styles.Base.Render(" ")+styles.Base.Render(d.URL))
	lines = append(lines, styles.Base.Render(fmt.Sprintf("  Time:     %s", d.Timestamp)))
	lines = append(lines, styles.Base.Render(fmt.Sprintf("  Status:   %d", d.StatusCode)))
	switch {
	case d.InFlight && d.Stale:
		lines = append(lines, styles.Base.Render("  Duration: (in flight, stale?)"))
	case d.InFlight:
		lines = append(lines, styles.Base.Render("  Duration: (in flight)"))
	default:
		lines = append(lines, styles.Base.Render(fmt.Sprintf("  Duration: %dms", d.DurationMs)))
	}
	lines = append(lines, styles.Base.Render(fmt.Sprintf("  Remote:   %s", d.RemoteAddr)))

	// Details arrive only on completion: an in-flight record is guaranteed
	// nil Details (see proxy.RequestRecord.InFlight), so it never has
	// headers/bodies to render here. That's expected, not a "capture
	// disabled" state, so it gets its own note instead of silently
	// rendering nothing.
	if d.InFlight {
		lines = append(lines, "")
		switch {
		case b.detailRefreshFailed:
			// A live-refresh attempt (attach mode — D16) failed while this
			// in-flight snapshot was on screen: say so instead of silently
			// re-promising details that may never arrive automatically.
			lines = append(lines, styles.Dim.Render("(live refresh failed — press esc and re-enter to reload)"))
		case d.Stale:
			// D8, #53: the completion event may have been lost — the true
			// outcome is unknown, not necessarily broken (long-lived
			// streams/transfers can legitimately still be live here).
			lines = append(lines, styles.Dim.Render("(request in flight, stale? — the completion event may have been lost; true outcome unknown)"))
		default:
			lines = append(lines, styles.Dim.Render("(request in flight — details arrive on completion)"))
		}
	} else if !b.captureEnabled {
		// Capture off: this record is a completed request whose details were
		// never recorded, so every section below renders nothing
		// (renderBodySection returns nil for an absent body). Without this note
		// the detail view is silently, unexplainably bare.
		//
		// It says "details", not "bodies": the capture path builds
		// RequestDetails with request AND response HEADERS alongside the two
		// bodies (internal/proxy/proxy.go), and with capture off the record is
		// Upserted with nil details — so the headers are just as absent as the
		// bodies, and naming only the bodies would leave the empty header
		// sections unexplained.
		//
		// Deliberately an ELSE of the in-flight branch, not a second note: an
		// in-flight record has no details YET for a reason that has nothing to do
		// with capture, and stacking both would give one record two competing
		// explanations. In-flight wins; when it completes, this note takes over
		// (see clampViewportToContent for the height change that causes).
		lines = append(lines, "")
		lines = append(lines, styles.Dim.Render("Capture is disabled (proxy.capture.enabled: false) — no headers or bodies were recorded"))
	}

	// Request headers (key Dim, value default — C9)
	if len(d.RequestHeaders) > 0 {
		lines = append(lines, "")
		lines = append(lines, styles.DetailTitle.Render("Request Headers"))
		lines = append(lines, formatHeaderTable(d.RequestHeaders)...)
	}

	// Response headers
	if len(d.ResponseHeaders) > 0 {
		lines = append(lines, "")
		lines = append(lines, styles.DetailTitle.Render("Response Headers"))
		lines = append(lines, formatHeaderTable(d.ResponseHeaders)...)
	}

	// Request body
	lines = append(lines, renderBodySection("Request Body", d.RequestBody)...)

	// Response body
	lines = append(lines, renderBodySection("Response Body", d.ResponseBody)...)

	// Footer hint
	lines = append(lines, "")
	lines = append(lines, styles.Dim.Render("Press ESC to go back"))

	return lines
}

// formatHeaderTable renders headers as an aligned key/value table with Dim
// keys (plan 021 C9). Keys are sorted for stable output.
func formatHeaderTable(headers map[string][]string) []string {
	keys := make([]string, 0, len(headers))
	maxKey := 0
	for name := range headers {
		keys = append(keys, name)
		if len(name) > maxKey {
			maxKey = len(name)
		}
	}
	sort.Strings(keys)
	var lines []string
	for _, name := range keys {
		for _, value := range headers[name] {
			padded := name + strings.Repeat(" ", maxKey-len(name))
			lines = append(lines, styles.Base.Render("  ")+styles.Dim.Render(padded)+styles.Base.Render("  ")+styles.Base.Render(value))
		}
	}
	return lines
}

// renderBodySection renders one titled request/response body block: a header
// line carrying size/Content-Type/Content-Encoding/truncation, followed by
// the body content. Shared by both Model and ClientModel via BaseModel, so
// this lands the rendering behavior once for both. Returns nil (nothing
// rendered) when there is no body or it is empty, matching prior behavior.
func renderBodySection(title string, b *BodyData) []string {
	if b == nil || b.Size == 0 {
		return nil
	}
	lines := []string{"", styles.DetailTitle.Render(bodySectionTitle(title, b))}
	return append(lines, renderBodyLines(b)...)
}

// bodySectionTitle builds the section header, e.g.
// "Request Body (35 bytes, application/json)" or
// "Response Body (1234 bytes, application/json, gzip, truncated)". The
// Content-Type and Content-Encoding segments are omitted when absent, and no
// dangling comma/parens are left behind when every optional segment is empty.
func bodySectionTitle(title string, b *BodyData) string {
	parts := []string{fmt.Sprintf("%d bytes", b.Size)}
	if b.ContentType != "" {
		parts = append(parts, b.ContentType)
	}
	if b.ContentEncoding != "" {
		parts = append(parts, b.ContentEncoding)
	}
	if b.Truncated {
		parts = append(parts, "truncated")
	}
	return fmt.Sprintf("%s (%s)", title, strings.Join(parts, ", "))
}

// renderBodyLines renders the content lines for a captured body: an
// unavailable (evicted) notice, a bounded hexdump preview for binary data, or
// the body text split into lines. Non-binary JSON bodies (Content-Type
// contains "json", or the raw text is itself valid JSON) are pretty-printed
// 2-space indented; any json.Indent failure falls back to the raw text. Text
// otherwise renders unchanged except that ASCII control characters (< 0x20,
// other than tab and the newlines used for line splitting) and DEL (0x7F) are
// replaced with the Unicode replacement character, so ESC/BEL/OSC sequences
// from a captured body cannot manipulate the terminal. (Classification
// usually marks such bodies binary, but a socket-supplied record could lie;
// this is a cheap defense.)
func renderBodyLines(body *BodyData) []string {
	if body.Unavailable {
		return []string{styles.Dim.Render("(body no longer available)")}
	}
	if body.IsBinary {
		return renderBinaryPreview(body.Data, body.DataBase64)
	}
	if body.Data == "" {
		return nil
	}

	text := body.Data
	prettyJSON := false
	if shouldPrettyPrintJSON(body) {
		var buf bytes.Buffer
		if err := json.Indent(&buf, []byte(body.Data), "", "  "); err == nil {
			text = buf.String()
			prettyJSON = true
		}
	}

	var lines []string
	for _, line := range strings.Split(text, "\n") {
		// Sanitize before highlighting so ESC from the JSON highlighter is
		// not mistaken for a body control byte (C9).
		safe := sanitizeControlChars(line)
		if prettyJSON {
			safe = highlightJSONText(safe)
		}
		lines = append(lines, styles.Base.Render("  ")+safe)
	}
	return lines
}

// sanitizeControlChars replaces ASCII control characters that could manipulate
// the terminal (everything < 0x20 except tab, plus DEL 0x7F) with the Unicode
// replacement character. Newlines are already consumed by line splitting before
// this runs, so only intra-line control bytes (ESC, BEL, etc.) are affected.
func sanitizeControlChars(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\t' {
			return r
		}
		if r < 0x20 || r == 0x7f {
			return '�'
		}
		return r
	}, s)
}

// hexPreviewMaxBytes caps how many leading bytes of a binary body are
// hex-dumped in the detail view (D11, #50.2): enough to identify the format
// (magic bytes, headers) without flooding the terminal with a large payload.
const hexPreviewMaxBytes = 256

// hexPreviewBytesPerLine is the hexdump -C convention of 16 bytes per line,
// split into two 8-byte groups.
const hexPreviewBytesPerLine = 16

// renderBinaryPreview turns a binary body's Data into hexdump-style preview
// lines, dimming the trailing "more bytes" line. The API always base64-encodes
// binary bytes for the wire (client.go fetchRequestDetail -> clientBodyToBodyData),
// so DataBase64 is normally true here; dataBase64 false (raw, not base64-encoded
// bytes) is also supported — a decode failure falls back to treating Data as
// the raw bytes themselves, so both are previewed correctly. Empty raw bytes
// (nothing to preview, e.g. a body flagged binary but not actually loaded)
// fall back to the original placeholder rather than an empty hexdump.
func renderBinaryPreview(data string, dataBase64 bool) []string {
	raw := []byte(data)
	if dataBase64 {
		decoded, err := base64.StdEncoding.DecodeString(data)
		if err == nil {
			raw = decoded
		}
	}
	if len(raw) == 0 {
		return []string{styles.Dim.Render("[binary data]")}
	}

	lines := hexPreviewLines(raw, hexPreviewMaxBytes)
	for i := range lines {
		if len(raw) > hexPreviewMaxBytes && i == len(lines)-1 {
			lines[i] = styles.Dim.Render(lines[i])
			continue
		}
		lines[i] = styles.Base.Render(lines[i])
	}
	return lines
}

// hexPreviewLines renders up to maxBytes of data as an `hexdump -C`-style
// preview: an 8-digit offset, two 8-byte hex groups (an extra space between
// the groups), and an ASCII gutter between pipes where only printable ASCII
// (0x20-0x7E) renders as itself and everything else renders as '.' — the
// gutter never emits a raw control byte, the same terminal-safety discipline
// as sanitizeControlChars. When data is longer than maxBytes, only the first
// maxBytes are dumped and a final "(… N more bytes)" line reports the
// remainder (styling that line, if desired, is the caller's job — this
// function returns plain text so it stays a pure, golden-testable mapping
// from bytes to lines).
func hexPreviewLines(data []byte, maxBytes int) []string {
	preview := data
	remaining := 0
	if len(data) > maxBytes {
		preview = data[:maxBytes]
		remaining = len(data) - maxBytes
	}

	var lines []string
	for offset := 0; offset < len(preview); offset += hexPreviewBytesPerLine {
		end := offset + hexPreviewBytesPerLine
		if end > len(preview) {
			end = len(preview)
		}
		lines = append(lines, formatHexLine(offset, preview[offset:end]))
	}
	if remaining > 0 {
		lines = append(lines, fmt.Sprintf("(… %d more bytes)", remaining))
	}
	return lines
}

// formatHexLine renders one hexdump -C line for a chunk of 1-16 bytes at the
// given offset: "OFFSET  HEXGROUP1 HEXGROUP2 |ASCII|". Short chunks (the
// final line of a body whose length isn't a multiple of 16) pad the hex
// groups with blanks to keep the ASCII gutter aligned, but the ASCII gutter
// itself only shows the bytes actually present (matching hexdump -C).
func formatHexLine(offset int, chunk []byte) string {
	first := chunk
	var second []byte
	if len(chunk) > hexPreviewBytesPerLine/2 {
		first = chunk[:hexPreviewBytesPerLine/2]
		second = chunk[hexPreviewBytesPerLine/2:]
	}

	var ascii strings.Builder
	for _, b := range chunk {
		if b >= 0x20 && b <= 0x7e {
			ascii.WriteByte(b)
		} else {
			ascii.WriteByte('.')
		}
	}

	return fmt.Sprintf("%08x  %s %s |%s|", offset, hexGroup(first), hexGroup(second), ascii.String())
}

// hexGroup renders up to 8 bytes as "%02x " each, padding absent slots with
// "   " so hex columns stay aligned regardless of how many bytes are present.
func hexGroup(b []byte) string {
	var sb strings.Builder
	for i := 0; i < hexPreviewBytesPerLine/2; i++ {
		if i < len(b) {
			fmt.Fprintf(&sb, "%02x ", b[i])
		} else {
			sb.WriteString("   ")
		}
	}
	return sb.String()
}

// shouldPrettyPrintJSON reports whether a non-binary body should be run
// through json.Indent before display: either its Content-Type declares JSON,
// or (no such declaration) the raw text happens to be valid JSON on its own.
func shouldPrettyPrintJSON(body *BodyData) bool {
	if strings.Contains(strings.ToLower(body.ContentType), "json") {
		return true
	}
	return json.Valid([]byte(body.Data))
}

// filteredEntries returns log entries after applying filters. The s-bar query
// is evaluated via logsFilter.LastGood (plan 021 WS6); process inclusion is
// expressed with proc:/-proc: clauses (WS8 retired ModeFilter/filterProcesses).
// Preallocates like filteredProxyRequests (plan 023 C14).
func (b *BaseModel) filteredEntries() []domain.LogEntry {
	expr := b.logsFilter.LastGood
	useExpr := !expr.IsEmpty()
	var result []domain.LogEntry
	if !useExpr && b.soloProcess == "" {
		result = make([]domain.LogEntry, 0, len(b.logEntries))
	}

	for _, entry := range b.logEntries {
		// Process filter
		if b.soloProcess != "" && entry.Process != b.soloProcess {
			continue
		}

		if useExpr {
			meta := b.logMeta[entry.DisplaySeq] // zero value (no level) when missing
			if !expr.Match(entry, meta) {
				continue
			}
		}

		result = append(result, entry)
	}

	return result
}

// filteredProxyRequests returns proxy requests after applying filters. Sized up
// front for the no-match-dropped case: this runs two or three times per
// keypress (cursor move, viewport rebuild, status bar) over a list that now
// reaches constants.MaxProxyRequests, and regrowing from nil each time is the
// bulk of that cost. The s-bar query uses requestsFilter.LastGood (WS6).
func (b *BaseModel) filteredProxyRequests() []proxy.RequestRecord {
	result := make([]proxy.RequestRecord, 0, len(b.proxyRequests))
	expr := b.requestsFilter.LastGood
	useExpr := !expr.IsEmpty()

	for _, req := range b.proxyRequests {
		if useExpr && !expr.Match(req) {
			continue
		}

		result = append(result, req)
	}

	return result
}

// getSelectedRequest returns the ID of the cursor row in the requests view,
// which Enter opens. Returns "" outside the requests view or when the list is
// empty (the no-cursor sentinel). The cursor is kept current by
// resolveRequestCursor at every render, so cursorID is always a live row's ID.
func (b *BaseModel) getSelectedRequest() string {
	if b.viewMode != ViewModeRequests {
		return ""
	}
	return b.cursorID
}

// formatRequestsHeaderRow builds the fixed column-label row for the requests
// view (plan 023 B6/B7). Widths come from requestsColumnSpec; a two-space
// indent mirrors the cursor-marker column on data rows so labels stay aligned.
// Hidden columns contribute nothing (no separator, no padding).
func (b *BaseModel) formatRequestsHeaderRow() string {
	return styles.Base.Render("  ") + renderRequestsRow(b, b.settings.RequestsColumns, proxy.RequestRecord{}, true)
}

// shortRequestID returns the 8-char ID column text: empty → 8 spaces;
// len≤8 → left-aligned padded (not truncated); len>8 → first 8 bytes.
func shortRequestID(id string) string {
	if id == "" {
		return "        "
	}
	if len(id) > 8 {
		return id[:8]
	}
	return fmt.Sprintf("%-8s", id)
}

// formatProxyRequest formats a single proxy request for display. Hidden
// columns contribute nothing (plan 023 B7); URL is always present.
func (b *BaseModel) formatProxyRequest(req proxy.RequestRecord) string {
	return renderRequestsRow(b, b.settings.RequestsColumns, req, false)
}

// httpMethodStyle returns the C9 method colour; unknown verbs stay unstyled FG.
func httpMethodStyle(method string) lipgloss.Style {
	switch strings.ToUpper(method) {
	case "GET":
		return styles.HTTPGet
	case "POST":
		return styles.HTTPPost
	case "PUT":
		return styles.HTTPPut
	case "DELETE":
		return styles.HTTPDelete
	case "PATCH":
		return styles.HTTPPatch
	default:
		return styles.Base
	}
}

// getProcessStyle returns the style for a process name
func getProcessStyle(name string, processes []domain.ProcessInfo) lipgloss.Style {
	if len(styles.ProcessColors) == 0 {
		return styles.DefaultProcess
	}
	// Find process index for color
	for i, p := range processes {
		if p.Name == name {
			return styles.ProcessColors[i%len(styles.ProcessColors)]
		}
	}
	return styles.DefaultProcess
}

// formatLogEntry formats a single log entry for display
func (b *BaseModel) formatLogEntry(entry domain.LogEntry) string {
	// Get process color
	procStyle := getProcessStyle(entry.Process, b.processes)

	// Format process name with padding; truncate over-long names so columns
	// don't drift (CodeRabbit PR #102).
	procName := truncatePadDisplay(entry.Process, 10)

	// Build line
	prefix := procStyle.Render(procName)

	// Stream indicator
	streamIndicator := ""
	if entry.Stream == domain.StreamStderr {
		streamIndicator = styles.Err.Render(" ERR ")
	}

	content := b.formatLogContent(entry)
	// Timestamps toggle (plan 021 WS4): omitting the fixed-width `15:04:05 `
	// prefix shifts the process-name column left — intentional, no padding
	// compensation. Default true preserves today's always-on rendering.
	sep := styles.Base.Render(" ")
	if b.settings.Timestamps {
		ts := styles.Dim.Render(entry.Timestamp.Format("15:04:05"))
		return ts + sep + prefix + streamIndicator + sep + content
	}
	return prefix + streamIndicator + sep + content
}

// formatLogContent builds the log-line body (after ts/process/ERR prefix):
// JSON lines become a path=value summary (C9); level-tinted content composes
// with / search highlight. Unleveled plain lines render through styles.Base
// under FullFill (plan 024 F1); legacy Base is a no-op so they stay
// byte-identical to C8. JSON formatting uses ingest-cached pairs — no
// re-Unmarshal (plan 023 C14).
func (b *BaseModel) formatLogContent(entry domain.LogEntry) string {
	meta := b.logMeta[entry.DisplaySeq]
	line := entry.Line

	if meta.isJSON {
		// Width budget for no-wrap truncation: viewport minus the chrome
		// prefix this entry will carry. Wrap-on (width 0) keeps summary+raw.
		width := 0
		if !b.settings.Wrap && b.viewport.Width() > 0 {
			width = b.logContentWidth(entry)
		}
		line = formatJSONSummary(meta.pairs, strings.TrimSpace(entry.Line), width)
	}

	return b.styleLogContent(line, logLevelStyle(meta))
}

// logContentWidth is the columns available for the log body once the
// timestamp / process / ERR prefix are accounted for (ANSI-aware).
// Width chain (plan 023 WS-C): frameW − panelBorder − searchMarker(C14) −
// prefixes. panelBorder is already subtracted via viewport.Width (relayout).
func (b *BaseModel) logContentWidth(entry domain.LogEntry) int {
	w := b.viewport.Width()
	if w <= 0 {
		return 0
	}
	// Mirror formatLogEntry's prefix geometry with unstyled stand-ins so
	// StringWidth matches the visible columns (styled prefix has same width).
	used := 0
	// Search marker ("❯ " / "  ") is prepended in updateViewport when a
	// logs / search is active — 2 columns (plan 023 C14).
	if b.logSearchQuery != "" {
		used += 2
	}
	if b.settings.Timestamps {
		used += len("15:04:05") + 1 // ts + space
	}
	used += 10 // process column
	if entry.Stream == domain.StreamStderr {
		used += len(" ERR ")
	}
	used += 1 // space before content
	remain := w - used
	if remain < 0 {
		return 0
	}
	return remain
}

// logLevelStyle picks the C9 content tint for a cached meta. Info uses
// LogInfo; trace stays default FG (no severity tint) so only debug is dim
// among the low-severity levels. Unknown / !hasLevel / trace → styles.Base
// (theme FG+BG under FullFill; empty/no-op under legacy — plan 024 F1).
func logLevelStyle(meta logMeta) lipgloss.Style {
	if !meta.hasLevel {
		return styles.Base
	}
	switch meta.level {
	case LogLevelError:
		return styles.LogError
	case LogLevelWarn:
		return styles.LogWarn
	case LogLevelDebug:
		return styles.LogDebug
	case LogLevelInfo:
		return styles.LogInfo
	default: // trace / unknown — theme surface, no severity tint
		return styles.Base
	}
}

// styleLogContent applies level tint (or Base for unleveled lines — plan 024
// F1) then / search highlight. Highlight is resolved on the PLAIN content so
// byte offsets stay valid; level colour wraps the non-match spans so
// SearchHighlight's reset does not leak the level tint past the match (C9).
// Under the selection band (selectionRowActive), levelStyle is the active Base
// (SelectionBG) so SearchHitBG wins only on the hit cells.
func (b *BaseModel) styleLogContent(line string, levelStyle lipgloss.Style) string {
	q := b.logSearchQuery
	if q == "" || !isASCIINoESC(q) || !isASCIINoESC(line) {
		return levelStyle.Render(line)
	}
	// Both sides are ASCII, so ToLower does not shift byte offsets: the index
	// found in the lowered line is valid in the original.
	idx := strings.Index(strings.ToLower(line), strings.ToLower(q))
	if idx < 0 {
		return levelStyle.Render(line)
	}
	end := idx + len(q)
	return levelStyle.Render(line[:idx]) +
		styles.SearchHighlight.Render(line[idx:end]) +
		levelStyle.Render(line[end:])
}

// isASCIINoESC reports whether s is pure ASCII (every byte < 0x80) and contains
// no ESC byte (0x1b). It gates the inline search highlight: non-ASCII text
// breaks the byte-offset-preserving case fold, and an embedded ESC means a
// match could split an ANSI escape sequence (see styleLogContent).
func isASCIINoESC(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 || s[i] == 0x1b {
			return false
		}
	}
	return true
}

// processStyle returns style based on process state
func processStyle(state domain.ProcessState) lipgloss.Style {
	switch state {
	case domain.ProcessStateRunning:
		return styles.Running
	case domain.ProcessStateStopped:
		return styles.Stopped
	case domain.ProcessStateCrashed:
		return styles.Crashed
	case domain.ProcessStateStarting:
		return styles.Starting
	case domain.ProcessStateStopping:
		return styles.Stopping
	case domain.ProcessStateWaiting:
		return styles.Waiting
	case domain.ProcessStateBlocked:
		return styles.Blocked
	case domain.ProcessStateCompleted:
		return styles.Completed
	default:
		return styles.DefaultProcess
	}
}

// stateLabel returns the colour-independent state text appended after a
// process name in the panel (issue #92 bug 1). processStyle colours the name,
// but colour alone does not survive ANSI-stripped output (piped logs,
// TERM=dumb, screenshots) or a colour-blind reader — and styles.Crashed /
// styles.Blocked share one style, as do styles.Stopped / styles.Completed, so
// those pairs are ONLY colour-distinguishable today. Every state but running
// gets a parenthesized word suffix; running pays nothing so the common case
// stays byte-identical.
//
// Subsumes the former gatedDetail (plan 013 D5): the waiting-on / blocked-on
// forms below are byte-identical to its old output.
func stateLabel(p domain.ProcessInfo) string {
	switch p.State {
	case domain.ProcessStateRunning:
		return ""
	case domain.ProcessStateWaiting:
		if len(p.WaitingOn) > 0 {
			return " (waiting on: " + strings.Join(p.WaitingOn, ", ") + ")"
		}
		return " (waiting)"
	case domain.ProcessStateBlocked:
		if len(p.BlockedOn) > 0 {
			return " (blocked on: " + strings.Join(p.BlockedOn, ", ") + ")"
		}
		return " (blocked)"
	case domain.ProcessStateCrashed:
		return " (crashed)"
	case domain.ProcessStateCompleted:
		return " (done)"
	case domain.ProcessStateStopped:
		return " (stopped)"
	case domain.ProcessStateStarting:
		return " (starting)"
	case domain.ProcessStateStopping:
		return " (stopping)"
	default:
		return ""
	}
}

// healthDot returns the process panel's health indicator (plan 018 D13): a
// green " ●" for domain.HealthStatusHealthy, a red " ✗" for
// domain.HealthStatusUnhealthy, and "" for domain.HealthStatusUnknown or any
// other/empty value — so a process with no healthcheck configured renders
// nothing extra. The two states use distinct GLYPHS, not just colors: on a
// NO_COLOR/monochrome terminal, or to a red-green color-blind reader, two
// same-shaped dots are indistinguishable (CodeRabbit, PR #88).
func healthDot(status domain.HealthStatus) string {
	switch status {
	case domain.HealthStatusHealthy:
		return styles.HealthyDot.Render(" ●")
	case domain.HealthStatusUnhealthy:
		return styles.UnhealthyDot.Render(" ✗")
	default:
		return ""
	}
}

// processPanel renders the process status header. Content is constrained to
// frame width with an ANSI-aware cut so it cannot terminal-wrap unpredictably
// (Codex #8).
func (b *BaseModel) processPanel() string {
	var items []string
	rowY, panelRowOK := b.processPanelRowY()
	const chipSep = "  "
	chipSepW := ansi.StringWidth(chipSep)
	chipCol := 1 // Header Padding(0,1) left gutter

	// Show processes panel in both views
	for i, proc := range b.processes {
		style := processStyle(proc.State)

		// Highlight if solo'd (only in logs view)
		name := proc.Name
		if b.viewMode == ViewModeLogs && b.soloProcess == proc.Name {
			name = fmt.Sprintf("[%s]", proc.Name)
		}

		// State label (issue #92 bug 1): every non-running state gets a
		// colour-independent word suffix, so the panel does not rely on colour
		// alone to convey e.g. crashed vs. running. Subsumes the former
		// gated-launch detail (plan 013 D5) inline, in declaration order.
		name += stateLabel(proc)

		// Health dot (plan 018 D13): appended as a separately styled segment
		// after the name so the name's state style cannot swallow or recolor
		// it. Empty for unknown/unset health, so processes without a
		// healthcheck render byte-identical to before this feature.
		dot := healthDot(proc.Health)

		// Show number key (only in logs view where 1-9 keys work)
		if b.viewMode == ViewModeLogs {
			key := fmt.Sprintf("%d:", i+1)
			segment := style.Render(key+name) + dot
			items = append(items, segment)
			if panelRowOK {
				w := ansi.StringWidth(segment)
				hits := b.mustHits()
				hits.chips = append(hits.chips, processChipHit{
					Index: i,
					Rect:  HitRect{X: chipCol, Y: rowY, W: w, H: 1},
				})
				chipCol += w + chipSepW
			}
		} else {
			items = append(items, style.Render(name)+dot)
		}
	}

	header := lipgloss.JoinHorizontal(lipgloss.Top, strings.Join(items, styles.HeaderSep.Render(chipSep)))
	if b.width > 0 {
		// Header Padding(0,1) consumes 2 columns; cut so Render fits the frame.
		inner := b.width - 2
		if inner < 0 {
			inner = 0
		}
		if ansi.StringWidth(header) > inner {
			header = ansi.Cut(header, 0, inner)
		}
		return styles.Header.Width(b.width).MaxWidth(b.width).Render(header)
	}
	return styles.Header.Render(header)
}

// statusLeftDefault builds the left status-bar text for normal mode (no input
// prompt active). requests is the requests-view filtered list (unused in the
// logs view), passed in so callers can share one filteredProxyRequests() scan
// with the visible/total count. Precedence differs by view (D13 / Codex #3):
//   - Requests view: the `/` search indicator wins when a query is set —
//     "/<query> (i/k)" with i the cursor's 1-based position among matches when
//     the cursor is on a match, else "/<query> (k matches)" (0 included) — with
//     "| filter: <raw>" appended when the `s` filter is also active. soloProcess
//     is a logs-view concept and is never shown here.
//   - Logs view: same search-indicator shape, then solo, then the `s` filter.
//     Both views now show the raw filter query when set (Codex #3 unified the
//     prior asymmetry where requests appended it and logs hid it). An invalid
//     mid-edit query keeps LastGood filtering and adds an "invalid filter" hint.
//   - Otherwise (either view): the `s` filter line, then the default hint.
func (b *BaseModel) statusLeftDefault(extraInfo string, requests []proxy.RequestRecord, entries []domain.LogEntry) string {
	filterRaw, filterInvalid := b.statusFilterBits()

	if b.viewMode == ViewModeRequests && b.requestSearchQuery != "" {
		position, total := b.requestSearchMatchInfo(requests)
		var indicator string
		if position > 0 {
			indicator = fmt.Sprintf("/%s (%d/%d)", b.requestSearchQuery, position, total)
		} else {
			indicator = fmt.Sprintf("/%s (%d matches)", b.requestSearchQuery, total)
		}
		if filterRaw != "" {
			indicator += fmt.Sprintf(" | filter: %s", filterRaw)
			if filterInvalid {
				indicator += " [invalid filter]"
			}
		}
		return indicator
	}
	if b.viewMode == ViewModeLogs && b.logSearchQuery != "" {
		position, total := b.logSearchMatchInfo(entries)
		var indicator string
		if position > 0 {
			indicator = fmt.Sprintf("/%s (%d/%d)", b.logSearchQuery, position, total)
		} else {
			indicator = fmt.Sprintf("/%s (%d matches)", b.logSearchQuery, total)
		}
		if filterRaw != "" {
			indicator += fmt.Sprintf(" | filter: %s", filterRaw)
			if filterInvalid {
				indicator += " [invalid filter]"
			}
		}
		return indicator
	}
	if b.viewMode != ViewModeRequests && b.soloProcess != "" {
		return fmt.Sprintf("Showing: %s (ESC to clear)", b.soloProcess)
	}
	if filterRaw != "" {
		msg := fmt.Sprintf("Filter: %s", filterRaw)
		if filterInvalid {
			msg += " [invalid filter]"
		}
		return msg + " (ESC to clear)"
	}
	return b.statusDefaultHint(extraInfo)
}

// statusFilterBits returns the active view's raw filter query and whether it
// currently fails to parse (LastGood still evaluates).
func (b *BaseModel) statusFilterBits() (raw string, invalid bool) {
	if b.viewMode == ViewModeRequests || b.viewMode == ViewModeRequestDetail {
		return b.requestsFilter.RawQuery, b.requestsFilter.ParseErr != nil
	}
	return b.logsFilter.RawQuery, b.logsFilter.ParseErr != nil
}

// statusDefaultHint is the fallback status-bar hint shown when no filter, search,
// or solo is active.
func (b *BaseModel) statusDefaultHint(extraInfo string) string {
	hint := "Tab: switch view | ? for help"
	if extraInfo != "" {
		hint += " | " + extraInfo
	}
	return hint
}

// statusBar renders the merged footer row: left status (typed message) +
// right [View] [FOLLOW] count + two-tone key hints (plan 023 B2).
func (b *BaseModel) statusBar(msg footerMsg) string {
	// Filtered lists feed the right-side visible count and the left-side
	// empty-msg fallback below. Only the active view's list is built.
	var requests []proxy.RequestRecord
	var entries []domain.LogEntry
	if b.viewMode == ViewModeRequests {
		requests = b.filteredProxyRequests()
	} else {
		entries = b.filteredEntries()
	}

	// Left side: mode prompts win over the resolved footer message; otherwise
	// style the typed msg (or fall back to filter/idle when msg is empty —
	// direct statusBar test call sites).
	var leftStyled string
	switch b.mode {
	case ModeSearch:
		leftStyled = styles.FooterLabel.Render("Search: ") + b.textInput.View()
	case ModeStringFilter:
		leftStyled = styles.FooterLabel.Render("Filter: ") + b.textInput.View()
		if b.activeFilterParseErr() != nil {
			leftStyled += styles.FooterLabel.Render(" [invalid filter]")
		}
	default:
		if msg.empty() {
			msg = footerInfo(b.statusLeftDefault("", requests, entries))
		}
		leftStyled = styleFooterMsg(msg)
	}

	// Per-stream health and scroll-back state ride on the end of the left side.
	if segs := append(b.streamHealthSegments(), b.requestsPagingSegments()...); len(segs) > 0 {
		sep := styles.FooterLabel.Render(" | ")
		leftStyled += sep + strings.Join(segs, sep)
	}

	// Right side: follow mode and count (PRESERVED) + key hints.
	var visible, total int
	var label string
	if b.viewMode == ViewModeRequests {
		visible = len(requests)
		total = len(b.proxyRequests)
		label = "requests"
	} else {
		visible = len(entries)
		total = len(b.logEntries)
		label = "lines"
	}
	viewIndicator := "[Logs]"
	switch b.viewMode {
	case ViewModeRequests:
		viewIndicator = "[Requests]"
	case ViewModeRequestDetail:
		viewIndicator = "[Request Detail]"
	}
	// Detail view is not a scrolling list: it has no follow state and no
	// line/request count of its own, so showing either would state something
	// the view cannot mean (issue #92 bug 2). Render the view tag alone.
	var countPlain string
	if b.viewMode == ViewModeRequestDetail {
		countPlain = viewIndicator
	} else {
		followIndicator := "[FOLLOW]"
		if !b.followMode {
			followIndicator = "[PAUSED]"
		}
		countPlain = fmt.Sprintf("%s %s %d/%d %s", viewIndicator, followIndicator, visible, total, label)
	}
	countStyled := styles.FooterLabel.Render(countPlain)

	left, right := fitFooterRow(b.width, leftStyled, countStyled, defaultFooterHints(b.helpConfig.QuitHint))
	// Leading pad + flush-right mid-pad between left and right (plan 024 F3).
	leading := styles.FooterLabel.Render(" ")
	return singleFrameLine(padFooterRow(leading+left, right, b.width))
}

// mainView renders the main TUI layout. Chrome rows are derived from settings
// (relayout / Codex #8); the open dropdown is spliced over the composed frame
// (overlay.go / Codex #1). Hit-rects are cleared by hitRegistry.resetFrame at
// the top of ClientModel.View — renderers here only re-record.
func (b *BaseModel) mainView(msg footerMsg) string {
	var lines []string

	if b.settings.MenuBar {
		lines = append(lines, b.renderMenuBar())
	}

	if b.settings.ProcessPanel {
		panel := b.processPanel()
		for _, line := range strings.Split(panel, "\n") {
			lines = append(lines, padFrameRow(line, b.width))
		}
		// FullFill themes drop Header MarginBottom; emit the spacer as an
		// explicitly Base-styled blank row so it carries theme BG (margins use
		// MarginBackground, not Background — plan 023 B1).
		if CurrentTheme().FullFill {
			lines = append(lines, padFrameRow("", b.width))
		}
	}

	// Dead-stack banner (plan 028 C4): between the process panel and the panel
	// top border, counted in chromeAbove so the viewport is one row shorter
	// while it is up. Its own band fill (styles.Err) spans the frame, so no
	// padFrameRow wrapping — that would re-pad an already exact-width row.
	if b.showDeadStackBanner() {
		lines = append(lines, singleFrameLine(b.renderDeadStackBanner(b.width)))
	}

	drawPanel := b.canDrawPanel()
	if drawPanel {
		lines = append(lines, b.renderPanelTop(b.width))
	}

	// Requests column header: inside the panel, above scrolling viewport rows
	// (plan 023 B6 / C11). Fixed under scroll because it is not viewport content.
	if b.requestsHeaderRows() > 0 {
		hdr := b.formatRequestsHeaderRow()
		if CurrentTheme().FullFill {
			hdr = trimTrailingSpacesANSI(hdr)
		}
		hdr = padFrameRow(hdr, b.viewport.Width())
		if drawPanel {
			lines = append(lines, wrapPanelContentRow(hdr))
		} else {
			lines = append(lines, padFrameRow(hdr, b.width))
		}
	}

	vpLines := strings.Split(b.viewport.View(), "\n")
	for i, line := range vpLines {
		// Under FullFill, viewport rows pad to Width with raw spaces; trim and
		// re-pad with Base-styled fill so no default-BG holes remain. Legacy
		// skips the trim entirely (padFrameRow is already byte-identical).
		// Cursor-band rows pad with SelectionBG so the band is full-width
		// (plan 023 E1) — including every wrapped display row of the entry.
		if CurrentTheme().FullFill {
			line = trimTrailingSpacesANSI(line)
		}
		contentRow := b.viewport.YOffset() + i
		if b.inSelectionBand(contentRow) {
			line = padSelectionRow(line, b.viewport.Width())
		} else {
			line = padFrameRow(line, b.viewport.Width())
		}
		if drawPanel {
			lines = append(lines, wrapPanelContentRow(line))
		} else {
			lines = append(lines, padFrameRow(line, b.width))
		}
	}

	if drawPanel {
		lines = append(lines, b.renderPanelBottom(b.width))
	}

	// statusBar already returns an exact-width single-line FooterBG row.
	lines = append(lines, b.statusBar(msg))

	if b.menuOpen() {
		lines = b.applyMenuOverlay(lines)
	}

	return strings.Join(lines, "\n")
}

// singleFrameLine keeps the first visual row of s (defensive against a chrome
// helper that still wraps at pathological widths).
func singleFrameLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func (b *BaseModel) helpTitle(suffix string) string {
	title := "Prox - Process Manager"
	if b.helpConfig.TitleSuffix != "" {
		title += " " + b.helpConfig.TitleSuffix
	}
	if suffix != "" {
		title += " " + suffix
	}
	return title
}

func (b *BaseModel) helpQuit() string {
	if b.helpConfig.QuitMessage != "" {
		return b.helpConfig.QuitMessage
	}
	return "Quit"
}

// helpQuitRows is the quit binding as it appears in every help section that
// lists it: the binding itself, plus HelpConfig.QuitNote as a keyless
// continuation line when the caller supplied one (owner mode). Keyless rows
// render in the description column — the same idiom the filter sections use for
// their query examples.
func (b *BaseModel) helpQuitRows() []helpKeyRow {
	rows := []helpKeyRow{{key: "q/Ctrl+C", desc: b.helpQuit()}}
	if note := b.helpConfig.QuitNote; note != "" {
		rows = append(rows, helpKeyRow{key: "", desc: note})
	}
	return rows
}

// containsIgnoreCase performs a case-insensitive substring search
func containsIgnoreCase(s, substr string) bool {
	return strings.Contains(strings.ToLower(s), strings.ToLower(substr))
}

// truncateError truncates an error message to maxLen characters
func truncateError(err error, maxLen int) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if len(msg) > maxLen {
		return msg[:maxLen-3] + "..."
	}
	return msg
}
