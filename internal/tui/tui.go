// Package tui provides the native interactive pickers behind the
// `treeman git` / `treeman wt` commands — a filterable single/multi
// select and a text input — replacing the external fzf the shell
// wrappers used to shell out to.
//
// Rendering goes to stderr and key input is read from the TTY, so a
// command can drive a picker while still printing its real result
// (e.g. a worktree path for `cd "$(treeman go …)"`) cleanly on
// stdout — exactly how fzf behaves.
package tui

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"github.com/mattn/go-isatty"

	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/internal/ui"
)

// ErrCanceled is returned when the user cancels a picker step with
// Ctrl+C. Callers treat it as "no selection" — the same as fzf's
// non-zero exit — and may route it somewhere (e.g. the branch wizard).
var ErrCanceled = errors.New("tui: canceled")

// ErrAborted is returned when the user hits Esc: quit the WHOLE
// command, no action — never just the current step. It wraps
// ErrCanceled so existing `errors.Is(err, ErrCanceled)` quit-paths
// catch it; flows that give Ctrl+C a step-level meaning must check
// ErrAborted first and bail out entirely.
var ErrAborted = fmt.Errorf("esc: %w", ErrCanceled)

// Action is an extra key binding on a picker (e.g. Ctrl+X in the log
// view). When its key is pressed the picker exits with Result.Action
// set to Name.
type Action struct {
	Key            string // bubbletea key string, e.g. "ctrl+x"
	Name           string // echoed back in Result.Action
	Hint           string // shown in the prompt hint line
	NeedsSelection bool   // ignored when nothing is highlighted/marked
}

// Options configure a picker run.
type Options struct {
	// Argument names the command-line argument the picker stands in
	// for, e.g. "<branch>": without a terminal the picker fails with a
	// usage error saying that argument is required. Empty when the
	// picker is the command itself, which then just needs a terminal.
	Argument   string
	Prompt     string   // what Enter does, e.g. "switch/create" (footer hint)
	Query      string   // initial filter text
	Height     int      // max visible rows (0 → $TREEMAN_PICKER_HEIGHT, else 10)
	Header     string   // static header line shown under the prompt
	Multi      bool     // Tab-toggle multi-select
	Actions    []Action // extra key bindings
	CancelHint string   // what Ctrl+C does (footer hint; default "cancel")
	// Values optionally carries the RAW string each item stands for
	// when the display rows are decorated (ANSI, prefixes, markers):
	// the fuzzy filter and ranking run against these, not the display
	// text. Nil → items are matched as-is. Must match items 1:1.
	Values []string
	// Updates optionally streams replacement display rows while the
	// picker is open, so slow per-row decorations can land after it
	// renders. Values stay fixed: filtering is unaffected.
	Updates <-chan ItemUpdate
}

// ItemUpdate replaces the display text of the item at Index.
type ItemUpdate struct {
	Index int
	Item  string
}

type itemUpdateMsg ItemUpdate

// Result is the outcome of a picker run.
type Result struct {
	Index    int    // highlighted item's original index, -1 if none
	Indices  []int  // marked set (multi) or [Index] when Index >= 0
	Query    string // final filter text (for "typed-new" detection)
	Action   string // "" for a plain Enter accept, else Action.Name
	Canceled bool
}

const defaultHeight = 10

// pickerHeight resolves the default list height: the
// $TREEMAN_PICKER_HEIGHT override when set to a sane integer, else 10.
func pickerHeight() int {
	if v := os.Getenv("TREEMAN_PICKER_HEIGHT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 2 && n <= 100 {
			return n
		}
	}
	return defaultHeight
}

// Interactive reports whether a picker can run: stdin readable as a
// TTY (for keys) and stderr a TTY (for rendering). Commands use it to
// pick a non-interactive degradation up front (e.g. `git commit` with
// the message passed as args).
func Interactive() bool {
	return isTTY(os.Stdin) && isTTY(os.Stderr)
}

func isTTY(f *os.File) bool {
	return isatty.IsTerminal(f.Fd()) || isatty.IsCygwinTerminal(f.Fd())
}

