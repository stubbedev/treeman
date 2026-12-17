package cmd

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/ui"
	"github.com/stubbedev/treeman/internal/wt"
	"github.com/stubbedev/treeman/pkg/cliout"
)

// wtShow — `treeman worktree show <name>` prints a per-worktree dossier:
// metadata, current finalize state, recent events, recent hook runs.
// Single-page output designed to answer "what's going on with this
// worktree?" without forcing the operator to compose three queries.
// With --json it prints the worktree object alone; its history is
// `logs tail -w` and `logs hooks`.
func wtShow() *cli.Command {
	return withResult[cliout.Worktree](&cli.Command{
		Name:          "show",
		Usage:         "show details, recent events, and hook runs for a worktree (defaults to the worktree containing the current directory)",
		ArgsUsage:     worktreeArgUsage,
		ShellComplete: completeWorktrees,
		Flags: []cli.Flag{
			&cli.IntFlag{Name: "events", Value: 10, Usage: "number of recent events to show"},
			&cli.IntFlag{Name: "hooks", Value: 5, Usage: "number of recent hook runs to show"},
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			selector, err := worktreeArg(c, 0)
			if err != nil {
				return err
			}
			return showWorktree(ctx, showOpts{events: c.Int("events"), hooks: c.Int("hooks")}, selector)
		},
	})
}

// showOpts carries the show surface's knobs so the bare-`wt` action
// picker can reuse it without a parsed subcommand.
type showOpts struct {
	events int
	hooks  int
}

// showWorktree renders the `wt show` surface for the worktree target
// selects.
func showWorktree(ctx context.Context, opts showOpts, target string) error {
	st, closer, err := openLogStore(ctx)
	if err != nil {
		return err
	}
	defer closer()

	row, err := loadWorktreeRow(ctx, st, target)
	if err != nil {
		return err
	}
	obj, err := wt.Object(ctx, st, row.ID)
	if err != nil {
		return err
	}
	out := ui.OutputFrom(ctx)
	if out.Mode() == ui.ModeJSON {
		return out.JSON(obj)
	}

	// Recent events.
	evs, err := st.QueryEvents(ctx, store.EventFilter{
		WorktreeID: row.ID,
		Limit:      opts.events,
		HydrateWT:  false,
	})
	if err != nil {
		return fmt.Errorf("read recent events of worktree #%d: %w", row.ID, err)
	}
	reverseEvents(evs)
	runs, err := st.QueryHookRuns(ctx, row.ID, opts.hooks)
	if err != nil {
		return fmt.Errorf("read recent hook runs of worktree #%d: %w", row.ID, err)
	}
	header, err := worktreeHeader(ctx, st, row)
	if err != nil {
		return err
	}
	prep, err := prepareSummary(ctx, st, row.ID)
	if err != nil {
		return err
	}
	out.Hint("follow live events: treeman worktree logs %s --follow", row.Slug)
	return out.Result(obj, func(w io.Writer) {
		_, _ = io.WriteString(w, header)
		_, _ = io.WriteString(w, prep)
		if len(evs) > 0 {
			_, _ = fmt.Fprintln(w, ui.Bold("recent events"))
			style := styleFor(out, eventStyle{})
			for _, e := range evs {
				printEventStyled(w, style, e)
			}
			_, _ = fmt.Fprintln(w)
		}
		printWtHookRuns(out, runs)
	})
}

func worktreeResources(ctx context.Context, st *store.Store, wtID int64) (map[string]uint16, []store.ActiveBranchRow, error) {
	ports, err := st.LoadWorktreePorts(ctx, wtID)
	if err != nil {
		return nil, nil, fmt.Errorf("read the ports of worktree #%d: %w", wtID, err)
	}
	branches, err := st.ListActiveBranches(ctx, wtID)
	if err != nil {
		return nil, nil, fmt.Errorf("read the branch_scoped databases of worktree #%d: %w", wtID, err)
	}
	return ports, branches, nil
}

// worktreeHeader renders the metadata block (slug, branch, path,
// state, ports, branch-scoped DBs) of a worktree.
func worktreeHeader(ctx context.Context, st *store.Store, wt worktreeRow) (string, error) {
	stateLine, err := finalizeStatusLine(ctx, st, wt.ID)
	if err != nil {
		return "", err
	}
	portMap, bs, err := worktreeResources(ctx, st, wt.ID)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(ui.Bold(wt.Slug) + ui.Dim("  #"+strconv.FormatInt(wt.ID, 10)) + "\n")
	fmt.Fprintf(&b, "  branch: %s\n", wt.Branch)
	fmt.Fprintf(&b, "  path:   %s\n", wt.Path)
	fmt.Fprintf(&b, "  state:  %s\n", stateLine)
	if len(portMap) > 0 {
		fmt.Fprintf(&b, "  ports:  %s\n", formatPortMap(portMap))
	}
	for _, r := range bs {
		fmt.Fprintf(&b, "  branch_scoped: %s (%s) → active branch %s\n", r.DBKey, r.Engine, r.Branch)
	}
	b.WriteString("\n")
	return b.String(), nil
}

