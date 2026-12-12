package prepare

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/db/engineconn"
	"github.com/stubbedev/treeman/internal/gitcmd"
	"github.com/stubbedev/treeman/internal/gitenv"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/store"
)

func PurgeMainDatabases(ctx context.Context, cfg config.Config, repoRoot string, repoID int64, st *store.Store) (int, error) {
	return purgeMainDatabasesVia(ctx, cfg, repoRoot, repoID, st, engineconn.Connect)
}

func purgeMainDatabasesVia(
	ctx context.Context,
	cfg config.Config,
	repoRoot string,
	repoID int64,
	st *store.Store,
	connect connectFunc,
) (int, error) {
	branches, err := gitcmd.LocalBranches(ctx, repoRoot)
	if err != nil {
		return 0, fmt.Errorf("purge main databases of %s: %w", repoRoot, err)
	}
	if current := gitenv.DetectBranch(ctx, repoRoot); current != "" {
		branches[current] = struct{}{}
	}
	config.ApplyMainWorktreeOverlay(&cfg)

	b := newBatchTeardown(&cfg, repoID, 0, st, connect)
	defer b.close()

	purged := 0
	var errs []error
	for _, branch := range slices.Sorted(maps.Keys(branches)) {
		sl := slug.ForMain(repoRoot, branch).Value
		if err := b.slug(ctx, sl); err != nil {
			errs = append(errs, fmt.Errorf("purge main databases of %s branch %s (slug %s): %w", repoRoot, branch, sl, err))
			continue
		}
		purged++
	}
	return purged, errors.Join(errs...)
}
