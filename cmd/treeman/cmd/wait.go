package cmd

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/ui"
)

// The flags every command that dispatches work to treemand takes.
const (
	waitFlagName    = "wait"
	timeoutFlagName = "timeout"
)

// waitFlags are --wait and --timeout.
func waitFlags() []cli.Flag {
	return []cli.Flag{
		&cli.BoolFlag{
			Name:  waitFlagName,
			Usage: "block until the work this command started has finished, exiting non-zero if it failed (default: dispatch and return)",
		},
		timeoutFlag("with --" + waitFlagName + ": "),
	}
}

// timeoutFlag is --timeout, its usage led by when it applies.
func timeoutFlag(when string) cli.Flag {
	return &cli.DurationFlag{
		Name:        timeoutFlagName,
		Aliases:     []string{"t"},
		Usage:       when + "give up after this long and exit 5; the work keeps running (default: no limit)",
		HideDefault: true,
	}
}

// waitSpec is how a command that dispatched daemon work finishes:
// returning at once, or blocking on the work for at most timeout (no
// limit when zero).
type waitSpec struct {
	block   bool
	timeout time.Duration
}

// waitFrom reads --wait and --timeout, refusing a --timeout that has
// nothing to bound.
func waitFrom(c *cli.Command) (waitSpec, error) {
	w := waitSpec{block: c.Bool(waitFlagName), timeout: c.Duration(timeoutFlagName)}
	if w.timeout != 0 && !w.block {
		return waitSpec{}, cli_err.Usagef("--%s bounds --%s; pass both", timeoutFlagName, waitFlagName)
	}
	return w, w.check()
}

// waitFor is the waitSpec of a command that always blocks, bounded by
// its --timeout.
func waitFor(c *cli.Command) (waitSpec, error) {
	w := waitSpec{block: true, timeout: c.Duration(timeoutFlagName)}
	return w, w.check()
}

func (w waitSpec) check() error {
	if w.timeout < 0 {
		return cli_err.Usagef("--%s must not be negative, got %s", timeoutFlagName, w.timeout)
	}
	return nil
}

// await runs block, the part of a command that waits on daemon work
// named what, within w's timeout. Running out of it is a timeout error:
// the work itself may still be running.
func (w waitSpec) await(ctx context.Context, what string, block func(context.Context) error) error {
	if w.timeout == 0 {
		return block(ctx)
	}
	bounded, cancel := context.WithTimeout(ctx, w.timeout)
	defer cancel()
	err := block(bounded)
	if err == nil || ctx.Err() != nil || !errors.Is(bounded.Err(), context.DeadlineExceeded) {
		return err
	}
	return cli_err.Classify(cli_err.KindTimeout,
		fmt.Errorf("gave up waiting for %s after %s; it may still be running (treeman logs tail --follow)", what, w.timeout))
}

// worktreeWork is a kind of daemon work on one worktree that a command
// follows through the store: the finalize `worktree wait` blocks on and
// the teardown `worktree delete --wait` blocks on.
type worktreeWork struct {
	noun string
	// ended reads whether the work on wt that started after anchor has
	// ended, and the error when it ended in failure.
	ended func(ctx context.Context, st *store.Store, wt worktreeRow, anchor store.Event) (bool, error)
	// done is the status line of work that succeeded.
	done func(wt worktreeRow) string
}

var finalizeWork = worktreeWork{
	noun:  "finalize",
	ended: finalizeEnded,
	done:  func(wt worktreeRow) string { return "finalize complete for " + wt.Slug },
}

var teardownWork = worktreeWork{
	noun:  "teardown",
	ended: teardownEnded,
	done:  func(wt worktreeRow) string { return "torn down: " + wt.Path },
}

// finalizeEnded reads whether the finalize of wt anchored at anchor
// has ended: on worktree:create:end or :dormant, failed on an error
// event, and failed at once when deferred by a git operation in
// progress, since its re-run waits on the user.
func finalizeEnded(ctx context.Context, st *store.Store, wt worktreeRow, anchor store.Event) (bool, error) {
	rows, err := st.QueryEvents(ctx, store.EventFilter{
		WorktreeID: wt.ID,
		EventTypes: []string{
			store.EvtWorktreeCreateEnd,
			store.EvtWorktreeCreateDormant,
			store.EvtWorktreeCreateError,
			store.EvtWorktreeCreateDeferred,
		},
		SinceMs:     anchor.Ts,
		AfterID:     anchor.ID,
		OldestFirst: true,
		Limit:       50,
	})
	if err != nil {
		return false, fmt.Errorf("read the finalize events of %s: %w", wt.Slug, err)
	}
	for _, e := range rows {
		switch {
		case e.EventType == store.EvtWorktreeCreateEnd, e.EventType == store.EvtWorktreeCreateDormant:
			return true, nil
		case finalizeFailed(e):
			return true, fmt.Errorf("finalize failed: %s", e.Message)
		case e.EventType == store.EvtWorktreeCreateDeferred:
			return true, fmt.Errorf(
				"finalize deferred: %s\nit re-runs once the git operation finishes; run `treeman worktree wait %s` again then",
				e.Message, wt.Slug,
			)
		}
	}
	return false, nil
}

