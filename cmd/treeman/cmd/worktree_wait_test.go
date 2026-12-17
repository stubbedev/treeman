package cmd

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/ui"
	"github.com/stubbedev/treeman/pkg/cli_out"
)

// awaitFinalize is `worktree wait --timeout timeout` on wt after anchor.
func awaitFinalize(ctx context.Context, st *store.Store, wt worktreeRow, anchor store.Event, timeout time.Duration) error {
	return waitSpec{block: true, timeout: timeout}.await(ctx, "the finalize of "+wt.Slug, func(ctx context.Context) error {
		return awaitDaemonWork(ctx, st, finalizeWork, wt, anchor)
	})
}

// waitCtx carries an Output whose stderr is not a terminal, as under a
// script.
func waitCtx(t *testing.T) context.Context {
	t.Helper()
	return newCapturedOutput(t, ui.ModePlain).ctx
}

// TestPollFinalizeQuietPipedOutput pins the scripting contract (#54):
// with piped stderr awaitDaemonWork must stay byte-conservative — no
// spinner redraws on stderr, only the final result. It must also succeed the moment the
// worktree:create:end event lands, and surface the failure message on
// an error event.
func TestPollFinalizeQuietPipedOutput(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "treeman.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	repoID, _ := st.EnsureRepo(ctx, "/tmp/repo", "repo")
	wtID, _ := st.EnsureWorktree(ctx, repoID, "/tmp/repo/wt", "slug", "feature")
	wt := worktreeRow{ID: wtID, Slug: "slug", Branch: "feature", Path: "/tmp/repo/wt", CreatedAt: 1}

	t.Run("success event ends the wait", func(t *testing.T) {
		go func() {
			time.Sleep(600 * time.Millisecond)
			_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtWorktreeCreateEnd, "done", repoID, wtID, "", 0, nil)
		}()
		err := awaitFinalize(waitCtx(t), st, wt, store.Event{}, 5*time.Second)
		if err != nil {
			t.Fatalf("awaitDaemonWork should succeed on create:end, got %v", err)
		}
	})

	t.Run("a dormant finalize ends the wait", func(t *testing.T) {
		did, _ := st.EnsureWorktree(ctx, repoID, "/tmp/repo/wt-dormant", "slug-dormant", "feature-dormant")
		wtDormant := worktreeRow{ID: did, Slug: "slug-dormant", Branch: "feature-dormant", Path: "/tmp/repo/wt-dormant", CreatedAt: 1}
		if err := st.WriteEvent(
			ctx,
			store.LevelInfo,
			store.EvtWorktreeCreateDormant,
			"checkout ready",
			repoID,
			did,
			"",
			0,
			nil,
		); err != nil {
			t.Fatal(err)
		}
		if err := awaitFinalize(waitCtx(t), st, wtDormant, store.Event{}, 5*time.Second); err != nil {
			t.Fatalf("awaitDaemonWork should succeed on create:dormant, got %v", err)
		}
	})

	t.Run("error event fails with the message", func(t *testing.T) {
		// Fresh worktree so the earlier create:end can't satisfy the
		// wait before the error row is reached.
		eid, _ := st.EnsureWorktree(ctx, repoID, "/tmp/repo/wt-err", "slug-err", "feature-err")
		wtErr := worktreeRow{ID: eid, Slug: "slug-err", Branch: "feature-err", Path: "/tmp/repo/wt-err", CreatedAt: 1}
		if err := st.WriteEvent(
			ctx,
			store.LevelError,
			store.EvtWorktreeCreateError,
			"migrate exploded",
			repoID,
			eid,
			"",
			0,
			nil,
		); err != nil {
			t.Fatal(err)
		}
		err := awaitFinalize(waitCtx(t), st, wtErr, store.Event{}, 5*time.Second)
		if err == nil || !strings.Contains(err.Error(), "migrate exploded") {
			t.Fatalf("want failure carrying the event message, got %v", err)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		err := awaitFinalize(waitCtx(t), st, wt, store.Event{ID: 1 << 62, Ts: 1 << 62}, time.Second)
		if err == nil || !strings.Contains(err.Error(), "gave up waiting for the finalize of slug after 1s") {
			t.Fatalf("want timeout error, got %v", err)
		}
		if code := cli_err.Code(err); code != cli_out.CodeTimeout {
			t.Errorf("code = %q, want %q", code, cli_out.CodeTimeout)
		}
	})
}

