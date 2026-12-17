package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/urfave/cli/v3"

	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/resolve"
	"github.com/stubbedev/treeman/internal/services"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/ui"
	"github.com/stubbedev/treeman/pkg/cli_out"
	"github.com/stubbedev/treeman/pkg/rpc"
)

// ServiceCmd — `treeman service` manages a worktree's long-running
// dev services: list, start, stop, restart, logs and open.
func ServiceCmd() *cli.Command {
	return &cli.Command{
		Name:  "service",
		Usage: "Inspect and control a worktree's on-demand services",
		Commands: []*cli.Command{
			serviceListCmd(),
			serviceUpCmd(),
			serviceDownCmd(),
			serviceRestartCmd(),
			serviceLogsCmd(),
			serviceOpenCmd(),
		},
	}
}

func serviceListCmd() *cli.Command {
	return withSeeAlso(withExamples(withArgs(withResult[[]cli_out.ServiceStatus](&cli.Command{
		Name:          "ls",
		Usage:         "List services and their state",
		ShellComplete: completeWorktrees,
		Flags: []cli.Flag{
			&cli.BoolFlag{Name: "all", Aliases: []string{"a"}, Usage: "list the services of every worktree"},
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			selector := worktreeArgSpec.first(c)
			all := c.Bool("all")
			if all && selector != "" {
				return cli_err.Usagef("--all and a worktree argument are mutually exclusive")
			}
			req := rpc.Request{Method: rpc.MethodServiceList, ServiceList: &rpc.ServiceListArgs{}}
			if !all {
				row, err := resolveServiceWorktree(ctx, selector)
				if err != nil {
					return err
				}
				req.ServiceList.WorktreePath = row.Path
			}
			statuses, err := callService(ctx, req, "service ls")
			if err != nil {
				return err
			}
			docs := rpc.ServiceStatusesJSON(statuses)
			out := ui.OutputFrom(ctx)
			if len(docs) == 0 && out.Mode() != ui.ModeJSON {
				out.Notice("no services configured")
			}
			return out.Result(docs, func(io.Writer) { renderServiceTable(out, docs, all) })
		},
	}), worktreeArgSpec), "treeman service ls --all"), "treeman service up", "treeman service logs")
}

func serviceUpCmd() *cli.Command {
	return serviceActionCmd("up", "Start services now without waiting for a connection", "service up")
}

func serviceDownCmd() *cli.Command {
	return serviceActionCmd("down", "Stop services; the next connection starts them again", "service down")
}

func serviceRestartCmd() *cli.Command {
	return serviceActionCmd("restart", "Stop and restart services", "service restart")
}

func serviceActionCmd(name, usage, label string) *cli.Command {
	return withSeeAlso(withExamples(withArgs(withResult[[]cli_out.ServiceStatus](&cli.Command{
		Name:          name,
		Usage:         usage,
		ShellComplete: completeServiceNames,
		Action: func(ctx context.Context, c *cli.Command) error {
			names, selector, err := splitServiceArgs(ctx, c)
			if err != nil {
				return err
			}
			row, err := resolveServiceWorktree(ctx, selector)
			if err != nil {
				return err
			}
			args := &rpc.ServiceArgs{WorktreePath: row.Path, Names: names}
			var req rpc.Request
			switch name {
			case "up":
				req = rpc.Request{Method: rpc.MethodServiceUp, ServiceUp: args}
			case "down":
				req = rpc.Request{Method: rpc.MethodServiceDown, ServiceDown: args}
			case "restart":
				req = rpc.Request{Method: rpc.MethodServiceRestart, ServiceRestart: args}
			default:
				return fmt.Errorf("unknown service action %q", name)
			}
			statuses, err := callService(ctx, req, label)
			if err != nil {
				return err
			}
			docs := rpc.ServiceStatusesJSON(statuses)
			out := ui.OutputFrom(ctx)
			if len(docs) == 0 && out.Mode() != ui.ModeJSON {
				out.Notice("no services configured")
			}
			return out.Result(docs, func(io.Writer) { renderServiceTable(out, docs, false) })
		},
	}), argsSpec{usage: "[name...] " + worktreeArgUsage, max: -1}), "treeman service "+name), "treeman service ls")
}

const serviceLogLinesFlagName = "lines"

