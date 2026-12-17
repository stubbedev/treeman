//go:build e2e

package mysql_e2e

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stubbedev/treeman/e2e/harness"
	"github.com/stubbedev/treeman/internal/config"
	dbmysql "github.com/stubbedev/treeman/internal/db/mysql"
	"github.com/stubbedev/treeman/internal/db/restore_stage"
	"github.com/stubbedev/treeman/internal/engine"
	"github.com/stubbedev/treeman/internal/snapshot"
	"github.com/stubbedev/treeman/internal/store"
)

func recordStages(t *testing.T, drv *dbmysql.Driver) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "treeman.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	drv.RecordStagesIn(st.RestoreStageLedger(engine.FamilyMySQL))
	return st
}

func pendingStages(ctx context.Context, t *testing.T, st *store.Store) []string {
	t.Helper()
	rows, err := st.ListPendingCreates(ctx, store.PendingRestoreStage)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, len(rows))
	for i, r := range rows {
		names[i] = r.Name
	}
	return names
}

func TestRestoreKeepsTargetExistingWhileAClientRecreatesIt(t *testing.T) {
	waitMySQL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	admin, err := dbmysql.Connect(ctx, *buildConfig().Connections.Mysql)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	drv, err := dbmysql.Connect(ctx, *buildConfig().Connections.Mysql)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = drv.Close() }()
	st := recordStages(t, drv)

	const src, tpl, target = "tm_swap_src", "tm_swap_tpl", "tm_swap_target"
	t.Cleanup(func() {
		for _, n := range []string{src, tpl, target} {
			_ = admin.DropDatabase(context.Background(), n)
		}
	})
	for _, q := range []string{
		"DROP DATABASE IF EXISTS " + src, "CREATE DATABASE " + src,
		"CREATE TABLE " + src + ".parent (id INT PRIMARY KEY)",
		"CREATE TABLE " + src + ".child (id INT PRIMARY KEY, parent_id INT, FOREIGN KEY (parent_id) REFERENCES " + src + ".parent(id))",
		"CREATE TABLE " + src + ".audit (n INT)",
		"INSERT INTO " + src + ".parent VALUES (1)", "INSERT INTO " + src + ".child VALUES (1, 1)",
		"CREATE VIEW " + src + ".v AS SELECT id FROM " + src + ".child",
		"CREATE TRIGGER " + src + ".child_ai AFTER INSERT ON " + src + ".child FOR EACH ROW INSERT INTO audit VALUES (NEW.id)",
	} {
		if _, err := drv.DB.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := drv.SnapshotCreate(ctx, src, tpl); err != nil {
		t.Fatalf("snapshot create: %v", err)
	}
	if err := drv.SnapshotRestore(ctx, tpl, target); err != nil {
		t.Fatalf("first restore: %v", err)
	}

	var vanished atomic.Int64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			ok, err := drv.DatabaseExists(ctx, target)
			if err == nil && !ok {
				vanished.Add(1)
				_, _ = drv.DB.ExecContext(ctx, "CREATE DATABASE IF NOT EXISTS "+target)
			}
		}
	}()
	for i := range 10 {
		if err := drv.SnapshotRestoreStaged(ctx, tpl, target); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("restore %d: %v", i, err)
		}
	}
	close(stop)
	wg.Wait()
	if n := vanished.Load(); n > 0 {
		t.Fatalf("%s was observed missing %d times during restores", target, n)
	}

	db := openMySQL(t, "127.0.0.1:13306", target)
	defer db.Close()
	if _, err := db.ExecContext(ctx, "INSERT INTO child VALUES (2, 1)"); err != nil {
		t.Fatalf("insert through the restored FK: %v", err)
	}
	var audited, viewRows int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM audit").Scan(&audited); err != nil || audited != 1 {
		t.Fatalf("trigger in the restored target: audit rows=%d err=%v", audited, err)
	}
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM v").Scan(&viewRows); err != nil || viewRows != 2 {
		t.Fatalf("view in the restored target: rows=%d err=%v", viewRows, err)
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO child VALUES (3, 99)"); err == nil {
		t.Fatal("restored FK does not point at the target's parent table")
	}
	var refSchema string
	if err := db.QueryRowContext(ctx,
		`SELECT REFERENCED_TABLE_SCHEMA FROM information_schema.KEY_COLUMN_USAGE
		 WHERE TABLE_SCHEMA = ? AND TABLE_NAME = 'child' AND REFERENCED_TABLE_NAME IS NOT NULL`, target).Scan(&refSchema); err != nil || refSchema != target {
		t.Fatalf("child FK references schema %q (err %v), want %q", refSchema, err, target)
	}

	if err := drv.Close(); err != nil {
		t.Fatalf("close the restoring driver: %v", err)
	}
	left, err := admin.ListMatching(ctx, restore_stage.Prefix)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) > 0 {
		t.Fatalf("restore stages left behind after the driver drained its drops: %v", left)
	}
	if pending := pendingStages(ctx, t, st); len(pending) > 0 {
		t.Fatalf("restore stages still written ahead after their drops succeeded: %v", pending)
	}
}

