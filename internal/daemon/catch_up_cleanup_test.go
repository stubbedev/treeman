package daemon

import (
	"os"
	"path/filepath"
	"testing"
)

const catchUpPrivateConfig = `connections:
  mysql:
    user: root
    container: treeman-test-absent-mysql
ports:
  mysql_test: [33000, 33099]
stores:
  test:
    engine: mysql
    name: app_testing_{slug}
    workers: 2
    server: private
    port: mysql_test
`

func TestTheCatchUpCleanupRunsOncePerWorktreeAndRetriesAFailure(t *testing.T) {
	st, cleanup := setup(t)
	defer cleanup()
	ctx := t.Context()
	repo := t.TempDir()
	writeConfig := func(body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, ".treeman.yaml"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	repoID, err := st.Store.EnsureRepo(ctx, repo, "repo")
	if err != nil {
		t.Fatal(err)
	}
	wtID, err := st.Store.EnsureWorktree(ctx, repoID, filepath.Join(repo, ".worktrees", "a"), "a", "a")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Store.MarkWorktreeDeleted(ctx, wtID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Store.DB.ExecContext(ctx, "INSERT INTO catch_up_cleanup (worktree_id) VALUES (?)", wtID); err != nil {
		t.Fatal(err)
	}
	queued := func() int {
		t.Helper()
		q, err := st.Store.CatchUpCleanups(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return len(q)
	}

	writeConfig(catchUpPrivateConfig)
	DropCatchUpCopies(ctx, st)
	if queued() != 1 {
		t.Fatal("a cleanup that could not reach the shared server left the queue; it must be retried at the next start")
	}

	writeConfig("stores:\n  app:\n    engine: mysql\n    name: app_{slug}\n")
	DropCatchUpCopies(ctx, st)
	if queued() != 0 {
		t.Fatal("a worktree with no private store stayed queued")
	}
}