var serviceLogsSpec = argsSpec{usage: "<name> " + worktreeArgUsage, min: 1, max: 2}

func serviceLogsCmd() *cli.Command {
	return withSeeAlso(withExamples(withArgs(&cli.Command{
		Name:          "logs",
		Usage:         "Print a service's log file directly",
		ShellComplete: completeServiceNames,
		Flags: []cli.Flag{
			&cli.BoolFlag{Name: followFlagName, Aliases: []string{"f"}, Usage: "stream new log output as it is written"},
			&cli.IntFlag{
				Name:    serviceLogLinesFlagName,
				Aliases: []string{"n"},
				Value:   50,
				Usage:   "lines of the log to print before following",
			},
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			name := c.Args().First()
			if !config.ServiceIDPattern.MatchString(name) {
				return cli_err.Usagef("invalid service name %q", name)
			}
			selector := serviceLogsSpec.at(c, 1)
			if n := c.Int(serviceLogLinesFlagName); n < 0 {
				return cli_err.Usagef("--n must be zero or positive, got %d", n)
			}
			st, err := openSharedStore(ctx)
			if err != nil {
				return err
			}
			row, err := targetWorktree(ctx, st, selector)
			if err != nil {
				return err
			}
			repoRoot, err := st.RepoPath(ctx, row.RepoID)
			if err != nil {
				return fmt.Errorf("resolve the repo of worktree #%d: %w", row.ID, err)
			}
			cfg, err := resolve.LoadResolvedForWorktree(repoRoot, row.Path)
			if err != nil {
				return err
			}
			if _, ok := cfg.Services[name]; !ok {
				return cli_err.Classify(cli_err.KindNotFound, fmt.Errorf("unknown service %q in %s", name, row.Path))
			}
			logPath := services.LogPath(row.ID, name)
			out := ui.OutputFrom(ctx)
			if !c.Bool("follow") {
				lines, err := services.TailLines(logPath, c.Int(serviceLogLinesFlagName))
				if err != nil {
					if errors.Is(err, os.ErrNotExist) {
						return cli_err.Classify(cli_err.KindNotFound,
							fmt.Errorf("no log file for service %q in %s at %s", name, row.Path, logPath))
					}
					return fmt.Errorf("logs of service %s in %s: %w", name, row.Path, err)
				}
				for _, line := range lines {
					_, _ = fmt.Fprintln(out.Stdout(), line)
				}
				return nil
			}
			if out.Mode() != ui.ModeJSON {
				out.Tip("following %s — ctrl+c to stop", logPath)
			}
			return followServiceLog(ctx, out.Stdout(), logPath, c.Int(serviceLogLinesFlagName))
		},
	}, serviceLogsSpec), "treeman service logs web -n 100"), "treeman service ls")
}

var serviceOpenSpec = argsSpec{usage: "[name] " + worktreeArgUsage, max: 2}

func serviceOpenCmd() *cli.Command {
	return withSeeAlso(withExamples(withArgs(withResult[cli_out.ServiceURL](&cli.Command{
		Name:          "open",
		Usage:         "Print the URL of a service",
		ShellComplete: completeServiceNames,
		Action: func(ctx context.Context, c *cli.Command) error {
			args := c.Args().Slice()
			name, selector := "", ""
			switch len(args) {
			case 1:
				isName, err := isCurrentServiceName(ctx, args[0])
				if err != nil {
					return err
				}
				if isName {
					name = args[0]
				} else {
					selector = args[0]
				}
			case 2:
				name, selector = args[0], args[1]
			}
			row, err := resolveServiceWorktree(ctx, selector)
			if err != nil {
				return err
			}
			statuses, err := callService(ctx, rpc.Request{
				Method:      rpc.MethodServiceList,
				ServiceList: &rpc.ServiceListArgs{WorktreePath: row.Path},
			}, "service open")
			if err != nil {
				return err
			}
			chosen, err := chooseServiceToOpen(statuses, name, row.Path)
			if err != nil {
				return err
			}
			url := fmt.Sprintf("http://localhost:%d", chosen.Port)
			doc := cli_out.ServiceURL{Worktree: row.Path, Service: chosen.Name, URL: url}
			out := ui.OutputFrom(ctx)
			return out.Result(doc, func(w io.Writer) { _, _ = fmt.Fprintln(w, url) })
		},
	}), serviceOpenSpec), "treeman service open web"), "treeman service ls")
}

