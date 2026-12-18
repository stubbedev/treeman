package cmd

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/urfave/cli/v3"

	"github.com/stubbedev/treeman/internal/fs_path"
	"github.com/stubbedev/treeman/internal/git_cmd"
	"github.com/stubbedev/treeman/internal/git_env"
	"github.com/stubbedev/treeman/internal/git_workflow"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/tui"
	"github.com/stubbedev/treeman/internal/ui"
	"github.com/stubbedev/treeman/internal/worktree"
	"github.com/stubbedev/treeman/internal/worktree_registry"
)

// tagRe matches a semver-ish tag (`4.3.21`, `4.3.21-rc1`) → branch
// wizard routes it to `release/<tag>`.
var tagRe = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+([-+].*)?$`)

type branchRef struct {
	name         string
	worktreePath string
}

// listBranches returns local + remote-only branches (origin/HEAD
// dropped), unique and sorted. One git fork: this is on the interactive
// completion path (fires per <TAB>), so the two-fork local+remote split
// isn't worth it. for-each-ref lists refs/heads before refs/remotes, so
// a branch with a local ref keeps that ref's worktree.
func listBranches(dir string) []branchRef {
	out, err := git_cmd.Output(context.Background(), dir,
		"for-each-ref", "--format=%(refname:short)\t%(worktreepath)", "refs/heads", "refs/remotes/origin")
	if err != nil {
		return nil
	}
	seen := map[string]struct{}{}
	var refs []branchRef
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		name, worktreePath, _ := strings.Cut(line, "\t")
		// `refs/remotes/origin/HEAD` short-forms to bare "origin" — the
		// default-branch symref, not a real branch. Drop it (and its
		// long form) before stripping the remote prefix.
		if name == "" || name == "origin" || name == "origin/HEAD" {
			continue
		}
		name = strings.TrimPrefix(name, "origin/")
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		refs = append(refs, branchRef{name: name, worktreePath: worktreePath})
	}
	slices.SortFunc(refs, func(a, b branchRef) int { return cmp.Compare(a.name, b.name) })
	return refs
}

func allBranches(dir string) []string {
	refs := listBranches(dir)
	names := make([]string, 0, len(refs))
	for _, ref := range refs {
		names = append(names, ref.name)
	}
	return names
}

// switchableBranches returns the branches no worktree has checked out:
// the ones `git switch` can move a worktree onto.
func switchableBranches(dir string) []string {
	var names []string
	for _, ref := range listBranches(dir) {
		if ref.worktreePath == "" {
			names = append(names, ref.name)
		}
	}
	return names
}

// pickBranch shows a picker over branches. Returns the selected branch,
// or "" when there is none to pick or the user quit.
func pickBranch(branches []string, opts tui.Options) (string, error) {
	if len(branches) == 0 {
		return "", nil
	}
	res, err := tui.Select(branches, opts)
	if err != nil || res.Outcome != tui.OutcomeAccept {
		return "", err
	}
	return branches[res.Index], nil
}

// defaultBranch resolves the repo default branch (origin/HEAD, else
// master/main).
func defaultBranch(ctx context.Context, repoRoot string) string {
	return worktree.DetectDefaultBranch(ctx, repoRoot)
}

// validRef reports whether `name` is a legal branch name.
func validRef(ctx context.Context, repoRoot, name string) bool {
	return git_cmd.RunOptional(ctx, repoRoot, "check-ref-format", "refs/heads/"+name) == nil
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
// worktree_registry.GitWorktreePaths enumerates them from `.git/worktrees/<name>/
// gitdir`, and each entry's branch comes from a HEAD-file read. The
// git view catches worktrees created outside treeman that the
// registry doesn't know about.
func gitWorktrees(ctx context.Context, repoRoot string) map[string]string {
	paths, err := worktree_registry.GitWorktreePaths(ctx, repoRoot)
	if err != nil {
		return nil
	}
	worktrees := map[string]string{}
	for _, p := range paths {
		if branch := git_env.DetectBranch(ctx, p); branch != "" {
			worktrees[branch] = p
		}
	}
	return worktrees
}

