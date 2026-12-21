package cmd

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/urfave/cli/v3"
	"golang.org/x/sync/errgroup"

	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/internal/git_cmd"
	"github.com/stubbedev/treeman/internal/git_env"
	"github.com/stubbedev/treeman/internal/prepare"
	"github.com/stubbedev/treeman/internal/resolve"
	"github.com/stubbedev/treeman/internal/services"
	"github.com/stubbedev/treeman/internal/shell_env"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/tmux"
	"github.com/stubbedev/treeman/internal/tui"
	"github.com/stubbedev/treeman/internal/ui"
	"github.com/stubbedev/treeman/internal/worktree"
	"github.com/stubbedev/treeman/pkg/cli_out"
	"github.com/stubbedev/treeman/pkg/rpc"
)

// WorktreeCmd — `treeman worktree {create,delete,list,show,get,env,wait,setup,sync,gc,branches}`.
func WorktreeCmd() *cli.Command {
	return withSeeAlso(withExamples(&cli.Command{
		Name:   "worktree",
		Usage:  "Manage worktrees and their lifecycle",
		Action: worktreeRootAction,
		Commands: []*cli.Command{
			wtCreate(),
			wtDelete(),
			wtList(),
			wtShow(),
			wtGet(),
			wtEnv(),
			wtWait(),
			wtSetup(),
			SyncCmd(),
			WtGcCmd(),
			BranchesCmd(),
		},
	}, `treeman worktree`, `treeman worktree list`), "treeman go", "treeman worktree create")
}

// worktreeRootAction runs when `treeman worktree` gets no subcommand.
// On a terminal that's the management picker over the repo's
// worktrees (Enter = resolve + print path for the cd shim, ctrl+d =
// delete, ctrl+s = show, ctrl+c = create wizard); without a TTY it
// degrades to the subcommand help exactly as before.
func worktreeRootAction(ctx context.Context, c *cli.Command) error {
	if c.NArg() > 0 {
		if c.CommandNotFound != nil {
			c.CommandNotFound(ctx, c, c.Args().First())
			return nil
		}
		return cli_err.Usagef("unknown command %q for `%s`", c.Args().First(), c.FullName())
	}
	if !tui.Interactive() {
		return cli.ShowSubcommandHelp(c)
	}
	repoRoot, err := resolveRepo()
	if err != nil {
		// No repo to manage from here — the picker has nothing to list.
		return cli.ShowSubcommandHelp(c)
	}
	return worktreeActionPicker(ctx, repoRoot)
}

// worktreeActionPicker is the bare-`treeman worktree` surface: a
// filterable single-select over the repo's worktrees whose plain
// Enter resolves + prints the path (stdout carries only the path —
// the cd-substitution contract), and whose action keys hand the row
// to the same flows as the named subcommands.
func worktreeActionPicker(ctx context.Context, repoRoot string) error {
	out := ui.OutputFrom(ctx)
	occ, err := occupiedWorktrees(ctx, repoRoot)
	if err != nil {
		return err
	}
	if len(occ) == 0 {
		out.Notice("No worktrees yet.")
		out.Tip("create one with: treeman worktree create <branch>")
		return nil
	}
	branches := slices.Sorted(maps.Keys(occ))
	rows := make([]markerRow, len(branches))
	paths := make([]string, len(branches))
	for i, branch := range branches {
		paths[i] = occ[branch]
		rows[i] = worktreeMarkerRow(branch, paths[i], paths[i])
	}
	res, err := selectWithMarkers(ctx, tui.Select, rows, nil, tui.Options{
		Prompt:    "open",
		Values:    paths,
		Secondary: &tui.Secondary{Hint: "create"},
		Actions: []tui.Action{
			{Key: "ctrl+d", Name: "delete", Hint: "delete", NeedsSelection: true},
			{Key: "ctrl+s", Name: "show", Hint: "show", NeedsSelection: true},
		},
	})
	if err != nil {
		return err
	}
	switch res.Outcome {
	case tui.OutcomeAccept:
		return manageWorktree(ctx, repoRoot, paths[res.Index], res.Action)
	case tui.OutcomeSecondary:
		name, base, werr := branchWizard(ctx, repoRoot, res.Query)
		if werr != nil || name == "" {
			return werr
		}
		created, cerr := spawnWorktree(ctx, repoRoot, rpc.WorktreeCreateArgs{Branch: name, From: base, DeferCheckout: true}, waitSpec{})
		if cerr != nil {
			return cerr
		}
		return printWorktree(ctx, created)
	case tui.OutcomeQuit:
	}
	return nil
}

func manageWorktree(ctx context.Context, repoRoot, path, action string) error {
	switch action {
	case "delete":
		// Same flow as `wt delete <path>`: the root command carries no
		// --force, so the confirmations still apply.
		target, err := targetCheckout(ctx, path)
		if err != nil {
			return err
		}
		return runDelete(ctx, deleteOptions{}, []worktree.Checkout{target})
	case "show":
		return showWorktree(ctx, path)
	default:
		return landExisting(ctx, repoRoot, path)
	}
}

// createWorktree runs a create task to completion and decodes its
// result — the one source of the created worktree's path, so no caller
// has to re-derive it from the branch name.
func createWorktree(ctx context.Context, task rpc.Task) (worktree.CreateResult, error) {
	var res worktree.CreateResult
	err := taskResult(ctx, task, &res)
	return res, err
}

func wtCreate() *cli.Command {
	cmd := withResult[cli_out.Worktree](&cli.Command{
		Name:  "create",
		Usage: "Create a worktree end-to-end",
		Description: `Creates a linked worktree, patches the env files, registers it
in SQLite, then hands the rest to the daemon: links, copies and ports.
The worktree stays dormant (no setup hooks, no databases) until it is
first used: ` + "`treeman go`" + ` into it, ` + "`treeman db prepare`" + `,
` + "`treeman db reset`" + ` or ` + "`treeman worktree setup`" + ` sets it up.
--setup sets it up right away instead. Default is dispatch-and-return;
--wait subscribes to the run's events and blocks until finalize
completes (its live progress lines are plain text on stderr,
machine-parseable when piped).

Prints the new worktree's path (with --json, the worktree object); its
progress goes to stderr.`,
		Flags: append([]cli.Flag{
			fromFlag("base branch"),
			&cli.StringFlag{Name: "path", Aliases: []string{"p"}, Usage: "explicit worktree path"},
			&cli.BoolFlag{
				Name:    "setup",
				Aliases: []string{"s"},
				Usage:   "run setup now instead of on first use",
			},
			&cli.BoolFlag{
				Name:  "skip-hooks",
				Usage: "checkout only: no create hooks, no databases (links/copies/patches still applied inline)",
			},
			&cli.BoolFlag{
				Name:  "skip-prepare",
				Usage: "run hooks/links/copies/patches but provision no databases",
			},
			&cli.BoolFlag{
				Name:  "no-fetch",
				Usage: "skip the pre-create `git fetch origin <base>` (defaults on so new branches pick up upstream commits)",
			},
		}, waitFlags()...),
		Action: func(ctx context.Context, c *cli.Command) error {
			wait, err := waitFrom(c)
			if err != nil {
				return err
			}
			branch := wtCreateSpec.first(c)
			repoRoot, err := resolveRepo()
			if err != nil {
				return err
			}
			createArgs := rpc.WorktreeCreateArgs{
				Branch:      branch,
				From:        c.String(fromFlagName),
				Path:        c.String("path"),
				NoFetch:     c.Bool("no-fetch"),
				SkipHooks:   c.Bool("skip-hooks"),
				SkipPrepare: c.Bool("skip-prepare"),
				Setup:       c.Bool("setup"),
			}
			path, err := spawnWorktree(ctx, repoRoot, createArgs, wait)
			if err != nil {
				return err
			}
			return printWorktree(ctx, path)
		},
	})
	return withSeeAlso(withExamples(withArgs(cmd, wtCreateSpec),
		`treeman worktree create PROJ-1234`,
		`treeman worktree create feature/x --from origin/develop`,
		`treeman worktree create feature/x --setup --wait`,
		`cd "$(treeman worktree create feat)"`,
	), "treeman worktree delete", "treeman worktree setup", "treeman go")
}

