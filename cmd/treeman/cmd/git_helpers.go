package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"

	"github.com/urfave/cli/v3"

	"github.com/stubbedev/treeman/internal/fspath"
	"github.com/stubbedev/treeman/internal/gitcmd"
	"github.com/stubbedev/treeman/internal/gitenv"
	"github.com/stubbedev/treeman/internal/gitx"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/tui"
	"github.com/stubbedev/treeman/internal/ui"
	"github.com/stubbedev/treeman/internal/wt"
	"github.com/stubbedev/treeman/internal/wtreg"
)

// tagRe matches a semver-ish tag (`4.3.21`, `4.3.21-rc1`) → branch
// wizard routes it to `release/<tag>`.
var tagRe = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+([-+].*)?$`)

// allBranches returns local + remote-only branch names (origin/ prefix
// stripped, origin/HEAD dropped), unique and sorted. One git fork —
// this is on the interactive completion path (fires per <TAB>), so the
// two-fork local+remote split isn't worth it.
func allBranches(dir string) []string {
	out, err := gitcmd.Output(context.Background(), dir,
		"for-each-ref", "--format=%(refname:short)", "refs/heads", "refs/remotes/origin")
	if err != nil {
		return nil
	}
	set := map[string]struct{}{}
	var names []string
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		b := strings.TrimSpace(line)
		// `refs/remotes/origin/HEAD` short-forms to bare "origin" — the
		// default-branch symref, not a real branch. Drop it (and its
		// long form) before stripping the remote prefix.
		if b == "" || b == "origin" || b == "origin/HEAD" {
			continue
		}
		b = strings.TrimPrefix(b, "origin/")
		if _, dup := set[b]; dup {
			continue
		}
		set[b] = struct{}{}
		names = append(names, b)
	}
	sort.Strings(names)
	return names
}

// pickBranch shows a branch picker. Returns the selected branch, the
// typed text when nothing matched (caller decides what a new name
// means), or "" on cancel.
func pickBranch(dir, prompt string) (string, error) {
	branches := allBranches(dir)
	if len(branches) == 0 {
		return "", nil
	}
	res, err := tui.Select(branches, tui.Options{Prompt: prompt})
	if errors.Is(err, tui.ErrCanceled) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if res.Index < 0 {
		return res.Query, nil // typed something not in the list
	}
	return branches[res.Index], nil
}

// defaultBranch resolves the repo default branch (origin/HEAD, else
// master/main).
func defaultBranch(ctx context.Context, repoRoot string) string {
	return wt.DetectDefaultBranch(ctx, repoRoot)
}

// validRef reports whether `name` is a legal branch name.
func validRef(ctx context.Context, repoRoot, name string) bool {
	return gitcmd.RunOptional(ctx, repoRoot, "check-ref-format", "refs/heads/"+name) == nil
}

// switchRoute lands a chosen branch somewhere and prints the
// destination path on stdout. Two policies, one per switch command:
// checkoutRoute (`git switch`, the zsh gcb — may check out in place)
// and worktreeRoute (`worktree switch`, the zsh gwt — always a
// worktree).
type switchRoute func(ctx context.Context, repoRoot, branch string, opts spawnOpts) error

// spawnOpts are the create knobs shared by every path that may spawn a
// worktree for a branch.
type spawnOpts struct {
	from       string
	noFetch    bool
	foreground bool
}

// switchFlags is the flag set both switch commands share (runSwitch
// reads exactly these).
func switchFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{Name: "repo", Aliases: []string{"r"}},
		&cli.StringFlag{Name: "from", Usage: "base branch when creating"},
		&cli.BoolFlag{Name: "no-fetch", Usage: "skip the pre-checkout fetch"},
		&cli.BoolFlag{Name: "foreground", Aliases: []string{"wait"}, Usage: foregroundUsage},
	}
}

// checkoutRoute — the `git switch` policy (was gcb): branch live in a
// worktree → its path; main clean → checkout in main; main dirty →
// new worktree; else checkout in place.
func checkoutRoute(ctx context.Context, repoRoot, branch string, opts spawnOpts) error {
	return goCheckout(ctx, repoRoot, branch, true, opts)
}

// worktreeRoute — the `worktree switch` policy (was gwt): the branch
// ALWAYS lands in a worktree. Existing worktree → its path; otherwise
// create/attach one via the full wt-create flow (status + ports on
// stderr; stdout stays the bare path for the cd shim). Never checks
// out in the main repo — a local branch with no worktree gets a linked
// worktree, not a `git checkout` that moves main off its branch.
func worktreeRoute(ctx context.Context, repoRoot, branch string, opts spawnOpts) error {
	path, ok, err := liveWorktreeForBranch(ctx, repoRoot, branch)
	if err != nil {
		return err
	}
	if ok {
		landExisting(ctx, path)
		return nil
	}
	// Remote-only branch: seed the worktree from its remote tip, not
	// the repo default (create's pre-fetch resolves it to origin/<b>).
	if opts.from == "" && !wt.RefExistsLocal(ctx, repoRoot, branch) && wt.RefExistsRemote(ctx, repoRoot, branch) {
		opts.from = branch
	}
	return goSpawnWorktree(ctx, repoRoot, branch, opts)
}

// liveWorktreeForBranch finds the worktree holding `branch`, preferring
// the registry but falling back to `git worktree list` — a worktree
// added outside treeman still exists and must win over a create
// attempt (git would refuse anyway: "already used by worktree"). A
// registry row whose directory is gone (manual rm -rf) is ignored so
// switch never hands the shell a dead path; the create flow self-heals
// the stale row. The git fallback also skips paths mid-teardown —
// git still lists them until the final git-remove lands, and handing
// the shell a directory that's about to disappear is worse than a
// create that git refuses.
func liveWorktreeForBranch(ctx context.Context, repoRoot, branch string) (string, bool, error) {
	path, ok, err := registryWorktreeForBranch(ctx, repoRoot, branch)
	if err != nil {
		return "", false, err
	}
	if ok && dirPresent(path) {
		return path, true, nil
	}
	path, ok = gitWorktrees(ctx, repoRoot)[branch]
	if !ok || !dirPresent(path) {
		return "", false, nil
	}
	tearing, err := tearingDownPaths(ctx, repoRoot)
	if err != nil {
		return "", false, err
	}
	if tearing[filepath.Clean(path)] {
		return "", false, nil
	}
	return path, true, nil
}

// occupiedWorktrees merges the registry occupancy map with git's own
// worktree list (union; registry wins on conflicts) and drops entries
// whose directory no longer exists or whose teardown is in flight.
// This is the source for the switch menu + delete picker, so foreign
// worktrees show up, dead registry rows never surface a cd-able path,
// and a worktree mid-teardown never offers itself as a destination.
func occupiedWorktrees(ctx context.Context, repoRoot string) (map[string]string, error) {
	occ := gitWorktrees(ctx, repoRoot)
	if occ == nil {
		occ = map[string]string{}
	}
	registered, err := branchOccupancy(ctx, repoRoot)
	if err != nil {
		return nil, err
	}
	maps.Copy(occ, registered)
	tearing, err := tearingDownPaths(ctx, repoRoot)
	if err != nil {
		return nil, err
	}
	for branch, path := range occ {
		if _, err := os.Stat(path); err != nil || tearing[filepath.Clean(path)] {
			delete(occ, branch)
		}
	}
	return occ, nil
}

// tearingDownPaths returns the (cleaned) paths of worktrees whose
// teardown is in flight (store.WorktreeNotTearingDown inverted), for
// callers whose data comes from OUTSIDE the registry — git porcelain
// entries in occupiedWorktrees / liveWorktreeForBranch, where the SQL
// predicate can't be applied at query time.
func tearingDownPaths(ctx context.Context, repoRoot string) (map[string]bool, error) {
	st, err := openSharedStore(ctx)
	if err != nil {
		return nil, fmt.Errorf("open the treeman store to list the worktrees of %s being torn down: %w", repoRoot, err)
	}
	//nolint:gosec // WorktreeNotTearingDown is a compile-time constant fragment
	rows, err := st.DB.QueryContext(ctx, `
		SELECT w.path FROM worktrees w JOIN repos r ON r.id = w.repo_id
		WHERE r.path = ? COLLATE NOCASE AND w.deleted_at IS NULL
		AND NOT (`+store.WorktreeNotTearingDown+`)`, repoRoot)
	if err != nil {
		return nil, fmt.Errorf("list the worktrees of %s being torn down: %w", repoRoot, err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]bool{}
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, fmt.Errorf("scan a worktree of %s being torn down: %w", repoRoot, err)
		}
		out[filepath.Clean(p)] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the worktrees of %s being torn down: %w", repoRoot, err)
	}
	return out, nil
}

// gitWorktrees builds branch → path for the repo's LINKED worktrees
// (the main checkout and detached entries are skipped), fork-free:
// wtreg.GitWorktreePaths enumerates them from `.git/worktrees/<name>/
// gitdir`, and each entry's branch comes from a HEAD-file read. The
// git view catches worktrees created outside treeman that the
// registry doesn't know about.
func gitWorktrees(ctx context.Context, repoRoot string) map[string]string {
	paths, err := wtreg.GitWorktreePaths(ctx, repoRoot)
	if err != nil {
		return nil
	}
	worktrees := map[string]string{}
	for _, p := range paths {
		if branch := gitenv.DetectBranch(ctx, p); branch != "" {
			worktrees[branch] = p
		}
	}
	return worktrees
}

