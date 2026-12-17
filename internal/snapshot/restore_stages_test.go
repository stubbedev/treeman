package snapshot

import (
	"context"
	"testing"
	"time"

	dbmysql "github.com/stubbedev/treeman/internal/db/mysql"
	"github.com/stubbedev/treeman/internal/db/restore_stage"
	"github.com/stubbedev/treeman/internal/engine"
	"github.com/stubbedev/treeman/internal/store"
)

type beginsAfterListing struct {
	*store.Store
	begin func()
}

func (s beginsAfterListing) ListPendingCreates(ctx context.Context, kind store.PendingKind) ([]store.PendingCreateRow, error) {
	rows, err := s.Store.ListPendingCreates(ctx, kind)
	s.begin()
	return rows, err
}

func TestReapLeavesAStageWhoseRestoreBeginsAfterTheListing(t *testing.T) {
	ctx := context.Background()
	st, _ := openIsolatedStore(t)
	p := store.PendingCreate{
		Kind:   store.PendingRestoreStage,
		Engine: engine.FamilyMySQL,
		Name:   restore_stage.New(time.Now()).Base(),
	}
	writeAheadStale(t, st, p)
	var end func()
	racing := beginsAfterListing{Store: st, begin: func() {
		var err error
		if end, err = st.BeginPendingCreate(ctx, p); err != nil {
			t.Fatal(err)
		}
	}}
	noServers := func(context.Context) ([]*dbmysql.Driver, error) { return nil, nil }
	afterLease := func() time.Time { return time.Now().Add(store.PendingCreateLease + time.Minute) }

	if dropped, err := ReapRestoreStages(ctx, racing, noServers, afterLease()); err != nil || len(dropped) != 0 {
		t.Fatalf("ReapRestoreStages = %v, %v; want nothing dropped", dropped, err)
	}
	if rows, err := st.ListPendingCreates(ctx, store.PendingRestoreStage); err != nil || len(rows) != 1 {
		t.Fatalf("pending stages = %+v, %v; want the stage of the restore that began after the listing kept", rows, err)
	}
	end()
	heldWhileDropping := func(context.Context) ([]*dbmysql.Driver, error) {
		release, ok, err := st.TryLockPendingCreate(p)
		if ok {
			release()
		}
		if err != nil || ok {
			t.Errorf("a restore took the stage's lock while the reaper dropped it: ok=%t err=%v", ok, err)
		}
		return nil, nil
	}
	if _, err := ReapRestoreStages(ctx, st, heldWhileDropping, afterLease()); err != nil {
		t.Fatal(err)
	}
	if rows, err := st.ListPendingCreates(ctx, store.PendingRestoreStage); err != nil || len(rows) != 0 {
		t.Fatalf("pending stages after the restore ended = %+v, %v; want none", rows, err)
	}
}