func strandStage(ctx context.Context, t *testing.T, admin *dbmysql.Driver, st *store.Store, settle bool) restore_stage.Stage {
	t.Helper()
	stage := restore_stage.New(time.Now())
	release, err := st.RestoreStageLedger(engine.FamilyMySQL)(ctx, stage)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range stage.Names() {
		if err := admin.EnsureDB(ctx, n); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = admin.DropDatabase(context.Background(), n) })
	}
	if settle {
		release(ctx, false)
	} else {
		t.Cleanup(func() { release(context.Background(), false) })
	}
	return stage
}

func reapStagesOn(conn config.MysqlConn) func(context.Context) ([]*dbmysql.Driver, error) {
	return func(ctx context.Context) ([]*dbmysql.Driver, error) {
		drv, err := dbmysql.Connect(ctx, conn)
		if err != nil {
			return nil, err
		}
		return []*dbmysql.Driver{drv}, nil
	}
}

func TestReapRestoreStagesDropsOnlyStrandedWrittenAheadStages(t *testing.T) {
	waitMySQL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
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

	stranded := strandStage(ctx, t, admin, st, true)
	running := strandStage(ctx, t, admin, st, false)
	unrecorded := restore_stage.New(time.Now().Add(-48 * time.Hour))
	if err := admin.EnsureDB(ctx, unrecorded.Retired); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.DropDatabase(context.Background(), unrecorded.Retired) })

	afterLease := time.Now().Add(store.PendingCreateLease + time.Minute)
	dropped, err := snapshot.ReapRestoreStages(ctx, st, reapStagesOn(*buildConfig().Connections.Mysql), afterLease)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(dropped)
	if want := stranded.Names(); !slices.Equal(dropped, want) {
		t.Fatalf("reaped %v, want exactly the stranded stage's schemas %v", dropped, want)
	}
	for _, n := range append(running.Names(), unrecorded.Retired) {
		if ok, err := admin.DatabaseExists(ctx, n); err != nil || !ok {
			t.Fatalf("%s was reaped (err %v); a running restore's stage and an unrecorded schema are not the routine reaper's", n, err)
		}
	}
	if pending := pendingStages(ctx, t, st); !slices.Equal(pending, []string{running.Base()}) {
		t.Fatalf("pending stages after reaping = %v, want only the running %s", pending, running.Base())
	}
}

func TestReapRestoreStagesCostDoesNotGrowWithUnrelatedSchemas(t *testing.T) {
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
	conn := meteredConn(ctx, t, admin, "tm_stage_reaper")
	afterLease := func() time.Time { return time.Now().Add(store.PendingCreateLease + time.Minute) }
	assertCostDoesNotGrowWithUnrelatedSchemas(ctx, t, admin, "ReapRestoreStages", func() int64 {
		stranded := strandStage(ctx, t, admin, st, true)
		steps := stepsOfRun(ctx, t, admin, conn.User, func() {
			dropped, err := snapshot.ReapRestoreStages(ctx, st, reapStagesOn(conn), afterLease())
			if err != nil || len(dropped) != 2 {
				t.Fatalf("ReapRestoreStages = %v, %v; want the stranded stage %s dropped", dropped, err, stranded.Base())
			}
		})
		return steps
	})
}

func TestLegacySweepDropsOnlyOldUnrecordedStages(t *testing.T) {
	waitMySQL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	drv, err := dbmysql.Connect(ctx, *buildConfig().Connections.Mysql)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = drv.Close() })
	now := time.Now()
	old, young, pending := restore_stage.New(now.Add(-48*time.Hour)), restore_stage.New(now), restore_stage.New(now.Add(-48*time.Hour))
	for _, n := range []string{old.Incoming, young.Incoming, pending.Retired} {
		if err := drv.EnsureDB(ctx, n); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = drv.DropDatabase(context.Background(), n) })
	}
	dropped, err := drv.SweepLegacyRestoreStages(ctx, map[string]bool{pending.Base(): true}, now)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(dropped, old.Incoming) || slices.Contains(dropped, young.Incoming) || slices.Contains(dropped, pending.Retired) {
		t.Fatalf("swept %v, want the old unrecorded %s and neither the young %s nor the written-ahead %s",
			dropped, old.Incoming, young.Incoming, pending.Retired)
	}
}

