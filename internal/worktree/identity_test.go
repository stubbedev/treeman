package worktree

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/store"
)

// TestResolveIdentityLinkedWtPath covers a normal linked worktree
// (wtPath != repoPath): slug.For path, EnsureWorktree, no overlay.
// This is the dominant case and the helper must not regress it while
// serving the main-wt path.
func TestResolveIdentityLinkedWtPath(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "repo")
	mkRepoOnBranch(t, repo, "main")
	feat := filepath.Join(tmp, "feat")
	addLinkedWorktree(t, repo, feat, "feat")

	s, err := store.Open(ctx, filepath.Join(tmp, "tm.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	repoID, err := s.EnsureRepo(ctx, repo, "repo")
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}

	id, err := ResolveIdentity(ctx, s, cfg, repo, feat, "feat", repoID)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if id.IsMain {
		t.Errorf("linked-wt path classified as main")
	}
	if id.Slug.Value == "" || id.WtID == 0 {
		t.Errorf("empty slug or wtID: sl=%q wtID=%d", id.Slug.Value, id.WtID)
	}
	row, _ := s.LookupMainWorktree(ctx, repoID)
	if row.ID != 0 {
		t.Errorf("linked-wt should not produce a main row, got %+v", row)
	}
}

// TestResolveIdentityRejectsPhantom guards the invariant that a path
// which is neither the repo root nor a real git-linked worktree is
// refused — never silently registered. Regression for the phantom
// worktree rows a mistyped MCP `worktree` argument used to create
// (e.g. resolving "develop" to <cwd>/develop).
func TestResolveIdentityRejectsPhantom(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "repo")
	mkRepoOnBranch(t, repo, "main")

	s, err := store.Open(ctx, filepath.Join(tmp, "tm.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	repoID, _ := s.EnsureRepo(ctx, repo, "repo")
	cfg := &config.Config{}

	phantom := filepath.Join(repo, "develop") // no such linked worktree
	if _, err := ResolveIdentity(ctx, s, cfg, repo, phantom, "develop", repoID); err == nil {
		t.Fatal("expected error registering a non-worktree path, got nil")
	}
	var n int
	_ = s.DB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM worktrees WHERE repo_id = ? AND path = ?`, repoID, phantom).Scan(&n)
	if n != 0 {
		t.Errorf("phantom path was registered (%d rows); guard must prevent any row", n)
	}
}

// TestResolveIdentityMainWtNoOverlay covers the bare-bones main-wt
// enable case: enabled=true but no databases[] overlay. Helper must
// produce slug.ForMain ("main_<branch>"), EnsureMainWorktree
// (is_main=1), and leave cfg.Databases untouched since there's no
// overlay to apply.
func TestResolveIdentityMainWtNoOverlay(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "repo")
	mkRepoOnBranch(t, repo, "develop")

	s, err := store.Open(ctx, filepath.Join(tmp, "tm.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	repoID, _ := s.EnsureRepo(ctx, repo, "repo")
	cfg := &config.Config{
		MainWorktree: config.MainWorktreeConfig{Enabled: true},
		Stores: map[string]config.StoreConfig{
			"mysql": {Engine: "mysql", Name: "app_{slug}"},
		},
	}

	id, err := ResolveIdentity(ctx, s, cfg, repo, repo, "develop", repoID)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if !id.IsMain {
		t.Fatal("expected isMain=true")
	}
	wantSlug := slug.ForMain(repo, "develop").Value
	if id.Slug.Value != wantSlug {
		t.Errorf("slug=%q want %q", id.Slug.Value, wantSlug)
	}
	if got := cfg.Stores["mysql"].Name; got != "app_{slug}" {
		t.Errorf("name should be untouched without main, got %q", got)
	}
	row, _ := s.LookupMainWorktree(ctx, repoID)
	if row.ID != id.WtID || !row.IsMain || row.Slug != wantSlug {
		t.Errorf("main row mismatch: %+v", row)
	}
}

// TestResolveIdentityMainWtPartialOverlay: only one of two stores sets
// main. That store must be named main; the other keeps its name.
func TestResolveIdentityMainWtPartialOverlay(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "repo")
	mkRepoOnBranch(t, repo, "main")

	s, err := store.Open(ctx, filepath.Join(tmp, "tm.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	repoID, _ := s.EnsureRepo(ctx, repo, "repo")
	cfg := &config.Config{
		MainWorktree: config.MainWorktreeConfig{Enabled: true},
		Stores: map[string]config.StoreConfig{
			"mysql":    {Engine: "mysql", Name: "app_{slug}", Main: "app_dev_{slug}"},
			"postgres": {Engine: "postgres", Name: "analytics_{slug}"},
		},
	}

	id, err := ResolveIdentity(ctx, s, cfg, repo, repo, "main", repoID)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if !id.IsMain {
		t.Fatal("expected isMain=true")
	}
	if got := cfg.Stores["mysql"].Name; got != "app_dev_{slug}" {
		t.Errorf("mysql name = %q, want app_dev_{slug} (main not applied)", got)
	}
	if got := cfg.Stores["postgres"].Name; got != "analytics_{slug}" {
		t.Errorf("postgres name = %q, want analytics_{slug} (another store's main leaked)", got)
	}
}

// TestResolveIdentityMainWtKeepsWorkersAndFanout: the main worktree
// renames every store that sets main and keeps everything else — its
// workers and fanout are the store's own.
func TestResolveIdentityMainWtKeepsWorkersAndFanout(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "repo")
	mkRepoOnBranch(t, repo, "main")

	s, err := store.Open(ctx, filepath.Join(tmp, "tm.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	repoID, _ := s.EnsureRepo(ctx, repo, "repo")
	cfg := &config.Config{
		MainWorktree: config.MainWorktreeConfig{Enabled: true},
		Stores: map[string]config.StoreConfig{
			"mysql": {
				Engine:  "mysql",
				Name:    "app_{slug}",
				Main:    "app_dev_{slug}",
				Workers: &config.WorkersSpec{Count: config.ClonesSetting{Fixed: 8}, Name: config.DefaultWorkersName},
				Fanout:  8,
			},
			"postgres": {Engine: "postgres", Name: "analytics_{slug}", Main: "analytics_dev_{slug}"},
		},
	}

	id, err := ResolveIdentity(ctx, s, cfg, repo, repo, "main", repoID)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if !id.IsMain {
		t.Fatal("expected isMain=true")
	}
	app := cfg.Stores["mysql"]
	if app.Name != "app_dev_{slug}" ||
		app.Workers == nil ||
		app.Workers.Count.Fixed != 8 ||
		app.Workers.Name != config.DefaultWorkersName ||
		app.Fanout != 8 {
		t.Errorf("mysql store for main: name=%q workers=%+v fanout=%d, want main's name and the store's own workers and fanout",
			app.Name, app.Workers, app.Fanout)
	}
	if got := cfg.Stores["postgres"].Name; got != "analytics_dev_{slug}" {
		t.Errorf("postgres name = %q, want analytics_dev_{slug}", got)
	}
}

// TestResolveIdentityRowFallback covers the disable→reload race
// window: cfg.MainWorktree.Enabled is false but an active is_main=1
// row still exists. The helper MUST keep using slug.ForMain so an
// in-flight event can't write a path-hash-keyed DB and orphan the
// per-branch DBs the main slug owns.
func TestResolveIdentityRowFallback(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "repo")
	mkRepoOnBranch(t, repo, "main")

	s, err := store.Open(ctx, filepath.Join(tmp, "tm.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	repoID, _ := s.EnsureRepo(ctx, repo, "repo")
	if _, err := s.EnsureMainWorktree(ctx, repoID, repo, "main_old", "main"); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		MainWorktree: config.MainWorktreeConfig{Enabled: false},
	}

	id, err := ResolveIdentity(ctx, s, cfg, repo, repo, "main", repoID)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if !id.IsMain {
		t.Fatal("expected isMain=true via row fallback")
	}
	wantSlug := slug.ForMain(repo, "main").Value
	if id.Slug.Value != wantSlug {
		t.Errorf("slug=%q want %q", id.Slug.Value, wantSlug)
	}
	row, _ := s.LookupMainWorktree(ctx, repoID)
	if row.Slug != wantSlug {
		t.Errorf("row slug = %q, want %q (path-hash leaked through)", row.Slug, wantSlug)
	}
}

// addLinkedWorktree runs `git worktree add -b <branch> <wtPath>` from
// repo so wtPath is a real linked worktree (its `.git` is a file, which
// gitenv.IsLinkedWorktree requires).
func addLinkedWorktree(t *testing.T, repo, wtPath, branch string) {
	t.Helper()
	c := exec.Command("git", "-C", repo, "worktree", "add", "-b", branch, wtPath)
	c.Stderr = os.Stderr
	if err := c.Run(); err != nil {
		t.Fatalf("git worktree add: %v", err)
	}
}

// mkRepoOnBranch initialises a git repo at path with a single empty
// commit on the named branch.
func mkRepoOnBranch(t *testing.T, path, branch string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-q", "-b", branch, path},
	} {
		c := exec.Command("git", args...)
		c.Stderr = os.Stderr
		if err := c.Run(); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	for _, args := range [][]string{
		{"config", "user.email", "t@t"},
		{"config", "user.name", "t"},
		{"commit", "--allow-empty", "-q", "-m", "init"},
	} {
		c := exec.Command("git", args...)
		c.Dir = path
		c.Stderr = os.Stderr
		if err := c.Run(); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
}

func TestPlanIdentityAppliesMainWithoutWritingRows(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "repo")
	mkRepoOnBranch(t, repo, "main")

	s, err := store.Open(ctx, filepath.Join(tmp, "tm.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	repoID, err := s.EnsureRepo(ctx, repo, "repo")
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		MainWorktree: config.MainWorktreeConfig{Enabled: true},
		Stores:       map[string]config.StoreConfig{"mysql": {Engine: "mysql", Name: "app_{slug}", Main: "app_testing"}},
	}

	id, err := PlanIdentity(ctx, s, cfg, repo, repo, "main", repoID)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if !id.IsMain || id.WtID != 0 || id.Slug.Value != slug.ForMain(repo, "main").Value {
		t.Errorf("unexpected identity %+v", id)
	}
	if got := cfg.Stores["mysql"].Name; got != "app_testing" {
		t.Errorf("main not applied: %q", got)
	}
	var rows int
	if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM worktrees WHERE repo_id = ?`, repoID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Errorf("PlanIdentity wrote %d worktree rows; it must be read-only", rows)
	}
}

func TestResolveIdentityKeepsTheRegisteredSlugOfAMovedWorktree(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "repo")
	mkRepoOnBranch(t, repo, "main")
	feat := filepath.Join(tmp, "moved")
	addLinkedWorktree(t, repo, feat, "feat")

	s, err := store.Open(ctx, filepath.Join(tmp, "tm.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	repoID, err := s.EnsureRepo(ctx, repo, "repo")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnsureWorktree(ctx, repoID, feat, "wt_65bee91d", "feat"); err != nil {
		t.Fatal(err)
	}

	id, err := ResolveIdentity(ctx, s, &config.Config{}, repo, feat, "feat", repoID)
	if err != nil {
		t.Fatal(err)
	}
	if id.Slug.Value != "wt_65bee91d" {
		t.Fatalf("a registered worktree must keep its slug, got %q (path-derived %q)", id.Slug.Value, slug.For(feat, "").Value)
	}
	row, err := s.LookupActiveWorktreeByPath(ctx, feat)
	if err != nil {
		t.Fatal(err)
	}
	if row.Slug != "wt_65bee91d" {
		t.Fatalf("resolving the identity must not rewrite the registered slug, got %q", row.Slug)
	}
}
