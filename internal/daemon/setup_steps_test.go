package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/fs_clone"
	"github.com/stubbedev/treeman/internal/hooks"
	"github.com/stubbedev/treeman/internal/prepare"
	"github.com/stubbedev/treeman/internal/run_id"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/store"
)

func TestFinalizePipelineRunsSetupThenPrepareThenReady(t *testing.T) {
	st, cleanup := setup(t)
	defer cleanup()
	ctx := context.Background()
	repoRoot, wtRoot := t.TempDir(), t.TempDir()
	repoID, err := st.Store.EnsureRepo(ctx, repoRoot, "repo")
	if err != nil {
		t.Fatal(err)
	}
	wtID, err := st.Store.EnsureWorktree(ctx, repoID, wtRoot, "slug", "feature")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		Setup: map[string]config.SetupStep{
			"deps": {Action: config.Action{Run: []string{"echo setup >> order"}}},
		},
		Stores: map[string]config.StoreConfig{
			"app": {
				Engine: "sqlite",
				Name:   "data/app_{slug}.db",
				Migrate: &config.Step{
					Run: "mkdir -p data && touch data/app_slug.db && echo prepare >> order",
				},
			},
		},
		Hooks: config.HooksConfig{
			OnReady: []config.Action{{Run: []string{"echo ready >> order"}}},
		},
	}
	var progress finalizeProgress
	if _, err := runFinalizeSetupPipeline(st.leaseFinalize(ctx, wtRoot), st, &cfg, repoRoot, wtRoot,
		slug.Slug{Value: "slug"}, false, repoID, wtID, nil, false, nil, &progress); err != nil {
		t.Fatalf("pipeline: %v", err)
	}
	body, err := os.ReadFile(filepath.Join(wtRoot, "order"))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Fields(string(body)), []string{"setup", "prepare", "ready"}; !slices.Equal(got, want) {
		t.Fatalf("pipeline order = %v, want %v", got, want)
	}
}

