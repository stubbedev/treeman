package daemon

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/worktree"
	"github.com/stubbedev/treeman/pkg/rpc"
)

const (
	dormantHookWitness = "hook-ran"
	dormantDBFile      = "data/feat.db"
)

func dormantTestConfig(setup string) string {
	return "auto_fetch:\n  enabled: false\n" +
		"worktrees:\n  setup: " + setup + "\n" +
		"setup:\n  deps:\n    run: touch " + dormantHookWitness + "\n" +
		"hooks:\n  checkout:\n    - run: touch " + dormantHookWitness + "\n" +
		"stores:\n  app:\n    engine: sqlite\n    name: data/{slug}.db\n" +
		"    migrate:\n      run: 'test -f " + dormantHookWitness + " && mkdir -p data && touch \"$TREEMAN_TARGET_DB\"'\n"
}

func newDormantWorktree(t *testing.T, setup string) (st *State, repo, wtPath string, wtID int64) {
	t.Helper()
	requireGitAutofetch(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("TREEMAN_CONFIG", "")
	st = newTestState(t)
	repo = filepath.Join(t.TempDir(), "repo")
	gitRun(t, "", "init", "-q", "-b", "main", repo)
	gitRun(t, repo, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "init")
	writeRepoConfig(t, repo, dormantTestConfig(setup))
	wtPath = filepath.Join(repo, ".worktrees", "feat")
	gitRun(t, repo, "worktree", "add", "-q", "-b", "feat", wtPath)
	return st, repo, wtPath, registerWorktree(t, st, repo, wtPath)
}

func assertSetupRan(t *testing.T, st *State, wtPath string, wtID int64, want bool) {
	t.Helper()
	for _, rel := range []string{dormantHookWitness, dormantDBFile} {
		_, err := os.Stat(filepath.Join(wtPath, rel))
		switch {
		case want && err != nil:
			t.Errorf("setup did not produce %s: %v", rel, err)
		case !want && !errors.Is(err, fs.ErrNotExist):
			t.Errorf("a checkout-only finalize produced %s (stat err %v)", rel, err)
		}
	}
	setUp, err := st.Store.WorktreeSetUp(t.Context(), wtID)
	if err != nil {
		t.Fatal(err)
	}
	if setUp != want {
		t.Errorf("WorktreeSetUp = %v, want %v", setUp, want)
	}
}

func assertWorktreeState(t *testing.T, st *State, wtID int64, want string) store.Event {
	t.Helper()
	st.Store.FlushEvents(t.Context())
	last, err := st.Store.LatestWorktreeStateEvent(t.Context(), wtID)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := store.DeriveWorktreeState(last); got != want {
		t.Fatalf("state = %q (%s: %s), want %q", got, last.EventType, last.Message, want)
	}
	return last
}

func TestFinalizeUnderOnUseLeavesTheWorktreeDormant(t *testing.T) {
	st, repo, wtPath, wtID := newDormantWorktree(t, "on-use")
	if err := FinalizeWorktree(t.Context(), st, repo, wtPath, nil, false); err != nil {
		t.Fatal(err)
	}
	assertSetupRan(t, st, wtPath, wtID, false)
	last := assertWorktreeState(t, st, wtID, store.StateDormant)
	if last.EventType != store.EvtWorktreeCreateDormant || last.Message != worktree.DormantMessage {
		t.Fatalf(
			"last lifecycle event = %s %q, want %s %q",
			last.EventType,
			last.Message,
			store.EvtWorktreeCreateDormant,
			worktree.DormantMessage,
		)
	}
	evs, err := st.Store.QueryEvents(t.Context(), store.EventFilter{
		WorktreeID: wtID,
		EventTypes: []string{store.EvtHooksStart, store.EvtPrepareStart},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 0 {
		t.Fatalf("a checkout-only finalize recorded hook or prepare events: %+v", evs)
	}
}

func TestFinalizeUnderOnCreateSetsTheWorktreeUp(t *testing.T) {
	st, repo, wtPath, wtID := newDormantWorktree(t, "on-create")
	if err := FinalizeWorktree(t.Context(), st, repo, wtPath, nil, false); err != nil {
		t.Fatal(err)
	}
	assertSetupRan(t, st, wtPath, wtID, true)
	assertWorktreeState(t, st, wtID, store.StateReady)
}

func TestCheckoutOnlyFinalizeTakesNoLifecycleSlot(t *testing.T) {
	st, repo, wtPath, wtID := newDormantWorktree(t, "on-use")
	st.lifecycleSlots = newLifecycleSlots(1)
	hold, err := st.lifecycleSlots.acquire(t.Context(), func() {})
	if err != nil {
		t.Fatal(err)
	}
	defer hold()
	done := make(chan error, 1)
	go func() { done <- FinalizeWorktree(t.Context(), st, repo, wtPath, nil, false) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a checkout-only finalize waited for a lifecycle slot")
	}
	assertWorktreeState(t, st, wtID, store.StateDormant)
}

func TestHeadFinalizeRunsSetupOnlyInASetUpWorktree(t *testing.T) {
	t.Run("dormant", func(t *testing.T) {
		st, repo, wtPath, wtID := newDormantWorktree(t, "on-use")
		if err := FinalizeWorktreeForHead(t.Context(), st, repo, wtPath, nil); err != nil {
			t.Fatal(err)
		}
		assertSetupRan(t, st, wtPath, wtID, false)
		assertWorktreeState(t, st, wtID, store.StateDormant)
	})
	t.Run("set up", func(t *testing.T) {
		st, repo, wtPath, wtID := newDormantWorktree(t, "on-use")
		if err := st.Store.MarkWorktreeSetUp(t.Context(), wtID); err != nil {
			t.Fatal(err)
		}
		if err := FinalizeWorktreeForHead(t.Context(), st, repo, wtPath, nil); err != nil {
			t.Fatal(err)
		}
		assertSetupRan(t, st, wtPath, wtID, true)
		assertWorktreeState(t, st, wtID, store.StateReady)
	})
}

func TestWatchRePrepareOfADormantWorktreeDoesNothing(t *testing.T) {
	st, repo, wtPath, wtID := newDormantWorktree(t, "on-create")
	if err := FinalizeWorktreeForWatch(t.Context(), st, repo, wtPath, "", nil); err != nil {
		t.Fatal(err)
	}
	assertSetupRan(t, st, wtPath, wtID, false)
	st.Store.FlushEvents(t.Context())
	evs, err := st.Store.QueryEvents(t.Context(), store.EventFilter{WorktreeID: wtID})
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 0 {
		t.Fatalf("a watch re-prepare of a dormant worktree recorded events: %+v", evs)
	}
}

func TestWaitedCreateReportsHowItsTailEnded(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup string
		now   bool
		want  worktree.CreateStatus
	}{
		{name: "on-use", setup: "on-use", want: worktree.CreatedDormant},
		{name: "on-use with --setup", setup: "on-use", now: true, want: worktree.CreatedReady},
		{name: "on-create", setup: "on-create", want: worktree.CreatedReady},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, repo, _, _ := newDormantWorktree(t, tc.setup)
			task := rpc.WorktreeCreateArgs{Branch: "second", NoFetch: true, Setup: tc.now, Wait: true}.Task(repo, nil)
			out, err := runTaskWorktreeCreate(t.Context(), st, task)
			if err != nil {
				t.Fatal(err)
			}
			var res worktree.CreateResult
			if err := json.Unmarshal(out, &res); err != nil {
				t.Fatal(err)
			}
			if res.Status != tc.want {
				t.Fatalf("create status = %q, want %q", res.Status, tc.want)
			}
			_, err = os.Stat(filepath.Join(res.WtPath, dormantHookWitness))
			if ranHooks := err == nil; ranHooks != (tc.want == worktree.CreatedReady) {
				t.Fatalf("setup ran = %v for a %q create (stat err %v)", ranHooks, tc.want, err)
			}
		})
	}
}
