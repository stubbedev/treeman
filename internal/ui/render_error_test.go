package ui

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/pkg/cli_out"
	"github.com/stubbedev/treeman/pkg/rpc"
)

// render is RenderError's output for err.
func render(err error) string {
	var b bytes.Buffer
	RenderError(&b, err)
	return b.String()
}

// TestRenderErrorOutput pins the #73 acceptance criteria: refusal
// errors name their remediation command as a distinct run: line,
// wrapped errors render cause and wrapper on separate lines, and known
// error classes get their curated hint even without a backticked
// command.
func TestRenderErrorOutput(t *testing.T) {
	t.Run("a backticked command in the message is not repeated as a run hint", func(t *testing.T) {
		msg := `no worktree matches "KON-14779"; see ` + "`treeman worktree list`"
		serr := render(cli_err.Classify(cli_err.KindNotFound, errors.New(msg)))
		if want := "✗ " + msg + "\n"; serr != want {
			t.Errorf("got:\n%s\nwant:\n%s", serr, want)
		}
	})

	t.Run("a known class whose command the message names gets no run hint", func(t *testing.T) {
		serr := render(fmt.Errorf("list services: start it with `treeman daemon start`: %w", errors.New("daemon unreachable")))
		if strings.Contains(serr, "run:") {
			t.Errorf("run hint repeats the message:\n%s", serr)
		}
	})

	t.Run("wrapped error renders each layer", func(t *testing.T) {
		cause := errors.New("connection refused")
		serr := render(fmt.Errorf("finalize: %w", cause))
		if !strings.Contains(serr, "finalize:") || !strings.Contains(serr, "↳ connection refused") {
			t.Errorf("cause chain not rendered:\n%s", serr)
		}
	})

	t.Run("a wrapper with its cause's message is not repeated", func(t *testing.T) {
		serr := render(classified{errors.New("no worktree matches \"x\"")})
		if n := strings.Count(serr, `no worktree matches "x"`); n != 1 {
			t.Errorf("message rendered %d times, want once:\n%s", n, serr)
		}
	})

	t.Run("a single-target delete refusal renders its message once", func(t *testing.T) {
		msg := `worktree /home/x/.worktrees/9.63.0 is in use by pid 165801 "-zsh" (working directory); stop those processes or move them out of it, then retry`
		serr := render(errors.Join(cli_err.Classify(cli_err.KindConflict, errors.New(msg))))
		if n := strings.Count(serr, msg); n != 1 {
			t.Errorf("message rendered %d times, want once:\n%s", n, serr)
		}
		if strings.Contains(serr, "↳") {
			t.Errorf("no cause line expected:\n%s", serr)
		}
	})

	t.Run("a cause already rendered as an earlier cause is not repeated", func(t *testing.T) {
		daemon := &rpc.CodedError{Code: cli_out.CodeConflict, Message: "worktree in use"}
		serr := render(fmt.Errorf("delete: %w", errors.Join(daemon, classified{daemon})))
		if n := strings.Count(serr, "↳ worktree in use"); n != 1 {
			t.Errorf("cause rendered %d times, want once:\n%s", n, serr)
		}
	})

	t.Run("joined errors each get a cause line", func(t *testing.T) {
		joined := errors.Join(errors.New("left failed"), errors.New("right failed"))
		serr := render(fmt.Errorf("teardown: %w", joined))
		for _, want := range []string{"↳ left failed", "↳ right failed"} {
			if n := strings.Count(serr, want); n != 1 {
				t.Errorf("%q rendered %d times, want once:\n%s", want, n, serr)
			}
		}
	})

	t.Run("known class gets curated hint", func(t *testing.T) {
		serr := render(fmt.Errorf("run prepare: %w", errors.New("daemon unreachable")))
		if !strings.Contains(serr, "run: treeman daemon start") {
			t.Errorf("known-class hint missing:\n%s", serr)
		}
	})
}

// TestRenderErrorJSON pins the error line of --json: one JSON object on
// one line carrying the stable code and the message.
func TestRenderErrorJSON(t *testing.T) {
	var b bytes.Buffer
	RenderErrorJSON(&b, fmt.Errorf("show: %w", cli_err.Classify(cli_err.KindNotFound, errors.New(`no worktree matches "x"`))))
	line := strings.TrimSuffix(b.String(), "\n")
	if strings.Contains(line, "\n") {
		t.Fatalf("the error must be one line, got %q", b.String())
	}
	var got cli_out.Error
	if err := json.Unmarshal([]byte(line), &got); err != nil {
		t.Fatalf("not JSON: %q: %v", line, err)
	}
	want := cli_out.Error{Error: cli_out.ErrorBody{Code: cli_out.CodeNotFound, Message: `show: no worktree matches "x"`}}
	if got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

type classified struct{ cause error }

func (c classified) Error() string { return c.cause.Error() }
func (c classified) Unwrap() error { return c.cause }