// TestPollFinalizeSpinnerOnlyOnTTY pins the gating: with stderr NOT a
// terminal the spinner path stays off — the outcome line is the only
// stderr traffic.
func TestPollFinalizeSpinnerOnlyOnTTY(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "treeman.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	repoID, _ := st.EnsureRepo(ctx, "/tmp/repo", "repo")
	wtID, _ := st.EnsureWorktree(ctx, repoID, "/tmp/repo/wt", "slug2", "feature")
	wt := worktreeRow{ID: wtID, Slug: "slug2", Branch: "feature", Path: "/tmp/repo/wt", CreatedAt: 1}

	go func() {
		time.Sleep(1200 * time.Millisecond)
		_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtWorktreeCreateEnd, "done", repoID, wtID, "", 0, nil)
	}()
	c := newCapturedOutput(t, ui.ModePlain)
	if err := awaitFinalize(c.ctx, st, wt, store.Event{}, 5*time.Second); err != nil {
		t.Fatalf("piped poll should succeed: %v", err)
	}
	if got := c.stderr.String(); strings.Contains(got, "\r") || strings.Count(got, "\n") != 1 {
		t.Errorf("piped stderr = %q, want only the outcome line", got)
	}
}

func TestWaitIgnoresThePreviousFinalizeOnceANewOneIsQueued(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "treeman.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	repoID, _ := st.EnsureRepo(ctx, "/tmp/repo", "repo")
	wtID, _ := st.EnsureWorktree(ctx, repoID, "/tmp/repo/wt", "slug", "feature")
	wt := worktreeRow{ID: wtID, Slug: "slug", Branch: "feature", Path: "/tmp/repo/wt", CreatedAt: 1}
	for _, e := range []struct{ level, eventType, msg string }{
		{store.LevelInfo, store.EvtWorktreeCreateStart, "previous run"},
		{store.LevelError, store.EvtWorktreeCreateError, "previous run failed"},
		{store.LevelInfo, store.EvtWorktreeCreateQueued, "queued: finalize accepted by the daemon"},
	} {
		if err := st.WriteEvent(ctx, e.level, e.eventType, e.msg, repoID, wtID, "", 0, nil); err != nil {
			t.Fatal(err)
		}
	}
	st.FlushEvents(ctx)

	anchor, err := finalizeAnchor(ctx, st, wtID)
	if err != nil {
		t.Fatal(err)
	}
	if anchor.EventType != store.EvtWorktreeCreateQueued {
		t.Fatalf("anchor = %q, want the queued run's %q", anchor.EventType, store.EvtWorktreeCreateQueued)
	}
	go func() {
		time.Sleep(600 * time.Millisecond)
		_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtWorktreeCreateEnd, "done", repoID, wtID, "", 0, nil)
	}()
	if err := awaitFinalize(waitCtx(t), st, wt, anchor, 5*time.Second); err != nil {
		t.Fatalf("wait must report the queued run, not the previous run's failure: %v", err)
	}
}

func TestWaitFailsFastWhenTheFinalizeIsDeferred(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "treeman.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	repoID, _ := st.EnsureRepo(ctx, "/tmp/repo", "repo")
	wtID, _ := st.EnsureWorktree(ctx, repoID, "/tmp/repo/wt", "slug", "feature")
	wt := worktreeRow{ID: wtID, Slug: "slug", Branch: "feature", Path: "/tmp/repo/wt", CreatedAt: 1}
	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtWorktreeCreateQueued, "queued", repoID, wtID, "", 0, nil)
	_ = st.WriteEvent(
		ctx,
		store.LevelInfo,
		store.EvtWorktreeCreateDeferred,
		"finalize deferred: rebase in progress",
		repoID,
		wtID,
		"",
		0,
		nil,
	)
	st.FlushEvents(ctx)
	anchor, err := finalizeAnchor(ctx, st, wtID)
	if err != nil {
		t.Fatal(err)
	}

	started := time.Now()
	err = awaitFinalize(waitCtx(t), st, wt, anchor, 30*time.Second)
	if err == nil || !strings.Contains(err.Error(), "rebase in progress") || !strings.Contains(err.Error(), "deferred") {
		t.Fatalf("want a deferral error carrying the event message, got %v", err)
	}
	if time.Since(started) > 5*time.Second {
		t.Errorf("a deferred finalize must end the wait at once, took %s", time.Since(started))
	}
}
