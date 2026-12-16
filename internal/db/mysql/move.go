package mysql

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/stubbedev/treeman/internal/db/ident"
)

var ErrNotMovable = errors.New("the database cannot be moved with RENAME TABLE; copy it instead")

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

func (e *CrossSchemaForeignKeyError) Unwrap() error { return ErrNotMovable }

type IncompleteMoveError struct {
	From string
	To   string
	At   string
	Err  error
}

func (e *IncompleteMoveError) Error() string {
	return fmt.Sprintf("move %s into %s: the base tables are in %s, but the move did not complete: %v", e.From, e.To, e.At, e.Err)
}

func (e *IncompleteMoveError) Unwrap() error { return e.Err }

func moveStageNames(from string) (stage, retired string) {
	sum := sha256.Sum256([]byte(from))
	base := "_tmmv_" + hex.EncodeToString(sum[:8])
	return base + "_s", base + "_r"
}

type moveRecord struct {
	From       string         `json:"from"`
	To         string         `json:"to"`
	Tables     []string       `json:"tables"`
	Source     dictionaryDefs `json:"source"`
	PrevExists bool           `json:"prev_exists"`
	Prev       dictionaryDefs `json:"prev"`
}

func (p movePlan) record(from, to string) moveRecord {
	return moveRecord{From: from, To: to, Tables: p.tables, Source: p.sourceDefs, PrevExists: p.toExists, Prev: p.prevDefs}
}

type MoveJournal interface {
	Begin(ctx context.Context, record []byte) error
	Commit(ctx context.Context) error
}

type MoveOutcome int

const (
	MoveNothingLeft MoveOutcome = iota
	MoveRolledBack
	MoveCompleted
)

func (d *Driver) MoveDatabase(ctx context.Context, from, to string, journal MoveJournal) error {
	for _, n := range []string{from, to} {
		if err := ident.ValidateMySQL(n); err != nil {
			return err
		}
	}
	stage, retired := moveStageNames(from)
	left, err := d.ExistingDatabases(ctx, []string{stage, retired})
	if err != nil {
		return fmt.Errorf("move %s into %s: %w", from, to, err)
	}
	if len(left) > 0 {
		return fmt.Errorf("move %s into %s: %v are left from an earlier move that was not recovered", from, to, left)
	}
	plan, err := d.planMove(ctx, from, to)
	if err != nil {
		return fmt.Errorf("move %s into %s: %w", from, to, err)
	}
	record, err := json.Marshal(plan.record(from, to))
	if err != nil {
		return fmt.Errorf("move %s into %s: encode the move record: %w", from, to, err)
	}
	if err := journal.Begin(ctx, record); err != nil {
		return fmt.Errorf("move %s into %s: journal the move: %w", from, to, err)
	}
	run := &moveRun{from: from, to: to, at: from}
	if err := run.do(ctx, d.moveSteps(plan, run)); err != nil {
		return err
	}
	if err := journal.Commit(ctx); err != nil {
		return &IncompleteMoveError{From: from, To: to, At: to, Err: fmt.Errorf("journal the finished move: %w", err)}
	}
	if err := d.DropDatabase(ctx, from); err != nil {
		return &IncompleteMoveError{From: from, To: to, At: to, Err: fmt.Errorf("drop the emptied %s: %w", from, err)}
	}
	if err := dropSchemas(ctx, d.DB, plan.stage, plan.retired); err != nil {
		return &IncompleteMoveError{From: from, To: to, At: to, Err: fmt.Errorf("drop the move stage: %w", err)}
	}
	return nil
}

type recoveryAction int

const (
	recoverReturnStaged recoveryAction = iota
	recoverRestore
	recoverDrop
)

type recoveryStep struct {
	action recoveryAction
	schema string
	defs   dictionaryDefs
}

type recoveryPlan struct {
	outcome MoveOutcome
	steps   []recoveryStep
}