// isGitWorktreeDir reports whether `path` is one of the repo's linked
// worktrees per git's own admin state (`.git/worktrees/<name>/gitdir`),
// read fork-free via wtreg.GitWorktreePaths. A plain directory that
// merely happens to sit under .worktrees/ does not count.
//
// Comparison resolves symlinks: git records the RESOLVED worktree path
// in `gitdir`, while the candidate comes from user input / config that
// may carry a symlinked prefix (macOS TMPDIR's /var → /private/var) —
// a Clean-only comparison never matches there and the fallback would
// be dead on macOS.
func isGitWorktreeDir(ctx context.Context, repoRoot, path string) bool {
	paths, err := wtreg.GitWorktreePaths(ctx, repoRoot)
	if err != nil {
		return false
	}
	cand := fspath.Canonical(path)
	for _, p := range paths {
		if fspath.Canonical(p) == cand {
			return true
		}
	}
	return false
}

// switchAction is the `git switch` handler; `worktree switch` runs the
// same runSwitch UX with worktreeRoute.
func switchAction(ctx context.Context, c *cli.Command) error {
	return runSwitch(ctx, c, checkoutRoute)
}

func runSwitch(ctx context.Context, c *cli.Command, route switchRoute) error {
	repoRoot, err := resolveRepo(c.String("repo"))
	if err != nil {
		return err
	}
	branch := c.Args().First()
	opts := spawnOpts{from: c.String("from"), noFetch: c.Bool("no-fetch"), foreground: c.Bool("foreground")}
	if branch == "" {
		return switchInteractive(ctx, repoRoot, opts, route)
	}
	// zsh contract: an unknown BARE name goes through the branch wizard
	// (prefix convention + handleize) instead of silently creating a
	// branch literally named "typo". Names carrying a "/" are taken
	// as-is — the user already chose a prefix.
	if strings.Contains(branch, "/") {
		return route(ctx, repoRoot, branch, opts)
	}
	known, err := branchKnown(ctx, repoRoot, branch)
	if err != nil {
		return err
	}
	if !known {
		if !tui.Interactive() {
			return fmt.Errorf(
				"no branch %q — pass a prefixed name (feature/%s) to create it, or run interactively for the wizard",
				branch, branch)
		}
		return wizardThenRoute(ctx, repoRoot, branch, opts, route)
	}
	return route(ctx, repoRoot, branch, opts)
}

