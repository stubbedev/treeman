package prepare

import (
	"context"
	"testing"
	"time"

	dbmysql "github.com/stubbedev/treeman/internal/db/mysql"
)

func TestHandOffBackgroundWorkDrainsInlineWithoutAReceiver(t *testing.T) {
	var deadline time.Time
	ran := false
	before := time.Now()
	RunOptions{}.handOffBackgroundWork(func(ctx context.Context) {
		ran = true
		deadline, _ = ctx.Deadline()
	})
	if !ran {
		t.Fatal("the prepare did not drain its background drops before returning")
	}
	if got := deadline.Sub(before); got < dbmysql.DropDrainTimeout || got > dbmysql.DropDrainTimeout+time.Minute {
		t.Fatalf("inline drain deadline %s from start, want about %s", got, dbmysql.DropDrainTimeout)
	}
}

func TestHandOffBackgroundWorkGivesTheDrainToTheReceiver(t *testing.T) {
	ran := false
	var handed dbmysql.DrainFunc
	opts := RunOptions{OnBackgroundWork: func(drain dbmysql.DrainFunc) { handed = drain }}
	opts.handOffBackgroundWork(func(context.Context) { ran = true })
	if ran {
		t.Fatal("the prepare drained although a receiver took the drain over")
	}
	if handed == nil {
		t.Fatal("the receiver did not get the drain")
	}
	handed(t.Context())
	if !ran {
		t.Fatal("the handed drain is not the prepare's")
	}
}
