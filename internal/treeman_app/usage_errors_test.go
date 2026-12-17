package treeman_app

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/urfave/cli/v3"

	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/internal/ui"
)

func TestUsageErrorsNameTheCommand(t *testing.T) {
	failure := errors.New("engine refused")
	root := &cli.Command{
		Name:      "treeman",
		Writer:    io.Discard,
		ErrWriter: io.Discard,
		Commands: []*cli.Command{{
			Name: "git",
			Commands: []*cli.Command{
				{
					Name:      "switch",
					ArgsUsage: "[branch]",
					Action: func(context.Context, *cli.Command) error {
						return cli_err.Usagef("<branch> is required when not running in a terminal")
					},
				},
				{
					Name:   "push",
					Action: func(context.Context, *cli.Command) error { return failure },
				},
			},
		}},
	}
	nameCommandInUsageErrors(root)

	err := root.Run(context.Background(), []string{"treeman", "git", "switch"})
	want := "treeman git switch: <branch> is required when not running in a terminal\n" +
		"usage: treeman git switch [options] [branch]"
	if err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %q", err, want)
	}
	if cli_err.ExitCode(err) != cli_err.KindUsage.ExitCode() {
		t.Errorf("exit code = %d, want the usage code", cli_err.ExitCode(err))
	}

	err = root.Run(context.Background(), []string{"treeman", "git", "push"})
	if !errors.Is(err, failure) || cli_err.ExitCode(err) != cli_err.ExitFailure {
		t.Errorf("an untyped failure must pass through unchanged, got %v (exit %d)", err, cli_err.ExitCode(err))
	}
}

func TestYesIsGlobal(t *testing.T) {
	var walk func(c *cli.Command, path string)
	walk = func(c *cli.Command, path string) {
		for _, f := range c.Flags {
			for _, name := range f.Names() {
				if path != "treeman" && (name == ui.YesFlagName || name == "y") {
					t.Errorf("%s declares its own -%s; --yes is global", path, name)
				}
			}
		}
		for _, sub := range c.Commands {
			walk(sub, path+" "+sub.Name)
		}
	}
	root := New()
	walk(root, "treeman")
	for _, f := range root.Flags {
		if f.Names()[0] == ui.YesFlagName {
			return
		}
	}
	t.Error("the root command does not declare --yes")
}
