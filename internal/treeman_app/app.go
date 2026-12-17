// Package treeman_app constructs the urfave/cli v3 root command tree
// for the `treeman` binary. Lives in internal/ so both `cmd/treeman`
// (the binary itself) and `cmd/treeman-gen-docs` (the markdown
// generator that walks the same tree) can share one declaration.
package treeman_app

import (
	"context"
	"maps"
	"os"
	"strings"

	"github.com/urfave/cli/v3"

	"github.com/stubbedev/treeman/cmd/treeman/cmd"
	"github.com/stubbedev/treeman/internal/cli_err"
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
const DirFlagName = "directory"

func dirFlag() cli.Flag {
	return &cli.StringFlag{
		Name:      DirFlagName,
		Aliases:   []string{"C"},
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
		return cli_err.Usagef("--%s %s: %v", DirFlagName, dir, err)
	}
	return nil
}

// Command categories group the root commands in --help, in the order
// declared here.
const (
	CategoryWorktrees    = "Worktrees"
	CategoryData         = "Data"
	CategoryInspect      = "Inspect"
	CategorySetup        = "Setup"
	CategoryInteractive  = "Interactive (need a terminal)"
	CategoryIntegrations = "Integrations"
)

// removedCommands maps an old command path to the spelling that replaced
// it (#316). The CommandNotFound handler looks a typed path up here
// before it suggests a near match.
var removedCommands = map[string]string{
	"prepare":             "db prepare",
	"worktree finalize":   "worktree setup",
	"sync":                "worktree sync",
	"schema":              "config schema",
	"main status":         "worktree show main",
	"branches":            "worktree branches",
	"worktree register":   "registry register",
	"worktree unregister": "registry unregister",
	"repos":               "registry list",
	"worktree logs":       "logs -w <worktree>",
	"worktree prune":      "registry repair",
	"daemon state":        "daemon status --verbose",
	"frameworks":          "doctor --json",
	"slug":                "doctor --json",
	"worktree go":         "go",
	"worktree switch":     "go",
	"worktree back":       "go",
	"worktree prev":       "go",
	"git switch":          "go",
}

// RemovedCommandReplacement returns the spelling that replaced the old
// command path, if it was renamed or removed in #316.
func RemovedCommandReplacement(path string) (string, bool) {
	replacement, ok := removedCommands[path]
	return replacement, ok
}

// RemovedCommands returns the old-path-to-replacement table.
func RemovedCommands() map[string]string {
	return maps.Clone(removedCommands)
}

// removedFlags names the replacement of each flag spelling #309, #312
// and #313 removed, for the usage error of a command that no longer takes it.
// A flag a command still declares (status --repo, logs tail -w) never
// reaches this table.
var removedFlags = map[string]string{
	"repo":       "--repo was removed: run the command in the repo with -C <dir>, as with git",
	"r":          "-r was removed: run the command in the repo with -C <dir>, as with git",
	"worktree":   "--worktree was removed: name the worktree as the command's [worktree] argument",
	"w":          "-w was removed: name the worktree as the command's [worktree] argument",
	"print-path": "--print-path was removed: stdout carries only the result, so `cd \"$(treeman worktree create <branch>)\"` works as is",
	"tsv":        "--tsv was removed: pass the global --plain (tab-separated, no header), or --json",
	"no-pager":   "--no-pager was removed: nothing is paged unless --pager is given",
	"foreground": "--foreground was removed: pass --wait to block until the work is done (--timeout bounds it)",
	"f":          "-f was removed: it is --follow on the log commands and treeman go only; block on daemon work with --wait, pass a safety check with --force, pick a status format with --format",
	"events":     "--events was removed: history is `treeman logs -w <worktree>`",
	"hooks":      "--hooks was removed: hook history is `treeman logs hooks <worktree>`",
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
		return cli_err.InCommand(cli_err.Usagef("%s", msg), cmd.FullName(), usageLine(cmd))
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
		return cli_err.InCommand(action(ctx, cmd), cmd.FullName(), usageLine(cmd))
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
// `treeman db prepare status` ran a full prepare. A command that takes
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
			return ctx, cli_err.Usagef("unexpected argument %q: `%s` takes no positional arguments",
				cmd.Args().First(), cmd.FullName())
		}
		if before != nil {
			return before(ctx, cmd)
		}
		return ctx, nil
	}
}

// newOutput builds the invocation's Output from the global --json,
// --plain and --quiet. Plain and JSON output carry no colour, even on a
// terminal.
func newOutput(c *cli.Command) (*ui.Output, error) {
	mode, err := ui.ResolveMode(c.Bool(ui.JSONFlagName), c.Bool(ui.PlainFlagName), ui.IsStdoutTTY())
	if err != nil {
		return nil, cli_err.Usagef("%v", err)
	}
	if mode != ui.ModeHuman {
		ui.DisableColor()
	}
	verbosity, err := ui.ResolveVerbosity(c.Bool(ui.QuietFlagName), c.Bool(ui.VerboseFlagName))
	if err != nil {
		return nil, cli_err.Usagef("%v", err)
	}
	return ui.NewOutput(ui.OutputConfig{
		Mode:           mode,
		Verbosity:      verbosity,
		Stdout:         os.Stdout,
		Stderr:         os.Stderr,
		StderrTerminal: ui.IsStderrTTY(),
	}), nil
}

