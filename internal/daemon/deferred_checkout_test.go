package daemon

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/git_env"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/worktree"
	"github.com/stubbedev/treeman/pkg/rpc"
)

const deferredTrackedFile = "app.txt"

func newDeferredCreate(t *testing.T) (st *State, repo string) {
	t.Helper()
	st, repo, _, _ = newDormantWorktree(t, "on-use")
	if err := os.WriteFile(filepath.Join(repo, deferredTrackedFile), []byte("tracked\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "add", deferredTrackedFile)
	gitRun(t, repo, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "-m", "app")
	return st, repo
}

func TestDeferredCreateAnswersThenChecksOutAndSetsUp(t *testing.T) {
	st, repo := newDeferredCreate(t)
	out, err := runTaskWorktreeCreate(t.Context(), st,
		rpc.WorktreeCreateArgs{Branch: "second", NoFetch: true, Setup: true, DeferCheckout: true}.Task(repo, nil))
	if err != nil {
		t.Fatal(err)
	}
	var res worktree.CreateResult
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatal(err)
	}
	if res.Status != worktree.CreatedQueued {
		t.Fatalf("status = %q, want %q", res.Status, worktree.CreatedQueued)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		setUp, err := st.Store.WorktreeSetUp(t.Context(), res.WorktreeID)
		if err != nil {
			t.Fatal(err)
		}
		if setUp && !st.IsFinalizeInFlight(res.WtPath) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the deferred create was never set up")
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, file := range []string{deferredTrackedFile, dormantHookWitness} {
		if _, err := os.Stat(filepath.Join(res.WtPath, file)); err != nil {
			t.Fatalf("%s missing after setup: %v", file, err)
		}
	}
	assertWorktreeState(t, st, res.WorktreeID, store.StateReady)
}

func deferCheckout(t *testing.T, st *State, repo string) (createTailRun, int64) {
	t.Helper()
	req := worktree.CreateRequest{RepoRoot: repo, Branch: "second", NoFetch: true, DeferCheckout: true}
	res, tail, err := worktree.CreateInStore(t.Context(), req, st.Store, nil)
	if err != nil {
		t.Fatal(err)
	}
	return createTailRun{st: st, tail: tail, req: req, wtPath: res.WtPath}, res.WorktreeID
}

func TestFinalizeFinishesACheckoutTheDaemonWasStoppedIn(t *testing.T) {
	st, repo := newDeferredCreate(t)
	run, wtID := deferCheckout(t, st, repo)
	if err := FinalizeWorktree(t.Context(), st, repo, run.wtPath, nil, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(run.wtPath, deferredTrackedFile)); err != nil {
		t.Fatalf("finalize left the checkout pending: %v", err)
	}
	assertWorktreeState(t, st, wtID, store.StateDormant)
}

func TestAFailedCheckoutIsRetriedBeforeTheBaseIsRefreshed(t *testing.T) {
	st, repo := newDeferredCreate(t)
	gitRun(t, repo, "remote", "add", "origin", repo)
	gitRun(t, repo, "fetch", "-q", "origin")
	run, wtID := deferCheckout(t, st, repo)
	run.tail.Refresh = &worktree.BaseRefresh{Remote: "main", Seed: gitOut(t, run.wtPath, "rev-parse", "HEAD")}
	gitRun(t, repo, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "upstream moved on")

	gitDir, err := git_env.GitDir(run.wtPath)
	if err != nil {
		t.Fatal(err)
	}
	blocker := filepath.Join(gitDir, git_env.IndexLock)
	if err := os.MkdirAll(filepath.Join(blocker, "held"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := run.claimed(t.Context())(); err == nil {
		t.Fatal("a checkout that cannot take the index lock reported success")
	}
	assertWorktreeState(t, st, wtID, store.StateError)
	if err := os.RemoveAll(blocker); err != nil {
		t.Fatal(err)
	}
	if err := FinalizeWorktree(t.Context(), st, repo, run.wtPath, nil, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(run.wtPath, deferredTrackedFile)); err != nil {
		t.Fatalf("the retried finalize did not check the files out: %v", err)
	}
}

func TestTeardownPreemptsADeferredCheckout(t *testing.T) {
	st, repo := newDeferredCreate(t)
	run, _ := deferCheckout(t, st, repo)
	tail := run.claimed(t.Context())
	if !st.CancelFinalize(run.wtPath) {
		t.Fatal("a pending checkout holds no finalize claim, so a teardown would not wait for it")
	}
	if err := tail(); err != nil {
		t.Fatalf("a preempted create is a clean stop, got %v", err)
	}
	if st.IsFinalizeInFlight(run.wtPath) {
		t.Fatal("the claim outlived the preempted checkout")
	}
	if _, err := os.Stat(filepath.Join(run.wtPath, deferredTrackedFile)); err == nil {
		t.Fatal("the preempted checkout still wrote files")
	}
}
