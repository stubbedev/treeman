package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/stubbedev/treeman/internal/config"
	dbmysql "github.com/stubbedev/treeman/internal/db/mysql"
	"github.com/stubbedev/treeman/internal/resolve"
	"github.com/stubbedev/treeman/internal/snapshot"
)

func ReapRestoreStages(ctx context.Context, st *State) {
	dropped, err := snapshot.ReapRestoreStages(ctx, st.Store, func(ctx context.Context) ([]*dbmysql.Driver, error) {
		return connectMySQLServers(ctx, st)
	}, time.Now())
	if err != nil {
		slog.Warn("reap restore stages", "err", err)
	}
	if len(dropped) > 0 {
		slog.Info("reaped leftover restore stages", "schemas", dropped)
	}
}

func connectMySQLServers(ctx context.Context, st *State) ([]*dbmysql.Driver, error) {
	paths, err := st.Store.ListRepoPaths(ctx)
	if err != nil {
		return nil, fmt.Errorf("list the registered repos: %w", err)
	}
	var conns []config.MysqlConn
	var errs []error
	for _, p := range paths {
		cfg, err := resolve.LoadResolved(p)
		if err != nil {
			errs = append(errs, fmt.Errorf("load the config of %s: %w", p, err))
			continue
		}
		cs, err := cfg.MysqlConnections()
		if err != nil {
			errs = append(errs, fmt.Errorf("resolve the mysql connections of %s: %w", p, err))
		}
		conns = append(conns, cs...)
	}
	servers, err := dbmysql.ConnectServers(ctx, conns)
	return servers, errors.Join(append(errs, err)...)
}