var wtCreateSpec = argsSpec{usage: "<branch>", min: 1, max: 1}

// printWorktree prints the registered worktree at path as a command's
// result: its object with --json, else its path.
func printWorktree(ctx context.Context, path string) error {
	obj, found, err := registeredWorktree(ctx, path)
	if err != nil {
		return err
	}
	if !found {
		return cli_err.Classify(cli_err.KindNotFound, fmt.Errorf("the worktree at %s is not registered", path))
	}
	return printWorktreeObject(ctx, obj)
}

func printWorktreeObject(ctx context.Context, obj cli_out.Worktree) error {
	return ui.OutputFrom(ctx).Result(obj, func(w io.Writer) { printLines(w, []string{obj.Path}) })
}

// registeredWorktree is the object of the registered worktree at path,
// and whether there is one.
func registeredWorktree(ctx context.Context, path string) (cli_out.Worktree, bool, error) {
	st, err := openSharedStore(ctx)
	if err != nil {
		return cli_out.Worktree{}, false, fmt.Errorf("open the treeman store to read the worktree at %s: %w", path, err)
	}
	row, err := st.LookupActiveWorktreeByPath(ctx, path)
	if err != nil {
		return cli_out.Worktree{}, false, fmt.Errorf("look up the worktree at %s: %w", path, err)
	}
	if row.ID == 0 {
		return cli_out.Worktree{}, false, nil
	}
	obj, err := worktree.Object(ctx, st, row.ID)
	return obj, err == nil, err
}

// spawnWorktree creates the worktree and returns its path. With --wait
// it streams the daemon's progress and returns only once
// setup hooks + prepare have finished, failing when they failed (the
// checkout is kept); otherwise it reports the queued create and
// returns at once.
func spawnWorktree(ctx context.Context, repoRoot string, args rpc.WorktreeCreateArgs, w waitSpec) (string, error) {
	out := ui.OutputFrom(ctx)
	if !w.block {
		res, err := createWorktree(ctx, args.Task(repoRoot, shell_env.Inherited()))
		if err != nil {
			return "", err
		}
		printCreateResult(out, res)
		return res.WtPath, nil
	}
	args.Wait = true
	if err := dispatchTask(ctx, args.Task(repoRoot, shell_env.Inherited()), w, "worktree create"); err != nil {
		return "", err
	}
	path, ok, err := registryWorktreeForBranch(ctx, repoRoot, args.Branch)
	if err != nil {
		return "", err
	}
	switch {
	case ok:
	case args.Path != "":
		path = args.Path
	default:
		return "", errors.New("create finished but the worktree row is not visible yet — check `worktree list`")
	}
	st, err := openSharedStore(ctx)
	if err != nil {
		return "", fmt.Errorf("open the treeman store to read whether %s was set up: %w", path, err)
	}
	setUp, err := st.WorktreeAtPathSetUp(ctx, repoRoot, path)
	if err != nil {
		return "", err
	}
	if !setUp {
		out.Success("%s: %s (treeman worktree setup)", path, worktree.DormantMessage)
		return path, nil
	}
	out.Success("ready: %s", path)
	return path, nil
}

// printCreateResult reports the structured worktree_create outcome on
// stderr. The daemon performed the work; this is the CLI's human echo
// of it.
func printCreateResult(out *ui.Output, res worktree.CreateResult) {
	switch res.Status {
	case worktree.CreatedNoop:
		out.Notice("worktree already exists at %s", res.WtPath)
		return
	case worktree.CreatedReady:
		out.Success("created %s, set up", res.WtPath)
	case worktree.CreatedDormant:
		out.Success("created %s: %s (treeman worktree setup)", res.WtPath, worktree.DormantMessage)
	case worktree.CreatedNoFinalize:
		out.Success("created %s", res.WtPath)
	default:
		out.Success("created %s, setting up in the background", res.WtPath)
		out.Tip("`treeman worktree wait %s` blocks until setup is done and fails if it fails", res.Slug)
	}
	out.Info("worktree #%d slug=%s", res.WorktreeID, res.Slug)
	if len(res.Ports) > 0 {
		out.Info("ports: %s", formatPortMap(res.Ports))
	}
}

func wtDelete() *cli.Command {
	cmd := withResult[cli_out.Deletion](&cli.Command{
		Name:  "delete",
		Usage: "Delete a worktree and its databases",
		Description: `Runs teardown hooks + DB teardown + git worktree remove, then
removes the registry row. The teardown is dispatched to the daemon
over the RPC socket — the CLI returns immediately. --wait instead
blocks until the teardown is complete, its background engine cleanup
included (live spinner on a TTY). If the daemon can't be reached (even after
autostart), the teardown runs in-process instead (blocks until done).

Processes still using the worktree (their working directory,
executable, or an open or mapped file is inside it) are stopped
first, each one named: SIGTERM, then SIGKILL after 5 seconds. The
daemon does the stopping, so the CLI does not wait for it; a process
that survives fails the teardown and leaves the worktree intact. The
invoking shell and treemand's own processes are left alone; the
teardown stops treemand's.

Several targets may be given, and the no-argument picker is a
Tab-toggle multi-select — both delete every named worktree in one
invocation.

Each target is resolved before anything is deleted; one that matches
no worktree fails the whole command. A target that fails, or whose
destroy confirmation is declined, is skipped: the others are still
deleted, the result lists the skipped ones with why, and the command
exits non-zero.`,
		Flags: append([]cli.Flag{
			&cli.BoolFlag{
				Name:  "force",
				Usage: "delete although the directory is gone (a stale registry entry) or a teardown already looks in progress, and carry on past a failed git worktree remove",
			},
			&cli.BoolFlag{
				Name:    "dry-run",
				Aliases: []string{"n"},
				Usage:   "resolve the target + print the git state and the per-engine drop plan; change nothing, connect nowhere",
			},
			// `--detached` runs the teardown inline in this process
			// instead of dispatching it to the daemon over the socket.
			// Kept as a manual escape hatch (debugging / daemon-less
			// teardown); nothing sets it automatically. Not in help.
			&cli.BoolFlag{Name: "detached", Hidden: true, Usage: "run the teardown inline instead of dispatching it to the daemon"},
		}, waitFlags()...),
		ShellComplete: completeWorktrees,
		Action: func(ctx context.Context, c *cli.Command) error {
			wait, err := waitFrom(c)
			if err != nil {
				return err
			}
			selectors := worktreesArgSpec.all(c)

			// No target → interactive multi-select over the repo's
			// worktrees (Tab marks, Enter deletes the marked set).
			if len(selectors) == 0 {
				repoRoot, err := resolveRepo()
				if err != nil {
					return err
				}
				picked, err := pickWorktrees(ctx, repoRoot, "select worktrees to remove")
				if err != nil {
					return err
				}
				if len(picked) == 0 {
					return nil
				}
				selectors = picked
				// The picker self-erases on exit, so echo what it
				// concluded while it's still on the record — dim, on
				// stderr, ahead of any prompt or teardown output.
				names := make([]string, len(picked))
				for i, t := range picked {
					names[i] = filepath.Base(t)
				}
				ui.OutputFrom(ctx).Tip("selected %d worktree(s): %s", len(picked), strings.Join(names, ", "))
			}

			targets, err := resolveDeleteTargets(ctx, selectors)
			if err != nil {
				return err
			}
			if c.Bool("dry-run") {
				return previewDeletes(ctx, targets)
			}
			return runDelete(ctx, deleteOptions{
				force:    c.Bool("force"),
				wait:     wait,
				detached: c.Bool("detached"),
			}, targets)
		},
	}, variant[[]cli_out.StorePlan]("dry-run"))
	return withSeeAlso(withExamples(withArgs(cmd, worktreesArgSpec),
		`treeman worktree delete PROJ-1234`,
		`treeman worktree delete PROJ-1234 --wait`,
		`treeman worktree delete PROJ-1234 PROJ-5678`,
		`treeman worktree delete '#12'`,
		`treeman worktree delete /path/to/wt --force`,
	), "treeman worktree setup", "treeman worktree gc")
}