// branchKnown reports whether `branch` resolves to anything switchable:
// a local ref, a remote ref, or a live registered worktree.
func branchKnown(ctx context.Context, repoRoot, branch string) (bool, error) {
	if wt.RefExistsLocal(ctx, repoRoot, branch) || wt.RefExistsRemote(ctx, repoRoot, branch) {
		return true, nil
	}
	_, ok, err := registryWorktreeForBranch(ctx, repoRoot, branch)
	return ok, err
}

// switchInteractive drives the no-arg switch path. It shows live
// worktrees first (newest-commit-first, with * dirty / ! unpushed
// markers and their path), then the unoccupied branches; or type a new
// name / Ctrl+C to enter the branch wizard. The selection lands via
// `route`, which prints the destination path for the shell `cd` shim.
func switchInteractive(ctx context.Context, repoRoot string, opts spawnOpts, route switchRoute) error {
	menu, err := buildSwitchMenu(ctx, repoRoot)
	if err != nil {
		return err
	}
	targets := menu.targets
	if len(targets) == 0 {
		return wizardThenRoute(ctx, repoRoot, "", opts, route)
	}
	// Rows are decorated (markers, paths); the fuzzy filter matches the
	// raw branch names in parallel Values.
	res, err := selectWithMarkers(ctx, tui.Select, menu.worktrees, menu.branches,
		tui.Options{Prompt: "switch/create", CancelHint: "wizard", Values: targets})
	switch {
	case errors.Is(err, tui.ErrAborted):
		return nil // Esc — quit the whole command, no wizard
	case errors.Is(err, tui.ErrCanceled), err == nil && res.Index < 0:
		return wizardThenRoute(ctx, repoRoot, res.Query, opts, route)
	case err != nil:
		return err
	default:
		return route(ctx, repoRoot, targets[res.Index], opts)
	}
}

