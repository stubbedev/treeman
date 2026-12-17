package cmd

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/ui"
	"github.com/stubbedev/treeman/internal/wt"
)

func TestWorktreeShowNonFatalHookFailure(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "treeman.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	repoID, _ := st.EnsureRepo(ctx, "/tmp/repo", "repo")
	wtID, _ := st.EnsureWorktree(ctx, repoID, "/tmp/repo/wt", "slug", "feature")
	_, err = st.WriteHookRun(ctx, wtID, "create-before-engines", 0, "npm ci", 1000, 1500, 7, "", "lockfile invalid")
	if err != nil {
		t.Fatal(err)
	}
	message := "setup + prepare complete with 1 non-fatal hook failure(s): create-before-engines: hook exited 7: npm ci"
	if err := st.WriteEvent(ctx, store.LevelWarn, store.EvtWorktreeCreateEnd, message, repoID, wtID, "", 0, nil); err != nil {
		t.Fatal(err)
	}
	view, err := wt.ViewOf(ctx, st, wtID)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"ready (warnings)", "non-fatal", "npm ci", "exited 7"} {
		if !strings.Contains(view.StateLabel+" "+deref(view.Worktree.StateDetail), want) {
			t.Fatalf("missing %q in %q / %q", want, view.StateLabel, deref(view.Worktree.StateDetail))
		}
	}
	if err := st.WriteEvent(ctx, store.LevelInfo, store.EvtWorktreeCreateEnd, "complete", repoID, wtID, "", 0, nil); err != nil {
		t.Fatal(err)
	}
	view, err = wt.ViewOf(ctx, st, wtID)
	if err != nil || strings.Contains(view.StateLabel, "warnings") {
		t.Fatalf("stale warning after retry: %s (err %v)", view.StateLabel, err)
	}
}

func TestWorktreeShowFailedFinalizeNamesTheLogCommand(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "treeman.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	repoID, _ := st.EnsureRepo(ctx, "/tmp/repo", "repo")
	wtID, _ := st.EnsureWorktree(ctx, repoID, "/tmp/repo/wt", "slug", "feature")
	if err := st.WriteEvent(ctx, store.LevelError, store.EvtWorktreeCreateError,
		"hook exited 4", repoID, wtID, store.PhaseBeforeEngines, 0, nil); err != nil {
		t.Fatal(err)
	}
	view, err := wt.ViewOf(ctx, st, wtID)
	if err != nil {
		t.Fatal(err)
	}
	card := renderWorktreeCard(view, "feature", ui.ModePlain, time.UnixMilli(view.CreatedAtMs+1000))
	for _, want := range []string{"error", "before-engines", "hook exited 4", "treeman logs -w feature --level error"} {
		if !strings.Contains(card, want) {
			t.Fatalf("missing %q in:\n%s", want, card)
		}
	}
}

func TestWorktreeStateReadsSurfaceQueryErrors(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "treeman.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	repoID, _ := st.EnsureRepo(ctx, "/tmp/repo", "repo")
	wtID, _ := st.EnsureWorktree(ctx, repoID, "/tmp/repo/wt", "slug", "feature")
	if _, err := st.DB.ExecContext(ctx, "DROP TABLE events"); err != nil {
		t.Fatal(err)
	}
	if _, err := wt.ViewOf(ctx, st, wtID); err == nil || !strings.Contains(err.Error(), "worktree #") {
		t.Errorf("worktree show: a failed state query must fail naming the worktree, got %v", err)
	}
	rows := []wtRow{{ID: wtID, Path: "/tmp/repo/wt"}}
	if err := enrichWtRows(ctx, st, rows, wtColumns{state: true}, false); err == nil {
		t.Errorf("worktree list --with-state: a failed state query must fail, got state %q", rows[0].FinalState)
	}
}
