package daemon

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/hooks"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/pkg/rpc"
)

func holdWorktreePrepare(t *testing.T, st *State, wtPath string) func() {
	t.Helper()
	locked, release := make(chan struct{}), make(chan struct{})
	go st.withWorktreePrepare(wtPath, func() {
		close(locked)
		<-release
	})
	<-locked
	unlock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unlock)
	return unlock
}

func assertAbsentWhileHeld(t *testing.T, path string) {
	t.Helper()
	time.Sleep(300 * time.Millisecond)
	if _, err := os.Stat(path); err == nil {
		t.Fatalf("%s ran while engine prepare was still holding the worktree", filepath.Base(path))
	}
}

func hookRunPhases(ctx context.Context, t *testing.T, st *store.Store, wtID int64) []string {
	t.Helper()
	runs, err := st.QueryHookRuns(ctx, wtID, 0)
	if err != nil {
		t.Fatal(err)
	}
	phases := make([]string, len(runs))
	for i, r := range runs {
		phases[len(runs)-1-i] = r.Phase
	}
	return phases
}

func newHookRepo(t *testing.T, hooksYAML string) (repo, wt string) {
	t.Helper()
	requireGitAutofetch(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("TREEMAN_CONFIG", "")
	repo = filepath.Join(t.TempDir(), "repo")
	gitRun(t, "", "init", "-q", "-b", "main", repo)
	gitRun(t, repo, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "init")
	cfg := "auto_fetch:\n  enabled: false\nworktrees:\n  setup: on-create\nhooks:\n" + hooksYAML
	if err := os.WriteFile(filepath.Join(repo, ".treeman.yaml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	wt = filepath.Join(repo, ".worktrees", "feat")
	gitRun(t, repo, "worktree", "add", "-q", "-b", "feat", wt)
	return repo, wt
}

func TestCheckoutActionsRunOnlyAfterPrepareCompletes(t *testing.T) {
	st, cleanup := setup(t)
	defer cleanup()
	ctx := context.Background()
	repo, root := t.TempDir(), t.TempDir()
	repoID, err := st.Store.EnsureRepo(ctx, repo, "repo")
	if err != nil {
		t.Fatal(err)
	}
	wtID, err := st.Store.EnsureWorktree(ctx, repoID, root, "slug", "feature")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		Stores: map[string]config.StoreConfig{"mysql": {Engine: "mysql", Name: "db_{slug}"}},
		Hooks: config.HooksConfig{
			OnCreateBeforeEngines: []config.Action{{Run: []string{"touch before-ran"}}},
			OnCreateAfterEngines:  []config.Action{{Run: []string{"touch after-ran"}}},
			OnCheckout:            []config.Action{{Run: []string{"test -f after-ran && touch checkout-ran"}}},
		},
	}
	release := holdWorktreePrepare(t, st, root)
	done := make(chan error, 1)
	go func() {
		var progress finalizeProgress
		_, err := runFinalizeSetupPipeline(st.leaseFinalize(ctx, root), st, &cfg, repo, root,
			slug.Slug{Value: "slug"}, false, repoID, wtID, nil, false,
			[]hooks.Trigger{hooks.Checkout}, &progress)
		done <- err
	}()
	waitForFile(t, filepath.Join(root, "before-ran"))
	assertAbsentWhileHeld(t, filepath.Join(root, "checkout-ran"))
	release()
	if err := <-done; err != nil {
		t.Fatalf("pipeline: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "checkout-ran")); err != nil {
		t.Fatalf("checkout actions did not run after prepare and create-after-engines: %v", err)
	}
	want := []string{hooks.CreateBeforeEngines.String(), hooks.CreateAfterEngines.String(), hooks.Checkout.String()}
	if got := hookRunPhases(ctx, t, st.Store, wtID); !slices.Equal(got, want) {
		t.Fatalf("hook runs %v, want %v", got, want)
	}
}

func TestOnlyHeadTriggeredFinalizeFiresCheckout(t *testing.T) {
	repo, wt := newHookRepo(t, "  checkout:\n    - run: echo fired >> checkout-fired\n")
	st := newTestState(t)
	ctx := t.Context()
	witness := filepath.Join(wt, "checkout-fired")

	if err := FinalizeWorktree(ctx, st, repo, wt, nil, false); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	if _, err := os.Stat(witness); err == nil {
		t.Fatal("a finalize that is not a branch switch fired the checkout actions")
	}

	if err := FinalizeWorktreeForHead(ctx, st, repo, wt, nil); err != nil {
		t.Fatalf("head finalize: %v", err)
	}
	if _, err := os.Stat(witness); err != nil {
		t.Fatalf("a branch-switch finalize did not fire the checkout actions: %v", err)
	}
	row, err := st.Store.LookupActiveWorktreeByPath(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	if got := hookRunPhases(ctx, t, st.Store, row.ID); len(got) == 0 || got[len(got)-1] != hooks.Checkout.String() {
		t.Fatalf("hook runs %v, want the checkout run recorded last", got)
	}
}

func TestDBResetFiresResetAfterEnginesOnceReseeded(t *testing.T) {
	repo, wt := newHookRepo(t,
		"  create-after-engines:\n    - run: touch after-ran\n"+
			"  reset-after-engines:\n    - run: test -f after-ran && echo fired >> reset-fired\n")
	st := newTestState(t)
	ctx := t.Context()
	witness := filepath.Join(wt, "reset-fired")
	if err := st.Store.MarkWorktreeSetUp(ctx, registerWorktree(t, st, repo, wt)); err != nil {
		t.Fatal(err)
	}

	release := holdWorktreePrepare(t, st, wt)
	done := make(chan error, 1)
	go func() {
		_, err := runTaskDBReset(ctx, st, rpc.Task{Type: rpc.TaskDBReset, RepoPath: repo, WorktreePath: wt})
		done <- err
	}()
	assertAbsentWhileHeld(t, witness)
	release()
	if err := <-done; err != nil {
		t.Fatalf("db reset: %v", err)
	}
	body, err := os.ReadFile(witness)
	if err != nil {
		t.Fatalf("db reset did not fire reset-after-engines after create-after-engines: %v", err)
	}
	if string(body) != "fired\n" {
		t.Fatalf("reset-after-engines ran %q, want exactly once", body)
	}
	row, err := st.Store.LookupActiveWorktreeByPath(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{hooks.CreateAfterEngines.String(), hooks.ResetAfterEngines.String()}
	if got := hookRunPhases(ctx, t, st.Store, row.ID); !slices.Equal(got, want) {
		t.Fatalf("hook runs %v, want %v", got, want)
	}
}

func TestAFailingCheckoutActionDoesNotFailTheFinalize(t *testing.T) {
	st, cleanup := setup(t)
	defer cleanup()
	ctx := context.Background()
	repo, root := t.TempDir(), t.TempDir()
	repoID, err := st.Store.EnsureRepo(ctx, repo, "repo")
	if err != nil {
		t.Fatal(err)
	}
	wtID, err := st.Store.EnsureWorktree(ctx, repoID, root, "slug", "feature")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		Hooks: config.HooksConfig{
			OnCheckout: []config.Action{{Run: []string{"exit 3"}}},
		},
	}
	var progress finalizeProgress
	done, err := runFinalizeSetupPipeline(st.leaseFinalize(ctx, root), st, &cfg, repo, root,
		slug.Slug{Value: "slug"}, false, repoID, wtID, nil, true,
		[]hooks.Trigger{hooks.Checkout}, &progress)
	if err != nil || done {
		t.Fatalf("pipeline = (done %v, %v), want it to carry on past a failing checkout action", done, err)
	}
	if got := hookRunPhases(ctx, t, st.Store, wtID); !slices.Contains(got, hooks.Checkout.String()) {
		t.Fatalf("hook runs %v, want the failing checkout run recorded", got)
	}
}

func TestFinalizeRecordsAfterEnginesFailureWithoutPrepare(t *testing.T) {
	repo, wt := newHookRepo(t, "  create-before-engines:\n    - run: \"true\"\n  create-after-engines:\n    - run: exit 4\n")
	st := newTestState(t)
	ctx := t.Context()

	if err := FinalizeWorktree(ctx, st, repo, wt, nil, true); err == nil {
		t.Fatal("a failing create-after-engines hook must fail the finalize")
	}
	row, err := st.Store.LookupActiveWorktreeByPath(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	failure, failed, err := st.Store.SetupFailure(ctx, row.ID)
	if err != nil {
		t.Fatal(err)
	}
	if failed {
		t.Fatalf("SetupFailure reported %+v, want none once the setup hooks finished", failure)
	}
	if failure.EventType != store.EvtWorktreeCreateError || failure.Phase != store.FinalizeEngines.EventPhase() {
		t.Fatalf(
			"latest lifecycle op = %+v, want %s in phase %q",
			failure,
			store.EvtWorktreeCreateError,
			store.FinalizeEngines.EventPhase(),
		)
	}
}
