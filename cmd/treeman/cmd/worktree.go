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

	"github.com/stubbedev/treeman/internal/clierr"
	"github.com/stubbedev/treeman/internal/gitcmd"
	"github.com/stubbedev/treeman/internal/gitenv"
	"github.com/stubbedev/treeman/internal/prepare"
	"github.com/stubbedev/treeman/internal/resolve"
	"github.com/stubbedev/treeman/internal/shellenv"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/tui"
	"github.com/stubbedev/treeman/internal/ui"
	"github.com/stubbedev/treeman/internal/wt"
	"github.com/stubbedev/treeman/internal/wtreg"
	"github.com/stubbedev/treeman/pkg/cliout"
	"github.com/stubbedev/treeman/pkg/rpc"
)

// WorktreeCmd — `treeman worktree {create,delete,register,unregister,list,finalize}`.
func WorktreeCmd() *cli.Command {
	return &cli.Command{
		Name:    "worktree",
		Aliases: []string{"wt"},
		Usage:   "worktree lifecycle",
		Action:  worktreeRootAction,
		Commands: []*cli.Command{
			wtCreate(),
			wtDelete(),
			wtRegister(),
			wtUnregister(),
			wtList(),
			wtShow(),
			wtGet(),
			wtEnv(),
			wtLogs(),
			wtWait(),
			wtFinalize(),
			wtBack(),
			wtPrev(),
			wtGo(),
			wtSwitch(),
			wtPrune(),
			WtGcCmd(),
		},
	}
}

// worktreeRootAction runs when `treeman worktree` gets no subcommand.
// On a terminal that's the management picker over the repo's
// worktrees (Enter = resolve + print path for the cd shim, ctrl+d =
// delete, ctrl+s = show, ctrl+n = create wizard); without a TTY it
// degrades to the subcommand help exactly as before.
func worktreeRootAction(ctx context.Context, c *cli.Command) error {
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
		out.Info("No worktrees yet.")
		out.Hint("create one with: treeman worktree create <branch>")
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
		Prompt: "manage worktree (enter=open, ctrl+d delete, ctrl+s show, ctrl+n new)",
		Values: paths,
		Actions: []tui.Action{
			{Key: "ctrl+d", Name: "delete", Hint: "delete", NeedsSelection: true},
			{Key: "ctrl+s", Name: "show", Hint: "show", NeedsSelection: true},
			{Key: "ctrl+n", Name: "new", Hint: "new worktree"},
		},
	})
	switch {
	case errors.Is(err, tui.ErrAborted), errors.Is(err, tui.ErrCanceled):
		return nil
	case err != nil:
		return err
	}
	var path string
	if res.Index >= 0 {
		path = paths[res.Index]
	}
	switch res.Action {
	case "delete":
		if path == "" {
			return nil
		}
		// Same flow as `wt delete <path>`: the root command carries no
		// --force, so the confirmations still apply.
		target, err := targetCheckout(ctx, path)
		if err != nil {
			return err
		}
		return runDelete(ctx, deleteOptions{}, []wt.Checkout{target})
	case "show":
		if path == "" {
			return nil
		}
		return showWorktree(ctx, path)
	case "new":
		name, base, werr := branchWizard(ctx, repoRoot, res.Query)
		if werr != nil || name == "" {
			return werr
		}
		created, cerr := spawnWorktree(ctx, repoRoot, rpc.WorktreeCreateArgs{Branch: name, From: base}, waitSpec{})
		if cerr != nil {
			return cerr
		}
		return printWorktree(ctx, created)
	default:
		if path == "" {
			return nil
		}
		return landExisting(ctx, repoRoot, path)
	}
}

// wtPrune — `treeman worktree prune`. Runs `git worktree prune` to drop
// stale git admin entries, then reconciles the registry: any live row
// whose worktree directory no longer exists on disk gets a full
// teardown (DB drop + registry row removal). Cleans up after a manual
// `rm -rf` of a worktree.
func wtPrune() *cli.Command {
	return withResult[cliout.Prune](&cli.Command{
		Name:  "prune",
		Usage: "prune worktrees whose directory is gone (git worktree prune + registry reconcile)",
		Flags: waitFlags(),
		Action: func(ctx context.Context, c *cli.Command) error {
			wait, err := waitFrom(c)
			if err != nil {
				return err
			}
			out := ui.OutputFrom(ctx)
			repoRoot, err := resolveRepo()
			if err != nil {
				return err
			}
			if err := gitcmd.Run(ctx, repoRoot, "worktree", "prune"); err != nil {
				return err
			}
			result := cliout.Prune{Pruned: []string{}}
			failed := 0
			live, err := liveWorktreePaths(ctx, repoRoot)
			if err != nil {
				return err
			}
			for _, p := range live {
				if p == repoRoot {
					continue
				}
				if _, statErr := os.Stat(p); statErr == nil {
					continue // directory still present
				}
				if delErr := teardown(ctx, wt.DeleteRequest{
					RepoRoot: repoRoot, WtPath: p, Force: true, Env: shellenv.Inherited(),
				}, wait); delErr != nil {
					out.Warn("prune %s: %v", p, delErr)
					failed++
					continue
				}
				out.Success("pruned %s (directory gone)", p)
				result.Pruned = append(result.Pruned, p)
			}
			if failed > 0 {
				return fmt.Errorf("%d worktree(s) whose directory is gone could not be pruned", failed)
			}
			if len(result.Pruned) == 0 {
				out.Info("nothing to prune — all registered worktrees present on disk")
			}
			return out.Result(result, func(w io.Writer) { printLines(w, result.Pruned) })
		},
	})
}

