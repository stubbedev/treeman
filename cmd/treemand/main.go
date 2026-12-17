// Command treemand — the treeman daemon. Listens on a unix domain
// socket, dispatches RPCs, owns per-repo watchers, mirrors events
// into the SQLite event log.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/daemon"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/version"
	"github.com/stubbedev/treeman/internal/worktree_lock"
	"github.com/stubbedev/treeman/pkg/rpc"
	"github.com/stubbedev/treeman/pkg/safe_go"
)

// Goroutine labels for the daemon's process-lifetime loops + RPC
// plumbing, in the same colon-hierarchy convention as event types and
// the internal daemon labels. Passed to safe_go.Go for panic recovery.
const (
	lblWatchdog       = "loop:watchdog"
	lblTeardownResume = "boot:teardown-resume"
	lblCatchUpCleanup = "boot:catch-up-cleanup"
	lblStageReap      = "boot:restore-stage-reap"
	lblSnapshotGC     = "loop:snapshot-gc"
	lblWALCheckpoint  = "loop:wal-checkpoint"
	lblLogPrune       = "loop:log-prune"
	lblAutoFetch      = "loop:auto-fetch"
	lblHUPReload      = "loop:hup-reload"
	lblAccept         = "rpc:accept"
	lblConn           = "rpc:conn"
	lblBoot           = "boot"
)

// slogLevel parses a daemon.log_level YAML value into a slog.Level.
// Unknown values fall back to info with a stderr warning so a typo
// doesn't silently degrade visibility.
func slogLevel(raw string) slog.Level {
	switch raw {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	case "", "info":
		return slog.LevelInfo
	}
	fmt.Fprintf(os.Stderr, "treemand: unknown daemon.log_level %q, defaulting to info\n", raw)
	return slog.LevelInfo
}

func main() {
	if len(os.Args) >= 2 && (os.Args[1] == "--version" || os.Args[1] == "-V") {
		fmt.Printf("treemand %s\n", version.Version)
		return
	}

	if _, err := config.ConfigureGlobalPath(""); err != nil {
		fmt.Fprintln(os.Stderr, "treemand:", err)
		os.Exit(1)
	}
	gcfg, err := config.LoadGlobal()
	if err != nil {
		fmt.Fprintln(os.Stderr, "treemand: load the global config:", err)
		os.Exit(1)
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slogLevel(gcfg.Daemon.LogLevel)}))
	slog.SetDefault(logger)

	if err := run(gcfg.Daemon, gcfg.Notifications); err != nil {
		slog.Error("treemand exited", "err", err)
		os.Exit(1)
	}
}

