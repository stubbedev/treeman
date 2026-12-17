package clierr

import (
	"errors"
	"fmt"
	"testing"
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
		{"not found", NotFound(errors.New("no worktree matches \"x\"")), 4},
		{"wrapped not found", fmt.Errorf("show: %w", NotFound(errors.New("gone"))), 4},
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

func TestNotFoundKeepsItsCause(t *testing.T) {
	err := NotFound(&causeError{name: "x"})
	var cause *causeError
	if !errors.As(err, &cause) || cause.name != "x" {
		t.Fatalf("errors.As(%v) did not reach the cause", err)
	}
	if err.Error() != "no x" {
		t.Errorf("message = %q, want the cause's", err.Error())
	}
}
