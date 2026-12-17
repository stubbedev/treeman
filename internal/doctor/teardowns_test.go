package doctor

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/store"
)

func TestTeardownsWarnsOnlyAboutFailedEngineCleanups(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "tm.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	repoID, err := st.EnsureRepo(ctx, "/r", "r")
	if err != nil {
		t.Fatal(err)
	}
	deleted := func(slug string, mark func(int64) error) {
		t.Helper()
		id, err := st.EnsureWorktree(ctx, repoID, "/r/.worktrees/"+slug, slug, slug)
		if err != nil {
			t.Fatal(err)
		}
		if err := mark(id); err != nil {
			t.Fatal(err)
		}
		if err := st.MarkWorktreeDeleted(ctx, id); err != nil {
			t.Fatal(err)
		}
	}

	deleted("running", func(id int64) error { return st.MarkEngineCleanupPending(ctx, id) })
	r := teardowns(ctx, st, "/r")
	if r.Status != StatusOK || !strings.Contains(r.Detail, "1 deleted worktree(s) still have their engine cleanup to run") {
		t.Fatalf("an engine cleanup in progress must not warn, got %+v", r)
	}

	deleted("failed", func(id int64) error { return st.SetTeardownError(ctx, id, "Error 1040: Too many connections") })
	r = teardowns(ctx, st, "/r")
	if r.Status != StatusWarn || !strings.Contains(r.Detail, "Too many connections") || strings.Contains(r.Detail, "running") {
		t.Fatalf("a failed engine cleanup must warn and name only itself, got %+v", r)
	}
}
