// Package clierr holds the typed errors the treeman CLI maps to exit
// codes, so a script can branch on the exit status alone.
package clierr

import (
	"errors"
	"fmt"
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
)

var exitCodes = [...]int{
	KindUsage: 2,
}

// ExitCode is the process exit status for an error of kind k.
func (k Kind) ExitCode() int {
	return exitCodes[k]
}

// Error is a CLI error of a known Kind.
type Error struct {
	Kind    Kind
	Message string
}

func (e *Error) Error() string {
	return e.Message
}

// Usagef builds a KindUsage error.
func Usagef(format string, args ...any) error {
	return &Error{Kind: KindUsage, Message: fmt.Sprintf(format, args...)}
}

// KindOf reports the Kind of the first Error in err's chain.
func KindOf(err error) (Kind, bool) {
	var e *Error
	if !errors.As(err, &e) {
		return 0, false
	}
	return e.Kind, true
}

// ExitCode maps err to the process exit status: its Kind's code, or
// ExitFailure for an error without one.
func ExitCode(err error) int {
	if kind, ok := KindOf(err); ok {
		return kind.ExitCode()
	}
	return ExitFailure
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