// deleteOptions are the flags a delete runs with.
type deleteOptions struct {
	force    bool
	wait     waitSpec
	detached bool
}

// runDelete deletes the targets and prints what was deleted and what
// was skipped — unless nothing was deleted and something failed, which
// leaves only the error.
func runDelete(ctx context.Context, opts deleteOptions, targets []worktree.Checkout) error {
	result, err := deleteWorktrees(ctx, opts, targets)
	if len(result.Deleted) > 0 || err == nil {
		if perr := ui.OutputFrom(ctx).Result(result, func(w io.Writer) { printLines(w, result.Deleted) }); perr != nil {
			return errors.Join(err, perr)
		}
	}
	return err
}

// deleteWorktrees tears every target down independently: one failure
// or declined confirmation must not strand the rest. It returns what
// was deleted and what was skipped, and an error naming every skipped
// target.
func deleteWorktrees(ctx context.Context, opts deleteOptions, targets []worktree.Checkout) (cli_out.Deletion, error) {
	result := cli_out.Deletion{Deleted: []string{}, Skipped: []cli_out.SkippedTarget{}}
	batch := len(targets) > 1
	proceed := targets
	if batch {
		// Batch confirmation: hoist the dirty/unpushed probes out of
		// the per-target loop so N risky picks cost ONE question
		// instead of N sequential ones (#77).
		plan, err := confirmBatchDelete(ctx, targets)
		if err != nil {
			return result, err
		}
		proceed = plan.proceed
		result.Skipped = append(result.Skipped, plan.declined...)
	}
	declined := make([]string, 0, len(result.Skipped))
	for _, sk := range result.Skipped {
		declined = append(declined, sk.Worktree)
	}
	var errs []error
	for _, target := range proceed {
		skipped, err := deleteWorktreeTarget(ctx, opts, target, batch)
		switch {
		case err != nil:
			errs = append(errs, err)
			result.Skipped = append(result.Skipped, cli_out.SkippedTarget{Worktree: target.Path, Reason: err.Error()})
		case skipped != nil:
			declined = append(declined, skipped.Worktree)
			result.Skipped = append(result.Skipped, *skipped)
		default:
			result.Deleted = append(result.Deleted, target.Path)
		}
	}
	if len(declined) > 0 {
		errs = append(errs, errDeleteDeclined(declined))
	}
	return result, errors.Join(errs...)
}

// unregenerableState names what deleting wtPath would destroy beyond
// recovery: uncommitted changes and commits not on its upstream. An
// empty result means the worktree can be recreated from the remote.
func unregenerableState(ctx context.Context, wtPath string) ([]string, error) {
	dirty, err := git_env.HasWorkingTreeChanges(ctx, wtPath)
	if err != nil {
		return nil, fmt.Errorf("check %s for uncommitted changes before deleting it: %w", wtPath, err)
	}
	unpushed, err := git_env.HasUnpushedCommits(ctx, wtPath)
	if err != nil {
		return nil, fmt.Errorf("check %s for unpushed commits before deleting it: %w", wtPath, err)
	}
	var reasons []string
	if dirty {
		reasons = append(reasons, "uncommitted changes")
	}
	if unpushed {
		reasons = append(reasons, "unpushed commits")
	}
	return reasons, nil
}

// deleteTargetRisks is unregenerableState for a delete target whose
// directory may already be gone: a stale registry entry has nothing
// left on disk to lose, so it reports no reasons and is left to the
// teardown's own stale-entry handling.
func deleteTargetRisks(ctx context.Context, wtPath string) ([]string, error) {
	_, err := os.Stat(wtPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("stat %s before deleting it: %w", wtPath, err)
	}
	return unregenerableState(ctx, wtPath)
}