func run(dcfg config.DaemonConfig, nc config.NotificationsConfig) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// SIGHUP is a deliberate operator-driven reload trigger; we want
	// it routed to the reloader, NOT folded into the shutdown signal
	// set above. Register it independently so the default Go handler
	// (which would terminate the process) is overridden.
	hupCh := make(chan os.Signal, 1)
	signal.Notify(hupCh, syscall.SIGHUP)
	defer signal.Stop(hupCh)

	dbPath, err := store.DefaultDBPath()
	if err != nil {
		return fmt.Errorf("db path: %w", err)
	}
	releaseDaemonLock, err := worktree_lock.AcquireDaemon()
	if err != nil {
		return fmt.Errorf("claim store %s: %w", dbPath, err)
	}
	defer releaseDaemonLock()
	s, err := store.Open(ctx, dbPath)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() { _ = s.Close() }()
	s.StartEventBatcher(ctx)
	slog.Info("treemand starting", "db", dbPath)

	sockPath, err := rpc.SocketPath()
	if err != nil {
		return err
	}
	daemon.RemoveStale(sockPath)
	if dir := filepath.Dir(sockPath); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("mkdir %s: %w", dir, err)
		}
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "unix", sockPath)
	if err != nil {
		return fmt.Errorf("bind %s: %w", sockPath, err)
	}
	if err := daemon.Lockdown(sockPath); err != nil {
		_ = ln.Close()
		return err
	}

	bg, stopBg := context.WithCancelCause(context.Background())
	defer stopBg(daemon.ErrDaemonStopping)
	st := daemon.NewState(bg, s, dcfg.LifecycleSlots)
	slog.Info("treemand listening",
		"event_type", store.EvtDaemonStart,
		"socket", sockPath,
		"pid", os.Getpid())
	_ = s.WriteEvent(ctx, store.LevelInfo, store.EvtDaemonStart, "treemand listening",
		0, 0, "", 0, map[string]string{"socket": sockPath})

	// Desktop notifications (opt-in via the global `notifications:`
	// block). Registered after the store + batcher are up so the hook
	// can fan lifecycle events out to notify-send / osascript.
	// ConfigReloader.ReloadAll re-registers it on every global-config
	// reload (fsnotify edit, SIGHUP, or config_reload RPC), so changes
	// take effect live without a restart.
	daemon.RegisterNotifier(st, nc)

	// Config reloader. Subscribes to the global config dir
	// `~/.config/treeman/` immediately; per-repo dirs are added below
	// as we resume watchers (and by `startRepoWatcher` for new repos
	// enrolled at runtime).
	cr, err := daemon.NewConfigReloader(st)
	if err != nil {
		slog.Warn("config reloader init failed (continuing without hot-reload)", "err", err)
	} else {
		st.ConfigReloader = cr
		cr.Start(ctx)
	}

	// Reconcile any finalize that was in flight when the previous
	// daemon died — the goroutine is gone, so the row would otherwise
	// stay at derived state=preparing forever. SweepStalePreparing
	// emits a synthetic worktree:create:error error so the user sees the wedge
	// and can rerun `treeman worktree setup`. Runs BEFORE watchers come
	// up so the stale event is visible regardless of whether a fresh
	// finalize is about to fire.
	daemon.SweepStalePreparing(ctx, st)

	// Auto-resume per-repo watchers on boot. Each known repo gets
	// its watchers re-spawned via the same path config reload
	// takes. Failures per-repo are logged + skipped
	// — a missing or moved repo dir shouldn't abort daemon startup.
	//
	// Parallelised with a bounded worker pool: each repo load reads
	// the layered config from disk,
	// both of which dominate boot time on hosts with many registered
	// repos. 8 concurrent resumes keeps the host responsive while
	// cutting boot wall-time roughly proportionally.
	// Reap registry rows for repos whose root has vanished from disk
	// (ephemeral /tmp e2e checkouts, scratch clones) BEFORE listing
	// repos for watcher resume, so dead repos neither get watchers nor
	// drag their events / hook_runs / snapshots rows forever.
	daemon.ReapDeadRepos(ctx, st)

	repoPaths, err := s.ListRepoPaths(ctx)
	if err != nil {
		slog.Error("list registered repos at boot: repo watchers are not resumed and trash dirs are not swept", "err", err)
	}
	resumeRepoWatchers(ctx, st, repoPaths)

	// Reap any `.treeman-trash/` leftovers from a previously crashed
	// daemon. The background reaper runs on st.BgCtx so it survives
	// the originating RPC but dies with the daemon — meaning a hard
	// host crash mid-reap orphans the trash entries until next boot.
	// Sweep on startup so they don't accumulate indefinitely.
	daemon.SweepTrashDirs(ctx, st, repoPaths)

	// Reap port reservations orphaned by an interrupted teardown or a
	// pre-release binary that soft-deleted a worktree without releasing
	// its ports. Leaked rows still hold their port (one row per port), so
	// without this the allocator climbs out of the configured range over
	// time.
	daemon.SweepOrphanWorktreePorts(ctx, st)

	daemon.BackfillSnapshotConnections(ctx, st)

	// Enroll opt-in main worktrees BEFORE listing active worktrees so
	// the boot resume below spawns watchers against the repo root for
	// every repo where `main_worktree.enabled: true`. Idempotent —
	// flips a row's is_main + slug to match the current branch.
	enrollMainWorktrees(ctx, st, repoPaths)

	// No private server survives a daemon restart: remove what the
	// previous daemon left running before the resume below listens on
	// the worktrees' private server ports again.
	sweepBeforeResume(ctx, st)
	safe_go.Go(lblCatchUpCleanup, "", func() { daemon.DropCatchUpCopies(st.BgCtx, st) })

	// Auto-resume per-worktree fsnotify watchers. Migrations and
	// dumps live in the worktree (each linked worktree has its own
	// branch checkout), so the file watcher is rooted there.
	resumeWorktreeWatchers(ctx, s, st)

	// Auto-resume lifecycle watchers for every registered repo. The
	// lifecycle watcher tails `<common-dir>/worktrees/` so
	// `git worktree add`/`remove` runs outside the treeman CLI still
	// fire setup / teardown. Unconditional — worktree
	// lifecycle is infrastructure, not user policy.
	resumeLifecycleWatchers(ctx, s, st)

	// Finish teardowns and engine cleanups the previous daemon was
	// stopped in the middle of. Off the boot path: a resumed engine
	// drop can take minutes.
	safe_go.Go(lblTeardownResume, "", func() { resumeTeardowns(st) })

	safe_go.Go(lblStageReap, "", func() { daemon.ReapRestoreStages(st.BgCtx, st) })

	// Watchdog for in-flight FinalizeWorktree goroutines: cancels +
	// flags any that exceed the prepare timeout. Catches the
	// daemon-alive-but-child-wedged variant of issue #9 that
	// SweepStalePreparing (boot-only) can't cover.
	safe_go.Go(lblWatchdog, "", func() { daemon.FinalizeWatchdogLoop(st.BgCtx, st) })

	// Periodic snapshot GC sweep. Runs at the cadence declared by
	// `snapshots.retention.gc_interval_minutes` (default 60); each
	// tick walks every registered repo and evicts cached templates
	// above `cap_per_repo`. Bare-bones for now — age/size sweeps
	// (MaxAgeDays, MaxTotalGb) land here later.
	safe_go.Go(lblSnapshotGC, "", func() { daemon.SnapshotGCLoop(ctx, st) })
	safe_go.Go(lblWALCheckpoint, "", func() { daemon.WALCheckpointLoop(ctx, st) })
	// Daemon-side retention sweep — drops events / hook_runs (and
	// cascaded hook_log_chunks) older than `logs.keep_days`.
	safe_go.Go(lblLogPrune, "", func() { daemon.LogPruneLoop(ctx, st) })
	// Periodic `git fetch --all --prune` + best-effort
	// `git merge --ff-only @{u}` per registered repo's worktrees.
	// Returns immediately when `auto_fetch.enabled: false` in the
	// global config.
	safe_go.Go(lblAutoFetch, "", func() { daemon.AutoFetchLoop(ctx, st) })

	// SIGHUP → full reload. Independent of the shutdown signal set so
	// `kill -HUP $(pgrep treemand)` is a deterministic operator knob
	// and matches Unix daemon convention.
	if cr != nil {
		safe_go.Go(lblHUPReload, "", func() { hupReloadLoop(ctx, st, cr, hupCh) })
	}

	shutdown := make(chan struct{}, 1)
	safe_go.Go(lblAccept, "", func() { acceptLoop(bg, ln, st, shutdown) })

	select {
	case <-ctx.Done():
		slog.Info("daemon_stopped — signal received")
		_ = s.WriteEvent(ctx, store.LevelInfo, store.EvtDaemonStop, "SIGTERM/SIGINT received", 0, 0, "", 0, nil)
	case <-shutdown:
		slog.Info("daemon_stopped — shutdown rpc")
		_ = s.WriteEvent(ctx, store.LevelInfo, store.EvtDaemonStop, "shutdown requested", 0, 0, "", 0, nil)
	}
	_ = ln.Close()
	_ = os.Remove(sockPath)
	stop()
	stopBg(daemon.ErrDaemonStopping)
	drainInFlight(st)
	return nil
}

