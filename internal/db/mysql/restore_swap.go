package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/stubbedev/treeman/internal/db/ident"
	"github.com/stubbedev/treeman/internal/db/restore_stage"
)

const (
	erDBCreateExists   uint16 = 1007
	erBadDB            uint16 = 1049
	erTableExists      uint16 = 1050
	erNoSuchTable      uint16 = 1146
	erTrgInWrongSchema uint16 = 1435
)

// restoreViaSwap replaces `target` with a clone of `template` without
// `target` ever ceasing to exist. A test runner that creates `target`
// when it is missing (Laravel's parallel testing does, for every
// `<db>_test_N`) therefore never races the restore into the database.
//
// build clones template's base tables into a private incoming schema;
// swapInto then moves target's tables out and the clone's tables in
// with one atomic RENAME TABLE, and the views and triggers are replayed
// into target from template. On every return path both private schemas
// are handed to the driver's background drops, so the restore does not
// wait for the DROP DATABASE of target's previous tables; Close waits
// for them. The stage is written ahead to the driver's ledger, so a
// crashed run's leftovers, and a drop that failed, are reaped by exact
// name and no restore has to list the server's schemas to find them.
func (d *Driver) restoreViaSwap(
	ctx context.Context,
	template, target string,
	build func(ctx context.Context, source, dest string) error,
) (err error) {
	if err := ident.ValidateMySQL(template); err != nil {
		return err
	}
	if err := ident.ValidateMySQL(target); err != nil {
		return err
	}
	stage, release, err := d.openStage(ctx)
	if err != nil {
		return fmt.Errorf("restore %s into %s: %w", template, target, err)
	}
	defer func() {
		if serr := release(); serr != nil {
			err = errors.Join(err, fmt.Errorf("restore %s into %s: drop %s and %s: %w",
				template, target, stage.Incoming, stage.Retired, serr))
		}
	}()
	if err := build(ctx, template, stage.Incoming); err != nil {
		return fmt.Errorf("restore %s into %s: clone into %s: %w", template, target, stage.Incoming, err)
	}
	if err := d.swapInto(ctx, stage, target); err != nil {
		return fmt.Errorf("restore %s into %s: %w", template, target, err)
	}
	if err := d.cloneDictionaryObjects(ctx, template, target); err != nil {
		return fmt.Errorf("restore %s into %s: %w", template, target, err)
	}
	return nil
}

// swapInto makes stage.Incoming's base tables the base tables of
// target. target is created when missing and keeps existing throughout.
// Its views, triggers, routines and events are dropped first: triggers
// pin a table to its schema (ER_TRG_IN_WRONG_SCHEMA) and views cannot
// move between schemas, and the caller replays the template's own.
// One RENAME TABLE, which MySQL applies atomically and left to right,
// then moves every table of target into stage.Retired and every table
// of stage.Incoming into target. Foreign keys follow their renamed
// parents, so the clone's constraints end up pointing into target.
func (d *Driver) swapInto(ctx context.Context, stage restore_stage.Stage, target string) error {
	if err := d.EnsureDB(ctx, target); err != nil {
		return err
	}
	current, err := d.prepareSwap(ctx, stage, target)
	if err != nil {
		return err
	}
	incoming, err := d.baseTableNames(ctx, stage.Incoming)
	if err != nil {
		return err
	}
	if err := d.renameTables(ctx, target, stage.Retired, stage.Incoming, current, incoming); err != nil {
		return err
	}
	return d.requireTables(ctx, target, incoming)
}

// retireTables empties target, which exists, for a clone built in
// place: its views, triggers, routines and events are dropped and one
// RENAME TABLE moves its base tables into stage.Retired, so the
// database itself never stops existing.
func (d *Driver) retireTables(ctx context.Context, stage restore_stage.Stage, target string) error {
	current, err := d.prepareSwap(ctx, stage, target)
	if err != nil {
		return err
	}
	return d.renameTables(ctx, target, stage.Retired, stage.Incoming, current, nil)
}

func (d *Driver) prepareSwap(ctx context.Context, stage restore_stage.Stage, target string) ([]string, error) {
	qtarget, err := ident.QuoteMySQL(target)
	if err != nil {
		return nil, err
	}
	qretired, err := ident.QuoteMySQL(stage.Retired)
	if err != nil {
		return nil, err
	}
	if _, err := d.DB.ExecContext(ctx, "ALTER DATABASE "+qtarget+d.createCharsetClause()); err != nil {
		return nil, swapError(target, fmt.Errorf("ALTER DATABASE %s: %w", qtarget, err))
	}
	if _, err := d.DB.ExecContext(ctx, "CREATE DATABASE "+qretired+d.createCharsetClause()); err != nil {
		return nil, fmt.Errorf("CREATE DATABASE %s: %w", qretired, err)
	}
	objs, err := d.listDictionaryObjects(ctx, target)
	if err != nil {
		return nil, err
	}
	if len(objs) > 0 {
		script, err := dropDictionaryScript(target, objs)
		if err != nil {
			return nil, err
		}
		if _, err := d.DB.ExecContext(ctx, script); err != nil {
			return nil, swapError(target, fmt.Errorf("drop the views, triggers, routines and events of %s: %w", qtarget, err))
		}
	}
	return d.baseTableNames(ctx, target)
}

