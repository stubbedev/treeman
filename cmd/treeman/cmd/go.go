package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"

	"github.com/urfave/cli/v3"

	"github.com/stubbedev/treeman/internal/resolve"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/tui"
	"github.com/stubbedev/treeman/internal/ui"
	"github.com/stubbedev/treeman/internal/worktree"
	"github.com/stubbedev/treeman/pkg/cli_out"
	"github.com/stubbedev/treeman/pkg/rpc"
)

// GoCmd — `treeman go <worktree|branch>`. Prints the directory to cd
// into on stdout and nothing else, creating the worktree when nothing
// matches and the argument is a valid branch name.
func GoCmd() *cli.Command {
	cmd := withResult[cli_out.Destination](&cli.Command{
		Name:          "go",
		Usage:         "Print a worktree directory, creating it if needed",
		ShellComplete: completeWorktrees,
		Description: `Prints the directory to cd into on stdout and nothing else.
The argument is a worktree selector: a branch, slug, directory basename,
path, #id, "-" for the previous worktree, or "main" for the main
worktree. When nothing matches and the argument is a valid branch name,
the branch's worktree is created and its path printed. treeman go never
checks a branch out in the main worktree; use git switch there. --wait
blocks until the worktree's setup has finished, failing when it failed.
--follow opens $SHELL in the worktree instead of printing it, so you land
there without a shell shim; exit that shell to return.

Without an argument a picker lists the worktrees and branches. Enter goes
to the highlighted one; Ctrl+C, or Enter on a query nothing matches,
creates a new branch's worktree through the branch wizard, seeded with
the query (so a ticket key the fuzzy list buries still gets its own
worktree); Esc quits.`,
		Flags: append([]cli.Flag{
			&cli.BoolFlag{
				Name:    followFlagName,
				Aliases: []string{"f"},
				Usage:   "open $SHELL in the worktree instead of printing its directory (needs a terminal)",
			},
			fromFlag("base branch when creating a new worktree"),
			&cli.BoolFlag{Name: "no-create", Usage: "fail instead of creating a worktree when nothing matches"},
		}, waitFlags()...),
		Action: runGo,
	})
	return withSeeAlso(withExamples(withArgs(cmd, goSpec),
		`cd "$(treeman go feature/x)"`,
		`cd "$(treeman go -)"`,
		`cd "$(treeman go main)"`,
		`treeman go -f feature/x`,
	),
		"treeman worktree show", "treeman shell-init",
	)
}

var goSpec = argsSpec{usage: goArgUsage, max: 1}

type goOptions struct {
	from     string
	noCreate bool
	follow   bool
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
	opts := goOptions{from: c.String(fromFlagName), noCreate: c.Bool("no-create"), follow: c.Bool(followFlagName), wait: wait}
	if opts.follow {
		if err := requireFollowTerminal(ctx); err != nil {
			return err
		}
	}
	path, err := goTarget(ctx, goSpec.all(c), opts)
	if err != nil || path == "" {
		return err
	}
	if opts.follow {
		return followInto(ctx, path)
	}
	out := ui.OutputFrom(ctx)
	if out.Mode() == ui.ModeHuman {
		out.Tip("land there with `treeman go -f`, or the tm function from `treeman shell-init`")
	}
	return printDestination(ctx, path)
}

func goTarget(ctx context.Context, args []string, opts goOptions) (string, error) {
	if len(args) == 0 {
		return pickGoTarget(ctx, opts)
	}
	return goTo(ctx, args[0], opts)
}

func pickGoTarget(ctx context.Context, opts goOptions) (string, error) {
	if err := tui.RequireTerminalFor(goArgUsage); err != nil {
		return "", err
	}
	repoRoot, err := resolveRepo()
	if err != nil {
		return "", err
	}
	menu, err := buildSwitchMenu(ctx, repoRoot)
	if err != nil {
		return "", err
	}
	if len(menu.targets) == 0 {
		return createFromWizard(ctx, repoRoot, "", opts)
	}
	res, err := selectWithMarkers(ctx, tui.Select, menu.worktrees, menu.branches,
		tui.Options{Argument: goArgUsage, Prompt: "go", CancelHint: "create", Values: menu.targets})
	pick, err := goPickOf(menu.targets, res, err)
	if err != nil {
		return "", err
	}
	switch pick.kind {
	case goPickExisting:
		return goTo(ctx, pick.target, opts)
	case goPickCreate:
		return createFromWizard(ctx, repoRoot, pick.target, opts)
	default:
		return "", nil
	}
}

type goPickKind int

const (
	goPickQuit goPickKind = iota
	goPickExisting
	goPickCreate
)

