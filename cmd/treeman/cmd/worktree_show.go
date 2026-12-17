package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/internal/hooks"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/ui"
	"github.com/stubbedev/treeman/internal/worktree"
	"github.com/stubbedev/treeman/pkg/cli_out"
	"github.com/stubbedev/treeman/pkg/rpc"
)

const worktreeFieldLabelWidth = 10

func wtShow() *cli.Command {
	return withSeeAlso(withExamples(withArgs(withResult[cli_out.Worktree](&cli.Command{
		Name:          "show",
		Usage:         "Show a worktree's identity, ports and stores",
		Description:   "Defaults to the worktree containing the current directory.",
		ShellComplete: completeWorktrees,
		Action: func(ctx context.Context, c *cli.Command) error {
			return showWorktree(ctx, worktreeSelector(c))
		},
	}), worktreeArgSpec),
		`treeman worktree show`,
		`treeman worktree show PROJ-1234`,
		`treeman worktree show main`,
	), "treeman worktree get", "treeman logs -w <worktree>", "treeman db status")
}

func showWorktree(ctx context.Context, target string) error {
	st, closer, err := openLogStore(ctx)
	if err != nil {
		return err
	}
	defer closer()
	row, err := targetWorktree(ctx, st, target)
	if err != nil {
		return err
	}
	view, err := worktree.ViewOf(ctx, st, row.ID)
	if err != nil {
		return err
	}
	statuses, note, err := listWorktreeServices(ctx, row.Path)
	if err != nil {
		return err
	}
	if statuses != nil {
		view.Worktree.Services = statuses
	}
	view.ServicesNote = note
	out := ui.OutputFrom(ctx)
	if out.Mode() == ui.ModeJSON {
		return out.JSON(view.Worktree)
	}
	selector := cmp.Or(target, worktree.SelectorCwd)
	return out.Result(view.Worktree, func(w io.Writer) {
		_, _ = io.WriteString(w, renderWorktreeCard(view, selector, out.Mode(), time.Now()))
	})
}

func listWorktreeServices(ctx context.Context, wtPath string) ([]cli_out.ServiceStatus, string, error) {
	resp, err := rpc.Call(ctx, rpc.Request{
		Method:      rpc.MethodServiceList,
		ServiceList: &rpc.ServiceListArgs{WorktreePath: wtPath},
	})
	if err != nil {
		if errors.Is(err, rpc.ErrDaemonUnreachable) {
			return nil, "unavailable — the daemon is not running; start it with `treeman daemon start`", nil
		}
		return nil, "", fmt.Errorf("list the services of %s: %w", wtPath, err)
	}
	if err := resp.Failure(); err != nil {
		return nil, "", fmt.Errorf("list the services of %s: %w", wtPath, err)
	}
	if resp.Kind != rpc.KindServices {
		return nil, "", fmt.Errorf("list the services of %s: unexpected response %q", wtPath, resp.Kind)
	}
	return rpc.ServiceStatusesJSON(resp.Services), "", nil
}

func renderWorktreeCard(view worktree.View, selector string, mode ui.Mode, now time.Time) string {
	style := func(fn func(string) string) func(string) string {
		if mode == ui.ModeHuman {
			return fn
		}
		return func(s string) string { return s }
	}
	bold, dim := style(ui.Bold), style(ui.Dim)
	var b strings.Builder

	branch := "(detached)"
	if view.Worktree.Branch != nil && *view.Worktree.Branch != "" {
		branch = *view.Worktree.Branch
	}
	state := view.StateLabel
	if state == "" {
		state = view.Worktree.State
	}
	detail := deref(view.Worktree.StateDetail)
	if detail != "" && (view.Worktree.State == store.StateError || strings.Contains(state, "warnings")) {
		state += ": " + detail
	}
	b.WriteString(bold(branch))
	if pad := 51 - ui.Width(branch); pad > 0 {
		b.WriteString(strings.Repeat(" ", pad))
	} else {
		b.WriteString("  ")
	}
	b.WriteString(colorWorktreeState(mode, state))
	b.WriteString("\n")

	writeField(&b, dim, "path", view.Worktree.Path)
	idLine := fmt.Sprintf("#%d  (slug %s", view.Worktree.ID, view.Worktree.Slug)
	if view.Worktree.IsMain {
		idLine += ", main"
	}
	idLine += ")"
	writeField(&b, dim, "id", idLine)
	writeField(&b, dim, "setup", worktreeSetupLine(view, now))
	if view.Worktree.IsMain {
		enrollment := "disabled"
		if view.MainEnabled {
			enrollment = "enabled"
		}
		writeField(&b, dim, "main", enrollment)
	}
	if view.Worktree.State == store.StateError {
		writeField(&b, dim, "logs", "treeman logs -w "+selector+" --level error")
	}
	writeWorktreePorts(&b, dim, view.Worktree.Ports)
	writeWorktreeStores(&b, dim, view)
	writeWorktreeServices(&b, dim, view, mode)
	b.WriteString("\n")
	hint := fmt.Sprintf("next: treeman logs -w %s    treeman db status    treeman worktree get --help", selector)
	b.WriteString("  ")
	b.WriteString(dim(hint))
	b.WriteString("\n")
	return b.String()
}