func (d *Driver) renameTables(ctx context.Context, target, retired, source string, current, incoming []string) error {
	if len(current)+len(incoming) == 0 {
		return nil
	}
	stmt, err := renameSwapStatement(target, retired, source, current, incoming)
	if err != nil {
		return err
	}
	if _, err := d.DB.ExecContext(ctx, stmt); err != nil {
		return swapError(target, fmt.Errorf("move the tables of %s: %w", target, err))
	}
	return nil
}

func (d *Driver) requireTables(ctx context.Context, target string, want []string) error {
	after, err := d.baseTableNames(ctx, target)
	if err != nil {
		return err
	}
	if extra, missing := diffNames(after, want); len(extra)+len(missing) > 0 {
		return fmt.Errorf(
			"another client created or dropped tables in %s while it was being restored: unexpected %v, missing %v",
			target, extra, missing)
	}
	return nil
}

// swapError wraps a failed swap statement. A server error that can only
// mean target's objects changed between listing and swapping — a table
// that appeared, vanished, gained a trigger, or a dropped database —
// says that another client touched target during the restore.
func swapError(target string, err error) error {
	if hasErrorNumber(err, erBadDB, erTableExists, erNoSuchTable, erTrgInWrongSchema) {
		return fmt.Errorf("another client created or dropped objects in %s while it was being restored: %w", target, err)
	}
	return err
}

// renameSwapStatement renders the single RENAME TABLE that moves every
// table in current out of target into retired and then every table in
// incoming from source into target. The moves out come first because
// MySQL renames left to right.
func renameSwapStatement(target, retired, source string, current, incoming []string) (string, error) {
	qtarget, err := ident.QuoteMySQL(target)
	if err != nil {
		return "", err
	}
	qretired, err := ident.QuoteMySQL(retired)
	if err != nil {
		return "", err
	}
	qincoming, err := ident.QuoteMySQL(source)
	if err != nil {
		return "", err
	}
	moves := make([]string, 0, len(current)+len(incoming))
	if moves, err = appendMoves(moves, qtarget, qretired, current); err != nil {
		return "", err
	}
	if moves, err = appendMoves(moves, qincoming, qtarget, incoming); err != nil {
		return "", err
	}
	return "RENAME TABLE " + strings.Join(moves, ", "), nil
}

func appendMoves(moves []string, qfrom, qto string, tables []string) ([]string, error) {
	for _, t := range tables {
		qt, err := ident.QuoteMySQL(t)
		if err != nil {
			return nil, err
		}
		moves = append(moves, qfrom+"."+qt+" TO "+qto+"."+qt)
	}
	return moves, nil
}

func (d *Driver) ClaimSpare(ctx context.Context, template, spare, target string) (err error) {
	for _, n := range []string{template, spare, target} {
		if err := ident.ValidateMySQL(n); err != nil {
			return err
		}
	}
	tables, err := d.completeSpareTables(ctx, template, spare)
	if err != nil {
		return fmt.Errorf("claim spare %s into %s: %w", spare, target, err)
	}
	stage, release, err := d.openStage(ctx)
	if err != nil {
		return fmt.Errorf("claim spare %s into %s: %w", spare, target, err)
	}
	defer func() {
		if serr := release(); serr != nil {
			err = errors.Join(err, fmt.Errorf("claim spare %s into %s: drop %s: %w", spare, target, stage.Retired, serr))
		}
	}()
	if err := d.moveSpareInto(ctx, stage, spare, target, tables); err != nil {
		return fmt.Errorf("claim spare %s into %s: %w", spare, target, err)
	}
	if err := d.DropDatabase(ctx, spare); err != nil {
		return fmt.Errorf("claim spare %s into %s: drop the emptied spare: %w", spare, target, err)
	}
	if err := d.cloneDictionaryObjects(ctx, template, target); err != nil {
		return fmt.Errorf("claim spare %s into %s: %w", spare, target, err)
	}
	return nil
}

