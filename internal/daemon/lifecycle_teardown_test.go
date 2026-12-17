package daemon

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/store"
)

func blockedOrphanDropHandler(entered, release chan struct{}, drops *atomic.Int32) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodDelete {
			if drops.Add(1) == 1 {
				close(entered)
			}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			_, _ = w.Write([]byte(`{"acknowledged":true}`))
			return
		}
		_, _ = w.Write([]byte(`[{"index":"orphan_index"}]`))
	}
}

func TestOrphanEngineDropRunsInTheBackgroundWithoutTheRepoLock(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("TREEMAN_CONFIG", "")
	st := newTestState(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	var drops atomic.Int32
	server := httptest.NewServer(blockedOrphanDropHandler(entered, release, &drops))
	defer server.Close()
	defer unblock()
	repoPath := t.TempDir()
	wtPath := filepath.Join(repoPath, "gone")
	cfg := fmt.Sprintf(
		"connections:\n  elasticsearch:\n    url: %s\nstores:\n  search:\n    engine: elasticsearch\n    name: '{slug}_'\n",
		server.URL,
	)
	if err := os.WriteFile(filepath.Join(repoPath, ".treeman.yaml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	wtID := registerSetUpWorktree(t, st, repoPath, wtPath)
	repoID, err := st.Store.LookupRepoID(ctx, repoPath)
	if err != nil {
		t.Fatal(err)
	}

	if err := teardownOrphan(ctx, st, repoPath, wtPath); err != nil {
		t.Fatalf("orphan teardown: %v", err)
	}
	if st.IsTeardownInFlight(wtPath) {
		t.Fatal("the orphan teardown must not stay in flight while its engines are cleaned")
	}
	assertRowDeleted(t, st, repoID, wtID, true)
	if evs := lifecycleEvents(t, st, wtID, store.EvtWorktreeReapEnd); len(evs) != 1 {
		t.Fatalf("the orphan must be forgotten before its engines are cleaned, got reap:end %+v", evs)
	}
	waitEngineDrop(t, entered)
	mu := st.repoTeardownLock(repoPath)
	if !mu.TryLock() {
		t.Fatal("orphan engine drop holds the repo mutex needed by unrelated worktree removal")
	}
	mu.Unlock()
	if err := teardownOrphan(ctx, st, repoPath, wtPath); err != nil {
		t.Fatalf("duplicate orphan teardown: %v", err)
	}

	unblock()
	if held := st.WaitEngineCleanupsDrained(ctx); len(held) != 0 {
		t.Fatalf("engine cleanup did not finish: %v", held)
	}
	if drops.Load() != 1 {
		t.Fatalf("engine drops = %d, want 1", drops.Load())
	}
	events, err := st.Store.QueryEvents(ctx, store.EventFilter{WorktreeID: wtID, EventTypes: []string{store.EvtDBTeardownProgress}})
	if err != nil || len(events) == 0 {
		t.Fatalf("missing engine drop progress: events=%v err=%v", events, err)
	}
	if pending, err := st.Store.TeardownPending(ctx, wtID); err != nil || pending {
		t.Fatalf("a finished engine cleanup must leave nothing pending: pending=%v err=%v", pending, err)
	}
}

func TestTeardownOrphanClearsInFlightOnEarlyReturn(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("TREEMAN_CONFIG", "")
	for _, tc := range []struct {
		name       string
		cfg        string
		registered bool
		wantErr    bool
	}{
		{name: "unregistered", cfg: "{}\n"},
		{name: "invalid-config", cfg: "stores: [", registered: true, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newTestState(t)
			repoPath := t.TempDir()
			wtPath := filepath.Join(repoPath, "gone")
			if err := os.WriteFile(filepath.Join(repoPath, ".treeman.yaml"), []byte(tc.cfg), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.registered {
				registerSetUpWorktree(t, st, repoPath, wtPath)
			}
			err := teardownOrphan(t.Context(), st, repoPath, wtPath)
			if (err != nil) != tc.wantErr {
				t.Fatalf("teardown error = %v, wantErr = %v", err, tc.wantErr)
			}
			if st.IsTeardownInFlight(wtPath) {
				t.Fatal("orphan remained in flight after early return")
			}
		})
	}
}
