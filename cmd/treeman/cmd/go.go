package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"

	"github.com/urfave/cli/v3"

	"github.com/stubbedev/treeman/internal/clierr"
	"github.com/stubbedev/treeman/internal/resolve"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/tui"
	"github.com/stubbedev/treeman/internal/ui"
	"github.com/stubbedev/treeman/internal/wt"
	"github.com/stubbedev/treeman/pkg/cliout"
	"github.com/stubbedev/treeman/pkg/rpc"
)

// GoCmd — `treeman go <worktree|branch>`. Prints the directory to cd
// into on stdout and nothing else, creating the worktree when nothing
// matches and the argument is a valid branch name.
func GoCmd() *cli.Command {
	return withResult[cliout.Destination](&cli.Command{
		Name:          "go",
		Usage:         "print the directory of a worktree or branch, creating its worktree if needed",
		ArgsUsage:     goArgUsage,
		ShellComplete: completeWorktrees,
		Description: `Prints the directory to cd into on stdout and nothing else.
The argument is a worktree selector: a branch, slug, directory basename,
path, #id, "-" for the previous worktree, or "main" for the main
worktree. When nothing matches and the argument is a valid branch name,
the branch's worktree is created and its path printed. treeman go never
checks a branch out in the main worktree; use git switch there. --wait
blocks until the worktree's setup has finished, failing when it failed.

Examples:
  cd "$(treeman go feature/x)"
  cd "$(treeman go -)"
  cd "$(treeman go main)"`,
		Flags: append([]cli.Flag{
			&cli.StringFlag{Name: "from", Usage: "base branch when creating a new worktree"},
			&cli.BoolFlag{Name: "no-create", Usage: "fail instead of creating a worktree when nothing matches"},
		}, waitFlags()...),
		Action: runGo,
	})
}

type goOptions struct {
	from     string
	noCreate bool
	wait     waitSpec
}

type spawnOpts struct {
	from string
	wait waitSpec
}

func runGo(ctx context.Context, c *cli.Command) error {
	wait, err := waitFrom(c)
	if err != nil {
		return err
	}
	if c.NArg() > 1 {
		return clierr.Usagef("unexpected argument %q: %s takes one %s", c.Args().Get(1), c.FullName(), goArgUsage)
	}
	opts := goOptions{from: c.String("from"), noCreate: c.Bool("no-create"), wait: wait}
	if c.NArg() == 0 {
		return pickGoTarget(ctx, opts)
	}
	return goTo(ctx, c.Args().First(), opts)
}

func pickGoTarget(ctx context.Context, opts goOptions) error {
	if err := tui.RequireTerminalFor(goArgUsage); err != nil {
		return err
	}
	repoRoot, err := resolveRepo()
	if err != nil {
		return err
	}
	menu, err := buildSwitchMenu(ctx, repoRoot)
	if err != nil {
		return err
	}
	if len(menu.targets) == 0 {
		ui.OutputFrom(ctx).Info("no worktrees or branches to go to")
		return nil
	}
	res, err := selectWithMarkers(ctx, tui.Select, menu.worktrees, menu.branches,
		tui.Options{Argument: goArgUsage, Prompt: "go", CancelHint: "cancel", Values: menu.targets})
	switch {
	case errors.Is(err, tui.ErrAborted), errors.Is(err, tui.ErrCanceled):
		return nil
	case err != nil:
		return err
	}
	target := res.Query
	if res.Index >= 0 {
		target = menu.targets[res.Index]
	}
	if target == "" {
		return nil
	}
	return goTo(ctx, target, opts)
}

func goTo(ctx context.Context, selector string, opts goOptions) error {
	st, err := openSharedStore(ctx)
	if err != nil {
		return err
	}
	scope, err := cwdScope(ctx, st)
	if err != nil {
		return err
	}
	row, err := wt.Resolve(ctx, st, scope, selector)
	if err == nil {
		repoRoot, err := st.RepoPath(ctx, row.RepoID)
		if err != nil {
			return fmt.Errorf("resolve the repo of worktree #%d: %w", row.ID, err)
		}
		return landExistingWith(ctx, repoRoot, row.Path, opts.wait)
	}
	if _, ok := errors.AsType[*wt.NoMatchError](err); !ok {
		return err
	}
	if scope.RepoRoot == "" || !wt.IsNameSelector(selector) {
		return err
	}
	resolveErr := err
	path, ok, liveErr := liveWorktreeForBranch(ctx, scope.RepoRoot, selector)
	if liveErr != nil {
		return liveErr
	}
	if ok {
		return landExistingWith(ctx, scope.RepoRoot, path, opts.wait)
	}
	if opts.noCreate || !validRef(ctx, scope.RepoRoot, selector) {
		return resolveErr
	}
	cfg, err := resolve.LoadResolved(scope.RepoRoot)
	if err != nil {
		return err
	}
	fsCandidate := filepath.Join(wt.WorktreesRoot(cfg, scope.RepoRoot), selector)
	if isGitWorktreeDir(ctx, scope.RepoRoot, fsCandidate) {
		return landExistingWith(ctx, scope.RepoRoot, fsCandidate, opts.wait)
	}
	return goSpawnWorktree(ctx, scope.RepoRoot, selector, spawnOpts{from: opts.from, wait: opts.wait})
}

