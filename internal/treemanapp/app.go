// Package treemanapp constructs the urfave/cli v3 root command tree
// for the `treeman` binary. Lives in internal/ so both `cmd/treeman`
// (the binary itself) and `cmd/treeman-gen-docs` (the markdown
// generator that walks the same tree) can share one declaration.
package treemanapp

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/urfave/cli/v3"

	"github.com/stubbedev/treeman/cmd/treeman/cmd"
	"github.com/stubbedev/treeman/internal/clierr"
	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/ui"
	"github.com/stubbedev/treeman/internal/version"
)

// New returns the configured root *cli.Command. Every new top-level
// subcommand belongs in the Commands slice below; gen-docs walks
// from here so undocumented additions can't slip in.
func New() *cli.Command {
	root := newTree()
	rejectStrayArgs(root)
	nameCommandInUsageErrors(root)
	explainUsageErrors(root)
	return root
}

// DirFlagName is the global flag that runs treeman as if it was started
// in another directory, as `git -C` does.
const DirFlagName = "C"

func dirFlag() cli.Flag {
	return &cli.StringFlag{
		Name:      DirFlagName,
		Usage:     "run as if treeman was started in this directory instead of the current one (as git -C)",
		TakesFile: true,
	}
}

// enterDir moves the process into the -C directory, so everything that
// reads the working directory (repo discovery, the [worktree] argument,
// relative paths) sees it.
func enterDir(c *cli.Command) error {
	dir := c.String(DirFlagName)
	if dir == "" {
		return nil
	}
	if err := os.Chdir(dir); err != nil {
		return clierr.Usagef("-%s %s: %v", DirFlagName, dir, err)
	}
	return nil
}

// removedFlags names the replacement of each flag spelling #309
// removed, for the usage error of a command that no longer takes it.
// A flag a command still declares (status --repo, logs tail -w) never
// reaches this table.
var removedFlags = map[string]string{
	"repo":     "--repo was removed: run the command in the repo with -C <dir>, as with git",
	"r":        "-r was removed: run the command in the repo with -C <dir>, as with git",
	"worktree": "--worktree was removed: name the worktree as the command's [worktree] argument",
	"w":        "-w was removed: name the worktree as the command's [worktree] argument",
}

// undefinedFlagPrefix is how urfave/cli words a flag the command does
// not declare.
const undefinedFlagPrefix = "flag provided but not defined: -"

// explainUsageErrors makes every command's flag-parsing failure a usage
// error (exit 2) that names the command and its usage line, and, for a
// removed flag spelling, the spelling that replaced it.
func explainUsageErrors(c *cli.Command) {
	for _, sub := range c.Commands {
		explainUsageErrors(sub)
	}
	c.OnUsageError = func(_ context.Context, cmd *cli.Command, err error, _ bool) error {
		msg := err.Error()
		if flag, ok := strings.CutPrefix(msg, undefinedFlagPrefix); ok {
			if hint, removed := removedFlags[strings.TrimLeft(flag, "-")]; removed {
				msg = hint
			}
		}
		return clierr.InCommand(clierr.Usagef("%s", msg), cmd.FullName(), usageLine(cmd))
	}
}

// nameCommandInUsageErrors makes every command's usage error say which
// command was misused and how it is invoked, so the code that detects
// the misuse (a picker without a terminal, an unanswerable
// confirmation) needs no knowledge of the command running it.
func nameCommandInUsageErrors(c *cli.Command) {
	for _, sub := range c.Commands {
		nameCommandInUsageErrors(sub)
	}
	if c.Action == nil {
		return
	}
	action := c.Action
	c.Action = func(ctx context.Context, cmd *cli.Command) error {
		return clierr.InCommand(action(ctx, cmd), cmd.FullName(), usageLine(cmd))
	}
}

// usageLine is the one-line synopsis of c.
func usageLine(c *cli.Command) string {
	parts := []string{c.FullName()}
	if len(c.VisibleFlags()) > 0 {
		parts = append(parts, "[options]")
	}
	if c.ArgsUsage != "" {
		parts = append(parts, c.ArgsUsage)
	}
	return strings.Join(parts, " ")
}

