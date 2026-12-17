// Package cmd holds the urfave/cli subcommand handlers for the
// treeman CLI. Each file is one subcommand surface; helpers live
// in this file.
package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/urfave/cli/v3"

	"github.com/stubbedev/treeman/internal/gitenv"
	"github.com/stubbedev/treeman/internal/tui"
	"github.com/stubbedev/treeman/internal/ui"
)

// The command-line arguments a picker stands in for, named in the usage
// error it fails with when there is no terminal.
const (
	branchArgument   = "<branch>"
	worktreeArgument = "<worktree>"
)

// needsTerminal marks c as interactive by nature: without a terminal
// it fails with a usage error before its action does anything.
func needsTerminal(c *cli.Command) *cli.Command {
	action := c.Action
	c.Action = func(ctx context.Context, cmd *cli.Command) error {
		if err := tui.RequireTerminal(); err != nil {
			return err
		}
		return action(ctx, cmd)
	}
	return c
}

// DiscoverRepoRoot returns the MAIN repo root for `start`. When
// `start` is inside a linked worktree, `gitenv.MainRoot` resolves
// the gitlink → `<main>/.git` → `<main>`, so callers always see
// the checkout that owns `.treeman.yaml` and the seed dump.
func DiscoverRepoRoot(start string) (string, error) {
	// MainRoot is a fast local git probe with no upstream deadline; the
	// CLI helper chain has no ctx to thread without cascading through the
	// whole cmd tree, so Background is used here.
	root, err := gitenv.MainRoot(context.Background(), start)
	if err != nil {
		// The common way to land here is running treeman outside any
		// git repo — say so plainly instead of a bare git error, and
		// point at the doc that records the git-only boundary (#106).
		return "", fmt.Errorf(
			"discover repo root from %s: %w — treeman only runs inside a git repository (it manages git worktrees; see docs/internals.md, \"Scope and non-goals\")",
			start,
			err,
		)
	}
	return root, nil
}

// CaptureInheritedEnv snapshots os.Environ() into a BTreeMap-shaped
// map[string]string. Sent over the RPC wire so the daemon's hook +
// migrate subprocesses see the interactive shell's $PATH.
func CaptureInheritedEnv() map[string]string {
	env := os.Environ()
	out := make(map[string]string, len(env))
	for _, kv := range env {
		for i := range len(kv) {
			if kv[i] == '=' {
				out[kv[:i]] = kv[i+1:]
				break
			}
		}
	}
	return out
}

// absPath resolves p against the current working directory, failing
// with an error naming p when that directory cannot be determined.
func absPath(p string) (string, error) {
	return absPathFrom(os.Getwd, p)
}

func absPathFrom(getwd func() (string, error), p string) (string, error) {
	if filepath.IsAbs(p) {
		return filepath.Clean(p), nil
	}
	wd, err := getwd()
	if err != nil {
		return "", fmt.Errorf("resolve %s to an absolute path: %w", p, err)
	}
	return filepath.Join(wd, p), nil
}

// PrintOK / PrintWarn delegate to the ui package's colored helpers.
// Color auto-disables on pipes, NO_COLOR=1, or dumb terminals — see
// internal/ui.ColorEnabled.
const foregroundUsage = "stream the daemon's live progress and block until done, exiting non-zero on failure (default: dispatch and return)"

// foregroundFlag is the --foreground switch shared by every command that
// dispatches daemon work and can instead block on it.
func foregroundFlag() cli.Flag {
	return &cli.BoolFlag{Name: "foreground", Aliases: []string{"wait", "f"}, Usage: foregroundUsage}
}

func PrintOK(format string, args ...any)   { ui.Success(format, args...) }
func PrintWarn(format string, args ...any) { ui.Warn(format, args...) }
func PrintErr(format string, args ...any)  { ui.Error(format, args...) }
func PrintInfo(format string, args ...any) { ui.Info(format, args...) }
func PrintHint(format string, args ...any) { ui.Hint(format, args...) }
