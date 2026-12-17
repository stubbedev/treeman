package mcp

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stubbedev/treeman/internal/hooks"
	"github.com/stubbedev/treeman/internal/store"
)

func TestDbResetFiresResetAfterEnginesAfterCreateAfterEngines(t *testing.T) {
	repo, wt, dbPath := newSetUpWorktree(t, "auto_fetch:\n  enabled: false\nhooks:\n"+
		"  ready:\n    - run: touch after-ran\n"+
		"  reset:\n    - run: test -f after-ran && echo fired >> reset-fired\n")
	ctx := context.Background()
	if _, err := runDbReset(ctx, wt, repo, ""); err != nil {
		t.Fatalf("runDbReset: %v", err)
	}
	body, err := os.ReadFile(filepath.Join(wt, "reset-fired"))
	if err != nil {
		t.Fatalf("db_reset did not fire reset after ready: %v", err)
	}
	if string(body) != "fired\n" {
		t.Fatalf("reset ran %q, want exactly once", body)
	}

	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	runs, err := st.QueryHookRuns(ctx, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, len(runs))
	for i, r := range runs {
		got[len(runs)-1-i] = r.Phase
	}
	want := []string{hooks.Ready.String(), hooks.Reset.String()}
	if !slices.Equal(got, want) {
		t.Fatalf("recorded hook runs %v, want %v", got, want)
	}
}

func newSetUpWorktree(t *testing.T, cfg string) (repo, wt, dbPath string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("TREEMAN_CONFIG", "")
	dbPath = filepath.Join(t.TempDir(), "t.db")
	t.Setenv("TREEMAN_DB_PATH", dbPath)
	repo = newTempRepo(t)
	if err := os.WriteFile(filepath.Join(repo, ".treeman.yaml"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	wt = filepath.Join(repo, ".worktrees", "feat")
	for _, args := range [][]string{
		{"-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "init"},
		{"worktree", "add", "-q", "-b", "feat", wt},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	markWorktreeSetUp(t, dbPath, repo, wt)
	return repo, wt, dbPath
}

func markWorktreeSetUp(t *testing.T, dbPath, repo, wt string) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	repoID, err := st.EnsureRepo(ctx, repo, filepath.Base(repo))
	if err != nil {
		t.Fatal(err)
	}
	wtID, err := st.EnsureWorktree(ctx, repoID, wt, filepath.Base(wt), filepath.Base(wt))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.MarkWorktreeSetUp(ctx, wtID); err != nil {
		t.Fatal(err)
	}
}

func TestEngineToolsRecordTheirEngineOp(t *testing.T) {
	for _, tc := range []struct {
		op  store.EngineOp
		run func(ctx context.Context, wt, repo string) (engineRun, error)
	}{
		{op: store.EngineOpPrepare, run: runPrepare},
		{op: store.EngineOpReset, run: func(ctx context.Context, wt, repo string) (engineRun, error) {
			return runDbReset(ctx, wt, repo, "")
		}},
	} {
		t.Run(tc.op.Name, func(t *testing.T) {
			repo, wt, dbPath := newSetUpWorktree(t, "auto_fetch:\n  enabled: false\n")
			ctx := context.Background()
			if _, err := tc.run(ctx, wt, repo); err != nil {
				t.Fatal(err)
			}
			st, err := store.Open(ctx, dbPath)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = st.Close() }()
			row, err := st.LookupActiveWorktreeByPath(ctx, wt)
			if err != nil {
				t.Fatal(err)
			}
			evs, err := st.QueryEvents(ctx, store.EventFilter{WorktreeID: row.ID, EventTypes: store.EngineOpEventTypes})
			if err != nil {
				t.Fatal(err)
			}
			if len(evs) != 2 || evs[1].EventType != tc.op.Start || evs[0].EventType != tc.op.End {
				t.Fatalf("engine op events = %+v, want %s then %s", evs, tc.op.Start, tc.op.End)
			}
		})
	}
}