// resolveDeleteTargets resolves every selector of a delete before
// anything is deleted, failing with every selector that does not
// resolve.
func resolveDeleteTargets(ctx context.Context, selectors []string) ([]worktree.Checkout, error) {
	targets := make([]worktree.Checkout, 0, len(selectors))
	var errs []error
	for _, sel := range selectors {
		target, err := targetCheckout(ctx, sel)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		targets = append(targets, target)
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return targets, nil
}

// batchDeletePlan is the outcome of a multi-target delete's single
// confirmation. proceed holds the targets, in the order given, to tear
// down without a further prompt: the clean ones, plus the risky ones
// when the confirmation was accepted. declined holds the risky
// worktrees left intact because it was not.
type batchDeletePlan struct {
	proceed  []worktree.Checkout
	declined []cli_out.SkippedTarget
}

// confirmBatchDelete hoists the dirty/unpushed probes for a
// multi-target delete into one danger-styled confirmation. Every
// target with unregenerable state gets a line naming the worktree, its
// branch, and its reasons; a single ConfirmYes then covers all of
// them. Declining it skips only those targets, never the clean ones.
func confirmBatchDelete(ctx context.Context, targets []worktree.Checkout) (batchDeletePlan, error) {
	type finding struct {
		path    string
		label   string
		reasons []string
	}
	risks := make([][]string, len(targets))
	probeErrs := make([]error, len(targets))
	parallelWtRows(ctx, len(targets), func(ctx context.Context, i int) {
		risks[i], probeErrs[i] = deleteTargetRisks(ctx, targets[i].Path)
	})
	risky := make([]bool, len(targets))
	var findings []finding
	for i, target := range targets {
		wtPath := target.Path
		if err := probeErrs[i]; err != nil {
			return batchDeletePlan{}, fmt.Errorf("delete target %s: %w", wtPath, err)
		}
		reasons := risks[i]
		if len(reasons) == 0 {
			continue
		}
		risky[i] = true
		label := wtPath
		if branch, berr := git_cmd.String(ctx, wtPath, "rev-parse", "--abbrev-ref", "HEAD"); berr == nil && branch != "" {
			label = fmt.Sprintf("%s (%s)", wtPath, branch)
		}
		findings = append(findings, finding{path: wtPath, label: label, reasons: reasons})
	}
	confirmed := true
	if len(findings) > 0 {
		details := make([]string, len(findings))
		for i, f := range findings {
			details[i] = f.label + " — " + strings.Join(f.reasons, ", ")
		}
		var err error
		confirmed, err = ui.Confirm(
			"destroy "+plural(len(findings), "worktree", "worktrees")+" with unregenerable state?",
			ui.AnswerYes,
			details...)
		if err != nil {
			return batchDeletePlan{}, err
		}
	}
	var plan batchDeletePlan
	for i, target := range targets {
		if risky[i] && !confirmed {
			continue
		}
		plan.proceed = append(plan.proceed, target)
	}
	if !confirmed {
		for _, f := range findings {
			plan.declined = append(plan.declined, declinedTarget(f.path, f.reasons))
		}
	}
	return plan, nil
}

// declinedTarget is a worktree left intact because the confirmation to
// destroy its reasons was declined.
func declinedTarget(path string, reasons []string) cli_out.SkippedTarget {
	return cli_out.SkippedTarget{Worktree: path, Reason: "destroy declined: " + strings.Join(reasons, ", ")}
}

// errDeleteDeclined reports the worktrees a delete left intact because
// their destroy confirmation was declined: a refusal --yes would have
// passed.
func errDeleteDeclined(paths []string) error {
	return cli_err.Classify(cli_err.KindConflict, fmt.Errorf("destroy confirmation declined, %d worktree(s) not deleted: %s",
		len(paths), strings.Join(paths, ", ")))
}

// deleteWorktreeTarget tears down one resolved worktree: the cwd
// refusal, the dirty/unpushed confirmation, then the delete itself.
// preConfirmed suppresses the per-target confirmation (the
// multi-target batch prompt already covered it). A declined
// confirmation returns the target as skipped. Confirmation lives in
// the CLI — worktree.Delete itself is non-interactive.
func deleteWorktreeTarget(
	ctx context.Context,
	opts deleteOptions,
	target worktree.Checkout,
	preConfirmed bool,
) (*cli_out.SkippedTarget, error) {
	out := ui.OutputFrom(ctx)
	wtPath, repoRoot := target.Path, target.RepoRoot

	// Refuse to tear down the worktree the shell is standing in —
	// the daemon would rm -rf it under the user's feet and leave
	// the shell in a deleted directory. `tm rm` is the leave-and-drop
	// flow. The main repo root is exempt
	// here: worktree.Delete has its own dedicated main-worktree
	// refusal and that error message must win.
	if !strings.EqualFold(filepath.Clean(wtPath), filepath.Clean(repoRoot)) {
		if err := refuseDeletingCurrentWorktree(wtPath); err != nil {
			return nil, err
		}
	}

	// Prompt policy (zsh gwtd parity): a clean, fully-pushed
	// worktree deletes without ceremony — its state is
	// regenerable. Only uncommitted changes / unpushed commits
	// warrant a stop, and then as a default-yes warning naming
	// the reason.
	if !preConfirmed {
		reasons, err := deleteTargetRisks(ctx, wtPath)
		if err != nil {
			return nil, fmt.Errorf("delete target %s: %w", wtPath, err)
		}
		if len(reasons) > 0 {
			confirmed, err := ui.Confirm(fmt.Sprintf("Worktree %s has %s — destroy?", wtPath, strings.Join(reasons, ", ")), ui.AnswerYes)
			if err != nil {
				return nil, err
			}
			if !confirmed {
				skipped := declinedTarget(wtPath, reasons)
				return &skipped, nil
			}
		}
	}

	// Name the resolved target before anything destructive happens —
	// a clean worktree fires no confirmation, so without this line a
	// wrong-slug delete is only discoverable afterwards via wt list.
	if branch, berr := git_cmd.String(ctx, wtPath, "rev-parse", "--abbrev-ref", "HEAD"); berr == nil && branch != "" {
		out.Notice("deleting %s (branch %s)", wtPath, branch)
	} else {
		out.Notice("deleting %s", wtPath)
	}
	out.Tip("its databases and the git worktree are dropped; follow with `treeman logs -w %s --follow`", wtPath)

	req := worktree.DeleteRequest{
		RepoRoot: repoRoot,
		WtPath:   wtPath,
		Force:    opts.force,
		Env:      shell_env.Inherited(),
		Panes:    tmux.Server{},
		Detached: opts.detached,
	}
	return nil, teardown(ctx, req, opts.wait)
}

// teardown deletes the worktree req names: dispatched to the daemon, or
// with --wait blocking until its teardown ended.
func teardown(ctx context.Context, req worktree.DeleteRequest, w waitSpec) error {
	if !w.block {
		_, err := worktree.Delete(ctx, req, cliSink{ui.OutputFrom(ctx)})
		return err
	}
	return deleteAndWait(ctx, req, w)
}

// deleteAndWait implements `wt delete --wait` (#50): anchor the
// teardown's events BEFORE dispatch (the row may be marked deleted
// mid-teardown), dispatch it, then block within w's timeout until the
// teardown is complete, engine cleanup included — or return at once
// when the teardown ran in-process.
func deleteAndWait(ctx context.Context, req worktree.DeleteRequest, w waitSpec) error {
	out := ui.OutputFrom(ctx)
	st, closer, err := openLogStore(ctx)
	if err != nil {
		return err
	}
	defer closer()
	row, err := st.LookupActiveWorktreeByPath(ctx, req.WtPath)
	if err != nil {
		return fmt.Errorf("resolve %s: %w", req.WtPath, err)
	}
	if row.ID == 0 {
		return cli_err.Usagef("--%s needs a registered worktree to follow, and %s is not one", waitFlagName, req.WtPath)
	}
	anchor := store.Event{Ts: time.Now().UnixMilli()}

	res, err := worktree.Delete(ctx, req, cliSink{out})
	if err != nil {
		return err
	}
	if res.Status == worktree.DeleteInline {
		out.Success("torn down: %s", req.WtPath)
		return nil
	}
	target := worktreeRow{ID: row.ID, Slug: row.Slug, Branch: row.Branch, Path: row.Path}
	return w.await(ctx, "the teardown of "+req.WtPath, func(ctx context.Context) error {
		return awaitDaemonWork(ctx, st, teardownWork, target, anchor)
	})
}

// refuseDeletingCurrentWorktree errors when the shell's cwd is inside
// wtPath: the teardown would remove the directory under the user's feet.
func refuseDeletingCurrentWorktree(wtPath string) error {
	top, err := currentWorktreeTop()
	if err != nil {
		return fmt.Errorf("check whether %s is the worktree you're in: %w", wtPath, err)
	}
	if top == wtPath {
		return cli_err.Classify(cli_err.KindConflict,
			errors.New("refusing to delete the worktree you're in — use `tm rm`, or `cd \"$(treeman go main)\"` first"))
	}
	return nil
}

// previewDeletes implements `wt delete --dry-run` (#60): per target the
// git state and the per-engine drop plan PreviewTeardown renders, with
// NO engine connections. Refusals that would stop the real delete (main
// worktree, cwd) still error — a preview that lies about being
// deletable is worse than none.
func previewDeletes(ctx context.Context, targets []worktree.Checkout) error {
	plans := make([]cli_out.StorePlan, 0, len(targets))
	for _, target := range targets {
		plan, err := previewDelete(ctx, target.RepoRoot, target.Path)
		if err != nil {
			return err
		}
		plans = append(plans, plan)
	}
	return ui.OutputFrom(ctx).Result(plans, func(w io.Writer) {
		for _, plan := range plans {
			printStorePlan(w, plan, "nothing was removed")
		}
	})
}

func previewDelete(ctx context.Context, repoRoot, wtPath string) (cli_out.StorePlan, error) {
	if strings.EqualFold(filepath.Clean(wtPath), filepath.Clean(repoRoot)) {
		return cli_out.StorePlan{}, fmt.Errorf(
			"refusing to delete %q: it is the repo's main worktree (primary checkout), not a linked worktree",
			wtPath,
		)
	}
	if err := refuseDeletingCurrentWorktree(wtPath); err != nil {
		return cli_out.StorePlan{}, err
	}
	branch := git_env.DetectBranch(ctx, wtPath)
	cfg, err := resolve.LoadResolvedForWorktree(repoRoot, wtPath)
	if err != nil {
		return cli_out.StorePlan{}, err
	}
	sl, err := registrySlug(ctx, repoRoot, wtPath)
	if err != nil {
		return cli_out.StorePlan{}, err
	}
	dbs, err := prepare.PreviewTeardown(&cfg, repoRoot, wtPath, sl, branch)
	if err != nil {
		return cli_out.StorePlan{}, err
	}
	return storePlan(wtPath, branch, dbs), nil
}

// storePlan is the dry-run document of the entries a preview
// rendered.
func storePlan(wtPath, branch string, dbs []prepare.PlanEntry) cli_out.StorePlan {
	plan := cli_out.StorePlan{Worktree: wtPath, Branch: cli_out.String(branch), Stores: make([]cli_out.PlannedStore, len(dbs))}
	for i, d := range dbs {
		plan.Stores[i] = cli_out.PlannedStore{Store: d.Store, Engine: d.Engine, Kind: d.Kind, Names: cli_out.Strings(d.Names)}
	}
	return plan
}

// printStorePlan renders a dry-run plan as a heading naming the
// worktree and one line per database: engine, kind, then the namespace
// list (clones inlined).
func printStorePlan(w io.Writer, plan cli_out.StorePlan, outcome string) {
	branch := "detached"
	if plan.Branch != nil {
		branch = *plan.Branch
	}
	_, _ = fmt.Fprintf(w, "dry run for %s (branch %s) — %s:\n", plan.Worktree, branch, outcome)
	for _, d := range plan.Stores {
		_, _ = fmt.Fprintf(w, "  %s (%s) %s: %s\n", ui.Bold(d.Store), d.Engine, ui.Dim(d.Kind), strings.Join(d.Names, ", "))
	}
}

func registrySlug(ctx context.Context, repoRoot, wtPath string) (string, error) {
	st, err := openSharedStore(ctx)
	if err != nil {
		return "", fmt.Errorf("open the treeman store to read the slug of %s: %w", wtPath, err)
	}
	var sl string
	err = st.DB.QueryRowContext(ctx, `
		SELECT COALESCE(w.slug,'') FROM worktrees w JOIN repos r ON r.id = w.repo_id
		WHERE r.path = ? COLLATE NOCASE AND w.path = ? COLLATE NOCASE AND w.deleted_at IS NULL`,
		repoRoot, wtPath).Scan(&sl)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("read the registered slug of %s: %w", wtPath, err)
	}
	return sl, nil
}

