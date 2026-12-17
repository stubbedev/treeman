package cmd

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/tui"
	"github.com/stubbedev/treeman/internal/ui"
	"github.com/stubbedev/treeman/internal/worktree"
	"github.com/stubbedev/treeman/pkg/cli_out"
)

// LogsCmd — `treeman logs [tail|grep|hooks|purge]` queries the SQLite
// event log. Every read subcommand shares the same filter surface so
// `--worktree foo --level warn` works uniformly across them; `logs`
// without a subcommand is `logs tail`.
func LogsCmd() *cli.Command {
	tail := logsTail()
	return withSeeAlso(withExamples(withResult[[]cli_out.Event](&cli.Command{
		Name:  "logs",
		Usage: "Query the event log (defaults to tail)",
		Flags: tail.Flags,
		Action: func(ctx context.Context, c *cli.Command) error {
			if c.NArg() > 0 {
				if c.CommandNotFound != nil {
					c.CommandNotFound(ctx, c, c.Args().First())
					return nil
				}
				return cli_err.Usagef("unknown command %q for `%s`", c.Args().First(), c.FullName())
			}
			return tail.Action(ctx, c)
		},
		Commands: []*cli.Command{
			logsTail(),
			logsGrep(),
			logsHooks(),
			logsPurge(),
		},
	}, streamOf[cli_out.Event](followFlagName)),
		`treeman logs`, `treeman logs --follow`,
	), "treeman logs tail", "treeman logs grep", "treeman logs hooks")
}

// logsFilterFlags is the flag set of tail + grep: the event filters
// plus -w, which narrows them to one worktree.
func logsFilterFlags() []cli.Flag {
	return append(eventFilterFlags(), worktreeFilterFlag())
}

// eventFilterFlags returns the event filters shared by tail and grep.
func eventFilterFlags() []cli.Flag {
	return []cli.Flag{
		&cli.IntFlag{Name: eventLimitFlagName, Aliases: []string{"n"}, Value: 50, Usage: "max events to return"},
		&cli.BoolFlag{
			Name:    followFlagName,
			Aliases: []string{"f"},
			Usage:   "stream new events as they arrive (with --json: one JSON object per line)",
		},
		&cli.BoolFlag{Name: "all", Aliases: []string{"a"}, Usage: "show events from every worktree (defeats the cwd auto-filter)"},
		levelFilterFlag(),
		eventTypeFilterFlag(),
		&cli.StringSliceFlag{Name: "phase", Aliases: []string{"p"}, Usage: "filter by phase (precreate|postcreate|...); repeatable"},
		&cli.StringFlag{Name: "since", Aliases: []string{"s"}, Usage: "only events newer than this (e.g. 10m, 2h, 2026-05-21T00:00)"},
		&cli.StringFlag{Name: "payload", Usage: "substring match against payload_json"},
		pagerFlag(),
	}
}

// levelFilterFlag selects event levels for logs tail, grep and purge.
func levelFilterFlag() cli.Flag {
	return &cli.StringSliceFlag{Name: "level", Aliases: []string{"l"}, Usage: "filter by level (debug|info|warn|error); repeatable"}
}

// eventTypeFilterFlag selects exact event types for logs tail, grep and purge.
func eventTypeFilterFlag() cli.Flag {
	return &cli.StringSliceFlag{Name: "event-type", Aliases: []string{"t"}, Usage: "filter by exact event_type; repeatable"}
}

// followFlagName streams new events as they arrive.
const (
	followFlagName     = "follow"
	eventLimitFlagName = "limit"
)

