package snapshot

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/stubbedev/treeman/internal/config"
	dbmysql "github.com/stubbedev/treeman/internal/db/mysql"
)

func FootprintSummary(ctx context.Context, cfg *config.Config) (string, error) {
	conns, connErr := cfg.MysqlConnections()
	servers, err := dbmysql.ConnectServers(ctx, conns)
	errs := []error{connErr, err}
	var parts []string
	for _, drv := range servers {
		fps, err := drv.Footprint(ctx)
		_ = drv.Close()
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, f := range fps {
			parts = append(parts, fmt.Sprintf("mysql %s %s: %d schema(s), %d table(s), %.1f MiB on disk",
				drv.Addr(), f.Kind, f.Schemas, f.Tables, float64(f.Bytes)/(1<<20)))
		}
	}
	return strings.Join(parts, "; "), errors.Join(errs...)
}
