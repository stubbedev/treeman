package cmd

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/services"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/template"
	"github.com/stubbedev/treeman/internal/ui"
	"github.com/stubbedev/treeman/pkg/cli_out"
	"github.com/stubbedev/treeman/pkg/rpc"
)

// defaultIconFormat is the built-in `icon` line when the user hasn't
// declared a `status.formats.icon` override. Rendered through the same
// `{key}` engine as a custom format so the two paths can't diverge.
// Leads each segment with the bucket glyph, then the label and count.
const defaultIconFormat = "{icon_stable} {label_stable}: {stable}{sep}{icon_up} {label_up}: {up}{sep}{icon_down} {label_down}: {down}{sep}{icon_failed} {label_failed}: {failed}"

type statusWt struct {
	Branch   string
	Slug     string
	State    string
	Bucket   string
	IsMain   bool
	Path     string
	Services int
	// AgeTs is the unix-ms of the worktree's latest lifecycle event —
	// the "how long has it been in this state" input for the table
	// format's AGE column (#57). 0 when no event exists yet.
	AgeTs int64
}

type statusRepo struct {
	Repo      string
	Total     int
	Worktrees []statusWt
}

type statusData struct {
	Total    int
	Stable   int
	Up       int
	Down     int
	Failed   int
	Services int
	Class    string
	Repos    []statusRepo
}

// JSON renders d in its documented wire shape.
func (d statusData) JSON() cli_out.Status {
	repos := make([]cli_out.StatusRepo, len(d.Repos))
	for i, r := range d.Repos {
		wts := make([]cli_out.StatusWorktree, len(r.Worktrees))
		for j, w := range r.Worktrees {
			wts[j] = cli_out.StatusWorktree{
				Branch: cli_out.String(w.Branch), Slug: w.Slug, State: w.State, Bucket: w.Bucket,
				IsMain: w.IsMain, Path: w.Path, StateChangedAt: cli_out.UnixMilli(w.AgeTs),
			}
		}
		repos[i] = cli_out.StatusRepo{Repo: r.Repo, Total: r.Total, Worktrees: wts}
	}
	return cli_out.Status{
		Total: d.Total, Stable: d.Stable, Up: d.Up, Down: d.Down, Failed: d.Failed,
		Class: cli_out.String(d.Class), Repos: repos,
	}
}

// noBranch stands in for a detached worktree's branch in text.
const noBranch = "-"