func colorWorktreeState(mode ui.Mode, state string) string {
	if mode != ui.ModeHuman {
		return state
	}
	switch {
	case strings.HasPrefix(state, store.StateError):
		return ui.Red(state)
	case strings.Contains(state, "warnings"):
		return ui.Yellow(state)
	default:
		return ui.Status(state)
	}
}

func writeField(b *strings.Builder, dim func(string) string, label, value string) {
	fmt.Fprintf(b, "  %s%s\n", dim(padRight(label, worktreeFieldLabelWidth)), value)
}

func worktreeSetupLine(view worktree.View, now time.Time) string {
	if view.Worktree.State == store.StateDormant {
		if view.CreatedAtMs == 0 {
			return "dormant"
		}
		return "dormant, created " + formatAgo(view.CreatedAtMs, now)
	}
	if view.SetupAtMs != 0 {
		return "set up " + formatAgo(view.SetupAtMs, now)
	}
	if view.CreatedAtMs != 0 {
		return "created " + formatAgo(view.CreatedAtMs, now)
	}
	return "—"
}

func formatAgo(ms int64, now time.Time) string {
	d := now.Sub(time.UnixMilli(ms))
	d = max(d, time.Duration(0))
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	case d < 7*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	default:
		return "on " + time.UnixMilli(ms).UTC().Format("2006-01-02")
	}
}

func writeWorktreePorts(b *strings.Builder, dim func(string) string, ports map[string]uint16) {
	if len(ports) == 0 {
		return
	}
	names := store.SortedSlotNames(ports)
	maxSlot, maxPort := 0, 0
	for _, name := range names {
		maxSlot = max(maxSlot, ui.Width(name))
		maxPort = max(maxPort, len(strconv.Itoa(int(ports[name]))))
	}
	for i, slot := range names {
		label := ""
		if i == 0 {
			label = "ports"
		}
		port := strconv.Itoa(int(ports[slot]))
		line := padRight(slot, maxSlot) + "  " + padRight(port, maxPort) + "  http://localhost:" + port
		writeField(b, dim, label, line)
	}
}

func writeWorktreeStores(b *strings.Builder, dim func(string) string, view worktree.View) {
	stores := view.Worktree.Stores
	if len(stores) == 0 {
		return
	}
	maxID, maxEngine, maxName := 0, 0, 0
	for _, s := range stores {
		maxID = max(maxID, ui.Width(s.ID))
		maxEngine = max(maxEngine, ui.Width(s.Engine))
		maxName = max(maxName, ui.Width(s.Name))
	}
	for i, s := range stores {
		label := ""
		if i == 0 {
			label = "stores"
		}
		line := padRight(s.ID, maxID) + "  " + padRight(s.Engine, maxEngine) + "  " + padRight(s.Name, maxName)
		parts := worktreeStoreDetail(s, view.StoreDetails[s.ID])
		if len(parts) > 0 {
			line = strings.TrimRight(line, " ") + "  " + strings.Join(parts, ", ")
		}
		writeField(b, dim, label, line)
	}
}

func writeWorktreeServices(b *strings.Builder, dim func(string) string, view worktree.View, mode ui.Mode) {
	if view.ServicesNote != "" {
		writeField(b, dim, "services", view.ServicesNote)
		return
	}
	if view.Worktree.Services == nil {
		return
	}
	services := view.Worktree.Services
	if len(services) == 0 {
		writeField(b, dim, "services", "none")
		return
	}
	maxName, maxState := 0, 0
	for _, s := range services {
		maxName = max(maxName, ui.Width(s.Name))
		maxState = max(maxState, ui.Width(s.State))
	}
	for i, s := range services {
		label := ""
		if i == 0 {
			label = "services"
		}
		state := s.State
		if mode == ui.ModeHuman {
			state = ui.Status(state)
		}
		line := padRight(s.Name, maxName) + "  " + padRight(state, maxState)
		if s.Port != nil {
			line += "  http://localhost:" + strconv.FormatInt(*s.Port, 10)
		}
		if s.Error != nil {
			line += "  " + *s.Error
		}
		writeField(b, dim, label, line)
	}
}

