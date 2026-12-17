package cmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/internal/ui"
	"github.com/stubbedev/treeman/pkg/cli_out"
	"github.com/stubbedev/treeman/pkg/rpc"
)

// SyncCmd — `treeman worktree sync [path]` runs an on-demand git fetch +
// advance against the targeted scope (cwd's repo by default, or every
// registered repo with --all). Surfaces the per-repo result so the
// user sees "advanced" vs "skipped (dirty)" without rummaging in
// logs_query.
// syncStatusFlagName prints the sync state without fetching.
const syncStatusFlagName = "status"

func SyncCmd() *cli.Command {
	cmd := withResult[cli_out.Sync](&cli.Command{
		Name:  "sync",
		Usage: "Fetch and advance worktrees to upstream",
		Flags: []cli.Flag{
			&cli.BoolFlag{Name: "all", Aliases: []string{"a"}, Usage: "sync every registered repo"},
			&cli.BoolFlag{Name: syncStatusFlagName, Aliases: []string{"s"}, Usage: "print sync status only; do not fetch"},
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			target, err := resolveSyncTarget(optionalPathSpec.first(c), c.Bool("all"))
			if err != nil {
				return err
			}

			if c.Bool(syncStatusFlagName) {
				return syncStatusAction(ctx, target)
			}

			resp, err := rpc.Call(ctx, rpc.Request{
				Method:  rpc.MethodSyncNow,
				SyncNow: &rpc.SyncNowArgs{Path: target},
			})
			if err != nil {
				return daemonCallError(err)
			}
			if err := resp.Failure(); err != nil {
				return fmt.Errorf("daemon: %w", err)
			}
			out := ui.OutputFrom(ctx)
			for _, e := range resp.SyncErrors {
				out.Warn("%s", e)
			}
			doc := cli_out.Sync{Repos: rpc.SyncReposJSON(resp.SyncedRepos), Errors: cli_out.Strings(resp.SyncErrors)}
			return out.Result(doc, func(w io.Writer) { renderSyncStatuses(out, w, resp.SyncedRepos) })
		},
	}, variant[[]cli_out.SyncRepo](syncStatusFlagName))
	return withSeeAlso(withExamples(withArgs(cmd, optionalPathSpec),
		`treeman worktree sync`,
		`treeman worktree sync --all`,
		`treeman worktree sync --status`,
	), "treeman worktree list", "treeman logs tail")
}

// resolveSyncTarget maps the command line onto SyncNowArgs.Path: a
// given path as-is, --all as the empty every-repo scope, and otherwise
// the repo containing the current directory. Failing to find that repo
// is an error, never a silent widening to every registered repo.
func resolveSyncTarget(path string, all bool) (string, error) {
	switch {
	case path != "" && all:
		return "", cli_err.Usagef("--all and a path (%s) are mutually exclusive", path)
	case all:
		return "", nil
	case path != "":
		return absPath(path)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("resolve the current directory to scope the sync to its repo: %w", err)
	}
	root, err := DiscoverRepoRoot(cwd)
	if err != nil {
		return "", fmt.Errorf("scope the sync to the current repo (pass a path, or --all for every registered repo): %w", err)
	}
	return root, nil
}

func syncStatusAction(ctx context.Context, target string) error {
	resp, err := rpc.Call(ctx, rpc.Request{
		Method:     rpc.MethodSyncStatus,
		SyncStatus: &rpc.SyncStatusArgs{RepoPath: target},
	})
	if err != nil {
		return daemonCallError(err)
	}
	if err := resp.Failure(); err != nil {
		return fmt.Errorf("daemon: %w", err)
	}
	out := ui.OutputFrom(ctx)
	return out.Result(rpc.SyncReposJSON(resp.SyncedRepos), func(w io.Writer) { renderSyncStatuses(out, w, resp.SyncedRepos) })
}

func renderSyncStatuses(out *ui.Output, w io.Writer, rows []rpc.SyncRepoStatus) {
	if len(rows) == 0 {
		out.Notice("no registered repos")
		out.Tip("%s", "enroll one by running `treeman init` then `treeman db prepare` inside a repo")
		return
	}
	for _, r := range rows {
		last := "never"
		if r.LastFetchUnix > 0 {
			last = time.Unix(r.LastFetchUnix, 0).Format(time.RFC3339)
		}
		retry := ""
		if r.NextRetryUnix > 0 {
			retry = " " + ui.Yellow(fmt.Sprintf("backoff_until=%s (failures=%d)",
				time.Unix(r.NextRetryUnix, 0).Format(time.RFC3339), r.ConsecFailures))
		}
		_, _ = fmt.Fprintf(w, "%s  %s%s\n", ui.Bold(r.RepoPath),
			ui.Dim(fmt.Sprintf("mode=%s last_fetch=%s", r.Mode, last)), retry)
		for _, wt := range r.Worktrees {
			tag := ""
			switch {
			case wt.LastSkipReason != "":
				tag = " " + ui.Yellow("skip="+wt.LastSkipReason)
			case wt.Ahead == 0 && wt.Behind == 0 && !wt.Dirty:
				tag = " " + ui.Green("in-sync")
			}
			pos := fmt.Sprintf("ahead=%d behind=%d dirty=%v", wt.Ahead, wt.Behind, wt.Dirty)
			_, _ = fmt.Fprintf(w, "    %s  %s %s%s\n", wt.Path, ui.Cyan(wt.Branch), ui.Dim(pos), tag)
		}
	}
}