// switchMenu is the switch picker's content: `[worktree] <branch>
// <markers>  →  <path>` rows (newest-commit first) for live worktrees
// other than the current one, followed by `[branch]   <name>` rows for
// branches not occupying a worktree. targets holds the branch each row
// routes on, worktree rows first.
type switchMenu struct {
	worktrees []markerRow
	branches  []string
	targets   []string
}

func buildSwitchMenu(ctx context.Context, repoRoot string) (switchMenu, error) {
	occ, err := occupiedWorktrees(ctx, repoRoot)
	if err != nil {
		return switchMenu{}, err
	}
	cwdTop, err := currentWorktreeTop()
	if err != nil {
		return switchMenu{}, err
	}
	// The branch we're already on has nothing to switch to.
	curBranch, err := currentBranch(ctx, cmp.Or(cwdTop, repoRoot))
	if err != nil {
		return switchMenu{}, err
	}

	var branches []string
	for branch, path := range occ {
		if path == cwdTop || branch == curBranch {
			continue
		}
		branches = append(branches, branch)
	}
	ts := branchCommitTs(ctx, repoRoot)
	sort.Slice(branches, func(i, j int) bool {
		if ti, tj := ts[branches[i]], ts[branches[j]]; ti != tj {
			return ti > tj
		}
		return branches[i] < branches[j]
	})

	var menu switchMenu
	for _, b := range branches {
		menu.worktrees = append(menu.worktrees, worktreeMarkerRow(b, occ[b], ui.Dim(occ[b])))
		menu.targets = append(menu.targets, b)
	}
	for _, b := range allBranches(repoRoot) {
		if _, taken := occ[b]; taken || b == curBranch {
			continue
		}
		menu.branches = append(menu.branches, "[branch]   "+b)
		menu.targets = append(menu.targets, b)
	}
	return menu, nil
}

// markerRow is a picker row for a worktree whose dirty/unpushed
// markers are probed while the picker is already open.
type markerRow struct {
	path  string
	label func(markers string) string
}

// worktreeMarkerRow is the cyan `[worktree] <branch><markers>  →  <path>`
// row (cyan: switching to a live worktree is an instant cd).
func worktreeMarkerRow(branch, path, shownPath string) markerRow {
	return markerRow{path: path, label: func(markers string) string {
		return ui.Cyan("[worktree] "+branch+markers) + "  " + ui.SymArrow + "  " + shownPath
	}}
}

// markersPending stands in for a row's markers until its probe lands,
// so an unprobed worktree never reads as clean and pushed.
const markersPending = " …"