func seedRestoreSource(ctx context.Context, t *testing.T, drv *dbmysql.Driver, src string, rows int) {
	t.Helper()
	stmts := []string{
		"DROP DATABASE IF EXISTS " + src, "CREATE DATABASE " + src,
		"CREATE TABLE " + src + ".filled (id INT PRIMARY KEY, n INT, doubled INT AS (n * 2) STORED)",
		"CREATE TABLE " + src + ".empty_a (id INT PRIMARY KEY)",
		"CREATE TABLE " + src + ".empty_b (id INT PRIMARY KEY, a_id INT, FOREIGN KEY (a_id) REFERENCES " + src + ".empty_a(id))",
		"CREATE VIEW " + src + ".v AS SELECT id, doubled FROM " + src + ".filled",
	}
	for i := 1; i <= rows; i++ {
		stmts = append(stmts, fmt.Sprintf("INSERT INTO %s.filled (id, n) VALUES (%d, %d)", src, i, i))
	}
	for _, q := range stmts {
		if _, err := drv.DB.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

func countRows(ctx context.Context, t *testing.T, drv *dbmysql.Driver, schema, table string) int {
	t.Helper()
	var n int
	if err := drv.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+schema+"."+table).Scan(&n); err != nil {
		t.Fatalf("count %s.%s: %v", schema, table, err)
	}
	return n
}

func TestStagedRestoreBuildsEveryTableAndFollowsARebuiltTemplate(t *testing.T) {
	waitMySQL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	drv, err := dbmysql.Connect(ctx, *buildConfig().Connections.Mysql)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = drv.Close() })
	recordStages(t, drv)
	const src, tpl, target = "tm_plan_src", "tm_plan_tpl", "tm_plan_target"
	t.Cleanup(func() {
		for _, n := range []string{src, tpl, target} {
			_ = drv.DropDatabase(context.Background(), n)
		}
	})
	_ = drv.DropDatabase(ctx, target)
	seedRestoreSource(ctx, t, drv, src, 3)
	if err := drv.SnapshotCreate(ctx, src, tpl); err != nil {
		t.Fatal(err)
	}

	if err := drv.SnapshotRestoreStaged(ctx, tpl, target); err != nil {
		t.Fatalf("restore into an absent target: %v", err)
	}
	if n := countRows(ctx, t, drv, target, "filled"); n != 3 {
		t.Fatalf("restored filled rows = %d, want 3", n)
	}
	if n := countRows(ctx, t, drv, target, "empty_a") + countRows(ctx, t, drv, target, "empty_b"); n != 0 {
		t.Fatalf("restored empty tables hold %d rows", n)
	}
	var doubled int
	if err := drv.DB.QueryRowContext(ctx, "SELECT doubled FROM "+target+".v WHERE id = 3").Scan(&doubled); err != nil || doubled != 6 {
		t.Fatalf("view over the generated column in the restored target = %d (err %v), want 6", doubled, err)
	}
	if _, err := drv.DB.ExecContext(ctx, "INSERT INTO "+target+".empty_b VALUES (1, 42)"); err == nil {
		t.Fatal("the restored foreign key of empty_b does not hold")
	}

	seedRestoreSource(ctx, t, drv, src, 5)
	if err := drv.SnapshotCreate(ctx, src, tpl); err != nil {
		t.Fatal(err)
	}
	if err := drv.SnapshotRestoreStaged(ctx, tpl, target); err != nil {
		t.Fatalf("restore over an existing target: %v", err)
	}
	if n := countRows(ctx, t, drv, target, "filled"); n != 5 {
		t.Fatalf("a restore after the template was rebuilt copied %d rows, want the rebuilt template's 5", n)
	}
}