// prepareSummary renders the "last prepare" block: per-database
// outcome (cache hit vs cold build + wall-clock + clone count) and the
// per-phase duration breakdown from that run's prepare:phase events.
// Everything here was already in the event log — this renders it so
// "why was that create slow?" doesn't require spelunking `logs tail`.
func prepareSummary(ctx context.Context, st *store.Store, wtID int64) (string, error) {
	ends, err := st.QueryEvents(ctx, store.EventFilter{
		WorktreeID: wtID,
		EventTypes: []string{store.EvtPrepareEnd},
		Limit:      10,
	})
	if err != nil {
		return "", fmt.Errorf("read the last prepare runs of worktree #%d: %w", wtID, err)
	}
	if len(ends) == 0 {
		return "", nil
	}
	// Newest run per (engine, source_db) — the query returns newest
	// first, so first sighting wins.
	type prep struct {
		engine, sourceDB, cacheHit, clones string
		durMs, ts                          int64
	}
	seen := map[string]bool{}
	var preps []prep
	oldest := ends[0].Ts
	for _, e := range ends {
		p := decodePayload(e.PayloadJSON)
		key := p["engine"] + "|" + p["source_db"]
		if seen[key] {
			continue
		}
		seen[key] = true
		dur := e.DurationMs.Int64
		if ms, err := strconv.ParseInt(p["duration_ms"], 10, 64); err == nil {
			dur = ms
		}
		preps = append(preps, prep{
			engine: p["engine"], sourceDB: p["source_db"],
			cacheHit: p["cache_hit"], clones: p["clones"],
			durMs: dur, ts: e.Ts,
		})
		if e.Ts < oldest {
			oldest = e.Ts
		}
	}
	// Phase breakdowns belong to the runs above: scope to a window just
	// before the oldest rendered prepare:end (phases precede their end
	// event; 30 minutes generously covers the slowest cold build).
	phases, err := st.QueryEvents(ctx, store.EventFilter{
		WorktreeID:  wtID,
		EventTypes:  []string{store.EvtPreparePhase},
		SinceMs:     oldest - 30*60*1000,
		OldestFirst: true,
		Limit:       100,
	})
	if err != nil {
		return "", fmt.Errorf("read the prepare phases of worktree #%d: %w", wtID, err)
	}
	phaseByKey := map[string][]string{}
	for _, e := range phases {
		p := decodePayload(e.PayloadJSON)
		key := p["engine"] + "|" + p["source_db"]
		phaseByKey[key] = append(phaseByKey[key],
			fmt.Sprintf("%s %s", e.Phase, (time.Duration(e.DurationMs.Int64)*time.Millisecond).String()))
	}

	var b strings.Builder
	b.WriteString(ui.Bold("last prepare") + "\n")
	for _, p := range preps {
		mode := ui.Yellow("cold build")
		if p.cacheHit == "true" {
			mode = ui.Green("cache hit")
		}
		line := fmt.Sprintf("  %s %s: %s in %s", ui.Cyan(p.engine), p.sourceDB, mode,
			(time.Duration(p.durMs) * time.Millisecond).String())
		if p.clones != "" && p.clones != "0" {
			line += fmt.Sprintf(" (%s clones)", p.clones)
		}
		line += ui.Dim("  " + formatTs(p.ts))
		b.WriteString(line + "\n")
		if ph := phaseByKey[p.engine+"|"+p.sourceDB]; len(ph) > 0 {
			b.WriteString(ui.Dim("    "+strings.Join(ph, " · ")) + "\n")
		}
	}
	b.WriteString("\n")
	return b.String(), nil
}

// decodePayload unmarshals an event's payload_json into a flat string
// map; malformed or empty payloads yield an empty map.
func decodePayload(raw string) map[string]string {
	out := map[string]string{}
	if raw == "" {
		return out
	}
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}

