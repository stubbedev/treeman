package cmd

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/store"
)

func TestTeardownEndedFollowsTheEngineCleanupPastDeleteEnd(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "treeman.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	repoID, err := st.EnsureRepo(ctx, "/tmp/repo", "repo")
	if err != nil {
		t.Fatal(err)
	}
	newRow := func(name string) worktreeRow {
		t.Helper()
		id, err := st.EnsureWorktree(ctx, repoID, "/tmp/repo/"+name, name, name)
		if err != nil {
			t.Fatal(err)
		}
		return worktreeRow{ID: id, Path: "/tmp/repo/" + name, Slug: name}
	}
	write := func(row worktreeRow, level, eventType string) {
		t.Helper()
		if err := st.WriteEvent(ctx, level, eventType, eventType, repoID, row.ID, "", 0, nil); err != nil {
			t.Fatal(err)
		}
		st.FlushEvents(ctx)
	}
	done := func(row worktreeRow) (bool, error) {
		t.Helper()
		ended, err := teardownEnded(ctx, st, row, store.Event{})
		return ended && err == nil, err
	}

	row := newRow("ok")
	if ok, err := done(row); ok || err != nil {
		t.Fatalf("before delete:end: done = %v err = %v, want still running", ok, err)
	}
	if err := st.MarkEngineCleanupPending(ctx, row.ID); err != nil {
		t.Fatal(err)
	}
	write(row, store.LevelInfo, store.EvtWorktreeDeleteEnd)
	if ok, err := done(row); ok || err != nil {
		t.Fatalf("checkout gone, engine cleanup pending: done = %v err = %v, want still running", ok, err)
	}
	if err := st.ClearTeardownError(ctx, row.ID); err != nil {
		t.Fatal(err)
	}
	if ok, err := done(row); !ok || err != nil {
		t.Fatalf("engine cleanup finished: done = %v err = %v, want done", ok, err)
	}

	failed := newRow("failed")
	if err := st.MarkEngineCleanupPending(ctx, failed.ID); err != nil {
		t.Fatal(err)
	}
	write(failed, store.LevelInfo, store.EvtWorktreeDeleteEnd)
	write(failed, store.LevelWarn, store.EvtDBTeardownError)
	if _, err := done(failed); err == nil || !strings.Contains(err.Error(), "engine cleanup failed") {
		t.Fatalf("a failed engine drop after delete:end must fail the wait, got %v", err)
	}
}