// resumeTeardowns finishes the teardowns the previous daemon stopped in
// the middle of, then the engine cleanups it left pending; a resumed
// teardown starts its own cleanup, which the retry leaves alone.
func resumeTeardowns(st *daemon.State) {
	daemon.SweepInterruptedTeardowns(st.BgCtx, st)
	daemon.RetryPendingTeardowns(st.BgCtx, st)
}

func sweepBeforeResume(ctx context.Context, st *daemon.State) {
	daemon.SweepPrivateServers(ctx, st)
	if err := daemon.SweepOrphanServices(); err != nil {
		slog.Warn("sweep orphaned service process groups", "err", err)
	}
	if err := daemon.EnsureWorktreeServices(ctx, st); err != nil {
		slog.Warn("ensure worktree services at boot", "err", err)
	}
}

func drainInFlight(st *daemon.State) {
	drainCtx, cancelDrain := context.WithTimeout(context.Background(), shutdownDrainTimeout)
	defer cancelDrain()
	if stuck := st.WaitTeardownsDrained(drainCtx); len(stuck) > 0 {
		slog.Error("teardowns still running at shutdown; the next daemon start resumes them", "worktrees", stuck)
	}
	if stuck := st.WaitEngineCleanupsDrained(drainCtx); len(stuck) > 0 {
		slog.Error("engine cleanups still running at shutdown; the next daemon start resumes them", "worktrees", stuck)
	}
	if stuck := st.WaitFinalizesDrained(drainCtx); len(stuck) > 0 {
		slog.Error("finalizes still running at shutdown; the next daemon start fails them for an automatic re-run", "worktrees", stuck)
	}
	if err := st.CloseServices(drainCtx); err != nil {
		slog.Error("services not stopped at shutdown; the next daemon start sweeps their pidfiles", "err", err)
	}
	if err := st.ClosePrivateServers(drainCtx); err != nil {
		slog.Error("private servers not removed at shutdown; the next daemon start removes them", "err", err)
	}
	if !st.WaitBackgroundDropsDrained(drainCtx) {
		slog.Error("background restore-stage drops cancelled at the shutdown deadline; the next daemon start reaps their stages")
	}
}

