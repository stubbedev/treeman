package worktree

import (
	"context"
	"fmt"

	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/worktree_lock"
)

type EngineRun struct {
	Op           store.EngineOp
	Path         string
	RepoID, WtID int64
}

func (r EngineRun) Run(ctx context.Context, st *store.Store, run func() error) (err error) {
	unlock, err := worktree_lock.Acquire(ctx, worktree_lock.Finalize, r.Path, nil)
	if err != nil {
		return fmt.Errorf("wait for the running finalize of %s before its %s: %w", r.Path, r.Op.Name, err)
	}
	defer unlock()
	_ = st.WriteEvent(ctx, store.LevelInfo, r.Op.Start, r.Op.Name+" beginning", r.RepoID, r.WtID, "", 0, nil)
	defer func() {
		p := recover()
		if p != nil {
			err = fmt.Errorf("%s of %s panicked: %v", r.Op.Name, r.Path, p)
		}
		r.close(context.WithoutCancel(ctx), st, err)
		if p != nil {
			panic(p)
		}
	}()
	return run()
}

func (r EngineRun) close(ctx context.Context, st *store.Store, err error) {
	if err != nil {
		_ = st.WriteEvent(ctx, store.LevelError, r.Op.Error, err.Error(), r.RepoID, r.WtID, "", 0, nil)
		return
	}
	_ = st.WriteEvent(ctx, store.LevelInfo, r.Op.End, r.Op.Name+" complete", r.RepoID, r.WtID, "", 0, nil)
}
