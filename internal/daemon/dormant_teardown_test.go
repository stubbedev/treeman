package daemon

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/test_socket"
)

var engineTeardownEvents = []string{
	store.EvtDBTeardownQueued,
	store.EvtHooksStart,
	store.EvtDBTeardownProgress,
	store.EvtDBDrop,
}

func engineAndHookConfig(t *testing.T, mysqlPort uint16, hookMarker string) string {
	t.Helper()
	return fmt.Sprintf(`auto_fetch:
  enabled: false
connections:
  mysql:
    host: 127.0.0.1
    port: %d
    user: root
stores:
  mysql:
    engine: mysql
    name: tm_{slug}
hooks:
  delete:
    - run: 'touch %s'
  deleted:
    - run: 'touch %s'
`, mysqlPort, hookMarker, hookMarker)
}

func holdEveryLifecycleSlot(t *testing.T, st *State) {
	t.Helper()
	for range st.lifecycleSlots.capacity() {
		release, err := st.lifecycleSlots.acquire(t.Context(), func() {
			t.Fatal("a free lifecycle slot must not queue")
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(release)
	}
}

func assertNoEngineTeardown(t *testing.T, st *State, repoID, wtID int64, hookMarker string) {
	t.Helper()
	if evs := lifecycleEvents(t, st, wtID, engineTeardownEvents...); len(evs) != 0 {
		t.Fatalf("a dormant worktree's teardown must take no slot, run no hook and touch no engine, got %+v", evs)
	}
	if _, err := os.Stat(hookMarker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a dormant worktree's teardown must run no delete hook, marker stat err = %v", err)
	}
	pending, err := st.Store.ListPendingTeardowns(t.Context(), repoID)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("a dormant worktree's teardown must leave no engine cleanup pending, got %+v", pending)
	}
	assertRowDeleted(t, st, repoID, wtID, true)
}

func TestTeardownOfDormantWorktreeSkipsSlotHooksAndEngines(t *testing.T) {
	hookMarker := filepath.Join(t.TempDir(), "delete-hook-ran")
	st, repo, wt := newUnregisteredWorktreeWithConfig(t, engineAndHookConfig(t, test_socket.ClosedLoopbackPort(t), hookMarker))
	wtID := registerWorktree(t, st, repo, wt)
	repoID, err := st.Store.LookupRepoID(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	holdEveryLifecycleSlot(t, st)

	if err := TeardownWorktree(t.Context(), st, repo, wt, false, nil); err != nil {
		t.Fatalf("teardown of a dormant worktree: %v", err)
	}

	assertNoEngineTeardown(t, st, repoID, wtID, hookMarker)
	if _, err := os.Stat(wt); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the dormant teardown must remove the checkout, stat err = %v", err)
	}
	if evs := lifecycleEvents(t, st, wtID, store.EvtWorktreeDeleteStart, store.EvtWorktreeDeleteEnd); len(evs) != 2 {
		t.Fatalf("the dormant teardown must be bracketed by delete:start and delete:end, got %+v", evs)
	}
	gitRun(t, repo, "worktree", "add", "-q", wt, "feat")
}

func TestTeardownOfSetUpWorktreeRunsHooksAndEngineTeardown(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	close(release)
	var drops atomic.Int32
	server := httptest.NewServer(blockedOrphanDropHandler(entered, release, &drops))
	t.Cleanup(server.Close)
	hookMarker := filepath.Join(t.TempDir(), "delete-hook-ran")
	cfg := fmt.Sprintf(`auto_fetch:
  enabled: false
connections:
  elasticsearch:
    url: %s
stores:
  elasticsearch:
    engine: elasticsearch
    name: '{slug}_'
hooks:
  delete:
    - run: 'touch %s'
`, server.URL, hookMarker)
	st, repo, wt := newWatchWorktreeWithConfig(t, cfg)
	wtID := registerSetUpWorktree(t, st, repo, wt)

	if err := TeardownWorktree(t.Context(), st, repo, wt, false, nil); err != nil {
		t.Fatalf("teardown of a set-up worktree: %v", err)
	}
	if held := st.WaitEngineCleanupsDrained(t.Context()); len(held) != 0 {
		t.Fatalf("engine cleanup did not finish: %v", held)
	}

	if drops.Load() == 0 {
		t.Fatal("the teardown of a set-up worktree must drop its engine namespaces")
	}
	if _, err := os.Stat(hookMarker); err != nil {
		t.Fatalf("the teardown of a set-up worktree must run its delete hooks: %v", err)
	}
	if evs := lifecycleEvents(t, st, wtID, store.EvtHooksStart, store.EvtDBTeardownProgress); len(evs) == 0 {
		t.Fatal("the teardown of a set-up worktree must record its hooks and engine teardown")
	}
}

func TestOrphanTeardownOfDormantWorktreeSkipsSlotHooksAndEngines(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("TREEMAN_CONFIG", "")
	st := newTestState(t)
	repo := t.TempDir()
	hookMarker := filepath.Join(t.TempDir(), "delete-hook-ran")
	writeRepoConfig(t, repo, engineAndHookConfig(t, test_socket.ClosedLoopbackPort(t), hookMarker))
	wt := filepath.Join(repo, "gone")
	wtID := registerWorktree(t, st, repo, wt)
	repoID, err := st.Store.LookupRepoID(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}
	holdEveryLifecycleSlot(t, st)

	if err := teardownOrphan(t.Context(), st, repo, wt); err != nil {
		t.Fatalf("orphan teardown of a dormant worktree: %v", err)
	}

	assertNoEngineTeardown(t, st, repoID, wtID, hookMarker)
	if evs := lifecycleEvents(t, st, wtID, store.EvtWorktreeReapStart, store.EvtWorktreeReapEnd); len(evs) != 2 {
		t.Fatalf("the dormant orphan teardown must be bracketed by reap:start and reap:end, got %+v", evs)
	}
}

func TestOrphanTeardownOfDormantWorktreeIgnoresABrokenConfig(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("TREEMAN_CONFIG", "")
	st := newTestState(t)
	repo := t.TempDir()
	writeRepoConfig(t, repo, "stores: [")
	wt := filepath.Join(repo, "gone")
	wtID := registerWorktree(t, st, repo, wt)
	repoID, err := st.Store.LookupRepoID(t.Context(), repo)
	if err != nil {
		t.Fatal(err)
	}

	if err := teardownOrphan(t.Context(), st, repo, wt); err != nil {
		t.Fatalf("a dormant orphan needs no config to be forgotten: %v", err)
	}
	assertRowDeleted(t, st, repoID, wtID, true)
}

func TestTeardownLeavesTheWorktreeWhenItsUsersCannotBeStopped(t *testing.T) {
	for _, setup := range []string{"dormant", "set up"} {
		t.Run(setup, func(t *testing.T) {
			st, repo, wtPath, wtID := newDormantWorktree(t, "on-use")
			if setup == "set up" {
				if err := st.Store.MarkWorktreeSetUp(t.Context(), wtID); err != nil {
					t.Fatal(err)
				}
			}
			stuck := errors.New("still in use")
			err := teardownWorktree(t.Context(), st, repo, wtPath, false, nil, func(context.Context) error {
				assertWorktreeState(t, st, wtID, store.StateTeardown)
				return stuck
			})
			if !errors.Is(err, stuck) {
				t.Fatalf("err = %v, want %v", err, stuck)
			}
			if _, err := os.Stat(wtPath); err != nil {
				t.Fatalf("the worktree was removed under its users: %v", err)
			}
			assertWorktreeState(t, st, wtID, store.StateError)
		})
	}
}
