//go:build e2e

package mysql_e2e

import (
	"context"
	"testing"
	"time"

	dbmysql "github.com/stubbedev/treeman/internal/db/mysql"
)

// TestWriteWatermarkSeesWritesHiddenByDDL: performance_schema drops a
// table's COUNT_WRITE back to 0 on DDL, so rows written and then
// followed by ADD INDEX used to leave the token where it started, and
// schema-only DDL never moved it (#232).
func TestWriteWatermarkSeesWritesHiddenByDDL(t *testing.T) {
	_, exec, watermark := watermarkFixture(t, "tm_watermark")
	const db = "tm_watermark"
	exec("CREATE TABLE " + db + ".a (id INT PRIMARY KEY, v INT)")

	start := watermark()
	if again := watermark(); again != start {
		t.Fatalf("untouched database: watermark moved from %q to %q", start, again)
	}
	exec("INSERT INTO " + db + ".a VALUES (1, 1)")
	exec("CREATE INDEX iv ON " + db + ".a (v)")
	afterIndex := watermark()
	if afterIndex == start {
		t.Fatalf("a row write followed by ADD INDEX left the watermark at %q", start)
	}
	exec("CREATE VIEW " + db + ".vv AS SELECT id FROM " + db + ".a")
	if w := watermark(); w == afterIndex {
		t.Fatalf("CREATE VIEW left the watermark at %q", w)
	}
}

func TestWriteWatermarkSeesTruncateThatRestoresTheWriteCount(t *testing.T) {
	_, exec, watermark := watermarkFixture(t, "tm_watermark_truncate")
	exec("CREATE TABLE tm_watermark_truncate.a (id INT PRIMARY KEY)")
	exec("INSERT INTO tm_watermark_truncate.a VALUES (1)")
	before := watermark()
	exec("TRUNCATE TABLE tm_watermark_truncate.a")
	exec("INSERT INTO tm_watermark_truncate.a VALUES (1)")
	if after := watermark(); after == before {
		t.Fatalf("TRUNCATE followed by the same writes left the watermark at %q", before)
	}
}

func TestWriteWatermarkRefusesATableWithoutItsOwnTablespace(t *testing.T) {
	drv, exec, _ := watermarkFixture(t, "tm_watermark_shared")
	exec("CREATE TABLE tm_watermark_shared.a (id INT PRIMARY KEY) TABLESPACE = innodb_system")
	if w, err := drv.WriteWatermark(context.Background(), "tm_watermark_shared"); err == nil || w != "" {
		t.Fatalf("watermark of a schema with a shared-tablespace table = %q, err %v; want no token", w, err)
	}
}

func watermarkFixture(t *testing.T, db string) (*dbmysql.Driver, func(string), func() string) {
	t.Helper()
	waitMySQL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	drv, err := dbmysql.Connect(ctx, *buildConfig().Connections.Mysql)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = drv.Close() })
	t.Cleanup(func() { _ = drv.DropDatabase(context.Background(), db) })
	exec := func(q string) {
		t.Helper()
		if _, err := drv.DB.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	watermark := func() string {
		t.Helper()
		w, err := drv.WriteWatermark(ctx, db)
		if err != nil || w == "" {
			t.Fatalf("watermark of %s = %q, err %v", db, w, err)
		}
		return w
	}
	exec("DROP DATABASE IF EXISTS " + db)
	exec("CREATE DATABASE " + db)
	return drv, exec, watermark
}
