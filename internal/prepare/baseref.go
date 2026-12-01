package prepare

import (
	"context"
	"fmt"
	"strings"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/gitcmd"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/template"
)

// baseBranchOf returns the local base branch a worktree's branch was
// forked off (e.g. "develop"). Returns "" when neither source below knows
// it — `resolveBaseBranch` then tries the main-worktree fallback, and
// `branch_scoped` ultimately falls back to the static `dump.path`.
//
//  1. The base treeman recorded in git config at create time
//     (gitcmd.RecordBranchBase). treeman creates branches with
//     --no-track, so this is the source for every branch it cut.
//  2. The tracked upstream, remote prefix stripped. Covers branches
//     cut before --no-track (git's `branch.autoSetupMerge=true` set
//     their upstream to `origin/<base>`) and branches cut outside
//     treeman from a remote-tracking start point.
func baseBranchOf(ctx context.Context, repoRoot, branch string) string {
	if branch == "" {
		return ""
	}
	if b := gitcmd.BranchBase(ctx, repoRoot, branch); b != "" {
		return b
	}
	out, err := gitcmd.String(ctx, repoRoot, "rev-parse", "--abbrev-ref", branch+"@{upstream}")
	if err != nil || out == "" {
		return ""
	}
	return stripRemotePrefix(ctx, repoRoot, out)
}

// resolveBaseBranch returns the local branch a new worktree's
// branch_scoped seed should mirror. Two-tier resolution:
//
//  1. Recorded base or tracked upstream (`baseBranchOf`). Hits for
//     every branch treeman created, and for branches cut off a
//     remote-tracking start point.
//  2. Nearest fork point among known branches (`nearestBaseCandidate`).
//     Hits when the feature branch has no upstream (cut from a local
//     ref, GitFlow branch where `branch.<name>.merge` points back at
//     itself, a fresh `git worktree add -b X` without a start point, or
//     a pushed branch tracking its own remote). Candidates are the main
//     worktree's branch, branches checked out in worktrees and branches
//     with durable copies; the one sharing the newest merge-base wins,
//     the main branch on a tie. Shared history is required, so an
//     orphan branch never seeds from an unrelated DB.
//
// Main-wt lookup: prefer the enrolled `LookupMainWorktree` row
// (`main_worktree.enabled: true` repos). Fall back to the repo
// root's checkout for repos that don't enroll. Mirrors the same
// split `resolveBaseSourceDB` uses for the post-resolve render path.
//
// Issue #7 regression fix: GitFlow feature branches off `develop`
// were getting `seed:empty` because their `branch.<name>.merge`
// pointed at `develop` on the remote but the worktree's
// `@{upstream}` was unset. The tier-2 fallback fills that gap.
func resolveBaseBranch(ctx context.Context, st *store.Store, repoRoot string, repoID int64, newBranch string) (string, error) {
	// A pushed feature branch tracks its OWN remote (`git push -u`
	// sets `@{upstream}` to `origin/<newBranch>`), so baseBranchOf
	// returns newBranch itself. That is not a base — discard it and
	// fall through to the main-worktree fallback so the branch still
	// seeds from `develop`. Without the `b != newBranch` guard every
	// pushed feature branch silently degraded to `seed:empty`.
	if b := baseBranchOf(ctx, repoRoot, newBranch); b != "" && b != newBranch {
		return b, nil
	}
	candidates, err := baseCandidates(ctx, st, repoRoot, repoID)
	if err != nil {
		return "", err
	}
	return nearestBaseCandidate(ctx, repoRoot, newBranch, candidates), nil
}

// baseCandidates lists the local branches that could be newBranch's
// parent when git doesn't record one: the main worktree's branch first
// (it wins ties), then every branch checked out in a live worktree or
// holding a durable copy. The latter matter when the real parent (e.g.
// `develop`) is parked: a worktree that just switched develop → feature
// has develop only as a durable copy, and the main checkout may sit on
// an unrelated branch (#120).
func baseCandidates(ctx context.Context, st *store.Store, repoRoot string, repoID int64) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	add := func(b string, mustExist bool) {
		if b == "" || seen[b] {
			return
		}
		seen[b] = true
		if mustExist && !gitcmd.Exists(ctx, repoRoot, "refs/heads/"+b) {
			return
		}
		out = append(out, b)
	}
	mainBranch, err := lookupMainBranch(ctx, st, repoRoot, repoID)
	if err != nil {
		return nil, err
	}
	add(mainBranch, false)
	if st == nil || repoID <= 0 {
		return out, nil
	}
	rows, err := st.ListWorktreesForRepo(ctx, repoID)
	if err != nil {
		return nil, fmt.Errorf("list the worktrees of repo %d for base-branch candidates: %w", repoID, err)
	}
	for _, w := range rows {
		if !w.Deleted {
			add(w.Branch, true)
		}
	}
	durs, err := st.ListBranchDurables(ctx, repoID)
	if err != nil {
		return nil, fmt.Errorf("list the durable copies of repo %d for base-branch candidates: %w", repoID, err)
	}
	for _, d := range durs {
		add(d.Branch, true)
	}
	return out, nil
}