// isGitWorktreeDir reports whether `path` is one of the repo's linked
// worktrees per git's own admin state (`.git/worktrees/<name>/gitdir`),
// read fork-free via worktree_registry.GitWorktreePaths. A plain directory that
// merely happens to sit under .worktrees/ does not count.
//
// Comparison resolves symlinks: git records the RESOLVED worktree path
// in `gitdir`, while the candidate comes from user input / config that
// may carry a symlinked prefix (macOS TMPDIR's /var → /private/var) —
// a Clean-only comparison never matches there and the fallback would
// be dead on macOS.
func isGitWorktreeDir(ctx context.Context, repoRoot, path string) bool {
	paths, err := worktree_registry.GitWorktreePaths(ctx, repoRoot)
	if err != nil {
		return false
	}
	cand := fs_path.Canonical(path)
	for _, p := range paths {
		if fs_path.Canonical(p) == cand {
			return true
		}
	}
	return false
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

func (m switchMenu) only(keep []string) switchMenu {
	var out switchMenu
	for i, target := range m.targets {
		if !slices.Contains(keep, target) {
			continue
		}
		if i < len(m.worktrees) {
			out.worktrees = append(out.worktrees, m.worktrees[i])
		} else {
			out.branches = append(out.branches, m.branches[i-len(m.worktrees)])
		}
		out.targets = append(out.targets, target)
	}
	return out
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
	dirty, dirtyErr := git_env.HasWorkingTreeChanges(ctx, path)
	up, upErr := git_env.HasUnpushedCommits(ctx, path)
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

// prefixChoices is the fixed branch-prefix menu.
var prefixChoices = []string{"feature", "bugfix", "hotfix"}

// branchWizard interactively builds a `<prefix>/<name>[-<suffix>]`
// branch (or `release/<tag>` for a semver input) plus its base branch,
// porting the zsh _branch_wizard. Ticket keys and free text are run
// through git_workflow.Handleize. Returns ("","",nil) on cancel.
func branchWizard(ctx context.Context, repoRoot, initial string) (name, base string, err error) {
	if initial == "" {
		in, err := tui.Input(tui.InputOptions{Argument: branchArgument, Prompt: "branch name [Ticket: ABC-1234 | Tag: 4.3.21]"})
		if err != nil || in.Outcome != tui.OutcomeAccept || in.Value == "" {
			return "", "", err
		}
		initial = in.Value
	}

	// Semver tag → release branch off the default branch.
	if tagRe.MatchString(initial) {
		return "release/" + initial, defaultBranch(ctx, repoRoot), nil
	}

	pres, err := tui.Select(prefixChoices, tui.Options{
		Argument: fmt.Sprintf("a branch name with a prefix (%s/%s)", prefixChoices[0], initial),
		Prompt:   "select prefix",
	})
	if err != nil || pres.Outcome != tui.OutcomeAccept {
		return "", "", err
	}
	prefix := prefixChoices[pres.Index]

	if prefix == "hotfix" {
		base, err = pickBranch(allBranches(repoRoot), tui.Options{Prompt: "select base branch for hotfix"})
		if err != nil || base == "" {
			return "", "", err
		}
	} else {
		base = defaultBranch(ctx, repoRoot)
	}

	nm := git_workflow.Handleize(initial)
	in, err := tui.Input(tui.InputOptions{Prompt: "suffix (optional)", Secondary: &tui.Secondary{Hint: "skip"}})
	if err != nil || in.Outcome == tui.OutcomeQuit {
		return "", "", err
	}
	suffix := git_workflow.Handleize(in.Value)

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
	top, _ := git_env.WorktreeTop(context.Background(), cwd)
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
		ui.OutputFrom(ctx).Notice("No linked worktrees found.")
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
	res, err := selectWithMarkers(ctx, tui.MultiSelect, rows, nil, tui.Options{Argument: worktreeArgument, Prompt: prompt})
	if err != nil || res.Outcome != tui.OutcomeAccept {
		return nil, err
	}
	picked := make([]string, 0, len(res.Indices))
	for _, i := range res.Indices {
		picked = append(picked, rows[i].path)
	}
	return picked, nil
}

// branchArgComplete emits branch names for `<TAB>` completion of a
// branch-position argument.
func branchArgComplete(_ context.Context, c *cli.Command) {
	if c.NArg() > 0 {
		return
	}
	dir, err := gitWorkdir()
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