func logsTail() *cli.Command {
	return withSeeAlso(withExamples(withResult[[]cli_out.Event](&cli.Command{
		Name:  "tail",
		Usage: "Print recent events, streaming with --follow",
		Description: `--json prints the events as one array; with --follow it prints one
event per line (JSON Lines) as they arrive. --pager pages the output
through $PAGER (default: less -FRX) when stdout is a terminal.`,
		Flags: logsFilterFlags(),
		Action: func(ctx context.Context, c *cli.Command) error {
			scope, err := buildFilterWithScope(ctx, c)
			if err != nil {
				return err
			}
			f := scope.Filter
			f.Limit = c.Int(eventLimitFlagName)
			st, closer, err := openLogStore(ctx)
			if err != nil {
				return err
			}
			defer closer()
			rows, err := st.QueryEvents(ctx, f)
			if err != nil {
				return err
			}
			// Reverse so oldest-first on screen (matches what the
			// caller's eye expects when tail-following).
			reverseEvents(rows)
			style := eventStyle{
				verbose: c.Bool(ui.VerboseFlagName) || os.Getenv("TREEMAN_LOGS_VERBOSE") == "1",
				fullTS:  c.Bool("full-ts"),
			}
			out := ui.OutputFrom(ctx)
			printScopePreamble(out, scope)
			if !c.Bool(followFlagName) {
				return pageIf(ctx, c, func(out *ui.Output) error { return printEvents(out, style, rows) })
			}
			if c.Bool(pagerFlagName) {
				return cli_err.Usagef(
					"--%s and --%s cannot be combined: a pager never sees the end of a stream",
					followFlagName,
					pagerFlagName,
				)
			}
			lastID := int64(0)
			for _, e := range rows {
				if err := printStreamedEvent(out, style, e); err != nil {
					return err
				}
				lastID = max(lastID, e.ID)
			}
			return followLoop(ctx, out, st, f, lastID, style)
		},
	}, streamOf[cli_out.Event](followFlagName)),
		`treeman logs`,
		`treeman logs --follow`,
		`treeman logs -w PROJ-1234 --level warn --level error`,
		`treeman logs tail`,
		`treeman logs tail --follow`,
		`treeman logs tail -w PROJ-1234 --level warn --level error`,
		`treeman logs tail --since 5m --json | jq .`,
		`treeman logs tail --event-type worktree:create:end --event-type worktree:create:start`,
	), "treeman logs grep", "treeman logs hooks", "treeman logs purge")
}

// printEvents prints events as a command's result: one JSON array with
// --json, else one line each.
func printEvents(out *ui.Output, style eventStyle, events []store.Event) error {
	style = styleFor(out, style)
	return out.Result(store.EventsJSON(events), func(w io.Writer) {
		for _, e := range events {
			printEventStyled(w, style, e)
		}
	})
}

// printStreamedEvent prints one event of a stream: a JSON Lines record
// with --json, else a line.
func printStreamedEvent(out *ui.Output, style eventStyle, e store.Event) error {
	if out.Mode() == ui.ModeJSON {
		return out.Record(e.JSON())
	}
	printEventStyled(out.Stdout(), styleFor(out, style), e)
	return nil
}

func logsGrep() *cli.Command {
	cmd := withResult[[]cli_out.Event](&cli.Command{
		Name:  "grep",
		Usage: "Search events whose message matches a pattern",
		Flags: append(logsFilterFlags(),
			&cli.BoolFlag{Name: "regex", Aliases: []string{"e"}, Usage: "treat the pattern as a Go regexp instead of a substring"},
			&cli.BoolFlag{Name: "search-payload", Usage: "search the payload_json column instead of the message"},
		),
		Action: func(ctx context.Context, c *cli.Command) error {
			pattern := logsGrepSpec.first(c)
			scope, err := buildFilterWithScope(ctx, c)
			if err != nil {
				return err
			}
			f := scope.Filter
			if c.Int(eventLimitFlagName) > 0 {
				f.Limit = c.Int(eventLimitFlagName)
			} else {
				f.Limit = 500
			}
			useRegex := c.Bool("regex")
			searchPayload := c.Bool("search-payload")
			var re *regexp.Regexp
			if useRegex {
				re, err = regexp.Compile(pattern)
				if err != nil {
					return cli_err.Usagef("invalid regex %q: %v", pattern, err)
				}
			} else {
				// Push the substring into SQL so we don't drag the
				// whole event table over the wire.
				if searchPayload {
					f.PayloadLike = pattern
				} else {
					f.MessageLike = pattern
				}
			}
			st, closer, err := openLogStore(ctx)
			if err != nil {
				return err
			}
			defer closer()
			rows, err := st.QueryEvents(ctx, f)
			if err != nil {
				return err
			}
			reverseEvents(rows)
			out := ui.OutputFrom(ctx)
			printScopePreamble(out, scope)
			matched := rows[:0]
			for _, e := range rows {
				if re != nil {
					hay := e.Message
					if searchPayload {
						hay = e.PayloadJSON
					}
					if !re.MatchString(hay) {
						continue
					}
				}
				matched = append(matched, e)
			}
			if len(matched) == 0 {
				out.Notice("no events matched %q", pattern)
			}
			return pageIf(ctx, c, func(out *ui.Output) error { return printEvents(out, eventStyle{}, matched) })
		},
	})
	return withSeeAlso(withExamples(withArgs(cmd, logsGrepSpec),
		`treeman logs grep "snapshot cache"`,
		`treeman logs grep "^prepare" --regex`,
		`treeman logs grep checksum --search-payload --level info`,
	), "treeman logs tail", "treeman logs purge")
}

