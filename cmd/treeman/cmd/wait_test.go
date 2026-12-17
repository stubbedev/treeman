package cmd

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/ui"
)

// parseWait runs a command declaring waitFlags with args and returns
// what waitFrom made of them.
func parseWait(t *testing.T, args ...string) (waitSpec, error) {
	t.Helper()
	var (
		got    waitSpec
		gotErr error
	)
	c := &cli.Command{
		Name:  "x",
		Flags: waitFlags(),
		Action: func(_ context.Context, c *cli.Command) error {
			got, gotErr = waitFrom(c)
			return nil
		},
	}
	if err := c.Run(t.Context(), append([]string{"x"}, args...)); err != nil {
		t.Fatalf("run %v: %v", args, err)
	}
	return got, gotErr
}

func TestWaitFrom(t *testing.T) {
	cases := []struct {
		args  []string
		want  waitSpec
		usage bool
	}{
		{args: nil, want: waitSpec{}},
		{args: []string{"--wait"}, want: waitSpec{block: true}},
		{args: []string{"--wait", "--timeout", "90s"}, want: waitSpec{block: true, timeout: 90 * time.Second}},
		{args: []string{"--timeout", "90s"}, usage: true},
		{args: []string{"--wait", "--timeout", "-1s"}, usage: true},
	}
	for _, tc := range cases {
		got, err := parseWait(t, tc.args...)
		if tc.usage {
			if cli_err.ExitCode(err) != cli_err.KindUsage.ExitCode() {
				t.Errorf("%v: err = %v, want a usage error", tc.args, err)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("%v: waitFrom = %+v, %v; want %+v", tc.args, got, err, tc.want)
		}
	}
}

func TestAwaitTimesOut(t *testing.T) {
	w := waitSpec{block: true, timeout: 10 * time.Millisecond}
	err := w.await(t.Context(), "the finalize of x", func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})
	if cli_err.ExitCode(err) != cli_err.KindTimeout.ExitCode() {
		t.Fatalf("err = %v, want a timeout", err)
	}
	if !strings.Contains(err.Error(), "the finalize of x") || !strings.Contains(err.Error(), "may still be running") {
		t.Errorf("message %q must name the work and say it may still run", err)
	}
}

func TestAwaitKeepsOtherOutcomes(t *testing.T) {
	failed := errors.New("hook exited 1")
	w := waitSpec{block: true, timeout: time.Minute}
	if err := w.await(
		t.Context(),
		"x",
		func(context.Context) error { return failed },
	); !errors.Is(err, failed) ||
		cli_err.ExitCode(err) != cli_err.ExitFailure {
		t.Errorf("a failure within the timeout must stay a failure, got %v", err)
	}
	if err := w.await(t.Context(), "x", func(context.Context) error { return nil }); err != nil {
		t.Errorf("success within the timeout = %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := w.await(ctx, "x", func(ctx context.Context) error { return ctx.Err() })
	if kind, ok := cli_err.KindOf(err); ok && kind == cli_err.KindTimeout {
		t.Errorf("an interrupted wait is not a timeout: %v", err)
	}
}

func TestAwaitTeardown(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "treeman.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	repoID, _ := st.EnsureRepo(ctx, "/tmp/repo", "repo")
	write := func(path, level, eventType, msg string) worktreeRow {
		id, _ := st.EnsureWorktree(ctx, repoID, path, filepath.Base(path), filepath.Base(path))
		if err := st.WriteEvent(ctx, level, eventType, msg, repoID, id, "", 0, nil); err != nil {
			t.Fatal(err)
		}
		st.FlushEvents(ctx)
		return worktreeRow{ID: id, Slug: filepath.Base(path), Path: path}
	}

	done := write("/tmp/repo/a", store.LevelInfo, store.EvtWorktreeDeleteEnd, "deleted")
	c := newCapturedOutput(t, ui.ModePlain)
	if err := awaitDaemonWork(c.ctx, st, teardownWork, done, store.Event{}); err != nil {
		t.Fatalf("delete:end must end the wait: %v", err)
	}
	if !strings.Contains(c.stderr.String(), "torn down: /tmp/repo/a") {
		t.Errorf("stderr = %q, want the torn-down line", c.stderr.String())
	}

	failed := write("/tmp/repo/b", store.LevelError, store.EvtWorktreeDeleteError, "drop refused")
	err = awaitDaemonWork(waitCtx(t), st, teardownWork, failed, store.Event{})
	if err == nil || !strings.Contains(err.Error(), "teardown failed: drop refused") {
		t.Fatalf("want the teardown failure, got %v", err)
	}
}
