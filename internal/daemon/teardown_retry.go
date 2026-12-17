package daemon

import (
	"context"
	"log/slog"

	"github.com/stubbedev/treeman/internal/enginecleanup"
	"github.com/stubbedev/treeman/internal/store"
)

// RetryPendingTeardowns runs retryPendingTeardowns for every registered
// repo, so an engine cleanup the previous daemon was stopped in the
// middle of resumes at boot instead of at the first GC tick.
func RetryPendingTeardowns(ctx context.Context, st *State) {
	forEachRepoConfig(ctx, st, func(ctx context.Context, repo registeredRepo) {
		retryPendingTeardowns(ctx, st, repo)
	})
}

// retryPendingTeardowns re-runs the engine cleanup of every deleted
// worktree in the repo whose cleanup has not finished: one a crash or a
// shutdown cut off, or one whose drop failed (a server at its
// connection limit, an engine that was down). Teardown is idempotent,
// so namespaces an earlier attempt did drop are no-ops. A success
// clears the worktree's teardown_error; a failure keeps it for the next
// sweep. The delete-after-engines hooks run only when no earlier
// attempt finished; the checkout is gone either way.
func retryPendingTeardowns(ctx context.Context, st *State, repo registeredRepo) {
	pending, err := st.Store.ListPendingTeardowns(ctx, repo.id)
	if err != nil {
		slog.Warn("teardown retry: list pending", "repo_id", repo.id, "err", err)
		return
	}
	for _, p := range pending {
		if ctx.Err() != nil {
			return
		}
		retryTeardown(ctx, st, repo, p)
	}
}

func retryTeardown(ctx context.Context, st *State, repo registeredRepo, p store.PendingTeardown) {
	t := enginecleanup.Target{
		RepoRoot: repo.root, WtPath: p.Path, Slug: p.Slug,
		RepoID: p.RepoID, WtID: p.WorktreeID, IsMain: p.IsMain, HooksOwed: p.HooksOwed(),
	}
	c, ok := st.engineCleanups.claimIdle(keyOf(t), t.WtPath)
	if !ok {
		return
	}
	defer st.engineCleanups.release(c)
	payload := map[string]string{"slug": p.Slug, "previous_error": p.Error}
	warn := func(err error) {
		payload["error"] = err.Error()
		_ = st.Store.WriteEvent(ctx, store.LevelWarn, store.EvtDBTeardownRetry,
			"retried the engine cleanup of deleted worktree "+p.Path+"; still failing: "+err.Error(),
			p.RepoID, p.WorktreeID, "", 0, payload)
	}
	if t.HooksOwed {
		env, err := st.Store.LoadInheritedEnv(ctx, p.WorktreeID)
		if err != nil {
			warn(err)
			return
		}
		t.Env = env
	}
	running, err := st.beginCleanup(ctx, c, t)
	if err != nil {
		warn(err)
		return
	}
	if !running {
		return
	}
	if err := st.cleanEngines(ctx, repo.cfg, t); err != nil {
		warn(err)
		return
	}
	_ = st.Store.WriteEvent(ctx, store.LevelInfo, store.EvtDBTeardownRetry,
		"retried the engine cleanup of deleted worktree "+p.Path+"; databases dropped",
		p.RepoID, p.WorktreeID, "", 0, payload)
}