// previewBranchReset implements `db reset --dry-run` (#60): the
// branch_scoped namespaces that would be dropped + re-seeded, pure
// name math — no daemon dispatch, no engine connections.
func previewBranchReset(ctx context.Context, engine, repoRoot, wtPath string) error {
	branch := git_env.DetectBranch(ctx, wtPath)
	cfg, err := resolve.LoadResolvedForWorktree(repoRoot, wtPath)
	if err != nil {
		return err
	}
	sl, err := registrySlug(ctx, repoRoot, wtPath)
	if err != nil {
		return err
	}
	dbs, err := prepare.PreviewBranchReset(&cfg, repoRoot, wtPath, sl, branch)
	if err != nil {
		return err
	}
	if engine != "" {
		filtered := dbs[:0]
		for _, d := range dbs {
			if strings.EqualFold(d.Engine, engine) {
				filtered = append(filtered, d)
			}
		}
		dbs = filtered
	}
	out := ui.OutputFrom(ctx)
	if len(dbs) == 0 {
		out.Hint("no store has per: branch — a reset would be a no-op")
	}
	plan := storePlan(wtPath, branch, dbs)
	return out.Result(plan, func(w io.Writer) { printStorePlan(w, plan, "nothing was reset") })
}

const (
	wtListDefaultColumns = colBranch + "," + colState + "," + colPorts + "," + colAge + "," + colPath

	colBranch   = "branch"
	colState    = "state"
	colPorts    = "ports"
	colAge      = "age"
	colPath     = "path"
	colSlug     = "slug"
	colID       = "id"
	colRepo     = "repo"
	colStatus   = "status"
	colServices = "services"
	colSize     = "size"
	colHead     = "head"
	colVisited  = "visited"
)

func wtList() *cli.Command {
	return withSeeAlso(withExamples(withResult[[]cli_out.Worktree](&cli.Command{
		Name:  "list",
		Usage: "List active worktrees",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:    "columns",
				Aliases: []string{"c"},
				Value:   wtListDefaultColumns,
				Usage:   "comma-separated columns in display order: " + strings.Join(wtListColumnNames(), ", "),
			},
			&cli.StringSliceFlag{Name: "state", Aliases: []string{"S"}, Usage: "only worktrees in this lifecycle state; repeatable"},
			&cli.StringFlag{
				Name:    "sort",
				Aliases: []string{"s"},
				Value:   "visited",
				Usage:   "branch | age (newest first) | visited (most recent first) | id",
			},
			&cli.StringFlag{Name: repoFilterFlagName, Usage: "only the worktrees of the repo at this path"},
			&cli.BoolFlag{
				Name:    "all",
				Aliases: []string{"a"},
				Usage:   "list every registered repo (default: the cwd's repo when inside one, every repo otherwise)",
			},
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			out := ui.OutputFrom(ctx)
			cols, err := selectWtListColumns(c.String("columns"))
			if err != nil {
				return err
			}
			st, err := openDefaultStore(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = st.Close() }()
			scope, err := resolveWtListScope(ctx, st, c.String(repoFilterFlagName), c.Bool("all"))
			if err != nil {
				return err
			}
			loadCols := cols
			if out.Mode() == ui.ModeJSON {
				loadCols = nil
			}
			rows, err := loadWtList(ctx, st, scope, loadCols, c.StringSlice("state"), c.String("sort"), defaultWtListProbes())
			if err != nil {
				return err
			}
			if len(rows) == 0 {
				out.Notice("no active worktrees")
				out.Tip("%s", "create one with: treeman worktree create <branch>")
			}
			var objs []cli_out.Worktree
			if out.Mode() == ui.ModeJSON {
				ids := make([]int64, len(rows))
				for i, r := range rows {
					ids[i] = r.ID
				}
				objs, err = worktree.Objects(ctx, st, ids)
				if err != nil {
					return err
				}
			}
			return out.Result(objs, func(io.Writer) { renderWtList(out, rows, cols) })
		},
	}), `treeman worktree list`, `treeman worktree list --columns branch,path`, `treeman worktree list --all`), "treeman worktree show", "treeman worktree branches")
}

type wtListNeeds uint8

const (
	wtNeedState wtListNeeds = 1 << iota
	wtNeedPorts
	wtNeedHead
	wtNeedStatus
	wtNeedServices
	wtNeedSize
)

type wtListColumn struct {
	name   string
	header string
	needs  wtListNeeds
	cell   func(wtRow) string
}

var wtListColumns = []wtListColumn{
	{name: colBranch, header: "BRANCH", cell: wtListBranchCell},
	{name: colState, header: "STATE", needs: wtNeedState, cell: wtListStateCell},
	{name: colPorts, header: "PORTS", needs: wtNeedPorts, cell: wtListPortsCell},
	{name: colAge, header: "AGE", cell: func(r wtRow) string { return ui.Dim(lastLabel(0, r.CreatedAtMs)) }},
	{name: colPath, header: "PATH", cell: func(r wtRow) string { return r.DisplayPath }},
	{name: colSlug, header: "SLUG", cell: func(r wtRow) string { return ui.Cyan(r.Slug) }},
	{name: colID, header: "ID", cell: func(r wtRow) string { return ui.Dim(strconv.FormatInt(r.ID, 10)) }},
	{name: colRepo, header: "REPO", cell: func(r wtRow) string { return r.RepoPath }},
	{name: colStatus, header: "STATUS", needs: wtNeedStatus, cell: wtListStatusCell},
	{name: colServices, header: "SERVICES", needs: wtNeedServices, cell: wtListServicesCell},
	{name: colSize, header: "SIZE", needs: wtNeedSize, cell: func(r wtRow) string { return ui.Dim(humanBytes(r.SizeBytes)) }},
	{name: colHead, header: "HEAD", needs: wtNeedHead, cell: func(r wtRow) string { return ui.Dim(lastLabel(r.HeadTs, 0)) }},
	{name: colVisited, header: "VISITED", cell: func(r wtRow) string { return ui.Dim(lastLabel(0, r.VisitedAtMs)) }},
}