// rejectStrayArgs makes every leaf command that declares no positional
// arguments fail on one instead of running with it silently ignored:
// `treeman prepare status` ran a full prepare. A command that takes
// arguments declares them in ArgsUsage (or Arguments); a
// SkipFlagParsing command (mcp) reads its own argv and is left alone.
// The check runs in Before, after urfave has already answered shell
// completion and --help, so neither is affected.
func rejectStrayArgs(c *cli.Command) {
	for _, sub := range c.Commands {
		rejectStrayArgs(sub)
	}
	if len(c.Commands) > 0 || c.Action == nil || c.SkipFlagParsing || c.ArgsUsage != "" || len(c.Arguments) > 0 {
		return
	}
	before := c.Before
	c.Before = func(ctx context.Context, cmd *cli.Command) (context.Context, error) {
		if cmd.NArg() > 0 {
			return ctx, fmt.Errorf("unexpected argument %q: `%s` takes no positional arguments",
				cmd.Args().First(), cmd.FullName())
		}
		if before != nil {
			return before(ctx, cmd)
		}
		return ctx, nil
	}
}

func newTree() *cli.Command {
	var restoreConfig func()
	return &cli.Command{
		Name:                  "treeman",
		Usage:                 "per-worktree DB orchestrator",
		Version:               version.Version,
		EnableShellCompletion: true,
		ConfigureShellCompletionCommand: func(c *cli.Command) {
			c.Hidden = false
		},
		Suggest: true,
		Flags: []cli.Flag{
			dirFlag(),
			&cli.StringFlag{Name: "config", Usage: "user-global config file (overrides TREEMAN_CONFIG)"},
			&cli.StringFlag{Name: "color", Value: "auto", Usage: "when to colorize output: auto | always | never (NO_COLOR beats always)"},
			&cli.BoolFlag{
				Name:    ui.YesFlagName,
				Aliases: []string{"y"},
				Usage:   "answer yes to every confirmation, saying on stderr what was assumed; without it a confirmation needs a terminal",
			},
			&cli.BoolFlag{
				Name:  "require-daemon",
				Usage: "fail instead of falling back to in-process execution when treemand is unreachable (or set TREEMAN_REQUIRE_DAEMON=1)",
			},
		},
		Before: func(ctx context.Context, c *cli.Command) (context.Context, error) {
			if err := enterDir(c); err != nil {
				return ctx, err
			}
			if err := ui.SetColorMode(c.String("color")); err != nil {
				return ctx, err
			}
			ui.SetAssumeYes(c.Bool(ui.YesFlagName))
			cmd.SetStrictDaemon(c.Bool("require-daemon") || os.Getenv("TREEMAN_REQUIRE_DAEMON") == "1")
			var err error
			restoreConfig, err = config.ConfigureGlobalPath(c.String("config"))
			return ctx, err
		},
		After: func(context.Context, *cli.Command) error {
			if restoreConfig != nil {
				restoreConfig()
				restoreConfig = nil
			}
			return nil
		},
		Commands: []*cli.Command{
			cmd.WorktreeCmd(),
			cmd.GitCmd(),
			cmd.ReposCmd(),
			cmd.StatusCmd(),
			cmd.MainCmd(),
			cmd.BranchesCmd(),
			cmd.PrepareCmd(),
			cmd.DbCmd(),
			cmd.SyncCmd(),
			cmd.HookCmd(),
			cmd.LogsCmd(),
			cmd.ConfigCmd(),
			cmd.SchemaCmd(),
			cmd.DaemonCmd(),
			cmd.FwCmd(),
			cmd.SlugCmd(),
			cmd.InitCmd(),
			cmd.DoctorCmd(),
			cmd.RegistryCmd(),
			cmd.SnapshotsCmd(),
			cmd.MCPCmd(),
			cmd.NotifyCmd(),
			cmd.PatchFilterCmd(),
			cmd.TuiCmd(),
		},
	}
}
