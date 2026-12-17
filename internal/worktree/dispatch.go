package worktree

import (
	"context"
	"errors"
	"fmt"

	"github.com/stubbedev/treeman/pkg/rpc"
)

// DispatchFinalize hands setup + prepare to the daemon. Returns true
// when the daemon successfully queued the work.
func DispatchFinalize(ctx context.Context, repoRoot, wtPath string, env map[string]string, sink Sink) bool {
	req := rpc.Plan(false, rpc.One(rpc.WorktreeFinalizeTask(repoRoot, wtPath, env)))
	return dispatchToDaemon(ctx, req,
		"setup + prepare detached to daemon — follow with `treeman logs tail --follow`", sink)
}

// DispatchTeardown is the wt-delete twin of DispatchFinalize.
func DispatchTeardown(ctx context.Context, repoRoot, wtPath string, force bool, env map[string]string, sink Sink) bool {
	task := rpc.Task{
		Type:         rpc.TaskWorktreeTeardown,
		RepoPath:     repoRoot,
		WorktreePath: wtPath,
		InheritedEnv: env,
	}
	if force {
		task.Params = map[string]string{rpc.ParamForce: "1"}
	}
	return dispatchToDaemon(ctx, rpc.Plan(false, rpc.One(task)),
		"teardown + DB teardown + git remove detached to daemon — follow with `treeman logs tail --follow`", sink)
}

// startDaemonWatchers asks a running daemon to start the watchers of
// the worktree at wtPath, so one set up in this process watches its
// inputs at once. Without a running daemon there is nothing to do: the
// daemon starts every worktree's watchers from the store at boot.
func startDaemonWatchers(ctx context.Context, repoRoot, wtPath string) error {
	resp, err := rpc.Call(ctx, rpc.WatcherStart(repoRoot, wtPath))
	if errors.Is(err, rpc.ErrDaemonUnreachable) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("ask the daemon to watch the inputs of %s: %w", wtPath, err)
	}
	if err := resp.Failure(); err != nil {
		return fmt.Errorf("ask the daemon to watch the inputs of %s: %w", wtPath, err)
	}
	return nil
}

// CallWithStart issues an RPC and, on a connection failure, starts the
// daemon once and retries. This is the single home of the "autostart
// treemand" policy — CLI and MCP both route their plan submissions
// through it instead of hand-rolling the retry.
func CallWithStart(ctx context.Context, req rpc.Request) (rpc.Response, error) {
	resp, err := rpc.Call(ctx, req)
	if !errors.Is(err, rpc.ErrDaemonUnreachable) {
		return resp, err
	}
	if startErr := EnsureDaemon(ctx); startErr != nil {
		return rpc.Response{}, fmt.Errorf("%w; starting it failed: %w", err, startErr)
	}
	return rpc.Call(ctx, req)
}

// dispatchToDaemon submits a queued plan, emits okMsg via sink, and
// returns true when the daemon accepted it (KindPlanQueued). Returns
// false on error so the caller can decide how to handle an unreachable
// daemon (delete falls back to an in-process teardown; create
// surfaces a hard error).
func dispatchToDaemon(ctx context.Context, req rpc.Request, okMsg string, sink Sink) bool {
	if sink == nil {
		sink = NoopSink{}
	}
	resp, err := CallWithStart(ctx, req)
	if err != nil {
		sink.Warn("daemon RPC failed: %v", err)
		return false
	}
	if resp.Kind == rpc.KindPlanQueued {
		sink.OK("queued: %s", okMsg)
		return true
	}
	if resp.Kind == rpc.KindError {
		sink.Warn("daemon: %s", resp.Message)
	}
	return false
}
