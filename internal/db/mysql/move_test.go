package mysql

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestMoveStatementRenamesEveryTableIntoTheTarget(t *testing.T) {
	got, err := moveStatement("app_wt", "_tmbs_dur", []string{"orders", "users"})
	if err != nil {
		t.Fatal(err)
	}
	want := "RENAME TABLE `app_wt`.`orders` TO `_tmbs_dur`.`orders`, `app_wt`.`users` TO `_tmbs_dur`.`users`"
	if got != want {
		t.Fatalf("got\n  %s\nwant\n  %s", got, want)
	}
}

func TestMoveStatementRejectsUnsafeNames(t *testing.T) {
	if _, err := moveStatement("app", "dur", []string{"a`b"}); err == nil {
		t.Fatal("a table name with a backtick was accepted")
	}
	if _, err := moveStatement("app`x", "dur", []string{"a"}); err == nil {
		t.Fatal("a schema name with a backtick was accepted")
	}
}

func TestCrossSchemaForeignKeyErrorNamesTheConstraint(t *testing.T) {
	err := error(&CrossSchemaForeignKeyError{
		Moving: "app_wt", Schema: "app_wt", Table: "orders", Constraint: "orders_customer_fk", Referenced: "crm",
	})
	for _, want := range []string{"app_wt", "orders_customer_fk", "app_wt.orders", "crm"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %s", err, want)
		}
	}
	if _, ok := errors.AsType[*CrossSchemaForeignKeyError](err); !ok {
		t.Fatal("the cross-schema error is not matchable by type")
	}
}

func TestIncompleteMoveErrorWrapsItsCause(t *testing.T) {
	cause := errors.New("DROP DATABASE failed")
	err := error(&IncompleteMoveError{From: "app_wt", To: "_tmbs_dur", At: "_tmbs_dur", Err: cause})
	if !errors.Is(err, cause) {
		t.Fatal("cause not wrapped")
	}
	if !strings.Contains(err.Error(), "the base tables are in _tmbs_dur") {
		t.Fatalf("error %q does not say where the data is", err)
	}
}

func TestDisabledEventDDL(t *testing.T) {
	const tail = " DO DELETE FROM audit WHERE note = ' ON COMPLETION PRESERVE ENABLE '"
	for _, c := range []struct{ name, in, want string }{
		{
			"enabled",
			"CREATE DEFINER=`root`@`%` EVENT `e` ON SCHEDULE EVERY 1 DAY STARTS '2026-01-01 00:00:00' ON COMPLETION NOT PRESERVE ENABLE" + tail,
			"CREATE DEFINER=`root`@`%` EVENT `e` ON SCHEDULE EVERY 1 DAY STARTS '2026-01-01 00:00:00' ON COMPLETION NOT PRESERVE DISABLE" + tail,
		},
		{
			"disabled on replica, with a comment",
			"CREATE DEFINER=`root`@`%` EVENT `e` ON SCHEDULE AT '2026-01-01 00:00:00' ON COMPLETION PRESERVE DISABLE ON REPLICA COMMENT 'x DO y'" + tail,
			"CREATE DEFINER=`root`@`%` EVENT `e` ON SCHEDULE AT '2026-01-01 00:00:00' ON COMPLETION PRESERVE DISABLE COMMENT 'x DO y'" + tail,
		},
		{
			"name that mimics the clause",
			"CREATE DEFINER=`root`@`%` EVENT `a`` ON COMPLETION PRESERVE ENABLE ` ON SCHEDULE EVERY 1 HOUR ON COMPLETION PRESERVE ENABLE" + tail,
			"CREATE DEFINER=`root`@`%` EVENT `a`` ON COMPLETION PRESERVE ENABLE ` ON SCHEDULE EVERY 1 HOUR ON COMPLETION PRESERVE DISABLE" + tail,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := disabledEventDDL(c.in)
			if err != nil {
				t.Fatal(err)
			}
			if got != c.want {
				t.Fatalf("got\n  %s\nwant\n  %s", got, c.want)
			}
		})
	}
	if _, err := disabledEventDDL("CREATE EVENT e DO SELECT 1"); err == nil {
		t.Fatal("a statement without a quoted name and completion clause was accepted")
	}
}