func liveWorktreePaths(ctx context.Context, repoRoot string) ([]string, error) {
	st, err := openDefaultStore(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = st.Close() }()
	rows, err := st.DB.QueryContext(ctx, `
		SELECT w.path FROM worktrees w JOIN repos r ON r.id = w.repo_id
		WHERE r.path = ? COLLATE NOCASE AND w.deleted_at IS NULL`, repoRoot)
	if err != nil {
		return nil, fmt.Errorf("list the registered worktrees of %s: %w", repoRoot, err)
	}
	defer func() { _ = rows.Close() }()
	var paths []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, fmt.Errorf("scan a registered worktree of %s: %w", repoRoot, err)
		}
		paths = append(paths, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the registered worktrees of %s: %w", repoRoot, err)
	}
	return paths, nil
}

// wtSwitch — `treeman worktree switch [branch]` (the zsh `gwt`). Lands
// the branch in a worktree — its existing one, else a freshly created
// linked worktree — and NEVER checks out in the main checkout; that
// in-place policy belongs to `git switch` / `go --checkout` (gcb). Same
// UX as `git switch` (arg | picker | wizard, shared flag set), different
// landing policy (worktreeRoute). Prints the destination path on stdout
// for the shell shim: `cd "$(treeman worktree switch …)"`.
func wtSwitch() *cli.Command {
	return withResult[cliout.Destination](&cli.Command{
		Name:          "switch",
		Usage:         "switch to or create a branch's worktree — never checks out in the main repo (prints dest path for cd)",
		ArgsUsage:     "[branch]",
		Flags:         switchFlags(),
		ShellComplete: branchArgComplete,
		Action: func(ctx context.Context, c *cli.Command) error {
			return runSwitch(ctx, c, worktreeRoute)
		},
	})
}

// createWorktree runs a create task to completion and decodes its
// result — the one source of the created worktree's path, so no caller
// has to re-derive it from the branch name.
func createWorktree(ctx context.Context, task rpc.Task) (wt.CreateResult, error) {
	var res wt.CreateResult
	err := taskResult(ctx, task, &res)
	return res, err
}

