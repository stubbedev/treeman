package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/stubbedev/treeman/internal/db/ident"
)

type CrossSchemaForeignKeyError struct {
	Moving     string
	Schema     string
	Table      string
	Constraint string
	Referenced string
}

func (e *CrossSchemaForeignKeyError) Error() string {
	return fmt.Sprintf(
		"move %s: foreign key %s on %s.%s references schema %s, and a RENAME TABLE cannot carry a foreign key across schemas",
		e.Moving, e.Constraint, e.Schema, e.Table, e.Referenced)
}

type IncompleteMoveError struct {
	From string
	To   string
	Err  error
}

func (e *IncompleteMoveError) Error() string {
	return fmt.Sprintf("move %s into %s: the base tables are in %s, but the move did not complete: %v", e.From, e.To, e.To, e.Err)
}

func (e *IncompleteMoveError) Unwrap() error { return e.Err }

func (d *Driver) MoveDatabase(ctx context.Context, from, to string) error {
	if err := d.moveDatabase(ctx, from, to); err != nil {
		if _, ok := errors.AsType[*IncompleteMoveError](err); ok {
			return err
		}
		if _, ok := errors.AsType[*CrossSchemaForeignKeyError](err); ok {
			return err
		}
		return fmt.Errorf("move %s into %s: %w", from, to, err)
	}
	return nil
}

func (d *Driver) moveDatabase(ctx context.Context, from, to string) error {
	for _, n := range []string{from, to} {
		if err := ident.ValidateMySQL(n); err != nil {
			return err
		}
	}
	if err := d.refuseCrossSchemaForeignKeys(ctx, from); err != nil {
		return err
	}
	defs, err := d.recordDictionary(ctx, from)
	if err != nil {
		return err
	}
	tables, err := d.baseTableNames(ctx, from)
	if err != nil {
		return err
	}
	if err := d.DropSnapshot(ctx, to); err != nil {
		return fmt.Errorf("drop the previous %s: %w", to, err)
	}
	if err := d.EnsureDB(ctx, to); err != nil {
		return err
	}
	if err := d.dropTriggers(ctx, from, defs.triggers); err != nil {
		return errors.Join(err, d.restoreTriggers(ctx, from, defs.triggers), d.DropDatabase(ctx, to))
	}
	if err := d.renameAll(ctx, from, to, tables); err != nil {
		return errors.Join(err, d.restoreTriggers(ctx, from, defs.triggers), d.DropDatabase(ctx, to))
	}
	if err := d.replayDictionary(ctx, to, defs); err != nil {
		if uerr := d.undoMove(ctx, from, to, tables, defs.triggers); uerr != nil {
			return &IncompleteMoveError{From: from, To: to, Err: errors.Join(err, fmt.Errorf("move the tables back: %w", uerr))}
		}
		return fmt.Errorf("%w (the tables were moved back into %s)", err, from)
	}
	if err := d.DropDatabase(ctx, from); err != nil {
		return &IncompleteMoveError{From: from, To: to, Err: fmt.Errorf("drop the emptied %s: %w", from, err)}
	}
	return nil
}

func (d *Driver) refuseCrossSchemaForeignKeys(ctx context.Context, schema string) error {
	const cols = `CONVERT(CONSTRAINT_SCHEMA USING utf8mb4), CONVERT(TABLE_NAME USING utf8mb4),
		       CONVERT(CONSTRAINT_NAME USING utf8mb4), CONVERT(UNIQUE_CONSTRAINT_SCHEMA USING utf8mb4)
		FROM information_schema.REFERENTIAL_CONSTRAINTS`
	e := &CrossSchemaForeignKeyError{Moving: schema}
	err := d.DB.QueryRowContext(ctx, `
		SELECT `+cols+` WHERE CONSTRAINT_SCHEMA = ? AND UNIQUE_CONSTRAINT_SCHEMA <> ?
		UNION ALL
		SELECT `+cols+` WHERE UNIQUE_CONSTRAINT_SCHEMA = ? AND CONSTRAINT_SCHEMA <> ?
		ORDER BY 1, 2, 3
		LIMIT 1`, schema, schema, schema, schema).Scan(&e.Schema, &e.Table, &e.Constraint, &e.Referenced)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("list the cross-schema foreign keys of %s: %w", schema, err)
	default:
		return e
	}
}

type dictionaryDefs struct {
	routines []storedDef
	views    []viewDef
	triggers []storedDef
	events   []storedDef
}

func (d *Driver) recordDictionary(ctx context.Context, schema string) (dictionaryDefs, error) {
	objs, err := d.listDictionaryObjects(ctx, schema)
	if err != nil {
		return dictionaryDefs{}, err
	}
	triggers, err := d.triggerNamesInFiringOrder(ctx, schema)
	if err != nil {
		return dictionaryDefs{}, err
	}
	qschema, err := ident.QuoteMySQL(schema)
	if err != nil {
		return dictionaryDefs{}, err
	}
	conn, release, err := sessionConn(ctx, d.DB)
	if err != nil {
		return dictionaryDefs{}, err
	}
	defer release()
	if _, err := conn.ExecContext(ctx, "USE "+qschema); err != nil {
		return dictionaryDefs{}, fmt.Errorf("USE %s: %w", qschema, err)
	}
	var defs dictionaryDefs
	for _, o := range objs {
		switch o.kind {
		case dictionaryView:
			v, err := showCreateView(ctx, conn, o.name)
			if err != nil {
				return dictionaryDefs{}, fmt.Errorf("%s: %w", qschema, err)
			}
			defs.views = append(defs.views, v)
		case dictionaryProcedure, dictionaryFunction:
			r, err := showCreateStored(ctx, conn, qschema, o, storedColumns{sqlMode: 1, create: 2, charset: 3, collation: 4})
			if err != nil {
				return dictionaryDefs{}, err
			}
			defs.routines = append(defs.routines, r)
		case dictionaryEvent:
			ev, err := showCreateStored(ctx, conn, qschema, o, storedColumns{sqlMode: 1, timeZone: 2, create: 3, charset: 4, collation: 5})
			if err != nil {
				return dictionaryDefs{}, err
			}
			if ev.create, err = disabledEventDDL(ev.create); err != nil {
				return dictionaryDefs{}, fmt.Errorf("%s: event %s: %w", qschema, o.name, err)
			}
			defs.events = append(defs.events, ev)
		case dictionaryTrigger:
		}
	}
	for _, name := range triggers {
		t, err := showTrigger(ctx, conn, qschema, name)
		if err != nil {
			return dictionaryDefs{}, err
		}
		defs.triggers = append(defs.triggers, t)
	}
	return defs, nil
}