var logsGrepSpec = argsSpec{usage: "<pattern>", min: 1, max: 1}

// hookShowFlagName prints a hook run's captured output.
const hookShowFlagName = "show"

func logsHooks() *cli.Command {
	cmd := withResult[[]cli_out.HookRun](&cli.Command{
		Name:          "hooks",
		Usage:         "Show recent hook runs for a worktree",
		ShellComplete: completeWorktrees,
		Description: `The worktree argument is optional — when omitted, the worktree
containing the current working directory is used. Pass --all to
span every worktree (e.g. when running from outside any repo).

--show takes a hook_run id (from the ID column) and writes the
captured merged stdout+stderr to stdout verbatim — ANSI escapes
included, so the original terminal colors round-trip.`,
		Flags: []cli.Flag{
			&cli.IntFlag{Name: eventLimitFlagName, Aliases: []string{"n"}, Value: 20, Usage: "max rows"},
			&cli.BoolFlag{Name: "all", Aliases: []string{"a"}, Usage: "show hook runs from every worktree (skips cwd auto-resolve)"},
			&cli.IntFlag{Name: hookShowFlagName, Aliases: []string{"s"}, Usage: "render captured stdout+stderr for the given hook_run id"},
			&cli.BoolFlag{
				Name:  "view",
				Usage: "with --show: interactive scroll/search viewer (/ jump, n/N repeat, q quit) instead of a verbatim dump",
			},
			pagerFlag(),
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			st, closer, err := openLogStore(ctx)
			if err != nil {
				return err
			}
			defer closer()

			if id := int64(c.Int(hookShowFlagName)); id > 0 {
				return renderHookLog(ctx, c, st, id)
			}
			all := c.Bool("all")
			wtID, name, err := resolveHooksScope(ctx, st, c, all)
			if err != nil {
				return err
			}

			runs, err := st.QueryHookRuns(ctx, wtID, c.Int(eventLimitFlagName))
			if err != nil {
				return err
			}
			out := ui.OutputFrom(ctx)
			if len(runs) == 0 {
				if all {
					out.Notice("no hook runs recorded")
				} else {
					out.Notice("no hook runs recorded for %s", name)
				}
			}
			return pageIf(ctx, c, func(out *ui.Output) error {
				return out.Result(store.HookRunsJSON(runs), func(io.Writer) { renderHookRunsTable(out, runs, all) })
			})
		},
	}, variant[[]cli_out.HookLogChunk](hookShowFlagName))
	return withSeeAlso(withExamples(withArgs(cmd, worktreeArgSpec),
		`treeman logs hooks`,
		`treeman logs hooks PROJ-1234`,
		`treeman logs hooks --all`,
		`treeman logs hooks --show 42`,
	), "treeman logs tail", "treeman logs purge")
}

// resolveHooksScope resolves the worktree id + display name to scope
// `logs hooks` to: the named worktree, else every worktree with --all,
// else the worktree containing the cwd. Returns (0, "", nil) for the
// --all span.
func resolveHooksScope(ctx context.Context, st *store.Store, c *cli.Command, all bool) (int64, string, error) {
	selector := worktreeSelector(c)
	if selector != "" {
		row, err := targetWorktree(ctx, st, selector)
		if err != nil {
			return 0, "", err
		}
		return row.ID, selector, nil
	}
	if all {
		return 0, "", nil
	}
	row, err := targetWorktree(ctx, st, worktree.SelectorCwd)
	if err != nil {
		return 0, "", fmt.Errorf("%w (pass --all to span every worktree)", err)
	}
	name := cmp.Or(row.Slug, row.Branch)
	printScope(ui.OutputFrom(ctx), name)
	return row.ID, name, nil
}

