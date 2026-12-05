package mysql

import (
	"context"
	"database/sql"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/stubbedev/treeman/internal/config"
)

// rowsFromPairs builds a real *sql.Rows yielding (table_name,
// column_name) in the given order, so scanColumnsByTable can be
// exercised exactly as it is against MySQL — without needing one.
// The ORDER BY in the production query is what guarantees the order
// reaching scanColumnsByTable; here the caller controls insertion +
// SELECT order to stand in for that guarantee.
func rowsFromPairs(t *testing.T, pairs [][2]string) (*sql.Rows, func()) {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if _, err := db.Exec(`CREATE TABLE c(seq INTEGER PRIMARY KEY, tn TEXT, cn TEXT)`); err != nil {
		t.Fatalf("create: %v", err)
	}
	for i, p := range pairs {
		if _, err := db.Exec(`INSERT INTO c(seq, tn, cn) VALUES (?,?,?)`, i, p[0], p[1]); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}
	rows, err := db.Query(`SELECT tn, cn FROM c ORDER BY seq`)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	return rows, func() { _ = rows.Close(); _ = db.Close() }
}

func TestScanColumnsByTable(t *testing.T) {
	// Interleaved across tables and out of insertion-friendly order to
	// prove grouping is by table while per-table order follows the row
	// stream (i.e. the query's ORDER BY TABLE_NAME, ORDINAL_POSITION).
	rows, cleanup := rowsFromPairs(t, [][2]string{
		{"users", "id"},
		{"users", "email"},
		{"posts", "id"},
		{"users", "created_at"},
		{"posts", "body"},
	})
	defer cleanup()

	got, err := scanColumnsByTable(rows)
	if err != nil {
		t.Fatalf("scanColumnsByTable: %v", err)
	}
	want := map[string][]string{
		"users": {"id", "email", "created_at"},
		"posts": {"id", "body"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("grouping mismatch:\n got  %#v\n want %#v", got, want)
	}
}

func TestScanColumnsByTable_Empty(t *testing.T) {
	// A schema whose tables are all-generated yields zero rows; the
	// result must be an empty (non-nil) map so callers default each
	// missing table to an empty column list and skip its data copy.
	rows, cleanup := rowsFromPairs(t, nil)
	defer cleanup()

	got, err := scanColumnsByTable(rows)
	if err != nil {
		t.Fatalf("scanColumnsByTable: %v", err)
	}
	if got == nil || len(got) != 0 {
		t.Fatalf("want empty non-nil map, got %#v", got)
	}
}

func TestScanColumnsByTable_SingleColumnTable(t *testing.T) {
	rows, cleanup := rowsFromPairs(t, [][2]string{{"solo", "only_col"}})
	defer cleanup()

	got, err := scanColumnsByTable(rows)
	if err != nil {
		t.Fatalf("scanColumnsByTable: %v", err)
	}
	want := map[string][]string{"solo": {"only_col"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v want %#v", got, want)
	}
}

// TestPhysicalCloneMinBytes pins the threshold resolution order: the
// TREEMAN_MYSQL_PHYSICAL_MIN_BYTES env var (kept for e2e + ad-hoc
// tuning) overrides the database's configured
// `physical_clone_min_bytes`, which overrides the 1 GiB default.
// Regression for #244: a failed source-size probe surfaces as an error
// and is not memoized, instead of silently pinning the database to the
// logical strategy for the driver's lifetime.
func TestChooseStrategyReturnsProbeErrorWithoutCaching(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = db.Close() }()
	d := &Driver{DB: db}

	if _, err := d.chooseStrategy(context.Background(), "app"); err == nil {
		t.Fatal("chooseStrategy succeeded although the size probe cannot run")
	} else if !strings.Contains(err.Error(), "app") {
		t.Fatalf("error %q must name the database", err)
	}
	if preferLogical, err := d.PreferLogicalFor(context.Background(), "app"); err == nil {
		t.Fatalf("PreferLogicalFor = %v with no error; a failed probe must not be cached as a strategy", preferLogical)
	}
	if _, cached := d.strategyCache["app"]; cached {
		t.Fatal("a failed probe was memoized")
	}
}

func TestPhysicalCloneMinBytes(t *testing.T) {
	t.Run("default is 1 GiB", func(t *testing.T) {
		d := &Driver{}
		if got := d.physicalCloneMinBytes(); got != defaultPhysicalCloneMinBytes {
			t.Fatalf("got %d, want %d", got, defaultPhysicalCloneMinBytes)
		}
	})

	t.Run("configured threshold wins over default", func(t *testing.T) {
		zero := int64(0)
		d := &Driver{}
		d.SetPhysicalCloneMinBytes(&zero)
		if got := d.physicalCloneMinBytes(); got != 0 {
			t.Fatalf("got %d, want 0 (0 must stay reachable: it forces the physical path)", got)
		}
	})

	t.Run("env var overrides the configured threshold", func(t *testing.T) {
		t.Setenv(physicalMinBytesEnv, "4096")
		env, err := physicalCloneMinBytesFromEnv()
		if err != nil {
			t.Fatalf("physicalCloneMinBytesFromEnv: %v", err)
		}
		configured := int64(1 << 20)
		d := &Driver{envPhysicalMinBytes: env}
		d.SetPhysicalCloneMinBytes(&configured)
		if got := d.physicalCloneMinBytes(); got != 4096 {
			t.Fatalf("got %d, want 4096", got)
		}
	})

	t.Run("empty env var leaves the configured threshold", func(t *testing.T) {
		t.Setenv(physicalMinBytesEnv, "")
		env, err := physicalCloneMinBytesFromEnv()
		if err != nil {
			t.Fatalf("physicalCloneMinBytesFromEnv: %v", err)
		}
		configured := int64(1 << 20)
		d := &Driver{envPhysicalMinBytes: env}
		d.SetPhysicalCloneMinBytes(&configured)
		if got := d.physicalCloneMinBytes(); got != configured {
			t.Fatalf("got %d, want %d", got, configured)
		}
	})
}

// Regression for #242: an unparseable or negative
// TREEMAN_MYSQL_PHYSICAL_MIN_BYTES fails Connect with an error naming
// the variable and the value, instead of silently falling through to
// the configured threshold and picking a different clone strategy.
func TestConnectRejectsInvalidPhysicalMinBytesEnv(t *testing.T) {
	for _, v := range []string{"1G", "1_000", "not-a-number", "-1", " 4096"} {
		t.Run(v, func(t *testing.T) {
			t.Setenv(physicalMinBytesEnv, v)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			drv, err := Connect(ctx, config.MysqlConn{Host: "/nonexistent/mysqld.sock", User: "root"})
			if err == nil {
				_ = drv.Close()
				t.Fatalf("Connect succeeded, want an error for %s=%q", physicalMinBytesEnv, v)
			}
			msg := err.Error()
			if !strings.Contains(msg, physicalMinBytesEnv) || !strings.Contains(msg, strconv.Quote(v)) {
				t.Fatalf("Connect error %q must name %s and the value %q", msg, physicalMinBytesEnv, v)
			}
		})
	}
}

// TestCreateCharsetClause pins the charset/collation plumbing: the
// CREATE DATABASE suffix follows the connection's configured values,
// and omitted fields keep the long-standing utf8mb4/unicode_ci
// defaults so existing setups provision byte-identical databases.
func TestCreateCharsetClause(t *testing.T) {
	t.Run("defaults when omitted", func(t *testing.T) {
		d := &Driver{cfg: config.MysqlConn{}}
		want := " DEFAULT CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci"
		if got := d.createCharsetClause(); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	t.Run("configured charset and collation win", func(t *testing.T) {
		d := &Driver{cfg: config.MysqlConn{
			Charset: "utf8mb4", Collation: "utf8mb4_0900_ai_ci",
		}}
		want := " DEFAULT CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci"
		if got := d.createCharsetClause(); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	t.Run("collation alone overrides default collation", func(t *testing.T) {
		d := &Driver{cfg: config.MysqlConn{Collation: "utf8mb4_bin"}}
		got := d.createCharsetClause()
		if !strings.Contains(got, "utf8mb4_bin") || strings.Contains(got, "unicode_ci") {
			t.Errorf("collation not applied: %q", got)
		}
	})
}
