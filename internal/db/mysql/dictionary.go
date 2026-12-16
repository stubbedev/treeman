package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/stubbedev/treeman/internal/db/ident"
)

var errUnreadableDefinition = errors.New("the definition cannot be read back")

type viewDef struct{ name, create, charset, collation string }

func showCreateView(ctx context.Context, conn *sql.Conn, name string) (viewDef, error) {
	qv, err := ident.QuoteMySQL(name)
	if err != nil {
		return viewDef{}, err
	}
	def := viewDef{name: name}
	var gotName string
	if err := conn.QueryRowContext(ctx, "SHOW CREATE VIEW "+qv).Scan(&gotName, &def.create, &def.charset, &def.collation); err != nil {
		return viewDef{}, fmt.Errorf("SHOW CREATE VIEW %s: %w", qv, err)
	}
	return def, nil
}

func createView(ctx context.Context, conn *sql.Conn, def viewDef) error {
	if _, err := conn.ExecContext(
		ctx,
		"SET SESSION character_set_client = ?, collation_connection = ?",
		def.charset,
		def.collation,
	); err != nil {
		return fmt.Errorf("set view charset %s/%s: %w", def.charset, def.collation, err)
	}
	_, err := conn.ExecContext(ctx, def.create)
	return err
}

type storedDef struct {
	kind      dictionaryKind
	name      string
	sqlMode   string
	timeZone  string
	charset   string
	collation string
	create    string
}

func (d *Driver) triggerNamesInFiringOrder(ctx context.Context, schema string) ([]string, error) {
	rows, err := d.DB.QueryContext(ctx, `
		SELECT CONVERT(TRIGGER_NAME USING utf8mb4)
		FROM information_schema.TRIGGERS
		WHERE TRIGGER_SCHEMA = ?
		ORDER BY EVENT_OBJECT_TABLE, EVENT_MANIPULATION, ACTION_TIMING, ACTION_ORDER`, schema)
	if err != nil {
		return nil, fmt.Errorf("list the triggers of %s: %w", schema, err)
	}
	defer func() { _ = rows.Close() }()
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, fmt.Errorf("list the triggers of %s: %w", schema, err)
		}
		names = append(names, n)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the triggers of %s: %w", schema, err)
	}
	return names, nil
}

type storedColumns struct {
	sqlMode, timeZone, create, charset, collation int
}

func showCreateStored(ctx context.Context, conn *sql.Conn, qschema string, o dictionaryObject, at storedColumns) (storedDef, error) {
	qn, err := ident.QuoteMySQL(o.name)
	if err != nil {
		return storedDef{}, err
	}
	stmt := "SHOW CREATE " + string(o.kind) + " " + qschema + "." + qn
	vals, err := queryOneRow(ctx, conn, stmt)
	if err != nil {
		return storedDef{}, err
	}
	need := max(at.sqlMode, at.timeZone, at.create, at.charset, at.collation)
	if len(vals) <= need {
		return storedDef{}, fmt.Errorf("%w: %s: %d columns, want more than %d", errUnreadableDefinition, stmt, len(vals), need)
	}
	if !vals[at.create].Valid {
		return storedDef{}, fmt.Errorf("%w: %s: the definition is NULL; the mysql user lacks the privilege to read it",
			errUnreadableDefinition, stmt)
	}
	def := storedDef{
		kind:      o.kind,
		name:      o.name,
		sqlMode:   vals[at.sqlMode].String,
		create:    vals[at.create].String,
		charset:   vals[at.charset].String,
		collation: vals[at.collation].String,
	}
	if at.timeZone > 0 {
		def.timeZone = vals[at.timeZone].String
	}
	return def, nil
}

func queryOneRow(ctx context.Context, conn *sql.Conn, stmt string) ([]sql.NullString, error) {
	rows, err := conn.QueryContext(ctx, stmt)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", stmt, err)
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", stmt, err)
	}
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("%s: %w", stmt, err)
		}
		return nil, fmt.Errorf("%s: empty result", stmt)
	}
	vals := make([]sql.NullString, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	if err := rows.Scan(ptrs...); err != nil {
		return nil, fmt.Errorf("%s: %w", stmt, err)
	}
	return vals, rows.Err()
}