func worktreeStoreDetail(s cli_out.Store, d worktree.StoreDetail) []string {
	scope := "per worktree"
	if s.Scope == "branch" {
		scope = "per branch"
		if d.ActiveBranch != "" {
			scope += " (" + d.ActiveBranch + ")"
		}
	}
	parts := []string{scope}
	if d.Workers > 0 {
		parts = append(parts, fmt.Sprintf("%d workers", d.Workers))
	}
	if s.Server == "private" {
		server := "private server"
		if d.PrivatePortSet {
			server += fmt.Sprintf(" :%d", d.PrivatePort)
		}
		parts = append(parts, server)
	}
	return parts
}

type worktreeFieldAccessor func(view worktree.View, field string) (string, bool)

var worktreeGetFields = map[string]worktreeFieldAccessor{
	"path": func(v worktree.View, _ string) (string, bool) {
		return v.Worktree.Path, true
	},
	"branch": func(v worktree.View, _ string) (string, bool) {
		if v.Worktree.Branch == nil {
			return "", false
		}
		return *v.Worktree.Branch, true
	},
	"slug": func(v worktree.View, _ string) (string, bool) {
		return v.Worktree.Slug, true
	},
	"id": func(v worktree.View, _ string) (string, bool) {
		return strconv.FormatInt(v.Worktree.ID, 10), true
	},
	"state": func(v worktree.View, _ string) (string, bool) {
		return v.Worktree.State, true
	},
	"repo": func(v worktree.View, _ string) (string, bool) {
		return v.Worktree.Repo, true
	},
	"port.<slot>": func(v worktree.View, field string) (string, bool) {
		slot, ok := strings.CutPrefix(field, "port.")
		if !ok {
			return "", false
		}
		port, ok := v.Worktree.Ports[slot]
		if !ok {
			return "", false
		}
		return strconv.Itoa(int(port)), true
	},
	"url.<slot>": func(v worktree.View, field string) (string, bool) {
		slot, ok := strings.CutPrefix(field, "url.")
		if !ok {
			return "", false
		}
		port, ok := v.Worktree.Ports[slot]
		if !ok {
			return "", false
		}
		return fmt.Sprintf("http://localhost:%d", port), true
	},
	"store.<id>.name": func(v worktree.View, field string) (string, bool) {
		id := strings.TrimSuffix(strings.TrimPrefix(field, "store."), ".name")
		for _, s := range v.Worktree.Stores {
			if s.ID == id {
				return s.Name, true
			}
		}
		return "", false
	},
	"store.<id>.host": func(v worktree.View, field string) (string, bool) {
		id := strings.TrimSuffix(strings.TrimPrefix(field, "store."), ".host")
		for _, s := range v.Worktree.Stores {
			if s.ID == id && s.Host != nil {
				return *s.Host, true
			}
		}
		return "", false
	},
	"store.<id>.port": func(v worktree.View, field string) (string, bool) {
		id := strings.TrimSuffix(strings.TrimPrefix(field, "store."), ".port")
		for _, s := range v.Worktree.Stores {
			if s.ID == id && s.Port != nil {
				return strconv.FormatInt(*s.Port, 10), true
			}
		}
		return "", false
	},
}

func fieldPatternParts(pattern string) (prefix, suffix string, ok bool) {
	open := strings.IndexByte(pattern, '<')
	closeIdx := strings.IndexByte(pattern, '>')
	if open < 0 || closeIdx < open {
		return "", "", false
	}
	return pattern[:open], pattern[closeIdx+1:], true
}

func worktreeFieldAccessorFor(field string) (worktreeFieldAccessor, bool) {
	if access, ok := worktreeGetFields[field]; ok {
		return access, true
	}
	for pattern, access := range worktreeGetFields {
		prefix, suffix, ok := fieldPatternParts(pattern)
		if !ok || len(field) <= len(prefix)+len(suffix) {
			continue
		}
		if strings.HasPrefix(field, prefix) && strings.HasSuffix(field, suffix) {
			return access, true
		}
	}
	return nil, false
}

func worktreeFieldTemplates() []string {
	out := make([]string, 0, len(worktreeGetFields))
	for pattern := range worktreeGetFields {
		out = append(out, pattern)
	}
	slices.Sort(out)
	return out
}

