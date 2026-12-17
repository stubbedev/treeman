// Package wtreg holds worktree-registry mutation helpers shared by
// the `treeman registry` CLI commands and the MCP `registry_*`
// tools. The actual lifecycle (git worktree create/remove + hook
// dispatch) lives elsewhere; this package is just the SQLite-side
// reconciliation glue.
package worktree_registry

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/store"
)

var timeNow = time.Now

// RepairResult is the per-action diff produced by Repair.
type RepairResult struct {
	Registered   []string `json:"registered"`
	Unregistered []string `json:"unregistered"`
	Moved        []Move   `json:"moved"`
	Errors       []string `json:"errors,omitempty"`
}

type Move struct {
	WorktreeID int64  `json:"worktree_id"`
	From       string `json:"from"`
	To         string `json:"to"`
	Slug       string `json:"slug"`
}

type Drift struct {
	Unregistered []string
	Missing      []string
	Moves        []Move
}

func (d Drift) InSync() bool {
	return len(d.Unregistered) == 0 && len(d.Missing) == 0 && len(d.Moves) == 0
}

func (d Drift) Summary() string {
	var parts []string
	if len(d.Moves) > 0 {
		moves := make([]string, len(d.Moves))
		for i, m := range d.Moves {
			moves[i] = m.From + " -> " + m.To
		}
		parts = append(parts, fmt.Sprintf("%d moved: %s", len(d.Moves), strings.Join(moves, ", ")))
	}
	if len(d.Unregistered) > 0 {
		parts = append(parts, fmt.Sprintf("%d in git but not registered: %s", len(d.Unregistered), strings.Join(d.Unregistered, ", ")))
	}
	if len(d.Missing) > 0 {
		parts = append(parts, fmt.Sprintf("%d registered but missing from git: %s", len(d.Missing), strings.Join(d.Missing, ", ")))
	}
	return strings.Join(parts, "; ")
}

const DriftHint = "reconcile via `treeman registry repair`: a moved worktree keeps its slug and databases; " +
	"`treeman registry register --slug <old slug> <path>` re-adopts the slug of one already registered anew"

func DetectDrift(ctx context.Context, st *store.Store, repoRoot string, detectBranch func(path string) string) (Drift, int, error) {
	git, err := GitWorktrees(repoRoot)
	if err != nil {
		return Drift{}, 0, err
	}
	repoID, err := st.LookupRepoID(ctx, repoRoot)
	if err != nil {
		return Drift{}, 0, fmt.Errorf("look up repo %s: %w", repoRoot, err)
	}
	rows, err := st.ListWorktreesForRepo(ctx, repoID)
	if err != nil {
		return Drift{}, 0, fmt.Errorf("list the registered worktrees of %s: %w", repoRoot, err)
	}
	active := slices.DeleteFunc(rows, func(r store.WorktreeRow) bool { return r.Deleted })
	return detectDrift(repoRoot, git, active, branchReader(detectBranch)), len(active), nil
}

func branchReader(detectBranch func(path string) string) func(path string) string {
	if detectBranch == nil {
		return func(string) string { return "" }
	}
	return detectBranch
}

func detectDrift(repoRoot string, git []GitWorktree, rows []store.WorktreeRow, branchOf func(string) string) Drift {
	registered := make(map[string]bool, len(rows))
	for _, r := range rows {
		registered[r.Path] = true
	}
	inGit := map[string]bool{repoRoot: true}
	var unregistered []GitWorktree
	for _, g := range git {
		inGit[g.Path] = true
		if !registered[g.Path] {
			unregistered = append(unregistered, g)
		}
	}
	var missing []store.WorktreeRow
	for _, r := range rows {
		if !inGit[r.Path] && !r.IsMain {
			missing = append(missing, r)
		}
	}
	d := Drift{Moves: pairMoves(unregistered, missing, branchOf)}
	moved := make(map[string]bool, 2*len(d.Moves))
	for _, m := range d.Moves {
		moved[m.From], moved[m.To] = true, true
	}
	for _, g := range unregistered {
		if !moved[g.Path] {
			d.Unregistered = append(d.Unregistered, g.Path)
		}
	}
	for _, r := range missing {
		if !moved[r.Path] {
			d.Missing = append(d.Missing, r.Path)
		}
	}
	slices.Sort(d.Unregistered)
	slices.Sort(d.Missing)
	return d
}

