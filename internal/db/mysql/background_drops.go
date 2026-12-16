package mysql

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"sync"
	"time"
)

const (
	backgroundDropLimit = 2
	stageDropTimeout    = 30 * time.Second
	DropDrainTimeout    = time.Minute
)

var errBackgroundDropsClosed = errors.New("the driver is closed")

// DropGate admits one background stage drop against a budget shared
// with other work on the server, returning the release of what it
// acquired. It fails only when ctx ends first.
type DropGate func(ctx context.Context) (release func(), err error)

// DrainFunc waits for the background drops a closed driver detached,
// cancelling them once timeout passes, and then closes the connections
// they ran on.
type DrainFunc func(timeout time.Duration)

// backgroundDrops runs the drops a finished restore hands off on its
// own pool db, at most cap(slots) at a time and each admitted by gate
// when one is set, so the restore returns without waiting for them.
// Every started drop runs exactly once with ctx, which the drain
// cancels once its timeout passes. The queue outlives the driver's own
// pool: detach refuses new drops and hands the drain to the caller.
type backgroundDrops struct {
	db     *sql.DB
	slots  chan struct{}
	gate   DropGate
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	mu     sync.Mutex
	closed bool
}

func newBackgroundDrops(limit int, db *sql.DB) *backgroundDrops {
	ctx, cancel := context.WithCancel(context.Background())
	return &backgroundDrops{db: db, slots: make(chan struct{}, limit), ctx: ctx, cancel: cancel}
}

// start runs drop in the background once a slot is free and the gate
// admits it. A drop still waiting for either when the drain cancels
// ctx runs at once with the cancelled ctx, so it can report what it
// leaves behind.
func (b *backgroundDrops) start(drop func(context.Context, *sql.DB)) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return errBackgroundDropsClosed
	}
	b.wg.Go(func() {
		select {
		case b.slots <- struct{}{}:
			defer func() { <-b.slots }()
		case <-b.ctx.Done():
		}
		if b.gate != nil {
			if release, err := b.gate(b.ctx); err == nil {
				defer release()
			}
		}
		drop(b.ctx, b.db)
	})
	return nil
}

// detach refuses new drops and returns the drain of the started ones.
// The drain returns only after every started drop has returned, so
// none outlives the pool it closes.
func (b *backgroundDrops) detach() DrainFunc {
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	return b.drain
}

func (b *backgroundDrops) drain(timeout time.Duration) {
	timer := time.AfterFunc(timeout, b.cancel)
	defer timer.Stop()
	b.wg.Wait()
	b.cancel()
	if err := b.db.Close(); err != nil {
		slog.Warn("mysql: close the background drop pool", "err", err)
	}
}
