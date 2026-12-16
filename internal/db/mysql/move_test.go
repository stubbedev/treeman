package mysql

import (
	"errors"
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
	err := error(&IncompleteMoveError{From: "app_wt", To: "_tmbs_dur", Err: cause})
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
