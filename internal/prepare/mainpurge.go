package prepare

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/db/engine_conn"
	"github.com/stubbedev/treeman/internal/git_cmd"
	"github.com/stubbedev/treeman/internal/git_env"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/store"
)

func PurgeMainDatabases(
	ctx context.Context,
	cfg config.Config,
	repoRoot string,
	repoID int64,
	st *store.Store,
	slots *CloneSlots,
) (int, error) {
	return purgeMainDatabasesVia(ctx, cfg, repoRoot, repoID, st, engine_conn.Connect, slots)
}

func purgeMainDatabasesVia(
	ctx context.Context,
	cfg config.Config,
	repoRoot string,
	repoID int64,
	st *store.Store,
	connect connectFunc,
	slots *CloneSlots,
) (int, error) {
	branches, err := git_cmd.LocalBranches(ctx, repoRoot)
	if err != nil {
		return 0, fmt.Errorf("purge main databases of %s: %w", repoRoot, err)
	}
	if current := git_env.DetectBranch(ctx, repoRoot); current != "" {
		branches[current] = struct{}{}
	}
	cfg = cfg.ForMain()

	sorted := slices.Sorted(maps.Keys(branches))
	targets := make([]batchSlug, 0, len(sorted))
	for _, branch := range sorted {
		sl := slug.ForMain(repoRoot, branch).Value
		targets = append(targets, batchSlug{
			slug: sl,
			desc: fmt.Sprintf("purge main databases of %s branch %s (slug %s)", repoRoot, branch, sl),
		})
	}
	return newBatchTeardown(&cfg, repoID, 0, repoRoot, st, connect, slots).run(ctx, targets)
}