func (d *Driver) completeSpareTables(ctx context.Context, template, spare string) ([]string, error) {
	exists, err := d.DatabaseExists(ctx, spare)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("spare %s does not exist", spare)
	}
	want, err := d.baseTableNames(ctx, template)
	if err != nil {
		return nil, err
	}
	have, err := d.baseTableNames(ctx, spare)
	if err != nil {
		return nil, err
	}
	if extra, missing := diffNames(have, want); len(extra)+len(missing) > 0 {
		return nil, fmt.Errorf("spare %s is not a complete copy of %s: unexpected %v, missing %v",
			spare, template, extra, missing)
	}
	return have, nil
}

func (d *Driver) moveSpareInto(ctx context.Context, stage restore_stage.Stage, spare, target string, tables []string) error {
	objs, err := d.listDictionaryObjects(ctx, spare)
	if err != nil {
		return err
	}
	if len(objs) > 0 {
		script, err := dropDictionaryScript(spare, objs)
		if err != nil {
			return err
		}
		if _, err := d.DB.ExecContext(ctx, script); err != nil {
			return fmt.Errorf("drop the views, triggers, routines and events of %s: %w", spare, err)
		}
	}
	if err := d.EnsureDB(ctx, target); err != nil {
		return err
	}
	current, err := d.prepareSwap(ctx, stage, target)
	if err != nil {
		return err
	}
	if err := d.renameTables(ctx, target, stage.Retired, spare, current, tables); err != nil {
		if hasErrorNumber(err, erNoSuchTable, erTrgInWrongSchema) {
			return fmt.Errorf("another client claimed or changed spare %s: %w", spare, err)
		}
		return err
	}
	return d.requireTables(ctx, target, tables)
}

// diffNames returns the names only in got (extra) and only in want
// (missing), each in the order of its input.
func diffNames(got, want []string) (extra, missing []string) {
	inGot := make(map[string]bool, len(got))
	for _, n := range got {
		inGot[n] = true
	}
	inWant := make(map[string]bool, len(want))
	for _, n := range want {
		inWant[n] = true
		if !inGot[n] {
			missing = append(missing, n)
		}
	}
	for _, n := range got {
		if !inWant[n] {
			extra = append(extra, n)
		}
	}
	return extra, missing
}

// baseTableNames lists the base tables of schema in name order.
func (d *Driver) baseTableNames(ctx context.Context, schema string) ([]string, error) {
	tables, _, err := d.listTablesAndViews(ctx, schema)
	if err != nil {
		return nil, fmt.Errorf("list the tables of %s: %w", schema, err)
	}
	names := make([]string, len(tables))
	for i, t := range tables {
		names[i] = t.name
	}
	return names, nil
}

// dictionaryKind is the DROP keyword of an object that lives only in
// the data dictionary of a schema.
type dictionaryKind string

const (
	dictionaryTrigger   dictionaryKind = "TRIGGER"
	dictionaryView      dictionaryKind = "VIEW"
	dictionaryProcedure dictionaryKind = "PROCEDURE"
	dictionaryFunction  dictionaryKind = "FUNCTION"
	dictionaryEvent     dictionaryKind = "EVENT"
)

func parseDictionaryKind(s string) (dictionaryKind, error) {
	switch k := dictionaryKind(s); k {
	case dictionaryTrigger, dictionaryView, dictionaryProcedure, dictionaryFunction, dictionaryEvent:
		return k, nil
	default:
		return "", fmt.Errorf("unknown dictionary object kind %q", s)
	}
}

type dictionaryObject struct {
	kind dictionaryKind
	name string
}

// listDictionaryObjects returns every trigger, view, stored routine and
// event of schema — everything DROP DATABASE used to remove besides the
// base tables the swap moves out.
func (d *Driver) listDictionaryObjects(ctx context.Context, schema string) ([]dictionaryObject, error) {
	rows, err := d.DB.QueryContext(ctx, `
		SELECT 'TRIGGER', CONVERT(TRIGGER_NAME USING utf8mb4) FROM information_schema.TRIGGERS WHERE TRIGGER_SCHEMA = ?
		UNION ALL
		SELECT 'VIEW', CONVERT(TABLE_NAME USING utf8mb4) FROM information_schema.VIEWS WHERE TABLE_SCHEMA = ?
		UNION ALL
		SELECT CONVERT(ROUTINE_TYPE USING utf8mb4), CONVERT(ROUTINE_NAME USING utf8mb4) FROM information_schema.ROUTINES WHERE ROUTINE_SCHEMA = ?
		UNION ALL
		SELECT 'EVENT', CONVERT(EVENT_NAME USING utf8mb4) FROM information_schema.EVENTS WHERE EVENT_SCHEMA = ?
		ORDER BY 1, 2`, schema, schema, schema, schema)
	if err != nil {
		return nil, fmt.Errorf("list the views, triggers, routines and events of %s: %w", schema, err)
	}
	defer func() { _ = rows.Close() }()
	var out []dictionaryObject
	for rows.Next() {
		var kind, name string
		if err := rows.Scan(&kind, &name); err != nil {
			return nil, fmt.Errorf("list the views, triggers, routines and events of %s: %w", schema, err)
		}
		k, err := parseDictionaryKind(kind)
		if err != nil {
			return nil, fmt.Errorf("list the views, triggers, routines and events of %s: %w", schema, err)
		}
		out = append(out, dictionaryObject{kind: k, name: name})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the views, triggers, routines and events of %s: %w", schema, err)
	}
	return out, nil
}

