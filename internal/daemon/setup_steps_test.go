package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/prepare"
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
