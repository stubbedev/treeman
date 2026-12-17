package wt

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/testsock"
)

func TestDeleteValidation(t *testing.T) {
	ctx := context.Background()
	_, err := Delete(ctx, DeleteRequest{}, NoopSink{})
	if err == nil || !strings.Contains(err.Error(), "wt_path is required") {
		t.Fatalf("missing wt_path should error, got %v", err)
	}
	_, err = Delete(ctx, DeleteRequest{WtPath: "/x"}, NoopSink{})
	if err == nil || !strings.Contains(err.Error(), "repo_root is required") {
		t.Fatalf("missing repo_root should error, got %v", err)
	}
}

func TestDeleteOfAMissingDirectoryNeedsForce(t *testing.T) {
	withTempStore(t)
	repoRoot := t.TempDir()
	missingPath := filepath.Join(repoRoot, "does-not-exist")
	_, err := Delete(context.Background(), DeleteRequest{
		RepoRoot: repoRoot,
		WtPath:   missingPath,
	}, NoopSink{})
	if err == nil {
		t.Fatal("expected error for missing target without --force")
	}
	if !strings.Contains(err.Error(), missingPath) {
		t.Errorf("error should name the missing directory, got: %v", err)
	}
	if !strings.Contains(err.Error(), "--force") {
		t.Errorf("error should hint at --force, got: %v", err)
	}
}

// TestDeleteRefusesMainWorktree guards against dropping the repo's
// primary checkout (and, for branch_scoped configs, the bare app DB):
// deleting a path equal to the repo root must be refused before any
// teardown runs — even with --force.
func TestDeleteRefusesMainWorktree(t *testing.T) {
	withTempStore(t)
	repoRoot := t.TempDir()
	_, err := Delete(context.Background(), DeleteRequest{
		RepoRoot: repoRoot,
		WtPath:   repoRoot,
		Force:    true, // force must NOT bypass the main-worktree guard
	}, NoopSink{})
	if err == nil || !strings.Contains(err.Error(), "main worktree") {
		t.Fatalf("deleting the repo root must be refused, got %v", err)
	}
}

// TestDeleteRefusesTeardownInFlight — the double-delete guard: a
// second delete against a worktree whose teardown is already running
// (delete:start with no end/error) must be refused; Force stays as
// the escape hatch for a hung teardown.
func TestDeleteRefusesTeardownInFlight(t *testing.T) {
	ctx := context.Background()
	st := withTempStore(t)
	repoRoot := t.TempDir()
	wtPath := filepath.Join(repoRoot, ".worktrees", "feature-x")
	repoID, err := st.EnsureRepo(ctx, repoRoot, "myapp")
	if err != nil {
		t.Fatal(err)
	}
	wtID, err := st.EnsureWorktree(ctx, repoID, wtPath, "app_feature-x", "feature/x")
	if err != nil {
		t.Fatal(err)
	}
	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtWorktreeDeleteStart, "start", repoID, wtID, "", 0, nil)

	if err := os.MkdirAll(wtPath, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err = Delete(ctx, DeleteRequest{RepoRoot: repoRoot, WtPath: wtPath}, NoopSink{})
	if err == nil || !strings.Contains(err.Error(), "teardown already in progress") {
		t.Fatalf("path of tearing-down worktree must be refused, got %v", err)
	}
}

