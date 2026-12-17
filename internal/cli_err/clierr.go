// Package cli_err holds the typed errors the treeman CLI maps to exit
// codes and to the stable error codes of --json, so a script can branch
// on either alone.
package cli_err

import (
	"errors"
	"fmt"

	"github.com/stubbedev/treeman/pkg/cli_out"
)

// ExitFailure is the exit code of an error that carries no Kind: the
// operation ran and failed.
const ExitFailure = 1

// Kind classifies a CLI error by what the caller can do about it.
type Kind uint8

const (
	// KindUsage is an invocation that cannot run as given: a missing
	// argument, or a confirmation nobody was there to answer.
	KindUsage Kind = iota + 1
	// KindNotFound is a name that matches nothing: no such worktree,
	// repo, store or field.
	KindNotFound
	// KindAmbiguous is a name that matches several things equally well.
	KindAmbiguous
	// KindDaemonUnavailable is a command that needs treemand while it is
	// not reachable.
	KindDaemonUnavailable
	// KindTimeout is a wait that gave up; the work may still be running.
	KindTimeout
	// KindConflict is a refusal by a safety check: a dirty worktree, one
	// in use by another process, or a confirmation that was declined.
	KindConflict
	// KindInterrupted is a command stopped by SIGINT or SIGTERM.
	KindInterrupted
)

type kindInfo struct {
	exit int
	code cli_out.ErrorCode
}

var kinds = [...]kindInfo{
	KindUsage:             {2, cli_out.CodeUsage},
	KindNotFound:          {4, cli_out.CodeNotFound},
	KindAmbiguous:         {ExitFailure, cli_out.CodeAmbiguous},
	KindDaemonUnavailable: {3, cli_out.CodeDaemonUnavailable},
	KindTimeout:           {5, cli_out.CodeTimeout},
	KindConflict:          {6, cli_out.CodeConflict},
	KindInterrupted:       {130, cli_out.CodeInterrupted},
}

// Kinds lists every Kind.
func Kinds() []Kind {
	out := make([]Kind, 0, len(kinds)-1)
	for k := KindUsage; int(k) < len(kinds); k++ {
		out = append(out, k)
	}
	return out
}

// ExitCode is the process exit status for an error of kind k.
func (k Kind) ExitCode() int {
	return kinds[k].exit
}

// Code is the stable --json error code of kind k.
func (k Kind) Code() cli_out.ErrorCode {
	return kinds[k].code
}

// Error is a CLI error of a known Kind. Cause, when set, is the typed
// error it classifies, reachable through errors.As.
type Error struct {
	Kind    Kind
	Message string
	Cause   error
}

func (e *Error) Error() string {
	return e.Message
}

func (e *Error) Unwrap() error {
	return e.Cause
}

// ErrorCode is the stable --json error code of e's Kind.
func (e *Error) ErrorCode() cli_out.ErrorCode {
	return e.Kind.Code()
}

// Coded is an error that carries its stable error code: an *Error, or
// one decoded from another process, such as a failure treemand reported
// over its socket.
type Coded interface {
	error
	ErrorCode() cli_out.ErrorCode
}

// kindOfCode is the Kind whose stable error code is code.
func kindOfCode(code cli_out.ErrorCode) (Kind, bool) {
	for _, k := range Kinds() {
		if k.Code() == code {
			return k, true
		}
	}
	return 0, false
}

// Usagef builds a KindUsage error.
func Usagef(format string, args ...any) error {
	return &Error{Kind: KindUsage, Message: fmt.Sprintf(format, args...)}
}

// Classify gives err the kind k, keeping it reachable through
// errors.As and its message unchanged.
func Classify(k Kind, err error) error {
	return &Error{Kind: k, Message: err.Error(), Cause: err}
}

// KindOf reports the Kind of the first Coded error in err's chain whose
// code names one.
func KindOf(err error) (Kind, bool) {
	var e Coded
	if !errors.As(err, &e) {
		return 0, false
	}
	return kindOfCode(e.ErrorCode())
}

// ExitCode maps err to the process exit status: its Kind's code, or
// ExitFailure for an error without one.
func ExitCode(err error) int {
	if kind, ok := KindOf(err); ok {
		return kind.ExitCode()
	}
	return ExitFailure
}

// Code maps err to its stable --json error code: its Kind's code, or
// cli_out.CodeFailed for an error without one.
func Code(err error) cli_out.ErrorCode {
	if kind, ok := KindOf(err); ok {
		return kind.Code()
	}
	return cli_out.CodeFailed
}

// InCommand rewrites a KindUsage error as one prefixed with the command
// that was misused and followed by its usage line. Any other error is
// returned unchanged.
func InCommand(err error, command, usage string) error {
	if kind, ok := KindOf(err); !ok || kind != KindUsage {
		return err
	}
	return &Error{Kind: KindUsage, Message: fmt.Sprintf("%s: %s\nusage: %s", command, err, usage)}
}
