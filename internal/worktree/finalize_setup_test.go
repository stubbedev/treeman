package worktree

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/rpc_test"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/pkg/rpc"
)

type localFinalizeFixture struct {
	st           *store.Store
	repo, wtPath string
	repoID, wtID int64
}

func newLocalFinalize(t *testing.T) localFinalizeFixture {
	t.Helper()
	ctx := context.Background()
	f := localFinalizeFixture{st: withTempStore(t)}
	f.repo, f.wtPath = newIgnoredDumpRepo(t, false)
	var err error
	if f.repoID, err = f.st.EnsureRepo(ctx, f.repo, "repo"); err != nil {
		t.Fatal(err)
	}
	if f.wtID, err = f.st.EnsureWorktree(ctx, f.repoID, f.wtPath, "feature", "feature"); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f localFinalizeFixture) run(t *testing.T, sink Sink) {
	t.Helper()
	ctx := context.Background()
	if err := RunLocalFinalize(ctx, &config.Config{}, f.repo, f.wtPath, slug.Slug{Value: "feature", Source: slug.SourceTicket},
		false, f.st, f.repoID, f.wtID, nil, true, sink); err != nil {
		t.Fatal(err)
	}
	setUp, err := f.st.WorktreeSetUp(ctx, f.wtID)
	if err != nil {
		t.Fatal(err)
	}
	if !setUp {
		t.Fatal("finalize --local is an explicit setup request and must leave the worktree set up")
	}
}

func TestRunLocalFinalizeWithoutADaemonMarksTheWorktreeSetUp(t *testing.T) {
	f := newLocalFinalize(t)
	sink := &recordingSink{}
	f.run(t, sink)
	if got := sink.joined(); strings.Contains(got, "WARN") {
		t.Fatalf("an absent daemon is not a failure, got:\n%s", got)
	}
}

func TestRunLocalFinalizeAsksTheDaemonToStartTheWorktreesWatchers(t *testing.T) {
	f := newLocalFinalize(t)
	d := rpc_test.ServeReplying(t, rpc.Response{Kind: rpc.KindOk})
	sink := &recordingSink{}
	f.run(t, sink)
	reqs := d.Requests()
	if len(reqs) != 1 || reqs[0].Method != rpc.MethodWatcherStart || reqs[0].WatcherStart == nil {
		t.Fatalf("daemon requests = %+v, want one watcher_start", reqs)
	}
	if got, want := *reqs[0].WatcherStart, (rpc.WatcherStartArgs{RepoPath: f.repo, WorktreePath: f.wtPath}); got != want {
		t.Fatalf("watcher_start args = %+v, want %+v", got, want)
	}
	if got := sink.joined(); strings.Contains(got, "WARN") {
		t.Fatalf("unexpected warning:\n%s", got)
	}
}

func TestRunLocalFinalizeWarnsWhenTheDaemonRefusesToWatch(t *testing.T) {
	f := newLocalFinalize(t)
	rpc_test.ServeReplying(t, rpc.Response{Kind: rpc.KindError, Message: "watcher_start: boom"})
	sink := &recordingSink{}
	f.run(t, sink)
	got := sink.joined()
	if !strings.Contains(got, "WARN") || !strings.Contains(got, "boom") || !strings.Contains(got, f.wtPath) {
		t.Fatalf("sink = %q, want a warning naming the worktree and the daemon's refusal", got)
	}
}

func TestRunLocalFinalizeWarnsWhenSeedingFailsAndRunsTheStepCold(t *testing.T) {
	f := newLocalFinalize(t)
	ran := filepath.Join(f.wtPath, "ran")
	cfg := &config.Config{
		Setup: map[string]config.SetupStep{
			"deps": {
				Action:  config.Action{Run: []string{"touch ran"}},
				Outputs: []string{"../outside"},
			},
		},
	}
	sink := &recordingSink{}
	err := RunLocalFinalize(context.Background(), cfg, f.repo, f.wtPath,
		slug.Slug{Value: "feature", Source: slug.SourceTicket},
		false, f.st, f.repoID, f.wtID, nil, true, sink)
	if err != nil {
		t.Fatalf("a seeding error must not fail local finalize: %v", err)
	}
	if got := sink.joined(); !strings.Contains(got, "WARN") || !strings.Contains(got, "seed") {
		t.Fatalf("sink = %q, want a warning about seeding", got)
	}
	if _, err := os.Stat(ran); err != nil {
		t.Fatalf("the setup step did not run cold after the seeding error: %v", err)
	}
}
