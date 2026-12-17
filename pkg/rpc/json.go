package rpc

import "github.com/stubbedev/treeman/pkg/cliout"

// JSON renders s in its documented wire shape.
func (s DaemonStateSnapshot) JSON() cliout.DaemonState {
	watchers := make([]cliout.RepoWatcher, len(s.Watchers))
	for i, w := range s.Watchers {
		watchers[i] = cliout.RepoWatcher{Repo: w.Repo, Worktrees: int64(w.WorktreeCount)}
	}
	finalizes := make([]cliout.InFlightSetup, len(s.InFlightFinalizes))
	for i, f := range s.InFlightFinalizes {
		finalizes[i] = cliout.InFlightSetup{Worktree: f.WorktreePath, StartedAt: cliout.Unix(f.StartedAtUnix)}
	}
	backoffs := make([]cliout.SyncBackoff, len(s.SyncBackoffs))
	for i, b := range s.SyncBackoffs {
		backoffs[i] = cliout.SyncBackoff{Repo: b.RepoPath, ConsecFailures: b.ConsecFailures, NextRetryAt: cliout.Unix(b.NextRetryUnix)}
	}
	skips := s.SyncLastSkips
	if skips == nil {
		skips = map[string]string{}
	}
	return cliout.DaemonState{
		Watchers:          watchers,
		WorktreeWatchers:  cliout.Strings(s.WorktreeWatchers),
		LifecycleWatchers: cliout.Strings(s.LifecycleWatchers),
		InFlightFinalizes: finalizes,
		InFlightTeardowns: cliout.Strings(s.InFlightTeardowns),
		SyncBackoffs:      backoffs,
		SyncLastSkips:     skips,
	}
}

// JSON renders s in its documented wire shape.
func (s SyncRepoStatus) JSON() cliout.SyncRepo {
	worktrees := make([]cliout.SyncWorktree, len(s.Worktrees))
	for i, w := range s.Worktrees {
		worktrees[i] = cliout.SyncWorktree{
			Path:           w.Path,
			Branch:         cliout.String(w.Branch),
			Ahead:          w.Ahead,
			Behind:         w.Behind,
			Dirty:          w.Dirty,
			LastSkipReason: cliout.String(w.LastSkipReason),
		}
	}
	return cliout.SyncRepo{
		Repo:           s.RepoPath,
		Mode:           s.Mode,
		LastFetchAt:    cliout.Unix(s.LastFetchUnix),
		ConsecFailures: s.ConsecFailures,
		NextRetryAt:    cliout.Unix(s.NextRetryUnix),
		Worktrees:      worktrees,
	}
}

// SyncReposJSON renders rows in their wire shape.
func SyncReposJSON(rows []SyncRepoStatus) []cliout.SyncRepo {
	out := make([]cliout.SyncRepo, len(rows))
	for i, r := range rows {
		out[i] = r.JSON()
	}
	return out
}
