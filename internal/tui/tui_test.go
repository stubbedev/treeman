package tui

import (
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/stubbedev/treeman/internal/cli_err"
)

// key builds a KeyMsg the model's Update understands. Multi-char
// strings that aren't a known special key are treated as typed runes.
func key(s string) tea.KeyPressMsg {
	special := map[string]tea.Key{
		"enter":     {Code: tea.KeyEnter},
		"tab":       {Code: tea.KeyTab},
		"shift+tab": {Code: tea.KeyTab, Mod: tea.ModShift},
		"up":        {Code: tea.KeyUp},
		"down":      {Code: tea.KeyDown},
		"pgup":      {Code: tea.KeyPgUp},
		"pgdown":    {Code: tea.KeyPgDown},
		"left":      {Code: tea.KeyLeft},
		"right":     {Code: tea.KeyRight},
		"delete":    {Code: tea.KeyDelete},
		"home":      {Code: tea.KeyHome},
		"end":       {Code: tea.KeyEnd},
		"esc":       {Code: tea.KeyEscape},
		"backspace": {Code: tea.KeyBackspace},
	}
	if k, ok := special[s]; ok {
		return tea.KeyPressMsg(k)
	}
	if c, ok := strings.CutPrefix(s, "ctrl+"); ok {
		return tea.KeyPressMsg{Code: []rune(c)[0], Mod: tea.ModCtrl}
	}
	return tea.KeyPressMsg{Code: []rune(s)[0], Text: s}
}

// feed replays a sequence of keys through the model.
func feed(m *model, seq ...string) {
	for _, s := range seq {
		m.Update(key(s))
	}
}

func TestSelectSingle(t *testing.T) {
	m := newModel([]string{"alpha", "beta", "gamma"}, Options{Height: 10})
	feed(m, "down", "enter")
	r := m.result()
	if r.Outcome != OutcomeAccept || r.Index != 1 || len(r.Indices) != 1 || r.Indices[0] != 1 {
		t.Errorf("result = %+v, want index 1", r)
	}
}

func TestFilterNarrows(t *testing.T) {
	m := newModel([]string{"feature/a", "bugfix/b", "feature/c"}, Options{Height: 10})
	feed(m, "b", "u", "g") // "bug" → only bugfix/b
	if len(m.filtered) != 1 || m.filtered[0] != 1 {
		t.Fatalf("filtered = %v, want [1]", m.filtered)
	}
	feed(m, "enter")
	if m.result().Index != 1 {
		t.Errorf("index = %d, want 1", m.result().Index)
	}
}

func TestMultiSelect(t *testing.T) {
	m := newModel([]string{"a", "b", "c", "d"}, Options{Height: 10, Multi: true})
	// mark a (tab advances to b), skip to c, mark c.
	feed(m, "tab", "down", "tab", "enter")
	r := m.result()
	if len(r.Indices) != 2 || r.Indices[0] != 0 || r.Indices[1] != 2 {
		t.Errorf("indices = %v, want [0 2]", r.Indices)
	}
}

func TestToggleAll(t *testing.T) {
	m := newModel([]string{"a", "b", "c"}, Options{Height: 10, Multi: true})
	feed(m, "shift+tab", "enter")
	if len(m.result().Indices) != 3 {
		t.Errorf("toggle-all should mark all 3, got %v", m.result().Indices)
	}
}

func TestAction(t *testing.T) {
	opts := Options{Height: 10, Actions: []Action{{Key: "ctrl+x", Name: "cherry-pick", NeedsSelection: true}}}
	m := newModel([]string{"c1", "c2"}, opts)
	feed(m, "down", "ctrl+x")
	r := m.result()
	if r.Action != "cherry-pick" {
		t.Errorf("action = %q, want cherry-pick", r.Action)
	}
	if r.Index != 1 {
		t.Errorf("index = %d, want 1", r.Index)
	}
}

func TestMultiEnterNoMarksFallsBackToCursor(t *testing.T) {
	m := newModel([]string{"a", "b", "c"}, Options{Height: 10, Multi: true})
	feed(m, "down", "enter") // nothing marked; cursor on b
	r := m.result()
	if len(r.Indices) != 1 || r.Indices[0] != 1 {
		t.Errorf("indices = %v, want [1] (highlighted fallback)", r.Indices)
	}
}

