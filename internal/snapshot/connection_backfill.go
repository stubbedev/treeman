package snapshot

import (
	"fmt"
	"slices"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/engine"
	"github.com/stubbedev/treeman/internal/store"
)

func OwningConnection(row store.ConnectionlessSnapshot, cfg *config.Config) (string, error) {
	fam, ok := engine.Canonical(row.Engine)
	if !ok {
		return "", fmt.Errorf("snapshot %s: unknown engine %q", row.Fingerprint, row.Engine)
	}
	var configured []string
	for _, d := range cfg.Databases {
		if f, ok := engine.Canonical(d.Engine); ok && f == fam && !slices.Contains(configured, d.Connection) {
			configured = append(configured, d.Connection)
		}
	}
	slices.Sort(configured)
	for _, c := range append([]string{""}, configured...) {
		key := New(row.Engine, row.EngineVersion, c, "", row.MigrationsHash, row.DumpHash, row.LockfileHashes)
		if key.Fingerprint() == row.Fingerprint {
			return c, nil
		}
	}
	switch len(configured) {
	case 1:
		return configured[0], nil
	case 0:
		return "", fmt.Errorf(
			"snapshot %s: its repo no longer configures a %s database, so the connection its template lives on is unknown",
			row.Fingerprint,
			row.Engine,
		)
	default:
		return "", fmt.Errorf("snapshot %s: its repo configures %s on the connections %q and its fingerprint matches none of them; "+
			"refusing to guess the server its template lives on", row.Fingerprint, row.Engine, configured)
	}
}