func wtCreate() *cli.Command {
	return withResult[cliout.Worktree](&cli.Command{
		Name:      "create",
		Usage:     "create a worktree end-to-end",
		ArgsUsage: "<branch>",
		Description: `Creates a linked worktree, patches the env files, registers it
in SQLite, then hands the rest to the daemon: links, copies and ports.
The worktree stays dormant (no setup hooks, no databases) until it is
first used: ` + "`treeman worktree go`" + ` into it, ` + "`treeman prepare`" + `,
` + "`treeman db reset`" + ` or ` + "`treeman worktree finalize`" + ` sets it up.
--setup sets it up right away instead. Default is dispatch-and-return;
--wait subscribes to the run's events and blocks until finalize
completes (its live progress lines are plain text on stderr,
machine-parseable when piped).

Prints the new worktree's path (with --json, the worktree object); its
progress goes to stderr.

Examples:
  treeman worktree create PROJ-1234
  treeman worktree create feature/x --from origin/develop
  treeman worktree create feature/x --setup --wait   # block until its databases exist
  cd "$(treeman worktree create feat)"`,
		Flags: append([]cli.Flag{
			&cli.StringFlag{Name: "from", Usage: "base branch"},
			&cli.StringFlag{Name: "path", Usage: "explicit worktree path"},
			&cli.BoolFlag{
				Name:  "setup",
				Usage: "run setup now instead of on first use",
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
			if c.NArg() < 1 {
				return clierr.Usagef("%s is required", c.ArgsUsage)
			}
			branch := c.Args().First()
			repoRoot, err := resolveRepo()
			if err != nil {
				return err
			}
			createArgs := rpc.WorktreeCreateArgs{
				Branch:      branch,
				From:        c.String("from"),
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
}

// printWorktree prints the registered worktree at path as a command's
// result: its object with --json, else its path.
func printWorktree(ctx context.Context, path string) error {
	obj, found, err := registeredWorktree(ctx, path)
	if err != nil {
		return err
	}
	if !found {
		return clierr.Classify(clierr.KindNotFound, fmt.Errorf("the worktree at %s is not registered", path))
	}
	return printWorktreeObject(ctx, obj)
}

func printWorktreeObject(ctx context.Context, obj cliout.Worktree) error {
	return ui.OutputFrom(ctx).Result(obj, func(w io.Writer) { printLines(w, []string{obj.Path}) })
}

// registeredWorktree is the object of the registered worktree at path,
// and whether there is one.
func registeredWorktree(ctx context.Context, path string) (cliout.Worktree, bool, error) {
	st, err := openSharedStore(ctx)
	if err != nil {
		return cliout.Worktree{}, false, fmt.Errorf("open the treeman store to read the worktree at %s: %w", path, err)
	}
	row, err := st.LookupActiveWorktreeByPath(ctx, path)
	if err != nil {
		return cliout.Worktree{}, false, fmt.Errorf("look up the worktree at %s: %w", path, err)
	}
	if row.ID == 0 {
		return cliout.Worktree{}, false, nil
	}
	obj, err := wt.Object(ctx, st, row.ID)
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
		res, err := createWorktree(ctx, args.Task(repoRoot, shellenv.Inherited()))
		if err != nil {
			return "", err
		}
		printCreateResult(out, res)
		return res.WtPath, nil
	}
	args.Wait = true
	if err := dispatchTask(ctx, args.Task(repoRoot, shellenv.Inherited()), w, "worktree create"); err != nil {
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
		out.Success("%s: %s (treeman worktree finalize)", path, wt.DormantMessage)
		return path, nil
	}
	out.Success("ready: %s", path)
	return path, nil
}

// printCreateResult reports the structured worktree_create outcome on
// stderr. The daemon performed the work; this is the CLI's human echo
// of it.
func printCreateResult(out *ui.Output, res wt.CreateResult) {
	switch res.Status {
	case wt.CreatedNoop:
		out.Info("worktree already exists at %s — no-op", res.WtPath)
		return
	case wt.CreatedNoFinalize:
		out.Success("created worktree #%d slug=%s path=%s", res.WorktreeID, res.Slug, res.WtPath)
	case wt.CreatedReady:
		out.Success("created worktree #%d slug=%s path=%s", res.WorktreeID, res.Slug, res.WtPath)
		out.Success("setup + prepare complete")
	case wt.CreatedDormant:
		out.Success("created worktree #%d slug=%s path=%s", res.WorktreeID, res.Slug, res.WtPath)
		out.Success("%s (treeman worktree finalize)", wt.DormantMessage)
	default:
		out.Success("created worktree #%d slug=%s path=%s", res.WorktreeID, res.Slug, res.WtPath)
		out.Success("queued: finalize on daemon — `treeman worktree wait %s` blocks until it is done and fails if it fails", res.Slug)
	}
	if len(res.Ports) > 0 {
		out.Info("ports: %s", formatPortMap(res.Ports))
	}
}

func wtDelete() *cli.Command {
	return withResult[cliout.Deletion](&cli.Command{
		Name:      "delete",
		Usage:     "delete a worktree end-to-end",
		ArgsUsage: worktreesArgUsage,
		Description: `Runs teardown hooks + DB teardown + git worktree remove, then
removes the registry row. The teardown is dispatched to the daemon
over the RPC socket — the CLI returns immediately. --wait instead
blocks until the teardown is complete, its background engine cleanup
included (live spinner on a TTY). If the daemon can't be reached (even after
autostart), the teardown runs in-process instead (blocks until done).

A worktree that another process is still using (its working
directory, executable, or an open or mapped file is inside the
worktree) is refused, naming each process, even with --force: deleting
it would pull vendor/, node_modules/ and binaries out from under a
running deploy, server or editor. The invoking shell and treemand's
own processes don't count.

Several targets may be given, and the no-argument picker is a
Tab-toggle multi-select — both delete every named worktree in one
invocation.

Each target is resolved before anything is deleted; one that matches
no worktree fails the whole command. A target that fails, or whose
destroy confirmation is declined, is skipped: the others are still
deleted, the result lists the skipped ones with why, and the command
exits non-zero.

Examples:
  treeman worktree delete PROJ-1234
  treeman worktree delete PROJ-1234 --wait         # block until dropped
  treeman worktree delete PROJ-1234 PROJ-5678       # several at once
  treeman worktree delete '#12'                     # by registry id
  treeman worktree delete /path/to/wt --force      # remove stale registry entry`,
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
			&cli.BoolFlag{Name: "detached", Hidden: true},
		}, waitFlags()...),
		ShellComplete: completeWorktrees,
		Action: func(ctx context.Context, c *cli.Command) error {
			wait, err := waitFrom(c)
			if err != nil {
				return err
			}
			selectors := c.Args().Slice()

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
				ui.OutputFrom(ctx).Hint("selected %d worktree(s): %s", len(picked), strings.Join(names, ", "))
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
	}, variant[[]cliout.StorePlan]("dry-run"))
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
func runDelete(ctx context.Context, opts deleteOptions, targets []wt.Checkout) error {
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
func deleteWorktrees(ctx context.Context, opts deleteOptions, targets []wt.Checkout) (cliout.Deletion, error) {
	result := cliout.Deletion{Deleted: []string{}, Skipped: []cliout.SkippedTarget{}}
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
			result.Skipped = append(result.Skipped, cliout.SkippedTarget{Worktree: target.Path, Reason: err.Error()})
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
	dirty, err := gitenv.HasWorkingTreeChanges(ctx, wtPath)
	if err != nil {
		return nil, fmt.Errorf("check %s for uncommitted changes before deleting it: %w", wtPath, err)
	}
	unpushed, err := gitenv.HasUnpushedCommits(ctx, wtPath)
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
func resolveDeleteTargets(ctx context.Context, selectors []string) ([]wt.Checkout, error) {
	targets := make([]wt.Checkout, 0, len(selectors))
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
	proceed  []wt.Checkout
	declined []cliout.SkippedTarget
}

// confirmBatchDelete hoists the dirty/unpushed probes for a
// multi-target delete into one danger-styled confirmation. Every
// target with unregenerable state gets a line naming the worktree, its
// branch, and its reasons; a single ConfirmYes then covers all of
// them. Declining it skips only those targets, never the clean ones.
func confirmBatchDelete(ctx context.Context, targets []wt.Checkout) (batchDeletePlan, error) {
	type finding struct {
		path    string
		label   string
		reasons []string
	}
	risky := make([]bool, len(targets))
	var findings []finding
	for i, target := range targets {
		wtPath := target.Path
		reasons, err := deleteTargetRisks(ctx, wtPath)
		if err != nil {
			return batchDeletePlan{}, fmt.Errorf("delete target %s: %w", wtPath, err)
		}
		if len(reasons) == 0 {
			continue
		}
		risky[i] = true
		label := wtPath
		if branch, berr := gitcmd.String(ctx, wtPath, "rev-parse", "--abbrev-ref", "HEAD"); berr == nil && branch != "" {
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
func declinedTarget(path string, reasons []string) cliout.SkippedTarget {
	return cliout.SkippedTarget{Worktree: path, Reason: "destroy declined: " + strings.Join(reasons, ", ")}
}

// errDeleteDeclined reports the worktrees a delete left intact because
// their destroy confirmation was declined: a refusal --yes would have
// passed.
func errDeleteDeclined(paths []string) error {
	return clierr.Classify(clierr.KindConflict, fmt.Errorf("destroy confirmation declined, %d worktree(s) not deleted: %s",
		len(paths), strings.Join(paths, ", ")))
}

// deleteWorktreeTarget tears down one resolved worktree: the cwd
// refusal, the dirty/unpushed confirmation, then the delete itself.
// preConfirmed suppresses the per-target confirmation (the
// multi-target batch prompt already covered it). A declined
// confirmation returns the target as skipped. Confirmation lives in
// the CLI — wt.Delete itself is non-interactive.
func deleteWorktreeTarget(ctx context.Context, opts deleteOptions, target wt.Checkout, preConfirmed bool) (*cliout.SkippedTarget, error) {
	out := ui.OutputFrom(ctx)
	wtPath, repoRoot := target.Path, target.RepoRoot

	// Refuse to tear down the worktree the shell is standing in —
	// the daemon would rm -rf it under the user's feet and leave
	// the shell in a deleted directory. `worktree back --remove`
	// is the leave-and-drop flow. The main repo root is exempt
	// here: wt.Delete has its own dedicated main-worktree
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
	if branch, berr := gitcmd.String(ctx, wtPath, "rev-parse", "--abbrev-ref", "HEAD"); berr == nil && branch != "" {
		out.Info("deleting %s (branch %s) — DBs + git worktree will be dropped; follow: treeman worktree logs %s --follow",
			wtPath, branch, wtPath)
	} else {
		out.Info("deleting %s — DBs + git worktree will be dropped; follow: treeman worktree logs %s --follow",
			wtPath, wtPath)
	}

	req := wt.DeleteRequest{
		RepoRoot: repoRoot,
		WtPath:   wtPath,
		Force:    opts.force,
		Env:      shellenv.Inherited(),
		Detached: opts.detached,
	}
	return nil, teardown(ctx, req, opts.wait)
}

// teardown deletes the worktree req names: dispatched to the daemon, or
// with --wait blocking until its teardown ended.
func teardown(ctx context.Context, req wt.DeleteRequest, w waitSpec) error {
	if !w.block {
		_, err := wt.Delete(ctx, req, cliSink{ui.OutputFrom(ctx)})
		return err
	}
	return deleteAndWait(ctx, req, w)
}

// deleteAndWait implements `wt delete --wait` (#50): anchor the
// teardown's events BEFORE dispatch (the row may be marked deleted
// mid-teardown), dispatch it, then block within w's timeout until the
// teardown is complete, engine cleanup included — or return at once
// when the teardown ran in-process.
func deleteAndWait(ctx context.Context, req wt.DeleteRequest, w waitSpec) error {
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
		return clierr.Usagef("--%s needs a registered worktree to follow, and %s is not one", waitFlagName, req.WtPath)
	}
	anchor := store.Event{Ts: time.Now().UnixMilli()}

	res, err := wt.Delete(ctx, req, cliSink{out})
	if err != nil {
		return err
	}
	if res.Status == wt.DeleteInline {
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
		return clierr.Classify(clierr.KindConflict,
			errors.New("refusing to delete the worktree you're in — use `cd \"$(treeman worktree back --remove)\"`"))
	}
	return nil
}

// previewDeletes implements `wt delete --dry-run` (#60): per target the
// git state and the per-engine drop plan PreviewTeardown renders, with
// NO engine connections. Refusals that would stop the real delete (main
// worktree, cwd) still error — a preview that lies about being
// deletable is worse than none.
func previewDeletes(ctx context.Context, targets []wt.Checkout) error {
	plans := make([]cliout.StorePlan, 0, len(targets))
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

func previewDelete(ctx context.Context, repoRoot, wtPath string) (cliout.StorePlan, error) {
	if strings.EqualFold(filepath.Clean(wtPath), filepath.Clean(repoRoot)) {
		return cliout.StorePlan{}, fmt.Errorf(
			"refusing to delete %q: it is the repo's main worktree (primary checkout), not a linked worktree",
			wtPath,
		)
	}
	if err := refuseDeletingCurrentWorktree(wtPath); err != nil {
		return cliout.StorePlan{}, err
	}
	branch := gitenv.DetectBranch(ctx, wtPath)
	cfg, err := resolve.LoadResolvedForWorktree(repoRoot, wtPath)
	if err != nil {
		return cliout.StorePlan{}, err
	}
	sl, err := registrySlug(ctx, repoRoot, wtPath)
	if err != nil {
		return cliout.StorePlan{}, err
	}
	dbs, err := prepare.PreviewTeardown(&cfg, repoRoot, wtPath, sl, branch)
	if err != nil {
		return cliout.StorePlan{}, err
	}
	return storePlan(wtPath, branch, dbs), nil
}

// storePlan is the dry-run document of the entries a preview
// rendered.
func storePlan(wtPath, branch string, dbs []prepare.PlanEntry) cliout.StorePlan {
	plan := cliout.StorePlan{Worktree: wtPath, Branch: cliout.String(branch), Stores: make([]cliout.PlannedStore, len(dbs))}
	for i, d := range dbs {
		plan.Stores[i] = cliout.PlannedStore{Store: d.Store, Engine: d.Engine, Kind: d.Kind, Names: cliout.Strings(d.Names)}
	}
	return plan
}

// printStorePlan renders a dry-run plan as a heading naming the
// worktree and one line per database: engine, kind, then the namespace
// list (clones inlined).
func printStorePlan(w io.Writer, plan cliout.StorePlan, outcome string) {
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
	branch := gitenv.DetectBranch(ctx, wtPath)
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

func wtRegister() *cli.Command {
	return withResult[cliout.Worktree](&cli.Command{
		Name:      "register",
		Usage:     "register a worktree path (metadata only)",
		ArgsUsage: "[path]",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "branch", Aliases: []string{"b"}},
			&cli.StringFlag{
				Name:  "slug",
				Usage: "adopt this slug (and so the databases named after it), e.g. the old slug of a worktree registered anew after a move",
			},
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			path := "."
			if c.NArg() >= 1 {
				path = c.Args().First()
			}
			path, err := absPath(path)
			if err != nil {
				return err
			}
			repoRoot, err := resolveRepo()
			if err != nil {
				repoRoot, err = DiscoverRepoRoot(path)
				if err != nil {
					return err
				}
			}
			params := map[string]string{rpc.ParamBranch: c.String("branch")}
			if v := c.String("slug"); v != "" {
				sl, err := slug.Parse(v)
				if err != nil {
					return err
				}
				params[rpc.ParamSlug] = sl.Value
			}
			task := rpc.Task{
				Type: rpc.TaskWorktreeRegister, RepoPath: repoRoot, WorktreePath: path,
				Params: params,
			}
			var r wtreg.RegisterResult
			if err := taskResult(ctx, task, &r); err != nil {
				return err
			}
			if r.MovedFrom != "" {
				ui.OutputFrom(ctx).Success("moved the registration of %s to %s (slug and databases kept)", r.MovedFrom, path)
			}
			return printWorktree(ctx, path)
		},
	})
}

func wtUnregister() *cli.Command {
	return withResult[cliout.Unregistration](&cli.Command{
		Name:      "unregister",
		Usage:     "mark a worktree deleted in SQLite without touching git",
		ArgsUsage: "[path]",
		Action: func(ctx context.Context, c *cli.Command) error {
			path := "."
			if c.NArg() >= 1 {
				path = c.Args().First()
			}
			path, err := absPath(path)
			if err != nil {
				return err
			}
			task := rpc.Task{Type: rpc.TaskWorktreeUnregister, WorktreePath: path}
			var r cliout.Unregistration
			if err := taskResult(ctx, task, &r); err != nil {
				return err
			}
			out := ui.OutputFrom(ctx)
			out.Success("unregistered %s (git worktree untouched)", r.Path)
			return out.Result(r, func(w io.Writer) { printLines(w, []string{r.Path}) })
		},
	})
}

const (
	wtListDefaultColumns = colBranch + "," + colState + "," + colPorts + "," + colAge + "," + colPath

	colBranch  = "branch"
	colState   = "state"
	colPorts   = "ports"
	colAge     = "age"
	colPath    = "path"
	colSlug    = "slug"
	colID      = "id"
	colRepo    = "repo"
	colStatus  = "status"
	colSize    = "size"
	colHead    = "head"
	colVisited = "visited"
)

func wtList() *cli.Command {
	return withResult[[]cliout.Worktree](&cli.Command{
		Name:  "list",
		Usage: "list active worktrees",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:  "columns",
				Value: wtListDefaultColumns,
				Usage: "comma-separated columns in display order: " + strings.Join(wtListColumnNames(), ", "),
			},
			&cli.StringSliceFlag{Name: "state", Usage: "only worktrees in this lifecycle state; repeatable"},
			&cli.StringFlag{
				Name:  "sort",
				Value: "visited",
				Usage: "branch | age (newest first) | visited (most recent first) | id",
			},
			&cli.StringFlag{Name: repoFilterFlagName, Usage: "only the worktrees of the repo at this path"},
			&cli.BoolFlag{Name: "all", Usage: "list every registered repo (default: the cwd's repo when inside one, every repo otherwise)"},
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
				out.Info("no active worktrees")
				out.Hint("%s", "create one with: treeman worktree create <branch>")
			}
			var objs []cliout.Worktree
			if out.Mode() == ui.ModeJSON {
				ids := make([]int64, len(rows))
				for i, r := range rows {
					ids[i] = r.ID
				}
				objs, err = wt.Objects(ctx, st, ids)
				if err != nil {
					return err
				}
			}
			return out.Result(objs, func(io.Writer) { renderWtList(out, rows, cols) })
		},
	})
}

type wtListNeeds uint8

const (
	wtNeedState wtListNeeds = 1 << iota
	wtNeedPorts
	wtNeedHead
	wtNeedStatus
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
			return nil, clierr.Usagef("unknown --columns name %q (valid: %s)", name, strings.Join(valid, ", "))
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

type wtListScope struct {
	repoPath   string
	singleRepo bool
}

func resolveWtListScope(ctx context.Context, st *store.Store, repoFlag string, all bool) (wtListScope, error) {
	if repoFlag != "" && all {
		return wtListScope{}, clierr.Usagef("--%s and --all are mutually exclusive", repoFilterFlagName)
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
	root, err := gitenv.MainRoot(ctx, cwd)
	if errors.Is(err, gitenv.ErrNoMainRoot) {
		return wtListScope{}, nil
	}
	if err != nil {
		return wtListScope{}, err
	}
	return wtListScope{repoPath: root, singleRepo: true}, nil
}

// wtRow is one row of the `treeman worktree list` table.
type wtRow struct {
	ID          int64
	Slug        string
	Branch      string
	Path        string
	DisplayPath string
	RepoPath    string
	IsMain      bool
	CreatedAtMs int64
	SetupAtMs   int64
	VisitedAtMs int64
	State       string
	StateLabel  string
	Ports       map[string]uint16
	HeadTs      int64
	StatusError string
	Dirty       bool
	Unpushed    bool
	SizeBytes   int64
}

type wtListProbes struct {
	status func(context.Context, *wtRow)
	size   func(context.Context, string) int64
	head   func(context.Context, []wtRow)
}

func defaultWtListProbes() wtListProbes {
	return wtListProbes{
		status: enrichRowStatus,
		size:   treeBytes,
		head:   fillHeadTimestamps,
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
		rows[i].StateLabel = wt.StateLabel(last)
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
		return clierr.Usagef("unknown --sort %q (branch|age|visited|id)", sortMode)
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
	out, err := gitcmd.Output(ctx, repoRoot,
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
	unpushed, uErr := gitenv.HasUnpushedCommits(ctx, r.Path)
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
			out.Hint("STATUS '?' for %s: %s", r.Path, r.StatusError)
		}
	}
}

// headCommitTs returns the worktree's HEAD commit unix timestamp (0 on
// error). Forks `git -C path log -1 --format=%ct HEAD` — cheap enough
// per row for the dozen-or-so worktrees a typical repo carries.
func headCommitTs(path string) int64 {
	out, err := gitcmd.String(context.Background(), path, "log", "-1", "--format=%ct", "HEAD")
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
	return gitenv.HasWorkingTreeChanges(ctx, path)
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

func wtFinalize() *cli.Command {
	return withResult[cliout.Worktree](&cli.Command{
		Name:          "finalize",
		Usage:         "set a worktree up now: setup hooks + prepare, also for a dormant one (default via daemon; --local runs inline)",
		ArgsUsage:     worktreeArgUsage,
		ShellComplete: completeWorktrees,
		Flags: append([]cli.Flag{
			&cli.BoolFlag{Name: "local", Usage: "run setup + prepare in this process instead of dispatching to the daemon"},
		}, waitFlags()...),
		Action: func(ctx context.Context, c *cli.Command) error {
			wait, err := waitFrom(c)
			if err != nil {
				return err
			}
			selector, err := worktreeArg(c, 0)
			if err != nil {
				return err
			}
			target, err := targetCheckout(ctx, selector)
			if err != nil {
				return err
			}
			if c.Bool("local") {
				err = runLocalFinalizeFlow(ctx, target.RepoRoot, target.Path)
			} else {
				err = dispatchTask(ctx, finalizeTask(target.RepoRoot, target.Path), wait, "finalize")
			}
			if err != nil {
				return err
			}
			obj, found, err := registeredWorktree(ctx, target.Path)
			if err != nil {
				return err
			}
			if !found {
				ui.OutputFrom(ctx).Info("%s is registered by its queued setup (treeman worktree wait)", target.Path)
				return nil
			}
			return printWorktreeObject(ctx, obj)
		},
	})
}

// runLocalFinalizeFlow runs setup + prepare inline (used by `wt
// finalize --local`). Loads its own resolved
// config + store handle since the parent has already exited by the time
// this runs. Routes through wt.ResolveIdentity so `wt finalize . --local`
// at the repo root picks up the main-wt overlay/slug instead of producing
// a path-hash slug that would corrupt the main row.
func runLocalFinalizeFlow(ctx context.Context, repoRoot, wtPath string) error {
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
	id, err := wt.ResolveIdentity(ctx, st, &cfg, repoRoot, wtPath, branch, repoID)
	if err != nil {
		return err
	}
	return wt.RunLocalFinalize(
		ctx,
		&cfg,
		repoRoot,
		wtPath,
		id.Slug,
		id.IsMain,
		st,
		repoID,
		id.WtID,
		shellenv.Inherited(),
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

// wtBack — `treeman worktree back`. Prints the main repo root for the
// current cwd. With `--remove`, also deletes the current linked
// worktree if it is clean (`git status --porcelain` empty) and has
// no commits ahead of upstream.
//
// Used by the zsh shim: `cd "$(treeman worktree back)"`. The remove path
// shells out to `treeman worktree delete` so the standard teardown +
// daemon RPC flow runs.
func wtBack() *cli.Command {
	return withResult[cliout.Destination](&cli.Command{
		Name:  "back",
		Usage: "print main repo path (with --remove, drop current worktree if clean)",
		Flags: []cli.Flag{
			&cli.BoolFlag{Name: "remove", Usage: "delete current worktree if clean, fully pushed and not in use by another process"},
			&cli.BoolFlag{Name: "force", Usage: "with --remove: pass --force to delete"},
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			cwd, err := os.Getwd()
			if err != nil {
				return err
			}
			repoRoot, err := DiscoverRepoRoot(cwd)
			if err != nil {
				return err
			}
			// The main repo path is printed FIRST so the caller can
			// `cd "$(…)"` whatever the removal below does; it reports
			// on stderr only.
			if err := printDestination(ctx, repoRoot); err != nil {
				return err
			}
			if !c.Bool("remove") {
				return nil
			}
			leaveWorktree(ctx, cwd, repoRoot, c.Bool("force"))
			return nil
		},
	})
}

// leaveWorktree is `worktree back --remove` after the main repo path
// was printed: it deletes the linked worktree containing cwd when it
// is clean, fully pushed and not in use, and otherwise says on stderr
// why it was kept. It never fails the command: the caller has already
// changed directory.
func leaveWorktree(ctx context.Context, cwd, repoRoot string, force bool) {
	out := ui.OutputFrom(ctx)
	if !gitenv.IsLinkedWorktree(cwd) {
		out.Info("not in a linked worktree; --remove ignored")
		return
	}
	// Resolve the worktree root (cwd may be a subdirectory).
	wtRoot, err := gitenv.WorktreeTop(ctx, cwd)
	if err != nil {
		out.Warn("find the worktree containing %s: %v; --remove aborted", cwd, err)
		return
	}
	// The dirty/unpushed gate is NOT bypassable — `--remove` must
	// never destroy work (the zsh `gwtc` contract; the claude wrapper
	// runs this automatically on exit). `--force` only forwards to the
	// git-level removal, where it exists to get past gitignored build
	// artifacts (vendor/, node_modules/), not past uncommitted changes.
	// Explicitly nuking a dirty worktree is `treeman worktree delete
	// --force`'s job. Untracked files count: removing the worktree
	// destroys them too.
	reasons, err := unregenerableState(ctx, wtRoot)
	if err != nil {
		out.Warn("%v; --remove aborted", err)
		return
	}
	if len(reasons) > 0 {
		out.Info("keeping worktree (%s)", strings.Join(reasons, ", "))
		return
	}
	// Leave the worktree BEFORE deleting it: delete refuses to tear
	// down the worktree the process is standing in (its cwd-guard), and
	// here removing the current worktree is the whole point — the
	// shell cd's to the path just printed. Mirrors the old zsh gwtd,
	// which cd'd to the root first.
	if err := os.Chdir(repoRoot); err != nil {
		out.Warn("chdir %s failed: %v; skipping --remove", repoRoot, err)
		return
	}
	target, err := targetCheckout(ctx, wtRoot)
	if err != nil {
		out.Warn("delete %s: %v", wtRoot, err)
		return
	}
	_, err = deleteWorktrees(ctx, deleteOptions{force: force}, []wt.Checkout{target})
	if inUse := (*wt.InUseError)(nil); errors.As(err, &inUse) {
		out.Info("keeping worktree (%v)", inUse)
		return
	}
	if err != nil {
		out.Error("delete %s: %v", wtRoot, err)
	}
}

// wtPrev — `treeman worktree prev`. Prints the path of the previously-
// visited worktree for the current repo (most recent
// last_visited_at, excluding cwd). The timestamp lives in SQLite so
// toggling works across shells.
func wtPrev() *cli.Command {
	return withResult[cliout.Destination](&cli.Command{
		Name:  "prev",
		Usage: "print previously-visited worktree (registry-tracked; cross-shell)",
		Action: func(ctx context.Context, c *cli.Command) error {
			st, err := openSharedStore(ctx)
			if err != nil {
				return err
			}
			row, err := targetWorktree(ctx, st, wt.SelectorPrevious)
			if err != nil {
				return err
			}
			return landWorktree(ctx, st, row)
		},
	})
}

// wtGo — `treeman worktree go <name-or-branch>`. The navigation verb
// (absorbs the former `wt resolve`); `worktree switch` is the separate
// always-a-worktree landing policy.
//
// Default (pure resolve, no git side effects): fuzzy-match an existing
// worktree (slug/branch/basename), then exact-branch registry lookup,
// then a filesystem fallback. Prints the resolved path; exits nonzero
// on miss. With `--create`, spawns the worktree when nothing matches.
//
// With `--checkout`: branch checkout auto-routing (exposes the policy
// zsh's `_checkout_branch_or_worktree` implements with N git forks):
//  1. Branch already live in another worktree → print that path.
//  2. cwd is in a linked worktree AND main repo is clean → run
//     git checkout (or -b) in main, print main.
//  3. cwd is in a linked worktree AND main is dirty → delegate to
//     `wt create` so the new branch lands in a fresh worktree.
//  4. Else (main or standalone clone) → git checkout in cwd's repo
//     root, print that path.
//
// Always prints exactly one line on stdout (the destination
// directory). Status / warnings go to stderr. Touches
// last_visited_at on every successful resolution so `wt prev` works.
func wtGo() *cli.Command {
	return withResult[cliout.Destination](&cli.Command{
		Name:      "go",
		Usage:     "resolve/create/checkout a worktree by name or branch (use as cd \"$(treeman worktree go …)\")",
		ArgsUsage: "<name-or-branch>",
		Description: `The navigation primitive: pure path resolution by default, --create to
spawn the worktree, --checkout for full branch routing (the ` + "`git switch`" + ` policy,
which may check out in the main repo). To always land in a worktree, use
` + "`worktree switch`" + `.`,
		ShellComplete: completeWorktrees,
		Flags: append([]cli.Flag{
			&cli.BoolFlag{Name: "create", Usage: "create the worktree if nothing matches"},
			&cli.BoolFlag{
				Name:  "checkout",
				Usage: "git checkout the branch (auto-routes main vs new worktree) instead of pure path resolution",
			},
			&cli.StringFlag{Name: "from", Usage: "base branch (with --create/--checkout)"},
			&cli.BoolFlag{Name: "no-fetch", Usage: "skip the pre-checkout `git fetch origin <base>`"},
		}, waitFlags()...),
		Action: func(ctx context.Context, c *cli.Command) error {
			wait, err := waitFrom(c)
			if err != nil {
				return err
			}
			if c.NArg() < 1 {
				return clierr.Usagef("%s is required", c.ArgsUsage)
			}
			target := c.Args().First()
			repoRoot, err := resolveRepo()
			if err != nil {
				return err
			}
			opts := spawnOpts{from: c.String("from"), noFetch: c.Bool("no-fetch"), wait: wait}

			if c.Bool("checkout") {
				return goCheckout(ctx, repoRoot, target, c.Bool("create"), opts)
			}

			// Pure resolve: a worktree selector, as every worktree
			// command takes it.
			st, err := openSharedStore(ctx)
			if err != nil {
				return err
			}
			row, err := targetWorktree(ctx, st, target)
			if err == nil {
				return landWorktree(ctx, st, row)
			}
			if kind, ok := clierr.KindOf(err); !ok || kind != clierr.KindNotFound {
				return err
			}

			cfg, err := resolve.LoadResolved(repoRoot)
			if err != nil {
				return err
			}
			// Filesystem fallback — but only for directories git itself
			// knows as linked worktrees. A leftover non-git dir under
			// .worktrees/ (e.g. node_modules/.cache from a torn-down
			// worktree) must NOT resolve: git commands there would run
			// against the main checkout. Registered worktrees already
			// matched above; teardown-guarding is likewise covered there
			// (only registered rows tear down).
			fsCandidate := filepath.Join(wt.WorktreesRoot(cfg, repoRoot), target)
			if isGitWorktreeDir(ctx, repoRoot, fsCandidate) {
				return printDestination(ctx, fsCandidate)
			}

			if !c.Bool("create") {
				return fmt.Errorf(
					"no worktree matches %q (try `treeman worktree go %s --create`, or --checkout to switch branches)",
					target,
					target,
				)
			}

			// --create → spawn the worktree, then print its path.
			return goSpawnWorktree(ctx, repoRoot, target, opts)
		},
	})
}

// goCheckout runs the branch-checkout auto-routing for `wt go --checkout`.
// Prints exactly one line (the destination directory) on stdout; status
// goes to stderr.
func goCheckout(ctx context.Context, repoRoot, branch string, create bool, opts spawnOpts) error {
	// (1) Already live in some worktree (other than cwd)? Registry
	// first, then git's own view (worktrees added outside treeman).
	path, ok, err := liveWorktreeForBranch(ctx, repoRoot, branch)
	if err != nil {
		return err
	}
	cwdTop, err := currentWorktreeTop()
	if err != nil {
		return err
	}
	if ok && path != cwdTop {
		return landExisting(ctx, repoRoot, path)
	}

	mode, base := resolveGoMode(ctx, repoRoot, branch, opts.from, create, opts.noFetch)

	inLinked := cwdTop != "" && gitenv.IsLinkedWorktree(cwdTop)

	runCheckoutIn := func(dir string) error {
		args := []string{"checkout"}
		// Same tracking rule as worktree create: a branch forked off
		// another base records it in git config instead of adopting
		// `origin/<base>` as its upstream (see gitcmd.RecordBranchBase).
		forked := mode == "create" && base != "" && strings.TrimPrefix(base, "origin/") != branch
		if mode == "create" {
			if forked {
				args = append(args, "--no-track")
			}
			args = append(args, "-b", branch)
			if base != "" {
				args = append(args, base)
			}
		} else {
			args = append(args, branch)
		}
		// git's stdout goes to stderr — stdout carries only the
		// worktree path (consumed by `cd $(treeman worktree go …)`).
		if err := gitcmd.RunPiped(ctx, dir, os.Stderr, os.Stderr, args...); err != nil {
			return err
		}
		if forked {
			gitcmd.RecordBranchBase(ctx, dir, branch, base)
		}
		return nil
	}

	// (4) Not in a linked worktree → checkout in cwd's repo root.
	if !inLinked {
		if err := runCheckoutIn(repoRoot); err != nil {
			return err
		}
		touchVisitedByPath(ctx, repoRoot)
		return printDestination(ctx, repoRoot)
	}

	// (2) main clean → checkout there.
	mainClean, _ := gitenv.IsWorktreeClean(ctx, repoRoot)
	if mainClean {
		if err := runCheckoutIn(repoRoot); err != nil {
			return err
		}
		touchVisitedByPath(ctx, repoRoot)
		return printDestination(ctx, repoRoot)
	}

	// (3) main dirty → spawn a fresh worktree.
	return goSpawnWorktree(ctx, repoRoot, branch, opts)
}

// resolveGoMode decides whether `wt go` checks out an existing branch or
// creates a new one, and resolves the base ref. A create that already
// exists locally degrades to checkout. When creating off a base, an
// optional pre-fetch keeps the base from seeding off a stale local ref.
func resolveGoMode(ctx context.Context, repoRoot, branch, from string, create, noFetch bool) (mode, base string) {
	mode = "checkout"
	base = from
	if create {
		mode = "create"
		if wt.RefExistsLocal(ctx, repoRoot, branch) {
			mode = "checkout"
			base = ""
		}
	}

	// Optional pre-fetch so a stale local base doesn't seed the new
	// branch off yesterday's commit. Same heuristic as zsh's
	// _resolve_base.
	if mode == "create" && base != "" && !noFetch {
		_ = gitcmd.RunPiped(ctx, repoRoot, nil, nil, "fetch", "origin", base, "--quiet")
		if wt.RefExistsRemote(ctx, repoRoot, base) {
			base = "origin/" + base
		}
	}
	return mode, base
}

// goSpawnWorktree creates a fresh worktree for <branch> and prints its
// resolved path on stdout (create status/ports stream to stderr). A
// create with --wait whose setup fails prints no path and fails, so a
// cd shim never lands in a half-provisioned worktree.
func goSpawnWorktree(ctx context.Context, repoRoot, branch string, opts spawnOpts) error {
	path, err := spawnWorktree(ctx, repoRoot,
		rpc.WorktreeCreateArgs{Branch: branch, From: opts.from, NoFetch: opts.noFetch, Setup: true}, opts.wait)
	if err != nil {
		return err
	}
	touchVisitedByPath(ctx, path)
	return printDestination(ctx, path)
}

// printDestination prints where a navigation command lands, the only
// thing on its stdout: `cd "$(treeman worktree go …)"`.
func printDestination(ctx context.Context, path string) error {
	return ui.OutputFrom(ctx).Result(cliout.Destination{Path: path}, func(w io.Writer) { printLines(w, []string{path}) })
}

// landWorktree is landExisting for a resolved registry row.
func landWorktree(ctx context.Context, st *store.Store, row store.WorktreeRow) error {
	repoRoot, err := st.RepoPath(ctx, row.RepoID)
	if err != nil {
		return fmt.Errorf("resolve the repo of worktree #%d: %w", row.ID, err)
	}
	return landExisting(ctx, repoRoot, row.Path)
}

// landExisting prints an existing worktree's path for the cd shim. A
// person is about to work there, so a dormant worktree's setup starts in
// the background; and it warns on stderr when the worktree's last setup
// failed, so switching into it doesn't hide the failure (#129).
func landExisting(ctx context.Context, repoRoot, path string) error {
	out := ui.OutputFrom(ctx)
	touchVisitedByPath(ctx, path)
	land, err := readLanding(ctx, repoRoot, path)
	if err != nil {
		out.Warn("could not check the setup of %s: %v", path, err)
	}
	if land.failed {
		out.Warn("last setup of %s failed: %s", path, land.message)
		out.Hint("fix the cause, then run `treeman worktree finalize` in it")
	}
	if land.needsSetup {
		setUpInBackground(ctx, repoRoot, path)
	}
	return printDestination(ctx, path)
}

// landing is what arriving in a worktree has to act on: whether its
// last setup failed (with that failure's message) and whether its setup
// still has to start.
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

// setupDueOnLanding reports whether arriving in a worktree starts its
// setup: it was never set up, and it is either dormant or in a run that
// may only do checkout-level work. A queued run is already a setup (an
// explicit finalize, or one waiting for a lifecycle slot), and a failed
// one waits for `treeman worktree finalize` once its cause is fixed.
func setupDueOnLanding(setUp bool, state string) bool {
	if setUp {
		return false
	}
	return state == store.StateDormant || state == store.StatePreparing
}

// setUpInBackground queues the setup of the worktree at path on the
// daemon. It never runs the setup inline and never fails the landing:
// the cd must still happen.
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