// printWtHookRuns prints the recent hook runs table (nothing when the
// slice is empty).
func printWtHookRuns(out *ui.Output, runs []store.HookRun) {
	if len(runs) == 0 {
		return
	}
	w := out.Stdout()
	_, _ = fmt.Fprintln(w, ui.Bold("recent hook runs"))
	tbl := ui.NewTable("STARTED", "PHASE", "EXIT", "DURATION")
	for _, h := range runs {
		exit := ui.Yellow("running")
		if h.ExitCode.Valid {
			s := strconv.FormatInt(h.ExitCode.Int64, 10)
			if h.ExitCode.Int64 == 0 {
				exit = ui.Green(s)
			} else {
				exit = ui.Red(s)
			}
		}
		dur := "—"
		if h.FinishedAt.Valid {
			dur = ui.Dim((time.Duration(h.FinishedAt.Int64-h.StartedAt) * time.Millisecond).String())
		}
		tbl.Row(ui.Dim(formatTs(h.StartedAt)), ui.Cyan(h.Phase), exit, dur)
	}
	out.Table(tbl)
	_, _ = fmt.Fprintln(w)
}

// wtLogs — `treeman worktree logs <name>` is a convenience wrapper around
// `treeman logs tail --worktree <name>` so users don't need to know
// the filter exists.
func wtLogs() *cli.Command {
	return withResult[[]cliout.Event](&cli.Command{
		Name:          "logs",
		Usage:         "tail events scoped to a worktree (shorthand for `logs tail --worktree`)",
		ArgsUsage:     worktreeArgUsage,
		ShellComplete: completeWorktrees,
		Flags: append(eventFilterFlags(),
			&cli.BoolFlag{Name: "hooks", Usage: "show recent hook_runs rows instead of events"},
		),
		Action: func(ctx context.Context, c *cli.Command) error {
			selector, err := worktreeArg(c, 0)
			if err != nil {
				return err
			}
			name := cmp.Or(selector, wt.SelectorCwd)
			// Delegate to the logs command's argv shape so the
			// filter surface stays single-source.
			if c.Bool("hooks") {
				argv := []string{"logs", "hooks", name}
				if c.Bool(pagerFlagName) {
					argv = append(argv, "--"+pagerFlagName)
				}
				return LogsCmd().Run(ctx, argv)
			}
			argv := []string{"logs", "tail", "--worktree", name}
			if c.Bool(followFlagName) {
				argv = append(argv, "--"+followFlagName)
			}
			if c.Bool(pagerFlagName) {
				argv = append(argv, "--"+pagerFlagName)
			}
			if n := c.Int("n"); n > 0 {
				argv = append(argv, "--n", strconv.Itoa(n))
			}
			for _, l := range c.StringSlice("level") {
				argv = append(argv, "--level", l)
			}
			for _, p := range c.StringSlice("phase") {
				argv = append(argv, "--phase", p)
			}
			for _, et := range c.StringSlice("event-type") {
				argv = append(argv, "--event-type", et)
			}
			if s := c.String("since"); s != "" {
				argv = append(argv, "--since", s)
			}
			return LogsCmd().Run(ctx, argv)
		},
	}, streamOf[cliout.Event](followFlagName), variant[[]cliout.HookRun]("hooks"))
}

// wtWait — `treeman worktree wait [worktree]` blocks until the newest
// finalize for that worktree — queued or running — has either succeeded
// (`worktree:create:end`) or failed (level=error, event_type=worktree:create:error):
// the way to wait for work another process started. The exit code is
// that of --wait: 0 on success, 1 on failure, 5 on --timeout.
func wtWait() *cli.Command {
	return withResult[cliout.Worktree](&cli.Command{
		Name:      "wait",
		Usage:     "block until the daemon's finalize for a worktree completes",
		ArgsUsage: worktreeArgUsage,
		Description: `Returns when the worktree's newest finalize ends, printing the
worktree (with --json, its object). The finalize that follows a plain
create leaves the worktree dormant (no setup hooks, no databases), so
the wait ends there. To block until its databases exist, run
` + "`treeman worktree create <branch> --setup --wait`" + ` or
` + "`treeman worktree finalize <worktree> --wait`" + ` instead.`,
		ShellComplete: completeWorktrees,
		Flags:         []cli.Flag{timeoutFlag("")},
		Action: func(ctx context.Context, c *cli.Command) error {
			w, err := waitFor(c)
			if err != nil {
				return err
			}
			selector, err := worktreeArg(c, 0)
			if err != nil {
				return err
			}
			st, closer, err := openLogStore(ctx)
			if err != nil {
				return err
			}
			defer closer()
			row, err := loadWorktreeRow(ctx, st, selector)
			if err != nil {
				return err
			}

			anchor, err := finalizeAnchor(ctx, st, row.ID)
			if err != nil {
				return err
			}
			ui.OutputFrom(ctx).Info("waiting for finalize on %s…", ui.Cyan(row.Slug))
			what := "the finalize of " + row.Slug
			if err := w.await(ctx, what, func(ctx context.Context) error {
				return awaitDaemonWork(ctx, st, finalizeWork, row, anchor)
			}); err != nil {
				return err
			}
			return printWorktree(ctx, row.Path)
		},
	})
}