func replayStored(ctx context.Context, conn *sql.Conn, qschema string, def storedDef) error {
	if _, err := conn.ExecContext(ctx, "SET SESSION sql_mode = ?", def.sqlMode); err != nil {
		return fmt.Errorf("set sql_mode for %s %s: %w", def.kind, def.name, err)
	}
	if def.charset != "" {
		if _, err := conn.ExecContext(
			ctx,
			"SET SESSION character_set_client = ?, collation_connection = ?",
			def.charset,
			def.collation,
		); err != nil {
			return fmt.Errorf("set charset %s/%s for %s %s: %w", def.charset, def.collation, def.kind, def.name, err)
		}
	}
	if def.timeZone != "" {
		if _, err := conn.ExecContext(ctx, "SET SESSION time_zone = ?", def.timeZone); err != nil {
			return fmt.Errorf("set time_zone %s for %s %s: %w", def.timeZone, def.kind, def.name, err)
		}
	}
	if _, err := conn.ExecContext(ctx, def.create); err != nil {
		return fmt.Errorf("recreate %s %s in %s: %w", def.kind, def.name, qschema, err)
	}
	return nil
}

func replayViews(ctx context.Context, conn *sql.Conn, qschema string, defs []viewDef) error {
	for len(defs) > 0 {
		var pending []viewDef
		var lastErr error
		for _, def := range defs {
			if err := createView(ctx, conn, def); err != nil {
				if !isNoSuchTable(err) {
					return fmt.Errorf("recreate view %s in %s: %w", def.name, qschema, err)
				}
				pending, lastErr = append(pending, def), err
			}
		}
		if len(pending) == len(defs) {
			return fmt.Errorf("recreate views in %s: %d left with unresolvable dependencies: %w", qschema, len(pending), lastErr)
		}
		defs = pending
	}
	return nil
}

func showTrigger(ctx context.Context, conn *sql.Conn, qschema, name string) (storedDef, error) {
	return showCreateStored(ctx, conn, qschema, dictionaryObject{kind: dictionaryTrigger, name: name},
		storedColumns{sqlMode: 1, create: 2, charset: 3, collation: 4})
}

func (d *Driver) dropDictionary(ctx context.Context, schema string) error {
	objs, err := d.listDictionaryObjects(ctx, schema)
	if err != nil || len(objs) == 0 {
		return err
	}
	script, err := dropDictionaryScript(schema, objs)
	if err != nil {
		return err
	}
	if _, err := d.DB.ExecContext(ctx, script); err != nil {
		return fmt.Errorf("drop the views, triggers, routines and events of %s: %w", schema, err)
	}
	return nil
}

type storedDefJSON struct {
	Kind      dictionaryKind `json:"kind"`
	Name      string         `json:"name"`
	SQLMode   string         `json:"sql_mode"`
	TimeZone  string         `json:"time_zone,omitempty"`
	Charset   string         `json:"charset,omitempty"`
	Collation string         `json:"collation,omitempty"`
	Create    string         `json:"create"`
}

func (def storedDef) MarshalJSON() ([]byte, error) {
	return json.Marshal(storedDefJSON{
		Kind: def.kind, Name: def.name, SQLMode: def.sqlMode, TimeZone: def.timeZone,
		Charset: def.charset, Collation: def.collation, Create: def.create,
	})
}

func (def *storedDef) UnmarshalJSON(b []byte) error {
	var j storedDefJSON
	if err := json.Unmarshal(b, &j); err != nil {
		return err
	}
	if _, err := parseDictionaryKind(string(j.Kind)); err != nil {
		return err
	}
	*def = storedDef{
		kind: j.Kind, name: j.Name, sqlMode: j.SQLMode, timeZone: j.TimeZone,
		charset: j.Charset, collation: j.Collation, create: j.Create,
	}
	return nil
}

type viewDefJSON struct {
	Name      string `json:"name"`
	Create    string `json:"create"`
	Charset   string `json:"charset"`
	Collation string `json:"collation"`
}

func (def viewDef) MarshalJSON() ([]byte, error) {
	return json.Marshal(viewDefJSON{Name: def.name, Create: def.create, Charset: def.charset, Collation: def.collation})
}

func (def *viewDef) UnmarshalJSON(b []byte) error {
	var j viewDefJSON
	if err := json.Unmarshal(b, &j); err != nil {
		return err
	}
	*def = viewDef{name: j.Name, create: j.Create, charset: j.Charset, collation: j.Collation}
	return nil
}

type dictionaryDefsJSON struct {
	Routines []storedDef `json:"routines,omitempty"`
	Views    []viewDef   `json:"views,omitempty"`
	Triggers []storedDef `json:"triggers,omitempty"`
	Events   []storedDef `json:"events,omitempty"`
}

func (defs dictionaryDefs) MarshalJSON() ([]byte, error) {
	return json.Marshal(dictionaryDefsJSON{Routines: defs.routines, Views: defs.views, Triggers: defs.triggers, Events: defs.events})
}

func (defs *dictionaryDefs) UnmarshalJSON(b []byte) error {
	var j dictionaryDefsJSON
	if err := json.Unmarshal(b, &j); err != nil {
		return err
	}
	*defs = dictionaryDefs{routines: j.Routines, views: j.Views, triggers: j.Triggers, events: j.Events}
	return nil
}