// teardownEnded reads how far the teardown of wt anchored at anchor has
// come: ended once its checkout is removed and no engine cleanup is
// pending, failed once either step failed.
func teardownEnded(ctx context.Context, st *store.Store, wt worktreeRow, anchor store.Event) (bool, error) {
	rows, err := st.QueryEvents(ctx, store.EventFilter{
		WorktreeID:  wt.ID,
		EventTypes:  []string{store.EvtWorktreeDeleteEnd, store.EvtWorktreeDeleteError, store.EvtDBTeardownError},
		SinceMs:     anchor.Ts,
		AfterID:     anchor.ID,
		OldestFirst: true,
		Limit:       50,
	})
	if err != nil {
		return false, fmt.Errorf("read the teardown events of %s: %w", wt.Path, err)
	}
	removed := false
	for _, e := range rows {
		switch e.EventType {
		case store.EvtWorktreeDeleteEnd:
			removed = true
		case store.EvtWorktreeDeleteError:
			if e.Level == store.LevelError {
				return true, fmt.Errorf("teardown failed: %s", e.Message)
			}
		case store.EvtDBTeardownError:
			if removed {
				return true, fmt.Errorf("checkout of %s removed, but its engine cleanup failed (the daemon retries it): %s",
					wt.Path, e.Message)
			}
		}
	}
	if !removed {
		return false, nil
	}
	pending, err := st.TeardownPending(ctx, wt.ID)
	if err != nil {
		return false, fmt.Errorf("read whether the engine cleanup of %s is pending: %w", wt.Path, err)
	}
	return !pending, nil
}

// awaitDaemonWork polls the store every 500ms until the work on wt that
// started after anchor (the zero Event: any) ends, returning its
// failure, or until ctx ends.
//
// With live progress (a terminal on stderr, no --quiet) each tick
// re-renders one line in place: a spinner, the elapsed time, the time
// left when ctx has a deadline, and the newest prepare or hook event
// after the anchor. Otherwise stderr carries only the outcome.
func awaitDaemonWork(ctx context.Context, st *store.Store, work worktreeWork, wt worktreeRow, anchor store.Event) error {
	out := ui.OutputFrom(ctx)
	defer out.ClearLive()
	started := time.Now()
	frame := 0
	var lastPhase string
	lastPhaseMs := int64(0)

	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for the %s of %s: %w", work.noun, wt.Slug, ctx.Err())
		case <-tick.C:
		}
		ended, err := work.ended(ctx, st, wt, anchor)
		if ended {
			out.ClearLive()
			if err != nil {
				return err
			}
			out.Success("%s", work.done(wt))
			return nil
		}
		if err != nil {
			return err
		}
		if !out.LiveProgress() {
			continue
		}
		if phase, ms := newestProgressEvent(ctx, st, wt.ID, anchor); ms > lastPhaseMs {
			lastPhase, lastPhaseMs = phase, ms
		}
		line := fmt.Sprintf("%s waiting for %s on %s — elapsed %s",
			ui.Cyan(ui.SpinnerFrames[frame%len(ui.SpinnerFrames)]),
			work.noun, wt.Slug, time.Since(started).Round(time.Second))
		if deadline, ok := ctx.Deadline(); ok {
			line += fmt.Sprintf(", timeout in %s", time.Until(deadline).Round(time.Second))
		}
		if lastPhase != "" {
			line += " — " + lastPhase
		}
		out.Live(line)
		frame++
	}
}

// newestProgressEvent returns the newest prepare:phase / hooks:start /
// hooks:end message for the worktree after `anchor` (with its ts), or
// "" when none exists yet.
func newestProgressEvent(ctx context.Context, st *store.Store, wtID int64, anchor store.Event) (string, int64) {
	rows, err := st.QueryEvents(ctx, store.EventFilter{
		WorktreeID: wtID,
		EventTypes: []string{store.EvtPreparePhase, store.EvtHooksStart, store.EvtHooksEnd},
		SinceMs:    anchor.Ts,
		AfterID:    anchor.ID,
		Limit:      1,
	})
	if err != nil || len(rows) == 0 {
		return "", 0
	}
	return rows[0].Message, rows[0].Ts
}
