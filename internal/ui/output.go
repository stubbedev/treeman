package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// Mode is how a command prints its result on stdout.
type Mode uint8

const (
	// ModeHuman is styled text for a person at a terminal: colour,
	// aligned tables with a header, cells fitted to the width.
	ModeHuman Mode = iota + 1
	// ModePlain is text for a program: tab-separated columns, no header,
	// no colour, no truncation, one record per line.
	ModePlain
	// ModeJSON is one JSON document (JSON Lines for a stream).
	ModeJSON
)

// The global flags that choose the output mode and silence stderr.
const (
	JSONFlagName  = "json"
	PlainFlagName = "plain"
	QuietFlagName = "quiet"
)

// ResolveMode picks the mode from --json, --plain and whether stdout is
// a terminal: human at a terminal, plain otherwise, unless a flag says
// which.
func ResolveMode(asJSON, plain, stdoutTerminal bool) (Mode, error) {
	switch {
	case asJSON && plain:
		return 0, fmt.Errorf("--%s and --%s are mutually exclusive", JSONFlagName, PlainFlagName)
	case asJSON:
		return ModeJSON, nil
	case plain, !stdoutTerminal:
		return ModePlain, nil
	default:
		return ModeHuman, nil
	}
}

// Output is where a command writes: its result on stdout in the chosen
// mode, everything else on stderr. Status lines, hints and warnings are
// dropped under --quiet; errors never are.
type Output struct {
	mode           Mode
	quiet          bool
	stdout         io.Writer
	stderr         io.Writer
	stderrTerminal bool
}

// OutputConfig is what an Output is built from.
type OutputConfig struct {
	Mode           Mode
	Quiet          bool
	Stdout         io.Writer
	Stderr         io.Writer
	StderrTerminal bool
}

// NewOutput builds the Output of one invocation.
func NewOutput(c OutputConfig) *Output {
	return &Output{mode: c.Mode, quiet: c.Quiet, stdout: c.Stdout, stderr: c.Stderr, stderrTerminal: c.StderrTerminal}
}

// Mode is the mode results are printed in.
func (o *Output) Mode() Mode { return o.mode }

// Stdout is the result stream, for a text renderer.
func (o *Output) Stdout() io.Writer { return o.stdout }

// Stderr is the stream for everything that is not the result.
func (o *Output) Stderr() io.Writer { return o.stderr }

// Result prints a command's result: v as one JSON document in JSON
// mode, otherwise whatever text writes to stdout.
func (o *Output) Result(v any, text func(w io.Writer)) error {
	if o.mode == ModeJSON {
		return writeJSON(o.stdout, v)
	}
	text(o.stdout)
	return nil
}

// JSON prints v as the JSON document of a command whose result exists
// only in JSON mode.
func (o *Output) JSON(v any) error {
	return writeJSON(o.stdout, v)
}

// Record prints one record of a stream as a JSON Lines line.
func (o *Output) Record(v any) error {
	return writeJSON(o.stdout, v)
}

func writeJSON(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("encode the result as JSON: %w", err)
	}
	if _, err := w.Write(append(b, '\n')); err != nil {
		return fmt.Errorf("write the result: %w", err)
	}
	return nil
}

// Table prints t on stdout: aligned under a header and fitted to the
// terminal in human mode, tab-separated without a header in plain mode.
func (o *Output) Table(t *Table) {
	if o.mode == ModeHuman {
		t.SetWidth(TermWidth()).Render(o.stdout)
		return
	}
	t.RenderTSV(o.stdout)
}

// Success reports something that worked, on stderr.
func (o *Output) Success(format string, args ...any) {
	o.status(Green(SymSuccess) + " " + fmt.Sprintf(format, args...))
}

// Info reports a fact, on stderr.
func (o *Output) Info(format string, args ...any) {
	o.status(Blue(SymInfo) + " " + fmt.Sprintf(format, args...))
}

// Warn reports something that went wrong without failing the command,
// on stderr.
func (o *Output) Warn(format string, args ...any) {
	o.status(Yellow(SymWarn) + " " + fmt.Sprintf(format, args...))
}

// Hint suggests a next step, indented under the line above, on stderr.
func (o *Output) Hint(format string, args ...any) {
	o.status("  " + Dim(fmt.Sprintf(format, args...)))
}

// Error reports a failure on stderr, also under --quiet.
func (o *Output) Error(format string, args ...any) {
	fprintln(o.stderr, Red(SymError)+" "+fmt.Sprintf(format, args...))
}

func (o *Output) status(line string) {
	if o.quiet {
		return
	}
	fprintln(o.stderr, line)
}

// LiveProgress reports whether an in-place progress line may be drawn:
// stderr is a terminal and --quiet is not set.
func (o *Output) LiveProgress() bool {
	return o.stderrTerminal && !o.quiet
}

// Live redraws the in-place progress line on stderr. Only call it when
// LiveProgress is true.
func (o *Output) Live(line string) {
	o.ClearLive()
	_, _ = fmt.Fprint(o.stderr, Dim(Truncate(line, TermWidth())))
}

// ClearLive wipes the in-place progress line, if one may have been
// drawn.
func (o *Output) ClearLive() {
	if o.LiveProgress() {
		_, _ = fmt.Fprint(o.stderr, "\r\x1b[2K")
	}
}

// Paged runs page with stdout piped through $PAGER (less -FRX when
// unset) in human mode, and with o unchanged in the other modes, which
// are never paged.
func (o *Output) Paged(page func(*Output) error) error {
	if o.mode != ModeHuman {
		return page(o)
	}
	p, err := startPager(o.stdout)
	if err != nil {
		return fmt.Errorf("--pager: %w", err)
	}
	paged := *o
	paged.stdout = p
	perr := page(&paged)
	return errors.Join(perr, p.Close())
}

type outputKey struct{}

// WithOutput attaches the invocation's Output to ctx.
func WithOutput(ctx context.Context, o *Output) context.Context {
	return context.WithValue(ctx, outputKey{}, o)
}

// ErrNoOutput is the failure of OutputFrom on a context the root
// command did not prepare.
var ErrNoOutput = errors.New("ui: no Output in the context; the root command's Before attaches it")

// OutputFrom is the Output attached by WithOutput. A context without
// one is a wiring bug, so it panics with ErrNoOutput.
func OutputFrom(ctx context.Context) *Output {
	o, ok := ctx.Value(outputKey{}).(*Output)
	if !ok {
		panic(ErrNoOutput)
	}
	return o
}

// tsvCell flattens a cell to one tab-free line without styling.
func tsvCell(s string) string {
	return strings.NewReplacer("\t", " ", "\n", " ", "\r", " ").Replace(StripANSI(s))
}
