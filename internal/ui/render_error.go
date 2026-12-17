package ui

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/pkg/cli_out"
)

// knownHints maps error-substring classes to a suggested next command,
// so failures that span many call sites get one curated remediation
// (the UX doctor's --fix hints already model).
var knownHints = []struct {
	match string
	hint  string
}{
	{"daemon unreachable", "treeman daemon start"},
	{"registry drift", "treeman doctor --fix"},
	{"schema out of date", "treeman doctor --fix"},
}

// RenderError prints err to w as: a red ✗ line with the top-level
// message, one dim indented line per unwrapped/joined cause, and — when
// a known error class has a remediation the rendered text does not
// already spell out in backticks — a dim `run: <cmd>` hint (#73).
// NO_COLOR / non-TTY output degrades to plain text.
func RenderError(w io.Writer, err error) {
	shown := append([]string{err.Error()}, causes(err)...)
	fprintln(w, Red(SymError)+" "+shown[0])
	for _, cause := range shown[1:] {
		fprintln(w, "  "+Dim("↳ "+cause))
	}
	if cmd, ok := hintCommand(strings.Join(shown, "\n")); ok {
		fprintln(w, "  "+Dim("run: "+cmd))
	}
}

// RenderErrorJSON prints err to w as the one-line error document of
// JSON mode, classified by its stable code.
func RenderErrorJSON(w io.Writer, err error) {
	b, merr := json.Marshal(cli_out.Error{Error: cli_out.ErrorBody{Code: cli_err.Code(err), Message: err.Error()}})
	if merr != nil {
		panic(fmt.Sprintf("encode the error document of %q: %v", err, merr))
	}
	fprintln(w, string(b))
}

// causes flattens the message lines of err's Unwrap chain and Join
// trees (root-first, without the top-level message itself), so
// `fmt.Errorf("finalize: %w", cause)` renders cause and wrapper on
// separate lines. A line already rendered — the top line or an earlier
// cause — is not repeated, whatever the chain shape: a
// classifying wrapper (cli_err.Classify) has its cause's message, and a
// Join's message is its children's lines.
func causes(err error) []string {
	topLine, _, _ := strings.Cut(err.Error(), "\n")
	seen := map[string]bool{topLine: true}
	var out []string
	add := func(msg string) {
		for line := range strings.SplitSeq(msg, "\n") {
			if !seen[line] {
				seen[line] = true
				out = append(out, line)
			}
		}
	}
	var walk func(e error)
	visit := func(inner error) {
		if inner == nil {
			return
		}
		add(inner.Error())
		walk(inner)
	}
	walk = func(e error) {
		switch x := e.(type) { //nolint:errorlint // walking the unwrap chain is the point here, not matching a target type
		case interface{ Unwrap() error }:
			visit(x.Unwrap())
		case interface{ Unwrap() []error }:
			for _, inner := range x.Unwrap() {
				visit(inner)
			}
		}
	}
	walk(err)
	return out
}

// hintCommand is the curated remediation of the first known error
// class shown names, unless shown already names that command in
// backticks.
func hintCommand(shown string) (string, bool) {
	for _, kh := range knownHints {
		if strings.Contains(shown, kh.match) {
			return kh.hint, !strings.Contains(shown, "`"+kh.hint+"`")
		}
	}
	return "", false
}
