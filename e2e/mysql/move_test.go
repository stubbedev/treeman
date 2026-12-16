//go:build e2e

package mysql_e2e

import (
	"context"
	"errors"
	"testing"
	"time"

	dbmysql "github.com/stubbedev/treeman/internal/db/mysql"
)

type recordingJournal struct {
	record    []byte
	committed bool
}

func (j *recordingJournal) Begin(_ context.Context, record []byte) error {
	j.record = record
	return nil
}

func (j *recordingJournal) Commit(context.Context) error {
	j.committed = true
	return nil
}

func TestMoveDatabaseCarriesTablesAndDictionaryObjects(t *testing.T) {
	waitMySQL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	drv, err := dbmysql.Connect(ctx, *buildConfig().Connections.Mysql)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = drv.Close() })

	const from, to = "tm_move_from", "tm_move_to"
	t.Cleanup(func() {
		for _, n := range []string{from, to} {
			_ = drv.DropDatabase(context.Background(), n)
		}
	})
	for _, q := range []string{
		"DROP DATABASE IF EXISTS " + from, "CREATE DATABASE " + from,
		"DROP DATABASE IF EXISTS " + to, "CREATE DATABASE " + to,
		"CREATE TABLE " + to + ".stale (id INT)",
		"CREATE TABLE " + from + ".parent (id INT PRIMARY KEY)",
		"CREATE TABLE " + from + ".child (id INT PRIMARY KEY, parent_id INT, FOREIGN KEY (parent_id) REFERENCES " + from + ".parent(id))",
		"CREATE TABLE " + from + ".audit (n INT)",
		"INSERT INTO " + from + ".parent VALUES (1)", "INSERT INTO " + from + ".child VALUES (1, 1)",
		"CREATE VIEW " + from + ".v AS SELECT id FROM " + from + ".child",
		"CREATE TRIGGER " + from + ".child_ai AFTER INSERT ON " + from + ".child FOR EACH ROW INSERT INTO audit VALUES (NEW.id)",
		"CREATE PROCEDURE " + from + ".p() SELECT COUNT(*) FROM child",
		"CREATE EVENT " + from + ".e ON SCHEDULE EVERY 1 DAY ENABLE DO DELETE FROM audit",
	} {
		if _, err := drv.DB.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	journal := &recordingJournal{}
	if err := drv.MoveDatabase(ctx, from, to, journal); err != nil {
		t.Fatalf("move: %v", err)
	}
	if len(journal.record) == 0 || !journal.committed {
		t.Fatalf("the move ran without journaling (record %d bytes, committed %t)", len(journal.record), journal.committed)
	}
	if ok, err := drv.DatabaseExists(ctx, from); err != nil || ok {
		t.Fatalf("%s still exists after the move (err %v)", from, err)
	}
	db := openMySQL(t, "127.0.0.1:13306", to)
	defer db.Close()
	var stale int
	if err := db.QueryRowContext(
		ctx,
		"SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = 'stale'",
		to,
	).Scan(&stale); err != nil || stale != 0 {
		t.Fatalf("the previous durable's table survived the move: n=%d err=%v", stale, err)
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO child VALUES (2, 1)"); err != nil {
		t.Fatalf("insert through the moved FK: %v", err)
	}
	var audited, viewRows int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM audit").Scan(&audited); err != nil || audited != 1 {
		t.Fatalf("trigger in the moved schema: audit rows=%d err=%v", audited, err)
	}
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM v").Scan(&viewRows); err != nil || viewRows != 2 {
		t.Fatalf("view in the moved schema: rows=%d err=%v", viewRows, err)
	}
	var routines int
	if err := db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM information_schema.ROUTINES WHERE ROUTINE_SCHEMA = ?", to).Scan(&routines); err != nil || routines != 1 {
		t.Fatalf("routine in the moved schema: n=%d err=%v", routines, err)
	}
	var status string
	if err := db.QueryRowContext(
		ctx,
		"SELECT STATUS FROM information_schema.EVENTS WHERE EVENT_SCHEMA = ? AND EVENT_NAME = 'e'",
		to,
	).Scan(&status); err != nil || status != "DISABLED" {
		t.Fatalf("event in the moved schema: status=%q err=%v, want DISABLED", status, err)
	}
}

func TestMoveDatabaseRefusesACrossSchemaForeignKey(t *testing.T) {
	waitMySQL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	drv, err := dbmysql.Connect(ctx, *buildConfig().Connections.Mysql)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = drv.Close() })

	const from, to, other = "tm_movefk_from", "tm_movefk_to", "tm_movefk_other"
	t.Cleanup(func() {
		for _, n := range []string{from, to, other} {
			_ = drv.DropDatabase(context.Background(), n)
		}
	})
	for _, q := range []string{
		"DROP DATABASE IF EXISTS " + from, "CREATE DATABASE " + from,
		"DROP DATABASE IF EXISTS " + other, "CREATE DATABASE " + other,
		"CREATE TABLE " + other + ".customers (id INT PRIMARY KEY)",
		"CREATE TABLE " + from + ".orders (id INT PRIMARY KEY, customer_id INT, FOREIGN KEY (customer_id) REFERENCES " + other + ".customers(id))",
	} {
		if _, err := drv.DB.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	journal := &recordingJournal{}
	err = drv.MoveDatabase(ctx, from, to, journal)
	if journal.record != nil {
		t.Fatal("a refused move journaled a record")
	}
	if _, ok := errors.AsType[*dbmysql.CrossSchemaForeignKeyError](err); !ok {
		t.Fatalf("move = %v, want a *CrossSchemaForeignKeyError", err)
	}
	if ok, err := drv.DatabaseExists(ctx, from); err != nil || !ok {
		t.Fatalf("a refused move must leave %s in place (err %v)", from, err)
	}
	if ok, err := drv.DatabaseExists(ctx, to); err != nil || ok {
		t.Fatalf("a refused move must not create %s (err %v)", to, err)
	}
}