// RequireTerminal returns a usage error when no picker can run. A
// command that is interactive by nature calls it before doing anything
// else.
func RequireTerminal() error {
	return requireTerminalFor("")
}

// RequireTerminalFor is RequireTerminal for a picker standing in for
// argument.
func RequireTerminalFor(argument string) error {
	return requireTerminalFor(argument)
}

// requireTerminalFor is RequireTerminal for a picker standing in for
// argument.
func requireTerminalFor(argument string) error {
	if Interactive() {
		return nil
	}
	return notInteractive(argument)
}

// notInteractive is the usage error of a picker that cannot run: it
// names the argument to pass instead, or says the command needs a
// terminal when the picker stands in for no argument.
func notInteractive(argument string) error {
	if argument == "" {
		return cli_err.Usagef("needs a terminal")
	}
	return cli_err.Usagef("%s is required when not running in a terminal", argument)
}

// Select runs a single-select picker and returns the chosen item's
// original index, the final query text, and any error. Index is -1
// with a nil error when the list was non-empty but nothing matched the
// query (the caller's "typed something new" path).
func Select(items []string, opts Options) (Result, error) {
	opts.Multi = false
	return run(items, opts)
}

// MultiSelect runs a Tab-toggle multi-select picker.
func MultiSelect(items []string, opts Options) (Result, error) {
	opts.Multi = true
	return run(items, opts)
}

// run drives the bubbletea program. UI on stderr, input from stdin.
func run(items []string, opts Options) (Result, error) {
	if len(opts.Values) != 0 && len(opts.Values) != len(items) {
		return Result{Canceled: true}, fmt.Errorf("tui: Values (%d) must match items (%d) 1:1", len(opts.Values), len(items))
	}
	if err := requireTerminalFor(opts.Argument); err != nil {
		return Result{Canceled: true}, err
	}
	// Styling keys off stdout by default, but the picker renders to
	// stderr — and stdout is often a $() capture (the cd shims).
	ui.EnableColorForStderr()
	if opts.Height <= 0 {
		opts.Height = pickerHeight()
	}
	m := newModel(items, opts)
	p := tea.NewProgram(m, tea.WithOutput(os.Stderr), tea.WithInput(os.Stdin))
	final, err := p.Run()
	if err != nil {
		return Result{Canceled: true}, err
	}
	fm, ok := final.(*model)
	if !ok {
		return Result{Canceled: true}, ErrCanceled
	}
	if fm.err != nil {
		return Result{Canceled: true}, fm.err
	}
	if fm.aborted {
		return Result{Query: fm.input.Value(), Canceled: true}, ErrAborted
	}
	if fm.canceled {
		return Result{Query: fm.input.Value(), Canceled: true}, ErrCanceled
	}
	return fm.result(), nil
}

// model is the shared filterable-list state. Query editing lives in
// the embedded textinput — one implementation of caret movement,
// word/backward deletes, and paste handling, shared with the plain
// input prompt — so the picker gains readline-style editing for free.
type model struct {
	items    []string
	opts     Options
	input    textinput.Model
	filtered []int        // indices into items, post-filter
	cursor   int          // index into filtered
	marked   map[int]bool // keyed by ORIGINAL item index
	query    query        // the parsed filter, for highlighting its literal occurrences
	width    int          // terminal columns for row truncation (tea.WindowSizeMsg updates it)
	action   string
	canceled bool // Ctrl+C — cancel this step
	aborted  bool // Esc — quit the whole command
	quit     bool
	err      error
}

func newModel(items []string, opts Options) *model {
	m := &model{items: slices.Clone(items), opts: opts, input: newLineEditor(opts.Query, ""), marked: map[int]bool{}, width: ui.TermWidth()}
	m.refilter()
	return m
}

func (m *model) Init() tea.Cmd { return m.awaitUpdate() }

// awaitUpdate waits for the next row from opts.Updates; a closed
// channel ends the stream.
func (m *model) awaitUpdate() tea.Cmd {
	if m.opts.Updates == nil {
		return nil
	}
	return func() tea.Msg {
		u, ok := <-m.opts.Updates
		if !ok {
			return nil
		}
		return itemUpdateMsg(u)
	}
}