func wtListColumnNames() []string {
	names := make([]string, len(wtListColumns))
	for i, c := range wtListColumns {
		names[i] = c.name
	}
	return names
}

func selectWtListColumns(spec string) ([]wtListColumn, error) {
	valid := wtListColumnNames()
	out := make([]wtListColumn, 0, len(wtListColumns))
	for raw := range strings.SplitSeq(spec, ",") {
		name := strings.TrimSpace(raw)
		i := slices.IndexFunc(wtListColumns, func(c wtListColumn) bool { return c.name == name })
		if i < 0 {
			return nil, cli_err.Usagef("unknown --columns name %q (valid: %s)", name, strings.Join(valid, ", "))
		}
		out = append(out, wtListColumns[i])
	}
	return out, nil
}

func wtListNeedsForColumns(cols []wtListColumn) wtListNeeds {
	var needs wtListNeeds
	for _, c := range cols {
		needs |= c.needs
	}
	return needs
}

func wtListBranchCell(r wtRow) string {
	branch := r.Branch
	if branch == "" {
		branch = "-"
	}
	if r.IsMain {
		return branch + " " + ui.Cyan("*")
	}
	return branch
}

func wtListStateCell(r wtRow) string {
	label := r.StateLabel
	if label == "" {
		label = r.State
	}
	if strings.Contains(label, "warnings") {
		return ui.Yellow(label)
	}
	return ui.Status(label)
}

func wtListPortsCell(r wtRow) string {
	names := store.SortedSlotNames(r.Ports)
	parts := make([]string, len(names))
	for i, name := range names {
		parts[i] = fmt.Sprintf("%s:%d", name, r.Ports[name])
	}
	return strings.Join(parts, " ")
}

func wtListStatusCell(r wtRow) string {
	if r.StatusError != "" {
		return ui.Yellow("?")
	}
	return colorStatus(r.Dirty, r.Unpushed)
}

func wtListServicesCell(r wtRow) string {
	return fmt.Sprintf("%d/%d", r.ServiceRunning, r.ServiceTotal)
}

func enrichRowsServices(ctx context.Context, rows []wtRow) error {
	resp, err := rpc.Call(ctx, rpc.Request{
		Method:      rpc.MethodServiceList,
		ServiceList: &rpc.ServiceListArgs{},
	})
	if err != nil {
		if errors.Is(err, rpc.ErrDaemonUnreachable) {
			return fmt.Errorf("list services for worktree list: the daemon is not running; start it with `treeman daemon start`: %w", err)
		}
		return fmt.Errorf("list services for worktree list: %w", err)
	}
	if err := resp.Failure(); err != nil {
		return fmt.Errorf("list services for worktree list: %w", err)
	}
	if resp.Kind != rpc.KindServices {
		return fmt.Errorf("list services for worktree list: unexpected response %q", resp.Kind)
	}
	type counts struct{ running, total int }
	byPath := map[string]*counts{}
	for _, s := range resp.Services {
		c := byPath[s.Worktree]
		if c == nil {
			c = &counts{}
			byPath[s.Worktree] = c
		}
		c.total++
		if s.State == string(services.StateRunning) {
			c.running++
		}
	}
	for i := range rows {
		if c := byPath[rows[i].Path]; c != nil {
			rows[i].ServiceRunning, rows[i].ServiceTotal = c.running, c.total
		}
	}
	return nil
}

type wtListScope struct {
	repoPath   string
	singleRepo bool
}

func resolveWtListScope(ctx context.Context, st *store.Store, repoFlag string, all bool) (wtListScope, error) {
	if repoFlag != "" && all {
		return wtListScope{}, cli_err.Usagef("--%s and --all are mutually exclusive", repoFilterFlagName)
	}
	if repoFlag != "" {
		root, err := absPath(repoFlag)
		if err != nil {
			return wtListScope{}, err
		}
		repoID, err := st.LookupRepoID(ctx, root)
		if err != nil {
			return wtListScope{}, fmt.Errorf("look up repo %s: %w", root, err)
		}
		if repoID == 0 {
			return wtListScope{}, fmt.Errorf("no repo registered at %s", repoFlag)
		}
		return wtListScope{repoPath: root, singleRepo: true}, nil
	}
	if all {
		return wtListScope{}, nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return wtListScope{}, fmt.Errorf("resolve the current directory to scope worktree list: %w", err)
	}
	root, err := git_env.MainRoot(ctx, cwd)
	if errors.Is(err, git_env.ErrNoMainRoot) {
		return wtListScope{}, nil
	}
	if err != nil {
		return wtListScope{}, err
	}
	return wtListScope{repoPath: root, singleRepo: true}, nil
}

// wtRow is one row of the `treeman worktree list` table.
type wtRow struct {
	ID             int64
	Slug           string
	Branch         string
	Path           string
	DisplayPath    string
	RepoPath       string
	IsMain         bool
	CreatedAtMs    int64
	SetupAtMs      int64
	VisitedAtMs    int64
	State          string
	StateLabel     string
	Ports          map[string]uint16
	HeadTs         int64
	StatusError    string
	Dirty          bool
	Unpushed       bool
	ServiceRunning int
	ServiceTotal   int
	SizeBytes      int64
}

type wtListProbes struct {
	status   func(context.Context, *wtRow)
	services func(context.Context, []wtRow) error
	size     func(context.Context, string) int64
	head     func(context.Context, []wtRow)
}

func defaultWtListProbes() wtListProbes {
	return wtListProbes{
		status:   enrichRowStatus,
		services: enrichRowsServices,
		size:     treeBytes,
		head:     fillHeadTimestamps,
	}
}

