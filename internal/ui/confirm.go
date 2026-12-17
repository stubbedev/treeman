package ui

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/mattn/go-isatty"

	"github.com/stubbedev/treeman/internal/cli_err"
)

// Answer is what a confirmation means when the user just presses Enter.
type Answer uint8

const (
	// AnswerNo makes Enter decline: only y/yes proceeds.
	AnswerNo Answer = iota
	// AnswerYes makes Enter proceed: only n/no declines.
	AnswerYes
)

// YesFlagName names the global flag that answers every confirmation.
const YesFlagName = "yes"

var assumeYes bool

// SetAssumeYes records whether the global --yes was given. The CLI's
// root command sets it once, before any command action runs.
func SetAssumeYes(v bool) {
	assumeYes = v
}

// promptEnv is everything a confirmation depends on outside its
// arguments.
type promptEnv struct {
	in        io.Reader
	out       io.Writer
	terminal  bool
	assumeYes bool
}

// Confirm asks question on stderr, after the detail lines, and reports
// whether to proceed. With --yes it proceeds without asking and says
// so on stderr. Without --yes and without a terminal on stdin nobody
// can answer: it returns a clierr usage error naming --yes and
// carrying the question and details, so the caller can decide.
func Confirm(question string, def Answer, details ...string) (bool, error) {
	return confirm(terminalEnv(), question, def, details)
}

// RequireConfirmation asks question like Confirm and fails with a
// conflict error when it is declined: a refusal --yes would have
// passed.
func RequireConfirmation(question string, def Answer, details ...string) error {
	return requireConfirmation(terminalEnv(), question, def, details)
}

// terminalEnv is the process's stdin and stderr, and --yes.
func terminalEnv() promptEnv {
	return promptEnv{
		in:        os.Stdin,
		out:       os.Stderr,
		terminal:  isatty.IsTerminal(os.Stdin.Fd()) || isatty.IsCygwinTerminal(os.Stdin.Fd()),
		assumeYes: assumeYes,
	}
}

func requireConfirmation(env promptEnv, question string, def Answer, details []string) error {
	confirmed, err := confirm(env, question, def, details)
	if err != nil {
		return err
	}
	if !confirmed {
		return cli_err.Classify(cli_err.KindConflict, fmt.Errorf("declined: %s", question))
	}
	return nil
}

func confirm(env promptEnv, question string, def Answer, details []string) (bool, error) {
	if env.assumeYes {
		writeDetails(env.out, details)
		_, _ = fmt.Fprintf(env.out, "%s %s %s yes (%s)\n", Yellow(SymWarn), question, SymArrow, "--"+YesFlagName)
		return true, nil
	}
	if !env.terminal {
		var b strings.Builder
		b.WriteString("confirmation required; pass --" + YesFlagName + "\n  " + question)
		for _, d := range details {
			b.WriteString("\n  " + d)
		}
		return false, cli_err.Usagef("%s", b.String())
	}
	writeDetails(env.out, details)
	_, _ = fmt.Fprint(env.out, Yellow(SymWarn)+" "+question+" "+choices(def)+": ")
	line, err := bufio.NewReader(env.in).ReadString('\n')
	if errors.Is(err, io.EOF) && line == "" {
		return false, nil
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return false, fmt.Errorf("read the answer to %q: %w", question, err)
	}
	return accepts(def, line), nil
}

func writeDetails(w io.Writer, details []string) {
	for _, d := range details {
		_, _ = fmt.Fprintln(w, "  "+d)
	}
}

func choices(def Answer) string {
	if def == AnswerYes {
		return "[" + Green("Y") + "/" + Red("n") + "]"
	}
	return "[y/N]"
}

func accepts(def Answer, line string) bool {
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true
	case "n", "no":
		return false
	}
	return def == AnswerYes
}