func (m *model) applyUpdate(u itemUpdateMsg) tea.Cmd {
	if u.Index < 0 || u.Index >= len(m.items) {
		m.err = fmt.Errorf("tui: update for item %d, picker has %d items", u.Index, len(m.items))
		return tea.Quit
	}
	m.items[u.Index] = u.Item
	return m.awaitUpdate()
}

func (m *model) refilter() {
	m.filtered = m.filtered[:0]
	q := parseQuery(m.input.Value())
	m.query = q
	if q.empty() {
		for i := range m.items {
			m.filtered = append(m.filtered, i)
		}
	} else {
		type hit struct {
			idx int
			rm  rankedMatch
		}
		var hits []hit
		for i, v := range m.values() {
			if rm, ok := q.match([]rune(v)); ok {
				hits = append(hits, hit{i, rm})
			}
		}
		slices.SortStableFunc(hits, func(a, b hit) int { return compareRank(a.rm, b.rm) })
		for _, h := range hits {
			m.filtered = append(m.filtered, h.idx)
		}
	}
	if m.cursor >= len(m.filtered) {
		m.cursor = len(m.filtered) - 1
	}
	if m.cursor < 0 {
		m.cursor = 0
	}
}

// values returns the strings the filter matches against: opts.Values
// when given, else the display items themselves.
func (m *model) values() []string {
	if len(m.opts.Values) != 0 {
		return m.opts.Values
	}
	return m.items
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if sz, ok := msg.(tea.WindowSizeMsg); ok {
		// Re-fit on resize: rows are truncated against this width, so a
		// shrunk terminal must not keep the stale geometry.
		m.width = sz.Width
		return m, nil
	}
	if u, ok := msg.(itemUpdateMsg); ok {
		return m, m.applyUpdate(u)
	}
	if paste, ok := msg.(tea.PasteMsg); ok {
		var cmd tea.Cmd
		m.input, cmd = m.input.Update(paste)
		m.refilter()
		return m, cmd
	}
	key, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return m, nil
	}
	if handled, cmd := m.tryAction(key); handled {
		return m, cmd
	}
	return m, m.handleKey(key)
}

// tryAction consumes a user-defined action key. Returns handled=true
// when the key matched one (cmd is tea.Quit unless the action needed a
// selection there wasn't one, in which case it's a no-op).
func (m *model) tryAction(key tea.KeyPressMsg) (bool, tea.Cmd) {
	for _, a := range m.opts.Actions {
		if key.String() != a.Key {
			continue
		}
		if a.NeedsSelection && len(m.selection()) == 0 {
			return true, nil
		}
		m.action = a.Name
		m.quit = true
		return true, tea.Quit
	}
	return false, nil
}

