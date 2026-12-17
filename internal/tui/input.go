package tui

import (
	"cmp"
	"fmt"
	"os"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/stubbedev/treeman/internal/ui"
)

// InputOptions configure a single-line text prompt.
type InputOptions struct {
	Argument    string // the argument the prompt stands in for; see Options.Argument
	Prompt      string // hint text, e.g. "commit message"
	Initial     string // pre-filled value
	Placeholder string
	Secondary   *Secondary
}

// InputResult is the outcome of a prompt; Value is set only for
// OutcomeAccept.
type InputResult struct {
	Outcome Outcome
	Value   string
}

// Input runs a single-line text prompt. Enter accepts (empty is
// allowed — the caller decides what "" means). UI renders to stderr,
// keys from stdin, matching the pickers.
func Input(opts InputOptions) (InputResult, error) {
	if err := requireTerminalFor(opts.Argument); err != nil {
		return InputResult{}, err
	}
	ui.EnableColorForStderr()
	p := tea.NewProgram(newInputModel(opts), tea.WithOutput(os.Stderr), tea.WithInput(os.Stdin))
	final, err := p.Run()
	if err != nil {
		return InputResult{}, fmt.Errorf("tui: run the %q prompt: %w", opts.Prompt, err)
	}
	fm, ok := final.(*inputModel)
	if !ok {
		return InputResult{}, fmt.Errorf("tui: the %q prompt ended with an unexpected model %T", opts.Prompt, final)
	}
	return fm.result(), nil
}

type inputModel struct {
	ti      textinput.Model
	opts    InputOptions
	outcome Outcome
	done    bool
}

func newInputModel(opts InputOptions) *inputModel {
	return &inputModel{ti: newLineEditor(opts.Initial, opts.Placeholder), opts: opts}
}

func (m *inputModel) Init() tea.Cmd { return nil }

func (m *inputModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if key, ok := msg.(tea.KeyPressMsg); ok {
		switch key.String() {
		case keyEsc:
			return m, m.finish(OutcomeQuit)
		case keyCtrlC:
			return m, m.finish(m.opts.Secondary.outcome())
		case keyEnter:
			return m, m.finish(OutcomeAccept)
		}
	}
	var cmd tea.Cmd
	m.ti, cmd = m.ti.Update(msg)
	return m, cmd
}

func (m *inputModel) finish(o Outcome) tea.Cmd {
	m.outcome = o
	m.done = true
	return tea.Quit
}

func (m *inputModel) result() InputResult {
	if m.outcome != OutcomeAccept {
		return InputResult{Outcome: m.outcome}
	}
	return InputResult{Outcome: m.outcome, Value: strings.TrimRight(m.ti.Value(), " ")}
}

func (m *inputModel) View() tea.View {
	content, caret := m.render()
	v := tea.NewView(content)
	v.Cursor = caret
	return v
}

func (m *inputModel) render() (string, *tea.Cursor) {
	if m.done {
		return "", nil
	}
	hint := "  " + ui.Dim(cmp.Or(m.opts.Prompt, "input")+hintSep+keyHints("accept", nil, m.opts.Secondary))
	line, caret := editorLine(m.ti)
	return line + "\n" + hint + "\n", caret
}

func newLineEditor(value, placeholder string) textinput.Model {
	ti := textinput.New()
	ti.Prompt = ui.Cyan(ui.SymPointer + " ")
	ti.Placeholder = placeholder
	ti.SetValue(value)
	ti.CursorEnd()
	ti.Focus()
	ti.SetVirtualCursor(false)
	return ti
}

func editorLine(ti textinput.Model) (string, *tea.Cursor) {
	value := []rune(ti.Value())
	caret := tea.NewCursor(ansi.StringWidth(ti.Prompt+string(value[:ti.Position()])), 0)
	caret.Blink = false
	if len(value) == 0 && ti.Placeholder != "" {
		return ti.Prompt + ui.Dim(ti.Placeholder), caret
	}
	return ti.Prompt + string(value), caret
}
