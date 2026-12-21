package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/urfave/cli/v3"

	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/internal/git_workflow"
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
worktree. When nothing matches exactly, the argument is matched as part
of a name: case-insensitively and on whole segments (KON-14779 finds
feature/KON-14779-portal, not feature/KON-147790), against the worktrees'
branches and the local and remote branches. A single match is taken, a
branch without a worktree getting one created; several open the picker
filtered by the argument in a terminal and fail otherwise. When nothing
matches at all, in a terminal a name without a prefix (no "/") goes
through the branch wizard; otherwise a valid branch name gets its
worktree created and its path printed, except that a ticket key is
refused rather than becoming a bare branch. --no-create never creates
and never opens the wizard. treeman go never checks a branch out in the
main worktree; use git switch there.

In a terminal a new worktree's path is printed before its files are
there: the daemon checks them out and sets the worktree up in the
background. Without a terminal the files are in place first. --wait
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
	return pickFromMenu(ctx, repoRoot, menu, "", opts)
}

func pickFromMenu(ctx context.Context, repoRoot string, menu switchMenu, query string, opts goOptions) (string, error) {
	res, err := selectWithMarkers(ctx, tui.Select, menu.worktrees, menu.branches,
		tui.Options{Argument: goArgUsage, Prompt: "go", Secondary: &tui.Secondary{Hint: "create"}, Query: query, Values: menu.targets})
	if err != nil {
		return "", err
	}
	pick := goPickOf(menu.targets, res)
	switch pick.kind {
	case goPickExisting:
		return goTo(ctx, pick.target, opts)
	case goPickCreate:
		return createFromWizard(ctx, repoRoot, pick.target, opts)
	case goPickQuit:
		return "", nil
	}
	return "", fmt.Errorf("unknown go pick kind %d", pick.kind)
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

func goPickOf(targets []string, res tui.Result) goPick {
	switch res.Outcome {
	case tui.OutcomeAccept:
		return goPick{kind: goPickExisting, target: targets[res.Index]}
	case tui.OutcomeSecondary:
		return goPick{kind: goPickCreate, target: res.Query}
	case tui.OutcomeQuit:
	}
	return goPick{kind: goPickQuit}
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
	return goToName(ctx, goName{repoRoot: scope.RepoRoot, selector: selector, unmatched: err}, opts)
}

type goName struct {
	repoRoot  string
	selector  string
	unmatched error
}

func goToName(ctx context.Context, n goName, opts goOptions) (string, error) {
	path, ok, err := goToExactName(ctx, n, opts)
	if err != nil || ok {
		return path, err
	}
	menu, err := buildSwitchMenu(ctx, n.repoRoot)
	if err != nil {
		return "", err
	}
	matches := worktree.MatchPartial(n.selector, menu.targets)
	switch len(matches) {
	case 0:
		return goUnmatched(ctx, n, opts)
	case 1:
		return goToBranch(ctx, n, matches[0], opts)
	default:
		return goAmbiguous(ctx, n, menu.only(matches), opts)
	}
}

func goToExactName(ctx context.Context, n goName, opts goOptions) (string, bool, error) {
	path, ok, err := liveWorktreeForBranch(ctx, n.repoRoot, n.selector)
	if err != nil {
		return "", false, err
	}
	if ok {
		return path, true, settleExisting(ctx, n.repoRoot, path, opts.wait)
	}
	if !validRef(ctx, n.repoRoot, n.selector) {
		return "", false, nil
	}
	cfg, err := resolve.LoadResolved(n.repoRoot)
	if err != nil {
		return "", false, err
	}
	fsCandidate := filepath.Join(worktree.WorktreesRoot(cfg, n.repoRoot), n.selector)
	if isGitWorktreeDir(ctx, n.repoRoot, fsCandidate) {
		return fsCandidate, true, settleExisting(ctx, n.repoRoot, fsCandidate, opts.wait)
	}
	if !worktree.RefExistsLocal(ctx, n.repoRoot, n.selector) && !worktree.RefExistsRemote(ctx, n.repoRoot, n.selector) {
		return "", false, nil
	}
	path, err = goCreate(ctx, n, n.selector, opts)
	return path, true, err
}

func goToBranch(ctx context.Context, n goName, branch string, opts goOptions) (string, error) {
	path, ok, err := liveWorktreeForBranch(ctx, n.repoRoot, branch)
	if err != nil {
		return "", err
	}
	if ok {
		return path, settleExisting(ctx, n.repoRoot, path, opts.wait)
	}
	return goCreate(ctx, n, branch, opts)
}

func goCreate(ctx context.Context, n goName, branch string, opts goOptions) (string, error) {
	if opts.noCreate {
		return "", n.unmatched
	}
	return goSpawnWorktree(ctx, n.repoRoot, branch, spawnOpts{from: opts.from, wait: opts.wait})
}

type goSession int

const (
	goScripted goSession = iota
	goInteractive
)

func goSessionOf(ctx context.Context) goSession {
	if tui.Interactive() && ui.OutputFrom(ctx).Mode() != ui.ModeJSON {
		return goInteractive
	}
	return goScripted
}

type goFallback int

const (
	goFallbackCreate goFallback = iota
	goFallbackWizard
	goFallbackRefuse
)

func (s goSession) fallback(selector string) goFallback {
	switch {
	case s == goInteractive && !strings.Contains(selector, "/"):
		return goFallbackWizard
	case s == goScripted && git_workflow.StartsWithTicketKey(selector):
		return goFallbackRefuse
	default:
		return goFallbackCreate
	}
}

func goUnmatched(ctx context.Context, n goName, opts goOptions) (string, error) {
	if opts.noCreate {
		return "", n.unmatched
	}
	switch goSessionOf(ctx).fallback(n.selector) {
	case goFallbackWizard:
		return createFromWizard(ctx, n.repoRoot, n.selector, opts)
	case goFallbackRefuse:
		return "", ticketKeyUnmatched(n.selector)
	case goFallbackCreate:
	}
	if !validRef(ctx, n.repoRoot, n.selector) {
		return "", n.unmatched
	}
	return goCreate(ctx, n, n.selector, opts)
}

func ticketKeyUnmatched(selector string) error {
	return cli_err.Classify(cli_err.KindNotFound, fmt.Errorf(
		"no worktree or branch matches %q, and it looks like a ticket key, so no branch named just that is created: "+
			"name the branch in full (treeman go %s/%s-<name>) or run `treeman go %s` in a terminal to use the branch wizard",
		selector, prefixChoices[0], git_workflow.Handleize(selector), selector))
}

func goAmbiguous(ctx context.Context, n goName, menu switchMenu, opts goOptions) (string, error) {
	if goSessionOf(ctx) == goInteractive {
		return pickFromMenu(ctx, n.repoRoot, menu, n.selector, opts)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "ambiguous %q — %d branches match:", n.selector, len(menu.targets))
	for _, t := range menu.targets {
		fmt.Fprintf(&b, "\n  %s", t)
	}
	b.WriteString("\n(name one in full, or run in a terminal to pick)")
	return "", cli_err.Classify(cli_err.KindAmbiguous, errors.New(b.String()))
}

func goSpawnWorktree(ctx context.Context, repoRoot, branch string, opts spawnOpts) (string, error) {
	if opts.from == "" && !worktree.RefExistsLocal(ctx, repoRoot, branch) && worktree.RefExistsRemote(ctx, repoRoot, branch) {
		opts.from = branch
	}
	path, err := spawnWorktree(ctx, repoRoot,
		rpc.WorktreeCreateArgs{Branch: branch, From: opts.from, Setup: true, DeferCheckout: goSessionOf(ctx) == goInteractive}, opts.wait)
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