func pairMoves(unregistered []GitWorktree, missing []store.WorktreeRow, branchOf func(string) string) []Move {
	candidates := make(map[string][]store.WorktreeRow, len(unregistered))
	claims := map[int64]int{}
	for _, g := range unregistered {
		branch := branchOf(g.Path)
		if branch == "" {
			continue
		}
		for _, r := range missing {
			if r.Branch == branch && (r.AdminDir == "" || filepath.Clean(r.AdminDir) == filepath.Clean(g.AdminDir)) {
				candidates[g.Path] = append(candidates[g.Path], r)
				claims[r.ID]++
			}
		}
	}
	var moves []Move
	for _, g := range unregistered {
		rs := candidates[g.Path]
		if len(rs) != 1 || claims[rs[0].ID] != 1 {
			continue
		}
		moves = append(moves, Move{WorktreeID: rs[0].ID, From: rs[0].Path, To: g.Path, Slug: rs[0].Slug})
	}
	slices.SortFunc(moves, func(a, b Move) int { return strings.Compare(a.To, b.To) })
	return moves
}

// Repair reconciles the SQLite registry with `git worktree list` for
// `repoRoot`: moves the registration of a worktree git now reports at
// another path (same branch, same git admin dir), registers paths git
// knows about that SQLite doesn't, and marks deleted paths SQLite knows
// that git doesn't. Pure SQLite-side — does not touch git itself.
//
// All writes happen inside one SQL transaction so a mid-flight
// failure leaves the registry untouched instead of half-repaired.
// On any per-row error we collect it into `out.Errors` and continue;
// the transaction commits only if *every* row succeeded so the user
// sees a consistent snapshot or none at all.
func Repair(ctx context.Context, st *store.Store, repoRoot string, detectBranch func(path string) string) (RepairResult, error) {
	branchOf := branchReader(detectBranch)
	git, err := GitWorktrees(repoRoot)
	if err != nil {
		return RepairResult{}, err
	}
	repoID, err := st.EnsureRepo(ctx, repoRoot, filepath.Base(repoRoot))
	if err != nil {
		return RepairResult{}, fmt.Errorf("ensure repo: %w", err)
	}

	tx, err := st.DB.BeginTx(ctx, nil)
	if err != nil {
		return RepairResult{}, fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := loadActiveRows(ctx, tx, repoID)
	if err != nil {
		return RepairResult{}, err
	}
	drift := detectDrift(repoRoot, git, rows, branchOf)
	adminDirs := make(map[string]string, len(git))
	for _, g := range git {
		adminDirs[g.Path] = g.AdminDir
	}
	ids := make(map[string]int64, len(rows))
	for _, r := range rows {
		ids[r.Path] = r.ID
	}

	out := RepairResult{}
	now := nowMillis()
	for _, m := range drift.Moves {
		if err := moveRow(ctx, tx, m, adminDirs[m.To], now); err != nil {
			out.Errors = append(out.Errors, err.Error())
			continue
		}
		out.Moved = append(out.Moved, m)
	}
	for _, p := range drift.Unregistered {
		if err := registerRow(ctx, tx, repoID, p, slug.For(p, ""), branchOf(p), now); err != nil {
			out.Errors = append(out.Errors, err.Error())
			continue
		}
		out.Registered = append(out.Registered, p)
	}
	for _, p := range drift.Missing {
		if _, err := tx.ExecContext(ctx, `UPDATE worktrees SET deleted_at = ? WHERE id = ?`, now, ids[p]); err != nil {
			out.Errors = append(out.Errors, fmt.Sprintf("unregister %s: %v", p, err))
			continue
		}
		out.Unregistered = append(out.Unregistered, p)
	}

	if len(out.Errors) > 0 {
		return out, nil
	}
	if err := tx.Commit(); err != nil {
		return out, fmt.Errorf("commit tx: %w", err)
	}
	return out, nil
}

type RegisterResult struct {
	WorktreeID int64  `json:"worktree_id"`
	RepoID     int64  `json:"repo_id"`
	Slug       string `json:"slug"`
	MovedFrom  string `json:"moved_from,omitempty"`
}

func Register(ctx context.Context, st *store.Store, repoRoot, path, branch string, adopt *slug.Slug) (RegisterResult, error) {
	git, err := GitWorktrees(repoRoot)
	if err != nil {
		return RegisterResult{}, err
	}
	repoID, err := st.EnsureRepo(ctx, repoRoot, filepath.Base(repoRoot))
	if err != nil {
		return RegisterResult{}, fmt.Errorf("ensure repo %s: %w", repoRoot, err)
	}
	tx, err := st.DB.BeginTx(ctx, nil)
	if err != nil {
		return RegisterResult{}, fmt.Errorf("begin the registration of %s: %w", path, err)
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := loadActiveRows(ctx, tx, repoID)
	if err != nil {
		return RegisterResult{}, err
	}
	res, err := register(ctx, tx, repoRoot, path, branch, adopt, git, rows, repoID)
	if err != nil {
		return RegisterResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return RegisterResult{}, fmt.Errorf("commit the registration of %s: %w", path, err)
	}
	return res, nil
}

func register(
	ctx context.Context,
	tx *sql.Tx,
	repoRoot, path, branch string,
	adopt *slug.Slug,
	git []GitWorktree,
	rows []store.WorktreeRow,
	repoID int64,
) (RegisterResult, error) {
	now := nowMillis()
	if adopt != nil {
		if err := requireSlugFree(rows, adopt.Value, path); err != nil {
			return RegisterResult{}, err
		}
	}
	res := RegisterResult{RepoID: repoID}
	for _, r := range rows {
		if r.Path != path {
			continue
		}
		res.WorktreeID, res.Slug = r.ID, r.Slug
		if adopt != nil {
			res.Slug = adopt.Value
		}
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE worktrees SET slug = ?, branch = COALESCE(NULLIF(?, ''), branch), last_visited_at = ? WHERE id = ?`,
			res.Slug,
			branch,
			now,
			r.ID,
		); err != nil {
			return RegisterResult{}, fmt.Errorf("refresh the registration of %s: %w", path, err)
		}
		return res, nil
	}
	drift := detectDrift(repoRoot, git, rows, func(p string) string {
		if p == path {
			return branch
		}
		return ""
	})
	for _, m := range drift.Moves {
		if m.To != path {
			continue
		}
		adminDir := ""
		for _, g := range git {
			if g.Path == path {
				adminDir = g.AdminDir
			}
		}
		if adopt != nil {
			m.Slug = adopt.Value
		}
		if err := moveRow(ctx, tx, m, adminDir, now); err != nil {
			return RegisterResult{}, err
		}
		res.WorktreeID, res.Slug, res.MovedFrom = m.WorktreeID, m.Slug, m.From
		return res, nil
	}
	sl := slug.For(path, "")
	if adopt != nil {
		sl = *adopt
	}
	if err := registerRow(ctx, tx, repoID, path, sl, branch, now); err != nil {
		return RegisterResult{}, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT id FROM worktrees WHERE path = ?`, path).Scan(&res.WorktreeID); err != nil {
		return RegisterResult{}, fmt.Errorf("read back the registration of %s: %w", path, err)
	}
	res.Slug = sl.Value
	return res, nil
}

func requireSlugFree(rows []store.WorktreeRow, sl, path string) error {
	for _, r := range rows {
		if r.Slug == sl && r.Path != path {
			return fmt.Errorf("slug %s is in use by the worktree registered at %s", sl, r.Path)
		}
	}
	return nil
}

func loadActiveRows(ctx context.Context, tx *sql.Tx, repoID int64) ([]store.WorktreeRow, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, path, slug, COALESCE(branch, ''), COALESCE(admin_dir, ''), is_main
		FROM worktrees WHERE repo_id = ? AND deleted_at IS NULL ORDER BY id`, repoID)
	if err != nil {
		return nil, fmt.Errorf("list the registered worktrees of repo %d: %w", repoID, err)
	}
	defer func() { _ = rows.Close() }()
	var out []store.WorktreeRow
	for rows.Next() {
		w := store.WorktreeRow{RepoID: repoID}
		if err := rows.Scan(&w.ID, &w.Path, &w.Slug, &w.Branch, &w.AdminDir, &w.IsMain); err != nil {
			return nil, fmt.Errorf("scan worktree row of repo %d: %w", repoID, err)
		}
		out = append(out, w)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the registered worktrees of repo %d: %w", repoID, err)
	}
	return out, nil
}

func registerRow(ctx context.Context, tx *sql.Tx, repoID int64, path string, sl slug.Slug, branch string, now int64) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO worktrees(repo_id, path, slug, branch, created_at, last_visited_at)
		VALUES (?, ?, ?, NULLIF(?, ''), ?, ?)
		ON CONFLICT(path) DO UPDATE SET repo_id = excluded.repo_id, slug = excluded.slug,
			branch = excluded.branch, deleted_at = NULL, last_visited_at = excluded.last_visited_at`,
		repoID, path, sl.Value, branch, now, now); err != nil {
		return fmt.Errorf("register %s: %w", path, err)
	}
	return nil
}

func moveRow(ctx context.Context, tx *sql.Tx, m Move, adminDir string, now int64) error {
	parked := m.To + "\x00moving"
	if _, err := tx.ExecContext(ctx, `UPDATE worktrees SET path = ? WHERE id = ?`, parked, m.WorktreeID); err != nil {
		return fmt.Errorf("move the registration of %s to %s: %w", m.From, m.To, err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE worktrees SET path = ? WHERE path = ? AND deleted_at IS NOT NULL`, m.From, m.To); err != nil {
		return fmt.Errorf("move the retired registration at %s out of the way of %s: %w", m.To, m.From, err)
	}
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE worktrees SET path = ?, slug = ?, admin_dir = COALESCE(NULLIF(?, ''), admin_dir), last_visited_at = ? WHERE id = ?`,
		m.To,
		m.Slug,
		adminDir,
		now,
		m.WorktreeID,
	); err != nil {
		return fmt.Errorf("move the registration of %s to %s: %w", m.From, m.To, err)
	}
	return nil
}

func nowMillis() int64 { return timeNow().UnixMilli() }

type GitWorktree struct {
	Path     string
	AdminDir string
}

// GitWorktreePaths returns absolute paths of linked worktrees (the
// MAIN repo itself is excluded).
func GitWorktreePaths(_ context.Context, repoRoot string) ([]string, error) {
	wts, err := GitWorktrees(repoRoot)
	if err != nil {
		return nil, err
	}
	paths := make([]string, len(wts))
	for i, w := range wts {
		paths[i] = w.Path
	}
	return paths, nil
}

// GitWorktrees returns the linked worktrees of repoRoot with their git
// admin dirs. Reads `.git/worktrees/<name>/gitdir` directly instead of
// shelling out to `git worktree list --porcelain` — the file format is
// documented + stable, and skipping the subprocess saves ~30ms per call
// (matters for the daemon drift loop + doctor + `wt register` paths
// that all hit this).
//
// The `gitdir` file points at `<linked-wt>/.git`, so we trim the
// trailing `.git` element to get the worktree directory itself.
// Broken / pruned entries (where the worktree directory has been
// deleted from disk) are silently dropped.
func GitWorktrees(repoRoot string) ([]GitWorktree, error) {
	wtDir := filepath.Join(repoRoot, ".git", "worktrees")
	entries, err := os.ReadDir(wtDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s: %w", wtDir, err)
	}
	var out []GitWorktree
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		adminDir := filepath.Join(wtDir, e.Name())
		b, err := os.ReadFile(filepath.Join(adminDir, "gitdir"))
		if err != nil {
			continue
		}
		p := strings.TrimSpace(string(b))
		// With worktree.useRelativePaths (or `worktree add
		// --relative-paths`) git writes the path relative to this admin
		// dir; resolved against the process cwd it would never exist.
		if !filepath.IsAbs(p) {
			p = filepath.Join(adminDir, p)
		}
		p = strings.TrimSuffix(filepath.Clean(p), string(filepath.Separator)+".git")
		if p == "" || p == repoRoot {
			continue
		}
		if _, err := os.Stat(p); err != nil {
			continue
		}
		out = append(out, GitWorktree{Path: p, AdminDir: adminDir})
	}
	return out, nil
}