func TestCrossSchemaForeignKeyErrorIsNotMovable(t *testing.T) {
	if !errors.Is(&CrossSchemaForeignKeyError{Moving: "app"}, ErrNotMovable) {
		t.Fatal("a cross-schema foreign key must read as not movable so the caller copies instead")
	}
}

func TestMoveStageNamesAreStableValidAndDistinct(t *testing.T) {
	s1, r1 := moveStageNames("app_wt")
	s2, r2 := moveStageNames("app_wt")
	if s1 != s2 || r1 != r2 {
		t.Fatal("stage names must be derivable again by crash recovery")
	}
	if s1 == r1 {
		t.Fatal("stage and retired schemas must differ")
	}
	if other, _ := moveStageNames("app_other"); other == s1 {
		t.Fatal("two sources share a move stage")
	}
	for _, n := range []string{s1, r1} {
		if _, err := moveStatement(n, "x", []string{"t"}); err != nil {
			t.Fatalf("stage name %q is not a valid identifier: %v", n, err)
		}
	}
}

type stepLog struct{ calls []string }

func (l *stepLog) step(name string, atomic bool, doErr, undoErr error, onDo, onUndo func()) moveStep {
	return moveStep{
		name:   name,
		atomic: atomic,
		do: func(context.Context) error {
			l.calls = append(l.calls, "do "+name)
			if doErr == nil && onDo != nil {
				onDo()
			}
			return doErr
		},
		undo: func(context.Context) error {
			l.calls = append(l.calls, "undo "+name)
			if undoErr == nil && onUndo != nil {
				onUndo()
			}
			return undoErr
		},
	}
}

func TestMoveRunUndoesCompletedStepsInReverse(t *testing.T) {
	var log stepLog
	r := &moveRun{from: "app", to: "dur", at: "app"}
	err := r.do(context.Background(), []moveStep{
		log.step("stage", false, nil, nil, nil, nil),
		log.step("rename", true, nil, nil, func() { r.at = "stage" }, func() { r.at = "app" }),
		log.step("replay", false, errors.New("definer"), nil, nil, nil),
	})
	if err == nil || !strings.Contains(err.Error(), "definer") {
		t.Fatalf("err = %v, want the replay failure", err)
	}
	if _, ok := errors.AsType[*IncompleteMoveError](err); ok {
		t.Fatalf("a clean rollback must not claim the data moved: %v", err)
	}
	want := []string{"do stage", "do rename", "do replay", "undo replay", "undo rename", "undo stage"}
	if got := log.calls; !slices.Equal(got, want) {
		t.Fatalf("calls = %s, want %s", got, want)
	}
	if r.at != "app" {
		t.Fatalf("tables at %q after rollback, want app", r.at)
	}
}

func TestMoveRunSkipsTheUndoOfAFailedAtomicStep(t *testing.T) {
	var log stepLog
	r := &moveRun{from: "app", to: "dur", at: "app"}
	_ = r.do(context.Background(), []moveStep{
		log.step("stage", false, nil, nil, nil, nil),
		log.step("rename", true, errors.New("lock wait"), nil, nil, nil),
	})
	want := "do stage,do rename,undo stage"
	if got := strings.Join(log.calls, ","); got != want {
		t.Fatalf("calls = %s, want %s", got, want)
	}
}