func worktreeFieldNames(view worktree.View) []string {
	var out []string
	for pattern := range worktreeGetFields {
		_, _, hasPlaceholder := fieldPatternParts(pattern)
		if !hasPlaceholder {
			out = append(out, pattern)
			continue
		}
		open := strings.IndexByte(pattern, '<')
		closeIdx := strings.IndexByte(pattern, '>')
		placeholder := pattern[open+1 : closeIdx]
		switch placeholder {
		case "slot":
			for slot := range view.Worktree.Ports {
				name := strings.NewReplacer("<slot>", slot).Replace(pattern)
				if access, ok := worktreeFieldAccessorFor(name); ok {
					if _, ok := access(view, name); ok {
						out = append(out, name)
					}
				}
			}
		case "id":
			for _, s := range view.Worktree.Stores {
				name := strings.NewReplacer("<id>", s.ID).Replace(pattern)
				if access, ok := worktreeFieldAccessorFor(name); ok {
					if _, ok := access(view, name); ok {
						out = append(out, name)
					}
				}
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func wtGet() *cli.Command {
	description := "Fields:\n  " + strings.Join(worktreeFieldTemplates(), "\n  ")
	return withSeeAlso(withExamples(withArgs(withResult[[]cli_out.WorktreeField](&cli.Command{
		Name:          "get",
		Usage:         "Print one or more facts about a worktree",
		Description:   description,
		ShellComplete: completeWorktreeGet,
		Action: func(ctx context.Context, c *cli.Command) error {
			args := worktreeGetSpec.all(c)
			fields, selector := splitGetArgs(args)
			for _, field := range fields {
				if !isWorktreeFieldSyntax(field) {
					return cli_err.Classify(cli_err.KindNotFound, fmt.Errorf(
						"field %q does not exist; valid fields: %s",
						field, strings.Join(worktreeFieldTemplates(), ", "),
					))
				}
			}
			st, closer, err := openLogStore(ctx)
			if err != nil {
				return err
			}
			defer closer()
			row, err := targetWorktree(ctx, st, selector)
			if err != nil {
				return err
			}
			view, err := worktree.ViewOf(ctx, st, row.ID)
			if err != nil {
				return err
			}
			values := make([]cli_out.WorktreeField, len(fields))
			for i, field := range fields {
				access, ok := worktreeFieldAccessorFor(field)
				if !ok {
					return unknownFieldError(view, field)
				}
				value, ok := access(view, field)
				if !ok {
					return unknownFieldError(view, field)
				}
				values[i] = cli_out.WorktreeField{Name: field, Value: value}
			}
			out := ui.OutputFrom(ctx)
			return out.Result(values, func(w io.Writer) {
				for _, v := range values {
					_, _ = fmt.Fprintln(w, v.Value)
				}
			})
		},
	}), worktreeGetSpec),
		`treeman worktree get path`,
		`treeman worktree get port.web PROJ-1234`,
		`treeman worktree get state`,
	), "treeman worktree show", "treeman worktree env")
}

var worktreeGetSpec = argsSpec{usage: "<field>... " + worktreeArgUsage, min: 1, max: -1}

func splitGetArgs(args []string) (fields []string, selector string) {
	if len(args) >= 2 && !isWorktreeFieldSyntax(args[len(args)-1]) {
		return args[:len(args)-1], args[len(args)-1]
	}
	return args, ""
}

func isWorktreeFieldSyntax(arg string) bool {
	if _, ok := worktreeGetFields[arg]; ok {
		return true
	}
	return strings.HasPrefix(arg, "port.") || strings.HasPrefix(arg, "url.") || strings.HasPrefix(arg, "store.")
}

func unknownFieldError(view worktree.View, field string) error {
	return cli_err.Classify(cli_err.KindNotFound, fmt.Errorf(
		"field %q does not exist on worktree %s; valid fields: %s",
		field, view.Worktree.Slug, strings.Join(worktreeFieldNames(view), ", "),
	))
}

func completeWorktreeGet(ctx context.Context, c *cli.Command) {
	st, err := openSharedStore(ctx)
	if err != nil {
		warnCompletion(err)
		return
	}
	row, err := targetWorktree(ctx, st, "")
	if err != nil {
		warnCompletion(err)
		return
	}
	view, err := worktree.ViewOf(ctx, st, row.ID)
	if err != nil {
		warnCompletion(err)
		return
	}
	typed := c.Args().Slice()
	for _, name := range worktreeFieldNames(view) {
		if !slices.Contains(typed, name) {
			_, _ = fmt.Fprintln(os.Stdout, name)
		}
	}
}

func wtEnv() *cli.Command {
	cmd := withResult[map[string]string](&cli.Command{
		Name:          "env",
		Usage:         "Print a worktree's TREEMAN_* variables",
		ShellComplete: completeWorktrees,
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name:    "export",
				Aliases: []string{"e"},
				Usage:   "prefix each line with `export ` for `eval \"$(treeman worktree env --export)\"`",
			},
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			selector := worktreeSelector(c)
			st, closer, err := openLogStore(ctx)
			if err != nil {
				return err
			}
			defer closer()
			row, err := targetWorktree(ctx, st, selector)
			if err != nil {
				return err
			}
			view, err := worktree.ViewOf(ctx, st, row.ID)
			if err != nil {
				return err
			}
			vars := hooks.WorktreeEnv(view.HookWorktree)
			out := ui.OutputFrom(ctx)
			return out.Result(vars, func(w io.Writer) {
				writeWorktreeEnv(w, vars, c.Bool("export"))
			})
		},
	})
	return withSeeAlso(withExamples(withArgs(cmd, worktreeArgSpec),
		`treeman worktree env`,
		`eval "$(treeman worktree env --export)"`,
		`treeman worktree env PROJ-1234`,
	), "treeman worktree get", "treeman hook run")
}

func writeWorktreeEnv(w io.Writer, vars map[string]string, export bool) {
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		line := k + "=" + shellQuoteEnvValue(vars[k])
		if export {
			line = "export " + line
		}
		_, _ = fmt.Fprintln(w, line)
	}
}

func shellQuoteEnvValue(value string) string {
	if value == "" {
		return "''"
	}
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case strings.ContainsRune("_@%+=:,./-", r):
		default:
			return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
		}
	}
	return value
}

