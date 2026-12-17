package ui

import (
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"

	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/pkg/cli_out"
)

// cmdHintRe finds a backticked shell command inside an error message —
// the convention error authors use to embed the remediation command.
var cmdHintRe = regexp.MustCompile("`([^`]+)`")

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
// the leaf message or a known error class names a backticked command —
// a dim `run: <cmd>` hint (#73). NO_COLOR / non-TTY output degrades to
// plain text.
func RenderError(w io.Writer, err error) {
	fprintln(w, Red(SymError)+" "+err.Error())
	for _, cause := range causes(err) {
		fprintln(w, "  "+Dim("↳ "+cause))
	}
	for _, cmd := range hintCommands(err) {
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

// hintCommands collects the remediation commands for err: a curated
// known-class match first, then backticked commands found in the leaf
// (deepest) message only — wrapper context like `finalize: ...` must
// not resurrect hints from prose. Sorted + deduped.
func hintCommands(err error) []string {
	var cmds []string
	msg := err.Error()
	for _, kh := range knownHints {
		if strings.Contains(msg, kh.match) {
			cmds = append(cmds, kh.hint)
			break
		}
	}
	if leaf := deepest(err); leaf != nil {
		for _, m := range cmdHintRe.FindAllStringSubmatch(leaf.Error(), -1) {
			cmds = append(cmds, m[1])
		}
	}
	sort.Strings(cmds)
	return slicesCompact(cmds)
}

// deepest returns the last error in the unwrap chain (the leaf
// message a caller actually wrote).
func deepest(err error) error {
	for {
		switch x := err.(type) { //nolint:errorlint // walking the unwrap chain is the point here, not matching a target type
		case interface{ Unwrap() error }:
			if inner := x.Unwrap(); inner != nil {
				err = inner
				continue
			}
		case interface{ Unwrap() []error }:
			joined := x.Unwrap()
			if len(joined) == 0 {
				return err
			}
			return joined[len(joined)-1]
		}
		return err
	}
}

func slicesCompact(sorted []string) []string {
	out := sorted[:0]
	var prev string
	for i, s := range sorted {
		if i == 0 || s != prev {
			out = append(out, s)
		}
		prev = s
	}
	return out
}