func chooseServiceToOpen(statuses []rpc.ServiceStatus, name, worktree string) (rpc.ServiceStatus, error) {
	if name != "" {
		for _, s := range statuses {
			if s.Name != name {
				continue
			}
			if s.Port == 0 {
				return rpc.ServiceStatus{}, fmt.Errorf("service %q in %s has no port", name, worktree)
			}
			return s, nil
		}
		return rpc.ServiceStatus{}, cli_err.Classify(cli_err.KindNotFound,
			fmt.Errorf("unknown service %q in %s", name, worktree))
	}
	for _, s := range statuses {
		if s.Port != 0 {
			return s, nil
		}
	}
	return rpc.ServiceStatus{}, cli_err.Classify(cli_err.KindNotFound,
		fmt.Errorf("no service with a port is declared in %s", worktree))
}

func resolveServiceWorktree(ctx context.Context, selector string) (store.WorktreeRow, error) {
	st, err := openSharedStore(ctx)
	if err != nil {
		return store.WorktreeRow{}, fmt.Errorf("open the treeman store: %w", err)
	}
	return targetWorktree(ctx, st, selector)
}

func callService(ctx context.Context, req rpc.Request, action string) ([]rpc.ServiceStatus, error) {
	resp, err := rpc.Call(ctx, req)
	if err != nil {
		if errors.Is(err, rpc.ErrDaemonUnreachable) {
			return nil, fmt.Errorf("%s: %w — the daemon is not running; start it with `treeman daemon start`", action, err)
		}
		return nil, fmt.Errorf("%s: %w", action, err)
	}
	if err := resp.Failure(); err != nil {
		return nil, fmt.Errorf("%s: %w", action, err)
	}
	if resp.Kind != rpc.KindServices {
		return nil, fmt.Errorf("%s: unexpected response %q", action, resp.Kind)
	}
	return resp.Services, nil
}

// splitServiceArgs splits `[name...] [worktree]`: the last argument is
// a worktree selector unless it names a service of the cwd worktree.
func splitServiceArgs(ctx context.Context, c *cli.Command) ([]string, string, error) {
	args := c.Args().Slice()
	if len(args) == 0 {
		return nil, "", nil
	}
	last := args[len(args)-1]
	isName, err := isCurrentServiceName(ctx, last)
	if err == nil && isName {
		return args, "", nil
	}
	if err == nil {
		return args[:len(args)-1], last, nil
	}
	if _, terr := targetCheckout(ctx, last); terr == nil {
		return args[:len(args)-1], last, nil
	}
	return nil, "", err
}

func isCurrentServiceName(ctx context.Context, name string) (bool, error) {
	names, err := currentServiceNames(ctx)
	if err != nil {
		return false, err
	}
	_, ok := names[name]
	return ok, nil
}

func currentServiceNames(ctx context.Context) (map[string]bool, error) {
	target, err := targetCheckout(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("resolve the current worktree's services: %w", err)
	}
	cfg, err := resolve.LoadResolvedForWorktree(target.RepoRoot, target.Path)
	if err != nil {
		return nil, fmt.Errorf("load the config of %s: %w", target.Path, err)
	}
	out := make(map[string]bool, len(cfg.Services))
	for name := range cfg.Services {
		out[name] = true
	}
	return out, nil
}

func completeServiceNames(ctx context.Context, c *cli.Command) {
	names, err := currentServiceNames(ctx)
	if err != nil {
		warnCompletion(err)
		return
	}
	all := make([]string, 0, len(names))
	for name := range names {
		all = append(all, name)
	}
	sort.Strings(all)
	typed := c.Args().Slice()
	for _, n := range all {
		if !slices.Contains(typed, n) {
			_, _ = fmt.Fprintln(os.Stdout, n)
		}
	}
}