func planRecovery(rec moveRecord, stageHasTables, fromHasTables bool) (recoveryPlan, error) {
	if len(rec.Tables) == 0 {
		return recoveryPlan{}, fmt.Errorf("the move record of %s lists no tables", rec.From)
	}
	switch {
	case stageHasTables:
		return rec.rollBack(
			recoveryStep{action: recoverReturnStaged, schema: rec.From},
			recoveryStep{action: recoverRestore, schema: rec.From, defs: rec.Source},
		), nil
	case fromHasTables:
		return rec.rollBack(recoveryStep{action: recoverRestore, schema: rec.From, defs: rec.Source}), nil
	default:
		target, err := rec.Source.withEventsDisabled()
		if err != nil {
			return recoveryPlan{}, err
		}
		return recoveryPlan{outcome: MoveCompleted, steps: []recoveryStep{
			{action: recoverRestore, schema: rec.To, defs: target},
			{action: recoverDrop, schema: rec.From},
		}}, nil
	}
}

func (rec moveRecord) rollBack(source ...recoveryStep) recoveryPlan {
	target := recoveryStep{action: recoverDrop, schema: rec.To}
	if rec.PrevExists {
		target = recoveryStep{action: recoverRestore, schema: rec.To, defs: rec.Prev}
	}
	return recoveryPlan{outcome: MoveRolledBack, steps: append(source, target)}
}

func (d *Driver) RecoverMove(ctx context.Context, from string, record []byte) (MoveOutcome, error) {
	outcome, err := d.recoverMove(ctx, from, record)
	if err != nil {
		return outcome, fmt.Errorf("recover the move of %s: %w", from, err)
	}
	return outcome, nil
}

func (d *Driver) recoverMove(ctx context.Context, from string, record []byte) (MoveOutcome, error) {
	if err := ident.ValidateMySQL(from); err != nil {
		return MoveNothingLeft, err
	}
	stage, retired := moveStageNames(from)
	left, err := d.ExistingDatabases(ctx, []string{stage, retired})
	if err != nil || len(left) == 0 {
		return MoveNothingLeft, err
	}
	if record == nil {
		return MoveNothingLeft, fmt.Errorf("%v are left without a move record to recover them from", left)
	}
	var rec moveRecord
	if err := json.Unmarshal(record, &rec); err != nil {
		return MoveNothingLeft, fmt.Errorf("decode the move record: %w", err)
	}
	if rec.From != from {
		return MoveNothingLeft, fmt.Errorf("the move record names %s, not %s", rec.From, from)
	}
	stageTables, err := d.tablesIfExists(ctx, stage)
	if err != nil {
		return MoveNothingLeft, err
	}
	fromTables, err := d.tablesIfExists(ctx, from)
	if err != nil {
		return MoveNothingLeft, err
	}
	plan, err := planRecovery(rec, len(stageTables) > 0, len(fromTables) > 0)
	if err != nil {
		return MoveNothingLeft, err
	}
	for _, s := range plan.steps {
		if err := d.applyRecovery(ctx, s, stage, stageTables); err != nil {
			return MoveNothingLeft, err
		}
	}
	if err := dropSchemas(ctx, d.DB, stage, retired); err != nil {
		return MoveNothingLeft, err
	}
	return plan.outcome, nil
}

func (d *Driver) applyRecovery(ctx context.Context, s recoveryStep, stage string, stageTables []string) error {
	switch s.action {
	case recoverReturnStaged:
		return d.returnStagedTables(ctx, stage, s.schema, stageTables)
	case recoverRestore:
		return d.restoreMissing(ctx, s.schema, s.defs)
	case recoverDrop:
		return d.DropDatabase(ctx, s.schema)
	default:
		return fmt.Errorf("unknown recovery action %d", s.action)
	}
}

func (d *Driver) tablesIfExists(ctx context.Context, schema string) ([]string, error) {
	exists, err := d.DatabaseExists(ctx, schema)
	if err != nil || !exists {
		return nil, err
	}
	return d.baseTableNames(ctx, schema)
}

func (d *Driver) returnStagedTables(ctx context.Context, stage, from string, tables []string) error {
	if err := d.dropDictionary(ctx, stage); err != nil {
		return err
	}
	if err := d.EnsureDB(ctx, from); err != nil {
		return err
	}
	return d.renameAll(ctx, stage, from, tables)
}

