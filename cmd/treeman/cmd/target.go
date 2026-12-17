package cmd

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/urfave/cli/v3"

	"github.com/stubbedev/treeman/internal/clierr"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/wt"
)

// The argument usages of commands that act on a worktree. Every such
// argument takes a selector, documented in docs/cli.md "Naming a
// worktree".
const (
	worktreeArgUsage  = "[worktree]"
	worktreesArgUsage = "[worktree...]"
	goArgUsage        = "<worktree|branch>"
)

// TakesWorktree reports whether c names a worktree as an argument, so
// the generated reference can point it at the selector rules.
func TakesWorktree(c *cli.Command) bool {
	return c.ArgsUsage == goArgUsage ||
		strings.HasSuffix(c.ArgsUsage, worktreeArgUsage) ||
		strings.HasSuffix(c.ArgsUsage, worktreesArgUsage)
}

// repoFilterFlagName is the flag that narrows a command spanning every
// registered repo to one; it is a filter, not where the command runs
// (that is the global -C).
const repoFilterFlagName = "repo"

// repoFilterFlag declares --repo for a command over subject (plural)
// of every registered repo.
func repoFilterFlag(subject string) cli.Flag {
	return &cli.StringFlag{
		Name:  repoFilterFlagName,
		Usage: "only the " + subject + " of the repo at this path (default: every registered repo)",
	}
}

// worktreeFilterFlag declares -w/--worktree for the log commands, where
// a worktree narrows what they read or purge instead of being their
// object.
func worktreeFilterFlag() cli.Flag {
	return &cli.StringFlag{
		Name:    "worktree",
		Aliases: []string{"w"},
		Usage:   "only the events of this worktree (named as a " + worktreeArgUsage + " argument is)",
	}
}

// worktreeArg returns the optional [worktree] argument at position
// index, the command's last, failing on any argument after it.
func worktreeArg(c *cli.Command, index int) (string, error) {
	if c.NArg() > index+1 {
		return "", clierr.Usagef("unexpected argument %q: %s takes one %s", c.Args().Get(index+1), c.FullName(), worktreeArgUsage)
	}
	return c.Args().Get(index), nil
}

// cwdScope is the selector scope of the working directory, which the
// global -C has already moved.
func cwdScope(ctx context.Context, st *store.Store) (wt.Scope, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return wt.Scope{}, fmt.Errorf("resolve the current directory to name a worktree from: %w", err)
	}
	return wt.ScopeAt(ctx, st, cwd)
}

// targetWorktree resolves a worktree selector to its registered row.
func targetWorktree(ctx context.Context, st *store.Store, selector string) (store.WorktreeRow, error) {
	scope, err := cwdScope(ctx, st)
	if err != nil {
		return store.WorktreeRow{}, err
	}
	return wt.Resolve(ctx, st, scope, selector)
}

// targetCheckout resolves a worktree selector to the checkout a command
// acts on, which for a directory selector or "main" may not be
// registered yet.
func targetCheckout(ctx context.Context, selector string) (wt.Checkout, error) {
	st, err := openSharedStore(ctx)
	if err != nil {
		return wt.Checkout{}, err
	}
	scope, err := cwdScope(ctx, st)
	if err != nil {
		return wt.Checkout{}, err
	}
	return wt.ResolveCheckout(ctx, st, scope, selector)
}

// completeWorktrees completes a [worktree] argument with the names of
// the cwd repo's worktrees, branches first, then slugs, minus the ones
// already on the command line.
func completeWorktrees(ctx context.Context, c *cli.Command) {
	st, err := openSharedStore(ctx)
	if err != nil {
		warnCompletion(err)
		return
	}
	scope, err := cwdScope(ctx, st)
	if err != nil {
		warnCompletion(err)
		return
	}
	names, err := wt.Names(ctx, st, scope)
	if err != nil {
		warnCompletion(err)
		return
	}
	typed := c.Args().Slice()
	for _, n := range names {
		if !slices.Contains(typed, n) {
			_, _ = fmt.Fprintln(os.Stdout, n)
		}
	}
}