func goSpawnWorktree(ctx context.Context, repoRoot, branch string, opts spawnOpts) error {
	if opts.from == "" && !wt.RefExistsLocal(ctx, repoRoot, branch) && wt.RefExistsRemote(ctx, repoRoot, branch) {
		opts.from = branch
	}
	path, err := spawnWorktree(ctx, repoRoot,
		rpc.WorktreeCreateArgs{Branch: branch, From: opts.from, Setup: true}, opts.wait)
	if err != nil {
		return err
	}
	touchVisitedByPath(ctx, path)
	return printDestination(ctx, path)
}

func printDestination(ctx context.Context, path string) error {
	return ui.OutputFrom(ctx).Result(cliout.Destination{Path: path}, func(w io.Writer) { printLines(w, []string{path}) })
}

func landExisting(ctx context.Context, repoRoot, path string) error {
	return landExistingWith(ctx, repoRoot, path, waitSpec{})
}

func landExistingWith(ctx context.Context, repoRoot, path string, w waitSpec) error {
	out := ui.OutputFrom(ctx)
	touchVisitedByPath(ctx, path)
	land, err := readLanding(ctx, repoRoot, path)
	if err != nil {
		out.Warn("could not check the setup of %s: %v", path, err)
	}
	if land.failed {
		if w.block {
			return fmt.Errorf("last setup of %s failed: %s", path, land.message)
		}
		out.Warn("last setup of %s failed: %s", path, land.message)
		out.Hint("fix the cause, then run `treeman worktree finalize` in it")
	}
	if land.needsSetup {
		if w.block {
			if err := dispatchTask(ctx, finalizeTask(repoRoot, path), w, "finalize"); err != nil {
				return err
			}
		} else {
			setUpInBackground(ctx, repoRoot, path)
		}
	}
	return printDestination(ctx, path)
}

type landing struct {
	message    string
	failed     bool
	needsSetup bool
}

func readLanding(ctx context.Context, repoRoot, path string) (landing, error) {
	st, err := openSharedStore(ctx)
	if err != nil {
		return landing{}, fmt.Errorf("open the treeman store: %w", err)
	}
	row, err := st.LookupActiveWorktreeByPath(ctx, path)
	if err != nil {
		return landing{}, fmt.Errorf("look up the worktree at %s: %w", path, err)
	}
	if row.ID == 0 {
		return landing{}, nil
	}
	last, err := st.LatestWorktreeStateEvent(ctx, row.ID)
	if err != nil {
		return landing{}, fmt.Errorf("read the setup state of %s: %w", path, err)
	}
	setUp, err := st.WorktreeAtPathSetUp(ctx, repoRoot, path)
	if err != nil {
		return landing{}, err
	}
	state, _ := store.DeriveWorktreeState(last)
	return landing{message: last.Message, failed: state == store.StateError, needsSetup: setupDueOnLanding(setUp, state)}, nil
}

func setupDueOnLanding(setUp bool, state string) bool {
	if setUp {
		return false
	}
	return state == store.StateDormant || state == store.StatePreparing
}

func setUpInBackground(ctx context.Context, repoRoot, path string) {
	resp, err := wt.CallWithStart(ctx, rpc.Plan(false, rpc.One(finalizeTask(repoRoot, path))))
	if err == nil {
		err = resp.Failure()
	}
	out := ui.OutputFrom(ctx)
	if err != nil {
		out.Warn("could not start the setup of %s: %v", path, err)
		out.Hint("run `treeman worktree finalize` in it")
		return
	}
	out.Info("setting up %s in the background (treeman worktree wait)", path)
}

func touchVisitedByPath(ctx context.Context, path string) {
	out := ui.OutputFrom(ctx)
	st, err := openSharedStore(ctx)
	if err != nil {
		out.Warn("could not record the visit to %s: open the treeman store: %v", path, err)
		return
	}
	if err := st.TouchWorktreeVisitedByPath(ctx, path); err != nil {
		out.Warn("could not record the visit to %s: %v", path, err)
	}
}