type movePlan struct {
	stage, retired string
	tables         []string
	sourceDefs     dictionaryDefs
	targetDefs     dictionaryDefs
	toExists       bool
	prevTables     []string
	prevDefs       dictionaryDefs
}

func (d *Driver) planMove(ctx context.Context, from, to string) (movePlan, error) {
	if err := d.refuseCrossSchemaForeignKeys(ctx, from); err != nil {
		return movePlan{}, err
	}
	p := movePlan{}
	p.stage, p.retired = moveStageNames(from)
	var err error
	if p.sourceDefs, err = d.recordMovable(ctx, from); err != nil {
		return movePlan{}, err
	}
	if p.targetDefs, err = p.sourceDefs.withEventsDisabled(); err != nil {
		return movePlan{}, fmt.Errorf("%w: %w", ErrNotMovable, err)
	}
	if p.tables, err = d.baseTableNames(ctx, from); err != nil {
		return movePlan{}, err
	}
	if len(p.tables) == 0 {
		return movePlan{}, fmt.Errorf("%w: %s has no base tables to carry", ErrNotMovable, from)
	}
	if p.toExists, err = d.DatabaseExists(ctx, to); err != nil || !p.toExists {
		return p, err
	}
	if p.prevDefs, err = d.recordMovable(ctx, to); err != nil {
		return movePlan{}, err
	}
	if p.prevTables, err = d.baseTableNames(ctx, to); err != nil {
		return movePlan{}, err
	}
	return p, nil
}

func (d *Driver) recordMovable(ctx context.Context, schema string) (dictionaryDefs, error) {
	defs, err := d.recordDictionary(ctx, schema)
	if errors.Is(err, errUnreadableDefinition) {
		return dictionaryDefs{}, fmt.Errorf("%w: %w", ErrNotMovable, err)
	}
	return defs, err
}

func (defs dictionaryDefs) withEventsDisabled() (dictionaryDefs, error) {
	out := defs
	out.events = make([]storedDef, len(defs.events))
	for i, ev := range defs.events {
		create, err := disabledEventDDL(ev.create)
		if err != nil {
			return dictionaryDefs{}, fmt.Errorf("event %s: %w", ev.name, err)
		}
		ev.create = create
		out.events[i] = ev
	}
	return out, nil
}

type moveStep struct {
	name   string
	atomic bool
	do     func(ctx context.Context) error
	undo   func(ctx context.Context) error
}

type moveRun struct {
	from, to string
	at       string
	undos    []moveStep
}

func (r *moveRun) do(ctx context.Context, steps []moveStep) error {
	for _, s := range steps {
		err := s.do(ctx)
		if err == nil || !s.atomic {
			r.undos = append(r.undos, s)
		}
		if err != nil {
			return r.rollback(ctx, fmt.Errorf("move %s into %s: %s: %w", r.from, r.to, s.name, err))
		}
	}
	return nil
}

func (r *moveRun) rollback(ctx context.Context, cause error) error {
	for _, s := range slices.Backward(r.undos) {
		if s.undo == nil {
			continue
		}
		if err := s.undo(ctx); err != nil {
			err = errors.Join(cause, fmt.Errorf("undo %s: %w", s.name, err))
			if r.at != r.from {
				return &IncompleteMoveError{From: r.from, To: r.to, At: r.at, Err: err}
			}
			return err
		}
	}
	return cause
}