// StatusCmd — `treeman status [--format ...]`. Aggregates worktree
// health across every registered repo and renders it for a status-bar
// widget. The default `icon` and `hover` formats print plain text
// (like `cal`); `waybar` emits the `{text,tooltip,class}` JSON a
// waybar custom module consumes; the global --json emits the raw shape.
func StatusCmd() *cli.Command {
	return withSeeAlso(withExamples(withResult[cli_out.Status](&cli.Command{
		Name:  "status",
		Usage: "Summarize worktree health across all repos",
		Description: `Aggregates every active worktree across all registered repos into
four buckets — stable (ready), up (queued or preparing), down (queued
or tearing down), failed (last finalize or teardown errored) — and
renders them. A deleted worktree stays listed, tearing down, until
the background drop of its databases has finished, and as failed
while that drop keeps failing.

Formats (--format):
  table   aligned per-worktree table, colored states + relative age
          (default when stdout is a TTY)
  icon    one-line counter, plain text (default when piped)
  hover   per-repo grouped detail, plain text (the "cal-style" block)
  waybar  {"text","tooltip","class"} JSON for a waybar custom module
  <name>  a custom single-line {key} format from status.formats

The global --json prints the raw aggregated shape (counts + per-repo
worktrees) whatever the format.

Icons, labels, separators, the hover header/row templates, and custom
formats are all configured under the global config's status: block.`,
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:    "format",
				Aliases: []string{"o"},
				Value:   "",
				Usage:   "table | icon | hover | waybar | <name from status.formats> (default: table on a TTY, else icon)",
			},
			repoFilterFlag("worktrees"),
			&cli.BoolFlag{
				Name:  "watch",
				Usage: "re-render in place on an interval until Ctrl-C (terminal formats only; see --watch-interval)",
			},
			&cli.DurationFlag{
				Name:    "watch-interval",
				Aliases: []string{"n"},
				Value:   time.Second,
				Usage:   "refresh interval for --watch (e.g. 2s, 500ms)",
			},
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			gcfg, err := config.LoadGlobal()
			if err != nil {
				return err
			}
			out := ui.OutputFrom(ctx)
			format := c.String("format")
			if format == "" {
				// Humans get the table, scripts keep the icon line — a
				// piped `treeman status` must not change shape.
				format = "icon"
				if out.Mode() == ui.ModeHuman {
					format = "table"
				}
			}
			if c.Bool("watch") {
				// Machine shapes are one-shot (a widget or a jq pipeline
				// re-invokes the command itself); --watch is the terminal
				// experience.
				if format == "waybar" || out.Mode() == ui.ModeJSON {
					return cli_err.Usagef(
						"--watch is for terminal formats (table/icon/hover); --format waybar and --json are one-shot machine shapes",
					)
				}
				return watchStatus(ctx, c.String(repoFilterFlagName), format, gcfg.Status, out.Mode(), c.Duration("watch-interval"))
			}
			needServices := out.Mode() != ui.ModeJSON && statusNeedsServices(format, gcfg.Status)
			data, err := collectStatusWithServices(ctx, c.String(repoFilterFlagName), needServices)
			if err != nil {
				return err
			}
			text, err := renderStatus(format, data, gcfg.Status, out.Mode())
			if err != nil {
				return err
			}
			return out.Result(data.JSON(), func(w io.Writer) { printLines(w, []string{text}) })
		},
	}), `treeman status`, `treeman status --format waybar`, `treeman status --watch`), "treeman worktree list", "treeman daemon status")
}