func (d *Driver) dropTriggers(ctx context.Context, schema string, triggers []storedDef) error {
	if len(triggers) == 0 {
		return nil
	}
	objs := make([]dictionaryObject, len(triggers))
	for i, t := range triggers {
		objs[i] = dictionaryObject{kind: dictionaryTrigger, name: t.name}
	}
	script, err := dropDictionaryScript(schema, objs)
	if err != nil {
		return err
	}
	if _, err := d.DB.ExecContext(ctx, script); err != nil {
		return fmt.Errorf("drop the triggers of %s: %w", schema, err)
	}
	return nil
}

func (d *Driver) restoreTriggers(ctx context.Context, schema string, triggers []storedDef) error {
	if len(triggers) == 0 {
		return nil
	}
	present, err := d.triggerNamesInFiringOrder(ctx, schema)
	if err != nil {
		return err
	}
	missing := slices.DeleteFunc(slices.Clone(triggers), func(t storedDef) bool { return slices.Contains(present, t.name) })
	return d.replayDictionary(ctx, schema, dictionaryDefs{triggers: missing})
}

func moveStatement(from, to string, tables []string) (string, error) {
	return renameSwapStatement(to, from, from, nil, tables)
}

func (d *Driver) renameAll(ctx context.Context, from, to string, tables []string) error {
	if len(tables) == 0 {
		return nil
	}
	stmt, err := moveStatement(from, to, tables)
	if err != nil {
		return err
	}
	if _, err := d.DB.ExecContext(ctx, stmt); err != nil {
		return swapError(from, fmt.Errorf("move the tables of %s into %s: %w", from, to, err))
	}
	return nil
}

func (d *Driver) undoMove(ctx context.Context, from, to string, tables []string, triggers []storedDef) error {
	objs, err := d.listDictionaryObjects(ctx, to)
	if err != nil {
		return err
	}
	if len(objs) > 0 {
		script, err := dropDictionaryScript(to, objs)
		if err != nil {
			return err
		}
		if _, err := d.DB.ExecContext(ctx, script); err != nil {
			return fmt.Errorf("drop the half-replayed views, triggers, routines and events of %s: %w", to, err)
		}
	}
	if err := d.renameAll(ctx, to, from, tables); err != nil {
		return err
	}
	if err := d.restoreTriggers(ctx, from, triggers); err != nil {
		return err
	}
	return d.DropDatabase(ctx, to)
}

func (d *Driver) replayDictionary(ctx context.Context, schema string, defs dictionaryDefs) error {
	qschema, err := ident.QuoteMySQL(schema)
	if err != nil {
		return err
	}
	conn, release, err := sessionConn(ctx, d.DB)
	if err != nil {
		return err
	}
	defer release()
	if _, err := conn.ExecContext(ctx, "USE "+qschema); err != nil {
		return fmt.Errorf("USE %s: %w", qschema, err)
	}
	for _, r := range defs.routines {
		if err := replayStored(ctx, conn, qschema, r); err != nil {
			return err
		}
	}
	if err := replayViews(ctx, conn, qschema, defs.views); err != nil {
		return err
	}
	for _, t := range defs.triggers {
		if err := replayStored(ctx, conn, qschema, t); err != nil {
			return err
		}
	}
	for _, ev := range defs.events {
		if err := replayStored(ctx, conn, qschema, ev); err != nil {
			return err
		}
	}
	return nil
}

var eventStatuses = []string{"DISABLE ON REPLICA", "DISABLE ON SLAVE", "DISABLE", "ENABLE"}

func disabledEventDDL(create string) (string, error) {
	rest, err := afterEventName(create)
	if err != nil {
		return "", err
	}
	head := len(create) - len(rest)
	for _, completion := range []string{" ON COMPLETION NOT PRESERVE ", " ON COMPLETION PRESERVE "} {
		i := strings.Index(rest, completion)
		if i < 0 {
			continue
		}
		at := head + i + len(completion)
		for _, status := range eventStatuses {
			if strings.HasPrefix(create[at:], status+" ") {
				return create[:at] + "DISABLE" + create[at+len(status):], nil
			}
		}
		return "", fmt.Errorf("no ENABLE/DISABLE status after %q in %q", strings.TrimSpace(completion), create)
	}
	return "", fmt.Errorf("no ON COMPLETION clause in %q", create)
}

func afterEventName(create string) (string, error) {
	i := strings.Index(create, " EVENT `")
	if i < 0 {
		return "", fmt.Errorf("no quoted event name in %q", create)
	}
	rest := create[i+len(" EVENT `"):]
	for {
		j := strings.IndexByte(rest, '`')
		if j < 0 {
			return "", fmt.Errorf("unterminated event name in %q", create)
		}
		if strings.HasPrefix(rest[j+1:], "`") {
			rest = rest[j+2:]
			continue
		}
		return rest[j+1:], nil
	}
}