// selectWithMarkers opens sel over rows (items 0..len(rows)-1) followed
// by tail, rendering at once and streaming each row's worktreeMarkers in
// as its probe finishes. A probe costs a `git status`, which on a big
// repo is the whole wait, so probes run behind the open picker and are
// cancelled once it closes. They are capped at half the CPUs: an
// unbounded fan-out starves the picker's own first paint.
func selectWithMarkers(
	ctx context.Context,
	sel func([]string, tui.Options) (tui.Result, error),
	rows []markerRow,
	tail []string,
	opts tui.Options,
) (tui.Result, error) {
	items := make([]string, 0, len(rows)+len(tail))
	for _, r := range rows {
		items = append(items, r.label(markersPending))
	}
	items = append(items, tail...)

	probeCtx, cancel := context.WithCancel(ctx)
	updates := make(chan tui.ItemUpdate, len(rows))
	slots := make(chan struct{}, max(runtime.NumCPU()/2, 1))
	var wg sync.WaitGroup
	for i, r := range rows {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			updates <- tui.ItemUpdate{Index: i, Item: r.label(worktreeMarkers(probeCtx, r.path))}
		})
	}
	go func() {
		wg.Wait()
		close(updates)
	}()
	defer func() {
		cancel()
		wg.Wait()
	}()
	opts.Updates = updates
	return sel(items, opts)
}

// worktreeMarkers returns " *" (dirty) / " !" (unpushed commits) / " *!"
// suffix for a worktree, " ?" when either probe failed, or "" when
// clean and pushed.
func worktreeMarkers(ctx context.Context, path string) string {
	m := ""
	dirty, dirtyErr := gitenv.HasWorkingTreeChanges(ctx, path)
	up, upErr := gitenv.HasUnpushedCommits(ctx, path)
	switch {
	case dirtyErr != nil || upErr != nil:
		m = "?"
	case dirty && up:
		m = "*!"
	case dirty:
		m = "*"
	case up:
		m = "!"
	}
	if m != "" {
		return " " + m
	}
	return ""
}

// wizardThenRoute runs the branch wizard and, if it yields a name,
// lands it via `route` off the wizard's base. A cancelled wizard is a
// silent no-op.
func wizardThenRoute(ctx context.Context, repoRoot, initial string, opts spawnOpts, route switchRoute) error {
	name, base, err := branchWizard(ctx, repoRoot, initial)
	if err != nil || name == "" {
		return err
	}
	opts.from = base
	return route(ctx, repoRoot, name, opts)
}

// prefixChoices is the fixed branch-prefix menu.
var prefixChoices = []string{"feature", "bugfix", "hotfix"}

// branchWizard interactively builds a `<prefix>/<name>[-<suffix>]`
// branch (or `release/<tag>` for a semver input) plus its base branch,
// porting the zsh _branch_wizard. Ticket keys and free text are run
// through gitx.Handleize. Returns ("","",nil) on cancel.
func branchWizard(ctx context.Context, repoRoot, initial string) (name, base string, err error) {
	if initial == "" {
		initial, err = tui.Input(tui.InputOptions{Prompt: "branch name [Ticket: ABC-1234 | Tag: 4.3.21]"})
		if errors.Is(err, tui.ErrCanceled) {
			return "", "", nil
		}
		// Real failures (e.g. no TTY) must surface — checking the empty
		// string first used to swallow them into a silent no-op exit 0.
		if err != nil {
			return "", "", err
		}
		if initial == "" {
			return "", "", nil
		}
	}

	// Semver tag → release branch off the default branch.
	if tagRe.MatchString(initial) {
		return "release/" + initial, defaultBranch(ctx, repoRoot), nil
	}

	pres, err := tui.Select(prefixChoices, tui.Options{Prompt: "select prefix"})
	if errors.Is(err, tui.ErrCanceled) || pres.Index < 0 {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	prefix := prefixChoices[pres.Index]

	if prefix == "hotfix" {
		base, err = pickBranch(repoRoot, "select base branch for hotfix")
		if err != nil || base == "" {
			return "", "", err
		}
	} else {
		base = defaultBranch(ctx, repoRoot)
	}

	nm := gitx.Handleize(initial)
	suffix, serr := tui.Input(tui.InputOptions{Prompt: "suffix (optional, ctrl+c skips)"})
	switch {
	case errors.Is(serr, tui.ErrAborted):
		return "", "", nil // Esc — abort the whole wizard
	case serr != nil && !errors.Is(serr, tui.ErrCanceled):
		return "", "", serr
	}
	// Ctrl+C = no suffix; carry on.
	suffix = gitx.Handleize(suffix)

	final := prefix + "/" + nm
	if suffix != "" {
		final += "-" + suffix
	}
	if !validRef(ctx, repoRoot, final) {
		return "", "", fmt.Errorf("invalid branch name: %s", final)
	}
	return final, base, nil
}

func currentWorktreeTop() (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("resolve the current directory to find its worktree: %w", err)
	}
	top, _ := gitWorktreeRoot(cwd)
	return top, nil
}