// loadWtRows queries the active-worktree rows the list table (and the
// `tui` dashboard) render. Tearing-down worktrees are excluded in SQL:
// the daemon writes delete:start the instant teardown begins but only
// flips deleted_at when the final git-remove lands, so without the
// predicate a tearing-down worktree lingers in the list for the whole
// DB-drop + hooks window. Self-healing: a failed teardown lands
// delete:error and the worktree reappears.
func loadWtRows(ctx context.Context, st *store.Store, repoPath string) ([]wtRow, error) {
	where := "w.deleted_at IS NULL AND " + store.WorktreeNotTearingDown
	var args []any
	if repoPath != "" {
		where += " AND r.path = ? COLLATE NOCASE"
		args = append(args, repoPath)
	}
	q := `SELECT w.id, w.slug, COALESCE(w.branch,''), w.path, COALESCE(w.last_visited_at, 0), w.created_at, COALESCE(w.setup_at, 0), w.is_main, r.path
		FROM worktrees w JOIN repos r ON r.id = w.repo_id WHERE ` + where + ` ORDER BY w.id`
	rows, err := st.DB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("list active worktrees: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var all []wtRow
	for rows.Next() {
		var r wtRow
		if err := rows.Scan(
			&r.ID, &r.Slug, &r.Branch, &r.Path, &r.VisitedAtMs, &r.CreatedAtMs, &r.SetupAtMs, &r.IsMain, &r.RepoPath,
		); err != nil {
			return nil, fmt.Errorf("scan an active worktree: %w", err)
		}
		all = append(all, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list active worktrees: %w", err)
	}
	return all, nil
}

func loadWtList(
	ctx context.Context,
	st *store.Store,
	scope wtListScope,
	cols []wtListColumn,
	stateFilters []string,
	sortMode string,
	probes wtListProbes,
) ([]wtRow, error) {
	rows, err := loadWtRows(ctx, st, scope.repoPath)
	if err != nil {
		return nil, err
	}
	if err := sortWtRows(rows, sortMode); err != nil {
		return nil, err
	}
	needs := wtListNeedsForColumns(cols)
	if needs&wtNeedState != 0 || len(stateFilters) > 0 {
		if err := enrichWtStates(ctx, st, rows); err != nil {
			return nil, err
		}
	}
	if len(stateFilters) > 0 {
		rows = filterWtRowsByState(rows, stateFilters)
	}
	if err := enrichWtRows(ctx, st, rows, needs&^wtNeedState, probes); err != nil {
		return nil, err
	}
	for i := range rows {
		rows[i].DisplayPath = rows[i].Path
	}
	if scope.singleRepo {
		if err := setWtDisplayPaths(rows); err != nil {
			return nil, err
		}
	}
	return rows, nil
}

func enrichWtStates(ctx context.Context, st *store.Store, rows []wtRow) error {
	if len(rows) == 0 {
		return nil
	}
	ids := make([]int64, len(rows))
	for i := range rows {
		ids[i] = rows[i].ID
	}
	latest, err := st.LatestWorktreeStates(ctx, ids)
	if err != nil {
		return fmt.Errorf("read the setup state of %d worktrees: %w", len(rows), err)
	}
	for i := range rows {
		last := latest[rows[i].ID]
		rows[i].StateLabel = worktree.StateLabel(last)
		state, _ := store.DeriveWorktreeState(last)
		rows[i].State = state
	}
	return nil
}

func enrichWtRows(ctx context.Context, st *store.Store, rows []wtRow, needs wtListNeeds, probes wtListProbes) error {
	if len(rows) == 0 {
		return nil
	}
	if needs&wtNeedState != 0 {
		if err := enrichWtStates(ctx, st, rows); err != nil {
			return err
		}
	}
	if needs&wtNeedPorts != 0 {
		ids := make([]int64, len(rows))
		for i := range rows {
			ids[i] = rows[i].ID
		}
		ports, err := st.WorktreePortsOf(ctx, ids)
		if err != nil {
			return fmt.Errorf("read the ports of %d worktrees: %w", len(rows), err)
		}
		for i := range rows {
			rows[i].Ports = ports[rows[i].ID]
		}
	}
	if needs&wtNeedHead != 0 {
		probes.head(ctx, rows)
	}
	if needs&wtNeedStatus != 0 {
		parallelWtRows(ctx, len(rows), func(ctx context.Context, i int) {
			probes.status(ctx, &rows[i])
		})
	}
	if needs&wtNeedServices != 0 {
		if err := probes.services(ctx, rows); err != nil {
			return err
		}
	}
	if needs&wtNeedSize != 0 {
		parallelWtRows(ctx, len(rows), func(ctx context.Context, i int) {
			rows[i].SizeBytes = probes.size(ctx, rows[i].Path)
		})
	}
	return nil
}

func parallelWtRows(ctx context.Context, n int, probe func(context.Context, int)) {
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(8)
	for i := range n {
		g.Go(func() error {
			probe(gctx, i)
			return nil
		})
	}
	_ = g.Wait()
}

func filterWtRowsByState(rows []wtRow, states []string) []wtRow {
	wanted := make(map[string]struct{}, len(states))
	for _, s := range states {
		wanted[strings.ToLower(s)] = struct{}{}
	}
	out := make([]wtRow, 0, len(rows))
	for _, r := range rows {
		if _, ok := wanted[strings.ToLower(r.State)]; ok {
			out = append(out, r)
			continue
		}
		if _, ok := wanted[strings.ToLower(r.StateLabel)]; ok {
			out = append(out, r)
		}
	}
	return out
}

func sortWtRows(rows []wtRow, sortMode string) error {
	switch sortMode {
	case "branch":
		slices.SortStableFunc(rows, func(a, b wtRow) int {
			return cmp.Or(
				cmp.Compare(strings.ToLower(a.Branch), strings.ToLower(b.Branch)),
				cmp.Compare(a.Branch, b.Branch),
				cmp.Compare(a.ID, b.ID),
			)
		})
	case "age":
		slices.SortStableFunc(rows, func(a, b wtRow) int {
			return cmp.Or(cmp.Compare(b.CreatedAtMs, a.CreatedAtMs), cmp.Compare(a.ID, b.ID))
		})
	case "visited":
		slices.SortStableFunc(rows, func(a, b wtRow) int {
			return cmp.Or(cmp.Compare(b.VisitedAtMs, a.VisitedAtMs), cmp.Compare(a.ID, b.ID))
		})
	case "id":
		slices.SortStableFunc(rows, func(a, b wtRow) int { return cmp.Compare(a.ID, b.ID) })
	default:
		return cli_err.Usagef("unknown --sort %q (branch|age|visited|id)", sortMode)
	}
	return nil
}

func setWtDisplayPaths(rows []wtRow) error {
	for i := range rows {
		rel, err := filepath.Rel(rows[i].RepoPath, rows[i].Path)
		if err != nil {
			return fmt.Errorf("make worktree path %s relative to repo %s: %w", rows[i].Path, rows[i].RepoPath, err)
		}
		rows[i].DisplayPath = rel
	}
	return nil
}

// fillHeadTimestamps sets HeadTs on every row via one
// `for-each-ref refs/heads` per distinct repo (branch → committer
// date). Rows whose branch is absent (detached HEAD, odd refs) fall
// back to the per-row `git log -1` fork.
func fillHeadTimestamps(ctx context.Context, all []wtRow) {
	repos := map[string]map[string]int64{}
	for i := range all {
		r := &all[i]
		if r.RepoPath == "" {
			r.HeadTs = headCommitTs(r.Path)
			continue
		}
		tsByBranch, ok := repos[r.RepoPath]
		if !ok {
			tsByBranch = branchCommitTs(ctx, r.RepoPath)
			repos[r.RepoPath] = tsByBranch
		}
		if ts, ok := tsByBranch[r.Branch]; ok {
			r.HeadTs = ts
		} else {
			r.HeadTs = headCommitTs(r.Path)
		}
	}
}

// branchCommitTs maps branch name → HEAD commit unix timestamp for
// every local branch of the repo, in one fork.
func branchCommitTs(ctx context.Context, repoRoot string) map[string]int64 {
	out, err := git_cmd.Output(ctx, repoRoot,
		"for-each-ref", "--format=%(refname:short) %(committerdate:unix)", "refs/heads")
	if err != nil {
		return nil
	}
	m := map[string]int64{}
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		name, ts, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		n, err := strconv.ParseInt(ts, 10, 64)
		if err != nil {
			continue
		}
		m[name] = n
	}
	return m
}

// enrichRowStatus fills the dirty/unpushed columns of one row.
func enrichRowStatus(ctx context.Context, r *wtRow) {
	dirty, dErr := worktreeDirty(ctx, r.Path)
	unpushed, uErr := git_env.HasUnpushedCommits(ctx, r.Path)
	r.Dirty = dirty
	r.Unpushed = unpushed
	switch {
	case dErr != nil:
		r.StatusError = dErr.Error()
	case uErr != nil:
		r.StatusError = uErr.Error()
	default:
		r.StatusError = ""
	}
}

// showMainColumn reports whether a table gets a MAIN column: always in
// plain mode, so a script's columns do not shift, and for a person only
// when some row is the main checkout.
func showMainColumn(out *ui.Output, anyMain bool) bool {
	return anyMain || out.Mode() == ui.ModePlain
}

// mainCell is the MAIN cell of a row: a marker for the main checkout.
func mainCell(isMain bool) string {
	if !isMain {
		return ""
	}
	return ui.Cyan("*")
}

// renderWtList prints the `treeman worktree list` table.
func renderWtList(out *ui.Output, rows []wtRow, cols []wtListColumn) {
	headers := make([]string, len(cols))
	for i, c := range cols {
		headers[i] = c.header
	}
	tbl := ui.NewTable(headers...)
	pathCol := -1
	for _, r := range rows {
		cells := make([]string, len(cols))
		for i, c := range cols {
			cells[i] = c.cell(r)
			if c.name == colPath {
				pathCol = i
			}
		}
		tbl.Row(cells...)
	}
	if pathCol >= 0 {
		tbl.SetPathColumn(pathCol)
	}
	out.Table(tbl)
	for _, r := range rows {
		if r.StatusError != "" {
			out.Tip("STATUS '?' for %s: %s", r.Path, r.StatusError)
		}
	}
}

// headCommitTs returns the worktree's HEAD commit unix timestamp (0 on
// error). Forks `git -C path log -1 --format=%ct HEAD` — cheap enough
// per row for the dozen-or-so worktrees a typical repo carries.
func headCommitTs(path string) int64 {
	out, err := git_cmd.String(context.Background(), path, "log", "-1", "--format=%ct", "HEAD")
	if err != nil {
		return 0
	}
	var ts int64
	_, _ = fmt.Sscanf(out, "%d", &ts)
	return ts
}

// worktreeDirty reports whether the worktree differs from HEAD in any
// way, untracked files included (the destructive-op definition — the
// column feeds delete decisions and dirty markers). Returns false + error on
// unreadable git state (treated as not-dirty so a missing repo doesn't
// produce a misleading `*` marker).
func worktreeDirty(ctx context.Context, path string) (bool, error) {
	return git_env.HasWorkingTreeChanges(ctx, path)
}

func colorStatus(dirty, unpushed bool) string {
	switch {
	case dirty && unpushed:
		return ui.Red("dirty+unpushed")
	case dirty:
		return ui.Yellow("dirty")
	case unpushed:
		return ui.Yellow("unpushed")
	}
	return ui.Green("clean")
}

// lastLabel renders the relative age of a timestamp for the table
// columns and listings. Prefers the first non-zero unix timestamp in
// seconds (headTs) when given, else visitedTs in unix milliseconds;
// "—" when neither is known.
func lastLabel(headTs, visitedTs int64) string {
	ts := headTs
	if ts == 0 {
		ts = visitedTs / 1000
	}
	if ts == 0 {
		return "—"
	}
	d := time.Since(time.Unix(ts, 0))
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	case d < 7*24*time.Hour:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	default:
		return time.Unix(ts, 0).Format("2006-01-02")
	}
}