const rootHelpTemplate = `NAME:
   {{template "helpNameTemplate" .}}

USAGE:
   {{if .UsageText}}{{wrap .UsageText 3}}{{else}}{{.FullName}} {{if .VisibleFlags}}[global options]{{end}}{{if .VisibleCommands}} [command [command options]]{{end}}{{if .ArgsUsage}} {{.ArgsUsage}}{{end}}{{end}}{{if .Version}}{{if not .HideVersion}}

VERSION:
   {{.Version}}{{end}}{{end}}{{if .Description}}

DESCRIPTION:
   {{template "descriptionTemplate" .}}{{end}}
{{- if len .Authors}}

AUTHOR{{template "authorsTemplate" .}}{{end}}{{if .VisibleCommands}}

COMMANDS:{{$cat := ""}}{{range .VisibleCommands}}{{if ne .Category $cat}}

   {{if .Category}}{{.Category}}:{{end}}{{$cat = .Category}}{{end}}
     {{join .Names ", "}}{{"\t"}}{{.Usage}}{{end}}{{end}}{{if .VisibleFlagCategories}}

GLOBAL OPTIONS:{{template "visibleFlagCategoryTemplate" .}}{{else if .VisibleFlags}}

GLOBAL OPTIONS:{{template "visibleFlagTemplate" .}}{{end}}{{if .Copyright}}

COPYRIGHT:
   {{template "copyrightTemplate" .}}{{end}}
`

func inCategory(category string, c *cli.Command) *cli.Command {
	c.Category = category
	return c
}

func placeBefore(cmds []*cli.Command, c *cli.Command, before string) []*cli.Command {
	out := make([]*cli.Command, 0, len(cmds))
	for _, x := range cmds {
		if x == c {
			continue
		}
		if x.Name == before {
			out = append(out, c)
		}
		out = append(out, x)
	}
	return out
}

func newTree() *cli.Command {
	var restoreConfig func()
	var root *cli.Command
	root = &cli.Command{
		Name:                   "treeman",
		Usage:                  "per-worktree DB orchestrator",
		Version:                version.Version,
		EnableShellCompletion:  true,
		UseShortOptionHandling: true,
		ConfigureShellCompletionCommand: func(c *cli.Command) {
			c.Hidden = false
			c.Category = CategorySetup
			root.Commands = placeBefore(root.Commands, c, "tui")
		},
		CustomRootCommandHelpTemplate: rootHelpTemplate,
		Suggest:                       true,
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
				Name:  ui.JSONFlagName,
				Usage: "print the result as one JSON document (JSON Lines for a stream) and a failure as one JSON line on stderr",
			},
			&cli.BoolFlag{
				Name:  ui.PlainFlagName,
				Usage: "print the result as plain text: tab-separated columns, no header, no colour, no truncation (the default when stdout is not a terminal)",
			},
			&cli.BoolFlag{
				Name:    ui.QuietFlagName,
				Aliases: []string{"q"},
				Usage:   "print no progress, status lines or hints on stderr; errors still print",
			},
			&cli.BoolFlag{
				Name:    ui.VerboseFlagName,
				Aliases: []string{"v"},
				Usage:   "also print progress detail and tips on stderr, and the detailed form of results that have one",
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
			out, err := newOutput(c)
			if err != nil {
				return ctx, err
			}
			ctx = ui.WithOutput(ctx, out)
			ui.SetAssumeYes(c.Bool(ui.YesFlagName))
			cmd.SetStrictDaemon(c.Bool("require-daemon") || os.Getenv("TREEMAN_REQUIRE_DAEMON") == "1")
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
			inCategory(CategoryWorktrees, cmd.GoCmd()),
			inCategory(CategoryWorktrees, cmd.WorktreeCmd()),
			inCategory(CategoryWorktrees, cmd.ServiceCmd()),
			inCategory(CategoryWorktrees, cmd.HookCmd()),
			inCategory(CategoryData, cmd.DbCmd()),
			inCategory(CategoryData, cmd.SnapshotsCmd()),
			inCategory(CategoryInspect, cmd.LogsCmd()),
			inCategory(CategoryInspect, cmd.StatusCmd()),
			inCategory(CategoryInspect, cmd.DoctorCmd()),
			inCategory(CategorySetup, cmd.InitCmd()),
			inCategory(CategorySetup, cmd.ConfigCmd()),
			inCategory(CategorySetup, cmd.DaemonCmd()),
			inCategory(CategorySetup, cmd.RegistryCmd()),
			inCategory(CategorySetup, cmd.MainCmd()),
			inCategory(CategorySetup, cmd.ShellInitCmd()),
			inCategory(CategoryInteractive, cmd.TuiCmd()),
			inCategory(CategoryInteractive, cmd.GitCmd()),
			inCategory(CategoryIntegrations, cmd.MCPCmd()),
			inCategory(CategoryIntegrations, cmd.NotifyCmd()),
			cmd.PatchFilterCmd(),
		},
	}
	return root
}