// nearestBaseCandidate picks the candidate newBranch most recently forked
// from: the one whose merge-base with newBranch descends from every other
// candidate's. Candidates with no shared history are skipped (never seed
// an orphan branch from an unrelated DB), as are candidates that strictly
// descend from newBranch — those are its children, not its parent. Ties
// (same or unordered fork points) keep the earlier candidate, so the main
// worktree's branch wins when nothing is provably closer.
func nearestBaseCandidate(ctx context.Context, repoRoot, newBranch string, candidates []string) string {
	tip, err := gitcmd.String(ctx, repoRoot, "rev-parse", "--verify", "--quiet", newBranch+"^{commit}")
	if err != nil || tip == "" {
		return ""
	}
	best, bestMB := "", ""
	for _, c := range candidates {
		if c == newBranch {
			continue
		}
		mb, err := gitcmd.String(ctx, repoRoot, "merge-base", newBranch, c)
		if err != nil || mb == "" {
			continue
		}
		if mb == tip {
			if ctip, _ := gitcmd.String(ctx, repoRoot, "rev-parse", "--verify", "--quiet", c+"^{commit}"); ctip != tip {
				continue
			}
		}
		if best == "" {
			best, bestMB = c, mb
			continue
		}
		if mb == bestMB {
			continue
		}
		// `merge-base --is-ancestor A B` exits 0 iff A is an ancestor of B.
		if _, err := gitcmd.Output(ctx, repoRoot, "merge-base", "--is-ancestor", bestMB, mb); err == nil {
			best, bestMB = c, mb
		}
	}
	return best
}

// lookupMainBranch returns the local branch the main worktree is
// currently on. Enrolled (`main_worktree.enabled: true`) repos
// expose this via the store; un-enrolled repos still have a repo-root
// checkout we can read directly with `git rev-parse`.
func lookupMainBranch(ctx context.Context, st *store.Store, repoRoot string, repoID int64) (string, error) {
	if st != nil && repoID > 0 {
		row, err := st.LookupMainWorktree(ctx, repoID)
		if err != nil {
			return "", fmt.Errorf("look up the main worktree of repo %d: %w", repoID, err)
		}
		if !row.Deleted && row.Branch != "" {
			return row.Branch, nil
		}
	}
	out, err := gitcmd.String(ctx, repoRoot, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return "", nil //nolint:nilerr // an unborn or missing HEAD means no main branch to seed from
	}
	cur := strings.TrimSpace(out)
	if cur == "HEAD" {
		return "", nil
	}
	return cur, nil
}

// stripRemotePrefix removes a leading `<remote>/` from `ref` when the
// first path component names a configured git remote. `origin/develop`
// → `develop`; a local ref like `develop` is returned unchanged.
func stripRemotePrefix(ctx context.Context, repoRoot, ref string) string {
	before, after, ok := strings.Cut(ref, "/")
	if !ok {
		return ref
	}
	candidate := before
	remotes, err := gitcmd.Output(ctx, repoRoot, "remote")
	if err != nil {
		return ref
	}
	for r := range strings.SplitSeq(strings.TrimSpace(string(remotes)), "\n") {
		if strings.TrimSpace(r) == candidate {
			return after
		}
	}
	return ref
}

// resolveBaseSourceDB returns the live database name to dump-stream
// from when seeding `databases[dbIdx]` for a new worktree on
// `newBranch`. Reports (name, true, nil) when the base branch is
// checked out somewhere treeman can find — a tracked worktree or the
// repo-root checkout — and ("", false, nil) when it isn't. It never
// substitutes a different branch's DB: when the base is parked (only a
// ref), its durable snapshot is the right seed, and the caller tries
// that before the mainWorktreeBaseDB last resort (#120).
//
// Name rendering follows where the base lives:
//   - tracked main worktree (is_main row) OR the repo-root checkout
//     currently on the base branch → the
//     `main_worktree.databases[dbIdx].name_template` overlay,
//     rendered against the main slug. This is how a feature branch
//     forked off `develop` (which lives at the repo root) seeds from
//     the unprefixed `kontainer` DB.
//   - any other tracked worktree → the worktree-tier
//     `name_template`, rendered against that worktree's stored slug.
func resolveBaseSourceDB(
	ctx context.Context,
	st *store.Store,
	cfg *config.Config,
	repoRoot string,
	repoID int64,
	dbIdx int,
	scope bsScope,
	newBranch string,
) (string, bool, error) {
	baseBranch, err := resolveBaseBranch(ctx, st, repoRoot, repoID, newBranch)
	if err != nil {
		return "", false, err
	}
	if baseBranch == "" {
		return "", false, nil
	}
	rows, err := st.ListWorktreesForRepo(ctx, repoID)
	if err != nil {
		return "", false, err
	}
	for _, w := range rows {
		if w.Deleted || w.Branch != baseBranch {
			continue
		}
		if w.IsMain {
			return renderMainBaseDB(cfg, dbIdx, scope, w.Path, baseBranch)
		}
		return renderWorktreeBaseDB(cfg, dbIdx, scope, slug.Slug{Value: w.Slug})
	}

	// Base branch not in any tracked worktree row — is the repo root
	// itself on it? (The common case: develop sits at the repo root,
	// not enrolled as a treeman main worktree.)
	if cur, _ := gitcmd.String(ctx, repoRoot, "rev-parse", "--abbrev-ref", "HEAD"); cur == baseBranch {
		return renderMainBaseDB(cfg, dbIdx, scope, repoRoot, baseBranch)
	}
	return "", false, nil
}