func TestMoveRunReportsIncompleteOnlyWhileTheTablesAreAway(t *testing.T) {
	t.Run("tables back in the source", func(t *testing.T) {
		var log stepLog
		r := &moveRun{from: "app", to: "dur", at: "app"}
		err := r.do(context.Background(), []moveStep{
			log.step("drop triggers", false, nil, errors.New("definer"), nil, nil),
			log.step("rename", true, nil, nil, func() { r.at = "stage" }, func() { r.at = "app" }),
			log.step("replay", false, errors.New("definer"), nil, nil, nil),
		})
		if _, ok := errors.AsType[*IncompleteMoveError](err); ok {
			t.Fatalf("tables are back in app; the error must not say otherwise: %v", err)
		}
		if r.at != "app" {
			t.Fatalf("tables at %q, want app", r.at)
		}
	})
	t.Run("tables stranded in the stage", func(t *testing.T) {
		var log stepLog
		r := &moveRun{from: "app", to: "dur", at: "app"}
		err := r.do(context.Background(), []moveStep{
			log.step("rename", true, nil, errors.New("no such table"), func() { r.at = "stage" }, nil),
			log.step("replay", false, errors.New("definer"), nil, nil, nil),
		})
		e, ok := errors.AsType[*IncompleteMoveError](err)
		if !ok || e.At != "stage" {
			t.Fatalf("err = %v, want an IncompleteMoveError at the stage", err)
		}
	})
}

func TestWithEventsDisabledKeepsTheSourceDefinitions(t *testing.T) {
	src := dictionaryDefs{events: []storedDef{{
		kind: dictionaryEvent, name: "e",
		create: "CREATE DEFINER=`root`@`%` EVENT `e` ON SCHEDULE EVERY 1 DAY ON COMPLETION NOT PRESERVE ENABLE DO SELECT 1",
	}}}
	got, err := src.withEventsDisabled()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.events[0].create, "PRESERVE DISABLE DO") {
		t.Fatalf("target event not disabled: %s", got.events[0].create)
	}
	if !strings.Contains(src.events[0].create, "PRESERVE ENABLE DO") {
		t.Fatalf("the source definitions were rewritten: %s", src.events[0].create)
	}
	bad := dictionaryDefs{events: []storedDef{{kind: dictionaryEvent, name: "e", create: "CREATE EVENT e DO SELECT 1"}}}
	if _, err := bad.withEventsDisabled(); err == nil {
		t.Fatal("an unparsable event was accepted")
	}
}

func TestDefsWithoutKeepsOnlyMissingObjects(t *testing.T) {
	defs := dictionaryDefs{
		routines: []storedDef{{kind: dictionaryProcedure, name: "p"}},
		views:    []viewDef{{name: "v"}, {name: "w"}},
		triggers: []storedDef{{kind: dictionaryTrigger, name: "t"}},
		events:   []storedDef{{kind: dictionaryEvent, name: "e"}},
	}
	got := defs.without(map[dictionaryObject]bool{
		{kind: dictionaryProcedure, name: "p"}: true,
		{kind: dictionaryView, name: "v"}:      true,
		{kind: dictionaryEvent, name: "e"}:     true,
	})
	if len(got.routines) != 0 || len(got.events) != 0 || len(got.views) != 1 || got.views[0].name != "w" ||
		len(got.triggers) != 1 || got.triggers[0].name != "t" {
		t.Fatalf("without = %+v", got)
	}
	if len(defs.views) != 2 {
		t.Fatal("without mutated its receiver")
	}
}

func recordedMove() moveRecord {
	return moveRecord{
		From:   "app_wt",
		To:     "_tmbs_dur",
		Tables: []string{"orders"},
		Source: dictionaryDefs{
			triggers: []storedDef{{kind: dictionaryTrigger, name: "audit", sqlMode: "STRICT_ALL_TABLES", create: "CREATE TRIGGER audit"}},
			events: []storedDef{{
				kind: dictionaryEvent, name: "purge",
				create: "CREATE EVENT `purge` ON SCHEDULE EVERY 1 DAY ON COMPLETION NOT PRESERVE ENABLE DO DELETE FROM orders",
			}},
		},
		PrevExists: true,
		Prev: dictionaryDefs{views: []viewDef{
			{name: "recent", create: "CREATE VIEW recent", charset: "utf8mb4", collation: "utf8mb4_0900_ai_ci"},
		}},
	}
}

