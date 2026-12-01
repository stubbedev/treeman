package daemon

import (
	"context"
	"log/slog"
	"time"

	"github.com/stubbedev/treeman/internal/config"
	dbmysql "github.com/stubbedev/treeman/internal/db/mysql"
	"github.com/stubbedev/treeman/internal/resolve"
)

func ReapRestoreStages(ctx context.Context, st *State) {
	paths, err := st.Store.ListRepoPaths(ctx)
	if err != nil {
		slog.Warn("reap restore stages: list the registered repos", "err", err)
		return
	}
	var conns []config.MysqlConn
	for _, p := range paths {
		cfg, err := resolve.LoadResolved(p)
		if err != nil {
			slog.Warn("reap restore stages: load the repo config", "repo", p, "err", err)
			continue
		}
		cs, err := cfg.MysqlConnections()
		if err != nil {
			slog.Warn("reap restore stages", "repo", p, "err", err)
		}
		conns = append(conns, cs...)
	}
	servers, err := dbmysql.ConnectServers(ctx, conns)
	if err != nil {
		slog.Warn("reap restore stages", "err", err)
	}
	for _, drv := range servers {
		dropped, err := drv.ReapRestoreStages(ctx, time.Now())
		switch {
		case err != nil:
			slog.Warn("reap restore stages", "server", drv.Addr(), "err", err)
		case len(dropped) > 0:
			slog.Info("reaped leftover restore stages", "server", drv.Addr(), "schemas", dropped)
		}
		_ = drv.Close()
	}
}