// watchStatus re-collects + re-renders on a ticker, redrawing in place
// via ANSI cursor-home (NO_COLOR / non-TTY degrades to plain repeated
// prints, still correct — just scrollier). Ctrl-C ends the loop; a
// store error prints once and keeps retrying so a daemon restart
// doesn't kill the watch.
func watchStatus(ctx context.Context, repoFilter, format string, cfg config.StatusConfig, mode ui.Mode, interval time.Duration) error {
	out := ui.OutputFrom(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	needServices := mode != ui.ModeJSON && statusNeedsServices(format, cfg)
	for {
		data, err := collectStatusWithServices(ctx, repoFilter, needServices)
		if err == nil {
			text, rerr := renderStatus(format, data, cfg, out.Mode())
			if rerr == nil {
				_, _ = fmt.Fprint(out.Stdout(), "\x1b[H\x1b[2J"+text+"\n")
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// collectStatus reads every active worktree (across all repos) and
// derives its bucket. Reads the store directly — no daemon round-trip
// — so the widget keeps working while the daemon is restarting.
func collectStatus(ctx context.Context, repoFilter string) (statusData, error) {
	return collectStatusWithServices(ctx, repoFilter, false)
}

func collectStatusWithServices(ctx context.Context, repoFilter string, needServices bool) (statusData, error) {
	dbPath, err := store.DefaultDBPath()
	if err != nil {
		return statusData{}, err
	}
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		return statusData{}, err
	}
	defer func() { _ = st.Close() }()

	//nolint:gosec // only the compile-time store.ListedWorktree predicate is concatenated; values are parameterized
	query := `
		SELECT w.id, COALESCE(w.slug,''), COALESCE(w.branch,''), w.path, w.is_main, r.path
		FROM worktrees w JOIN repos r ON r.id = w.repo_id
		WHERE ` + store.ListedWorktree
	args := []any{}
	if repoFilter != "" {
		query += ` AND r.path = ? COLLATE NOCASE`
		args = append(args, repoFilter)
	}
	query += `
		ORDER BY r.path, w.is_main DESC, w.branch`
	rows, err := st.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return statusData{}, err
	}
	defer func() { _ = rows.Close() }()

	var (
		data      statusData
		repoOrder []string
		byRepo    = map[string]*statusRepo{}
	)
	ids := make([]int64, 0, 16)
	var scanned []statusWtWithID
	for rows.Next() {
		var r statusWtWithID
		if err := rows.Scan(&r.id, &r.wt.Slug, &r.wt.Branch, &r.wt.Path, &r.wt.IsMain, &r.repoPath); err != nil {
			return statusData{}, err
		}
		ids = append(ids, r.id)
		scanned = append(scanned, r)
	}
	if err := rows.Err(); err != nil {
		return statusData{}, err
	}
	// One query for every row's latest lifecycle event — the bar widget
	// used to pay one QueryEvents per worktree per tick.
	latest, err := st.LatestWorktreeStates(ctx, ids)
	if err != nil {
		return statusData{}, err
	}
	for _, r := range scanned {
		state, bucket := store.DeriveWorktreeState(latest[r.id])
		data.Total++
		switch bucket {
		case store.BucketStable:
			data.Stable++
		case store.BucketUp:
			data.Up++
		case store.BucketDown:
			data.Down++
		case store.BucketFailed:
			data.Failed++
		}
		rs, ok := byRepo[r.repoPath]
		if !ok {
			rs = &statusRepo{Repo: filepath.Base(r.repoPath)}
			byRepo[r.repoPath] = rs
			repoOrder = append(repoOrder, r.repoPath)
		}
		rs.Total++
		r.wt.State = state
		r.wt.Bucket = bucket
		r.wt.AgeTs = latest[r.id].Ts
		rs.Worktrees = append(rs.Worktrees, r.wt)
	}
	for _, rp := range repoOrder {
		data.Repos = append(data.Repos, *byRepo[rp])
	}
	data.Class = worstClass(data)
	if needServices {
		counts, total, err := runningServiceCounts(ctx, repoFilter)
		if err != nil {
			return statusData{}, err
		}
		data.Services = total
		for ri := range data.Repos {
			for wi := range data.Repos[ri].Worktrees {
				wt := &data.Repos[ri].Worktrees[wi]
				wt.Services = counts[wt.Path]
			}
		}
	}
	return data, nil
}

func runningServiceCounts(ctx context.Context, repoPath string) (map[string]int, int, error) {
	resp, err := rpc.Call(ctx, rpc.Request{
		Method:      rpc.MethodServiceList,
		ServiceList: &rpc.ServiceListArgs{RepoPath: repoPath},
	})
	if err != nil {
		if errors.Is(err, rpc.ErrDaemonUnreachable) {
			return map[string]int{}, 0, nil
		}
		return nil, 0, fmt.Errorf("list running services: %w", err)
	}
	if err := resp.Failure(); err != nil {
		return nil, 0, fmt.Errorf("list running services: %w", err)
	}
	if resp.Kind != rpc.KindServices {
		return nil, 0, fmt.Errorf("list running services: unexpected response %q", resp.Kind)
	}
	counts := map[string]int{}
	total := 0
	for _, s := range resp.Services {
		if s.State == string(services.StateRunning) {
			counts[s.Worktree]++
			total++
		}
	}
	return counts, total, nil
}

func statusNeedsServices(format string, cfg config.StatusConfig) bool {
	if format == "table" {
		return false
	}
	if format == "hover" || format == "waybar" {
		if strings.Contains(cfg.Header, "{services}") || strings.Contains(cfg.Row, "{services}") {
			return true
		}
	}
	if format == "waybar" {
		return statusTemplateNeedsServices("icon", cfg)
	}
	return statusTemplateNeedsServices(format, cfg)
}

func statusTemplateNeedsServices(format string, cfg config.StatusConfig) bool {
	if tmpl, ok := cfg.Formats[format]; ok && format != "hover" && format != "waybar" && format != "table" {
		return strings.Contains(tmpl, "{services}")
	}
	if format == "" || format == "icon" {
		return strings.Contains(defaultIconFormat, "{services}")
	}
	return false
}

// statusWtWithID pairs a status row with the ids/paths needed for the
// batched-event second pass.
type statusWtWithID struct {
	wt       statusWt
	id       int64
	repoPath string
}

// worstClass is the waybar `class` (and `{class}` token): the most
// severe non-resting condition present. failed > active (up|down) >
// "" (all stable). Matches the existing waybar CSS selectors.
func worstClass(d statusData) string {
	switch {
	case d.Failed > 0:
		return "failed"
	case d.Up > 0 || d.Down > 0:
		return "active"
	default:
		return ""
	}
}

// renderStatus dispatches on the format name. The structured/multi-line
// built-ins (hover, waybar, json) are reserved; everything else is a
// single-line `{key}` template — either a `status.formats` entry
// (which may override `icon`) or the default icon line.
func renderStatus(format string, d statusData, cfg config.StatusConfig, mode ui.Mode) (string, error) {
	switch format {
	case "table":
		return renderStatusTable(d, cfg, mode), nil
	case "hover":
		return renderHover(d, cfg)
	case "waybar":
		return renderWaybar(d, cfg)
	}
	if tmpl, ok := cfg.Formats[format]; ok {
		return template.RenderMap(tmpl, statusTokens(d, cfg))
	}
	if format == "" || format == "icon" {
		return template.RenderMap(defaultIconFormat, statusTokens(d, cfg))
	}
	return "", cli_err.Usagef("unknown --format %q (table|icon|hover|waybar or a name from status.formats)", format)
}

// renderStatusTable renders the human-facing aligned table (#57):
// bucket icon, ui.Status-colored state, branch, slug, relative age,
// repo — one row per worktree. Color tokens are ANSI-safe through
// ui.Table's width math, so NO_COLOR stays aligned too.
func renderStatusTable(d statusData, cfg config.StatusConfig, mode ui.Mode) string {
	icons := map[string]string{
		store.BucketStable: cfg.Icons.Stable,
		store.BucketUp:     cfg.Icons.Up,
		store.BucketDown:   cfg.Icons.Down,
		store.BucketFailed: cfg.Icons.Failed,
	}
	tbl := ui.NewTable("", "STATE", "BRANCH", "SLUG", "AGE", "REPO")
	for _, repo := range d.Repos {
		for _, wt := range repo.Worktrees {
			age := "—"
			if wt.AgeTs > 0 {
				age = lastLabel(wt.AgeTs/1000, 0)
			}
			tbl.Row(
				icons[wt.Bucket],
				ui.Status(wt.State),
				cmp.Or(wt.Branch, noBranch),
				wt.Slug,
				age,
				repo.Repo,
			)
		}
	}
	var b strings.Builder
	if mode == ui.ModeHuman {
		tbl.SetWidth(ui.TermWidth()).Render(&b)
	} else {
		tbl.RenderTSV(&b)
	}
	return strings.TrimRight(b.String(), "\n")
}

// renderWaybar assembles the `{text,tooltip,class}` object a waybar
// custom module reads. text reuses the icon line (honoring any
// `status.formats.icon` override); tooltip is the hover block.
func renderWaybar(d statusData, cfg config.StatusConfig) (string, error) {
	text, err := renderStatus("icon", d, cfg, ui.ModePlain)
	if err != nil {
		return "", err
	}
	tooltip, err := renderHover(d, cfg)
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(struct {
		Text    string `json:"text"`
		Tooltip string `json:"tooltip"`
		Class   string `json:"class"`
	}{Text: text, Tooltip: tooltip, Class: d.Class})
	return string(b), err
}

// renderHover renders the multi-line, per-repo detail block. The repo
// header and each worktree row come from the configured `{key}`
// templates; repos are separated by a blank line.
func renderHover(d statusData, cfg config.StatusConfig) (string, error) {
	blocks := make([]string, 0, len(d.Repos))
	for _, repo := range d.Repos {
		hdr, err := template.RenderMap(cfg.Header, repoTokens(repo))
		if err != nil {
			return "", err
		}
		lines := make([]string, 0, len(repo.Worktrees)+1)
		lines = append(lines, hdr)
		for _, wt := range repo.Worktrees {
			row, err := template.RenderMap(cfg.Row, wtTokens(wt, cfg))
			if err != nil {
				return "", err
			}
			lines = append(lines, row)
		}
		blocks = append(blocks, strings.Join(lines, "\n"))
	}
	return strings.Join(blocks, "\n\n"), nil
}

// statusTokens is the `{key}` namespace for single-line formats (the
// icon line and any custom `status.formats` entry).
func statusTokens(d statusData, cfg config.StatusConfig) map[string]string {
	return map[string]string{
		"total":        strconv.Itoa(d.Total),
		"stable":       strconv.Itoa(d.Stable),
		"up":           strconv.Itoa(d.Up),
		"down":         strconv.Itoa(d.Down),
		"failed":       strconv.Itoa(d.Failed),
		"icon_stable":  cfg.Icons.Stable,
		"icon_up":      cfg.Icons.Up,
		"icon_down":    cfg.Icons.Down,
		"icon_failed":  cfg.Icons.Failed,
		"icon":         worstIcon(d, cfg),
		"label_stable": cfg.Labels.Stable,
		"label_up":     cfg.Labels.Up,
		"label_down":   cfg.Labels.Down,
		"label_failed": cfg.Labels.Failed,
		"services":     strconv.Itoa(d.Services),
		"class":        d.Class,
		"sep":          cfg.Separator,
	}
}

// repoTokens is the `{key}` namespace for a hover repo header.
func repoTokens(r statusRepo) map[string]string {
	var stable, up, down, failed, running int
	for _, wt := range r.Worktrees {
		running += wt.Services
		switch wt.Bucket {
		case store.BucketStable:
			stable++
		case store.BucketUp:
			up++
		case store.BucketDown:
			down++
		case store.BucketFailed:
			failed++
		}
	}
	return map[string]string{
		"repo":     r.Repo,
		"total":    strconv.Itoa(r.Total),
		"stable":   strconv.Itoa(stable),
		"up":       strconv.Itoa(up),
		"down":     strconv.Itoa(down),
		"failed":   strconv.Itoa(failed),
		"services": strconv.Itoa(running),
	}
}

// wtTokens is the `{key}` namespace for a hover worktree row.
// {main} resolves to the configured marker only on the main worktree;
// {state_suffix} is a parenthesised state for any non-stable row.
func wtTokens(wt statusWt, cfg config.StatusConfig) map[string]string {
	main := ""
	if wt.IsMain {
		main = cfg.MainMarker
	}
	suffix := ""
	if wt.Bucket != store.BucketStable {
		suffix = " (" + wt.State + ")"
	}
	return map[string]string{
		"branch":       cmp.Or(wt.Branch, noBranch),
		"slug":         wt.Slug,
		"state":        wt.State,
		"bucket":       wt.Bucket,
		"main":         main,
		"state_suffix": suffix,
		"path":         wt.Path,
		"icon":         bucketIcon(wt.Bucket, cfg),
		"services":     strconv.Itoa(wt.Services),
	}
}

// bucketIcon returns the configured glyph for a single bucket.
func bucketIcon(bucket string, cfg config.StatusConfig) string {
	switch bucket {
	case store.BucketUp:
		return cfg.Icons.Up
	case store.BucketDown:
		return cfg.Icons.Down
	case store.BucketFailed:
		return cfg.Icons.Failed
	default:
		return cfg.Icons.Stable
	}
}

// worstIcon returns the glyph for the most severe bucket present —
// the `{icon}` token for single-line formats.
func worstIcon(d statusData, cfg config.StatusConfig) string {
	switch {
	case d.Failed > 0:
		return cfg.Icons.Failed
	case d.Down > 0:
		return cfg.Icons.Down
	case d.Up > 0:
		return cfg.Icons.Up
	default:
		return cfg.Icons.Stable
	}
}