// worktreeRow is the slim record loadWorktreeRow returns.
type worktreeRow struct {
	ID        int64
	Slug      string
	Branch    string
	Path      string
	CreatedAt int64
}

// formatPortMap renders a slot→port map as "name=port name=port" in
// stable alphabetical order.
func formatPortMap(ports map[string]uint16) string {
	names := store.SortedSlotNames(ports)
	parts := make([]string, 0, len(names))
	for _, n := range names {
		parts = append(parts, fmt.Sprintf("%s=%d", n, ports[n]))
	}
	return strings.Join(parts, " ")
}

// loadWorktreeRow resolves a worktree selector to the slim record the
// show and wait surfaces render.
func loadWorktreeRow(ctx context.Context, st *store.Store, selector string) (worktreeRow, error) {
	row, err := targetWorktree(ctx, st, selector)
	if err != nil {
		return worktreeRow{}, err
	}
	wt := worktreeRow{ID: row.ID, Slug: row.Slug, Branch: row.Branch, Path: row.Path}
	if err := st.DB.QueryRowContext(ctx, `SELECT created_at FROM worktrees WHERE id = ?`, row.ID).Scan(&wt.CreatedAt); err != nil {
		return worktreeRow{}, fmt.Errorf("read the creation time of worktree #%d: %w", row.ID, err)
	}
	return wt, nil
}

// finalizeStatusLine derives a human "state" label for `wt show` by
// inspecting the most recent finalize-related event. Returns the
// long form (state + parenthetical timestamp / error message).
func finalizeStatusLine(ctx context.Context, st *store.Store, wtID int64) (string, error) {
	state, detail, err := finalizeState(ctx, st, wtID)
	if err != nil {
		return "", err
	}
	if detail == "" {
		return state, nil
	}
	return state + ui.Dim(" "+detail), nil
}

// finalizeState splits the state derivation so both forms share one
// query path. detail is "" when there's nothing extra worth showing.
func finalizeState(ctx context.Context, st *store.Store, wtID int64) (state, detail string, err error) {
	last, err := st.LatestWorktreeStateEvent(ctx, wtID)
	if err != nil {
		return "", "", fmt.Errorf("read the setup state of worktree #%d: %w", wtID, err)
	}
	return finalizeStateLabel(last), finalizeStateDetail(last), nil
}

// finalizeFailed reports whether ev is a failed finalize.
func finalizeFailed(ev store.Event) bool {
	return ev.EventType == store.EvtWorktreeCreateError && ev.Level == store.LevelError
}

// finalizeStateLabel renders the colored state token derived from the
// newest lifecycle event.
func finalizeStateLabel(last store.Event) string {
	if wt.ReadyWithWarnings(last) {
		return ui.Yellow("ready (warnings)")
	}
	state, _ := store.DeriveWorktreeState(last)
	return ui.Status(state)
}

// finalizeStateDetail renders the parenthetical tail for `wt show`:
// what the state is waiting on or failed with, the command that moves
// it on, or since when it holds.
func finalizeStateDetail(last store.Event) string {
	state, _ := store.DeriveWorktreeState(last)
	if detail := wt.StateDetail(last); detail != "" {
		switch state {
		case store.StateError, store.StateDormant:
			return "— " + detail + " (treeman worktree finalize)"
		}
		return "— " + detail
	}
	switch state {
	case store.StatePreparing, store.StateTeardown:
		return "(started " + formatTs(last.Ts) + ")"
	case store.StateReady:
		if last.ID == 0 {
			return ""
		}
		return "(since " + formatTs(last.Ts) + ")"
	}
	return ""
}

// finalizeAnchor is the event that opened the worktree's newest
// finalize — its create:queued, recorded when the detached finalize RPC
// is accepted, or its create:start — or the zero Event when it has
// none. Terminal events after it belong to that finalize (#224).
func finalizeAnchor(ctx context.Context, st *store.Store, wtID int64) (store.Event, error) {
	rows, err := st.QueryEvents(ctx, store.EventFilter{
		WorktreeID: wtID,
		EventTypes: []string{store.EvtWorktreeCreateQueued, store.EvtWorktreeCreateStart},
		Limit:      1,
	})
	if err != nil {
		return store.Event{}, fmt.Errorf("read the newest finalize start of worktree #%d: %w", wtID, err)
	}
	if len(rows) == 0 {
		return store.Event{}, nil
	}
	return rows[0], nil
}
