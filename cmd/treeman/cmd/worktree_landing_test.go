package cmd

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/rpctest"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/ui"
	"github.com/stubbedev/treeman/pkg/rpc"
)

func TestSetupDueOnLanding(t *testing.T) {
	for _, tc := range []struct {
		setUp bool
		state string
		want  bool
	}{
		{state: store.StateDormant, want: true},
		{state: store.StatePreparing, want: true},
		{state: store.StateQueued},
		{state: store.StateError},
		{state: store.StateDeferred},
		{setUp: true, state: store.StateReady},
		{setUp: true, state: store.StatePreparing},
	} {
		if got := setupDueOnLanding(tc.setUp, tc.state); got != tc.want {
			t.Errorf("setupDueOnLanding(%v, %q) = %v, want %v", tc.setUp, tc.state, got, tc.want)
		}
	}
}

type landingFixture struct {
	st             *store.Store
	repo, wtPath   string
	repoID, wtID   int64
	daemon         *rpctest.RecordingDaemon
	stdout, stderr string
}

func newLandingFixture(t *testing.T) *landingFixture {
	t.Helper()
	t.Setenv("TREEMAN_DB_PATH", filepath.Join(t.TempDir(), "treeman.db"))
	f := &landingFixture{repo: "/tmp/repo", wtPath: "/tmp/repo/.worktrees/feat", daemon: rpctest.Serve(t)}
	st, err := openSharedStore(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	f.st = st
	if f.repoID, err = st.EnsureRepo(t.Context(), f.repo, "repo"); err != nil {
		t.Fatal(err)
	}
	if f.wtID, err = st.EnsureWorktree(t.Context(), f.repoID, f.wtPath, "feat", "feat"); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *landingFixture) record(t *testing.T, eventType string) {
	t.Helper()
	if err := f.st.WriteEvent(t.Context(), store.LevelInfo, eventType, eventType, f.repoID, f.wtID, "", 0, nil); err != nil {
		t.Fatal(err)
	}
	f.st.FlushEvents(t.Context())
}

func (f *landingFixture) land(t *testing.T) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	prevOut, prevErr := os.Stdout, ui.Err
	var stderr bytes.Buffer
	os.Stdout = w
	ui.Err = &stderr //nolint:reassign // test seam: the package-level writers are the redirect point
	landExisting(context.Background(), f.repo, f.wtPath)
	os.Stdout = prevOut
	ui.Err = prevErr //nolint:reassign // test seam: the package-level writers are the redirect point
	_ = w.Close()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	f.stdout, f.stderr = string(out), stderr.String()
}

func (f *landingFixture) finalizesQueued() int {
	n := 0
	for _, task := range f.daemon.QueuedTasks() {
		if task.Type == rpc.TaskWorktreeFinalize && task.WorktreePath == f.wtPath && task.RepoPath == f.repo {
			n++
		}
	}
	return n
}

func TestLandingInADormantWorktreeStartsItsSetup(t *testing.T) {
	f := newLandingFixture(t)
	f.record(t, store.EvtWorktreeCreateDormant)
	f.land(t)
	if f.stdout != f.wtPath+"\n" {
		t.Fatalf("stdout = %q, want only the path", f.stdout)
	}
	if got := f.finalizesQueued(); got != 1 || len(f.daemon.Requests()) != 1 {
		t.Fatalf("queued %d finalizes in %d requests, want exactly one", got, len(f.daemon.Requests()))
	}
	if !strings.Contains(f.stderr, "setting up "+f.wtPath+" in the background (treeman worktree wait)") {
		t.Fatalf("stderr = %q, want the background-setup notice", f.stderr)
	}
}

func TestLandingStartsNoSetupWhenOneIsDueOrDone(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setUp bool
		event string
	}{
		{name: "ready", setUp: true, event: store.EvtWorktreeCreateEnd},
		{name: "setup queued", event: store.EvtWorktreeCreateQueued},
		{name: "setup running", setUp: true, event: store.EvtWorktreeCreateStart},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLandingFixture(t)
			if tc.setUp {
				if err := f.st.MarkWorktreeSetUp(t.Context(), f.wtID); err != nil {
					t.Fatal(err)
				}
			}
			f.record(t, tc.event)
			f.land(t)
			if f.stdout != f.wtPath+"\n" {
				t.Fatalf("stdout = %q, want only the path", f.stdout)
			}
			if n := len(f.daemon.Requests()); n != 0 {
				t.Fatalf("landing sent %d daemon requests, want none", n)
			}
		})
	}
}

func TestLandingStillPrintsThePathWhenTheDispatchFails(t *testing.T) {
	f := newLandingFixture(t)
	f.record(t, store.EvtWorktreeCreateDormant)
	rpctest.ServeReplying(t, rpc.Response{Kind: rpc.KindError, Message: "daemon is shutting down"})
	f.land(t)
	if f.stdout != f.wtPath+"\n" {
		t.Fatalf("stdout = %q, want the path despite the failed dispatch", f.stdout)
	}
	if !strings.Contains(f.stderr, "could not start the setup of "+f.wtPath) {
		t.Fatalf("stderr = %q, want a warning about the failed dispatch", f.stderr)
	}
}