// A dirty worktree whose delete was already confirmed used to lose its
// databases and registry row, then have git refuse the removal — the
// worktree stayed on disk, unregistered, and every retry failed the
// same way. The inline path must finish the removal.
func TestInlineDeleteOfDirtyWorktreeRemovesIt(t *testing.T) {
	ctx := context.Background()
	st := withTempStore(t)
	repo := t.TempDir()
	mkRepoOnBranch(t, repo, "main")
	wtPath := filepath.Join(repo, ".worktrees", "feature-x")
	addLinkedWorktree(t, repo, wtPath, "feature/x")
	if err := os.WriteFile(filepath.Join(wtPath, "scratch.txt"), []byte("uncommitted"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := Delete(ctx, DeleteRequest{RepoRoot: repo, WtPath: wtPath, Detached: true}, NoopSink{})
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if res.Status != DeleteInline {
		t.Fatalf("status = %v, want inline", res.Status)
	}
	if _, err := os.Stat(wtPath); !os.IsNotExist(err) {
		t.Errorf("worktree still on disk: %v", err)
	}
	repoID, _ := st.LookupRepoID(ctx, repo)
	var deleted bool
	if err := st.DB.QueryRowContext(ctx,
		`SELECT deleted_at IS NOT NULL FROM worktrees WHERE repo_id = ? AND path = ?`, repoID, wtPath).Scan(&deleted); err != nil {
		t.Fatal(err)
	}
	if !deleted {
		t.Error("registry row not marked deleted")
	}
}

func inlineLifecycle(t *testing.T, st *store.Store, wtPath string) []store.Event {
	t.Helper()
	var id int64
	if err := st.DB.QueryRowContext(context.Background(), "SELECT id FROM worktrees WHERE path = ?", wtPath).Scan(&id); err != nil {
		t.Fatalf("worktree row for %s: %v", wtPath, err)
	}
	evs, err := st.QueryEvents(context.Background(), store.EventFilter{
		WorktreeID:  id,
		EventTypes:  []string{store.EvtWorktreeDeleteStart, store.EvtWorktreeDeleteEnd, store.EvtWorktreeDeleteError},
		OldestFirst: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

func gitRunT(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func TestInlineTeardownRecordsTheDeleteLifecycle(t *testing.T) {
	ctx := context.Background()
	st := withTempStore(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	repo := filepath.Join(t.TempDir(), "repo")
	gitRunT(t, "", "init", "-q", "-b", "main", repo)
	gitRunT(t, repo, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "init")
	ok := filepath.Join(repo, ".worktrees", "ok")
	gitRunT(t, repo, "worktree", "add", "-q", "-b", "ok", ok)

	if err := inlineTeardown(ctx, repo, ok, false, nil, NoopSink{}); err != nil {
		t.Fatal(err)
	}
	evs := inlineLifecycle(t, st, ok)
	if len(evs) != 2 || evs[0].EventType != store.EvtWorktreeDeleteStart || evs[1].EventType != store.EvtWorktreeDeleteEnd {
		t.Fatalf("in-process teardown must be bracketed by delete:start and delete:end, got %+v", evs)
	}

	locked := filepath.Join(repo, ".worktrees", "locked")
	gitRunT(t, repo, "worktree", "add", "-q", "-b", "locked", locked)
	gitRunT(t, repo, "worktree", "lock", locked)
	if err := inlineTeardown(ctx, repo, locked, false, nil, NoopSink{}); err == nil {
		t.Fatal("git refusing to remove a locked worktree must fail the teardown")
	}
	evs = inlineLifecycle(t, st, locked)
	if len(evs) != 2 || evs[1].EventType != store.EvtWorktreeDeleteError || evs[1].Level != store.LevelError {
		t.Fatalf("a failed in-process teardown must end in an error-level delete:error, got %+v", evs)
	}
}

func TestDeleteRefusesWhenItCannotTellWhetherATeardownIsRunning(t *testing.T) {
	ctx := context.Background()
	st := withTempStore(t)
	repoRoot := t.TempDir()
	wtPath := filepath.Join(repoRoot, ".worktrees", "feature-x")
	if err := os.MkdirAll(wtPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.ExecContext(ctx, "DROP TABLE events"); err != nil {
		t.Fatal(err)
	}
	if inFlight, err := teardownInFlight(ctx, repoRoot, wtPath); err == nil {
		t.Fatalf("teardownInFlight on an unreadable event log = %v, nil; want the error, not \"no teardown running\"", inFlight)
	}
}

func TestInlineTeardownRunsHooksAndEnginesOnlyForASetUpWorktree(t *testing.T) {
	ctx := context.Background()
	st := withTempStore(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := filepath.Join(t.TempDir(), "repo")
	gitRunT(t, "", "init", "-q", "-b", "main", repo)
	gitRunT(t, repo, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "init")
	markers := t.TempDir()
	cfg := fmt.Sprintf(`connections:
  mysql:
    host: 127.0.0.1
    port: %d
    user: root
stores:
  mysql:
    engine: mysql
    name: tm_{slug}
hooks:
  delete-before-engines:
    - run: 'touch %s/"$TREEMAN_SLUG"'
`, testsock.ClosedLoopbackPort(t), markers)
	if err := os.WriteFile(filepath.Join(repo, ".treeman.yaml"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	repoID, err := st.EnsureRepo(ctx, repo, "repo")
	if err != nil {
		t.Fatal(err)
	}
	register := func(name string) (string, int64) {
		t.Helper()
		path := filepath.Join(repo, ".worktrees", name)
		gitRunT(t, repo, "worktree", "add", "-q", "-b", name, path)
		id, err := st.EnsureWorktree(ctx, repoID, path, name, name)
		if err != nil {
			t.Fatal(err)
		}
		return path, id
	}

	dormant, dormantID := register("dormant")
	if err := inlineTeardown(ctx, repo, dormant, false, nil, NoopSink{}); err != nil {
		t.Fatalf("in-process teardown of a dormant worktree: %v", err)
	}
	if _, err := os.Stat(filepath.Join(markers, "dormant")); !os.IsNotExist(err) {
		t.Fatalf("a dormant worktree's teardown must run no delete hook, marker stat err = %v", err)
	}
	evs, err := st.QueryEvents(ctx, store.EventFilter{
		WorktreeID: dormantID,
		EventTypes: []string{store.EvtHooksStart, store.EvtDBTeardownProgress, store.EvtDBDrop},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 0 {
		t.Fatalf("a dormant worktree's teardown must run no hook and touch no engine, got %+v", evs)
	}
	if pending, err := st.ListPendingTeardowns(ctx, repoID); err != nil || len(pending) != 0 {
		t.Fatalf("a dormant worktree's teardown must leave no engine cleanup pending, got %+v (err %v)", pending, err)
	}

	setUp, setUpID := register("setup")
	if err := st.MarkWorktreeSetUp(ctx, setUpID); err != nil {
		t.Fatal(err)
	}
	if err := inlineTeardown(ctx, repo, setUp, false, nil, NoopSink{}); err != nil {
		t.Fatalf("in-process teardown of a set-up worktree: %v", err)
	}
	if _, err := os.Stat(filepath.Join(markers, "setup")); err != nil {
		t.Fatalf("a set-up worktree's teardown must run its delete hooks: %v", err)
	}
	if pending, err := st.ListPendingTeardowns(ctx, repoID); err != nil || len(pending) != 1 || pending[0].WorktreeID != setUpID {
		t.Fatalf("a set-up worktree's teardown must try its engines and leave the failed drop for the retry sweep, got %+v (err %v)",
			pending, err)
	}
}

func TestInlineTeardownRunsTheAfterHooksFromTheRepoRootOnceTheCheckoutIsGone(t *testing.T) {
	ctx := context.Background()
	st := withTempStore(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := filepath.Join(t.TempDir(), "repo")
	gitRunT(t, "", "init", "-q", "-b", "main", repo)
	gitRunT(t, repo, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "init")
	hookLog := filepath.Join(t.TempDir(), "hooks.log")
	cfg := fmt.Sprintf(`connections:
  mysql:
    host: 127.0.0.1
    port: %d
    user: root
stores:
  mysql:
    engine: mysql
    name: tm_{slug}
hooks:
  delete-before-engines:
    - run: 'if [ -d "$TREEMAN_WORKTREE" ]; then echo before:checkout >> %[2]s; else echo before:gone >> %[2]s; fi'
  delete-after-engines:
    - run: 'if [ -d "$TREEMAN_WORKTREE" ]; then echo after:checkout >> %[2]s; else echo after:gone >> %[2]s; fi; echo "after:$(pwd)" >> %[2]s'
`, testsock.ClosedLoopbackPort(t), hookLog)
	if err := os.WriteFile(filepath.Join(repo, ".treeman.yaml"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	repoID, err := st.EnsureRepo(ctx, repo, "repo")
	if err != nil {
		t.Fatal(err)
	}
	wtPath := filepath.Join(repo, ".worktrees", "feat")
	gitRunT(t, repo, "worktree", "add", "-q", "-b", "feat", wtPath)
	wtID, err := st.EnsureWorktree(ctx, repoID, wtPath, "feat", "feat")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.MarkWorktreeSetUp(ctx, wtID); err != nil {
		t.Fatal(err)
	}

	if err := inlineTeardown(ctx, repo, wtPath, false, nil, NoopSink{}); err != nil {
		t.Fatalf("in-process teardown: %v", err)
	}

	b, err := os.ReadFile(hookLog)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"before:checkout", "after:gone", "after:" + repo}
	if got := strings.Fields(string(b)); !slices.Equal(got, want) {
		t.Fatalf("hook view = %v, want %v", got, want)
	}
	pending, err := st.ListPendingTeardowns(ctx, repoID)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].HooksOwed() {
		t.Fatalf("the failed drop must stay for the retry sweep with its hooks already run, got %+v", pending)
	}
}