// renderHookRunsTable prints the human-readable hook_runs table. The
// WORKTREE column only appears in --all mode.
func renderHookRunsTable(out *ui.Output, runs []store.HookRun, all bool) {
	cols := []string{"ID", "STARTED", "PHASE", "GROUP", "EXIT", "DURATION", "COMMAND"}
	if all {
		cols = []string{"ID", "STARTED", "WORKTREE", "PHASE", "GROUP", "EXIT", "DURATION", "COMMAND"}
	}
	tbl := ui.NewTable(cols...)
	for _, h := range runs {
		var exit string
		if h.ExitCode.Valid {
			code := strconv.FormatInt(h.ExitCode.Int64, 10)
			if h.ExitCode.Int64 == 0 {
				exit = ui.Green(code)
			} else {
				exit = ui.Red(code)
			}
		} else {
			exit = ui.Yellow("running")
		}
		dur := "—"
		if h.FinishedAt.Valid {
			d := time.Duration(h.FinishedAt.Int64-h.StartedAt) * time.Millisecond
			dur = ui.Dim(d.String())
		}
		cmd := h.Command
		if cmd == "" {
			// Older rows (pre-0008) won't have command; fall
			// back to the captured tails so the column isn't
			// empty.
			cmd = h.StderrTail
			if cmd == "" {
				cmd = h.StdoutTail
			}
		}
		cmd = singleLine(cmd, 80)
		group := strconv.FormatInt(h.GroupIdx, 10)
		id := ui.Dim(strconv.FormatInt(h.ID, 10))
		if all {
			slug := h.WorktreeSlug
			if slug == "" {
				slug = fmt.Sprintf("#%d", h.WorktreeID)
			}
			tbl.Row(id, ui.Dim(formatTs(h.StartedAt)), ui.Magenta(slug), ui.Cyan(h.Phase), ui.Dim(group), exit, dur, cmd)
		} else {
			tbl.Row(id, ui.Dim(formatTs(h.StartedAt)), ui.Cyan(h.Phase), ui.Dim(group), exit, dur, cmd)
		}
	}
	out.Table(tbl)
}

// renderHookLog writes the captured stdout+stderr for a hook_run id
// to stdout. Bytes are streamed verbatim so ANSI escape codes (colors,
// cursor moves, hyperlinks) round-trip from the original hook
// subprocess. JSON mode prints the chunks as one array.
func renderHookLog(ctx context.Context, c *cli.Command, st *store.Store, id int64) error {
	chunks, err := st.QueryHookLog(ctx, id)
	if err != nil {
		return err
	}
	if len(chunks) == 0 {
		return cli_err.Classify(cli_err.KindNotFound, fmt.Errorf("no captured log for hook_run id=%d", id))
	}
	// Interactive viewer (--view): the whole captured log in a
	// scroll/search viewport (#65).
	if c.Bool("view") {
		var b strings.Builder
		for _, chunk := range chunks {
			b.Write(chunk.Body)
		}
		return tui.ViewContent(fmt.Sprintf("hook_run %d", id), b.String())
	}
	return pageIf(ctx, c, func(out *ui.Output) error {
		return out.Result(store.HookLogChunksJSON(chunks), func(w io.Writer) {
			for _, chunk := range chunks {
				_, _ = w.Write(chunk.Body)
			}
		})
	})
}

// filterScope carries the EventFilter plus the resolved worktree
// metadata used to print a one-line preamble explaining why the
// filter is what it is.
type filterScope struct {
	Filter       store.EventFilter
	WorktreeName string // empty when not scoped to a worktree
	WorktreePath string // empty when not scoped to a worktree
	AutoResolved bool   // true when --worktree was not passed but cwd matched a row
}

