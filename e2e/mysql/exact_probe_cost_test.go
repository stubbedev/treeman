//go:build e2e

package mysql_e2e

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/config"
	dbmysql "github.com/stubbedev/treeman/internal/db/mysql"
	"github.com/stubbedev/treeman/internal/engine"
	"github.com/stubbedev/treeman/internal/prepare"
	"github.com/stubbedev/treeman/internal/snapshot"
	"github.com/stubbedev/treeman/internal/store"
)

func createSchemas(ctx context.Context, t *testing.T, admin *dbmysql.Driver, names ...string) {
	t.Helper()
	for _, n := range names {
		t.Cleanup(func() { _ = admin.DropDatabase(context.Background(), n) })
		if _, err := admin.DB.ExecContext(ctx, "CREATE DATABASE IF NOT EXISTS `"+n+"`"); err != nil {
			t.Fatalf("create %s: %v", n, err)
		}
	}
}

func schemaExists(ctx context.Context, t *testing.T, admin *dbmysql.Driver, name string) bool {
	t.Helper()
	ok, err := admin.DatabaseExists(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

func TestExactNameProbesDoNotGrowWithUnrelatedSchemas(t *testing.T) {
	waitMySQL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	admin, err := dbmysql.Connect(ctx, *buildConfig().Connections.Mysql)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "treeman.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	conn := meteredConn(ctx, t, admin, "tm_probe_meter")
	cfg := &config.Config{
		Connections: config.ConnectionsConfig{Mysql: &conn},
		Databases:   []config.DatabaseConfig{{Engine: "mysql", NameTemplate: "tm_probe_{slug}", BranchScoped: true}},
	}

	const counted, orphan, evicted, durable = "_tm_0123456789ab0001", "_tm_0123456789ab0002", "_tm_0123456789ab0003", "_tmbs_0123456789ab0004"
	createSchemas(ctx, t, admin, counted, snapshot.SpareName(counted, 1), snapshot.SpareName(counted, 3),
		snapshot.SpareName(counted, int(config.MaxPrewarm)+1), orphan, snapshot.SpareName(orphan, 2))

	countedRow := []store.SnapshotEvictionCandidate{{Engine: "mysql", TemplateName: counted}}
	counts, err := snapshot.SpareCounts(ctx, cfg, countedRow)
	if err != nil || counts[counted] != 2 {
		t.Fatalf("SpareCounts = %v, %v; want the 2 spares inside the pool's slot range", counts, err)
	}

	if err := st.RecordPendingCreate(ctx, store.PendingCreate{Kind: store.PendingTemplate, Engine: engine.FamilyMySQL, Name: orphan}); err != nil {
		t.Fatal(err)
	}
	audit, err := snapshot.FindOrphans(ctx, cfg, st)
	if err != nil || len(audit.Orphans) != 1 || audit.Orphans[0].Name != orphan || len(audit.Orphans[0].Spares) != 1 {
		t.Fatalf("FindOrphans = %+v, %v; want the pending template with its spare", audit, err)
	}

	evict := func() {
		createSchemas(ctx, t, admin, evicted, snapshot.SpareName(evicted, 1), snapshot.SpareName(evicted, 2))
	}
	evictedRow := store.SnapshotEvictionCandidate{Engine: "mysql", TemplateName: evicted}
	evict()
	if err := snapshot.DropTemplate(ctx, cfg, evictedRow); err != nil {
		t.Fatal(err)
	}
	if schemaExists(ctx, t, admin, snapshot.SpareName(evicted, 2)) {
		t.Fatal("evicting a template left its spare behind")
	}

	strand := func() {
		createSchemas(ctx, t, admin, durable)
		if err := st.RecordPendingCreate(ctx, store.PendingCreate{Kind: store.PendingDurable, Engine: engine.FamilyMySQL, Name: durable}); err != nil {
			t.Fatal(err)
		}
	}
	afterGrace := func() time.Time { return time.Now().Add(prepare.UntrackedGrace + time.Minute) }
	strand()
	prepare.ReapUntrackedDurables(ctx, cfg, st, 0, afterGrace())
	if schemaExists(ctx, t, admin, durable) {
		t.Fatal("the untracked-durable reaper left a stranded capture behind")
	}

	assertCostsDoNotGrowWithUnrelatedSchemas(ctx, t, admin,
		costMeasure{"SpareCounts", func() int64 {
			return stepsOfRun(ctx, t, admin, conn.User, func() {
				if _, err := snapshot.SpareCounts(ctx, cfg, countedRow); err != nil {
					t.Fatal(err)
				}
			})
		}},
		costMeasure{"FindOrphans", func() int64 {
			return stepsOfRun(ctx, t, admin, conn.User, func() {
				if _, err := snapshot.FindOrphans(ctx, cfg, st); err != nil {
					t.Fatal(err)
				}
			})
		}},
		costMeasure{"evicting a template with its spares", func() int64 {
			evict()
			return stepsOfRun(ctx, t, admin, conn.User, func() {
				if err := snapshot.DropTemplate(ctx, cfg, evictedRow); err != nil {
					t.Fatal(err)
				}
			})
		}},
		costMeasure{"ReapUntrackedDurables", func() int64 {
			strand()
			return stepsOfRun(ctx, t, admin, conn.User, func() {
				prepare.ReapUntrackedDurables(ctx, cfg, st, 0, afterGrace())
			})
		}},
	)
}