func wtSetup() *cli.Command {
	cmd := withResult[cli_out.Worktree](&cli.Command{
		Name:          "setup",
		Usage:         "Set up a worktree's steps and databases",
		ShellComplete: completeWorktrees,
		Flags: append([]cli.Flag{
			&cli.BoolFlag{
				Name:    "local",
				Aliases: []string{"l"},
				Usage:   "run setup + prepare in this process instead of dispatching to the daemon",
			},
			&cli.BoolFlag{Name: "force-setup", Usage: "ignore recorded setup-step hashes and run every setup step"},
		}, waitFlags()...),
		Action: func(ctx context.Context, c *cli.Command) error {
			wait, err := waitFrom(c)
			if err != nil {
				return err
			}
			selector := worktreeSelector(c)
			target, err := targetCheckout(ctx, selector)
			if err != nil {
				return err
			}
			forceSetup := c.Bool("force-setup")
			if c.Bool("local") {
				err = runLocalFinalizeFlow(ctx, target.RepoRoot, target.Path, forceSetup)
			} else {
				err = dispatchTask(ctx, finalizeTaskFor(target.RepoRoot, target.Path, forceSetup), wait, "worktree setup")
			}
			if err != nil {
				return err
			}
			obj, found, err := registeredWorktree(ctx, target.Path)
			if err != nil {
				return err
			}
			if !found {
				ui.OutputFrom(ctx).Notice("%s is registered by its queued setup (treeman worktree wait)", target.Path)
				return nil
			}
			return printWorktreeObject(ctx, obj)
		},
	})
	return withSeeAlso(withExamples(withArgs(cmd, worktreeArgSpec),
		`treeman worktree setup`,
		`treeman worktree setup PROJ-1234 --wait`,
		`treeman worktree setup --local`,
	), "treeman worktree create", "treeman worktree wait", "treeman db prepare")
}

// runLocalFinalizeFlow runs setup + prepare inline (used by `wt
// setup --local`). Loads its own resolved
// config + store handle since the parent has already exited by the time
// this runs. Routes through worktree.ResolveIdentity so `wt finalize . --local`
// at the repo root picks up the main-wt overlay/slug instead of producing
// a path-hash slug that would corrupt the main row.
func runLocalFinalizeFlow(ctx context.Context, repoRoot, wtPath string, forceSetup bool) error {
	cfg, err := resolve.LoadResolved(repoRoot)
	if err != nil {
		return err
	}
	st, err := openDefaultStore(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	repoID, err := st.EnsureRepo(ctx, repoRoot, filepath.Base(repoRoot))
	if err != nil {
		return fmt.Errorf("register repo %s: %w", repoRoot, err)
	}
	branch := detectBranchOfWorktree(wtPath)
	id, err := worktree.ResolveIdentity(ctx, st, &cfg, repoRoot, wtPath, branch, repoID)
	if err != nil {
		return err
	}
	runFinalize := worktree.RunLocalFinalize
	if forceSetup {
		runFinalize = worktree.ForceSetUpLocalFinalize
	}
	return runFinalize(
		ctx,
		&cfg,
		repoRoot,
		wtPath,
		id.Slug,
		id.IsMain,
		st,
		repoID,
		id.WtID,
		shell_env.Inherited(),
		false,
		cliSink{ui.OutputFrom(ctx)},
	)
}

// resolveRepo discovers the repo root of the working directory, which
// the global -C has already moved.
func resolveRepo() (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("resolve the current directory to find its repo: %w", err)
	}
	return DiscoverRepoRoot(cwd)
}

// registryWorktreeForBranch finds the live worktree on <branch> for
// <repoRoot>. Returns ("", false) when no row matches. Branch is an
// exact match on `worktrees.branch` — the column is populated by
// `wt create` / `wt register --branch`.
func registryWorktreeForBranch(ctx context.Context, repoRoot, branch string) (string, bool, error) {
	st, err := openSharedStore(ctx)
	if err != nil {
		return "", false, fmt.Errorf("open the treeman store to find the worktree of %s on %s: %w", repoRoot, branch, err)
	}
	row := st.DB.QueryRowContext(ctx, `
		SELECT w.path FROM worktrees w JOIN repos r ON r.id = w.repo_id
		WHERE r.path = ? COLLATE NOCASE AND w.deleted_at IS NULL AND w.branch = ?
		AND `+store.WorktreeNotTearingDown+`
		ORDER BY w.id DESC LIMIT 1`, repoRoot, branch)
	var p string
	switch err := row.Scan(&p); {
	case errors.Is(err, sql.ErrNoRows):
		return "", false, nil
	case err != nil:
		return "", false, fmt.Errorf("find the worktree of %s on %s: %w", repoRoot, branch, err)
	}
	return p, true, nil
}

// openSharedStore is the CLI-side handle: one shared store per
// process (see store.OpenShared) instead of every helper opening —
// and migration-probing — its own.
func openSharedStore(ctx context.Context) (*store.Store, error) {
	dbPath, err := store.DefaultDBPath()
	if err != nil {
		return nil, err
	}
	return store.OpenShared(ctx, dbPath)
}
