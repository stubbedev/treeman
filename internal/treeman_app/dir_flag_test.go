package treeman_app

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urfave/cli/v3"

	"github.com/stubbedev/treeman/internal/cli_err"
)

// dirTree is a stand-in root with the real -C flag and Before, one leaf
// that records its working directory and one that declares --repo and
// -w as filters.
func dirTree(cwd *string) *cli.Command {
	root := &cli.Command{
		Name:      "treeman",
		Writer:    io.Discard,
		ErrWriter: io.Discard,
		Flags:     []cli.Flag{dirFlag()},
		Before: func(ctx context.Context, c *cli.Command) (context.Context, error) {
			return ctx, enterDir(c)
		},
		Commands: []*cli.Command{
			{
				Name:      "show",
				ArgsUsage: "[worktree]",
				Action: func(context.Context, *cli.Command) error {
					wd, err := os.Getwd()
					*cwd = wd
					return err
				},
			},
			{
				Name: "status",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "repo"},
					&cli.StringFlag{Name: "worktree", Aliases: []string{"w"}},
				},
				Action: func(context.Context, *cli.Command) error { return nil },
			},
		},
	}
	explainUsageErrors(root)
	return root
}

func TestDirFlagRunsAsIfStartedThere(t *testing.T) {
	t.Chdir(t.TempDir())
	target, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, argv := range [][]string{
		{"treeman", "-C", target, "show"},
		{"treeman", "show", "-C", target},
		{"treeman", "--directory", target, "show"},
		{"treeman", "show", "--directory=" + target},
	} {
		var cwd string
		if err := dirTree(&cwd).Run(context.Background(), argv); err != nil {
			t.Fatalf("%v: %v", argv, err)
		}
		if got, _ := filepath.EvalSymlinks(cwd); got != target {
			t.Errorf("%v ran in %s, want %s", argv, cwd, target)
		}
	}
	var cwd string
	err = dirTree(&cwd).Run(context.Background(), []string{"treeman", "-C", filepath.Join(target, "missing"), "show"})
	if cli_err.ExitCode(err) != cli_err.KindUsage.ExitCode() || !strings.Contains(err.Error(), "missing") {
		t.Errorf("-C to a missing directory = %v; want a usage error naming it", err)
	}
}

func TestRemovedFlagsNameTheirReplacement(t *testing.T) {
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"show", "--repo", "x"}, "-C <dir>"},
		{[]string{"show", "-r", "x"}, "-C <dir>"},
		{[]string{"show", "-w", "x"}, "[worktree] argument"},
		{[]string{"show", "--worktree", "x"}, "[worktree] argument"},
		{[]string{"show", "--bogus"}, "flag provided but not defined: -bogus"},
	}
	for _, tc := range cases {
		var cwd string
		err := dirTree(&cwd).Run(context.Background(), append([]string{"treeman"}, tc.args...))
		if cli_err.ExitCode(err) != cli_err.KindUsage.ExitCode() {
			t.Errorf("%v: exit %d (%v), want the usage code", tc.args, cli_err.ExitCode(err), err)
			continue
		}
		if !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "usage: treeman show") {
			t.Errorf("%v: error %q does not contain %q and the usage line", tc.args, err, tc.want)
		}
	}
	var cwd string
	if err := dirTree(&cwd).Run(context.Background(), []string{"treeman", "status", "--repo", "x", "-w", "y"}); err != nil {
		t.Errorf("a command that declares --repo and -w as filters must accept them: %v", err)
	}
}

// TestRepoAndWorktreeFlagsAreFiltersOnly pins #309: -C replaced every
// per-command --repo, and the [worktree] argument every -w, except where
// the flag filters what the command spans.
func TestRepoAndWorktreeFlagsAreFiltersOnly(t *testing.T) {
	repoFilters := []string{
		"treeman status", "treeman worktree list", "treeman worktree gc",
		"treeman logs purge", "treeman daemon reload",
	}
	worktreeFilters := []string{"treeman logs", "treeman logs tail", "treeman logs grep", "treeman logs purge"}
	var walk func(c *cli.Command, path string)
	walk = func(c *cli.Command, path string) {
		for _, f := range c.Flags {
			for _, name := range f.Names() {
				switch {
				case name == "r":
					t.Errorf("%s declares -r; the repo is chosen with -C", path)
				case name == "repo" && !slices.Contains(repoFilters, path):
					t.Errorf("%s declares --repo; the repo is chosen with -C", path)
				case (name == "worktree" || name == "w") && !slices.Contains(worktreeFilters, path):
					t.Errorf("%s declares -%s; the worktree is the [worktree] argument", path, name)
				}
			}
		}
		for _, sub := range c.Commands {
			walk(sub, path+" "+sub.Name)
		}
	}
	walk(New(), "treeman")
}
