package rpc

import "github.com/stubbedev/treeman/pkg/cli_out"

// JSON renders s in its documented wire shape.
func (s DaemonStateSnapshot) JSON() cli_out.DaemonState {
	watchers := make([]cli_out.RepoWatcher, len(s.Watchers))
	for i, w := range s.Watchers {
		watchers[i] = cli_out.RepoWatcher{Repo: w.Repo, Worktrees: int64(w.WorktreeCount)}
	}
	finalizes := make([]cli_out.InFlightSetup, len(s.InFlightFinalizes))
	for i, f := range s.InFlightFinalizes {
		finalizes[i] = cli_out.InFlightSetup{Worktree: f.WorktreePath, StartedAt: cli_out.Unix(f.StartedAtUnix)}
	}
	backoffs := make([]cli_out.SyncBackoff, len(s.SyncBackoffs))
	for i, b := range s.SyncBackoffs {
		backoffs[i] = cli_out.SyncBackoff{Repo: b.RepoPath, ConsecFailures: b.ConsecFailures, NextRetryAt: cli_out.Unix(b.NextRetryUnix)}
	}
	skips := s.SyncLastSkips
	if skips == nil {
		skips = map[string]string{}
	}
	services := make(map[string]int, len(s.Services))
	for path, n := range s.Services {
		services[path] = int(n)
	}
	return cli_out.DaemonState{
		Watchers:          watchers,
		WorktreeWatchers:  cli_out.Strings(s.WorktreeWatchers),
		LifecycleWatchers: cli_out.Strings(s.LifecycleWatchers),
		InFlightFinalizes: finalizes,
		InFlightTeardowns: cli_out.Strings(s.InFlightTeardowns),
		SyncBackoffs:      backoffs,
		SyncLastSkips:     skips,
		Services:          services,
	}
}

// JSON renders s in its documented CLI shape.
func (s ServiceStatus) JSON() cli_out.ServiceStatus {
	return cli_out.ServiceStatus{
		Worktree:     s.Worktree,
		Slug:         s.Slug,
		Name:         s.Name,
		State:        s.State,
		Port:         portInt64(s.Port),
		InternalPort: portInt64(s.InternalPort),
		PID:          cli_out.Int64(int64(s.PID)),
		Conns:        s.Conns,
		StartedAt:    cli_out.UnixMilli(s.StartedAtMs),
		IdleAt:       cli_out.UnixMilli(s.IdleAtMs),
		With:         cli_out.String(s.With),
		Error:        cli_out.String(s.Error),
		LogPath:      cli_out.String(s.LogPath),
	}
}

func portInt64(port uint16) *int64 {
	if port == 0 {
		return nil
	}
	return cli_out.Int64(int64(port))
}

// ServiceStatusesJSON renders rows in their CLI shape.
func ServiceStatusesJSON(rows []ServiceStatus) []cli_out.ServiceStatus {
	out := make([]cli_out.ServiceStatus, len(rows))
	for i, r := range rows {
		out[i] = r.JSON()
	}
	return out
}

// JSON renders s in its documented wire shape.
func (s SyncRepoStatus) JSON() cli_out.SyncRepo {
	worktrees := make([]cli_out.SyncWorktree, len(s.Worktrees))
	for i, w := range s.Worktrees {
		worktrees[i] = cli_out.SyncWorktree{
			Path:           w.Path,
			Branch:         cli_out.String(w.Branch),
			Ahead:          w.Ahead,
			Behind:         w.Behind,
			Dirty:          w.Dirty,
			LastSkipReason: cli_out.String(w.LastSkipReason),
		}
	}
	return cli_out.SyncRepo{
		Repo:           s.RepoPath,
		Mode:           s.Mode,
		LastFetchAt:    cli_out.Unix(s.LastFetchUnix),
		ConsecFailures: s.ConsecFailures,
		NextRetryAt:    cli_out.Unix(s.NextRetryUnix),
		Worktrees:      worktrees,
	}
}

// SyncReposJSON renders rows in their wire shape.
func SyncReposJSON(rows []SyncRepoStatus) []cli_out.SyncRepo {
	out := make([]cli_out.SyncRepo, len(rows))
	for i, r := range rows {
		out[i] = r.JSON()
	}
	return out
}
