package prepare

import (
	"context"
	"fmt"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/db/engine_conn"
	"github.com/stubbedev/treeman/internal/engine"
)

// ProbeStores connects once to the engine of each listed store, the
// way prepare would, and returns the first failure. It does not wait
// for an engine that is still starting unless ctx asks for that
// (reachability.WithStartupWait).
func ProbeStores(ctx context.Context, cfg *config.Config, ids []string) error {
	for _, id := range ids {
		d, ok := cfg.Stores[id]
		if !ok {
			return fmt.Errorf("probe stores.%s: the config declares no such store", id)
		}
		fam, ok := engine.Canonical(d.Engine)
		if !ok {
			return fmt.Errorf("probe stores.%s: unknown engine %q", id, d.Engine)
		}
		conn, configured, err := engine_conn.Connect(ctx, cfg, fam, d.Connection)
		if err != nil {
			return fmt.Errorf("probe stores.%s (%s): %w", id, d.Engine, err)
		}
		if configured {
			_ = conn.Close()
		}
	}
	return nil
}