func renderServiceTable(out *ui.Output, statuses []cli_out.ServiceStatus, all bool) {
	if len(statuses) == 0 {
		return
	}
	headers := []string{"SERVICE", "STATE", "PORT", "PID", "CONNS", "SINCE"}
	if all {
		headers = append([]string{"WORKTREE"}, headers...)
	}
	tbl := ui.NewTable(headers...)
	for _, s := range statuses {
		cells := []string{
			s.Name,
			ui.Status(s.State),
			optionalIntCell(s.Port),
			optionalIntCell(s.PID),
			strconv.Itoa(s.Conns),
			serviceSinceCell(s.StartedAt),
		}
		if all {
			cells = append([]string{s.Worktree}, cells...)
		}
		tbl.Row(cells...)
	}
	out.Table(tbl)
}

func optionalIntCell(v *int64) string {
	if v == nil {
		return "—"
	}
	return strconv.FormatInt(*v, 10)
}

func serviceSinceCell(t *cli_out.Time) string {
	if t == nil {
		return "—"
	}
	parsed, err := time.Parse(time.RFC3339Nano, string(*t))
	if err != nil {
		return string(*t)
	}
	return lastLabel(parsed.Unix(), 0)
}

type serviceLogFollower struct {
	path   string
	w      io.Writer
	f      *os.File
	offset int64
}

func (l *serviceLogFollower) close() {
	if l.f != nil {
		_ = l.f.Close()
		l.f = nil
	}
}

func (l *serviceLogFollower) open() error {
	nf, err := os.Open(l.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("open service log %s: %w", l.path, err)
	}
	l.f = nf
	l.offset = 0
	return nil
}

func (l *serviceLogFollower) printInitial(n int) error {
	if n <= 0 {
		return nil
	}
	fi, err := l.f.Stat()
	if err != nil {
		return fmt.Errorf("stat service log %s: %w", l.path, err)
	}
	if fi.Size() > 0 {
		buf := make([]byte, fi.Size())
		read, err := l.f.ReadAt(buf, 0)
		if err != nil && !errors.Is(err, io.EOF) {
			return fmt.Errorf("read service log %s: %w", l.path, err)
		}
		lines := strings.Split(strings.TrimSuffix(string(buf[:read]), "\n"), "\n")
		if len(lines) > n {
			lines = lines[len(lines)-n:]
		}
		for _, line := range lines {
			_, _ = fmt.Fprintln(l.w, line)
		}
	}
	l.offset = fi.Size()
	return nil
}

func (l *serviceLogFollower) drain() error {
	if l.f == nil {
		return nil
	}
	next, err := drainLog(l.f, l.offset, l.w)
	if err != nil {
		return fmt.Errorf("follow service log %s: %w", l.path, err)
	}
	l.offset = next
	return nil
}

func (l *serviceLogFollower) switchIfRotated() (bool, error) {
	if l.f == nil {
		return false, nil
	}
	fi, err := l.f.Stat()
	if err != nil {
		return false, fmt.Errorf("follow service log %s: %w", l.path, err)
	}
	current, err := os.Stat(l.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("follow service log %s: %w", l.path, err)
	}
	if !os.SameFile(fi, current) {
		if err := l.drain(); err != nil {
			return false, err
		}
		l.close()
		if err := l.open(); err != nil {
			return false, err
		}
		return l.f != nil, nil
	}
	if current.Size() < l.offset {
		l.offset = 0
	}
	return false, nil
}

func followServiceLog(ctx context.Context, w io.Writer, path string, initial int) error {
	l := &serviceLogFollower{path: path, w: w}
	defer l.close()
	if err := l.open(); err != nil {
		return err
	}
	if l.f == nil {
		return cli_err.Classify(cli_err.KindNotFound, fmt.Errorf("no log at %s", path))
	}
	if err := l.printInitial(initial); err != nil {
		return err
	}
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		if l.f != nil {
			if err := l.drain(); err != nil {
				return err
			}
			switched, err := l.switchIfRotated()
			if err != nil {
				return err
			}
			if switched {
				continue
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			if l.f == nil {
				if err := l.open(); err != nil {
					return err
				}
			}
		}
	}
}

func drainLog(f *os.File, offset int64, w io.Writer) (int64, error) {
	fi, err := f.Stat()
	if err != nil {
		return offset, err
	}
	size := fi.Size()
	if size <= offset {
		return offset, nil
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return offset, err
	}
	n, err := io.CopyN(w, f, size-offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return offset + n, err
	}
	return offset + n, nil
}
