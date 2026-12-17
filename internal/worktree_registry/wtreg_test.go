package worktree_registry

import (
	"context"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/store"
)

// requireGit skips the test when git isn't on PATH (e.g. minimal CI).
func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
}

func TestRepairRegistersMissingWorktrees(t *testing.T) {
	requireGit(t)
	ctx := context.Background()
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "repo")
	if out, err := exec.Command("git", "init", "-q", "-b", "main", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	// Need an initial commit before `git worktree add` will work.
	for _, args := range [][]string{
		{"-C", repo, "config", "user.email", "t@t"},
		{"-C", repo, "config", "user.name", "t"},
		{"-C", repo, "commit", "--allow-empty", "-m", "init"},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	wt := filepath.Join(tmp, "wt")
	if out, err := exec.Command("git", "-C", repo, "worktree", "add", wt, "-b", "feature").CombinedOutput(); err != nil {
		t.Fatalf("worktree add: %v: %s", err, out)
	}
	// macOS resolves /var → /private/var when git writes the gitdir
	// pointer, so the path our parser reports back is the realpath
	// form. Resolve `wt` the same way to compare apples-to-apples.
	wtResolved, err := filepath.EvalSymlinks(wt)
	if err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(ctx, filepath.Join(tmp, "treeman.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	res, err := Repair(ctx, st, repo, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Registered) != 1 || res.Registered[0] != wtResolved {
		t.Errorf("Registered = %+v, want [%s]", res.Registered, wtResolved)
	}

	// Second call should be a no-op.
	res2, err := Repair(ctx, st, repo, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res2.Registered) != 0 || len(res2.Unregistered) != 0 {
		t.Errorf("second Repair not idempotent: %+v", res2)
	}
}

func TestRepairPreservesMainWorktreeRow(t *testing.T) {
	requireGit(t)
	ctx := context.Background()
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "repo")
	if out, err := exec.Command("git", "init", "-q", "-b", "main", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}

	st, err := store.Open(ctx, filepath.Join(tmp, "treeman.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	repoID, _ := st.EnsureRepo(ctx, repo, "repo")
	// Simulate `treeman main enable` having enrolled the repo root as
	// an active is_main=1 worktree row.
	mainID, err := st.EnsureMainWorktree(ctx, repoID, repo, "main_slug", "main")
	if err != nil {
		t.Fatal(err)
	}
	// And a genuinely-dead linked-wt row that should still get
	// unregistered.
	_, _ = st.EnsureWorktree(ctx, repoID, "/nonexistent-wt", "dead", "feature")

	res, err := Repair(ctx, st, repo, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range res.Unregistered {
		if p == repo {
			t.Errorf("Repair unregistered the active main worktree row at %s", repo)
		}
	}
	if len(res.Unregistered) != 1 || res.Unregistered[0] != "/nonexistent-wt" {
		t.Errorf("Unregistered = %+v, want [/nonexistent-wt]", res.Unregistered)
	}

	// Verify the main row is still active.
	row, err := st.LookupMainWorktree(ctx, repoID)
	if err != nil {
		t.Fatal(err)
	}
	if row.ID != mainID {
		t.Errorf("main row missing after Repair: got id=%d want %d", row.ID, mainID)
	}
}

func TestRepairUnregistersMissingFromGit(t *testing.T) {
	requireGit(t)
	ctx := context.Background()
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "repo")
	if out, err := exec.Command("git", "init", "-q", "-b", "main", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}

	st, err := store.Open(ctx, filepath.Join(tmp, "treeman.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	repoID, _ := st.EnsureRepo(ctx, repo, "repo")
	_, _ = st.EnsureWorktree(ctx, repoID, "/nonexistent-wt", "slug", "branch")

	res, err := Repair(ctx, st, repo, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Unregistered) != 1 || res.Unregistered[0] != "/nonexistent-wt" {
		t.Errorf("Unregistered = %+v, want [/nonexistent-wt]", res.Unregistered)
	}
}

// With worktree.useRelativePaths git records the gitdir relative to its
// admin dir; resolving it against the process cwd dropped every linked
// worktree, and Repair then marked them all deleted.
func TestGitWorktreePathsResolvesRelativeGitdir(t *testing.T) {
	requireGit(t)
	repo := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		full := append([]string{"-C", repo, "-c", "user.email=t@t", "-c", "user.name=t"}, args...)
		if out, err := exec.Command("git", full...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git("init", "-q", "-b", "main")
	git("commit", "-q", "--allow-empty", "-m", "init")
	wt := filepath.Join(repo, ".worktrees", "feature")
	git("-c", "worktree.useRelativePaths=true", "worktree", "add", "-q", "-b", "feature", wt)

	paths, err := GitWorktreePaths(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) != 1 || paths[0] != wt {
		t.Fatalf("GitWorktreePaths = %v, want [%s]", paths, wt)
	}
}

func newGitRepo(t *testing.T) (repo string, git func(args ...string)) {
	t.Helper()
	requireGit(t)
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo = filepath.Join(tmp, "repo")
	git = func(args ...string) {
		t.Helper()
		full := append([]string{"-c", "user.email=t@t", "-c", "user.name=t"}, args...)
		if out, err := exec.Command("git", full...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git("init", "-q", "-b", "main", repo)
	git("-C", repo, "commit", "-q", "--allow-empty", "-m", "init")
	return repo, git
}

func branchOfTestWorktree(branches map[string]string) func(string) string {
	return func(p string) string { return branches[p] }
}

func TestRepairMovesTheRegistrationOfAMovedWorktree(t *testing.T) {
	repo, git := newGitRepo(t)
	ctx := context.Background()
	from := filepath.Join(filepath.Dir(repo), "a")
	to := filepath.Join(filepath.Dir(repo), "b")
	git("-C", repo, "worktree", "add", "-q", "-b", "feature", from)
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "treeman.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	branches := branchOfTestWorktree(map[string]string{from: "feature", to: "feature"})
	first, err := Register(ctx, st, repo, from, "feature", nil)
	if err != nil {
		t.Fatal(err)
	}

	git("-C", repo, "worktree", "move", from, to)
	drift, _, err := DetectDrift(ctx, st, repo, branches)
	if err != nil {
		t.Fatal(err)
	}
	want := []Move{{WorktreeID: first.WorktreeID, From: from, To: to, Slug: first.Slug}}
	if !slices.Equal(drift.Moves, want) || len(drift.Unregistered)+len(drift.Missing) != 0 {
		t.Fatalf("drift = %+v, want only the move %+v", drift, want)
	}
	res, err := Repair(ctx, st, repo, branches)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.Moved, want) || len(res.Registered)+len(res.Unregistered)+len(res.Errors) != 0 {
		t.Fatalf("repair = %+v, want only the move %+v", res, want)
	}
	row, err := st.LookupActiveWorktreeByPath(ctx, to)
	if err != nil {
		t.Fatal(err)
	}
	if row.ID != first.WorktreeID || row.Slug != first.Slug {
		t.Fatalf("the moved worktree must keep its row and slug %q, got %+v", first.Slug, row)
	}
	if !strings.HasSuffix(row.AdminDir, filepath.Join(".git", "worktrees", "a")) {
		t.Errorf("the moved registration must record git's admin dir, got %q", row.AdminDir)
	}
}

func TestRegisterAtTheNewPathOfAMovedWorktreeKeepsItsSlug(t *testing.T) {
	repo, git := newGitRepo(t)
	ctx := context.Background()
	from := filepath.Join(filepath.Dir(repo), "a")
	to := filepath.Join(filepath.Dir(repo), "b")
	git("-C", repo, "worktree", "add", "-q", "-b", "feature", from)
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "treeman.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	first, err := Register(ctx, st, repo, from, "feature", nil)
	if err != nil {
		t.Fatal(err)
	}
	git("-C", repo, "worktree", "move", from, to)

	moved, err := Register(ctx, st, repo, to, "feature", nil)
	if err != nil {
		t.Fatal(err)
	}
	if moved.MovedFrom != from || moved.WorktreeID != first.WorktreeID || moved.Slug != first.Slug {
		t.Fatalf("register after a move = %+v, want the registration of %s moved with slug %s", moved, from, first.Slug)
	}
	again, err := Register(ctx, st, repo, to, "feature", nil)
	if err != nil {
		t.Fatal(err)
	}
	if again.Slug != first.Slug || again.MovedFrom != "" {
		t.Fatalf("re-registering a registered worktree must keep its slug, got %+v", again)
	}
}

func TestRegisterAdoptsTheSlugOfARegistrationCreatedAnew(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "treeman.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	repo := t.TempDir()
	path := filepath.Join(repo, "b")
	if _, err := Register(ctx, st, repo, path, "feature", nil); err != nil {
		t.Fatal(err)
	}
	old, err := slug.Parse("x_65bee91d")
	if err != nil {
		t.Fatal(err)
	}
	res, err := Register(ctx, st, repo, path, "feature", &old)
	if err != nil {
		t.Fatal(err)
	}
	if res.Slug != old.Value {
		t.Fatalf("an adopted slug must replace the new one, got %+v", res)
	}
	if _, err := Register(ctx, st, repo, filepath.Join(repo, "c"), "other", &old); err == nil {
		t.Fatal("a slug another registered worktree uses must not be adopted")
	}
}

func TestDetectDriftPairsMovesOnlyWhenUnambiguous(t *testing.T) {
	rows := []store.WorktreeRow{
		{ID: 1, Path: "/r/old-a", Slug: "a_00000001", Branch: "a", AdminDir: "/r/.git/worktrees/a"},
		{ID: 2, Path: "/r/old-b", Slug: "b_00000002", Branch: "b"},
		{ID: 3, Path: "/r/old-c1", Slug: "c_00000003", Branch: "c"},
		{ID: 4, Path: "/r/old-c2", Slug: "c_00000004", Branch: "c"},
		{ID: 5, Path: "/r/old-d", Slug: "d_00000005", Branch: "d", AdminDir: "/r/.git/worktrees/d"},
	}
	git := []GitWorktree{
		{Path: "/r/new-a", AdminDir: "/r/.git/worktrees/a"},
		{Path: "/r/new-b", AdminDir: "/r/.git/worktrees/b"},
		{Path: "/r/new-c", AdminDir: "/r/.git/worktrees/c"},
		{Path: "/r/new-d", AdminDir: "/r/.git/worktrees/d2"},
	}
	branches := branchOfTestWorktree(map[string]string{"/r/new-a": "a", "/r/new-b": "b", "/r/new-c": "c", "/r/new-d": "d"})
	got := detectDrift("/r", git, rows, branches)
	want := Drift{
		Moves: []Move{
			{WorktreeID: 1, From: "/r/old-a", To: "/r/new-a", Slug: "a_00000001"},
			{WorktreeID: 2, From: "/r/old-b", To: "/r/new-b", Slug: "b_00000002"},
		},
		Unregistered: []string{"/r/new-c", "/r/new-d"},
		Missing:      []string{"/r/old-c1", "/r/old-c2", "/r/old-d"},
	}
	if !slices.Equal(got.Moves, want.Moves) || !slices.Equal(got.Unregistered, want.Unregistered) ||
		!slices.Equal(got.Missing, want.Missing) {
		t.Fatalf("drift = %+v, want %+v", got, want)
	}
}

func TestMoveRowSwapsARetiredRegistrationAtTheTarget(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "treeman.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	repoID, err := st.EnsureRepo(ctx, "/r", "r")
	if err != nil {
		t.Fatal(err)
	}
	retired, err := st.EnsureWorktree(ctx, repoID, "/r/b", "wt_00000001", "old")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.MarkWorktreeDeleted(ctx, retired); err != nil {
		t.Fatal(err)
	}
	moving, err := st.EnsureWorktree(ctx, repoID, "/r/a", "wt_00000002", "feature")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := st.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := moveRow(ctx, tx, Move{WorktreeID: moving, From: "/r/a", To: "/r/b", Slug: "wt_00000002"}, "", 1); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	row, err := st.LookupActiveWorktreeByPath(ctx, "/r/b")
	if err != nil {
		t.Fatal(err)
	}
	if row.ID != moving || row.Slug != "wt_00000002" {
		t.Fatalf("the move must land on the target despite the retired registration there, got %+v", row)
	}
}
