package prepare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	dbmysql "github.com/stubbedev/treeman/internal/db/mysql"
	"github.com/stubbedev/treeman/internal/engine"
	"github.com/stubbedev/treeman/internal/store"
)

type moveJournal interface {
	Begin(ctx context.Context, record []byte) error
	Commit(ctx context.Context) error
}

type moveOutcome = dbmysql.MoveOutcome

type moveRecoverer interface {
	RecoverMove(ctx context.Context, active string, record []byte) (moveOutcome, error)
	Exists(ctx context.Context, ns string) (bool, error)
}

type namespaceMover interface {
	moveRecoverer
	Move(ctx context.Context, active, durable string, journal moveJournal) error
}

var (
	errMoveUnsupported = errors.New("the namespace cannot be moved, only copied")
	errMoveStranded    = errors.New("the data now lives in the durable copy, but the move did not finish")
)

type pendingMoveDetail struct {
	RepoID    int64           `json:"repo_id"`
	Durable   string          `json:"durable"`
	Committed bool            `json:"committed"`
	Record    json.RawMessage `json:"record"`
}

type trackedMove struct {
	st      *store.Store
	pending store.PendingCreate
	target  store.BranchDurableRow
	final   store.BranchDurableRow
	record  json.RawMessage
}

func (t *trackedMove) detail(committed bool) ([]byte, error) {
	b, err := json.Marshal(pendingMoveDetail{
		RepoID: t.target.RepoID, Durable: t.target.DurableName, Committed: committed, Record: t.record,
	})
	if err != nil {
		return nil, fmt.Errorf("encode the pending move of %s: %w", t.pending.Name, err)
	}
	return b, nil
}

func (t *trackedMove) Begin(ctx context.Context, record []byte) error {
	t.record = record
	detail, err := t.detail(false)
	if err != nil {
		return err
	}
	return t.st.TrackMoveTarget(ctx, t.pending, detail, t.target)
}

func (t *trackedMove) Commit(ctx context.Context) error {
	detail, err := t.detail(true)
	if err != nil {
		return err
	}
	return t.st.CommitMoveTarget(ctx, t.pending, detail, t.final)
}

func (w worktreeEngine) pendingMove(active string) (store.PendingCreate, error) {
	fam, ok := engine.Canonical(w.eng.engine)
	if !ok {
		return store.PendingCreate{}, fmt.Errorf("move %s: unknown engine %q", active, w.eng.engine)
	}
	return store.PendingCreate{Kind: store.PendingMove, Engine: fam, Connection: w.eng.connection, Name: active}, nil
}

func (w worktreeEngine) settleEarlierMove(ctx context.Context, active string) error {
	mover, ok := w.eng.drv.(moveRecoverer)
	if !ok {
		return nil
	}
	pending, err := w.pendingMove(active)
	if err != nil {
		return err
	}
	release, err := w.st.LockPendingCreate(ctx, pending)
	if err != nil {
		return err
	}
	defer release()
	_, err = settleMove(ctx, w.st, mover, pending)
	return err
}

func (w worktreeEngine) moveTracked(ctx context.Context, mover namespaceMover, row store.BranchDurableRow) (bool, error) {
	pending, err := w.pendingMove(row.DBKey)
	if err != nil {
		return false, err
	}
	end, err := w.st.BeginPendingCreate(ctx, pending)
	if err != nil {
		return false, err
	}
	defer end()
	final, err := withMigratedFP(ctx, w.st, row)
	if err != nil {
		return false, err
	}
	srcSample, sampled := sampleRows(ctx, w.eng.drv, row.DBKey)
	journal := &trackedMove{st: w.st, pending: pending, target: row, final: final}
	if err := mover.Move(ctx, row.DBKey, row.DurableName, journal); err != nil {
		if errors.Is(err, errMoveUnsupported) {
			return false, errors.Join(err, w.st.ClearPendingCreate(ctx, pending))
		}
		outcome, serr := settleMove(ctx, w.st, mover, pending)
		if serr != nil {
			return errors.Is(err, errMoveStranded), errors.Join(err, serr)
		}
		if outcome != dbmysql.MoveCompleted {
			return false, err
		}
	}
	if sampled && sampleHasRows(srcSample) {
		if bad, why := sampleMissingRows(ctx, w.eng.drv, row.DurableName, srcSample); bad {
			return true, fmt.Errorf("move %s → %s verified EMPTY (%s); kept it as the only copy of the data, investigate the engine",
				row.DBKey, row.DurableName, why)
		}
	}
	return true, w.st.ClearPendingCreate(ctx, pending)
}

func settleMove(ctx context.Context, st *store.Store, mover moveRecoverer, pending store.PendingCreate) (moveOutcome, error) {
	raw, exists, err := st.PendingDetail(ctx, pending)
	if err != nil || !exists {
		return dbmysql.MoveNothingLeft, err
	}
	if raw == nil {
		return dbmysql.MoveNothingLeft, st.ClearPendingCreate(ctx, pending)
	}
	var detail pendingMoveDetail
	if err := json.Unmarshal(raw, &detail); err != nil {
		return dbmysql.MoveNothingLeft, fmt.Errorf("decode the pending move of %s: %w", pending.Name, err)
	}
	outcome, err := mover.RecoverMove(ctx, pending.Name, detail.Record)
	if err != nil {
		return outcome, err
	}
	if outcome == dbmysql.MoveNothingLeft {
		outcome = dbmysql.MoveRolledBack
		if detail.Committed {
			outcome = dbmysql.MoveCompleted
		}
	}
	if err := settleDurableRow(ctx, st, mover, detail, outcome); err != nil {
		return outcome, err
	}
	return outcome, st.ClearPendingCreate(ctx, pending)
}

func settleDurableRow(ctx context.Context, st *store.Store, ns moveRecoverer, detail pendingMoveDetail, outcome moveOutcome) error {
	switch {
	case outcome == dbmysql.MoveCompleted && !detail.Committed:
		return st.ForgetBranchDurableFP(ctx, detail.RepoID, detail.Durable)
	case outcome == dbmysql.MoveCompleted:
		return nil
	case detail.Committed:
		return fmt.Errorf("the move into %s was committed, but recovering it rolled it back", detail.Durable)
	}
	exists, err := ns.Exists(ctx, detail.Durable)
	if err != nil || exists {
		return err
	}
	if err := st.DeleteBranchDurable(ctx, detail.RepoID, detail.Durable); err != nil {
		return fmt.Errorf("untrack the durable %s a rolled-back move never filled: %w", detail.Durable, err)
	}
	return nil
}
