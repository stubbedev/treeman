// Command treeman is the CLI for the treeman per-worktree DB
// orchestrator. The subcommand tree is treated as a stable user-
// facing contract so existing scripts (shell shims, CI flows) keep
// working across releases.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/urfave/cli/v3"

	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/internal/suggest"
	"github.com/stubbedev/treeman/internal/treeman_app"
	"github.com/stubbedev/treeman/internal/ui"
)

func main() {
	app := treeman_app.New()
	wireCommandNotFound(app)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	go func() {
		<-ctx.Done()
		stop()
	}()
	err := app.Run(ctx, os.Args)
	interrupted := ctx.Err() != nil
	stop()
	if err == nil {
		return
	}
	if interrupted {
		err = cli_err.Classify(cli_err.KindInterrupted, err)
	}
	fail(app, err)
}

// fail reports err on stderr — as the one JSON line of --json, else
// styled with its causes — and exits with err's exit code.
func fail(app *cli.Command, err error) {
	if app.Bool(ui.JSONFlagName) {
		ui.RenderErrorJSON(os.Stderr, err)
	} else {
		ui.RenderError(os.Stderr, err)
	}
	os.Exit(cli_err.ExitCode(err))
}

// wireCommandNotFound installs a CommandNotFound handler on `c` and
// every nested subcommand recursively. The handler fails with a usage
// error naming the command typed, up to 3 nearest matches by
// Levenshtein distance, and where to list the commands.
func wireCommandNotFound(c *cli.Command) {
	c.CommandNotFound = func(ctx context.Context, parent *cli.Command, typed string) {
		oldPath := typedCommandPath(parent, typed)
		if replacement, ok := treeman_app.RemovedCommandReplacement(oldPath); ok {
			fail(parent.Root(), cli_err.Usagef("treeman: %q was renamed to %q", oldPath, replacement))
			return
		}
		names := make([]string, 0, len(parent.Commands)*2)
		for _, sub := range parent.Commands {
			names = append(names, sub.Name)
			names = append(names, sub.Aliases...)
		}
		var b strings.Builder
		fmt.Fprintf(&b, "unknown command %q for `%s`", typed, parent.FullName())
		if hints := suggest.Nearest(typed, names, 3); len(hints) > 0 {
			fmt.Fprintf(&b, "\n  did you mean: %s ?", strings.Join(hints, ", "))
		}
		fmt.Fprintf(&b, "\n  run `%s --help` for available commands", parent.FullName())
		fail(parent.Root(), cli_err.Usagef("%s", b.String()))
	}
	for _, sub := range c.Commands {
		wireCommandNotFound(sub)
	}
}

func typedCommandPath(parent *cli.Command, typed string) string {
	parts := strings.Fields(parent.FullName())
	if len(parts) > 0 && parts[0] == parent.Root().Name {
		parts = parts[1:]
	}
	return strings.Join(append(parts, typed), " ")
}