// goPick is what the go picker's outcome asks for: quit, go to the
// listed target, or create a worktree through the wizard seeded with
// target (the typed query).
type goPick struct {
	kind   goPickKind
	target string
}

func goPickOf(targets []string, res tui.Result, err error) (goPick, error) {
	switch {
	case errors.Is(err, tui.ErrAborted):
		return goPick{kind: goPickQuit}, nil
	case errors.Is(err, tui.ErrCanceled), err == nil && res.Index < 0:
		return goPick{kind: goPickCreate, target: res.Query}, nil
	case err != nil:
		return goPick{}, err
	}
	return goPick{kind: goPickExisting, target: targets[res.Index]}, nil
}

func createFromWizard(ctx context.Context, repoRoot, query string, opts goOptions) (string, error) {
	if opts.noCreate {
		return "", nil
	}
	branch, base, err := branchWizard(ctx, repoRoot, query)
	if err != nil || branch == "" {
		return "", err
	}
	return goSpawnWorktree(ctx, repoRoot, branch, spawnOpts{from: cmp.Or(opts.from, base), wait: opts.wait})
}

func goTo(ctx context.Context, selector string, opts goOptions) (string, error) {
	st, err := openSharedStore(ctx)
	if err != nil {
		return "", err
	}
	scope, err := cwdScope(ctx, st)
	if err != nil {
		return "", err
	}
	row, err := worktree.Resolve(ctx, st, scope, selector)
	if err == nil {
		repoRoot, err := st.RepoPath(ctx, row.RepoID)
		if err != nil {
			return "", fmt.Errorf("resolve the repo of worktree #%d: %w", row.ID, err)
		}
		return row.Path, settleExisting(ctx, repoRoot, row.Path, opts.wait)
	}
	if _, ok := errors.AsType[*worktree.NoMatchError](err); !ok {
		return "", err
	}
	if scope.RepoRoot == "" || !worktree.IsNameSelector(selector) {
		return "", err
	}
	resolveErr := err
	path, ok, liveErr := liveWorktreeForBranch(ctx, scope.RepoRoot, selector)
	if liveErr != nil {
		return "", liveErr
	}
	if ok {
		return path, settleExisting(ctx, scope.RepoRoot, path, opts.wait)
	}
	if opts.noCreate || !validRef(ctx, scope.RepoRoot, selector) {
		return "", resolveErr
	}
	cfg, err := resolve.LoadResolved(scope.RepoRoot)
	if err != nil {
		return "", err
	}
	fsCandidate := filepath.Join(worktree.WorktreesRoot(cfg, scope.RepoRoot), selector)
	if isGitWorktreeDir(ctx, scope.RepoRoot, fsCandidate) {
		return fsCandidate, settleExisting(ctx, scope.RepoRoot, fsCandidate, opts.wait)
	}
	return goSpawnWorktree(ctx, scope.RepoRoot, selector, spawnOpts{from: opts.from, wait: opts.wait})
}

func goSpawnWorktree(ctx context.Context, repoRoot, branch string, opts spawnOpts) (string, error) {
	if opts.from == "" && !worktree.RefExistsLocal(ctx, repoRoot, branch) && worktree.RefExistsRemote(ctx, repoRoot, branch) {
		opts.from = branch
	}
	path, err := spawnWorktree(ctx, repoRoot,
		rpc.WorktreeCreateArgs{Branch: branch, From: opts.from, Setup: true}, opts.wait)
	if err != nil {
		return "", err
	}
	touchVisitedByPath(ctx, path)
	return path, nil
}

func printDestination(ctx context.Context, path string) error {
	return ui.OutputFrom(ctx).Result(cli_out.Destination{Path: path}, func(w io.Writer) { printLines(w, []string{path}) })
}

func landExisting(ctx context.Context, repoRoot, path string) error {
	if err := settleExisting(ctx, repoRoot, path, waitSpec{}); err != nil {
		return err
	}
	return printDestination(ctx, path)
}

func settleExisting(ctx context.Context, repoRoot, path string, w waitSpec) error {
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
		out.Hint("fix the cause, then run `treeman worktree setup` in it")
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
	return nil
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
	resp, err := worktree.CallWithStart(ctx, rpc.Plan(false, rpc.One(finalizeTask(repoRoot, path))))
	if err == nil {
		err = resp.Failure()
	}
	out := ui.OutputFrom(ctx)
	if err != nil {
		out.Warn("could not start the setup of %s: %v", path, err)
		out.Hint("run `treeman worktree setup` in it")
		return
	}
	out.Notice("setting up %s in the background (treeman worktree wait)", path)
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