func TestFinalizeSetupStepFailureRecordsSetupPhaseAndGatesPrepare(t *testing.T) {
	repo, wt := newHookRepoWithConfig(t, `setup:
  deps:
    run: exit 5
stores:
  app:
    engine: sqlite
    name: data/app_{slug}.db
    migrate:
      run: mkdir -p data && touch migrated
`)
	st := newTestState(t)
	ctx := t.Context()
	if err := FinalizeWorktree(ctx, st, repo, wt, nil, false); err == nil {
		t.Fatal("a failing setup step must fail the finalize")
	}
	row, err := st.Store.LookupActiveWorktreeByPath(ctx, wt)
	if err != nil {
		t.Fatal(err)
	}
	failure, failed, err := st.Store.SetupFailure(ctx, row.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !failed || failure.EventType != store.EvtWorktreeCreateError || failure.Phase != store.PhaseSetup {
		t.Fatalf("setup failure = failed %v %+v, want worktree:create:error in phase %q", failed, failure, store.PhaseSetup)
	}
	cfg := config.Config{Stores: map[string]config.StoreConfig{
		"app": {
			Engine:  "sqlite",
			Name:    "data/app_{slug}.db",
			Migrate: &config.Step{Run: "mkdir -p data && touch migrated"},
		},
	}}
	_, err = prepare.Run(ctx, &cfg, wt, slug.Slug{Value: row.Slug, Source: slug.SourceTicket}, st.Store, row.RepoID, row.ID, nil)
	if _, ok := errors.AsType[*prepare.SetupIncompleteError](err); !ok {
		t.Fatalf("prepare after a failed setup = %v, want *prepare.SetupIncompleteError", err)
	}
	if _, err := os.Stat(filepath.Join(wt, "migrated")); err == nil {
		t.Fatal("prepare ran after a failed setup step")
	}
}

func newBranchSwitchRepo(t *testing.T) (repo, wt string) {
	t.Helper()
	requireGitAutofetch(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("TREEMAN_CONFIG", "")
	repo = filepath.Join(t.TempDir(), "repo")
	gitRun(t, "", "init", "-q", "-b", "main", repo)
	gitRun(t, repo, "config", "user.email", "t@t")
	gitRun(t, repo, "config", "user.name", "t")
	write := func(rel, body string) {
		t.Helper()
		path := filepath.Join(repo, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(".treeman.yaml", `auto_fetch:
  enabled: false
setup:
  composer:
    run: "mkdir -p vendor && echo composer >> runs.txt"
    inputs: [composer.lock]
    outputs: [vendor]
  node:
    run: "mkdir -p node_modules && echo node >> runs.txt"
    inputs: [package-lock.json]
    outputs: [node_modules]
`)
	write("composer.lock", "c1\n")
	write("package-lock.json", "n1\n")
	gitRun(t, repo, "add", ".")
	gitRun(t, repo, "commit", "-q", "-m", "initial")
	gitRun(t, repo, "checkout", "-q", "-b", "node-change")
	write("package-lock.json", "n2\n")
	gitRun(t, repo, "commit", "-q", "-am", "change node lockfile")
	gitRun(t, repo, "checkout", "-q", "main")
	gitRun(t, repo, "branch", "identical", "main")
	wt = filepath.Join(repo, ".worktrees", "same")
	gitRun(t, repo, "worktree", "add", "-q", "-b", "same", wt, "main")
	return repo, wt
}

func setupRuns(t *testing.T, wt string) []string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(wt, "runs.txt"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return slices.Sorted(slices.Values(strings.Fields(string(body))))
}

func TestBranchSwitchRunsOnlySetupStepsWhoseLockfilesChanged(t *testing.T) {
	requireGitAutofetch(t)
	repo, wt := newBranchSwitchRepo(t)
	st := newTestState(t)
	ctx := t.Context()
	env := map[string]string{"PATH": os.Getenv("PATH")}
	if err := SetUpWorktree(ctx, st, repo, wt, env, false); err != nil {
		t.Fatal(err)
	}
	if got := setupRuns(t, wt); !slices.Equal(got, []string{"composer", "node"}) {
		t.Fatalf("initial setup runs = %v, want composer and node", got)
	}
	gitRun(t, wt, "checkout", "-q", "identical")
	if err := FinalizeWorktreeForHead(ctx, st, repo, wt, env); err != nil {
		t.Fatal(err)
	}
	if got := setupRuns(t, wt); !slices.Equal(got, []string{"composer", "node"}) {
		t.Fatalf("identical lockfiles ran setup: %v", got)
	}
	gitRun(t, wt, "checkout", "-q", "node-change")
	if err := FinalizeWorktreeForHead(ctx, st, repo, wt, env); err != nil {
		t.Fatal(err)
	}
	if got := setupRuns(t, wt); !slices.Equal(got, []string{"composer", "node", "node"}) {
		t.Fatalf("only the changed lockfile's step should run, got %v", got)
	}
	if err := ForceSetUpWorktree(ctx, st, repo, wt, env, false); err != nil {
		t.Fatal(err)
	}
	if got := setupRuns(t, wt); !slices.Equal(got, []string{"composer", "composer", "node", "node", "node"}) {
		t.Fatalf("force setup runs = %v, want every step again", got)
	}
	if err := SetUpWorktree(ctx, st, repo, wt, env, false); err != nil {
		t.Fatal(err)
	}
	if got := setupRuns(t, wt); len(got) != 5 {
		t.Fatalf("unchanged finalize re-ran steps: %v", got)
	}
}

func TestHookSummaryRecordsASetupRunThatExecutedAStep(t *testing.T) {
	repo, wt := newHookRepoWithConfig(t, "setup:\n  deps:\n    run: \"true\"\n")
	st := newTestState(t)
	ctx := t.Context()
	summary := &hooks.Summary{}
	ctx = context.WithValue(ctx, hookSummaryKey{}, summary)
	ctx = run_id.With(ctx, "run12345")
	row, err := st.Store.EnsureRepo(ctx, repo, "repo")
	if err != nil {
		t.Fatal(err)
	}
	wtID, err := st.Store.EnsureWorktree(ctx, row, wt, "feat", "feat")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{Setup: map[string]config.SetupStep{
		"deps": {Action: config.Action{Run: []string{"true"}}},
	}}
	var progress finalizeProgress
	if _, err := runFinalizeSetupPipeline(st.leaseFinalize(ctx, wt), st, &cfg, repo, wt,
		slug.Slug{Value: "feat"}, false, row, wtID, nil, false, nil, &progress); err != nil {
		t.Fatal(err)
	}
	if !summary.SetupRan {
		t.Fatal("summary did not record that the setup run executed a step")
	}
}

func TestFinalizeSeedsSetupOutputsFromSiblingWorktree(t *testing.T) {
	requireGitAutofetch(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("TREEMAN_CONFIG", "")
	repo := filepath.Join(t.TempDir(), "repo")
	gitRun(t, "", "init", "-q", "-b", "main", repo)
	gitRun(t, repo, "config", "user.email", "t@t")
	gitRun(t, repo, "config", "user.name", "t")
	write := func(rel, body string) {
		t.Helper()
		path := filepath.Join(repo, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(".treeman.yaml", `auto_fetch:
  enabled: false
setup:
  composer:
    run: "mkdir -p vendor && echo seed > vendor/seed.txt && echo run >> runs.txt"
    inputs: [composer.lock]
    outputs: [vendor]
`)
	write("composer.lock", "c1\n")
	gitRun(t, repo, "add", ".")
	gitRun(t, repo, "commit", "-q", "-m", "initial")
	donor := filepath.Join(repo, ".worktrees", "donor")
	target := filepath.Join(repo, ".worktrees", "target")
	gitRun(t, repo, "worktree", "add", "-q", "-b", "donor-branch", donor, "main")
	gitRun(t, repo, "worktree", "add", "-q", "-b", "target-branch", target, "main")
	if !fs_clone.Supported(donor, target) {
		t.Skip("filesystem does not support reflinks between worktrees")
	}
	st := newTestState(t)
	ctx := t.Context()
	env := map[string]string{"PATH": os.Getenv("PATH")}
	if err := SetUpWorktree(ctx, st, repo, donor, env, false); err != nil {
		t.Fatal(err)
	}
	if err := SetUpWorktree(ctx, st, repo, target, env, false); err != nil {
		t.Fatal(err)
	}
	if got := setupRuns(t, target); !slices.Equal(got, []string{"run"}) {
		t.Fatalf("target runs = %v, want the step to have run once", got)
	}
	body, err := os.ReadFile(filepath.Join(target, "vendor", "seed.txt"))
	if err != nil {
		t.Fatalf("target did not receive the seeded output: %v", err)
	}
	if strings.TrimSpace(string(body)) != "seed" {
		t.Fatalf("seeded output = %q, want seed", body)
	}
	row, err := st.Store.LookupActiveWorktreeByPath(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	evs, err := st.Store.QueryEvents(ctx, store.EventFilter{
		WorktreeID: row.ID,
		EventTypes: []string{store.EvtSetupSeed},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 1 {
		t.Fatalf("setup:seed events = %d, want 1", len(evs))
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(evs[0].PayloadJSON), &payload); err != nil {
		t.Fatal(err)
	}
	if payload["exact"] != true || payload["donor"] != donor || payload["step"] != "composer" {
		t.Fatalf("setup:seed payload = %v, want exact donor=%s step=composer", payload, donor)
	}
}

func TestFinalizeSeedErrorWarnsAndRunsStepCold(t *testing.T) {
	st := newTestState(t)
	ctx := context.Background()
	repoRoot, wtRoot := t.TempDir(), t.TempDir()
	repoID, err := st.Store.EnsureRepo(ctx, repoRoot, "repo")
	if err != nil {
		t.Fatal(err)
	}
	wtID, err := st.Store.EnsureWorktree(ctx, repoID, wtRoot, "slug", "feature")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		Setup: map[string]config.SetupStep{
			"deps": {
				Action:  config.Action{Run: []string{"touch ran"}},
				Outputs: []string{"../outside"},
			},
		},
	}
	var progress finalizeProgress
	if _, err := runFinalizeSetupPipeline(st.leaseFinalize(ctx, wtRoot), st, &cfg, repoRoot, wtRoot,
		slug.Slug{Value: "slug"}, false, repoID, wtID, nil, true, nil, &progress); err != nil {
		t.Fatalf("a seeding error must not fail the finalize: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wtRoot, "ran")); err != nil {
		t.Fatalf("the setup step did not run after the seeding error: %v", err)
	}
}