func TestMoveRecordSurvivesItsJournal(t *testing.T) {
	want := recordedMove()
	raw, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	var got moveRecord
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("journaled record = %+v, want %+v", got, want)
	}
	bad := strings.Replace(string(raw), `"TRIGGER"`, `"TABLE"`, 1)
	if err := json.Unmarshal([]byte(bad), &got); err == nil {
		t.Fatal("a record naming an unknown dictionary kind decoded")
	}
}

func assertRecovery(t *testing.T, got recoveryPlan, want recoveryPlan) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("recovery = %+v, want %+v", got, want)
	}
}

func TestRecoveryAfterTheSourceTriggersWereDroppedRestoresThem(t *testing.T) {
	rec := recordedMove()
	got, err := planRecovery(rec, false, true)
	if err != nil {
		t.Fatal(err)
	}
	assertRecovery(t, got, recoveryPlan{outcome: MoveRolledBack, steps: []recoveryStep{
		{action: recoverRestore, schema: rec.From, defs: rec.Source},
		{action: recoverRestore, schema: rec.To, defs: rec.Prev},
	}})
}

func TestRecoveryAfterThePreviousDurableWasClearedRestoresBoth(t *testing.T) {
	rec := recordedMove()
	got, err := planRecovery(rec, true, false)
	if err != nil {
		t.Fatal(err)
	}
	assertRecovery(t, got, recoveryPlan{outcome: MoveRolledBack, steps: []recoveryStep{
		{action: recoverReturnStaged, schema: rec.From},
		{action: recoverRestore, schema: rec.From, defs: rec.Source},
		{action: recoverRestore, schema: rec.To, defs: rec.Prev},
	}})
}

func TestRecoveryIntoAFreshTargetDropsTheTargetItCreated(t *testing.T) {
	rec := recordedMove()
	rec.PrevExists, rec.Prev = false, dictionaryDefs{}
	for _, c := range []struct {
		name                          string
		stageHasTables, fromHasTables bool
		source                        []recoveryStep
	}{
		{"tables staged", true, false, []recoveryStep{
			{action: recoverReturnStaged, schema: rec.From},
			{action: recoverRestore, schema: rec.From, defs: rec.Source},
		}},
		{"tables in the source", false, true, []recoveryStep{
			{action: recoverRestore, schema: rec.From, defs: rec.Source},
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := planRecovery(rec, c.stageHasTables, c.fromHasTables)
			if err != nil {
				t.Fatal(err)
			}
			assertRecovery(t, got, recoveryPlan{
				outcome: MoveRolledBack,
				steps:   append(slices.Clone(c.source), recoveryStep{action: recoverDrop, schema: rec.To}),
			})
		})
	}
}

func TestRecoveryAfterTheSwapFinishesTheTargetWithEventsDisabled(t *testing.T) {
	rec := recordedMove()
	got, err := planRecovery(rec, false, false)
	if err != nil {
		t.Fatal(err)
	}
	target, err := rec.Source.withEventsDisabled()
	if err != nil {
		t.Fatal(err)
	}
	assertRecovery(t, got, recoveryPlan{outcome: MoveCompleted, steps: []recoveryStep{
		{action: recoverRestore, schema: rec.To, defs: target},
		{action: recoverDrop, schema: rec.From},
	}})
	if !strings.Contains(got.steps[0].defs.events[0].create, " DISABLE ") {
		t.Fatalf("recovered event = %q, want it disabled", got.steps[0].defs.events[0].create)
	}
}

func TestRecoveryRefusesARecordWithoutTables(t *testing.T) {
	rec := recordedMove()
	rec.Tables = nil
	if _, err := planRecovery(rec, false, false); err == nil {
		t.Fatal("a record without tables cannot tell where its move stopped")
	}
}