// mainWorktreeBaseDB resolves the main worktree's active database for
// databases[dbIdx] as a last-resort seed source for newBranch, gated on
// shared git history. The common case is a dev box whose repo root is
// parked on some other branch while the real base (e.g. `develop`)
// exists only as a ref and has no durable snapshot either. The main
// worktree's branch-scoped name is bare (no `{slug}`), so its live DB is
// branch-agnostic and beats cold-seeding an empty schema (the
// branch_scoped app DB has no `dump.path`). It must rank BELOW the base
// branch's durable snapshot: the main DB holds whatever branch the repo
// root is on, not the base's data (#120). Returns ("", false, nil) when
// there is no usable main worktree or the branches are unrelated, leaving the caller to fall through to
// `dump.path` (or an empty seed when none is configured).
func mainWorktreeBaseDB(
	ctx context.Context,
	st *store.Store,
	cfg *config.Config,
	repoRoot string,
	repoID int64,
	dbIdx int,
	scope bsScope,
	newBranch string,
) (string, bool, error) {
	mainBranch, err := lookupMainBranch(ctx, st, repoRoot, repoID)
	if err != nil {
		return "", false, err
	}
	if mainBranch == "" || mainBranch == newBranch {
		return "", false, nil
	}
	// Shared-history guard, mirroring resolveBaseBranch's tier-2 check — never
	// seed a branch from an unrelated DB.
	mb, err := gitcmd.String(ctx, repoRoot, "merge-base", newBranch, mainBranch)
	if err != nil || strings.TrimSpace(mb) == "" {
		// `merge-base` exits non-zero for unrelated branches; treat that (and
		// an empty result) as "no shared history", not a propagatable error.
		return "", false, nil //nolint:nilerr // unrelated branch is not an error here
	}
	// Prefer the enrolled main worktree row's path; fall back to the repo
	// root checkout for repos that don't enroll a main worktree.
	path := repoRoot
	row, err := st.LookupMainWorktree(ctx, repoID)
	if err != nil {
		return "", false, fmt.Errorf("look up the main worktree of repo %d: %w", repoID, err)
	}
	if !row.Deleted && row.Path != "" {
		path = row.Path
	}
	return renderMainBaseDB(cfg, dbIdx, scope, path, mainBranch)
}

// baseTemplate returns the active-namespace template for `d` under
// `scope`: name_template for name-scoped engines, key_prefix for
// prefix-scoped engines.
func baseTemplate(d config.DatabaseConfig, scope bsScope) string {
	if scope == scopePrefix {
		return d.KeyPrefix
	}
	return d.NameTemplate
}

// renderMainBaseDB renders the active namespace for databases[dbIdx]
// with the main_worktree overlay applied and the main slug for
// (path, branch). The overlaid template is typically bare (no `{slug}`),
// so the rendered name is the unprefixed app DB the repo root points at.
func renderMainBaseDB(cfg *config.Config, dbIdx int, scope bsScope, path, branch string) (string, bool, error) {
	cc := *cfg
	config.ApplyMainWorktreeOverlay(&cc)
	if dbIdx < 0 || dbIdx >= len(cc.Databases) {
		return "", false, nil
	}
	name, err := template.Render(baseTemplate(cc.Databases[dbIdx], scope), template.FromSlug(slug.ForMain(path, branch)))
	if err != nil {
		return "", false, err
	}
	return name, name != "", nil
}

// renderWorktreeBaseDB renders the active namespace for databases[dbIdx]
// against a tracked worktree's branch-independent slug.
func renderWorktreeBaseDB(cfg *config.Config, dbIdx int, scope bsScope, sl slug.Slug) (string, bool, error) {
	if dbIdx < 0 || dbIdx >= len(cfg.Databases) {
		return "", false, nil
	}
	name, err := template.Render(baseTemplate(cfg.Databases[dbIdx], scope), template.FromSlug(sl))
	if err != nil {
		return "", false, err
	}
	return name, name != "", nil
}