// dropDictionaryScript renders one multi-statement batch dropping every
// object in objs from schema.
func dropDictionaryScript(schema string, objs []dictionaryObject) (string, error) {
	qschema, err := ident.QuoteMySQL(schema)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, o := range objs {
		qn, err := ident.QuoteMySQL(o.name)
		if err != nil {
			return "", err
		}
		b.WriteString("DROP ")
		b.WriteString(string(o.kind))
		b.WriteString(" IF EXISTS ")
		b.WriteString(qschema)
		b.WriteByte('.')
		b.WriteString(qn)
		b.WriteString(";\n")
	}
	return b.String(), nil
}

// dropSchemas drops each named schema if it exists, with foreign key
// checks off so a retired table still referenced from another schema
// cannot block the drop.
func dropSchemas(ctx context.Context, db *sql.DB, names ...string) error {
	conn, release, err := sessionConn(ctx, db)
	if err != nil {
		return err
	}
	defer release()
	if _, err := conn.ExecContext(ctx, "SET SESSION foreign_key_checks=0"); err != nil {
		return fmt.Errorf("disable foreign_key_checks: %w", err)
	}
	var errs []error
	for _, n := range names {
		qn, err := ident.QuoteMySQL(n)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if _, err := conn.ExecContext(ctx, "DROP DATABASE IF EXISTS "+qn); err != nil {
			errs = append(errs, fmt.Errorf("DROP DATABASE %s: %w", qn, err))
		}
	}
	return errors.Join(errs...)
}

var errNoStageLedger = errors.New("no restore-stage ledger is wired to this mysql driver, so the stage could not be written ahead")

func (d *Driver) openStage(ctx context.Context) (restore_stage.Stage, func() error, error) {
	if d.stageLedger == nil {
		return restore_stage.Stage{}, nil, errNoStageLedger
	}
	stage := restore_stage.New(time.Now())
	settle, err := d.stageLedger(ctx, stage)
	if err != nil {
		return restore_stage.Stage{}, nil, fmt.Errorf("write ahead the restore stage %s: %w", stage.Base(), err)
	}
	release := func() error {
		err := d.drops.start(func(ctx context.Context, db *sql.DB) { settle(ctx, dropRestoreStage(ctx, db, stage)) })
		if err != nil {
			settle(ctx, false)
		}
		return err
	}
	return stage, release, nil
}

// dropRestoreStage drops both schemas of stage and reports whether it
// did. It runs after the restore has returned, so a failure is logged
// and the stage stays written ahead for the reaper.
func dropRestoreStage(ctx context.Context, db *sql.DB, stage restore_stage.Stage) bool {
	ctx, cancel := context.WithTimeout(ctx, stageDropTimeout)
	defer cancel()
	if err := dropSchemas(ctx, db, stage.Names()...); err != nil {
		slog.Warn("mysql: drop restore stage", "schemas", stage.Names(), "err", err)
		return false
	}
	return true
}

func (d *Driver) DropRestoreStages(ctx context.Context, stages []restore_stage.Stage) ([]string, error) {
	names := make([]string, 0, 2*len(stages))
	for _, s := range stages {
		names = append(names, s.Names()...)
	}
	found, err := d.ExistingDatabases(ctx, names)
	if err != nil {
		return nil, fmt.Errorf("probe the restore stages: %w", err)
	}
	if len(found) == 0 {
		return nil, nil
	}
	if err := dropSchemas(ctx, d.DB, found...); err != nil {
		return nil, fmt.Errorf("drop the restore stages %v: %w", found, err)
	}
	return found, nil
}

func (d *Driver) SweepLegacyRestoreStages(ctx context.Context, keep map[string]bool, now time.Time) ([]string, error) {
	names, err := d.ListMatching(ctx, restore_stage.Prefix)
	if err != nil {
		return nil, fmt.Errorf("list the restore stages: %w", err)
	}
	var garbage []string
	for _, n := range restore_stage.Stale(names, now) {
		if !keep[restore_stage.BaseOf(n)] {
			garbage = append(garbage, n)
		}
	}
	if len(garbage) == 0 {
		return nil, nil
	}
	if err := dropSchemas(ctx, d.DB, garbage...); err != nil {
		return nil, fmt.Errorf("drop the restore stages %v: %w", garbage, err)
	}
	return garbage, nil
}