func buildFilterWithScope(ctx context.Context, c *cli.Command) (filterScope, error) {
	levels, err := store.ParseLevels(c.StringSlice("level"))
	if err != nil {
		return filterScope{}, err
	}
	scope := filterScope{
		Filter: store.EventFilter{
			Levels:      levels,
			EventTypes:  c.StringSlice("event-type"),
			Phases:      c.StringSlice("phase"),
			PayloadLike: c.String("payload"),
			HydrateWT:   true,
		},
	}
	if s := c.String("since"); s != "" {
		t, err := parseSince(s)
		if err != nil {
			return scope, err
		}
		scope.Filter.SinceMs = t.UnixMilli()
	}

	st, closer, err := openLogStore(ctx)
	if err != nil {
		return scope, err
	}
	defer closer()

	all := c.Bool("all")
	wantWT := c.String("worktree")

	// --all with no --worktree means "show everything": skip cwd-based
	// scoping so the caller isn't silently filtered to the repo or
	// worktree they happen to be standing in.
	if all && wantWT == "" {
		return scope, nil
	}

	if wantWT != "" {
		row, err := targetWorktree(ctx, st, wantWT)
		if err != nil {
			return scope, err
		}
		scope.Filter.RepoID, scope.Filter.WorktreeID = row.RepoID, row.ID
		scope.WorktreeName = wantWT
		return scope, nil
	}

	where, err := cwdScope(ctx, st)
	if err != nil {
		return scope, err
	}
	scope.Filter.RepoID = where.RepoID
	row, err := worktree.Resolve(ctx, st, where, worktree.SelectorCwd)
	if kind, ok := cli_err.KindOf(err); ok && kind == cli_err.KindNotFound {
		return scope, nil
	}
	if err != nil {
		return scope, err
	}
	scope.Filter.RepoID, scope.Filter.WorktreeID = row.RepoID, row.ID
	scope.WorktreeName = cmp.Or(row.Slug, row.Branch)
	scope.WorktreePath = row.Path
	scope.AutoResolved = true
	return scope, nil
}

// printScopePreamble says on stderr which worktree the cwd
// auto-resolver narrowed the events to.
func printScopePreamble(out *ui.Output, s filterScope) {
	if !s.AutoResolved || s.WorktreeName == "" {
		return
	}
	printScope(out, s.WorktreeName)
}

// printScope says on stderr which worktree a log command was narrowed
// to, and how to widen it.
func printScope(out *ui.Output, name string) {
	out.Notice("scope: worktree=%s (--all to widen)", name)
}

