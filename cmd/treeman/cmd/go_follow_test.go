package cmd

import (
	"errors"
	"slices"
	"testing"

	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/internal/ui"
)

func TestFollowShellResolvesShellFromTheEnvironment(t *testing.T) {
	getenv := func(name string) string {
		if name == shellEnvName {
			return "zsh"
		}
		return ""
	}
	lookPath := func(name string) (string, error) { return "/usr/bin/" + name, nil }
	got, err := followShell(getenv, lookPath)
	if err != nil || got != "/usr/bin/zsh" {
		t.Fatalf("followShell = %q, %v; want /usr/bin/zsh", got, err)
	}
}

func TestFollowShellFailsWithoutAShell(t *testing.T) {
	_, err := followShell(func(string) string { return "" }, func(string) (string, error) {
		t.Fatal("looked up a shell although $SHELL is unset")
		return "", nil
	})
	if cli_err.ExitCode(err) != cli_err.KindUsage.ExitCode() {
		t.Fatalf("followShell without $SHELL = %v; want a usage error", err)
	}
	missing := errors.New("not found")
	_, err = followShell(func(string) string { return "nosuchshell" }, func(string) (string, error) { return "", missing })
	if !errors.Is(err, missing) {
		t.Fatalf("followShell with an unknown shell = %v; want it to wrap %v", err, missing)
	}
}

func TestFollowEnvMovesPWDToTheWorktree(t *testing.T) {
	got := followEnv([]string{"HOME=/home/u", "PWD=/repo", "OLDPWD=/old"}, "/repo", "/wt")
	want := []string{"HOME=/home/u", "PWD=/wt", "OLDPWD=/repo"}
	if !slices.Equal(got, want) {
		t.Fatalf("followEnv = %v; want %v", got, want)
	}
}

func TestFollowRejectsJSONOutput(t *testing.T) {
	c := newCapturedOutput(t, ui.ModeJSON)
	if err := requireFollowTerminal(c.ctx); cli_err.ExitCode(err) != cli_err.KindUsage.ExitCode() {
		t.Fatalf("--follow --json = %v; want a usage error", err)
	}
}

func TestFollowNeedsATerminal(t *testing.T) {
	c := newCapturedOutput(t, ui.ModePlain)
	if err := requireFollowTerminal(c.ctx); cli_err.ExitCode(err) != cli_err.KindUsage.ExitCode() {
		t.Fatalf("--follow without a terminal = %v; want a usage error", err)
	}
}