func TestFooter(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts Options
		want string
	}{
		{"no secondary", Options{}, "enter select · esc quit"},
		{"secondary", Options{Prompt: "go", Secondary: &Secondary{Hint: "create"}}, "enter go · ctrl+c create · esc quit"},
		{
			"multi with actions",
			Options{Prompt: "show", Multi: true, Actions: []Action{{Key: "ctrl+x", Name: "cherry-pick", Hint: "cherry-pick"}}},
			"enter show · tab mark · ctrl+x cherry-pick · esc quit",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.opts.Height = 10
			if got := newModel([]string{"a"}, tc.opts).footer(); got != "  "+tc.want+"\n" {
				t.Errorf("footer = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestInputFooter(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts InputOptions
		want string
	}{
		{"no secondary", InputOptions{Prompt: "commit message"}, "commit message · enter accept · esc quit"},
		{"secondary", InputOptions{Prompt: "suffix", Secondary: &Secondary{Hint: "skip"}}, "suffix · enter accept · ctrl+c skip · esc quit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := newInputModel(tc.opts).View().Content; !strings.HasSuffix(got, "\n  "+tc.want+"\n") {
				t.Errorf("prompt = %q, want footer %q", got, tc.want)
			}
		})
	}
}

func TestOutcomes(t *testing.T) {
	create := &Secondary{Hint: "create"}
	for _, tc := range []struct {
		name      string
		secondary *Secondary
		keys      []string
		want      Result
		done      bool
	}{
		{"esc quits", nil, []string{"b", "esc"}, Result{Outcome: OutcomeQuit, Index: -1, Query: "b"}, true},
		{"esc quits despite a secondary", create, []string{"esc"}, Result{Outcome: OutcomeQuit, Index: -1}, true},
		{"ctrl+c without a secondary quits", nil, []string{"ctrl+c"}, Result{Outcome: OutcomeQuit, Index: -1}, true},
		{"ctrl+c with a secondary chooses it", create, []string{"b", "ctrl+c"}, Result{Outcome: OutcomeSecondary, Index: -1, Query: "b"}, true},
		{"unmatched enter without a secondary stays", nil, []string{"z", "enter"}, Result{Outcome: OutcomeQuit, Index: -1, Query: "z"}, false},
		{"unmatched enter with a secondary chooses it", create, []string{"z", "enter"}, Result{Outcome: OutcomeSecondary, Index: -1, Query: "z"}, true},
		{"matched enter accepts", create, []string{"b", "enter"}, Result{Outcome: OutcomeAccept, Index: 1, Indices: []int{1}, Query: "b"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newModel([]string{"alpha", "beta"}, Options{Height: 10, Secondary: tc.secondary})
			feed(m, tc.keys...)
			if m.done != tc.done {
				t.Fatalf("done = %v, want %v", m.done, tc.done)
			}
			if got := m.result(); fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Errorf("result = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestInputOutcomes(t *testing.T) {
	skip := &Secondary{Hint: "skip"}
	for _, tc := range []struct {
		name      string
		secondary *Secondary
		key       string
		want      InputResult
	}{
		{"enter accepts", nil, "enter", InputResult{Outcome: OutcomeAccept, Value: "x"}},
		{"esc quits", skip, "esc", InputResult{Outcome: OutcomeQuit}},
		{"ctrl+c without a secondary quits", nil, "ctrl+c", InputResult{Outcome: OutcomeQuit}},
		{"ctrl+c with a secondary chooses it", skip, "ctrl+c", InputResult{Outcome: OutcomeSecondary}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newInputModel(InputOptions{Initial: "x", Secondary: tc.secondary})
			m.Update(key(tc.key))
			if got := m.result(); !m.done || got != tc.want {
				t.Errorf("done = %v, result = %+v; want %+v", m.done, got, tc.want)
			}
		})
	}
}

func TestPickerHeightEnv(t *testing.T) {
	t.Setenv("TREEMAN_PICKER_HEIGHT", "5")
	if h := pickerHeight(); h != 5 {
		t.Errorf("height = %d, want 5", h)
	}
	t.Setenv("TREEMAN_PICKER_HEIGHT", "nonsense")
	if h := pickerHeight(); h != defaultHeight {
		t.Errorf("height = %d, want default on junk", h)
	}
}

func TestBackspace(t *testing.T) {
	m := newModel([]string{"apple", "apricot", "cherry"}, Options{Height: 10})
	feed(m, "a", "p", "p") // "app" → apple only
	if len(m.filtered) != 1 {
		t.Fatalf("filtered = %v", m.filtered)
	}
	feed(m, "backspace", "backspace") // "a" → apple, apricot (cherry has no 'a')
	if len(m.filtered) != 2 {
		t.Errorf("after backspace filtered = %v, want 2", m.filtered)
	}
}

// The picker's query editing routes through bubbles/textinput, so it
// inherits caret movement and readline-style deletes. These tests pin
// the bindings callers now rely on (#37).
func TestCaretEditing(t *testing.T) {
	m := newModel([]string{"x"}, Options{Height: 10})
	feed(m, "a", "b", "c")
	feed(m, "left")
	feed(m, "X") // insert before the caret: abXc
	if got := m.input.Value(); got != "abXc" {
		t.Errorf("query = %q, want abXc", got)
	}
	feed(m, "home", "Y") // YabXc
	if got := m.input.Value(); got != "YabXc" {
		t.Errorf("query = %q, want YabXc", got)
	}
	feed(m, "end", "Z") // YabXcZ
	if got := m.input.Value(); got != "YabXcZ" {
		t.Errorf("query = %q, want YabXcZ", got)
	}
	// Forward delete at the caret removes the rune after it.
	feed(m, "home", "delete", "delete") // bXcZ
	if got := m.input.Value(); got != "bXcZ" {
		t.Errorf("query = %q, want bXcZ", got)
	}
}

func TestWordAndLineDeletes(t *testing.T) {
	m := newModel([]string{"x"}, Options{Height: 10})
	feed(m, "feature x")
	feed(m, "ctrl+w") // drop the last word, keep the space
	if got := m.input.Value(); got != "feature " {
		t.Errorf("after ctrl+w query = %q, want %q", got, "feature ")
	}
	feed(m, "ctrl+u") // clear to start
	if got := m.input.Value(); got != "" {
		t.Errorf("after ctrl+u query = %q, want empty", got)
	}
}

func TestEditingRefiltersLive(t *testing.T) {
	m := newModel([]string{"feature/a", "bugfix/b"}, Options{Height: 10})
	feed(m, "f", "e", "a") // feature/a
	if len(m.filtered) != 1 || m.filtered[0] != 0 {
		t.Fatalf("filtered = %v, want [0]", m.filtered)
	}
	// Backspacing down to "fe" still leaves feature/a; to "f" both.
	feed(m, "backspace")
	if len(m.filtered) != 1 {
		t.Fatalf("after one backspace filtered = %v", m.filtered)
	}
	feed(m, "backspace")
	if len(m.filtered) != 2 {
		t.Errorf("after two backspaces filtered = %v, want both", m.filtered)
	}
}

func TestListPaging(t *testing.T) {
	items := make([]string, 25)
	for i := range items {
		items[i] = fmt.Sprintf("item%02d", i)
	}
	m := newModel(items, Options{Height: 10})
	feed(m, "pgdown")
	if m.cursor != 10 {
		t.Errorf("after pgdown cursor = %d, want 10", m.cursor)
	}
	feed(m, "pgup")
	if m.cursor != 0 {
		t.Errorf("after pgup cursor = %d, want 0", m.cursor)
	}
	feed(m, "pgup") // clamps at 0
	if m.cursor != 0 {
		t.Errorf("pgup at top: cursor = %d, want 0", m.cursor)
	}
	for range 5 {
		feed(m, "pgdown")
	}
	if m.cursor != len(items)-1 {
		t.Errorf("pgdn overflow: cursor = %d, want %d", m.cursor, len(items)-1)
	}
}

func TestViewPlacesBlockCaretOverRuneWithoutSplittingText(t *testing.T) {
	m := newModel([]string{"x"}, Options{Height: 10})
	feed(m, "a", "b", "c", "left")
	v := m.View()
	if !strings.HasPrefix(v.Content, "❯ abc  ") {
		t.Errorf("prompt line = %q, want the query unbroken", v.Content)
	}
	assertBlockCaret(t, v.Cursor, 4)
}

func TestViewCaretCountsWideRunesByColumns(t *testing.T) {
	m := newModel([]string{"x"}, Options{Height: 10})
	feed(m, "漢", "a", "left")
	assertBlockCaret(t, m.View().Cursor, 4)
}

func TestViewHidesCaretOnExit(t *testing.T) {
	m := newModel([]string{"x"}, Options{Height: 10})
	feed(m, "enter")
	if c := m.View().Cursor; c != nil {
		t.Errorf("cursor after accept = %+v, want hidden", c)
	}
}

func TestInputPlacesBlockCaret(t *testing.T) {
	m := newInputModel(InputOptions{Placeholder: "type here"})
	v := m.View()
	if !strings.HasPrefix(v.Content, "❯ type here\n") {
		t.Errorf("placeholder line = %q", v.Content)
	}
	assertBlockCaret(t, v.Cursor, 2)

	m.Update(key("h"))
	m.Update(key("i"))
	m.Update(key("left"))
	v = m.View()
	if !strings.HasPrefix(v.Content, "❯ hi\n") {
		t.Errorf("input line = %q, want the value unbroken", v.Content)
	}
	assertBlockCaret(t, v.Cursor, 3)

	m.Update(key("esc"))
	if c := m.View().Cursor; c != nil {
		t.Errorf("cursor after esc = %+v, want hidden", c)
	}
}

func assertBlockCaret(t *testing.T, c *tea.Cursor, x int) {
	t.Helper()
	if c == nil {
		t.Fatal("no cursor rendered")
	}
	if c.X != x || c.Y != 0 || c.Shape != tea.CursorBlock || c.Blink {
		t.Errorf("cursor = %+v, want steady block at (%d, 0)", c, x)
	}
}

// drive runs a tea.Cmd chain from Init the way the bubbletea loop
// would, feeding each produced message back through Update until the
// chain ends.
func drive(m *model, cmd tea.Cmd) {
	for cmd != nil {
		msg := cmd()
		if msg == nil {
			return
		}
		_, cmd = m.Update(msg)
	}
}

func TestUpdatesReplaceRowsWhileOpen(t *testing.T) {
	items := []string{"a …", "b …", "plain"}
	updates := make(chan ItemUpdate, 2)
	m := newModel(items, Options{Height: 10, Values: []string{"a", "b", "plain"}, Updates: updates})
	feed(m, "down")
	updates <- ItemUpdate{Index: 1, Item: "b *"}
	updates <- ItemUpdate{Index: 0, Item: "a"}
	close(updates)
	drive(m, m.Init())

	if got := m.View().Content; !strings.Contains(got, "b *") || !strings.Contains(got, "  a\n") || strings.Contains(got, "…") {
		t.Errorf("view after updates = %q, want rows replaced", got)
	}
	feed(m, "enter")
	if r := m.result(); r.Index != 1 {
		t.Errorf("cursor moved by updates: index %d, want 1", r.Index)
	}
	if items[0] != "a …" {
		t.Errorf("caller's items mutated: %q", items[0])
	}
}

func TestUpdateOutOfRangeFails(t *testing.T) {
	updates := make(chan ItemUpdate, 1)
	m := newModel([]string{"a"}, Options{Height: 10, Updates: updates})
	updates <- ItemUpdate{Index: 3, Item: "x"}
	drive(m, m.Init())
	if m.err == nil {
		t.Error("out-of-range update accepted")
	}
}

func TestPastedTextFiltersLikeTypedText(t *testing.T) {
	m := newModel([]string{"alpha", "beta"}, Options{Height: 10})
	m.Update(tea.PasteMsg{Content: "bet"})
	if got := m.input.Value(); got != "bet" {
		t.Fatalf("query after paste = %q, want bet", got)
	}
	if len(m.filtered) != 1 || m.items[m.filtered[0]] != "beta" {
		t.Errorf("rows after pasting bet = %v, want only beta", m.filtered)
	}
}

func TestNotInteractiveIsAUsageError(t *testing.T) {
	cases := []struct {
		argument string
		want     string
	}{
		{"<branch>", "<branch> is required when not running in a terminal"},
		{"", "needs a terminal"},
	}
	for _, tc := range cases {
		err := notInteractive(tc.argument)
		if err.Error() != tc.want {
			t.Errorf("notInteractive(%q) = %q, want %q", tc.argument, err, tc.want)
		}
		if cli_err.ExitCode(err) != cli_err.KindUsage.ExitCode() {
			t.Errorf("notInteractive(%q) exit code = %d, want the usage code", tc.argument, cli_err.ExitCode(err))
		}
	}
}