// parseSince accepts either a duration (`10m`, `2h`) or an absolute
// RFC3339-ish timestamp (`2026-05-21T00:00:00Z`, `2026-05-21`).
func parseSince(s string) (time.Time, error) {
	if d, err := time.ParseDuration(s); err == nil {
		return time.Now().Add(-d), nil
	}
	formats := []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02"}
	for _, f := range formats {
		if t, err := time.Parse(f, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("unrecognised --since value %q (try 10m, 2h, 2026-05-21, or RFC3339)", s)
}

func openLogStore(ctx context.Context) (*store.Store, func(), error) {
	st, err := openDefaultStore(ctx)
	if err != nil {
		return nil, func() {}, err
	}
	return st, func() { _ = st.Close() }, nil
}

func reverseEvents(in []store.Event) {
	for i, j := 0, len(in)-1; i < j; i, j = i+1, j-1 {
		in[i], in[j] = in[j], in[i]
	}
}

// eventStyle carries the text presentation knobs of an event line.
type eventStyle struct {
	verbose bool // append sorted key=value pairs from the payload
	fullTS  bool // always the full date+time, even for today's events
	// plain prints tab-separated fields instead of a padded, coloured
	// line fitted to the terminal.
	plain bool
}

// styleFor is style for the text mode of out.
func styleFor(out *ui.Output, style eventStyle) eventStyle {
	style.plain = out.Mode() != ui.ModeHuman
	return style
}

// payloadNoiseKeys are structured bookkeeping that adds nothing when
// inlined into a human line (the run is already the line's context).
var payloadNoiseKeys = map[string]bool{"run_id": true}

// printEventStyled writes one event line to w. A person gets a
// coloured, padded line whose message is fitted to the terminal, with
// today's events stamped with the time of day only (--full-ts restores
// the full stamp); a program gets the full stamp and every field
// separated by tabs, never truncated. With verbose on, the payload's
// structured facts are appended as sorted key=value pairs (#81).
func printEventStyled(w io.Writer, style eventStyle, e store.Event) {
	payload := ""
	if style.verbose {
		payload = sortedPayloadPairs(e.PayloadJSON)
	}
	if style.plain {
		dur := ""
		if e.DurationMs.Valid {
			dur = strconv.FormatInt(e.DurationMs.Int64, 10)
		}
		fields := []string{formatTs(e.Ts), e.Level, e.EventType, e.WorktreeSlug, e.Phase, e.Message, dur}
		if style.verbose {
			fields = append(fields, payload)
		}
		for i, f := range fields {
			fields[i] = strings.NewReplacer("\t", " ", "\n", " ").Replace(f)
		}
		_, _ = fmt.Fprintln(w, strings.Join(fields, "\t"))
		return
	}
	level := ui.Level(e.Level)
	et := ui.EventType(e.EventType)
	ts := ui.Dim(formatTsStyled(style.fullTS, e.Ts))
	wt := ""
	if e.WorktreeSlug != "" {
		wt = " " + ui.Magenta("["+e.WorktreeSlug+"]")
	}
	phase := ""
	if e.Phase != "" {
		phase = " " + ui.Cyan(e.Phase)
	}
	dur := ""
	if e.DurationMs.Valid && e.DurationMs.Int64 > 0 {
		dur = " " + ui.Dim(fmt.Sprintf("(%dms)", e.DurationMs.Int64))
	}
	if payload != "" {
		payload = " " + ui.Dim(payload)
	}
	// Fit the message to the terminal: the prefix (ts, level, 24-rune
	// event-type pad, worktree, phase) and the duration suffix are
	// reserved first, and an overlong message gets an ellipsis instead
	// of wrapping the rest of the line.
	budget := max(ui.TermWidth()-ui.Width(ts)-1-ui.Width(level)-1-24-ui.Width(wt)-ui.Width(phase)-1-ui.Width(dur)-ui.Width(payload), 10)
	msg := ui.Truncate(e.Message, budget)
	_, _ = fmt.Fprintf(w, "%s %s %s%s%s %s%s%s\n", ts, padRight(level, 5), padRight(et, 24), wt, phase, msg, dur, payload)
}

// sortedPayloadPairs renders the event payload as `k=v` pairs, keys
// sorted for stable output, noise keys dropped. A malformed payload
// degrades to empty — the message column already carries the story.
func sortedPayloadPairs(payloadJSON string) string {
	if payloadJSON == "" || payloadJSON == "{}" {
		return ""
	}
	var kv map[string]any
	if err := json.Unmarshal([]byte(payloadJSON), &kv); err != nil {
		return ""
	}
	keys := make([]string, 0, len(kv))
	for k := range kv {
		if !payloadNoiseKeys[k] {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%v", k, kv[k]))
	}
	return strings.Join(parts, " ")
}

// followLoop polls SQLite for events newer than lastID at a 250ms
// cadence. SQLite WAL means a separate writer (the daemon) doesn't
// block our reads. On a TTY in human mode it opens with a dim
// "following" banner on stderr (#101) — stdout stays pipe-clean — and
// when a batch arrives after an idle gap (previous event >2 minutes
// earlier), a dim timestamp separator narrates the scrollback.
func followLoop(ctx context.Context, out *ui.Output, st *store.Store, baseFilter store.EventFilter, lastID int64, style eventStyle) error {
	baseFilter.OldestFirst = true
	baseFilter.Limit = 0
	baseFilter.AfterID = lastID
	text := out.Mode() != ui.ModeJSON
	if text {
		out.Tip("following — ctrl+c to stop")
	}
	// lastMs is the ts of the last printed event (0 until the first
	// batch); startedAt lets the FIRST batch also get a separator when
	// the backlog it resumes from is stale — the "is this new or the
	// startup backlog?" ambiguity #101 is about.
	var lastMs int64
	startedAt := time.Now().UnixMilli()
	gap := 2 * time.Minute.Milliseconds()
	t := time.NewTicker(250 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			rows, err := st.QueryEvents(ctx, baseFilter)
			if err != nil {
				return err
			}
			for _, e := range rows {
				if text && (e.Ts-lastMs > gap || (lastMs == 0 && startedAt-e.Ts > gap)) {
					out.Hint("──── %s ────", time.UnixMilli(e.Ts).Format("15:04:05"))
				}
				lastMs = e.Ts
				if err := printStreamedEvent(out, style, e); err != nil {
					return err
				}
				baseFilter.AfterID = max(baseFilter.AfterID, e.ID)
			}
		}
	}
}

// singleLine collapses newlines + trims to width chars for table
// display of stderr_tail / stdout_tail.
func singleLine(s string, width int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	if len(s) > width {
		s = s[:width-1] + "…"
	}
	return strings.TrimSpace(s)
}
