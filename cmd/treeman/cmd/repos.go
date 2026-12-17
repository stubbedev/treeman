package cmd

import (
	"context"
	"io"
	"strconv"

	"github.com/urfave/cli/v3"

	"github.com/stubbedev/treeman/internal/ui"
	"github.com/stubbedev/treeman/pkg/cliout"
)

// ReposCmd — `treeman repos` lists every repo enrolled in the SQLite
// registry: active worktree count, main-mode enrollment, cached
// snapshots, and last recorded activity. The same surface is wired
// under `treeman registry list` so it's discoverable from both ends.
func ReposCmd() *cli.Command {
	c := reposListCommand()
	c.Name = "repos"
	c.Usage = "list repos enrolled in treeman"
	return c
}

// RegistryListCmd is the `treeman registry list` spelling of the same
// command. Kept separate from ReposCmd so each parent gets its own
// *cli.Command instance (urfave/cli mutates commands during setup).
func RegistryListCmd() *cli.Command {
	c := reposListCommand()
	c.Name = "list"
	c.Aliases = []string{"ls"}
	c.Usage = "list repos enrolled in the registry"
	return c
}

func reposListCommand() *cli.Command {
	return withResult[[]cliout.Repo](&cli.Command{
		Description: `Reads the SQLite registry directly (no daemon round-trip), so it
works while the daemon is down. A repo is enrolled the first time
treeman touches it (worktree create, prepare, or daemon watch); drop one
with ` + "`treeman registry remove`" + `.`,
		Action: func(ctx context.Context, c *cli.Command) error {
			rows, err := collectRepoRows(ctx)
			if err != nil {
				return err
			}
			out := ui.OutputFrom(ctx)
			if len(rows) == 0 {
				out.Info("no repos enrolled")
				out.Hint("%s", "enroll one by running `treeman init` then `treeman prepare` inside a repo")
			}
			docs := make([]cliout.Repo, len(rows))
			for i, r := range rows {
				docs[i] = r.doc
			}
			return out.Result(docs, func(io.Writer) { renderRepoTable(out, rows) })
		},
	})
}

// repoRow is one registered repo: its document, and the newest event
// time the table renders as an age.
type repoRow struct {
	doc         cliout.Repo
	lastEventMs int64
}

// collectRepoRows reads every registered repo plus its aggregate
// counts in one query. Reads the store directly — same rationale as
// collectStatus: the listing must work while the daemon restarts.
func collectRepoRows(ctx context.Context) ([]repoRow, error) {
	st, closeStore, err := openLogStore(ctx)
	if err != nil {
		return nil, err
	}
	defer closeStore()

	rows, err := st.DB.QueryContext(ctx, `
		SELECT r.id, r.name, r.path, r.registered_at,
			(SELECT COUNT(*) FROM worktrees w WHERE w.repo_id = r.id AND w.deleted_at IS NULL),
			(SELECT COUNT(*) FROM worktrees w WHERE w.repo_id = r.id AND w.deleted_at IS NULL AND w.is_main = 1),
			(SELECT COUNT(*) FROM snapshots s WHERE s.repo_id = r.id),
			COALESCE((SELECT MAX(e.ts) FROM events e WHERE e.repo_id = r.id), 0)
		FROM repos r ORDER BY r.path`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []repoRow
	for rows.Next() {
		var (
			r            repoRow
			mains        int
			registeredMs int64
		)
		if err := rows.Scan(&r.doc.ID, &r.doc.Name, &r.doc.Path, &registeredMs,
			&r.doc.Worktrees, &mains, &r.doc.Snapshots, &r.lastEventMs); err != nil {
			return nil, err
		}
		r.doc.MainEnrolled = mains > 0
		r.doc.RegisteredAt = cliout.UnixMilli(registeredMs)
		r.doc.LastEventAt = cliout.UnixMilli(r.lastEventMs)
		out = append(out, r)
	}
	return out, rows.Err()
}

// renderRepoTable prints the `treeman repos` table. Column style
// mirrors renderWtTable: cyan identity column, dim timestamps and
// paths, the main marker for main-mode enrollment.
func renderRepoTable(out *ui.Output, all []repoRow) {
	anyMain := false
	for _, r := range all {
		anyMain = anyMain || r.doc.MainEnrolled
	}
	showMain := showMainColumn(out, anyMain)
	headers := []string{"REPO"}
	if showMain {
		headers = append(headers, "MAIN")
	}
	headers = append(headers, "WORKTREES", "SNAPSHOTS", "LAST", "PATH")
	tbl := ui.NewTable(headers...)
	for _, r := range all {
		cells := []string{ui.Cyan(r.doc.Name)}
		if showMain {
			cells = append(cells, mainCell(r.doc.MainEnrolled))
		}
		// lastLabel's second arg is epoch millis — matches events.ts.
		cells = append(cells,
			strconv.Itoa(r.doc.Worktrees),
			strconv.Itoa(r.doc.Snapshots),
			ui.Dim(lastLabel(0, r.lastEventMs)),
			r.doc.Path,
		)
		tbl.Row(cells...)
	}
	out.Table(tbl)
}