// handleKey applies list-navigation keys itself and routes everything
// else (runes, backspace/delete, caret movement, ctrl+w/u, paste…)
// through the textinput. List nav is dispatched first so the keys the
// list owns never reach the editor.
func (m *model) handleKey(key tea.KeyPressMsg) tea.Cmd {
	switch key.String() {
	case "esc":
		m.aborted = true
		return tea.Quit
	case "ctrl+c":
		m.canceled = true
		return tea.Quit
	case "enter":
		m.quit = true
		return tea.Quit
	case "up", "ctrl+p":
		if m.cursor > 0 {
			m.cursor--
		}
		return nil
	case "down", "ctrl+n":
		if m.cursor < len(m.filtered)-1 {
			m.cursor++
		}
		return nil
	case "pgup":
		m.cursor = max(m.cursor-m.opts.Height, 0)
		return nil
	case "pgdown":
		m.cursor = min(m.cursor+m.opts.Height, max(len(m.filtered)-1, 0))
		return nil
	case "tab":
		m.markCursor()
		return nil
	case "shift+tab":
		if m.opts.Multi {
			m.toggleAll()
		}
		return nil
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(key)
	m.refilter()
	return cmd
}

// markCursor toggles the mark on the highlighted row (multi mode) and
// advances the cursor.
func (m *model) markCursor() {
	if !m.opts.Multi || len(m.filtered) == 0 {
		return
	}
	orig := m.filtered[m.cursor]
	m.marked[orig] = !m.marked[orig]
	if m.cursor < len(m.filtered)-1 {
		m.cursor++
	}
}

// toggleAll marks every currently-filtered item, or clears them all if
// they're already fully marked.
func (m *model) toggleAll() {
	all := true
	for _, i := range m.filtered {
		if !m.marked[i] {
			all = false
			break
		}
	}
	for _, i := range m.filtered {
		m.marked[i] = !all
	}
}

// selection returns the effective selected original indices: the
// marked set in multi mode (falling back to the highlighted row when
// nothing is marked — fzf's Enter behaviour), else the single
// highlighted item.
func (m *model) selection() []int {
	if len(m.filtered) == 0 {
		return nil
	}
	if m.opts.Multi {
		var out []int
		for _, i := range m.filtered { // stable, filtered order
			if m.marked[i] {
				out = append(out, i)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return []int{m.filtered[m.cursor]}
}

// markedCount returns how many items are currently marked.
func (m *model) markedCount() int {
	n := 0
	for _, on := range m.marked {
		if on {
			n++
		}
	}
	return n
}

func (m *model) result() Result {
	sel := m.selection()
	idx := -1
	if len(m.filtered) > 0 {
		idx = m.filtered[m.cursor]
	}
	return Result{Index: idx, Indices: sel, Query: m.input.Value(), Action: m.action}
}

// View renders:
//
//	❯ query                        12/45
//	  <optional dim header>
//	  ↑ 3 more
//	❯ ● item (cursor row, bold, match highlighted)
//	  ○ item
//	  ↓ 12 more
//	  enter switch · tab mark · ctrl+c cancel
func (m *model) View() tea.View {
	content, caret := m.render()
	v := tea.NewView(content)
	v.Cursor = caret
	return v
}

func (m *model) render() (string, *tea.Cursor) {
	if m.quit || m.canceled || m.aborted || m.err != nil {
		return "", nil
	}
	var b strings.Builder

	line, caret := editorLine(m.input)
	b.WriteString(line)
	b.WriteString(ui.Dim(fmt.Sprintf("  %d/%d", len(m.filtered), len(m.items))))
	b.WriteString("\n")

	if m.opts.Header != "" {
		b.WriteString("  " + ui.Dim(m.opts.Header) + "\n")
	}

	if len(m.filtered) == 0 {
		b.WriteString("  " + ui.Dim("no matches") + "\n")
		b.WriteString(m.footer())
		return b.String(), caret
	}

	win := m.visible()
	if first := win[0]; first > 0 {
		b.WriteString("  " + ui.Dim(fmt.Sprintf("↑ %d more", first)) + "\n")
	}
	for _, i := range win {
		orig := m.filtered[i]
		cursor := i == m.cursor
		// Row budget: terminal columns minus the gutter (pointer or
		// two-space indent, plus the mark column in multi-select).
		budget := m.width - 2
		if m.opts.Multi {
			budget -= 2
		}
		if cursor {
			b.WriteString(ui.Cyan(ui.SymPointer + " "))
		} else {
			b.WriteString("  ")
		}
		if m.opts.Multi {
			if m.marked[orig] {
				b.WriteString(ui.Green(ui.SymMarkOn) + " ")
			} else {
				b.WriteString(ui.Dim(ui.SymMarkOff) + " ")
			}
		}
		// Truncate the decorated line so a long path can't wrap: a
		// wrapped row desyncs bubbletea's line accounting on redraw and
		// duplicates cursor rows. values() keeps the full raw strings,
		// so fuzzy matching is unaffected.
		line := ui.Truncate(m.highlightMatch(orig), max(budget, 10))
		if cursor {
			line = ui.Bold(line)
		}
		b.WriteString(line)
		b.WriteString("\n")
	}
	if last := win[len(win)-1]; last < len(m.filtered)-1 {
		b.WriteString("  " + ui.Dim(fmt.Sprintf("↓ %d more", len(m.filtered)-1-last)) + "\n")
	}
	b.WriteString(m.footer())
	return b.String(), caret
}

// highlightMatch marks, in reverse video, every place a query term
// occurs literally in the row as displayed. Fuzzy-only matches stay
// unmarked, so a row that merely resembles the query reads differently
// from one that contains it. Existing styling is kept: escapes pass
// through and reverse video is independent of colour, bold and dim.
func (m *model) highlightMatch(orig int) string {
	item := m.items[orig]
	if m.query.empty() || !ui.ColorEnabled() {
		return item
	}
	return highlightSpans(item, m.query)
}

const (
	highlightOn  = "\x1b[7m"
	highlightOff = "\x1b[27m"
)

func highlightSpans(item string, q query) string {
	segments := splitEscapes(item)
	var visible []rune
	for _, seg := range segments {
		if !seg.escape {
			visible = append(visible, []rune(seg.text)...)
		}
	}
	spans := q.exactSpans(visible)
	if len(spans) == 0 {
		return item
	}
	var b strings.Builder
	pos, span := 0, 0
	for _, seg := range segments {
		if seg.escape {
			b.WriteString(seg.text)
			continue
		}
		for _, r := range seg.text {
			if span < len(spans) && pos == spans[span][0] {
				b.WriteString(highlightOn)
			}
			b.WriteRune(r)
			pos++
			if span < len(spans) && pos == spans[span][1] {
				b.WriteString(highlightOff)
				span++
			}
		}
	}
	return b.String()
}

type segment struct {
	text   string
	escape bool
}

// splitEscapes cuts s into runs of visible text and CSI escape
// sequences (ESC [ parameters final-byte), in order.
func splitEscapes(s string) []segment {
	var out []segment
	text := 0
	for i := 0; i < len(s); {
		if s[i] != 0x1b || i+1 >= len(s) || s[i+1] != '[' {
			i++
			continue
		}
		end := i + 2
		for end < len(s) && (s[end] < 0x40 || s[end] > 0x7e) {
			end++
		}
		end = min(end+1, len(s))
		if text < i {
			out = append(out, segment{text: s[text:i]})
		}
		out = append(out, segment{text: s[i:end], escape: true})
		i, text = end, end
	}
	if text < len(s) {
		out = append(out, segment{text: s[text:]})
	}
	return out
}

// visible returns the window of filtered-row indices to draw, scrolled
// to keep the cursor on screen and capped at opts.Height.
func (m *model) visible() []int {
	n := len(m.filtered)
	h := m.opts.Height
	if n <= h {
		out := make([]int, n)
		for i := range out {
			out[i] = i
		}
		return out
	}
	start := max(m.cursor-h/2, 0)
	if start+h > n {
		start = n - h
	}
	out := make([]int, h)
	for i := range out {
		out[i] = start + i
	}
	return out
}

// footer renders the dim key-hint line: what Enter/Tab/Ctrl+C do, any
// action hints, and the marked count in multi mode.
func (m *model) footer() string {
	sep := " " + ui.SymDot + " "
	enter := m.opts.Prompt
	if enter == "" {
		enter = "select"
	}
	parts := []string{"enter " + enter}
	if m.opts.Multi {
		parts = append(parts, "tab mark")
	}
	for _, a := range m.opts.Actions {
		if a.Hint != "" {
			parts = append(parts, a.Hint)
		}
	}
	// Esc always quits the whole command. When Ctrl+C means the same
	// thing one combined hint suffices; when it has a step meaning
	// (e.g. "wizard") spell both out.
	if cancel := m.opts.CancelHint; cancel != "" && cancel != "cancel" {
		parts = append(parts, "ctrl+c "+cancel, "esc quit")
	} else {
		parts = append(parts, "esc cancel")
	}
	line := "  " + ui.Dim(strings.Join(parts, sep))
	if n := m.markedCount(); n > 0 {
		line += ui.Green(fmt.Sprintf("%s%d marked", sep, n))
	}
	return line + "\n"
}
