package snapshot

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/stubbedev/treeman/internal/config"
	dbmysql "github.com/stubbedev/treeman/internal/db/mysql"
	"github.com/stubbedev/treeman/internal/db/restore_stage"
	"github.com/stubbedev/treeman/internal/engine"
	"github.com/stubbedev/treeman/internal/store"
)

type pendingStages interface {
	pendingLister
	ClaimPendingCreate(ctx context.Context, r store.PendingCreateRow, now time.Time) (release func(), ok bool, err error)
	ClearPendingCreate(ctx context.Context, p store.PendingCreate) error
}

func ReapRestoreStages(
	ctx context.Context,
	st pendingStages,
	connect func(context.Context) ([]*dbmysql.Driver, error),
	now time.Time,
) ([]string, error) {
	rows, err := st.ListPendingCreates(ctx, store.PendingRestoreStage)
	if err != nil {
		return nil, err
	}
	var errs []error
	var due []store.PendingCreate
	var stages []restore_stage.Stage
	var releases []func()
	defer func() {
		for _, release := range releases {
			release()
		}
	}()
	for _, r := range rows {
		if r.Engine != engine.FamilyMySQL {
			errs = append(errs, fmt.Errorf("pending restore stage %s names engine %s; only mysql restores stage", r.Name, r.Engine))
			continue
		}
		stage, err := restore_stage.Parse(r.Name)
		if err != nil {
			errs = append(errs, fmt.Errorf("pending restore stage: %w", err))
			continue
		}
		release, ok, err := st.ClaimPendingCreate(ctx, r, now)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !ok {
			continue
		}
		releases = append(releases, release)
		due = append(due, r.PendingCreate)
		stages = append(stages, stage)
	}
	if len(due) == 0 {
		return nil, errors.Join(errs...)
	}
	servers, err := connect(ctx)
	defer func() {
		for _, drv := range servers {
			_ = drv.Close()
		}
	}()
	everyServer := err == nil
	if err != nil {
		errs = append(errs, fmt.Errorf("connect the mysql servers: %w", err))
	}
	var dropped []string
	for _, drv := range servers {
		names, err := drv.DropRestoreStages(ctx, stages)
		if err != nil {
			everyServer = false
			errs = append(errs, fmt.Errorf("mysql %s: %w", drv.Addr(), err))
			continue
		}
		dropped = append(dropped, names...)
	}
	if everyServer {
		for _, p := range due {
			if err := st.ClearPendingCreate(ctx, p); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return dropped, errors.Join(errs...)
}

func SweepLegacyRestoreStages(ctx context.Context, cfg *config.Config, st pendingLister, now time.Time) ([]string, error) {
	rows, err := st.ListPendingCreates(ctx, store.PendingRestoreStage)
	if err != nil {
		return nil, err
	}
	keep := make(map[string]bool, len(rows))
	for _, r := range rows {
		keep[r.Name] = true
	}
	conns, err := cfg.MysqlConnections()
	if err != nil {
		return nil, fmt.Errorf("resolve the mysql connections: %w", err)
	}
	servers, err := dbmysql.ConnectServers(ctx, conns)
	defer func() {
		for _, drv := range servers {
			_ = drv.Close()
		}
	}()
	errs := []error{err}
	var dropped []string
	for _, drv := range servers {
		names, err := drv.SweepLegacyRestoreStages(ctx, keep, now)
		if err != nil {
			errs = append(errs, fmt.Errorf("mysql %s: %w", drv.Addr(), err))
		}
		dropped = append(dropped, names...)
	}
	return dropped, errors.Join(errs...)
}
