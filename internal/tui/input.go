package tui

import (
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
}

// Input runs a single-line text prompt and returns the entered string.
// Enter accepts (empty is allowed — the caller decides what "" means);
// Ctrl+C / Esc returns ErrCanceled. UI renders to stderr, keys from
// stdin, matching the pickers.
func Input(opts InputOptions) (string, error) {
	if err := requireTerminalFor(opts.Argument); err != nil {
		return "", err
	}
	ui.EnableColorForStderr()
	m := &inputModel{ti: newLineEditor(opts.Initial, opts.Placeholder), label: opts.Prompt}
	p := tea.NewProgram(m, tea.WithOutput(os.Stderr), tea.WithInput(os.Stdin))
	final, err := p.Run()
	if err != nil {
		return "", err
	}
	fm, ok := final.(*inputModel)
	if !ok {
		return "", ErrCanceled
	}
	if fm.aborted {
		return "", ErrAborted
	}
	if fm.canceled {
		return "", ErrCanceled
	}
	return strings.TrimRight(fm.ti.Value(), " "), nil
}

type inputModel struct {
	ti       textinput.Model
	label    string
	canceled bool // Ctrl+C — cancel this step
	aborted  bool // Esc — quit the whole command
	done     bool
}

func (m *inputModel) Init() tea.Cmd { return nil }

func (m *inputModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if key, ok := msg.(tea.KeyPressMsg); ok {
		switch key.String() {
		case "esc":
			m.aborted = true
			return m, tea.Quit
		case "ctrl+c":
			m.canceled = true
			return m, tea.Quit
		case "enter":
			m.done = true
			return m, tea.Quit
		}
	}
	var cmd tea.Cmd
	m.ti, cmd = m.ti.Update(msg)
	return m, cmd
}

func (m *inputModel) View() tea.View {
	content, caret := m.render()
	v := tea.NewView(content)
	v.Cursor = caret
	return v
}

func (m *inputModel) render() (string, *tea.Cursor) {
	if m.done || m.canceled || m.aborted {
		return "", nil
	}
	label := m.label
	if label == "" {
		label = "input"
	}
	hint := "  " + ui.Dim(label+" "+ui.SymDot+" enter accept "+ui.SymDot+" esc cancel")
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