func steppedRowsBy(ctx context.Context, t *testing.T, admin *dbmysql.Driver, user string) int64 {
	t.Helper()
	harness.WaitForReady(t, "sessions of "+user+" to end", time.Minute, func() error {
		var live int
		if err := admin.DB.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM performance_schema.threads WHERE PROCESSLIST_USER = ?`, user).Scan(&live); err != nil {
			return err
		}
		if live > 0 {
			return fmt.Errorf("%d sessions still open", live)
		}
		return nil
	})
	var n int64
	if err := admin.DB.QueryRowContext(ctx,
		`SELECT COALESCE(CAST(SUM(VARIABLE_VALUE) AS SIGNED), 0) FROM performance_schema.status_by_user
		 WHERE USER = ? AND VARIABLE_NAME IN ('Handler_read_rnd_next', 'Handler_read_next', 'Handler_read_prev')`, user).Scan(&n); err != nil {
		t.Fatalf("read the rows %s stepped through by scans and index walks: %v", user, err)
	}
	return n
}

func createUnrelatedSchemas(ctx context.Context, t *testing.T, admin *dbmysql.Driver, from, to, tablesEach int) {
	t.Helper()
	for i := from; i < to; i++ {
		var b strings.Builder
		fmt.Fprintf(&b, "CREATE DATABASE tm_unrelated_%03d;\n", i)
		for j := range tablesEach {
			fmt.Fprintf(&b, "CREATE TABLE tm_unrelated_%03d.t%02d (id INT PRIMARY KEY, name VARCHAR(64), KEY k (name));\n", i, j)
		}
		if _, err := admin.DB.ExecContext(ctx, b.String()); err != nil {
			t.Fatal(err)
		}
	}
}

func meteredConn(ctx context.Context, t *testing.T, admin *dbmysql.Driver, user string) config.MysqlConn {
	t.Helper()
	const password = "meteredpw"
	t.Cleanup(func() { _, _ = admin.DB.ExecContext(context.Background(), "DROP USER IF EXISTS "+user) })
	for _, q := range []string{
		"CREATE USER " + user + " IDENTIFIED BY '" + password + "'",
		"GRANT ALL ON *.* TO " + user,
	} {
		if _, err := admin.DB.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	conn := *buildConfig().Connections.Mysql
	conn.User, conn.Password = user, password
	return conn
}

func stepsOf(ctx context.Context, t *testing.T, admin *dbmysql.Driver, conn config.MysqlConn, op func(*dbmysql.Driver)) int64 {
	t.Helper()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "treeman.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	return stepsOfRun(ctx, t, admin, conn.User, func() {
		drv, err := dbmysql.Connect(ctx, conn)
		if err != nil {
			t.Fatal(err)
		}
		drv.RecordStagesIn(st.RestoreStageLedger(engine.FamilyMySQL))
		op(drv)
		if err := drv.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

func stepsOfRun(ctx context.Context, t *testing.T, admin *dbmysql.Driver, user string, op func()) int64 {
	t.Helper()
	start := steppedRowsBy(ctx, t, admin, user)
	op()
	return steppedRowsBy(ctx, t, admin, user) - start
}

func addUnrelatedBatch(ctx context.Context, t *testing.T, admin *dbmysql.Driver, batch int) {
	t.Helper()
	first := batch * unrelatedSchemas
	t.Cleanup(func() {
		for i := first; i < first+unrelatedSchemas; i++ {
			_ = admin.DropDatabase(context.Background(), fmt.Sprintf("tm_unrelated_%03d", i))
		}
	})
	createUnrelatedSchemas(ctx, t, admin, first, first+unrelatedTableSchemas, unrelatedTablesEach)
	createUnrelatedSchemas(ctx, t, admin, first+unrelatedTableSchemas, first+unrelatedSchemas, 0)
}

const (
	unrelatedTableSchemas, unrelatedTablesEach, unrelatedEmptySchemas = 40, 10, 400
	unrelatedTables, unrelatedSchemas                                 = unrelatedTableSchemas * unrelatedTablesEach, unrelatedTableSchemas + unrelatedEmptySchemas
)

type costMeasure struct {
	what    string
	measure func() int64
}

func assertCostDoesNotGrowWithUnrelatedSchemas(
	ctx context.Context,
	t *testing.T,
	admin *dbmysql.Driver,
	what string,
	measure func() int64,
) {
	t.Helper()
	assertCostsDoNotGrowWithUnrelatedSchemas(ctx, t, admin, costMeasure{what, measure})
}

func assertCostsDoNotGrowWithUnrelatedSchemas(ctx context.Context, t *testing.T, admin *dbmysql.Driver, measures ...costMeasure) {
	t.Helper()
	addUnrelatedBatch(ctx, t, admin, 0)
	before := make([]int64, len(measures))
	for i, m := range measures {
		m.measure()
		before[i] = m.measure()
	}
	addUnrelatedBatch(ctx, t, admin, 1)
	for i, m := range measures {
		after := m.measure()
		t.Logf("%s stepped through %d rows with %d unrelated schemas and %d tables on the server, %d with %d and %d",
			m.what, after, 2*unrelatedSchemas, 2*unrelatedTables, before[i], unrelatedSchemas, unrelatedTables)
		if after-before[i] >= min(unrelatedTables, unrelatedSchemas)/2 {
			t.Errorf("%s stepped through %d rows with %d unrelated schemas and %d tables on the server, %d with %d and %d; "+
				"its work must not grow with the schemas or tables it does not touch",
				m.what, after, 2*unrelatedSchemas, 2*unrelatedTables, before[i], unrelatedSchemas, unrelatedTables)
		}
	}
}

func TestRestoreCostDoesNotGrowWithUnrelatedSchemas(t *testing.T) {
	waitMySQL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	admin, err := dbmysql.Connect(ctx, *buildConfig().Connections.Mysql)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	const src, tpl, target = "tm_scale_src", "tm_scale_tpl", "tm_scale_target"
	t.Cleanup(func() {
		for _, n := range []string{src, tpl, target} {
			_ = admin.DropDatabase(context.Background(), n)
		}
	})
	conn := meteredConn(ctx, t, admin, "tm_scale_restorer")
	seedRestoreSource(ctx, t, admin, src, 50)
	if err := admin.SnapshotCreate(ctx, src, tpl); err != nil {
		t.Fatal(err)
	}
	assertCostDoesNotGrowWithUnrelatedSchemas(ctx, t, admin, "a restore + watermark", func() int64 {
		return stepsOf(ctx, t, admin, conn, func(drv *dbmysql.Driver) {
			if err := drv.SnapshotRestoreStaged(ctx, tpl, target); err != nil {
				t.Fatal(err)
			}
			if _, err := drv.WriteWatermark(ctx, target); err != nil {
				t.Fatal(err)
			}
		})
	})
}

func TestFootprintCostDoesNotGrowWithUnrelatedSchemas(t *testing.T) {
	waitMySQL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	admin, err := dbmysql.Connect(ctx, *buildConfig().Connections.Mysql)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	const tpl = "_tm_footprintcost01"
	t.Cleanup(func() { _ = admin.DropDatabase(context.Background(), tpl) })
	for _, q := range []string{"CREATE DATABASE " + tpl, "CREATE TABLE " + tpl + ".a (id INT PRIMARY KEY)"} {
		if _, err := admin.DB.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	conn := meteredConn(ctx, t, admin, "tm_footprint_meter")
	assertCostDoesNotGrowWithUnrelatedSchemas(ctx, t, admin, "Footprint", func() int64 {
		return stepsOf(ctx, t, admin, conn, func(drv *dbmysql.Driver) {
			if _, err := drv.Footprint(ctx); err != nil {
				t.Fatal(err)
			}
		})
	})
}

func TestFootprintCountsTheSchemasTreemanOwns(t *testing.T) {
	waitMySQL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	drv, err := dbmysql.Connect(ctx, *buildConfig().Connections.Mysql)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = drv.Close() })
	const tpl, durable = "_tm_footprint0001", "_tmbs_footprint0001"
	for _, q := range []string{
		"CREATE DATABASE " + tpl, "CREATE TABLE " + tpl + ".a (id INT PRIMARY KEY)", "CREATE TABLE " + tpl + ".b (id INT PRIMARY KEY)",
		"CREATE DATABASE " + durable, "CREATE TABLE " + durable + ".a (id INT PRIMARY KEY)",
	} {
		if _, err := drv.DB.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	t.Cleanup(func() {
		_ = drv.DropDatabase(context.Background(), tpl)
		_ = drv.DropDatabase(context.Background(), durable)
	})
	fps, err := drv.Footprint(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]dbmysql.Footprint{}
	for _, f := range fps {
		got[f.Kind] = f
	}
	if f := got["snapshot templates"]; f.Schemas < 1 || f.Tables < 2 || f.Bytes <= 0 {
		t.Errorf("snapshot templates footprint = %+v, want at least 1 schema, 2 tables and some bytes", f)
	}
	if f := got["branch durables"]; f.Schemas < 1 || f.Tables < 1 || f.Bytes <= 0 {
		t.Errorf("branch durables footprint = %+v, want at least 1 schema, 1 table and some bytes", f)
	}
	dict, err := drv.Dictionary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if dict.OwnedTables < 3 || dict.BaseTables < dict.OwnedTables+3 || dict.FileBytes <= 0 || dict.BufferPoolBytes <= 0 {
		t.Errorf("dictionary = %+v, want at least the 3 owned tables, the server's own base tables, "+
			"a mysql.ibd size and a buffer pool size", dict)
	}
}