func (d *Driver) moveSteps(p movePlan, r *moveRun) []moveStep {
	from, to := r.from, r.to
	prepareTarget := moveStep{
		name: "create " + to,
		do:   func(ctx context.Context) error { return d.EnsureDB(ctx, to) },
		undo: func(ctx context.Context) error { return d.DropDatabase(ctx, to) },
	}
	if p.toExists {
		prepareTarget = moveStep{
			name: "clear the dictionary objects of the previous " + to,
			do:   func(ctx context.Context) error { return d.dropDictionary(ctx, to) },
			undo: func(ctx context.Context) error { return d.restoreMissing(ctx, to, p.prevDefs) },
		}
	}
	return []moveStep{
		{
			name: "create the move stage",
			do: func(ctx context.Context) error {
				return errors.Join(d.EnsureDB(ctx, p.stage), d.EnsureDB(ctx, p.retired))
			},
			undo: func(ctx context.Context) error { return dropSchemas(ctx, d.DB, p.stage, p.retired) },
		},
		{
			name: "drop the triggers of " + from,
			do:   func(ctx context.Context) error { return d.dropTriggers(ctx, from, p.sourceDefs.triggers) },
			undo: func(ctx context.Context) error {
				return d.restoreMissing(ctx, from, dictionaryDefs{triggers: p.sourceDefs.triggers})
			},
		},
		{
			name:   "move the tables of " + from + " into " + p.stage,
			atomic: true,
			do: func(ctx context.Context) error {
				if err := d.renameAll(ctx, from, p.stage, p.tables); err != nil {
					return err
				}
				r.at = p.stage
				return nil
			},
			undo: func(ctx context.Context) error {
				if err := d.renameAll(ctx, p.stage, from, p.tables); err != nil {
					return err
				}
				r.at = from
				return nil
			},
		},
		{
			name: "replay the dictionary objects into " + p.stage,
			do:   func(ctx context.Context) error { return d.replayDictionary(ctx, p.stage, p.targetDefs) },
			undo: func(ctx context.Context) error { return d.dropDictionary(ctx, p.stage) },
		},
		{
			name: "clear the dictionary objects of " + p.stage,
			do:   func(ctx context.Context) error { return d.dropDictionary(ctx, p.stage) },
		},
		prepareTarget,
		{
			name:   "swap the tables of " + p.stage + " into " + to,
			atomic: true,
			do: func(ctx context.Context) error {
				if err := d.swapTables(ctx, to, p.retired, p.stage, p.prevTables, p.tables); err != nil {
					return err
				}
				r.at = to
				return nil
			},
			undo: func(ctx context.Context) error {
				if err := d.swapTables(ctx, to, p.stage, p.retired, p.tables, p.prevTables); err != nil {
					return err
				}
				r.at = p.stage
				return nil
			},
		},
		{
			name: "replay the dictionary objects into " + to,
			do:   func(ctx context.Context) error { return d.replayDictionary(ctx, to, p.targetDefs) },
			undo: func(ctx context.Context) error { return d.dropDictionary(ctx, to) },
		},
	}
}

func (d *Driver) swapTables(ctx context.Context, target, retired, source string, current, incoming []string) error {
	if len(current)+len(incoming) == 0 {
		return nil
	}
	stmt, err := renameSwapStatement(target, retired, source, current, incoming)
	if err != nil {
		return err
	}
	if _, err := d.DB.ExecContext(ctx, stmt); err != nil {
		return swapError(target, fmt.Errorf("swap the tables of %s into %s: %w", source, target, err))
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

func (d *Driver) restoreMissing(ctx context.Context, schema string, defs dictionaryDefs) error {
	objs, err := d.listDictionaryObjects(ctx, schema)
	if err != nil {
		return err
	}
	present := make(map[dictionaryObject]bool, len(objs))
	for _, o := range objs {
		present[o] = true
	}
	return d.replayDictionary(ctx, schema, defs.without(present))
}

func (defs dictionaryDefs) without(present map[dictionaryObject]bool) dictionaryDefs {
	missingStored := func(in []storedDef) []storedDef {
		return slices.DeleteFunc(slices.Clone(in), func(def storedDef) bool {
			return present[dictionaryObject{kind: def.kind, name: def.name}]
		})
	}
	return dictionaryDefs{
		routines: missingStored(defs.routines),
		views: slices.DeleteFunc(slices.Clone(defs.views), func(v viewDef) bool {
			return present[dictionaryObject{kind: dictionaryView, name: v.name}]
		}),
		triggers: missingStored(defs.triggers),
		events:   missingStored(defs.events),
	}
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
	_, rest, ok := strings.Cut(create, " EVENT `")
	if !ok {
		return "", fmt.Errorf("no quoted event name in %q", create)
	}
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
