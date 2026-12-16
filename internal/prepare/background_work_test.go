package prepare

import (
	"testing"
	"time"

	dbmysql "github.com/stubbedev/treeman/internal/db/mysql"
)

func TestHandOffBackgroundWorkDrainsInlineWithoutAReceiver(t *testing.T) {
	var got time.Duration
	RunOptions{}.handOffBackgroundWork(func(timeout time.Duration) { got = timeout })
	if got != dbmysql.DropDrainTimeout {
		t.Fatalf("drained with timeout %s, want the prepare to drain inline with %s", got, dbmysql.DropDrainTimeout)
	}
}

func TestHandOffBackgroundWorkGivesTheDrainToTheReceiver(t *testing.T) {
	ran := false
	var handed dbmysql.DrainFunc
	opts := RunOptions{OnBackgroundWork: func(drain dbmysql.DrainFunc) { handed = drain }}
	opts.handOffBackgroundWork(func(time.Duration) { ran = true })
	if ran {
		t.Fatal("the prepare drained although a receiver took the drain over")
	}
	if handed == nil {
		t.Fatal("the receiver did not get the drain")
	}
	handed(time.Second)
	if !ran {
		t.Fatal("the handed drain is not the prepare's")
	}
}