// pickWorktrees shows a Tab-toggle multi-select picker over the repo's
// linked worktrees (excluding main) and returns the selected worktree
// paths, or nil on cancel / empty list. A plain Enter with nothing
// marked yields the highlighted row, so the single-pick flow is
// unchanged.
func pickWorktrees(ctx context.Context, repoRoot, prompt string) ([]string, error) {
	occ, err := occupiedWorktrees(ctx, repoRoot)
	if err != nil {
		return nil, err
	}
	cwdTop, err := currentWorktreeTop()
	if err != nil {
		return nil, err
	}
	var branches []string
	for branch, p := range occ {
		if p == repoRoot || p == cwdTop {
			continue // skip the main worktree and the one we're standing in
		}
		branches = append(branches, branch)
	}
	if len(branches) == 0 {
		ui.Info("No linked worktrees found.")
		return nil, nil
	}
	sort.Strings(branches)
	rows := make([]markerRow, len(branches))
	for i, branch := range branches {
		p := occ[branch]
		rows[i] = markerRow{path: p, label: func(markers string) string {
			return branch + markers + "  " + ui.SymArrow + "  " + p
		}}
	}
	res, err := selectWithMarkers(ctx, tui.MultiSelect, rows, nil, tui.Options{Prompt: prompt})
	if errors.Is(err, tui.ErrCanceled) || len(res.Indices) == 0 {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	picked := make([]string, 0, len(res.Indices))
	for _, i := range res.Indices {
		picked = append(picked, rows[i].path)
	}
	return picked, nil
}

// worktreeArgComplete emits the branch names of live linked worktrees
// for `<TAB>` completion.
func worktreeArgComplete(_ context.Context, c *cli.Command) {
	if c.NArg() > 0 {
		return
	}
	worktreeArgsComplete(context.Background(), c)
}

// worktreeArgsComplete is worktreeArgComplete for commands taking a
// variadic target list (`worktree delete`): it keeps completing past the
// first argument, minus the names already on the line.
func worktreeArgsComplete(_ context.Context, c *cli.Command) {
	repoRoot, err := resolveRepo(c.String("repo"))
	if err != nil {
		return
	}
	typed := make(map[string]bool, c.NArg())
	for _, a := range c.Args().Slice() {
		typed[a] = true
	}
	occ, err := branchOccupancy(context.Background(), repoRoot)
	if err != nil {
		warnCompletion(err)
		return
	}
	for branch, p := range occ {
		if p != repoRoot && !typed[branch] {
			_, _ = fmt.Fprintln(os.Stdout, branch)
		}
	}
}

// branchArgComplete emits branch names for `<TAB>` completion of a
// branch-position argument.
func branchArgComplete(_ context.Context, c *cli.Command) {
	if c.NArg() > 0 {
		return
	}
	dir, err := gitWorkdir(c)
	if err != nil {
		warnCompletion(err)
		return
	}
	for _, b := range allBranches(dir) {
		_, _ = fmt.Fprintln(os.Stdout, b)
	}
}

func warnCompletion(err error) {
	_, _ = fmt.Fprintf(os.Stderr, "treeman: completion: %v\n", err)
}

func dirPresent(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
