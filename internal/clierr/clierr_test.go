package clierr

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stubbedev/treeman/pkg/cliout"
)

func TestExitCode(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"untyped", errors.New("boom"), ExitFailure},
		{"usage", Usagef("x is required"), 2},
		{"wrapped usage", fmt.Errorf("context: %w", Usagef("x is required")), 2},
		{"not found", Classify(KindNotFound, errors.New("no worktree matches \"x\"")), 4},
		{"wrapped not found", fmt.Errorf("show: %w", Classify(KindNotFound, errors.New("gone"))), 4},
		{"ambiguous", Classify(KindAmbiguous, errors.New("two match")), ExitFailure},
		{"daemon unavailable", Classify(KindDaemonUnavailable, errors.New("down")), 3},
		{"timeout", Classify(KindTimeout, errors.New("slow")), 5},
		{"conflict", Classify(KindConflict, errors.New("dirty")), 6},
		{"interrupted", Classify(KindInterrupted, errors.New("signal")), 130},
		{"coded by another process", fmt.Errorf("daemon: %w", remoteError{cliout.CodeNotFound}), 4},
		{"coded as failed", remoteError{cliout.CodeFailed}, ExitFailure},
		{"coded with an unknown code", remoteError{"from_a_newer_daemon"}, ExitFailure},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ExitCode(tc.err); got != tc.want {
				t.Errorf("ExitCode(%v) = %d, want %d", tc.err, got, tc.want)
			}
		})
	}
}

func TestInCommand(t *testing.T) {
	plain := errors.New("boom")
	if got := InCommand(plain, "treeman x", "treeman x [y]"); !errors.Is(got, plain) {
		t.Errorf("an untyped error must pass through unchanged, got %v", got)
	}
	got := InCommand(fmt.Errorf("pick: %w", Usagef("<y> is required")), "treeman x", "treeman x [y]")
	want := "treeman x: pick: <y> is required\nusage: treeman x [y]"
	if got.Error() != want {
		t.Errorf("message = %q, want %q", got.Error(), want)
	}
	if ExitCode(got) != KindUsage.ExitCode() {
		t.Errorf("exit code = %d, want the usage code", ExitCode(got))
	}
}

type causeError struct{ name string }

func (e *causeError) Error() string { return "no " + e.name }

func TestCode(t *testing.T) {
	cases := []struct {
		err  error
		want cliout.ErrorCode
	}{
		{errors.New("boom"), cliout.CodeFailed},
		{Usagef("x is required"), cliout.CodeUsage},
		{fmt.Errorf("show: %w", Classify(KindNotFound, errors.New("gone"))), cliout.CodeNotFound},
		{Classify(KindAmbiguous, errors.New("two match")), cliout.CodeAmbiguous},
		{Classify(KindDaemonUnavailable, errors.New("down")), cliout.CodeDaemonUnavailable},
		{Classify(KindTimeout, errors.New("slow")), cliout.CodeTimeout},
		{Classify(KindConflict, errors.New("dirty")), cliout.CodeConflict},
	}
	for _, tc := range cases {
		if got := Code(tc.err); got != tc.want {
			t.Errorf("Code(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}

func TestEveryErrorCodeHasAKind(t *testing.T) {
	produced := map[cliout.ErrorCode]bool{cliout.CodeFailed: true}
	for _, k := range Kinds() {
		produced[k.Code()] = true
	}
	for _, code := range cliout.ErrorCodes {
		if !produced[code] {
			t.Errorf("error code %q is documented but no error produces it", code)
		}
	}
	if len(produced) != len(cliout.ErrorCodes) {
		t.Errorf("%d codes are produced, %d documented", len(produced), len(cliout.ErrorCodes))
	}
}

func TestClassifyKeepsItsCause(t *testing.T) {
	err := Classify(KindNotFound, &causeError{name: "x"})
	var cause *causeError
	if !errors.As(err, &cause) || cause.name != "x" {
		t.Fatalf("errors.As(%v) did not reach the cause", err)
	}
	if err.Error() != "no x" {
		t.Errorf("message = %q, want the cause's", err.Error())
	}
}

type remoteError struct{ code cliout.ErrorCode }

func (e remoteError) Error() string { return "remote " + string(e.code) }

func (e remoteError) ErrorCode() cliout.ErrorCode { return e.code }

func TestEveryKindHasADistinctCode(t *testing.T) {
	seen := map[cliout.ErrorCode]Kind{}
	for _, k := range Kinds() {
		if prev, dup := seen[k.Code()]; dup {
			t.Errorf("kinds %d and %d share the code %q", prev, k, k.Code())
		}
		seen[k.Code()] = k
		if got, ok := kindOfCode(k.Code()); !ok || got != k {
			t.Errorf("kindOfCode(%q) = %d, %v; want %d", k.Code(), got, ok, k)
		}
	}
}