// shutdownDrainTimeout bounds how long shutdown waits for in-flight
// teardowns, engine cleanups, finalizes and their background
// restore-stage drops to reach a stopping point (an interrupted
// finalize records itself as failed for an automatic re-run, an
// interrupted engine cleanup stays pending for the retry sweep) before
// the store closes under them; it stays well inside systemd's default
// 90s stop timeout.
const shutdownDrainTimeout = 30 * time.Second

// resumeRepoWatchers re-spawns per-repo watchers on boot via the same
// path config reload takes. Failures per-repo are logged +
// skipped — a missing or moved repo dir shouldn't abort startup.
func resumeRepoWatchers(ctx context.Context, st *daemon.State, repoPaths []string) {
	parallelFor(repoPaths, 8, func(p string) {
		if _, err := os.Stat(p); err != nil {
			slog.Warn("resume watcher skipped (path missing)", "repo", p, "err", err)
			return
		}
		if err := daemon.ResumeRepoWatcher(ctx, st, p); err != nil {
			slog.Warn("resume watcher failed", "repo", p, "err", err)
			return
		}
		slog.Info("resumed watcher", "repo", p)
	})
}

// enrollMainWorktrees flips each repo's main worktree row to match the
// current branch where `main_worktree.enabled: true`. Idempotent.
func enrollMainWorktrees(ctx context.Context, st *daemon.State, repoPaths []string) {
	for _, p := range repoPaths {
		if _, err := os.Stat(p); err != nil {
			continue
		}
		if _, err := daemon.EnrollMainWorktree(ctx, st, p); err != nil {
			slog.Warn("main worktree enroll skipped", "repo", p, "err", err)
		}
	}
}

// resumeWorktreeWatchers re-spawns the per-worktree watchers on boot:
// the HEAD watcher of every live worktree and the inputs watcher of the
// set-up ones.
func resumeWorktreeWatchers(ctx context.Context, s *store.Store, st *daemon.State) {
	wts, err := s.ListActiveWorktrees(ctx)
	if err != nil {
		slog.Error("list active worktrees at boot: worktree watchers are not resumed", "err", err)
		return
	}
	if err := daemon.StartWorktreeWatchers(ctx, st, wts); err != nil {
		slog.Error("resume worktree watchers at boot", "err", err)
	}
}

// resumeLifecycleWatchers re-spawns lifecycle watchers for every
// registered repo so `git worktree add`/`remove` outside the treeman
// CLI still fire setup / teardown.
func resumeLifecycleWatchers(ctx context.Context, s *store.Store, st *daemon.State) {
	repos, err := s.ListRepoRefs(ctx)
	if err != nil {
		slog.Error("list registered repos at boot: lifecycle watchers are not resumed", "err", err)
		return
	}
	for _, r := range repos {
		if _, err := os.Stat(r.Path); err != nil {
			slog.Warn("resume lifecycle watcher skipped (path missing)",
				"repo", r.Path, "err", err)
			continue
		}
		if err := daemon.EnsureLifecycleWatcher(ctx, st, r.ID, r.Path); err != nil {
			slog.Warn("resume lifecycle watcher failed",
				"repo", r.Path, "err", err)
			continue
		}
	}
}

// hupReloadLoop routes SIGHUP to a full config reload until ctx is
// cancelled. Independent of the shutdown signal set so
// `kill -HUP $(pgrep treemand)` is a deterministic operator knob.
func hupReloadLoop(ctx context.Context, st *daemon.State, cr *daemon.ConfigReloader, hupCh <-chan os.Signal) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-hupCh:
			slog.Info("SIGHUP received — reloading config")
			// ReloadAll re-registers the desktop notifier from the
			// refreshed global config, so SIGHUP picks up
			// `notifications:` edits too.
			_ = cr.ReloadAll(st.BgCtx)
		}
	}
}

func acceptLoop(ctx context.Context, ln net.Listener, st *daemon.State, shutdown chan struct{}) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			slog.Warn("accept", "err", err)
			continue
		}
		if err := daemon.CheckPeerUID(conn); err != nil {
			slog.Warn("rejecting peer", "err", err)
			_ = conn.Close()
			continue
		}
		safe_go.Go(lblConn, "", func() { daemon.ServeConn(ctx, conn, st, shutdown) })
	}
}

// parallelFor runs fn over every element of items concurrently with
// at most `workers` in flight. Bounded so a host with hundreds of
// registered repos doesn't fork-bomb itself during boot.
func parallelFor[T any](items []T, workers int, fn func(T)) {
	if len(items) == 0 {
		return
	}
	if workers < 1 {
		workers = 1
	}
	if workers > len(items) {
		workers = len(items)
	}
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for _, it := range items {
		sem <- struct{}{}
		wg.Add(1)
		v := it
		safe_go.Go(lblBoot, "", func() {
			defer wg.Done()
			defer func() { <-sem }()
			fn(v)
		})
	}
	wg.Wait()
}
