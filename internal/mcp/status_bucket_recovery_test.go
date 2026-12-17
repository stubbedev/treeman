package mcp

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/store"
)

func openStatusStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

const featWorktree = "/r/.wt/feat"

func featBucket(t *testing.T, s *store.Store) string {
	t.Helper()
	out, err := statusOverview(context.Background(), s, statusOverviewIn{})
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range out.Worktrees {
		if w.Path == featWorktree {
			return w.Bucket
		}
	}
	t.Fatalf("worktree %s missing from the status overview %+v", featWorktree, out)
	return ""
}

func TestStatusOverviewPrepareClearsError(t *testing.T) {
	ctx := context.Background()
	s := openStatusStore(t)
	repoID, _ := s.EnsureRepo(ctx, "/r", "r")
	wtID, _ := s.EnsureWorktree(ctx, repoID, featWorktree, "feat", "feat")

	write := func(level, evt string) {
		if err := s.WriteEvent(ctx, level, evt, "m", repoID, wtID, "", 0, nil); err != nil {
			t.Fatal(err)
		}
	}

	write(store.LevelError, store.EvtWorktreeCreateError)
	if b := featBucket(t, s); b != store.BucketFailed {
		t.Fatalf("after create:error bucket=%q, want failed", b)
	}
	write(store.LevelInfo, store.EvtWorktreePrepareStart)
	if b := featBucket(t, s); b != store.BucketUp {
		t.Fatalf("during the recovery prepare bucket=%q, want up", b)
	}
	write(store.LevelInfo, store.EvtWorktreePrepareEnd)
	if b := featBucket(t, s); b != store.BucketStable {
		t.Fatalf("after the recovery prepare bucket=%q, want stable", b)
	}
	write(store.LevelError, store.EvtWorktreeResetError)
	if b := featBucket(t, s); b != store.BucketFailed {
		t.Fatalf("after a failed db reset bucket=%q, want failed", b)
	}
}

func TestStatusOverviewDerivesEveryWorktreeFromItsOwnLatestEvent(t *testing.T) {
	ctx := context.Background()
	s := openStatusStore(t)
	repoID, _ := s.EnsureRepo(ctx, "/r", "r")
	events := map[string][]string{
		"/r/.wt/a": {store.EvtWorktreeCreateError, store.EvtWorktreeCreateEnd},
		"/r/.wt/b": {store.EvtWorktreeCreateEnd, store.EvtWorktreeCreateStart},
		"/r/.wt/c": {store.EvtWorktreeCreateEnd, store.EvtWorktreeCreateError},
		"/r/.wt/d": nil,
	}
	for _, path := range []string{"/r/.wt/a", "/r/.wt/b", "/r/.wt/c", "/r/.wt/d"} {
		wtID, err := s.EnsureWorktree(ctx, repoID, path, filepath.Base(path), filepath.Base(path))
		if err != nil {
			t.Fatal(err)
		}
		for _, evt := range events[path] {
			level := store.LevelInfo
			if evt == store.EvtWorktreeCreateError {
				level = store.LevelError
			}
			if err := s.WriteEvent(ctx, level, evt, "m", repoID, wtID, "", 0, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	out, err := statusOverview(ctx, s, statusOverviewIn{})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"/r/.wt/a": store.BucketStable,
		"/r/.wt/b": store.BucketUp,
		"/r/.wt/c": store.BucketFailed,
		"/r/.wt/d": store.BucketStable,
	}
	if out.Total != 4 || out.Stable != 2 || out.Up != 1 || out.Failed != 1 {
		t.Errorf("counts = %+v, want total 4, stable 2, up 1, failed 1", out)
	}
	for _, w := range out.Worktrees {
		if w.Bucket != want[w.Path] {
			t.Errorf("%s bucket = %q, want %q", w.Path, w.Bucket, want[w.Path])
		}
	}
}

func TestStatusOverviewSurfacesLifecycleQueryErrors(t *testing.T) {
	ctx := context.Background()
	s := openStatusStore(t)
	repoID, _ := s.EnsureRepo(ctx, "/r", "r")
	if _, err := s.EnsureWorktree(ctx, repoID, featWorktree, "feat", "feat"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.ExecContext(ctx, "DROP TABLE events"); err != nil {
		t.Fatal(err)
	}
	if _, err := statusOverview(ctx, s, statusOverviewIn{}); err == nil {
		t.Fatal("a failed lifecycle-state query must fail the status overview, not report every worktree stable")
	}
}

func TestStatusOverviewPagesThroughEveryActiveWorktreeByID(t *testing.T) {
	ctx := context.Background()
	s := openStatusStore(t)
	repoID, _ := s.EnsureRepo(ctx, "/r", "r")
	var paths []string
	for _, name := range []string{"a", "b", "gone", "c", "d", "e"} {
		path := "/r/.wt/" + name
		id, err := s.EnsureWorktree(ctx, repoID, path, name, name)
		if err != nil {
			t.Fatal(err)
		}
		if name == "gone" {
			if err := s.MarkWorktreeDeleted(ctx, id); err != nil {
				t.Fatal(err)
			}
			continue
		}
		paths = append(paths, path)
	}

	var got []string
	in := statusOverviewIn{Limit: 2}
	for range 10 {
		out, err := statusOverview(ctx, s, in)
		if err != nil {
			t.Fatal(err)
		}
		if out.Total != len(out.Worktrees) || out.Total > 2 {
			t.Fatalf("page %+v: total must count the page and respect the limit", out)
		}
		for _, w := range out.Worktrees {
			got = append(got, w.Path)
		}
		if !out.Truncated {
			if out.NextAfterID != 0 {
				t.Fatalf("last page carries next_after_id %d", out.NextAfterID)
			}
			break
		}
		in.AfterID = out.NextAfterID
	}
	if strings.Join(got, ",") != strings.Join(paths, ",") {
		t.Fatalf("paged worktrees = %v, want every active one once in id order %v", got, paths)
	}
}

func TestStatusOverviewRejectsAnOutOfRangeLimit(t *testing.T) {
	s := openStatusStore(t)
	for _, limit := range []int{-1, statusOverviewMaxLimit + 1} {
		if _, err := statusOverview(context.Background(), s, statusOverviewIn{Limit: limit}); err == nil {
			t.Errorf("limit %d accepted", limit)
		}
	}
}