// wtWait — `treeman worktree wait [worktree]` blocks until the newest
// finalize for that worktree — queued or running — has either succeeded
// (`worktree:create:end`) or failed (level=error, event_type=worktree:create:error):
// the way to wait for work another process started. The exit code is
// that of --wait: 0 on success, 1 on failure, 5 on --timeout.
func wtWait() *cli.Command {
	cmd := withResult[cli_out.Worktree](&cli.Command{
		Name:  "wait",
		Usage: "Wait for a worktree's finalize to finish",
		Description: `Returns when the worktree's newest finalize ends, printing the
worktree (with --json, its object). The finalize that follows a plain
create leaves the worktree dormant (no setup hooks, no databases), so
the wait ends there. To block until its databases exist, run
` + "`treeman worktree create <branch> --setup --wait`" + ` or
` + "`treeman worktree setup <worktree> --wait`" + ` instead.`,
		ShellComplete: completeWorktrees,
		Flags:         []cli.Flag{timeoutFlag("")},
		Action: func(ctx context.Context, c *cli.Command) error {
			w, err := waitFor(c)
			if err != nil {
				return err
			}
			selector := worktreeSelector(c)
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
			ui.OutputFrom(ctx).Notice("waiting for finalize on %s…", ui.Cyan(row.Slug))
			what := "the finalize of " + row.Slug
			if err := w.await(ctx, what, func(ctx context.Context) error {
				return awaitDaemonWork(ctx, st, finalizeWork, row, anchor)
			}); err != nil {
				return err
			}
			return printWorktree(ctx, row.Path)
		},
	})
	return withSeeAlso(withExamples(withArgs(cmd, worktreeArgSpec),
		`treeman worktree wait`,
		`treeman worktree wait PROJ-1234 --timeout 60s`,
	), "treeman worktree setup", "treeman worktree create")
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
// wait surface renders.
func loadWorktreeRow(ctx context.Context, st *store.Store, selector string) (worktreeRow, error) {
	row, err := targetWorktree(ctx, st, selector)
	if err != nil {
		return worktreeRow{}, err
	}
	loaded := worktreeRow{ID: row.ID, Slug: row.Slug, Branch: row.Branch, Path: row.Path}
	if err := st.DB.QueryRowContext(ctx, `SELECT created_at FROM worktrees WHERE id = ?`, row.ID).Scan(&loaded.CreatedAt); err != nil {
		return worktreeRow{}, fmt.Errorf("read the creation time of worktree #%d: %w", row.ID, err)
	}
	return loaded, nil
}

// finalizeFailed reports whether ev is a failed finalize.
func finalizeFailed(ev store.Event) bool {
	return ev.EventType == store.EvtWorktreeCreateError && ev.Level == store.LevelError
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
