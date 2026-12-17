// Package prepare orchestrates the per-worktree bring-up: ensure
// the source DB exists, optionally load a dump, run the framework's
// migrate command, snapshot the source for cache reuse, fan out
// into N paratest clone DBs.
//
// All filesystem reads (migration files, dump file, lockfiles) and
// the framework-migrate cwd resolve against the WORKTREE root. Each
// linked worktree carries its own branch checkout, so migrations and
// dumps land in the worktree's own copy; treating them as worktree-
// scoped is the only way edits inside a worktree propagate into the
// scoped source DB + clones.
package prepare

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	"golang.org/x/sync/errgroup"
	"lukechampine.com/blake3"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/db/container_ip"
	"github.com/stubbedev/treeman/internal/db/dump_load"
	"github.com/stubbedev/treeman/internal/db/engine_conn"
	dbes "github.com/stubbedev/treeman/internal/db/es"
	dbfile "github.com/stubbedev/treeman/internal/db/file_db"
	dbmongo "github.com/stubbedev/treeman/internal/db/mongo"
	dbmysql "github.com/stubbedev/treeman/internal/db/mysql"
	dbpostgres "github.com/stubbedev/treeman/internal/db/postgres"
	dbredis "github.com/stubbedev/treeman/internal/db/redis"
	dbs3 "github.com/stubbedev/treeman/internal/db/s3"
	"github.com/stubbedev/treeman/internal/engine"
	"github.com/stubbedev/treeman/internal/migrations/framework"
	"github.com/stubbedev/treeman/internal/migrations/runner"
	"github.com/stubbedev/treeman/internal/migrations/test_framework"
	"github.com/stubbedev/treeman/internal/progress"
	"github.com/stubbedev/treeman/internal/run_id"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/snapshot"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/template"
	"github.com/stubbedev/treeman/internal/worktree_lock"
)

// runnerLogPath builds the disk path the runner should tee
// stdout+stderr into for a given prepare step. Lives alongside the
// hook logs under `<worktree>/.treeman-hooks/` so existing tooling and
// log-purge code picks it up automatically. Returns "" when the
// worktree path is empty so the runner skips disk teeing.
func runnerLogPath(worktreePath, engine, label, target string) string {
	if worktreePath == "" {
		return ""
	}
	safeTarget := strings.ReplaceAll(target, "/", "_")
	return filepath.Join(worktreePath, ".treeman-hooks",
		fmt.Sprintf("prepare-%s-%s-%s.log", engine, label, safeTarget))
}

// emitRunnerError records a runner failure (migrate/seed exit !=0)
// as a structured `prepare_error` event so the daemon's log query
// surfaces both stderr AND stdout tails. Earlier versions only logged
// stderr — Laravel/Symfony Console writes failure output to stdout, so
// the stderr-only event payload was empty and the failure reason was
// lost. Mirrors emitPhaseDone's shape: the run_id is auto-injected.
func emitRunnerError(ctx context.Context, st *store.Store, repoID, worktreeID int64,
	engine, sourceDB, label string, out runner.Outcome,
) {
	if st == nil {
		return
	}
	_ = st.WriteEvent(ctx, store.LevelError, store.EvtPrepareError,
		engine+"/"+runner.FormatError("phase="+label, sourceDB, out),
		repoID, worktreeID, label, 0, map[string]string{
			"engine":      engine,
			"source_db":   sourceDB,
			"exit_code":   strconv.Itoa(out.ExitCode),
			"stderr_tail": out.StderrTail,
			"stdout_tail": out.StdoutTail,
			"log_path":    out.LogPath,
		})
}

// stepFailure is the error of one runner.Run, or nil when it ran and
// exited zero.
func stepFailure(phase, target string, out runner.Outcome, err error) error {
	if err != nil {
		return fmt.Errorf("%s %s: %w", phase, target, err)
	}
	if out.ExitCode != 0 {
		return &runner.StepError{Label: phase, Target: target, Outcome: out}
	}
	return nil
}

// emitPhaseDone writes a `prepare_phase` event tagged with the step
// name (dump-load, migrate, seed, snapshot-create) and the wall-clock
// duration measured from `stepStart`. Used by every per-engine
// prepare to give the user step-by-step visibility into where time
// is spent during a cold build. The run_id (set on ctx in the
// dispatch layer) is auto-injected into the payload by store.
func emitPhaseDone(ctx context.Context, st *store.Store, repoID, worktreeID int64,
	engine, sourceDB, phase string, stepStart time.Time,
) {
	progress.Report(ctx)
	if st == nil {
		return
	}
	durMs := time.Since(stepStart).Milliseconds()
	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtPreparePhase,
		fmt.Sprintf("%s/%s phase=%s duration=%dms", engine, sourceDB, phase, durMs),
		repoID, worktreeID, phase, durMs, map[string]string{
			"engine":      engine,
			"source_db":   sourceDB,
			"duration_ms": strconv.FormatInt(durMs, 10),
		})
}

// dumpFile is one resolved dump entry ready for an engine loader.
// Path is the absolute, worktree-resolved file path; SourceDB carries
// the per-entry mongo namespace remap (empty for non-mongo engines).
type dumpFile struct {
	Path     string
	SourceDB string
}

// dumpsReady resolves a DumpList against worktreePath and returns the
// ordered list of dumps that should actually be loaded. Optional
// entries whose files are missing are silently skipped (matching the
// per-entry `optional: true` contract); required entries whose files
// are missing fail the whole list. An empty input list returns an
// empty (nil) slice — callers can branch on len(dumps) > 0.
func dumpsReady(dumps config.DumpList, worktreePath string) ([]dumpFile, error) {
	if len(dumps) == 0 {
		return nil, nil
	}
	out := make([]dumpFile, 0, len(dumps))
	for i, d := range dumps {
		p := filepath.Join(worktreePath, d.Path)
		if _, err := os.Stat(p); err != nil {
			if d.Optional {
				continue
			}
			return nil, fmt.Errorf("dump[%d] %s: %w", i, p, err)
		}
		out = append(out, dumpFile{Path: p, SourceDB: d.SourceDB})
	}
	return out, nil
}

// Cache-miss reason constants surfaced on `snapshot_cache_miss` events.
// `cacheMissNoRow` means LookupSnapshot returned nil (this fingerprint
// has never been built, or its row was GC'd). `cacheMissTemplateGone`
// means SQLite still has the row but the template DB / prefix is
// missing on the engine (someone dropped it out-of-band).
const (
	cacheMissNoRow        = "no_row"
	cacheMissTemplateGone = "template_gone"
)

// emitCloneStrategy records which SnapshotCreate path the engine
// driver actually took (currently physical / logical for mysql; the
// other engines have only one path so they don't emit). Pair with
// the prepare_phase `snapshot-create` event: that one says HOW LONG
// it took, this one says WHICH MECHANISM.
func emitCloneStrategy(ctx context.Context, st *store.Store, repoID, worktreeID int64,
	engine, sourceDB, templateName, strategy string,
) {
	if st == nil || strategy == "" {
		return
	}
	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtSnapshotsStrategy,
		fmt.Sprintf("engine=%s strategy=%s template=%s", engine, strategy, templateName),
		repoID, worktreeID, "snapshot-create", 0, map[string]string{
			"engine":    engine,
			"source_db": sourceDB,
			"template":  templateName,
			"strategy":  strategy,
		})
}

// emitCacheMiss writes a snapshot_cache_miss event explaining why a
// cache-hit lookup failed and what the engine is about to do instead
// (cold-build or incremental). Pair with the existing
// snapshot_cache_hit event: every prepare emits exactly one of the
// two for each declared database, so a user grepping the event stream
// can always tell which branch fired and why.
func emitCacheMiss(ctx context.Context, st *store.Store, repoID, worktreeID int64,
	engine, sourceDB, fingerprint, reason string,
) {
	if st == nil {
		return
	}
	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtSnapshotsCacheMiss,
		fmt.Sprintf("engine=%s source=%s reason=%s fingerprint=%s",
			engine, sourceDB, reason, fingerprint),
		repoID, worktreeID, "", 0, map[string]string{
			"engine":      engine,
			"source_db":   sourceDB,
			"fingerprint": fingerprint,
			"reason":      reason,
		})
}

// emitDumpLoadPhase emits a per-dump dump-load event tagged with the
// dump's path + index/total + the dispatcher `strategy` (docker-exec /
// native-cli / wire). Mirrors emitPhaseDone's shape with extra `path`,
// `index`, `total`, `strategy` fields. Use this in place of
// emitPhaseDone in dump-load loops so the user can attribute time to a
// specific file AND see which fast-path actually ran.
func emitDumpLoadPhase(ctx context.Context, st *store.Store, repoID, worktreeID int64,
	engine, sourceDB, path string, index, total int, stepStart time.Time, strategy string,
) {
	progress.Report(ctx)
	if st == nil {
		return
	}
	durMs := time.Since(stepStart).Milliseconds()
	base := filepath.Base(path)
	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtPreparePhase,
		fmt.Sprintf("%s/%s phase=dump-load dump=%s (%d/%d) strategy=%s duration=%dms",
			engine, sourceDB, base, index+1, total, strategy, durMs),
		repoID, worktreeID, "dump-load", durMs, map[string]string{
			"engine":      engine,
			"source_db":   sourceDB,
			"duration_ms": strconv.FormatInt(durMs, 10),
			"path":        path,
			"index":       strconv.Itoa(index),
			"total":       strconv.Itoa(total),
			"strategy":    strategy,
		})
}

// Outcome — one row per database the orchestrator handled.
type Outcome struct {
	Engine       string
	SourceDB     string
	TemplateName string
	Fingerprint  string
	CacheHit     bool
	Clones       []string
	// Decision is set only for per-branch stores: how the active
	// namespace was filled this run — `seed:empty`, `seed:dump`,
	// `seed:parent`, `seed:parent-snapshot`, `swap:resume`, `swap:parent`,
	// `swap:parent-snapshot`, `seed:parent-main`, `swap:parent-main`,
	// `swap:branch-point`, `adopt`,
	// `adopt:<default-branch>` (main checkout's first durable copy, see
	// adoptBranch), or `noop`.
	// Empty for the template/clone path.
	Decision string
	// Skipped is true when the engine's connection block is absent
	// from the resolved config — declaring `stores: {app: {engine:
	// mysql, ...}}` without `connections.mysql` is now a no-op
	// (logged via `prepare:skip`) instead of a worktree:create:error error.
	// Lets repos like treeman's own checkout declare a sample
	// `.treeman.yaml` for schema-validation purposes without spawning
	// stale errors on every finalize.
	Skipped    bool
	SkipReason string
	// PrivateTemplate is the template datadir a private server boots
	// from when the store is served privately, in which case nothing
	// was built on the shared server. Empty otherwise.
	PrivateTemplate string
	// IncrementalBase is the fingerprint of the ancestor template this
	// run was built from when the incremental path was taken. Empty
	// otherwise. Lets callers (and tests) distinguish a full cold
	// build from an incremental build that ran migrate-only on top of
	// a cached ancestor.
	IncrementalBase string
	// watermarks maps each template-path target this run populated (the
	// source and every test clone) to the engine write watermark read
	// right after the build; Run records them with the fingerprint so the
	// next incremental build can migrate an untouched target in place.
	watermarks map[string]string
}

// emitPrepareSkipped writes the `prepare:skip` info event used by
// the unconfigured-engine short-circuit and returns the matching
// Outcome. Single point so the event payload stays consistent across
// every engine.
func emitPrepareSkipped(ctx context.Context, st *store.Store, repoID, worktreeID int64, eng, sourceDB, reason string) Outcome {
	if st != nil {
		_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtPrepareSkip,
			fmt.Sprintf("engine=%s reason=%s", eng, reason),
			repoID, worktreeID, "", 0, map[string]string{
				"engine":    eng,
				"source_db": sourceDB,
				"reason":    reason,
			})
	}
	return Outcome{Engine: eng, SourceDB: sourceDB, Skipped: true, SkipReason: reason}
}

// cloneRestorer is the engine-specific `SnapshotRestore` signature
// — both the mysql and postgres drivers expose it identically.
// Letting fanOutClones take this as a func avoids tying the helper
// to a concrete driver type.
type cloneRestorer func(ctx context.Context, template, target string) error

// fanOutLimits is the conservative-default outer-concurrency cap per
// engine, used when neither an explicit `stores.<id>.fanout` nor a
// connection-budget probe is available.
//
// MySQL's SnapshotRestore uses up to ~6 inner connections (parallel
// table copy), so the outer fan-out is held to 4 to stay under a
// typical 100-conn ceiling. Postgres SnapshotRestore is a single
// `CREATE DATABASE … TEMPLATE` statement; the bottleneck is disk
// throughput (block-copy of template files), so an outer wider than
// 8 just thrashes seeks without improving wall-clock — cap there.
var fanOutLimits = map[engine.Family]int{
	engine.FamilyMySQL:    4,
	engine.FamilyPostgres: 8,
	// File copies: no connection budget to respect — the cap is disk
	// throughput, and reflink clones are metadata-only where supported.
	engine.FamilyFile: 8,
}

// innerConnsPerRestore models how many backend connections one
// SnapshotRestore holds open in parallel. The auto-tuner divides the
// server's available connection budget by this number to find a safe
// outer fan-out. MySQL's parallel-table-copy worker count is the
// dominant term; Postgres only needs the one CREATE DATABASE
// session. Unknown engines collapse to 1 (no inner parallelism
// assumed).
var innerConnsPerRestore = map[engine.Family]int{
	engine.FamilyMySQL:    mysqlInnerPerRestore,
	engine.FamilyPostgres: 1,
}

// mysqlInnerPerRestore mirrors mysqlCloneFanout in the mysql driver.
// Duplicated here as a constant so the prepare package doesn't drag
// in a driver import for one int.
const mysqlInnerPerRestore = 6

// autoTuneOuter computes a connection-budget-aware outer fanout when
// no operator override is provided. The formula keeps a 10% (or 5-
// connection, whichever is bigger) headroom for the rest of the
// system, then divides the remainder by the engine's per-restore
// connection cost.
//
// Returned value is also bounded by [2, fanOutLimits[engine] * 2] so
// a misconfigured `max_connections=10000` doesn't spawn thousands of
// restorer goroutines. Per-call `len(clones)` clamping happens at
// the use site.
func autoTuneOuter(fam engine.Family, maxConns int) int {
	inner := max(innerConnsPerRestore[fam], 1)
	defaultCap := fanOutLimits[fam]
	if defaultCap < 2 {
		defaultCap = 4
	}
	if maxConns <= 0 {
		return defaultCap
	}
	reserved := max(maxConns/10, 5)
	available := maxConns - reserved
	if available < inner {
		return 2
	}
	outer := max(available/inner, 2)
	// Ceiling is 2× the conservative default — beyond that we hit
	// engine-side serialization (Postgres template I/O, MySQL ROW
	// lock contention) and gain nothing.
	hardCap := defaultCap * 2
	if outer > hardCap {
		outer = hardCap
	}
	return outer
}

// fanOutClones restores `template` into each of `clones` in
// parallel. Each restore is an engine-side operation (CREATE
// DATABASE … TEMPLATE on postgres, the parallel table copy path on
// mysql); the per-engine entry in fanOutLimits caps outer
// concurrency so a 32-core box can't overrun the DB's connection
// ceiling.
//
// `override` (>0) replaces the default limit — sourced from the
// `stores.<id>.fanout` YAML field. Users who've raised
// max_connections (or who run a beefier PG that doesn't contend on
// pg_database) can opt into higher concurrency without recompiling.
//
// Events emitted: `clones:start` (info) at entry, per-clone
// `clones:restore:end` (debug) / `clones:restore:error` (warn) inside
// each restore, and `clones:end` (info / error on failure) at exit
// with the slowest-clone duration so the user can spot stragglers
// without trawling the per-clone debug stream.
//
// Each restore also holds a slot of budget.server for its duration, so
// the restores of every prepare targeting one server stay under that
// server's limit together (#199).
//
// Returns the first error seen. errgroup's ctx cancellation
// propagates so peer restores abort instead of hammering a server
// that already refused the first one.
func fanOutClones(
	ctx context.Context,
	st *store.Store,
	repoID, worktreeID int64,
	restore cloneRestorer,
	template string,
	clones []string,
	engine string,
	override uint32,
	budget fanoutBudget,
) error {
	return fanOutWave(ctx, st, repoID, worktreeID,
		cloneWave{copy: restore, from: template, template: template, targets: clones}, engine, override, budget)
}

// cloneWave is one parallel fan-out: copy reproduces from into every
// target. In a merged wave from is the populated source and the
// template is built as one of the targets, alongside the clones;
// otherwise from is the template itself.
type cloneWave struct {
	copy     cloneRestorer
	from     string
	template string
	targets  []string
}

func (w cloneWave) merged() bool { return w.from != w.template }

// fromKey names from in event payloads.
func (w cloneWave) fromKey() string {
	if w.merged() {
		return "source"
	}
	return "template"
}

// verb names copy in the error a failed target returns.
func (w cloneWave) verb() string {
	if w.merged() {
		return "snapshot create"
	}
	return "restore"
}

// startEvent is the clones:start message and payload of w.
func (w cloneWave) startEvent(engine string, limit int, autoTuned bool, maxConns int) (string, map[string]any) {
	fields := map[string]any{
		"engine":     engine,
		"template":   w.template,
		"limit":      limit,
		"auto_tuned": autoTuned,
		"max_conns":  maxConns,
	}
	if !w.merged() {
		fields["clones"] = len(w.targets)
		return fmt.Sprintf("engine=%s template=%s clones=%d limit=%d", engine, w.template, len(w.targets), limit), fields
	}
	fields["source"] = w.from
	fields["targets"] = len(w.targets)
	fields["merged"] = true
	return fmt.Sprintf("engine=%s source=%s targets=%d (template+%d clones) limit=%d",
		engine, w.from, len(w.targets), len(w.targets)-1, limit), fields
}

// errorMessage is the clones:restore:error message of a failed target.
func (w cloneWave) errorMessage(engine, target string, err error) string {
	if w.merged() {
		return fmt.Sprintf("engine=%s source=%s db=%s err=%v", engine, w.from, target, err)
	}
	return fmt.Sprintf("engine=%s db=%s err=%v", engine, target, err)
}

// endEvent is the clones:end message and payload of w.
func (w cloneWave) endEvent(engine string, ok, fail uint32, slowestMs int64, slowestDB string) (string, map[string]any) {
	msg := fmt.Sprintf("engine=%s ok=%d fail=%d slowest=%dms", engine, ok, fail, slowestMs)
	fields := map[string]any{
		"engine":     engine,
		"template":   w.template,
		"ok":         ok,
		"fail":       fail,
		"slowest_ms": slowestMs,
		"slowest_db": slowestDB,
	}
	if w.merged() {
		msg += " (merged)"
		fields["source"] = w.from
		fields["merged"] = true
	}
	return msg, fields
}

// fanOutWave runs w with the events, limits and budget documented on
// fanOutClones.
func fanOutWave(
	ctx context.Context,
	st *store.Store,
	repoID, worktreeID int64,
	w cloneWave,
	engine string,
	override uint32,
	budget fanoutBudget,
) error {
	if len(w.targets) == 0 {
		return nil
	}
	limit, autoTuned := fanOutLimit(override, budget.maxConns, len(w.targets), engine)

	startedMs := time.Now().UnixMilli()
	if st != nil {
		msg, fields := w.startEvent(engine, limit, autoTuned, budget.maxConns)
		_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtClonesStart, msg, repoID, worktreeID, "", 0, fields)
	}

	var (
		okCount   atomic.Uint32
		failCount atomic.Uint32
		slowestMs atomic.Int64
		slowestMu sync.Mutex
		slowestDB string
	)

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(limit)
	for _, c := range w.targets {
		g.Go(func() error {
			cloneStart := time.Now()
			err := budget.runRestore(gctx, override, engine, func() error {
				return retryTransient(gctx, func() error { return w.copy(gctx, w.from, c) })
			})
			dur := time.Since(cloneStart).Milliseconds()
			if err != nil {
				if isCancellation(err) {
					// A peer clone/engine failed and cancelled the shared
					// errgroup ctx; this clone was aborted, not failed.
					// Keep the collateral out of the failure count + warn
					// log — errgroup already carries the real cause.
					return err
				}
				failCount.Add(1)
				if st != nil {
					_ = st.WriteEvent(gctx, store.LevelWarn, store.EvtClonesRestoreError, w.errorMessage(engine, c, err),
						repoID, worktreeID, "", dur, map[string]any{
							"engine":    engine,
							w.fromKey(): w.from,
							"db":        c,
							"error":     err.Error(),
						})
				}
				return fmt.Errorf("%s %s → %s: %w", w.verb(), w.from, c, err)
			}
			okCount.Add(1)
			if st != nil {
				_ = st.WriteEvent(gctx, store.LevelDebug, store.EvtClonesRestoreEnd,
					fmt.Sprintf("engine=%s db=%s", engine, c),
					repoID, worktreeID, "", dur, map[string]any{
						"engine":    engine,
						w.fromKey(): w.from,
						"db":        c,
					})
			}
			if cur := slowestMs.Load(); dur > cur {
				slowestMu.Lock()
				if dur > slowestMs.Load() {
					slowestMs.Store(dur)
					slowestDB = c
				}
				slowestMu.Unlock()
			}
			return nil
		})
	}
	gErr := g.Wait()

	totalMs := time.Now().UnixMilli() - startedMs
	if st != nil {
		level := store.LevelInfo
		if failCount.Load() > 0 {
			level = store.LevelError
		}
		slowestMu.Lock()
		slowDB := slowestDB
		slowestMu.Unlock()
		msg, fields := w.endEvent(engine, okCount.Load(), failCount.Load(), slowestMs.Load(), slowDB)
		_ = st.WriteEvent(ctx, level, store.EvtClonesEnd, msg, repoID, worktreeID, "", totalMs, fields)
	}
	return gErr
}

// fanOutLimit picks the concurrency cap for a fan-out restore. Explicit
// override wins; otherwise auto-tune from the pool's max connections;
// otherwise a per-engine default (falling back to GOMAXPROCS). The
// result is clamped to [2, numClones]. autoTuned reports whether the
// max-connections heuristic was used (surfaced in the clones:start
// event payload).
func fanOutLimit(override uint32, maxConns, numClones int, eng string) (limit int, autoTuned bool) {
	fam, _ := engine.Canonical(eng)
	switch {
	case override > 0:
		limit = int(override)
	case maxConns > 0:
		limit = autoTuneOuter(fam, maxConns)
		autoTuned = true
	default:
		limit = fanOutLimits[fam]
		if limit == 0 {
			limit = runtime.GOMAXPROCS(0)
		}
	}
	if limit < 2 {
		limit = 2
	}
	if limit > numClones {
		limit = numClones
	}
	return limit, autoTuned
}

// cacheHitRestoreAndFanout repopulates the user-facing source namespace
// AND every test clone from `template` in a SINGLE parallel fan-out.
//
// Folding the source restore into the fan-out set is the win: the bare
// store-name DB (read by non-parallel test runs, dev shells, tinker —
// anything that connects without the per-worker `_test_N` suffix) is
// rebuilt CONCURRENTLY with the clones instead of serially in front of
// them. That removes one full template-copy of latency from every cache
// hit — and post-v5 (content-only fingerprint) a cache hit is the common
// path for every fresh worktree of a known repo/branch.
//
// A failed restore only condemns the cached template when the template
// itself is gone: then the helper emits snapshot_cache_fallback, drops
// the stale row and reports templateGone so the engine rebuilds. While
// the template still exists the failure lies with a target or the
// server (Too many connections, say) and is returned as is: rebuilding
// a fingerprint whose template is alive re-creates that template under
// every sibling worktree restoring from it, failing their restores
// with Unknown database (#170).
func cacheHitRestoreAndFanout(
	ctx context.Context,
	st *store.Store,
	repoID, worktreeID int64,
	exists func(context.Context, string) (bool, error),
	restore cloneRestorer,
	d config.StoreConfig,
	template, source string,
	clones []string,
	budget fanoutBudget,
	fingerprint string,
) (templateGone bool, err error) {
	fanoutErr := fanOutClones(ctx, st, repoID, worktreeID, restore, template, templateTargets(source, clones),
		d.Engine, d.Fanout, budget)
	if fanoutErr == nil {
		return false, nil
	}
	if isCancellation(fanoutErr) {
		return false, fanoutErr
	}
	alive, existsErr := exists(ctx, template)
	if existsErr != nil {
		return false, fmt.Errorf("restore from %s: %w (probe template: %w)", template, fanoutErr, existsErr)
	}
	if alive {
		return false, fmt.Errorf("restore from cached template %s: %w", template, fanoutErr)
	}
	if st != nil {
		_ = st.WriteEvent(ctx, store.LevelWarn, store.EvtSnapshotsCacheFallback,
			fmt.Sprintf("template gone mid-restore, rebuilding: %v", fanoutErr),
			repoID, worktreeID, "", 0, map[string]string{
				"engine":      d.Engine,
				"template":    template,
				"fingerprint": fingerprint,
				"error":       fanoutErr.Error(),
			})
		if err := st.DeleteSnapshot(ctx, fingerprint); err != nil {
			return false, fmt.Errorf("forget %s snapshot %s whose template is gone: %w", d.Engine, template, err)
		}
	}
	return true, nil
}

// Run drives prepare for every store declared by cfg.Stores.
//
// `worktreePath` is the linked-worktree checkout root — migration
// files, dump file, lockfiles, and the framework migrate command all
// resolve there. The slug used in template rendering also derives
// from this worktree.
//
// Engines run in parallel — each engine prepare touches a different
// driver pool (mysql, postgres, mongo, redis, ES) so they don't
// contend for the same connections. The slowest engine sets the
// wall-clock; previously a slow mysql cold-build serialized in
// front of a 200ms redis flush.
func Run(
	ctx context.Context,
	cfg *config.Config,
	worktreePath string,
	sl slug.Slug,
	st *store.Store,
	repoID, worktreeID int64,
	inheritedEnv map[string]string,
) ([]Outcome, error) {
	return RunFiltered(ctx, cfg, worktreePath, sl, st, repoID, worktreeID, inheritedEnv, RunOptions{})
}

// RunOptions tunes RunFiltered. Zero value runs every database with
// normal cache-hit semantics — equivalent to the pre-refactor `Run`.
type RunOptions struct {
	// OnlyStore restricts the run to the store with this id. Used by
	// the watcher path so an edit under one store's inputs only
	// re-prepares that store. Empty runs every store.
	OnlyStore string
	// Fresh restores every templated database and its test clones from
	// the cached template even when this worktree already holds them at
	// the current fingerprint, discarding whatever state they picked up
	// since (e.g. rows a previous CI build's tests left behind).
	Fresh bool
	// CloneSlots, when set, caps the clone restores of this run together
	// with every other run sharing it, per engine server. The daemon
	// passes its own; nil leaves only the per-database fan-out limit.
	CloneSlots *CloneSlots
	// Progress, when set, receives every clone restore's way through the
	// clone slots, so the caller can tell a run that waits for or makes
	// clone progress from a wedged one.
	Progress ProgressFunc
	// OnBackgroundWork, when set, takes over the drain of the background
	// work a database's prepare leaves running after it returns (the
	// mysql restore-stage drops), so the run does not wait for it; the
	// receiver must run the drain. nil drains before the prepare returns.
	OnBackgroundWork func(drain dbmysql.DrainFunc)
}

func (o RunOptions) closeMySQL(drv *dbmysql.Driver, sourceDB string) {
	drain, err := drv.CloseDetached()
	if err != nil {
		slog.Warn("mysql: close the prepare connection", "database", sourceDB, "err", err)
	}
	o.handOffBackgroundWork(drain)
}

func (o RunOptions) handOffBackgroundWork(drain dbmysql.DrainFunc) {
	if o.OnBackgroundWork == nil {
		ctx, cancel := context.WithTimeout(context.Background(), dbmysql.DropDrainTimeout)
		defer cancel()
		drain(ctx)
		return
	}
	o.OnBackgroundWork(drain)
}

func (o RunOptions) Includes(storeID string) bool {
	return o.OnlyStore == "" || o.OnlyStore == storeID
}

// RunFiltered prepares the configured databases, optionally
// restricted to one DB and/or forced to rebuild past the cache.
// Used by the daemon's watcher dispatch path so an edit under one
// store's inputs re-prepares only that store.
func RunFiltered(
	ctx context.Context,
	cfg *config.Config,
	worktreePath string,
	sl slug.Slug,
	st *store.Store,
	repoID, worktreeID int64,
	inheritedEnv map[string]string,
	opts RunOptions,
) ([]Outcome, error) {
	ctx, unlock, err := lockPrepare(ctx, st, worktreePath, repoID, worktreeID)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return runLocked(ctx, cfg, worktreePath, sl, st, repoID, worktreeID, inheritedEnv, opts, nil)
}

// ResetAndReseed resets every per-branch store engineFilter
// selects (see ResetBranchScoped) and prepares the worktree again so
// each is re-seeded from the live parent branch, as one unit under the
// worktree's prepare lock: no other prepare, in this process or
// another, can capture or restore those databases between the drop and
// the re-seed (#28, #241). It returns the outcomes of only the
// databases it reset.
func ResetAndReseed(
	ctx context.Context,
	cfg *config.Config,
	worktreePath string,
	sl slug.Slug,
	st *store.Store,
	repoID, worktreeID int64,
	inheritedEnv map[string]string,
	engineFilter string,
	opts RunOptions,
) ([]Outcome, error) {
	ctx, unlock, err := lockPrepare(ctx, st, worktreePath, repoID, worktreeID)
	if err != nil {
		return nil, err
	}
	defer unlock()
	filterLabel := engineFilterLabel(engineFilter)
	if err := resetBranchScoped(ctx, cfg, sl, repoID, worktreeID, st, filterLabel); err != nil {
		return nil, err
	}
	reset := func(storeID string) bool {
		return branchScopedTarget(cfg.Stores[storeID], filterLabel)
	}
	return runLocked(ctx, cfg, worktreePath, sl, st, repoID, worktreeID, inheritedEnv, opts, reset)
}

// lockPrepare takes the worktree's cross-process prepare lock, waiting
// for any other prepare of it — including ones in other processes
// (`finalize --local`, the MCP server) that the daemon's in-process
// withWorktreePrepare cannot see (#123). Two builds of the same source
// database drop and reload it under each other and leave it
// half-migrated. The returned context carries a run id.
func lockPrepare(
	ctx context.Context,
	st *store.Store,
	worktreePath string,
	repoID, worktreeID int64,
) (context.Context, func(), error) {
	if run_id.From(ctx) == "" {
		ctx = run_id.With(ctx, run_id.New())
	}
	unlock, err := worktree_lock.Acquire(ctx, worktree_lock.Prepare, worktreePath, func() {
		if st != nil {
			_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtPrepareWait,
				"another prepare of this worktree is running; waiting for it to finish",
				repoID, worktreeID, "", 0, nil)
		}
	})
	if err != nil {
		return ctx, nil, fmt.Errorf("wait for concurrent prepare of %s: %w", worktreePath, err)
	}
	return ctx, unlock, nil
}

// runLocked is RunFiltered's body; the caller holds the prepare lock.
// When report is non-nil only the outcomes of the databases it selects
// are returned; every database's error is still reported.
func runLocked(
	ctx context.Context,
	cfg *config.Config,
	worktreePath string,
	sl slug.Slug,
	st *store.Store,
	repoID, worktreeID int64,
	inheritedEnv map[string]string,
	opts RunOptions,
	report func(storeID string) bool,
) ([]Outcome, error) {
	if err := checkRunPreconditions(ctx, st, worktreeID, opts); err != nil {
		return nil, err
	}
	if err := markSetUp(ctx, st, worktreeID); err != nil {
		return nil, err
	}
	// Share engine version / max_connections probes across the parallel
	// per-database goroutines below — N databases on one engine pay one
	// round-trip instead of N.
	ctx = withProbeCache(ctx)
	tplCtx, err := stepContext(ctx, cfg, sl, worktreePath, st, worktreeID)
	if err != nil {
		return nil, err
	}

	ids := cfg.StoreIDs()
	results := make([]Outcome, len(ids))
	hasResult := make([]bool, len(ids))
	errs := make([]*DBError, len(ids))
	// A plain Group, not errgroup.WithContext: databases are independent,
	// so one failing must not cancel its siblings mid-step (#119 — a dev
	// DB's failed migrate killed the testing DB's rollback halfway and
	// left it unmigrated). Every database runs to completion and the
	// failures are collected into one RunError.
	var g errgroup.Group
	for i, id := range ids {
		if !opts.Includes(id) {
			continue
		}
		d := cfg.Stores[id]
		g.Go(func() error {
			o, err := prepareOneEngine(ctx, cfg, d, id, tplCtx, worktreePath, st, repoID, worktreeID, inheritedEnv, opts)
			if err == nil && !o.CacheHit && o.Fingerprint != "" && o.SourceDB != "" && o.PrivateTemplate == "" {
				err = recordTemplateBuilt(ctx, st, worktreeID, o.SourceDB, d.Engine, d.Connection,
					store.TemplateBuilt{Fingerprint: o.Fingerprint, Watermarks: o.watermarks})
			}
			if err == nil {
				results[i] = o
				hasResult[i] = true
			} else {
				errs[i] = &DBError{Store: id, Engine: d.Engine, Err: err}
			}
			return nil
		})
	}
	_ = g.Wait()
	// Outcomes that did land are returned alongside any error so callers
	// can log a partial-success picture before surfacing it.
	var outcomes []Outcome
	for i, ok := range hasResult {
		if ok && (report == nil || report(ids[i])) {
			outcomes = append(outcomes, results[i])
		}
	}
	var failed []*DBError
	for _, e := range errs {
		if e != nil {
			failed = append(failed, e)
		}
	}
	if len(failed) > 0 {
		return outcomes, &RunError{Failed: failed}
	}
	return outcomes, nil
}

// checkRunPreconditions refuses a run of a worktree whose setup failed
// and, for a fresh run, forgets which fingerprints its databases were
// built at so every one is restored again.
func checkRunPreconditions(ctx context.Context, st *store.Store, worktreeID int64, opts RunOptions) error {
	if err := requireSetup(ctx, st, worktreeID); err != nil {
		return err
	}
	if !opts.Fresh || st == nil {
		return nil
	}
	if err := st.ClearTemplateBuiltForWorktree(ctx, worktreeID); err != nil {
		return fmt.Errorf("clear built-at fingerprints of worktree %d for a fresh prepare: %w", worktreeID, err)
	}
	return nil
}

// WithStores renders every store of this context, keyed by id, and
// the server holding each one at a host and port, for
// `{store.<id>.name}`, `{store.<id>.host}` and `{store.<id>.port}` in
// step env and files: set values. cfg is already Config.ForMain when the context
// is the main worktree's, so a sibling resolves to the name it
// actually has there. File engines resolve to the path `{name}` would
// give that store's own steps. A linked worktree's `server: private`
// store resolves to the name its template was built under and the
// loopback address of the worktree's port slot treemand listens on.
func WithStores(
	ctx context.Context,
	cfg *config.Config,
	tplCtx template.Context,
	worktreePath string,
	st *store.Store,
	worktreeID int64,
) (template.Context, error) {
	linked, err := privateStoresLinked(ctx, cfg, st, worktreeID)
	if err != nil {
		return tplCtx, err
	}
	refs := make(map[string]template.StoreRef, len(cfg.Stores))
	for id, d := range cfg.Stores {
		var ref template.StoreRef
		if servedPrivately(linked, d) {
			ref, err = privateStoreRef(d, tplCtx)
		} else {
			ref, err = renderStore(ctx, cfg, d, tplCtx, worktreePath)
		}
		if err != nil {
			return tplCtx, fmt.Errorf("stores.%s: %w", id, err)
		}
		refs[id] = ref
	}
	return tplCtx.WithStores(refs), nil
}

// stepContext is the context the steps of worktreeID's stores render
// their env in: its slug, its ports and every store at the address its
// configured connection serves it, since a step builds the store itself
// rather than reaching a private server that serves it.
func stepContext(
	ctx context.Context,
	cfg *config.Config,
	sl slug.Slug,
	worktreePath string,
	st *store.Store,
	worktreeID int64,
) (template.Context, error) {
	portMap, err := worktreePorts(ctx, cfg, st, worktreeID)
	if err != nil {
		return template.Context{}, err
	}
	return WithStores(ctx, cfg, template.FromSlug(sl, cfg.RedisDBRange()).WithPorts(portMap), worktreePath, nil, 0)
}

// PrivateServerHost is the address treemand listens on for a
// worktree's private servers.
const PrivateServerHost = "127.0.0.1"

// privateStoreRef is d's store on its private server, at the fixed
// address of the worktree's port slot.
func privateStoreRef(d config.StoreConfig, tplCtx template.Context) (template.StoreRef, error) {
	name, err := privateSourceName(d, tplCtx)
	if err != nil {
		return template.StoreRef{}, err
	}
	port, ok := tplCtx.Ports[d.Port]
	if !ok {
		return template.StoreRef{}, fmt.Errorf("the private server's port slot %q is not allocated for this worktree", d.Port)
	}
	return template.StoreRef{Name: name, Server: &template.Server{Host: PrivateServerHost, Port: port}}, nil
}

// PatchContext is the context the patches of worktreeID render in: its
// slug, its ports (the main worktree's declared main ports, or a linked
// worktree's allocated ports) and every store, with each private store
// at the loopback address of the worktree's port slot.
func PatchContext(
	ctx context.Context,
	cfg *config.Config,
	sl slug.Slug,
	worktreePath string,
	st *store.Store,
	worktreeID int64,
) (template.Context, error) {
	portMap, err := worktreePorts(ctx, cfg, st, worktreeID)
	if err != nil {
		return template.Context{}, err
	}
	return WithStores(ctx, cfg, template.FromSlug(sl, cfg.RedisDBRange()).WithPorts(portMap), worktreePath, st, worktreeID)
}

// worktreePorts is the slot→port map worktreeID renders `{port.<slot>}`
// from: the main worktree's declared main ports, or a linked worktree's
// allocated ports.
func worktreePorts(ctx context.Context, cfg *config.Config, st *store.Store, worktreeID int64) (map[string]uint16, error) {
	if st == nil {
		return nil, nil
	}
	row, err := st.ActiveWorktreeByID(ctx, worktreeID)
	if err != nil {
		return nil, fmt.Errorf("read worktree %d to resolve its ports: %w", worktreeID, err)
	}
	if row.IsMain {
		return cfg.MainPorts(), nil
	}
	portMap, err := st.LoadWorktreePorts(ctx, worktreeID)
	if err != nil {
		return nil, fmt.Errorf("read the ports of worktree %d: %w", worktreeID, err)
	}
	return portMap, nil
}

func renderStore(
	ctx context.Context,
	cfg *config.Config,
	d config.StoreConfig,
	tplCtx template.Context,
	worktreePath string,
) (template.StoreRef, error) {
	fam, _ := engine.Canonical(d.Engine)
	name, err := template.Render(d.Name, tplCtx)
	if err != nil {
		return template.StoreRef{}, fmt.Errorf("name: %w", err)
	}
	switch fam {
	case engine.FamilyFile:
		name, err = dbfile.SourcePathFor(cfg, d.Connection, worktreePath, name)
		return template.StoreRef{Name: name}, err
	case engine.FamilyMySQL:
		conn, err := cfg.Connections.ResolveMysql(d.Connection)
		if err != nil || conn == nil {
			return template.StoreRef{Name: name}, err
		}
		return servedStore(ctx, name, conn.Server(), conn.ContainerRef)
	case engine.FamilyPostgres:
		conn, err := cfg.Connections.ResolvePostgres(d.Connection)
		if err != nil || conn == nil {
			return template.StoreRef{Name: name}, err
		}
		return servedStore(ctx, name, conn.Server(), conn.ContainerRef)
	default:
		return template.StoreRef{Name: name}, nil
	}
}

func servedStore(ctx context.Context, name string, configured template.Server, ref config.ContainerRef) (template.StoreRef, error) {
	srv, err := dialedServer(ctx, configured, ref)
	if err != nil {
		return template.StoreRef{}, err
	}
	return template.StoreRef{Name: name, Server: &srv}, nil
}

// dialedServer is the address treeman itself dials for a connection:
// the configured host and port, or for a container connection the
// container's published port, else its network IP.
func dialedServer(ctx context.Context, srv template.Server, ref config.ContainerRef) (template.Server, error) {
	addr, err := container_ip.ResolveAddr(ctx, container_ip.FromRef(ref, srv.Port))
	if err != nil {
		return srv, fmt.Errorf("resolve the address of the container behind %s:%d: %w", srv.Host, srv.Port, err)
	}
	if addr == nil {
		return srv, nil
	}
	srv.Host = addr.Host
	if addr.Port != 0 {
		srv.Port = addr.Port
	}
	return srv, nil
}

// DBError is one store's failure inside the error RunFiltered
// returns.
type DBError struct {
	Store  string
	Engine string
	Err    error
}

func (e *DBError) Error() string {
	return fmt.Sprintf("stores.%s (%s): %v", e.Store, e.Engine, e.Err)
}
func (e *DBError) Unwrap() error { return e.Err }

// RunError is the error RunFiltered returns: every store that failed,
// in StoreIDs order. Each one still matches errors.Is / errors.As
// through Unwrap.
type RunError struct {
	Failed []*DBError
}

func (e *RunError) Error() string {
	msgs := make([]string, len(e.Failed))
	for i, f := range e.Failed {
		msgs[i] = f.Error()
	}
	return strings.Join(msgs, "\n")
}

func (e *RunError) Unwrap() []error {
	out := make([]error, len(e.Failed))
	for i, f := range e.Failed {
		out[i] = f
	}
	return out
}

// RecoverStores lists the ids of the stores a failed prepare left
// needing recovery, from an error returned (possibly wrapped) by Run /
// RunFiltered. A store whose step command did not resolve is left out:
// nothing ran against it, so dropping it would only discard healthy
// data over a configuration error. nil means err carries no per-store
// attribution, so the caller cannot tell which stores are healthy.
func RecoverStores(err error) []string {
	var re *RunError
	if !errors.As(err, &re) {
		return nil
	}
	ids := make([]string, 0, len(re.Failed))
	for _, f := range re.Failed {
		if runner.IsCommandNotFound(f.Err) {
			continue
		}
		ids = append(ids, f.Store)
	}
	return ids
}

// prepareOneEngine dispatches one database to its engine prepare
// function. An unrecognised engine is surfaced as an event + a zero
// outcome, not a run failure.
func prepareOneEngine(
	ctx context.Context,
	cfg *config.Config,
	d config.StoreConfig,
	storeID string,
	tplCtx template.Context,
	worktreePath string,
	st *store.Store,
	repoID, worktreeID int64,
	inheritedEnv map[string]string,
	opts RunOptions,
) (Outcome, error) {
	fam, ok := engine.Canonical(d.Engine)
	if !ok {
		_ = st.WriteEvent(ctx, store.LevelWarn, store.EvtPrepareUnsupported,
			fmt.Sprintf("engine=%s not recognised", d.Engine),
			repoID, worktreeID, "", 0, nil)
		return Outcome{}, nil
	}
	progress.Report(ctx)
	out, err := prepareFamily(ctx, fam, cfg, d, storeID, tplCtx, worktreePath, st, repoID, worktreeID, inheritedEnv, opts)
	progress.Report(ctx)
	maybeSpawnPrewarm(cfg, st, repoID, worktreeID, d, out, err)
	return out, err
}

// prepareFamily routes one database entry to its engine family's
// prepare path.
func prepareFamily(
	ctx context.Context,
	fam engine.Family,
	cfg *config.Config,
	d config.StoreConfig,
	storeID string,
	tplCtx template.Context,
	worktreePath string,
	st *store.Store,
	repoID, worktreeID int64,
	inheritedEnv map[string]string,
	opts RunOptions,
) (Outcome, error) {
	switch fam {
	case engine.FamilyMySQL:
		return prepareMySQL(ctx, cfg, d, storeID, tplCtx, worktreePath, st, repoID, worktreeID, inheritedEnv, opts)
	case engine.FamilyPostgres:
		return preparePostgres(ctx, cfg, d, storeID, tplCtx, worktreePath, st, repoID, worktreeID, inheritedEnv, opts)
	case engine.FamilyMongo:
		return prepareMongo(ctx, cfg, d, storeID, tplCtx, worktreePath, st, repoID, worktreeID, inheritedEnv, opts)
	case engine.FamilyRedis:
		return prepareRedis(ctx, cfg, d, storeID, tplCtx, worktreePath, st, repoID, worktreeID, inheritedEnv, opts)
	case engine.FamilyES:
		return prepareES(ctx, cfg, d, storeID, tplCtx, worktreePath, st, repoID, worktreeID, inheritedEnv, opts)
	case engine.FamilyS3:
		return prepareS3(ctx, cfg, d, storeID, tplCtx, worktreePath, st, repoID, worktreeID, inheritedEnv)
	case engine.FamilyFile:
		return prepareFileEngine(ctx, cfg, d, tplCtx, worktreePath, st, repoID, worktreeID, inheritedEnv, opts)
	}
	return Outcome{}, nil
}

//nolint:funlen // mirrors the linear cache-hit / incremental / cold-build / fanout flow used by every engine; extracting helpers just spreads the same conditions across functions
func prepareMySQL(
	ctx context.Context,
	cfg *config.Config,
	d config.StoreConfig,
	storeID string,
	tplCtx template.Context,
	worktreePath string,
	st *store.Store,
	repoID, worktreeID int64,
	inheritedEnv map[string]string,
	opts RunOptions,
) (Outcome, error) {
	started := time.Now()
	sourceDB, err := template.Render(d.Name, tplCtx)
	if err != nil {
		return Outcome{}, fmt.Errorf("render name: %w", err)
	}
	mysqlConn, err := cfg.Connections.ResolveMysql(d.Connection)
	if err != nil {
		return Outcome{}, err
	}
	if mysqlConn == nil {
		return emitPrepareSkipped(ctx, st, repoID, worktreeID, d.Engine, sourceDB,
			"connections.mysql not configured"), nil
	}

	drv, err := dbmysql.Connect(ctx, *mysqlConn)
	if err != nil {
		return Outcome{}, err
	}
	drv.SetPhysicalCloneMinBytes(d.PhysicalCloneMinBytes)
	drv.RecordStagesIn(st.RestoreStageLedger(engine.FamilyMySQL))
	defer opts.closeMySQL(drv, sourceDB)
	targetHost, targetPort := drv.Endpoint()
	tplCtx = tplCtx.WithServer(template.Server{Host: targetHost, Port: targetPort})

	// Probe keys ride the connection selector: two entries on one
	// family can target different servers (#44), so the shared probe
	// cache must not hand server A's version/max_conns to server B.
	version, _ := cachedProbe(ctx, "mysql-version:"+d.Connection, func() (string, error) { return drv.EngineVersion(ctx) })
	maxConns, _ := cachedProbe(ctx, "mysql-maxconns:"+d.Connection, func() (int, error) { return drv.MaxConnections(ctx) })
	budget := opts.serverBudget(maxConns, mysqlServerKey(drv))
	drv.GateBackgroundDrops(budget.dropGate(d.Fanout, d.Engine))

	// per-branch stores bypass the fingerprint template cache
	// entirely — their content is per-branch live data swapped through
	// the active namespace, not a migrations-only template shared
	// across worktrees.
	if d.Per == config.PerBranch {
		return runBranchScopedAt(ctx, version, branchScopedArgs{
			cfg: cfg, d: d, storeID: storeID, tplCtx: tplCtx, worktreePath: worktreePath,
			st: st, repoID: repoID, worktreeID: worktreeID, inheritedEnv: inheritedEnv,
			eng: &branchEngine{drv: mysqlNS{drv}, scope: scopeName, engine: "mysql", connection: d.Connection},
			loadDump: func(ctx context.Context, active string, dump dumpFile) error {
				_, e := dump_load.LoadMySQL(ctx, drv.DB, mysqlConn, active, dump.Path)
				return e
			},
		})
	}

	key, inputs, err := computeKeyAndVectors(ctx, st, d, worktreePath, version)
	if err != nil {
		return Outcome{}, err
	}
	templateName := key.TemplateName()

	// Pin the fingerprint for the lifetime of this prepare so the
	// automated GC sweeps (EvictExcess, SweepBy*) can't drop the
	// template we're about to use / about to create. Without the pin,
	// a sibling worktree's cold-build that finishes between our
	// LookupSnapshot and our SnapshotRestore/fanout can evict the
	// row + DROP DATABASE the template, leaving us with `Unknown
	// database '_tm_…'` mid-restore.
	unpinTemplate := snapshot.Pin(key.Fingerprint())
	defer unpinTemplate()

	private, err := privatelyServed(ctx, st, worktreeID, d)
	if err != nil {
		return Outcome{}, err
	}
	if private {
		return buildPrivateTemplate(ctx, ephemeralArgs{
			d: d, storeID: storeID, tplCtx: tplCtx, worktreePath: worktreePath, st: st,
			repoID: repoID, worktreeID: worktreeID, inheritedEnv: inheritedEnv, shared: drv, conn: *mysqlConn,
			sourceDB: sourceDB, version: version, key: key, inputs: inputs,
		})
	}

	// Cache lookup: if SQLite knows a snapshot row for this
	// fingerprint AND the template DB still exists in MySQL, skip
	// the cold build and just clone the template into paratest DBs.
	// Inputs feed the fingerprint, so any user-meaningful change
	// invalidates the cache naturally — no force-rebuild knob.
	// With a spare pool configured (#53), restores first claim a
	// pre-warmed spare via a physical clone of the spare — no logical
	// dump load — before falling back to the staged restore.
	restore := restoreFor(d.Engine, engine_conn.NewMySQLConn(drv), drv.SnapshotRestoreStaged,
		st, repoID, worktreeID, d)
	out, done, flight, err := cacheHitGeneric(
		ctx,
		drv.DatabaseExists,
		restore,
		drv.WriteWatermark,
		d,
		tplCtx,
		worktreePath,
		st,
		repoID,
		worktreeID,
		sourceDB,
		key,
		budget,
		started,
	)
	defer flight.finish()
	if done || err != nil {
		return out, err
	}

	// Per-input vectors used for ancestor lookup AND persisted into
	// the new snapshot row so future preps can build incrementally
	// off this one.

	ops := incrementalOps{
		exists:                drv.DatabaseExists,
		snapshotRestore:       drv.SnapshotRestore,
		snapshotRestoreFanout: drv.SnapshotRestoreStaged,
		snapshotCreate:        drv.SnapshotCreate,
		cloneStrategy:         func() string { return string(drv.LastCloneStrategy()) },
		mergeFanout:           drv.PreferLogicalFor,
		appliedBatches:        drv.AppliedBatches,
		watermark:             drv.WriteWatermark,
	}
	dumpKey := dumpOnlySnapshotKey(d.Engine, d.Connection, version, key.DumpHashHex)

	// Incremental path: try to find a content-PREFIX ancestor template
	// (same engine/version/dump/commands; every input vector a prefix
	// of this run's) and clone + migrate from there instead of a full
	// cold build. The migration framework's own ledger skips the
	// already-applied files so only the new ones run.
	out, done, err = tryIncrementalBuild(ctx, cfg, d, tplCtx, worktreePath, st,
		repoID, worktreeID, sourceDB, templateName, version, budget, key, inputs,
		inheritedEnv, started, ops)
	if done || err != nil {
		return out, err
	}

	// Rollback path (opt-in): an EXISTING migration's content changed
	// mid-sequence, so no prefix ancestor matched. If a `rollback:`
	// command is configured, clone the diverging ancestor, unwind the
	// changed tail, and re-migrate forward. Candidates whose tail the
	// branch cannot unwind (a template built from a source ahead of the
	// branch, or a removed migration file) are rejected upstream in
	// FindRollbackAncestor and fall through to cold. Hard-falls-back to
	// cold on any error.
	out, done, err = tryRollbackIncrementalBuild(ctx, cfg, d, tplCtx, worktreePath, st,
		repoID, worktreeID, sourceDB, templateName, version, budget, key, inputs,
		inheritedEnv, started, ops)
	if done || err != nil {
		return out, err
	}

	// Dump-only fast path: clone the post-dump intermediate template and
	// run the full forward migrate+seed — same result as a cold build
	// but skips reloading the dump. No dump-only template yet → falls
	// through to the cold build below (which seeds it).
	out, done, err = tryDumpOnlyBuild(ctx, cfg, d, tplCtx, worktreePath, st,
		repoID, worktreeID, sourceDB, templateName, version, budget, key, dumpKey,
		inputs, inheritedEnv, started, ops)
	if done || err != nil {
		return out, err
	}

	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtPrepareStart,
		fmt.Sprintf("engine=mysql source=%s template=%s", sourceDB, templateName),
		repoID, worktreeID, "", 0, map[string]string{
			"engine":      "mysql",
			"source_db":   sourceDB,
			"template":    templateName,
			"fingerprint": key.Fingerprint(),
		})

	// Cold build: drop+recreate source, load dump, run migrate,
	// snapshot for cache, fan out paratest clones.
	//
	// DropDatabase, NOT DropMatching: sourceDB under the main-wt
	// overlay (e.g. `kontainer_testing`) is a prefix of every linked
	// worktree's `<sourceDB>_<slug>` source + per-test clones, so a
	// prefix drop would wipe sibling worktrees. Stale per-test
	// clones from a prior cold-build get overwritten by exact name
	// in SnapshotRestore during fanout below.
	if err := mysqlColdBuildSteps(
		ctx,
		drv,
		mysqlConn,
		d,
		tplCtx,
		worktreePath,
		st,
		repoID,
		worktreeID,
		sourceDB,
		version,
		dumpKey,
		inheritedEnv,
	); err != nil {
		return Outcome{}, err
	}

	ledger, err := builtLedger(ctx, st, repoID, worktreeID, d, sourceDB, inputs, ops.appliedBatches)
	if err != nil {
		return Outcome{}, err
	}
	clones, watermarks, err := snapshotRecordFanout(ctx, cfg, d, tplCtx, worktreePath, st, repoID, worktreeID,
		sourceDB, templateName, version, budget, key, inputs, ledger, ops)
	if err != nil {
		return Outcome{}, err
	}

	ms := time.Since(started).Milliseconds()
	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtPrepareEnd,
		fmt.Sprintf("cold_build clones=%d duration=%dms", len(clones), ms),
		repoID, worktreeID, "", 0, map[string]string{
			"engine":      d.Engine,
			"source_db":   sourceDB,
			"template":    templateName,
			"clones":      strconv.Itoa(len(clones)),
			"fingerprint": key.Fingerprint(),
			"cache_hit":   "false",
			"duration_ms": strconv.FormatInt(ms, 10),
		})

	return Outcome{
		Engine:       d.Engine,
		SourceDB:     sourceDB,
		TemplateName: templateName,
		Fingerprint:  key.Fingerprint(),
		CacheHit:     false,
		Clones:       clones,
		watermarks:   watermarks,
	}, nil
}

// cacheHitGeneric is the engine-agnostic fingerprint-cache fast path
// shared by every engine. Returns (out, true, flight, nil) when the
// cached template was reused and the caller should return `out`;
// (Outcome{}, false, flight, nil) when the cache missed or the template
// vanished mid-flight (caller must cold-build; flight releases the
// cross-worktree build slot when the engine function returns — callers
// `defer flight.finish()` unconditionally, which is safe on the zero
// value by construction); (Outcome{}, false, flight, err) on a hard
// error.
//
// `exists` is the driver's namespace-presence probe (DatabaseExists for
// name-scoped engines, PrefixExists/IndexExists for prefix-scoped ones)
// and `restore` is its template→target clone. `budget` bounds the
// clone fan-out (a zero maxConns for engines with no connection cap).
// Behaviour is identical across engines — only these two closures, the connection
// cap, and the engine label vary, so the five per-engine copies collapse
// into this one.
func cacheHitGeneric(
	ctx context.Context,
	exists func(context.Context, string) (bool, error),
	restore func(context.Context, string, string) error,
	watermark watermarker,
	d config.StoreConfig,
	tplCtx template.Context,
	worktreePath string,
	st *store.Store,
	repoID, worktreeID int64,
	sourceDB string,
	key snapshot.Key,
	budget fanoutBudget,
	started time.Time,
) (Outcome, bool, buildFlight, error) {
	rec, err := lookupCachedSnapshot(ctx, st, d.Engine, key.Fingerprint(), func() {
		emitCacheMiss(ctx, st, repoID, worktreeID, d.Engine, sourceDB, key.Fingerprint(), cacheMissNoRow)
	})
	if err != nil {
		return Outcome{}, false, buildFlight{}, err
	}
	if rec == nil {
		return Outcome{}, false, beginBuild(d.Engine, key.Fingerprint()), nil
	}
	alive, err := liveSnapshot(ctx, st, exists, d.Engine, rec)
	if err != nil {
		return Outcome{}, false, buildFlight{}, err
	}
	if !alive {
		emitCacheMiss(ctx, st, repoID, worktreeID, d.Engine, sourceDB, key.Fingerprint(), cacheMissTemplateGone)
		return Outcome{}, false, beginBuild(d.Engine, key.Fingerprint()), nil
	}
	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtSnapshotsCacheHit,
		"template="+rec.TemplateName,
		repoID, worktreeID, "", 0, map[string]string{
			"engine":      d.Engine,
			"source_db":   sourceDB,
			"template":    rec.TemplateName,
			"fingerprint": key.Fingerprint(),
		})
	clones, err := ownCloneNames(ctx, st, d, sourceDB, tplCtx, worktreePath)
	if err != nil {
		return Outcome{}, false, buildFlight{}, err
	}
	// Per-worktree built-at gate: when this worktree's namespaces were
	// already populated from THIS fingerprint and they all still exist,
	// the restore + fan-out is the no-op "cache hit" promises. (Without
	// it, every finalize re-restored the source + every clone from the
	// template even though the inputs hadn't changed: ~90s of I/O on a
	// 16-clone repo per HEAD move.)
	restored, err := templateBuiltTargets(
		ctx,
		st,
		exists,
		worktreeID,
		sourceDB,
		d.Engine,
		d.Connection,
		clones,
		key.Fingerprint(),
	)
	if err != nil {
		return Outcome{}, false, buildFlight{}, err
	}
	if restored {
		ms := time.Since(started).Milliseconds()
		_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtPrepareEnd,
			fmt.Sprintf("cache_hit clones=%d restored=0 duration=%dms", len(clones), ms),
			repoID, worktreeID, "", 0, map[string]string{
				"engine":      d.Engine,
				"source_db":   sourceDB,
				"template":    rec.TemplateName,
				"clones":      strconv.Itoa(len(clones)),
				"fingerprint": key.Fingerprint(),
				"cache_hit":   "true",
				"restored":    "0",
				"duration_ms": strconv.FormatInt(ms, 10),
			})
		return Outcome{
			Engine:       d.Engine,
			SourceDB:     sourceDB,
			TemplateName: rec.TemplateName,
			Fingerprint:  key.Fingerprint(),
			CacheHit:     true,
			Clones:       clones,
		}, true, buildFlight{}, nil
	}
	// Cache-hit skips the cold-build path that populates the source DB
	// via dump+migrate. Restore source from the template so non-parallel
	// runs (a single test command, dev shells — anything that reads the
	// user-facing store name without a per-worker suffix) see a
	// populated DB. The source is folded into the clone fan-out so it's
	// repopulated in parallel with the clones rather than serially first.
	//
	// If the template disappears mid-flight (race with EvictExcess
	// between the existence probe and the restore/fanout), rebuild it
	// under a build flight so sibling worktrees wait for the rebuild
	// instead of racing their own.
	if _, _, err := forgetTemplateBuilt(ctx, st, worktreeID, sourceDB, d.Engine, d.Connection); err != nil {
		return Outcome{}, false, buildFlight{}, err
	}
	templateGone, err := cacheHitRestoreAndFanout(ctx, st, repoID, worktreeID, exists, restore,
		d, rec.TemplateName, sourceDB, clones, budget, key.Fingerprint())
	if err != nil {
		return Outcome{}, false, buildFlight{}, err
	}
	if templateGone {
		return Outcome{}, false, beginBuild(d.Engine, key.Fingerprint()), nil
	}
	if err := recordTemplateBuilt(ctx, st, worktreeID, sourceDB, d.Engine, d.Connection, store.TemplateBuilt{
		Fingerprint: key.Fingerprint(),
		Watermarks:  targetWatermarks(ctx, watermark, templateTargets(sourceDB, clones)),
	}); err != nil {
		return Outcome{}, false, buildFlight{}, err
	}
	ms := time.Since(started).Milliseconds()
	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtPrepareEnd,
		fmt.Sprintf("cache_hit clones=%d duration=%dms", len(clones), ms),
		repoID, worktreeID, "", 0, map[string]string{
			"engine":      d.Engine,
			"source_db":   sourceDB,
			"template":    rec.TemplateName,
			"clones":      strconv.Itoa(len(clones)),
			"fingerprint": key.Fingerprint(),
			"cache_hit":   "true",
			"duration_ms": strconv.FormatInt(ms, 10),
		})
	return Outcome{
		Engine:       d.Engine,
		SourceDB:     sourceDB,
		TemplateName: rec.TemplateName,
		Fingerprint:  key.Fingerprint(),
		CacheHit:     true,
		Clones:       clones,
	}, true, buildFlight{}, nil
}

// templateBuiltTargets reports whether this worktree's source + clone
// namespaces were already built at `fingerprint` and all of them still
// exist on the engine (cheap per-target existence probes). Returns
// true when the restore can be skipped entirely.
func templateBuiltTargets(
	ctx context.Context,
	st *store.Store,
	exists func(context.Context, string) (bool, error),
	worktreeID int64,
	sourceDB, engine, connection string,
	clones []string,
	fingerprint string,
) (bool, error) {
	built, ok, err := st.GetTemplateBuilt(ctx, worktreeID, sourceDB, engine, connection)
	if err != nil {
		return false, fmt.Errorf("read the built-at fingerprint of %s %s: %w", engine, sourceDB, err)
	}
	if !ok || built.Fingerprint != fingerprint {
		return false, nil
	}
	for _, t := range templateTargets(sourceDB, clones) {
		present, err := exists(ctx, t)
		if err != nil {
			return false, fmt.Errorf("probe %s %s: %w", engine, t, err)
		}
		if !present {
			return false, nil
		}
	}
	return true, nil
}

func lookupCachedSnapshot(ctx context.Context, st *store.Store, engine, fingerprint string, onMiss func()) (*store.SnapshotRecord, error) {
	rec, err := st.LookupAndTouchSnapshot(ctx, fingerprint)
	if err != nil {
		return nil, fmt.Errorf("look up the %s snapshot %s: %w", engine, fingerprint, err)
	}
	if rec != nil {
		return rec, nil
	}
	onMiss()
	if !waitForBuild(engine, fingerprint) {
		return nil, nil
	}
	rec, err = st.LookupAndTouchSnapshot(ctx, fingerprint)
	if err != nil {
		return nil, fmt.Errorf("look up the %s snapshot %s: %w", engine, fingerprint, err)
	}
	return rec, nil
}

func runBranchScopedAt(ctx context.Context, engineVersion string, a branchScopedArgs) (Outcome, error) {
	key, err := computeSnapshotKey(ctx, a.st, a.d, a.worktreePath, engineVersion)
	if err != nil {
		return Outcome{}, err
	}
	a.migrateFP = key.Fingerprint()
	return runBranchScoped(ctx, a)
}

func liveSnapshot(
	ctx context.Context,
	st *store.Store,
	exists func(context.Context, string) (bool, error),
	engine string,
	rec *store.SnapshotRecord,
) (bool, error) {
	alive, err := exists(ctx, rec.TemplateName)
	if err != nil {
		return false, fmt.Errorf("probe %s template %s: %w", engine, rec.TemplateName, err)
	}
	if alive {
		return true, nil
	}
	if err := st.DeleteSnapshot(ctx, rec.Fingerprint); err != nil {
		return false, fmt.Errorf("forget %s snapshot %s whose template is gone: %w", engine, rec.TemplateName, err)
	}
	return false, nil
}

func recordTemplateBuilt(
	ctx context.Context,
	st *store.Store,
	worktreeID int64,
	sourceDB, engine, connection string,
	built store.TemplateBuilt,
) error {
	if err := st.SetTemplateBuilt(ctx, worktreeID, sourceDB, engine, connection, built); err != nil {
		return fmt.Errorf("record that %s %s was built at %s: %w", engine, sourceDB, built.Fingerprint, err)
	}
	return nil
}

// forgetTemplateBuilt deletes what sourceDB's targets were recorded as
// built with, before a build writes to any of them: a build that fails
// part way must not leave a record vouching for targets it half-wrote.
// It returns the deleted record, ok=false when there was none.
func forgetTemplateBuilt(
	ctx context.Context,
	st *store.Store,
	worktreeID int64,
	sourceDB, engine, connection string,
) (store.TemplateBuilt, bool, error) {
	built, ok, err := st.TakeTemplateBuilt(ctx, worktreeID, sourceDB, engine, connection)
	if err != nil {
		return store.TemplateBuilt{}, false, fmt.Errorf("forget what %s %s was built at: %w", engine, sourceDB, err)
	}
	return built, ok, nil
}

// templateTargets lists the namespaces a template build populates: the
// source first, then every test clone that is not the source itself.
func templateTargets(source string, clones []string) []string {
	targets := make([]string, 0, len(clones)+1)
	targets = append(targets, source)
	for _, c := range clones {
		if c != source {
			targets = append(targets, c)
		}
	}
	return targets
}

// targetWatermarks reads the write watermark of every target once the
// build has finished writing to them; nil when the engine has none. A
// target whose probe fails or reads "" is left out, which only means
// the next incremental build re-copies it instead of migrating it in
// place.
func targetWatermarks(ctx context.Context, watermark watermarker, targets []string) map[string]string {
	if watermark == nil {
		return nil
	}
	out := make(map[string]string, len(targets))
	for _, t := range targets {
		if w, err := watermark(ctx, t); err == nil && w != "" {
			out[t] = w
		}
	}
	return out
}

// runPhase runs one cold-build runner phase (migrate or seed) against
// `target` (the source DB name or key/index prefix), with the full
// instrumentation every engine now shares: a per-phase log file, a
// `prepare_runner_error` event + formatted error on a non-zero exit, and
// a `prepare_phase` done event with the step duration. `phase` is
// "migrate" or "seed". A nil-spec phase is the caller's concern (guard on
// d.Migrate / d.Seed). The engine label is d.Engine throughout so logs,
// events, and the log path all agree on the configured engine name.
//
// NOTE: the incremental-build path (tryIncrementalBuild) keeps its own
// migrate invocation — its error wording and event flow are deliberately
// distinct ("incremental migrate") and must not be folded in here.
func runPhase(
	ctx context.Context,
	st *store.Store,
	repoID, worktreeID int64,
	d config.StoreConfig,
	tplCtx template.Context,
	worktreePath, target, phase string,
	spec runner.Spec,
	inheritedEnv map[string]string,
) error {
	progress.Report(ctx)
	stepStart := time.Now()
	spec = spec.WithLogPath(runnerLogPath(worktreePath, d.Engine, phase, target))
	out, err := runner.Run(ctx, spec, worktreePath, target, tplCtx, inheritedEnv)
	if err != nil {
		return fmt.Errorf("%s %s: %w", phase, target, err)
	}
	if out.ExitCode != 0 {
		emitRunnerError(ctx, st, repoID, worktreeID, d.Engine, target, phase, out)
		return &runner.StepError{Label: phase + " source", Target: target, Outcome: out}
	}
	emitPhaseDone(ctx, st, repoID, worktreeID, d.Engine, target, phase, stepStart)
	return nil
}

// mysqlColdBuildSteps runs the MySQL cold-build populate phase: drop +
// recreate the source DB, optionally load a dump, then run migrate and
// seed.
func mysqlColdBuildSteps(
	ctx context.Context,
	drv *dbmysql.Driver,
	mc *config.MysqlConn,
	d config.StoreConfig,
	tplCtx template.Context,
	worktreePath string,
	st *store.Store,
	repoID, worktreeID int64,
	sourceDB, version string,
	dumpKey snapshot.Key,
	inheritedEnv map[string]string,
) error {
	// mysqlColdBuild: cold-build pre-drop site (see coldbuild_invariant_test).
	if err := drv.DropDatabase(ctx, sourceDB); err != nil {
		return err
	}
	emitColdBuildDrop(ctx, st, repoID, worktreeID, "mysql", sourceDB)
	if err := drv.EnsureDB(ctx, sourceDB); err != nil {
		return err
	}
	dumps, err := dumpsReady(d.Dump, worktreePath)
	if err != nil {
		return err
	}
	for i, dr := range dumps {
		stepStart := time.Now()
		strategy, err := dump_load.LoadMySQL(ctx, drv.DB, mc, sourceDB, dr.Path)
		if err != nil {
			return fmt.Errorf("load dump %s: %w", dr.Path, err)
		}
		emitDumpLoadPhase(ctx, st, repoID, worktreeID, d.Engine, sourceDB, dr.Path, i, len(dumps), stepStart, string(strategy))
	}
	if err := seedDumpOnlyTemplate(ctx, st, d, repoID, worktreeID, sourceDB, version, dumpKey, len(dumps),
		drv.DatabaseExists,
		func(ctx context.Context, src, tmpl string) error { return drv.SnapshotCreate(ctx, src, tmpl) }); err != nil {
		return err
	}
	if d.Migrate != nil {
		if err := runPhase(
			ctx,
			st,
			repoID,
			worktreeID,
			d,
			tplCtx,
			worktreePath,
			sourceDB,
			"migrate",
			runner.FromMigrate(*d.Migrate),
			inheritedEnv,
		); err != nil {
			return err
		}
	}
	if d.Seed != nil {
		if err := runPhase(
			ctx,
			st,
			repoID,
			worktreeID,
			d,
			tplCtx,
			worktreePath,
			sourceDB,
			"seed",
			runner.FromSeed(*d.Seed),
			inheritedEnv,
		); err != nil {
			return err
		}
	}
	return nil
}

// recordSnapshot writes the SQLite snapshot row for a freshly-built
// template. Identical across every engine and across both the cold-build
// and incremental paths — only the engine label, version, source/template
// names, input vectors and applied ledger vary.
func recordSnapshot(
	ctx context.Context,
	st *store.Store,
	key snapshot.Key,
	d config.StoreConfig,
	version, source, template string,
	inputs map[string]store.InputVector,
	ledger *store.AppliedLedger,
	repoID int64,
) error {
	err := st.RecordSnapshot(ctx, store.SnapshotRecord{
		Fingerprint:    key.Fingerprint(),
		Engine:         d.Engine,
		Connection:     d.Connection,
		EngineVersion:  version,
		SourceDB:       source,
		TemplateName:   template,
		MigrationsHash: key.MigrationsHashHex,
		DumpHash:       key.DumpHashHex,
		LockfileHashes: key.LockfileHashes,
		Inputs:         inputs,
		Ledger:         ledger,
		RepoID:         repoID,
	})
	if err != nil {
		return fmt.Errorf("record %s snapshot %s of %s: %w", d.Engine, template, source, err)
	}
	return nil
}

func writeAheadTemplate(ctx context.Context, st *store.Store, d config.StoreConfig, template string) (end func(), err error) {
	fam, ok := engine.Canonical(d.Engine)
	if !ok {
		return nil, fmt.Errorf("write ahead the %s template %s: unknown engine", d.Engine, template)
	}
	return st.BeginPendingCreate(ctx, store.PendingCreate{
		Kind: store.PendingTemplate, Engine: fam, Connection: d.Connection, Name: template,
	})
}

// spawnEvict fires LRU snapshot eviction for a repo in the background,
// as store-owned work: it outlives the prepare request's own context,
// and the store's Close waits for it. A hard 5-minute deadline means a
// stalled DROP (e.g. engine lock contention) can never hold it forever.
// Errors are logged inside EvictExcess.
func spawnEvict(cfg *config.Config, st *store.Store, repoID int64) {
	if st == nil {
		return
	}
	st.Go("snapshot:evict", "", func() {
		evictCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		snapshot.EvictExcess(evictCtx, cfg, st, repoID)
	})
}

// buildFlights dedupes concurrent cold builds of the same (engine,
// fingerprint) template across worktrees — two worktrees preparing a
// missing fingerprint both used to run the full dump+migrate+snapshot
// pipeline in parallel; now the second waits for the first's snapshot
// row and takes the restore path instead. Same shape as prewarm's
// in-flight map.
var buildFlights = struct {
	sync.Mutex
	m map[string]chan struct{}
}{m: map[string]chan struct{}{}}

func buildFlightKey(engine, fingerprint string) string {
	return engine + "/" + fingerprint
}

// waitForBuild blocks while another prepare is cold-building this
// (engine, fingerprint), returning true. False when nothing is in
// flight (no wait happened).
func waitForBuild(engine, fingerprint string) bool {
	buildFlights.Lock()
	ch, ok := buildFlights.m[buildFlightKey(engine, fingerprint)]
	buildFlights.Unlock()
	if !ok {
		return false
	}
	<-ch
	return true
}

// buildFlight releases a cold build's in-flight slot. The zero value
// is a completed no-op flight, so a cacheHitGeneric result can always
// be `defer flight.finish()`-ed — the nil-func variant of this
// contract compiled fine and crashed every e2e suite in v2.5.91; a
// struct with a nil-safe method cannot regress that way.
type buildFlight struct {
	release func()
}

func (f buildFlight) finish() {
	if f.release != nil {
		f.release()
	}
}

// beginBuild marks a cold build in flight and returns the flight whose
// finish() the caller must defer — it unblocks waiters and clears the
// slot when the engine function returns (success or failure). finish
// is idempotent (once-guarded), so a defensive extra call is harmless.
func beginBuild(engine, fingerprint string) buildFlight {
	key := buildFlightKey(engine, fingerprint)
	ch := make(chan struct{})
	buildFlights.Lock()
	buildFlights.m[key] = ch
	buildFlights.Unlock()
	var once sync.Once
	return buildFlight{release: func() {
		once.Do(func() {
			buildFlights.Lock()
			delete(buildFlights.m, key)
			buildFlights.Unlock()
			close(ch)
		})
	}}
}

// incrementalOps bundles the engine-specific primitives the generic
// `tryIncrementalBuild` orchestrator needs. Each engine driver exposes
// these under different concrete types (DatabaseExists vs PrefixExists
// vs ListMatching), so wrapping them in `func` values lets one helper
// drive every engine.
type incrementalOps struct {
	// exists reports whether a namespace (DB name for name-scoped
	// engines, key/index prefix for prefix-scoped engines) is present
	// on the engine. Used to detect a ghost ancestor whose SQLite row
	// outlived its template DB.
	exists func(ctx context.Context, name string) (bool, error)
	// snapshotRestore copies a template namespace into a target. Same
	// signature as cloneRestorer; engines already expose this for the
	// cache-hit and fan-out paths so no new driver method is needed.
	// Used for the single ancestor→source restore — keep it on the
	// direct one-copy path.
	snapshotRestore cloneRestorer
	// snapshotRestoreFanout, when non-nil, restores the freshly-built
	// template into the test clones; falls back to snapshotRestore when
	// nil. Lets mysql use its export-once staged restore for the
	// many-clone fan-out without paying the extra staging copy on the
	// single ancestor→source restore above.
	snapshotRestoreFanout cloneRestorer
	// snapshotCreate copies a populated source into a NEW template
	// (mysql DDL+INSERT, postgres CREATE DATABASE TEMPLATE, mongo $out,
	// redis COPY, ES _clone). Wraps the per-driver SnapshotCreate.
	snapshotCreate func(ctx context.Context, source, template string) error
	// cloneStrategy, when non-nil, reports the mechanism the latest
	// snapshotCreate took, recorded on the template's snapshot-create
	// boundary; nil for engines with a single mechanism.
	cloneStrategy func() string
	// mergeFanout, when non-nil and true for the source, builds the
	// template and the test clones from the source together in one
	// snapshotCreate wave instead of building the template first and
	// restoring the clones from it.
	mergeFanout func(ctx context.Context, source string) (bool, error)
	// appliedBatches reads a framework's batch ledger table from a
	// database; nil for engines that hold no such table.
	appliedBatches batchReader
	// watermark reads a namespace's write watermark (see
	// nsDriver.Watermark); nil for engines without a sound
	// per-namespace write counter, whose targets are always re-copied.
	watermark watermarker
}

// watermarker returns a sound, monotonic write-counter token for a
// namespace: an unchanged token proves nothing wrote to it in between.
// "" means the engine has no sound signal for it.
type watermarker func(ctx context.Context, ns string) (string, error)

// batchReader reads framework batch table t from database db: the batch
// of every migration it records, keyed by name; found is false when db
// has no such table.
type batchReader func(ctx context.Context, db string, t framework.BatchTable) (batches map[string]int, found bool, err error)

// builtLedger returns the applied ledger of the template about to be
// snapshotted from source after a full build. Without a dump treeman
// applied every input in one migrate run. A dump brings migrations
// treeman did not apply, in whatever batches the dump recorded: they
// are read from the framework's batch table when the restored database
// has one; a framework without batches unwinds by name, which one run
// already describes. A batch table the inputs do not account for
// leaves the ledger unknown, so the template is never a rollback
// ancestor.
func builtLedger(
	ctx context.Context,
	st *store.Store,
	repoID, worktreeID int64,
	d config.StoreConfig,
	source string,
	inputs map[string]store.InputVector,
	read batchReader,
) (*store.AppliedLedger, error) {
	if len(d.Dump) == 0 || read == nil {
		return store.NewAppliedLedger(inputs), nil
	}
	for _, t := range framework.BatchTables() {
		batches, found, err := read(ctx, source, t)
		if err != nil {
			return nil, fmt.Errorf("read the applied migrations of %s: %w", source, err)
		}
		if !found {
			continue
		}
		ledger, lerr := store.LedgerFromBatches(inputs, config.LockfileGlobs(d.Inputs), batches, t.MigrationName)
		if lerr != nil {
			_ = st.WriteEvent(ctx, store.LevelWarn, store.EvtSnapshotsLedgerUnknown,
				fmt.Sprintf("%s/%s: %v; the template is never a rollback ancestor", d.Engine, source, lerr),
				repoID, worktreeID, "", 0, map[string]string{
					"engine": d.Engine, "source_db": source, "table": t.Table, "error": lerr.Error(),
				})
		}
		return ledger, nil
	}
	return store.NewAppliedLedger(inputs), nil
}

// tryIncrementalBuild looks for a content-prefix ancestor template and,
// when found, clones it into the source namespace and runs only `migrate`
// on top — letting the framework's own migrations ledger skip the
// already-applied files. Dump-load and seed are skipped (the ancestor
// template already includes them). On success it records a NEW snapshot
// row for this run's full fingerprint and fans out the clones, then
// returns (out, true, nil) so the caller short-circuits the cold-build
// path. (Outcome{}, false, nil) means "no incremental possible, do the
// full cold build."
//
// A target (the source or a test clone) that this worktree's previous
// build left at exactly the ancestor's fingerprint, and that provably
// has not been written to since (see unprovenTargets), is migrated
// forward in place instead of being re-copied: the source skips the
// ancestor restore, and such a clone runs migrate against itself in
// parallel with its peers. Only the template is still copied from the
// migrated source, plus every clone that could not be proven or whose
// in-place migrate failed. A `prepare:incremental:target` event says
// which way each target went and why.
//
// It is the first build step after a cache miss, so it forgets the
// worktree's built-at record before anything writes to a target, even
// when it then finds no ancestor and a later path builds instead.
//
// Generic across all five engines: takes engine-specific primitives
// (exists / snapshotRestore / snapshotCreate / watermark) in an
// `incrementalOps` struct so the orchestration is written once.
//
// Contract mirrors the cache-hit fallbacks: a failed ancestor restore
// is converted into a fall-through so the cold-build path can still
// recover. The `prepare_incremental_start` /
// `prepare_incremental_fallback` events surface why the path was taken
// or abandoned.
//
//nolint:gocyclo // one self-contained orchestrator with explicit fall-through events — splitting just spreads the same branches across helpers without simplifying review
func tryIncrementalBuild(
	ctx context.Context,
	cfg *config.Config,
	d config.StoreConfig,
	tplCtx template.Context,
	worktreePath string,
	st *store.Store,
	repoID, worktreeID int64,
	source, templateName, version string,
	budget fanoutBudget,
	key snapshot.Key,
	inputs map[string]store.InputVector,
	inheritedEnv map[string]string,
	started time.Time,
	ops incrementalOps,
) (Outcome, bool, error) {
	prior, hasPrior, err := forgetTemplateBuilt(ctx, st, worktreeID, source, d.Engine, d.Connection)
	if err != nil {
		return Outcome{}, false, err
	}
	commandsHash := key.LockfileHashes[store.CommandsHashKey]
	anc, err := st.FindAncestorSnapshot(ctx, repoID, d.Engine, version, key.DumpHashHex, commandsHash, inputs)
	if err != nil {
		return Outcome{}, false, fmt.Errorf("find an ancestor %s snapshot: %w", d.Engine, err)
	}
	if anc == nil {
		return Outcome{}, false, nil
	}
	// Pin the ancestor so a concurrent GC can't evict it while we're
	// in the middle of cloning + migrating from it.
	unpinAnc := snapshot.Pin(anc.Fingerprint)
	defer unpinAnc()

	if live, err := liveSnapshot(ctx, st, ops.exists, d.Engine, anc); !live || err != nil {
		return Outcome{}, false, err
	}

	clones, err := ownCloneNames(ctx, st, d, source, tplCtx, worktreePath)
	if err != nil {
		return Outcome{}, false, err
	}
	targets := templateTargets(source, clones)
	unproven := unprovenTargets(ctx, ops, prior, hasPrior, anc.Fingerprint, targets)

	delta := vectorDelta(anc.Inputs, inputs)
	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtPrepareIncrementalStart,
		fmt.Sprintf("engine=%s ancestor=%s files_added=%d", d.Engine, anc.TemplateName, delta),
		repoID, worktreeID, "", 0, map[string]string{
			"engine":               d.Engine,
			"source_db":            source,
			"template":             templateName,
			"fingerprint":          key.Fingerprint(),
			"ancestor_template":    anc.TemplateName,
			"ancestor_fingerprint": anc.Fingerprint,
			"files_added":          strconv.Itoa(delta),
		})
	for _, t := range targets {
		emitIncrementalTarget(ctx, st, repoID, worktreeID, d.Engine, t, store.LevelInfo, unproven[t])
	}

	if _, dirty := unproven[source]; dirty {
		if !restoreAncestorSource(ctx, st, repoID, worktreeID, d.Engine, anc, source, ops) {
			return Outcome{}, false, nil
		}
	}
	if err := migrateIncrementalSource(ctx, st, repoID, worktreeID, d, tplCtx, worktreePath, source,
		inheritedEnv); err != nil {
		return Outcome{}, false, err
	}

	inPlace := clonesWhere(clones, func(c string) bool { _, dirty := unproven[c]; return !dirty })
	failed, err := migrateInPlace(ctx, st, repoID, worktreeID, d, tplCtx, worktreePath, source,
		inheritedEnv, budget, inPlace)
	if err != nil {
		return Outcome{}, false, fmt.Errorf("incremental build: %w", err)
	}
	rebuild := clonesWhere(clones, func(c string) bool { _, dirty := unproven[c]; return dirty || failed[c] })
	if err := buildTemplateAndClones(ctx, cfg, d, st, repoID, worktreeID, source, templateName, version,
		budget, key, inputs, anc.Ledger.Advance(inputs), ops, rebuild); err != nil {
		return Outcome{}, false, fmt.Errorf("incremental build: %w", err)
	}
	watermarks := targetWatermarks(ctx, ops.watermark, targets)

	ms := time.Since(started).Milliseconds()
	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtPrepareEnd,
		fmt.Sprintf("incremental clones=%d in_place=%d duration=%dms ancestor=%s files_added=%d",
			len(clones), len(inPlace)-len(failed), ms, anc.TemplateName, delta),
		repoID, worktreeID, "", 0, map[string]string{
			"engine":               d.Engine,
			"source_db":            source,
			"template":             templateName,
			"clones":               strconv.Itoa(len(clones)),
			"clones_in_place":      strconv.Itoa(len(inPlace) - len(failed)),
			"fingerprint":          key.Fingerprint(),
			"cache_hit":            "false",
			"incremental":          "true",
			"ancestor_fingerprint": anc.Fingerprint,
			"files_added":          strconv.Itoa(delta),
			"duration_ms":          strconv.FormatInt(ms, 10),
		})

	return Outcome{
		Engine:          d.Engine,
		SourceDB:        source,
		TemplateName:    templateName,
		Fingerprint:     key.Fingerprint(),
		CacheHit:        false,
		Clones:          clones,
		IncrementalBase: anc.Fingerprint,
		watermarks:      watermarks,
	}, true, nil
}

// restoreAncestorSource restores the ancestor template into source.
// SnapshotRestore drops the target first, so any stale source contents
// are cleared. A failed restore is reported as an incremental fallback
// and returns false, so the caller falls through to a cold build.
func restoreAncestorSource(
	ctx context.Context,
	st *store.Store,
	repoID, worktreeID int64,
	engine string,
	anc *store.SnapshotRecord,
	source string,
	ops incrementalOps,
) bool {
	restoreStart := time.Now()
	if err := ops.snapshotRestore(ctx, anc.TemplateName, source); err != nil {
		_ = st.WriteEvent(ctx, store.LevelWarn, store.EvtPrepareIncrementalFallback,
			fmt.Sprintf("ancestor restore failed: %v", err),
			repoID, worktreeID, "", 0, map[string]string{
				"engine":               engine,
				"ancestor_template":    anc.TemplateName,
				"ancestor_fingerprint": anc.Fingerprint,
				"error":                err.Error(),
			})
		return false
	}
	emitPhaseDone(ctx, st, repoID, worktreeID, engine, source, "incremental-restore", restoreStart)
	return true
}

// migrateIncrementalSource runs the migrate step against source, which
// holds the ancestor's state; a no-op when d has no migrate step.
func migrateIncrementalSource(
	ctx context.Context,
	st *store.Store,
	repoID, worktreeID int64,
	d config.StoreConfig,
	tplCtx template.Context,
	worktreePath, source string,
	inheritedEnv map[string]string,
) error {
	if d.Migrate == nil {
		return nil
	}
	progress.Report(ctx)
	migrateStart := time.Now()
	spec := runner.FromMigrate(*d.Migrate).WithLogPath(runnerLogPath(worktreePath, d.Engine, "migrate", source))
	out, err := runner.Run(ctx, spec, worktreePath, source, tplCtx, inheritedEnv)
	if err != nil {
		return fmt.Errorf("incremental migrate %s: %w", source, err)
	}
	if out.ExitCode != 0 {
		emitRunnerError(ctx, st, repoID, worktreeID, d.Engine, source, "migrate", out)
		return &runner.StepError{Label: "incremental migrate", Target: source, Outcome: out}
	}
	emitPhaseDone(ctx, st, repoID, worktreeID, d.Engine, source, "migrate", migrateStart)
	return nil
}

// clonesWhere returns the clones keep accepts, in order.
func clonesWhere(clones []string, keep func(string) bool) []string {
	out := make([]string, 0, len(clones))
	for _, c := range clones {
		if keep(c) {
			out = append(out, c)
		}
	}
	return out
}

// unprovenTargets returns, for every target that cannot be migrated
// forward in place from the ancestor at fingerprint, why not; a target
// absent from the result can. A target can when this worktree's previous
// build (prior) left it at fingerprint, it still exists, and its write
// watermark still reads what was recorded right after that build. Every
// target is probed before the build writes to any of them, so a
// server-wide watermark is not moved by this build's own writes.
func unprovenTargets(
	ctx context.Context,
	ops incrementalOps,
	prior store.TemplateBuilt,
	hasPrior bool,
	fingerprint string,
	targets []string,
) map[string]string {
	every := func(reason string) map[string]string {
		out := make(map[string]string, len(targets))
		for _, t := range targets {
			out[t] = reason
		}
		return out
	}
	switch {
	case ops.watermark == nil:
		return every("the engine has no write watermark")
	case !hasPrior:
		return every("no record of the build that last populated it")
	case prior.Fingerprint != fingerprint:
		return every("last built at " + prior.Fingerprint + ", not at the ancestor")
	}
	out := make(map[string]string, len(targets))
	for _, t := range targets {
		if reason := targetUnproven(ctx, ops, t, prior.Watermarks[t]); reason != "" {
			out[t] = reason
		}
	}
	return out
}

// targetUnproven says why target cannot be shown untouched since its
// watermark read recorded, "" when it can.
func targetUnproven(ctx context.Context, ops incrementalOps, target, recorded string) string {
	if recorded == "" {
		return "no write watermark was recorded at its build"
	}
	present, err := ops.exists(ctx, target)
	if err != nil {
		return fmt.Sprintf("probe whether it exists: %v", err)
	}
	if !present {
		return "it no longer exists"
	}
	current, err := ops.watermark(ctx, target)
	switch {
	case err != nil:
		return fmt.Sprintf("read its write watermark: %v", err)
	case current == "":
		return "the engine has no write watermark for it now"
	case current != recorded:
		return "written to since its build"
	}
	return ""
}

// migrateInPlace runs migrate against every clone in parallel, bounded
// like a clone fan-out, and returns the clones whose migrate failed: the
// caller re-copies those from the new template, which overwrites
// whatever a failed migrate left behind. The error is only ever the
// run's own cancellation.
func migrateInPlace(
	ctx context.Context,
	st *store.Store,
	repoID, worktreeID int64,
	d config.StoreConfig,
	tplCtx template.Context,
	worktreePath, source string,
	inheritedEnv map[string]string,
	budget fanoutBudget,
	clones []string,
) (map[string]bool, error) {
	if d.Migrate == nil || len(clones) == 0 {
		return nil, nil
	}
	start := time.Now()
	limit, _ := fanOutLimit(d.Fanout, budget.maxConns, len(clones), d.Engine)
	var (
		mu     sync.Mutex
		failed = make(map[string]bool, len(clones))
		g      errgroup.Group
	)
	g.SetLimit(limit)
	for _, c := range clones {
		g.Go(func() error {
			err := budget.runRestore(ctx, d.Fanout, d.Engine, func() error {
				spec := runner.FromMigrate(*d.Migrate).WithLogPath(runnerLogPath(worktreePath, d.Engine, "migrate", c))
				out, err := runner.Run(ctx, spec, worktreePath, c, tplCtx, inheritedEnv)
				return stepFailure("in-place migrate", c, out, err)
			})
			if err == nil {
				return nil
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return fmt.Errorf("in-place migrate %s: %w", c, ctxErr)
			}
			mu.Lock()
			failed[c] = true
			mu.Unlock()
			emitIncrementalTarget(ctx, st, repoID, worktreeID, d.Engine, c, store.LevelWarn, err.Error())
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	emitPhaseDone(ctx, st, repoID, worktreeID, d.Engine, source, "clones-migrate", start)
	return failed, nil
}

// emitIncrementalTarget records which way an incremental build takes
// target: migrated forward in place (reason "") or re-copied, and why.
func emitIncrementalTarget(
	ctx context.Context,
	st *store.Store,
	repoID, worktreeID int64,
	engine, target, level, reason string,
) {
	path := "in-place"
	if reason != "" {
		path = "restore"
	}
	msg := fmt.Sprintf("%s/%s path=%s", engine, target, path)
	if reason != "" {
		msg += " reason=" + reason
	}
	_ = st.WriteEvent(ctx, level, store.EvtPrepareIncrementalTarget, msg,
		repoID, worktreeID, "", 0, map[string]string{
			"engine": engine,
			"db":     target,
			"path":   path,
			"reason": reason,
		})
}

// vectorDelta sums the per-input file count by which the current input
// vectors exceed the ancestor's. Used purely for observability — the
// raw "files_added" count tells the user how many migrations got
// applied on top of the ancestor template.
func vectorDelta(ancestor, current map[string]store.InputVector) int {
	n := 0
	for glob, curVec := range current {
		ancVec := ancestor[glob]
		if len(curVec) > len(ancVec) {
			n += len(curVec) - len(ancVec)
		}
	}
	return n
}

// dumpOnlySnapshotKey builds the cache key for the post-dump, pre-
// migrate intermediate template. Keyed ONLY on (engine, connection,
// version, dumpHash) plus a marker so it never collides with a real
// template and is excluded from ancestor lookups (see
// store.DumpOnlyMarkerKey).
func dumpOnlySnapshotKey(engineName, connection, version, dumpHash string) snapshot.Key {
	return snapshot.New(engineName, version, connection, "", "", dumpHash,
		map[string]string{store.DumpOnlyMarkerKey: "1"})
}

// seedDumpOnlyTemplate snapshots the freshly dump-loaded source into the
// dump-only template so a future migration edit can rebuild from it
// without reloading the dump. Best-effort and a no-op unless there's a
// dump AND a migrate step (without migrate the dump-only template would
// equal the real template). Failures are logged, never fatal — the cold
// build proceeds and the fast path is simply unavailable next time.
func seedDumpOnlyTemplate(
	ctx context.Context,
	st *store.Store,
	d config.StoreConfig,
	repoID, worktreeID int64,
	sourceDB, version string,
	dumpKey snapshot.Key,
	dumpCount int,
	exists func(context.Context, string) (bool, error),
	snapshotCreate func(ctx context.Context, src, tmpl string) error,
) error {
	if dumpCount == 0 || d.Migrate == nil {
		return nil
	}
	dumpTpl := dumpKey.TemplateName()
	rec, err := st.LookupSnapshot(ctx, dumpKey.Fingerprint())
	if err != nil {
		return fmt.Errorf("look up the dump-only %s template %s: %w", d.Engine, dumpTpl, err)
	}
	if rec != nil {
		if alive, aerr := exists(ctx, rec.TemplateName); aerr == nil && alive {
			return nil
		}
	}
	end, err := writeAheadTemplate(ctx, st, d, dumpTpl)
	if err != nil {
		return err
	}
	defer end()
	start := time.Now()
	if err := snapshotCreate(ctx, sourceDB, dumpTpl); err != nil {
		_ = st.WriteEvent(ctx, store.LevelWarn, store.EvtPrepareDumpOnlyFallback,
			fmt.Sprintf("seed dump-only template failed: %v", err),
			repoID, worktreeID, "", 0, map[string]string{
				"engine": d.Engine, "source_db": sourceDB, "template": dumpTpl,
				"error": err.Error(),
			})
		return nil
	}
	emitPhaseDone(ctx, st, repoID, worktreeID, d.Engine, sourceDB, "dumponly-snapshot", start)
	return recordSnapshot(ctx, st, dumpKey, d, version, sourceDB, dumpTpl, nil, nil, repoID)
}

// snapshotRecordFanout is the shared tail of every template build:
// create the template from the populated source, record its snapshot
// row with the given applied ledger, fire LRU eviction, then fan out
// the test clones. When ops.mergeFanout picks it, the template is
// created in the same wave as the clones, all straight from the source,
// and recorded once that wave has succeeded. It returns the test clones
// and the watermark of every target read once nothing writes to them
// any more (see targetWatermarks).
func snapshotRecordFanout(
	ctx context.Context,
	cfg *config.Config,
	d config.StoreConfig,
	tplCtx template.Context,
	worktreePath string,
	st *store.Store,
	repoID, worktreeID int64,
	source, templateName, version string,
	budget fanoutBudget,
	key snapshot.Key,
	inputs map[string]store.InputVector,
	ledger *store.AppliedLedger,
	ops incrementalOps,
) ([]string, map[string]string, error) {
	clones, err := ownCloneNames(ctx, st, d, source, tplCtx, worktreePath)
	if err != nil {
		return nil, nil, err
	}
	if err := buildTemplateAndClones(ctx, cfg, d, st, repoID, worktreeID, source, templateName, version,
		budget, key, inputs, ledger, ops, clones); err != nil {
		return nil, nil, err
	}
	return clones, targetWatermarks(ctx, ops.watermark, templateTargets(source, clones)), nil
}

// buildTemplateAndClones creates the template from the populated source,
// records it and fans it out to clones (see snapshotRecordFanout).
func buildTemplateAndClones(
	ctx context.Context,
	cfg *config.Config,
	d config.StoreConfig,
	st *store.Store,
	repoID, worktreeID int64,
	source, templateName, version string,
	budget fanoutBudget,
	key snapshot.Key,
	inputs map[string]store.InputVector,
	ledger *store.AppliedLedger,
	ops incrementalOps,
	clones []string,
) error {
	record := func(snapStart time.Time) error {
		emitPhaseDone(ctx, st, repoID, worktreeID, d.Engine, source, "snapshot-create", snapStart)
		if ops.cloneStrategy != nil {
			emitCloneStrategy(ctx, st, repoID, worktreeID, d.Engine, source, templateName, ops.cloneStrategy())
		}
		if err := recordSnapshot(ctx, st, key, d, version, source, templateName, inputs, ledger, repoID); err != nil {
			return err
		}
		spawnEvict(cfg, st, repoID)
		return nil
	}

	merge := false
	if ops.mergeFanout != nil {
		var err error
		if merge, err = ops.mergeFanout(ctx, source); err != nil {
			return err
		}
	}
	end, err := writeAheadTemplate(ctx, st, d, templateName)
	if err != nil {
		return err
	}
	defer end()
	snapStart := time.Now()
	if merge {
		wave := cloneWave{
			copy:     ops.snapshotCreate,
			from:     source,
			template: templateName,
			targets:  append([]string{templateName}, clones...),
		}
		if err := fanOutWave(ctx, st, repoID, worktreeID, wave, d.Engine, d.Fanout, budget); err != nil {
			return err
		}
		return record(snapStart)
	}

	if err := ops.snapshotCreate(ctx, source, templateName); err != nil {
		return fmt.Errorf("snapshot create %s → %s: %w", source, templateName, err)
	}
	if err := record(snapStart); err != nil {
		return err
	}
	fanoutRestore := ops.snapshotRestore
	if ops.snapshotRestoreFanout != nil {
		fanoutRestore = ops.snapshotRestoreFanout
	}
	return fanOutClones(ctx, st, repoID, worktreeID, fanoutRestore, templateName,
		clones, d.Engine, d.Fanout, budget)
}

// tryDumpOnlyBuild rebuilds from the post-dump intermediate template
// (see dumpOnlySnapshotKey): clone it into the source, then run the FULL
// forward migrate + seed. This is correctness-identical to a cold build
// (it never runs down()), it just skips reloading the dump — the usual
// dominant cost. Returns (out, true, nil) on success; (Outcome{}, false,
// nil) when no dump-only template exists yet (caller cold-builds, which
// seeds it). A migrate/seed failure is propagated as a real error: a
// cold build would re-run the same forward commands and fail identically.
func tryDumpOnlyBuild(
	ctx context.Context,
	cfg *config.Config,
	d config.StoreConfig,
	tplCtx template.Context,
	worktreePath string,
	st *store.Store,
	repoID, worktreeID int64,
	source, templateName, version string,
	budget fanoutBudget,
	key, dumpKey snapshot.Key,
	inputs map[string]store.InputVector,
	inheritedEnv map[string]string,
	started time.Time,
	ops incrementalOps,
) (Outcome, bool, error) {
	if len(d.Dump) == 0 || d.Migrate == nil {
		return Outcome{}, false, nil
	}
	// Touch the row on use (LRU): a hot dump-only template must not age
	// out of the cache — a migration edit then silently falls back to a
	// full dump reload, the dominant cold cost.
	anc, err := st.LookupAndTouchSnapshot(ctx, dumpKey.Fingerprint())
	if err != nil {
		return Outcome{}, false, fmt.Errorf("look up the dump-only %s snapshot: %w", d.Engine, err)
	}
	if anc == nil {
		return Outcome{}, false, nil
	}
	unpin := snapshot.Pin(anc.Fingerprint)
	defer unpin()

	if live, err := liveSnapshot(ctx, st, ops.exists, d.Engine, anc); !live || err != nil {
		return Outcome{}, false, err
	}

	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtPrepareDumpOnlyStart,
		fmt.Sprintf("engine=%s dump_template=%s", d.Engine, anc.TemplateName),
		repoID, worktreeID, "", 0, map[string]string{
			"engine": d.Engine, "source_db": source, "template": templateName,
			"fingerprint": key.Fingerprint(), "dump_template": anc.TemplateName,
		})

	restoreStart := time.Now()
	if err := ops.snapshotRestore(ctx, anc.TemplateName, source); err != nil {
		_ = st.WriteEvent(ctx, store.LevelWarn, store.EvtPrepareDumpOnlyFallback,
			fmt.Sprintf("dump-only restore failed: %v", err),
			repoID, worktreeID, "", 0, map[string]string{
				"engine": d.Engine, "dump_template": anc.TemplateName, "error": err.Error(),
			})
		return Outcome{}, false, nil
	}
	emitPhaseDone(ctx, st, repoID, worktreeID, d.Engine, source, "dumponly-restore", restoreStart)

	if err := runPhase(ctx, st, repoID, worktreeID, d, tplCtx, worktreePath, source,
		"migrate", runner.FromMigrate(*d.Migrate), inheritedEnv); err != nil {
		return Outcome{}, false, err
	}
	if d.Seed != nil {
		if err := runPhase(ctx, st, repoID, worktreeID, d, tplCtx, worktreePath, source,
			"seed", runner.FromSeed(*d.Seed), inheritedEnv); err != nil {
			return Outcome{}, false, err
		}
	}

	ledger, err := builtLedger(ctx, st, repoID, worktreeID, d, source, inputs, ops.appliedBatches)
	if err != nil {
		return Outcome{}, false, err
	}
	clones, watermarks, err := snapshotRecordFanout(ctx, cfg, d, tplCtx, worktreePath, st,
		repoID, worktreeID, source, templateName, version, budget, key, inputs, ledger, ops)
	if err != nil {
		return Outcome{}, false, err
	}

	ms := time.Since(started).Milliseconds()
	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtPrepareEnd,
		fmt.Sprintf("dump_only clones=%d duration=%dms", len(clones), ms),
		repoID, worktreeID, "", 0, map[string]string{
			"engine": d.Engine, "source_db": source, "template": templateName,
			"clones": strconv.Itoa(len(clones)), "cache_hit": "false",
			"fingerprint": key.Fingerprint(),
			"dump_only":   "true", "duration_ms": strconv.FormatInt(ms, 10),
		})

	return Outcome{
		Engine: d.Engine, SourceDB: source, TemplateName: templateName,
		Fingerprint: key.Fingerprint(), CacheHit: false, Clones: clones,
		IncrementalBase: anc.Fingerprint, watermarks: watermarks,
	}, true, nil
}

// tryRollbackIncrementalBuild handles an edit to an ALREADY-APPLIED
// migration (its content changed mid-sequence, so no prefix ancestor
// matched). Opt-in via `stores.<id>.rollback`. It clones the diverging
// ancestor template, runs the rollback command to unwind the changed
// tail (TREEMAN_ROLLBACK_STEPS migrations), then re-runs migrate forward
// — the only path that re-applies an edit whose ledger row is baked into
// the dump. Ancestors whose tail the branch has no migration files for
// (a source ahead of the branch, a removed file) are rejected by
// FindRollbackAncestor — unwinding them would silently no-op ("Migration
// not found") and poison the cached template. ANY rollback/migrate/seed
// error falls through to the dump-only or cold build (returns
// (Outcome{}, false, nil); both rebuild the source from the dump). The
// failure is recorded as a warn-level prepare:rollback:fallback, never
// a prepare:error: the run recovers, so it must not read as terminal.
//
// When only `kind: lockfile` inputs changed, or the migrations differ
// from the ancestor's only by insertions (e.g. earlier-dated files merged
// in from another branch), the ancestor comes back with zero steps: the
// rollback command is skipped and the restored template just migrates
// forward. A `rollback:` block is not required for the lockfile-only
// case.
//
// WARNING: rollback runs the migration's CURRENT down(), not the one
// that matched the applied schema — see the config doc on Rollback.
func tryRollbackIncrementalBuild(
	ctx context.Context,
	cfg *config.Config,
	d config.StoreConfig,
	tplCtx template.Context,
	worktreePath string,
	st *store.Store,
	repoID, worktreeID int64,
	source, templateName, version string,
	budget fanoutBudget,
	key snapshot.Key,
	inputs map[string]store.InputVector,
	inheritedEnv map[string]string,
	started time.Time,
	ops incrementalOps,
) (Outcome, bool, error) {
	lockfileGlobs := config.LockfileGlobs(d.Inputs)
	if d.Migrate == nil || (d.Rollback == nil && len(lockfileGlobs) == 0) {
		return Outcome{}, false, nil
	}
	commandsHash := key.LockfileHashes[store.CommandsHashKey]
	plan, err := st.FindRollbackAncestor(ctx, repoID, d.Engine, version,
		key.DumpHashHex, commandsHash, lockfileGlobs, inputs)
	if err != nil {
		return Outcome{}, false, fmt.Errorf("find a rollback ancestor %s snapshot: %w", d.Engine, err)
	}
	if plan == nil || (plan.Steps > 0 && d.Rollback == nil) {
		return Outcome{}, false, nil
	}
	anc, steps := &plan.Snapshot, plan.Steps
	unpin := snapshot.Pin(anc.Fingerprint)
	defer unpin()

	if live, err := liveSnapshot(ctx, st, ops.exists, d.Engine, anc); !live || err != nil {
		return Outcome{}, false, err
	}

	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtPrepareRollbackStart,
		fmt.Sprintf("engine=%s ancestor=%s rollback_steps=%d", d.Engine, anc.TemplateName, steps),
		repoID, worktreeID, "", 0, map[string]string{
			"engine": d.Engine, "source_db": source, "template": templateName,
			"fingerprint": key.Fingerprint(), "ancestor_template": anc.TemplateName,
			"ancestor_fingerprint": anc.Fingerprint, "rollback_steps": strconv.Itoa(steps),
		})

	rollbackFallback := func(reason string) {
		_ = st.WriteEvent(ctx, store.LevelWarn, store.EvtPrepareRollbackFallback, reason,
			repoID, worktreeID, "", 0, map[string]string{
				"engine": d.Engine, "ancestor_fingerprint": anc.Fingerprint, "reason": reason,
			})
	}
	// A step whose command does not resolve fails the cold build the
	// same way, so falling back to one only re-runs the dump load
	// before the same error.
	abandonStep := func(err error) (Outcome, bool, error) {
		if runner.IsCommandNotFound(err) {
			return Outcome{}, false, err
		}
		rollbackFallback(err.Error())
		return Outcome{}, false, nil
	}

	if err := ops.snapshotRestore(ctx, anc.TemplateName, source); err != nil {
		rollbackFallback(fmt.Sprintf("ancestor restore failed: %v", err))
		return Outcome{}, false, nil
	}

	// Rollback then re-migrate. Both run via runner.Run directly (not
	// runPhase) so a failure becomes a cold-build fall-through, not a
	// propagated error.
	if steps > 0 {
		rbSpec := runner.FromRollback(*d.Rollback, steps).
			WithLogPath(runnerLogPath(worktreePath, d.Engine, "rollback", source))
		rbStart := time.Now()
		out, err := runner.Run(ctx, rbSpec, worktreePath, source, tplCtx, inheritedEnv)
		if err := stepFailure("rollback", source, out, err); err != nil {
			return abandonStep(err)
		}
		emitPhaseDone(ctx, st, repoID, worktreeID, d.Engine, source, "rollback", rbStart)
	}

	mgSpec := runner.FromMigrate(*d.Migrate).
		WithLogPath(runnerLogPath(worktreePath, d.Engine, "migrate", source))
	mgStart := time.Now()
	out, err := runner.Run(ctx, mgSpec, worktreePath, source, tplCtx, inheritedEnv)
	if err := stepFailure("re-migrate", source, out, err); err != nil {
		return abandonStep(err)
	}
	emitPhaseDone(ctx, st, repoID, worktreeID, d.Engine, source, "migrate", mgStart)

	if d.Seed != nil {
		sdSpec := runner.FromSeed(*d.Seed).
			WithLogPath(runnerLogPath(worktreePath, d.Engine, "seed", source))
		sdStart := time.Now()
		out, err = runner.Run(ctx, sdSpec, worktreePath, source, tplCtx, inheritedEnv)
		if err := stepFailure("seed", source, out, err); err != nil {
			return abandonStep(err)
		}
		emitPhaseDone(ctx, st, repoID, worktreeID, d.Engine, source, "seed", sdStart)
	}

	clones, watermarks, err := snapshotRecordFanout(ctx, cfg, d, tplCtx, worktreePath, st,
		repoID, worktreeID, source, templateName, version, budget, key, inputs, plan.Kept.Advance(inputs), ops)
	if err != nil {
		return Outcome{}, false, err
	}

	ms := time.Since(started).Milliseconds()
	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtPrepareEnd,
		fmt.Sprintf("rollback clones=%d duration=%dms ancestor=%s steps=%d",
			len(clones), ms, anc.TemplateName, steps),
		repoID, worktreeID, "", 0, map[string]string{
			"engine": d.Engine, "source_db": source, "template": templateName,
			"clones": strconv.Itoa(len(clones)), "cache_hit": "false",
			"fingerprint": key.Fingerprint(),
			"rollback":    "true", "ancestor_fingerprint": anc.Fingerprint,
			"rollback_steps": strconv.Itoa(steps), "duration_ms": strconv.FormatInt(ms, 10),
		})

	return Outcome{
		Engine: d.Engine, SourceDB: source, TemplateName: templateName,
		Fingerprint: key.Fingerprint(), CacheHit: false, Clones: clones,
		IncrementalBase: anc.Fingerprint, watermarks: watermarks,
	}, true, nil
}

// preparePostgres mirrors prepareMySQL for the PostgreSQL engine.
// Uses `CREATE DATABASE … TEMPLATE` as the snapshot-and-fan-out
// primitive — fast because pg copies on-disk files instead of
// replaying SQL. Cache hit path identical to MySQL: SQLite
// fingerprint lookup + pg_database existence check.
//
//nolint:funlen // mirrors the linear cache-hit / incremental / cold-build / fanout flow used by every engine; extracting helpers just spreads the same conditions across functions
func preparePostgres(
	ctx context.Context,
	cfg *config.Config,
	d config.StoreConfig,
	storeID string,
	tplCtx template.Context,
	worktreePath string,
	st *store.Store,
	repoID, worktreeID int64,
	inheritedEnv map[string]string,
	opts RunOptions,
) (out Outcome, err error) {
	started := time.Now()
	sourceDB, err := template.Render(d.Name, tplCtx)
	if err != nil {
		return Outcome{}, fmt.Errorf("render name: %w", err)
	}
	pgConn, err := cfg.Connections.ResolvePostgres(d.Connection)
	if err != nil {
		return Outcome{}, err
	}
	if pgConn == nil {
		return emitPrepareSkipped(ctx, st, repoID, worktreeID, d.Engine, sourceDB,
			"connections.postgres not configured"), nil
	}

	drv, err := dbpostgres.Connect(ctx, *pgConn)
	if err != nil {
		return Outcome{}, err
	}
	defer func() { _ = drv.Close() }()
	targetHost, targetPort := drv.Endpoint()
	tplCtx = tplCtx.WithServer(template.Server{Host: targetHost, Port: targetPort})

	// Probe keys ride the connection selector — different servers must
	// not share probe results (see prepareMySQL, #44).
	version, _ := cachedProbe(ctx, "postgres-version:"+d.Connection, func() (string, error) { return drv.EngineVersion(ctx) })
	maxConns, _ := cachedProbe(ctx, "postgres-maxconns:"+d.Connection, func() (int, error) { return drv.MaxConnections(ctx) })
	budget := opts.serverBudget(maxConns, postgresServerKey(drv))

	if d.Per == config.PerBranch {
		return runBranchScopedAt(ctx, version, branchScopedArgs{
			cfg: cfg, d: d, storeID: storeID, tplCtx: tplCtx, worktreePath: worktreePath,
			st: st, repoID: repoID, worktreeID: worktreeID, inheritedEnv: inheritedEnv,
			eng: &branchEngine{drv: postgresNS{drv}, scope: scopeName, engine: "postgres"},
			loadDump: func(ctx context.Context, active string, dump dumpFile) error {
				scoped, e := drv.OpenScoped(ctx, active)
				if e != nil {
					return e
				}
				defer func() { _ = scoped.Close() }()
				_, e = dump_load.LoadPostgres(ctx, scoped, pgConn, active, dump.Path)
				return e
			},
		})
	}

	key, inputs, err := computeKeyAndVectors(ctx, st, d, worktreePath, version)
	if err != nil {
		return Outcome{}, err
	}
	templateName := key.TemplateName()

	// See prepareMySQL's pin comment — same race, same fix.
	unpinTemplate := snapshot.Pin(key.Fingerprint())
	defer unpinTemplate()

	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtPrepareStart,
		fmt.Sprintf("engine=postgres source=%s template=%s", sourceDB, templateName),
		repoID, worktreeID, "", 0, map[string]string{
			"engine":      "postgres",
			"source_db":   sourceDB,
			"template":    templateName,
			"fingerprint": key.Fingerprint(),
		})

	// Cache hit? Fingerprint covers every declared input. With a spare
	// pool configured, restores (source + fanout clones alike) first try
	// to claim a pre-warmed spare via rename before paying a full
	// `CREATE DATABASE … TEMPLATE`.
	restore := restoreFor(d.Engine, engine_conn.NewPostgresConn(drv), drv.SnapshotRestore,
		st, repoID, worktreeID, d)
	out, done, flight, err := cacheHitGeneric(
		ctx,
		drv.DatabaseExists,
		restore,
		drv.WriteWatermark,
		d,
		tplCtx,
		worktreePath,
		st,
		repoID,
		worktreeID,
		sourceDB,
		key,
		budget,
		started,
	)
	defer flight.finish()
	if done || err != nil {
		return out, err
	}

	// Per-input vectors used for ancestor lookup AND persisted into
	// the new snapshot row so future preps can build incrementally
	// off this one. Mirrors prepareMySQL.

	ops := incrementalOps{
		exists:          drv.DatabaseExists,
		snapshotRestore: drv.SnapshotRestore,
		snapshotCreate:  drv.SnapshotCreate,
		appliedBatches:  drv.AppliedBatches,
		watermark:       drv.WriteWatermark,
	}
	dumpKey := dumpOnlySnapshotKey(d.Engine, d.Connection, version, key.DumpHashHex)

	out, done, err = tryIncrementalBuild(ctx, cfg, d, tplCtx, worktreePath, st,
		repoID, worktreeID, sourceDB, templateName, version, budget, key, inputs,
		inheritedEnv, started, ops)
	if done || err != nil {
		return out, err
	}

	out, done, err = tryRollbackIncrementalBuild(ctx, cfg, d, tplCtx, worktreePath, st,
		repoID, worktreeID, sourceDB, templateName, version, budget, key, inputs,
		inheritedEnv, started, ops)
	if done || err != nil {
		return out, err
	}

	out, done, err = tryDumpOnlyBuild(ctx, cfg, d, tplCtx, worktreePath, st,
		repoID, worktreeID, sourceDB, templateName, version, budget, key, dumpKey,
		inputs, inheritedEnv, started, ops)
	if done || err != nil {
		return out, err
	}

	if err := postgresColdBuildSteps(
		ctx,
		drv,
		pgConn,
		d,
		tplCtx,
		worktreePath,
		st,
		repoID,
		worktreeID,
		sourceDB,
		version,
		dumpKey,
		inheritedEnv,
	); err != nil {
		return Outcome{}, err
	}
	ledger, err := builtLedger(ctx, st, repoID, worktreeID, d, sourceDB, inputs, ops.appliedBatches)
	if err != nil {
		return Outcome{}, err
	}
	clones, watermarks, err := snapshotRecordFanout(ctx, cfg, d, tplCtx, worktreePath, st, repoID, worktreeID,
		sourceDB, templateName, version, budget, key, inputs, ledger, ops)
	if err != nil {
		return Outcome{}, err
	}
	ms := time.Since(started).Milliseconds()
	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtPrepareEnd,
		fmt.Sprintf("cold_build clones=%d duration=%dms", len(clones), ms),
		repoID, worktreeID, "", 0, map[string]string{
			"engine":      "postgres",
			"source_db":   sourceDB,
			"template":    templateName,
			"clones":      strconv.Itoa(len(clones)),
			"fingerprint": key.Fingerprint(),
			"cache_hit":   "false",
			"duration_ms": strconv.FormatInt(ms, 10),
		})
	return Outcome{
		Engine: d.Engine, SourceDB: sourceDB, TemplateName: templateName,
		Fingerprint: key.Fingerprint(), CacheHit: false, Clones: clones,
		watermarks: watermarks,
	}, nil
}

// postgresColdBuildSteps runs the Postgres cold-build populate phase:
// drop + recreate the source DB, optionally load a dump (via a scoped
// connection), then run migrate and seed. Extracted verbatim from
// preparePostgres's cold-build block.
func postgresColdBuildSteps(
	ctx context.Context,
	drv *dbpostgres.Driver,
	pc *config.PostgresConn,
	d config.StoreConfig,
	tplCtx template.Context,
	worktreePath string,
	st *store.Store,
	repoID, worktreeID int64,
	sourceDB, version string,
	dumpKey snapshot.Key,
	inheritedEnv map[string]string,
) error {
	// pgColdBuild: cold-build pre-drop site (see coldbuild_invariant_test).
	// DropDatabase, NOT DropMatching — see the comment on the matching
	// mysql cold-build site.
	if err := drv.DropDatabase(ctx, sourceDB); err != nil {
		return err
	}
	emitColdBuildDrop(ctx, st, repoID, worktreeID, "postgres", sourceDB)
	if err := drv.EnsureDB(ctx, sourceDB); err != nil {
		return err
	}
	dumps, err := dumpsReady(d.Dump, worktreePath)
	if err != nil {
		return err
	}
	if len(dumps) > 0 {
		// Postgres has no USE, so dumpload needs a connection scoped
		// to the target DB rather than the server-level pool. Reuse
		// one scoped connection for the whole dump list — opening per
		// dump would burn a connect+SSL handshake on each iteration.
		scoped, err := drv.OpenScoped(ctx, sourceDB)
		if err != nil {
			return err
		}
		for i, dr := range dumps {
			stepStart := time.Now()
			strategy, lerr := dump_load.LoadPostgres(ctx, scoped, pc, sourceDB, dr.Path)
			if lerr != nil {
				_ = scoped.Close()
				return fmt.Errorf("load dump %s: %w", dr.Path, lerr)
			}
			emitDumpLoadPhase(ctx, st, repoID, worktreeID, d.Engine, sourceDB, dr.Path, i, len(dumps), stepStart, string(strategy))
		}
		_ = scoped.Close()
	}
	if err := seedDumpOnlyTemplate(
		ctx,
		st,
		d,
		repoID,
		worktreeID,
		sourceDB,
		version,
		dumpKey,
		len(dumps),
		drv.DatabaseExists,
		drv.SnapshotCreate,
	); err != nil {
		return err
	}
	if d.Migrate != nil {
		if err := runPhase(
			ctx,
			st,
			repoID,
			worktreeID,
			d,
			tplCtx,
			worktreePath,
			sourceDB,
			"migrate",
			runner.FromMigrate(*d.Migrate),
			inheritedEnv,
		); err != nil {
			return err
		}
	}
	if d.Seed != nil {
		if err := runPhase(
			ctx,
			st,
			repoID,
			worktreeID,
			d,
			tplCtx,
			worktreePath,
			sourceDB,
			"seed",
			runner.FromSeed(*d.Seed),
			inheritedEnv,
		); err != nil {
			return err
		}
	}
	return nil
}

// prepareMongo readies the per-worktree MongoDB database. Cold-build
// order matches the SQL engines: drop, optionally `mongorestore` a
// dump archive, run the seed step, snapshot the per-collection
// template, fan clones out. Cache-hit short-circuits straight to
// the per-collection $out clone.
//
//nolint:funlen // mirrors the linear cache-hit / incremental / cold-build / fanout flow used by every engine; extracting helpers just spreads the same conditions across functions
func prepareMongo(
	ctx context.Context,
	cfg *config.Config,
	d config.StoreConfig,
	storeID string,
	tplCtx template.Context,
	worktreePath string,
	st *store.Store,
	repoID, worktreeID int64,
	inheritedEnv map[string]string,
	opts RunOptions,
) (Outcome, error) {
	started := time.Now()
	sourceDB, err := template.Render(d.Name, tplCtx)
	if err != nil {
		return Outcome{}, fmt.Errorf("render name: %w", err)
	}
	mongoConn, err := cfg.Connections.ResolveMongodb(d.Connection)
	if err != nil {
		return Outcome{}, err
	}
	if mongoConn == nil {
		return emitPrepareSkipped(ctx, st, repoID, worktreeID, d.Engine, sourceDB,
			"connections.mongodb not configured"), nil
	}
	drv, err := dbmongo.Connect(ctx, *mongoConn)
	if err != nil {
		return Outcome{}, err
	}
	defer func() { _ = drv.Close(ctx) }()

	version, _ := cachedProbe(ctx, "mongo-version:"+d.Connection, func() (string, error) { return drv.EngineVersion(ctx) })

	if d.Per == config.PerBranch {
		return runBranchScopedAt(ctx, version, branchScopedArgs{
			cfg: cfg, d: d, storeID: storeID, tplCtx: tplCtx, worktreePath: worktreePath,
			st: st, repoID: repoID, worktreeID: worktreeID, inheritedEnv: inheritedEnv,
			eng: &branchEngine{drv: mongoNS{d: drv, capture: d.Capture}, scope: scopeName, engine: "mongodb"},
			loadDump: func(ctx context.Context, active string, dump dumpFile) error {
				// Per-entry SourceDB: each dump in the list can carry its own
				// `source_db:` for `--nsFrom=<source_db>.* --nsTo=<active>.*`.
				_, e := dbmongo.Restore(ctx, mongoConn, active, dump.SourceDB, dump.Path)
				return e
			},
		})
	}

	key, inputs, err := computeKeyAndVectors(ctx, st, d, worktreePath, version)
	if err != nil {
		return Outcome{}, err
	}
	templateName := key.TemplateName()

	// See prepareMySQL's pin comment — same race, same fix.
	unpinTemplate := snapshot.Pin(key.Fingerprint())
	defer unpinTemplate()

	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtPrepareStart,
		fmt.Sprintf("engine=mongodb source=%s template=%s", sourceDB, templateName),
		repoID, worktreeID, "", 0, map[string]string{
			"engine":      "mongodb",
			"source_db":   sourceDB,
			"template":    templateName,
			"fingerprint": key.Fingerprint(),
		})

	// Cache hit?
	out, done, flight, err := cacheHitGeneric(
		ctx,
		drv.DatabaseExists,
		drv.SnapshotRestore,
		nil,
		d,
		tplCtx,
		worktreePath,
		st,
		repoID,
		worktreeID,
		sourceDB,
		key,
		opts.localBudget(),
		started,
	)
	defer flight.finish()
	if done || err != nil {
		return out, err
	}

	ops := incrementalOps{exists: drv.DatabaseExists, snapshotRestore: drv.SnapshotRestore, snapshotCreate: drv.SnapshotCreate}
	out, done, err = tryIncrementalBuild(ctx, cfg, d, tplCtx, worktreePath, st,
		repoID, worktreeID, sourceDB, templateName, version, opts.localBudget(), key, inputs,
		inheritedEnv, started, ops)
	if done || err != nil {
		return out, err
	}

	if err := mongoColdBuildSteps(
		ctx,
		drv,
		mongoConn,
		d,
		tplCtx,
		worktreePath,
		st,
		repoID,
		worktreeID,
		sourceDB,
		inheritedEnv,
	); err != nil {
		return Outcome{}, err
	}
	clones, watermarks, err := snapshotRecordFanout(ctx, cfg, d, tplCtx, worktreePath, st, repoID, worktreeID,
		sourceDB, templateName, version, opts.localBudget(), key, inputs, store.NewAppliedLedger(inputs), ops)
	if err != nil {
		return Outcome{}, fmt.Errorf("mongo cold build: %w", err)
	}

	ms := time.Since(started).Milliseconds()
	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtPrepareEnd,
		fmt.Sprintf("cold_build clones=%d duration=%dms", len(clones), ms),
		repoID, worktreeID, "", 0, map[string]string{
			"engine":      "mongodb",
			"source_db":   sourceDB,
			"template":    templateName,
			"clones":      strconv.Itoa(len(clones)),
			"fingerprint": key.Fingerprint(),
			"cache_hit":   "false",
			"duration_ms": strconv.FormatInt(ms, 10),
		})
	return Outcome{
		Engine:       d.Engine,
		SourceDB:     sourceDB,
		TemplateName: templateName,
		Fingerprint:  key.Fingerprint(),
		CacheHit:     false,
		Clones:       clones,
		watermarks:   watermarks,
	}, nil
}

// mongoColdBuildSteps runs the MongoDB cold-build populate phase: drop
// the source DB, optionally mongorestore a dump archive, then run
// migrate and seed. Extracted verbatim from prepareMongo's cold-build
// block.
func mongoColdBuildSteps(
	ctx context.Context,
	drv *dbmongo.Driver,
	mc *config.MongoConn,
	d config.StoreConfig,
	tplCtx template.Context,
	worktreePath string,
	st *store.Store,
	repoID, worktreeID int64,
	sourceDB string,
	inheritedEnv map[string]string,
) error {
	// mongoColdBuild: cold-build pre-drop site (see coldbuild_invariant_test).
	// Drop source, optionally mongorestore a dump archive, run the seed
	// step, snapshot template, fan out clones.
	//
	// DropDatabase, NOT DropMatching — see the comment on the
	// matching mysql cold-build site.
	if err := drv.DropDatabase(ctx, sourceDB); err != nil {
		return fmt.Errorf("mongo drop %s: %w", sourceDB, err)
	}
	emitColdBuildDrop(ctx, st, repoID, worktreeID, "mongodb", sourceDB)
	dumps, err := dumpsReady(d.Dump, worktreePath)
	if err != nil {
		return err
	}
	for i, dr := range dumps {
		stepStart := time.Now()
		strategy, rerr := dbmongo.Restore(ctx, mc, sourceDB, dr.SourceDB, dr.Path)
		if rerr != nil {
			return fmt.Errorf("mongo restore %s: %w", dr.Path, rerr)
		}
		emitDumpLoadPhase(ctx, st, repoID, worktreeID, d.Engine, sourceDB, dr.Path, i, len(dumps), stepStart, string(strategy))
	}
	if d.Migrate != nil {
		if err := runPhase(
			ctx,
			st,
			repoID,
			worktreeID,
			d,
			tplCtx,
			worktreePath,
			sourceDB,
			"migrate",
			runner.FromMigrate(*d.Migrate),
			inheritedEnv,
		); err != nil {
			return err
		}
	}
	if d.Seed != nil {
		if err := runPhase(
			ctx,
			st,
			repoID,
			worktreeID,
			d,
			tplCtx,
			worktreePath,
			sourceDB,
			"seed",
			runner.FromSeed(*d.Seed),
			inheritedEnv,
		); err != nil {
			return err
		}
	}
	return nil
}

// prepareRedis brings up a worktree's Redis namespace using the
// same cache-hit / cold-build / parallel-fanout flow as every other
// engine. Two isolation modes:
//
//   - `namespaces.prefix_template` (preferred) — every key lives in
//     DB 0 under a per-worktree prefix. No 16-DB limit, no FLUSHDB
//     blast radius, works on cluster mode. Template caching via
//     SCAN + server-side COPY with prefix rewrite. Fanout produces
//     N independent prefixes from `workers.name`.
//   - `namespaces.db_index_template` (legacy) — per-worktree
//     logical DB (0-15). FLUSHDB clears the index; no template
//     caching since the 16-slot space can't hold both. Kept for
//     existing configs.
//
// At least one of the two templates must be set; if both are set,
// prefix wins. Cluster-mode Redis or any setup with >15 worktrees
// should use prefix mode.
func prepareRedis(
	ctx context.Context,
	cfg *config.Config,
	d config.StoreConfig,
	storeID string,
	tplCtx template.Context,
	worktreePath string,
	st *store.Store,
	repoID, worktreeID int64,
	inheritedEnv map[string]string,
	opts RunOptions,
) (Outcome, error) {
	redisConn, err := cfg.Connections.ResolveRedis(d.Connection)
	if err != nil {
		return Outcome{}, err
	}
	if redisConn == nil {
		// No sourceDB to render here — the name is the source identifier
		// for redis, and rendering it before the skip is harmless but
		// noisy in the event payload, so pass the raw prefix template.
		return emitPrepareSkipped(ctx, st, repoID, worktreeID, d.Engine, d.Name,
			"connections.redis not configured"), nil
	}
	if d.Name == "" {
		return Outcome{}, errors.New("redis: name required")
	}
	drv, err := dbredis.Connect(ctx, *redisConn)
	if err != nil {
		return Outcome{}, err
	}
	defer func() { _ = drv.Close() }()

	if d.Per == config.PerBranch {
		others, err := siblingSlugs(ctx, st, repoID, worktreeID)
		if err != nil {
			return Outcome{}, err
		}
		return runBranchScoped(ctx, branchScopedArgs{
			cfg:          cfg,
			d:            d,
			storeID:      storeID,
			tplCtx:       tplCtx,
			worktreePath: worktreePath,
			st:           st,
			repoID:       repoID,
			worktreeID:   worktreeID,
			inheritedEnv: inheritedEnv,
			eng: &branchEngine{
				drv:    redisNS{d: drv, keep: siblingKeep(others)},
				scope:  scopePrefix,
				engine: "redis",
			},
		})
	}

	return prepareRedisPrefix(ctx, cfg, d, redisConn, drv, tplCtx, worktreePath, st, repoID, worktreeID, inheritedEnv, opts)
}

// prepareRedisPrefix is the modern path — prefix-isolated keys in
// DB 0, fingerprint-cached template, parallel fanout.
func prepareRedisPrefix(
	ctx context.Context,
	cfg *config.Config,
	d config.StoreConfig,
	rc *config.RedisConn,
	drv *dbredis.Driver,
	tplCtx template.Context,
	worktreePath string,
	st *store.Store,
	repoID, worktreeID int64,
	inheritedEnv map[string]string,
	opts RunOptions,
) (Outcome, error) {
	started := time.Now()
	sourcePrefix, err := template.Render(d.Name, tplCtx)
	if err != nil {
		return Outcome{}, fmt.Errorf("render name: %w", err)
	}
	version, _ := cachedProbe(ctx, "redis-version:"+d.Connection, func() (string, error) { return drv.EngineVersion(ctx) })
	key, inputs, err := computeKeyAndVectors(ctx, st, d, worktreePath, version)
	if err != nil {
		return Outcome{}, err
	}
	templatePrefix := "_tm:" + key.Fingerprint()[:16] + ":"

	// See prepareMySQL's pin comment — same race, same fix.
	unpinTemplate := snapshot.Pin(key.Fingerprint())
	defer unpinTemplate()

	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtPrepareStart,
		fmt.Sprintf("engine=redis source=%s template=%s", sourcePrefix, templatePrefix),
		repoID, worktreeID, "", 0, map[string]string{
			"engine":      "redis",
			"source_db":   sourcePrefix,
			"template":    templatePrefix,
			"fingerprint": key.Fingerprint(),
		})

	// Sibling-safe snapshot ops: under the main-wt overlay sourcePrefix is
	// bare and prefixes every sibling worktree's `<sourcePrefix><slug>_*`
	// keys. Filter the SOURCE of every capture and the TARGET drop of every
	// restore so cache-hit / incremental / cold-build never pull in or wipe
	// a sibling's keys. Template prefixes are hash-derived and never
	// collide, so existence probes stay unfiltered.
	rdOthers, err := siblingSlugs(ctx, st, repoID, worktreeID)
	if err != nil {
		return Outcome{}, err
	}
	rdKeep := func(k string) bool { return !nameOwnedByOtherSlug(k, rdOthers) }
	rdRestore := func(ctx context.Context, templatePrefix, target string) error {
		return drv.SnapshotRestoreFiltered(ctx, templatePrefix, target, rdKeep)
	}
	rdCreate := func(ctx context.Context, src, templatePrefix string) error {
		return drv.SnapshotCreateFiltered(ctx, src, templatePrefix, rdKeep)
	}

	// Cache hit?
	out, done, flight, err := cacheHitGeneric(
		ctx,
		drv.PrefixExists,
		rdRestore,
		nil,
		d,
		tplCtx,
		worktreePath,
		st,
		repoID,
		worktreeID,
		sourcePrefix,
		key,
		opts.localBudget(),
		started,
	)
	defer flight.finish()
	if done || err != nil {
		return out, err
	}

	ops := incrementalOps{exists: drv.PrefixExists, snapshotRestore: rdRestore, snapshotCreate: rdCreate}
	out, done, err = tryIncrementalBuild(ctx, cfg, d, tplCtx, worktreePath, st,
		repoID, worktreeID, sourcePrefix, templatePrefix, version, opts.localBudget(), key, inputs,
		inheritedEnv, started, ops)
	if done || err != nil {
		return out, err
	}

	// Cold build: drop source, run seed, snapshot template, fanout.
	if err := redisColdBuildSteps(ctx, drv, rc, d, tplCtx, worktreePath, st, repoID, worktreeID, sourcePrefix, inheritedEnv); err != nil {
		return Outcome{}, err
	}
	clones, watermarks, err := snapshotRecordFanout(ctx, cfg, d, tplCtx, worktreePath, st, repoID, worktreeID,
		sourcePrefix, templatePrefix, version, opts.localBudget(), key, inputs, store.NewAppliedLedger(inputs), ops)
	if err != nil {
		return Outcome{}, fmt.Errorf("redis cold build: %w", err)
	}

	ms := time.Since(started).Milliseconds()
	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtPrepareEnd,
		fmt.Sprintf("cold_build clones=%d duration=%dms", len(clones), ms),
		repoID, worktreeID, "", 0, map[string]string{
			"engine":      "redis",
			"source_db":   sourcePrefix,
			"template":    templatePrefix,
			"clones":      strconv.Itoa(len(clones)),
			"fingerprint": key.Fingerprint(),
			"cache_hit":   "false",
			"duration_ms": strconv.FormatInt(ms, 10),
		})
	return Outcome{
		Engine:       d.Engine,
		SourceDB:     sourcePrefix,
		TemplateName: templatePrefix,
		Fingerprint:  key.Fingerprint(),
		CacheHit:     false,
		Clones:       clones,
		watermarks:   watermarks,
	}, nil
}

// redisColdBuildSteps runs the Redis-prefix cold-build populate phase:
// filtered drop of the source prefix, then migrate + seed. Extracted
// verbatim from prepareRedisPrefix's cold-build block.
func redisColdBuildSteps(
	ctx context.Context,
	drv *dbredis.Driver,
	rc *config.RedisConn,
	d config.StoreConfig,
	tplCtx template.Context,
	worktreePath string,
	st *store.Store,
	repoID, worktreeID int64,
	sourcePrefix string,
	inheritedEnv map[string]string,
) error {
	// redisColdBuild: cold-build pre-drop site (see coldbuild_invariant_test).
	// DropPrefixFiltered, NOT DropPrefix: under the main-wt overlay
	// sourcePrefix can prefix every other worktree's
	// `<sourcePrefix><slug>_*` keys. Skip keys containing
	// `_<otherslug>` as a whole token so sibling worktrees'
	// branch-scoped keys survive.
	redisOthers, err := siblingSlugs(ctx, st, repoID, worktreeID)
	if err != nil {
		return err
	}
	keepRedisKey := func(k string) bool { return !nameOwnedByOtherSlug(k, redisOthers) }
	droppedCount, err := drv.DropPrefixFiltered(ctx, sourcePrefix, keepRedisKey)
	if err != nil {
		return fmt.Errorf("redis drop %s*: %w", sourcePrefix, err)
	}
	emitColdBuildDrop(ctx, st, repoID, worktreeID, "redis",
		fmt.Sprintf("%s* (%d)", sourcePrefix, droppedCount))
	// Dump-load: redis dumps are RESP pipe-format files (the same shape
	// `redis-cli --pipe` accepts). The dispatcher picks docker exec /
	// native CLI / wire fallback the same way every other engine does.
	dumps, derr := dumpsReady(d.Dump, worktreePath)
	if derr != nil {
		return derr
	}
	for i, dr := range dumps {
		stepStart := time.Now()
		strategy, lerr := drv.Restore(ctx, rc, sourcePrefix, dr.Path)
		if lerr != nil {
			return fmt.Errorf("load dump %s: %w", dr.Path, lerr)
		}
		emitDumpLoadPhase(ctx, st, repoID, worktreeID, d.Engine, sourcePrefix, dr.Path,
			i, len(dumps), stepStart, string(strategy))
	}
	if d.Migrate != nil {
		if err := runPhase(
			ctx,
			st,
			repoID,
			worktreeID,
			d,
			tplCtx,
			worktreePath,
			sourcePrefix,
			"migrate",
			runner.FromMigrate(*d.Migrate),
			inheritedEnv,
		); err != nil {
			return err
		}
	}
	if d.Seed != nil {
		if err := runPhase(
			ctx,
			st,
			repoID,
			worktreeID,
			d,
			tplCtx,
			worktreePath,
			sourcePrefix,
			"seed",
			runner.FromSeed(*d.Seed),
			inheritedEnv,
		); err != nil {
			return err
		}
	}
	return nil
}

// prepareES brings up a worktree's Elasticsearch / OpenSearch
// indices using the same cache-hit / cold-build flow as MySQL +
// Postgres. The "namespace" for ES is an index-name prefix
// (multiple indices share it); template indices live under a
// fingerprint-keyed prefix so two worktrees with identical inputs
// share the cached set.
//
// On cache hit: clone every `<template-prefix><rest>` →
// `<source-prefix><rest>` via the native `_clone` API (server-side
// file-level copy).
//
// On cache miss: drop the source prefix, run the user's seed step
// (which populates the indices), then `SnapshotCreate` to copy
// `<source-prefix>*` into `<template-prefix>*`, then fan out clones
// into per-worker prefixes.
//
//nolint:funlen // mirrors the linear cache-hit / incremental / cold-build / fanout flow used by every engine; extracting helpers just spreads the same conditions across functions
func prepareES(
	ctx context.Context,
	cfg *config.Config,
	d config.StoreConfig,
	storeID string,
	tplCtx template.Context,
	worktreePath string,
	st *store.Store,
	repoID, worktreeID int64,
	inheritedEnv map[string]string,
	opts RunOptions,
) (Outcome, error) {
	started := time.Now()
	if d.Name == "" {
		return Outcome{}, errors.New("elasticsearch: missing name")
	}
	sourcePrefix, err := template.Render(d.Name, tplCtx)
	if err != nil {
		return Outcome{}, fmt.Errorf("render name: %w", err)
	}
	esConnCfg, err := cfg.Connections.ResolveElasticsearch(d.Connection)
	if err != nil {
		return Outcome{}, err
	}
	if esConnCfg == nil {
		return emitPrepareSkipped(ctx, st, repoID, worktreeID, d.Engine, sourcePrefix,
			"connections.elasticsearch not configured"), nil
	}
	drv, err := dbes.Connect(ctx, *esConnCfg)
	if err != nil {
		return Outcome{}, err
	}

	version, _ := cachedProbe(ctx, "es-version:"+d.Connection, func() (string, error) { return drv.EngineVersion(ctx) })
	if d.Per == config.PerBranch {
		others, err := siblingSlugs(ctx, st, repoID, worktreeID)
		if err != nil {
			return Outcome{}, err
		}
		return runBranchScopedAt(ctx, version, branchScopedArgs{
			cfg:          cfg,
			d:            d,
			storeID:      storeID,
			tplCtx:       tplCtx,
			worktreePath: worktreePath,
			st:           st,
			repoID:       repoID,
			worktreeID:   worktreeID,
			inheritedEnv: inheritedEnv,
			eng: &branchEngine{
				drv:    esNS{d: drv, keep: siblingKeep(others)},
				scope:  scopePrefix,
				engine: "elasticsearch",
			},
			loadDump: func(ctx context.Context, active string, dump dumpFile) error {
				return drv.Restore(ctx, active, dump.Path)
			},
		})
	}
	// Sibling-safe snapshot ops: under the main-wt overlay sourcePrefix is
	// bare and prefixes every sibling worktree's `<sourcePrefix>_<slug>_*`
	// indices. Filter the SOURCE of every capture and the TARGET drop of
	// every restore so cache-hit / incremental / cold-build never pull in
	// or wipe a sibling's data. Template prefixes are hash-derived and
	// never collide, so existence probes stay unfiltered.
	esOthers, err := siblingSlugs(ctx, st, repoID, worktreeID)
	if err != nil {
		return Outcome{}, err
	}
	esKeep := func(n string) bool { return !nameOwnedByOtherSlug(n, esOthers) }
	esRestore := func(ctx context.Context, templatePrefix, target string) error {
		return drv.SnapshotRestoreFiltered(ctx, templatePrefix, target, esKeep)
	}
	esCreate := func(ctx context.Context, src, templatePrefix string) error {
		return drv.SnapshotCreateFiltered(ctx, src, templatePrefix, esKeep)
	}

	key, inputs, err := computeKeyAndVectors(ctx, st, d, worktreePath, version)
	if err != nil {
		return Outcome{}, err
	}
	// ES forbids index names starting with `_`, so we use a
	// dedicated prefix (tm_<fingerprint>_) for the template indices.
	templatePrefix := key.IndexPrefix() + "_"

	// See prepareMySQL's pin comment — same race, same fix.
	unpinTemplate := snapshot.Pin(key.Fingerprint())
	defer unpinTemplate()

	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtPrepareStart,
		fmt.Sprintf("engine=elasticsearch source=%s template=%s", sourcePrefix, templatePrefix),
		repoID, worktreeID, "", 0, map[string]string{
			"engine":      "elasticsearch",
			"source_db":   sourcePrefix,
			"template":    templatePrefix,
			"fingerprint": key.Fingerprint(),
		})

	// Cache hit? Verify by listing indices under the template prefix.
	// ES isolation is prefix-scoped: a cached template "exists" when ANY
	// index carries its prefix, so probe via ListMatching rather than the
	// exact-name IndexExists (which would always miss a prefix template
	// and force a needless cold rebuild on every cross-worktree reuse).
	esTemplateExists := func(ctx context.Context, prefix string) (bool, error) {
		matched, e := drv.ListMatching(ctx, prefix)
		return len(matched) > 0, e
	}
	out, done, flight, err := cacheHitGeneric(
		ctx,
		esTemplateExists,
		esRestore,
		nil,
		d,
		tplCtx,
		worktreePath,
		st,
		repoID,
		worktreeID,
		sourcePrefix,
		key,
		opts.localBudget(),
		started,
	)
	defer flight.finish()
	if done || err != nil {
		return out, err
	}

	ops := incrementalOps{exists: esTemplateExists, snapshotRestore: esRestore, snapshotCreate: esCreate}
	out, done, err = tryIncrementalBuild(ctx, cfg, d, tplCtx, worktreePath, st,
		repoID, worktreeID, sourcePrefix, templatePrefix, version, opts.localBudget(), key, inputs,
		inheritedEnv, started, ops)
	if done || err != nil {
		return out, err
	}

	if err := esColdBuildSteps(
		ctx,
		drv,
		esConnCfg,
		d,
		tplCtx,
		worktreePath,
		st,
		repoID,
		worktreeID,
		sourcePrefix,
		inheritedEnv,
	); err != nil {
		return Outcome{}, err
	}
	clones, watermarks, err := snapshotRecordFanout(ctx, cfg, d, tplCtx, worktreePath, st, repoID, worktreeID,
		sourcePrefix, templatePrefix, version, opts.localBudget(), key, inputs, store.NewAppliedLedger(inputs), ops)
	if err != nil {
		return Outcome{}, fmt.Errorf("elasticsearch cold build: %w", err)
	}

	ms := time.Since(started).Milliseconds()
	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtPrepareEnd,
		fmt.Sprintf("cold_build clones=%d duration=%dms", len(clones), ms),
		repoID, worktreeID, "", 0, map[string]string{
			"engine":      "elasticsearch",
			"source_db":   sourcePrefix,
			"template":    templatePrefix,
			"clones":      strconv.Itoa(len(clones)),
			"fingerprint": key.Fingerprint(),
			"cache_hit":   "false",
			"duration_ms": strconv.FormatInt(ms, 10),
		})
	return Outcome{
		Engine:       d.Engine,
		SourceDB:     sourcePrefix,
		TemplateName: templatePrefix,
		Fingerprint:  key.Fingerprint(),
		CacheHit:     false,
		Clones:       clones,
		watermarks:   watermarks,
	}, nil
}

// prepareS3 prepares the per-worktree S3 bucket.
//
// Two modes, gated by `branch_scoped`:
//   - default (lifecycle-only): EnsureBucket(rendered name). The
//     rendered prefix IS the bucket name (bucket-per-worktree model).
//   - branch_scoped: the bucket's object set is swapped per branch via
//     the engine-agnostic durable-copy lifecycle (runBranchScoped) —
//     each branch keeps its own `tmbs-<hash>` durable bucket, captured
//     on switch-away and restored on switch-back with a server-side
//     whole-bucket copy. This is the S3 analogue of the mysql/postgres
//     branch-scoped durable database.
//
// `dbs3.ValidateBucketName` enforces AWS naming rules (3-63 chars,
// lowercase, dns-safe) on the rendered name before hitting the API so a
// misconfigured template surfaces with a clear treeman-side error, not a
// downstream `InvalidBucketName` from CreateBucket.
func prepareS3(
	ctx context.Context,
	cfg *config.Config,
	d config.StoreConfig,
	storeID string,
	tplCtx template.Context,
	worktreePath string,
	st *store.Store,
	repoID, worktreeID int64,
	inheritedEnv map[string]string,
) (Outcome, error) {
	s3Conn2, err := cfg.Connections.ResolveS3(d.Connection)
	if err != nil {
		return Outcome{}, err
	}
	if s3Conn2 == nil {
		return Outcome{}, errors.New("connections.s3 not configured")
	}
	if d.Name == "" {
		return Outcome{}, errors.New("s3: name required (renders the bucket name)")
	}
	drv, err := dbs3.Connect(ctx, *s3Conn2)
	if err != nil {
		return Outcome{}, err
	}

	if d.Per == config.PerBranch {
		return runBranchScoped(ctx, branchScopedArgs{
			cfg:          cfg,
			d:            d,
			storeID:      storeID,
			tplCtx:       tplCtx,
			worktreePath: worktreePath,
			st:           st,
			repoID:       repoID,
			worktreeID:   worktreeID,
			inheritedEnv: inheritedEnv,
			eng: &branchEngine{
				drv:    s3NS{drv},
				scope:  scopePrefix,
				engine: "s3",
			},
		})
	}

	started := time.Now()
	bucket, err := template.Render(d.Name, tplCtx)
	if err != nil {
		return Outcome{}, fmt.Errorf("render name: %w", err)
	}
	if err := dbs3.ValidateBucketName(bucket); err != nil {
		return Outcome{}, fmt.Errorf("s3: rendered name produced invalid %w (check stores.<id>.name)", err)
	}
	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtPrepareStart,
		"engine=s3 bucket="+bucket,
		repoID, worktreeID, "", 0, map[string]string{
			"engine":    "s3",
			"source_db": bucket,
		})
	if err := drv.EnsureBucket(ctx, bucket); err != nil {
		return Outcome{}, err
	}
	ms := time.Since(started).Milliseconds()
	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtPrepareEnd,
		fmt.Sprintf("s3 bucket=%s duration=%dms", bucket, ms),
		repoID, worktreeID, "", ms, map[string]string{
			"engine":      "s3",
			"source_db":   bucket,
			"duration_ms": strconv.FormatInt(ms, 10),
		})
	return Outcome{Engine: "s3", SourceDB: bucket}, nil
}

// resolveFileClones resolves every clone name to its file path.
func resolveFileClones(names []string, resolve func(string) (string, error)) ([]string, error) {
	out := make([]string, len(names))
	for i, c := range names {
		p, err := resolve(c)
		if err != nil {
			return nil, fmt.Errorf("resolve clone %s: %w", c, err)
		}
		out[i] = p
	}
	return out, nil
}

// prepareFileEngine is the file-backed family's prepare (engine
// "sqlite" / "duckdb"). The "database" is a regular file at the
// rendered `name` path (inside the worktree, or under
// connections.sqlite.base_dir), the template cache is a fingerprint-
// named sibling file, and every snapshot op is a reflink-preferring
// copy. No server, so there's no connection probe and no skip path —
// the family is always wired up.
func prepareFileEngine(
	ctx context.Context,
	cfg *config.Config,
	d config.StoreConfig,
	tplCtx template.Context,
	worktreePath string,
	st *store.Store,
	repoID, worktreeID int64,
	inheritedEnv map[string]string,
	opts RunOptions,
) (Outcome, error) {
	started := time.Now()
	rendered, err := template.Render(d.Name, tplCtx)
	if err != nil {
		return Outcome{}, fmt.Errorf("render name: %w", err)
	}
	sourceFile, err := dbfile.SourcePathFor(cfg, d.Connection, worktreePath, rendered)
	if err != nil {
		return Outcome{}, err
	}
	key, inputs, err := computeKeyAndVectors(ctx, st, d, worktreePath, "")
	if err != nil {
		return Outcome{}, err
	}
	templatePath := dbfile.TemplatePath(sourceFile, key.Fingerprint())

	// See prepareMySQL's pin comment — same race, same fix.
	unpinTemplate := snapshot.Pin(key.Fingerprint())
	defer unpinTemplate()

	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtPrepareStart,
		fmt.Sprintf("engine=%s source=%s template=%s", d.Engine, sourceFile, templatePath),
		repoID, worktreeID, "", 0, map[string]string{
			"engine":      d.Engine,
			"source_db":   sourceFile,
			"template":    templatePath,
			"fingerprint": key.Fingerprint(),
		})

	// The shared cache-hit path resolves clone names with the bare
	// render (they're namespace names for the networked engines); the
	// file family needs them on the family base, so every name that
	// crosses the boundary gets resolved here.
	resolveFile := func(name string) (string, error) {
		if filepath.IsAbs(name) {
			return name, nil
		}
		return dbfile.SourcePathFor(cfg, d.Connection, worktreePath, name)
	}
	fileExists := func(_ context.Context, name string) (bool, error) {
		p, perr := resolveFile(name)
		if perr != nil {
			return false, perr
		}
		return dbfile.Exists(p)
	}
	fileRestore := func(_ context.Context, tmpl, target string) error {
		p, perr := resolveFile(target)
		if perr != nil {
			return perr
		}
		return dbfile.CopyDatabase(tmpl, p)
	}

	out, done, flight, err := cacheHitGeneric(ctx, fileExists, fileRestore, nil, d, tplCtx, worktreePath,
		st, repoID, worktreeID, sourceFile, key, opts.localBudget(), started)
	defer flight.finish()
	if err != nil {
		return out, err
	}
	if done {
		if out.Clones, err = resolveFileClones(out.Clones, resolveFile); err != nil {
			return Outcome{}, err
		}
		return out, nil
	}

	if _, _, err := forgetTemplateBuilt(ctx, st, worktreeID, sourceFile, d.Engine, d.Connection); err != nil {
		return Outcome{}, err
	}
	// Cold build: drop the family, seed the source file, snapshot it.
	if err := fileColdBuildSteps(ctx, d, tplCtx, worktreePath, st, repoID, worktreeID, sourceFile, templatePath, inheritedEnv); err != nil {
		return Outcome{}, err
	}
	fileCreate := func(_ context.Context, src, tmpl string) error { return dbfile.CopyDatabase(src, tmpl) }
	ops := incrementalOps{exists: fileExists, snapshotRestore: fileRestore, snapshotCreate: fileCreate}
	names, watermarks, err := snapshotRecordFanout(ctx, cfg, d, tplCtx, worktreePath, st, repoID, worktreeID,
		sourceFile, templatePath, "", opts.localBudget(), key, inputs, store.NewAppliedLedger(inputs), ops)
	if err != nil {
		return Outcome{}, fmt.Errorf("%s cold build: %w", d.Engine, err)
	}
	clones, err := resolveFileClones(names, resolveFile)
	if err != nil {
		return Outcome{}, err
	}

	ms := time.Since(started).Milliseconds()
	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtPrepareEnd,
		fmt.Sprintf("cold_build clones=%d duration=%dms", len(clones), ms),
		repoID, worktreeID, "", 0, map[string]string{
			"engine":      d.Engine,
			"source_db":   sourceFile,
			"template":    templatePath,
			"clones":      strconv.Itoa(len(clones)),
			"fingerprint": key.Fingerprint(),
			"cache_hit":   "false",
			"duration_ms": strconv.FormatInt(ms, 10),
		})
	return Outcome{
		Engine:       d.Engine,
		SourceDB:     sourceFile,
		TemplateName: templatePath,
		Fingerprint:  key.Fingerprint(),
		CacheHit:     false,
		Clones:       clones,
		watermarks:   watermarks,
	}, nil
}

// fileColdBuildSteps rebuilds the source database file from scratch:
// drop the whole family (source + template + clones), then seed —
// binary dump files are copied in as the base database, .sql dumps
// execute against it in list order (a .sql dump with no preceding
// binary seeds an empty sqlite database) — then migrate + seed runner
// phases, with {name} resolving to the file path.
func fileColdBuildSteps(
	ctx context.Context,
	d config.StoreConfig,
	tplCtx template.Context,
	worktreePath string,
	st *store.Store,
	repoID, worktreeID int64,
	sourceFile, templatePath string,
	inheritedEnv map[string]string,
) error {
	dropped, err := dbfile.RemoveDatabase(sourceFile)
	if err != nil {
		return err
	}
	if t, terr := dbfile.RemoveDatabase(templatePath); terr == nil {
		dropped = append(dropped, t...)
	}
	if cfgLikeClones, cerr := dbfile.CloneSiblings(filepath.Dir(sourceFile), filepath.Base(sourceFile)); cerr == nil {
		for _, s := range cfgLikeClones {
			if r, rerr := dbfile.RemoveDatabase(s); rerr == nil {
				dropped = append(dropped, r...)
			}
		}
	}
	emitColdBuildDrop(ctx, st, repoID, worktreeID, d.Engine,
		fmt.Sprintf("%s (%d files)", sourceFile, len(dropped)))
	dumps, err := dumpsReady(d.Dump, worktreePath)
	if err != nil {
		return err
	}
	for i, dr := range dumps {
		stepStart := time.Now()
		var strategy string
		if strings.HasSuffix(strings.ToLower(dr.Path), ".sql") {
			if err := dbfile.ApplySQLDump(ctx, sourceFile, dr.Path); err != nil {
				return fmt.Errorf("load dump %s: %w", dr.Path, err)
			}
			strategy = "sql-apply"
		} else {
			if err := dbfile.CopyDatabase(dr.Path, sourceFile); err != nil {
				return fmt.Errorf("load dump %s: %w", dr.Path, err)
			}
			strategy = "file-copy"
		}
		emitDumpLoadPhase(ctx, st, repoID, worktreeID, d.Engine, sourceFile, dr.Path,
			i, len(dumps), stepStart, strategy)
	}
	if d.Migrate != nil {
		if err := runPhase(ctx, st, repoID, worktreeID, d, tplCtx, worktreePath,
			sourceFile, "migrate", runner.FromMigrate(*d.Migrate), inheritedEnv); err != nil {
			return err
		}
	}
	if d.Seed != nil {
		if err := runPhase(ctx, st, repoID, worktreeID, d, tplCtx, worktreePath,
			sourceFile, "seed", runner.FromSeed(*d.Seed), inheritedEnv); err != nil {
			return err
		}
	}
	return nil
}

// esColdBuildSteps runs the Elasticsearch cold-build populate phase:
// filtered drop of the source-prefix indices, optionally bulk-load a
// dump NDJSON, then run migrate and seed. Extracted verbatim from
// prepareES's cold-build block.
func esColdBuildSteps(
	ctx context.Context,
	drv *dbes.Driver,
	ec *config.EsConn,
	d config.StoreConfig,
	tplCtx template.Context,
	worktreePath string,
	st *store.Store,
	repoID, worktreeID int64,
	sourcePrefix string,
	inheritedEnv map[string]string,
) error {
	// esColdBuild: cold-build pre-drop site (see coldbuild_invariant_test).
	// Drop, optionally bulk-load a dump NDJSON, run seed, snapshot, fanout.
	//
	// DropMatchingFiltered, NOT DropMatching: under the main-wt
	// overlay sourcePrefix can prefix every other worktree's
	// `<sourcePrefix>_<slug>_*` indices. Skip names containing
	// `_<otherslug>` as a whole token so sibling worktrees'
	// branch-scoped indices survive.
	others, err := siblingSlugs(ctx, st, repoID, worktreeID)
	if err != nil {
		return err
	}
	keep := func(n string) bool { return !nameOwnedByOtherSlug(n, others) }
	dropped, err := drv.DropMatchingFiltered(ctx, sourcePrefix, keep)
	if err != nil {
		return fmt.Errorf("es drop %s*: %w", sourcePrefix, err)
	}
	emitColdBuildDrop(ctx, st, repoID, worktreeID, "elasticsearch",
		fmt.Sprintf("%s* (%d)", sourcePrefix, len(dropped)))
	dumps, err := dumpsReady(d.Dump, worktreePath)
	if err != nil {
		return err
	}
	for i, dr := range dumps {
		stepStart := time.Now()
		strategy, rerr := drv.DispatchRestore(ctx, ec, sourcePrefix, dr.Path)
		if rerr != nil {
			return fmt.Errorf("es restore %s: %w", dr.Path, rerr)
		}
		emitDumpLoadPhase(ctx, st, repoID, worktreeID, d.Engine, sourcePrefix, dr.Path,
			i, len(dumps), stepStart, string(strategy))
	}
	if d.Migrate != nil {
		if err := runPhase(
			ctx,
			st,
			repoID,
			worktreeID,
			d,
			tplCtx,
			worktreePath,
			sourcePrefix,
			"migrate",
			runner.FromMigrate(*d.Migrate),
			inheritedEnv,
		); err != nil {
			return err
		}
	}
	if d.Seed != nil {
		if err := runPhase(
			ctx,
			st,
			repoID,
			worktreeID,
			d,
			tplCtx,
			worktreePath,
			sourcePrefix,
			"seed",
			runner.FromSeed(*d.Seed),
			inheritedEnv,
		); err != nil {
			return err
		}
	}
	return nil
}

// computeSnapshotKey hashes every input the snapshot fingerprint
// depends on (migration files, dump file, lockfile contents) and
// returns the canonical Key + the engine version it was built
// against. Pure helper — no engine I/O — so MySQL + Postgres share
// one path through the hashing primitives instead of duplicating
// the field assembly twice.
// computeSnapshotKey builds the content-addressed cache key for one
// database. It deliberately takes no source-DB name: the template's
// content depends only on the engine, version, and the hashed inputs
// (migrations, dumps, commands) — not the name it's restored into. See
// snapshot.FormatVersion v5.
// inputWalk is one stores.<id>.inputs[] glob's expansion: the matched
// absolute paths plus their per-file content hashes, from one batched
// stat-gated cache round-trip. The snapshot key's per-glob folds and
// the ancestor vectors both derive from it, so the glob walk runs once
// per prepare, not once per consumer.
type inputWalk struct {
	glob      string
	hashByAbs map[string]string
}

func walkInputs(ctx context.Context, st *store.Store, d config.StoreConfig, worktreePath string) ([]inputWalk, error) {
	if st == nil {
		return nil, nil
	}
	var walks []inputWalk
	for _, in := range d.Inputs {
		matches, err := doublestar.FilepathGlob(filepath.Join(worktreePath, in.Glob))
		if err != nil {
			return nil, fmt.Errorf("expand input glob %q: %w", in.Glob, err)
		}
		if len(matches) == 0 {
			continue
		}
		hashByAbs, err := st.BatchHashedFiles(ctx, matches)
		if err != nil {
			return nil, fmt.Errorf("hash the %d files of input glob %q: %w", len(matches), in.Glob, err)
		}
		walks = append(walks, inputWalk{glob: in.Glob, hashByAbs: hashByAbs})
	}
	return walks, nil
}

// computeKeyAndVectors is the single-walk form of computeSnapshotKey +
// computeInputVectors: one expansion + one BatchHashedFiles round-trip
// per glob feeds both the snapshot key and the ancestor vectors (the
// two previously re-walked and re-hashed the exact same files).
func computeKeyAndVectors(
	ctx context.Context,
	st *store.Store,
	d config.StoreConfig,
	worktreePath, engineVersion string,
) (snapshot.Key, map[string]store.InputVector, error) {
	walks, err := walkInputs(ctx, st, d, worktreePath)
	if err != nil {
		return snapshot.Key{}, nil, err
	}
	key, err := keyFromWalks(ctx, st, walks, d, worktreePath, engineVersion)
	if err != nil {
		return snapshot.Key{}, nil, err
	}
	return key, vectorsFromWalks(worktreePath, walks), nil
}

func computeSnapshotKey(
	ctx context.Context,
	st *store.Store,
	d config.StoreConfig,
	worktreePath, engineVersion string,
) (snapshot.Key, error) {
	walks, err := walkInputs(ctx, st, d, worktreePath)
	if err != nil {
		return snapshot.Key{}, err
	}
	return keyFromWalks(ctx, st, walks, d, worktreePath, engineVersion)
}

// keyFromWalks builds the canonical Key from a completed input walk.
func keyFromWalks(
	ctx context.Context,
	st *store.Store,
	walks []inputWalk,
	d config.StoreConfig,
	worktreePath, engineVersion string,
) (snapshot.Key, error) {
	// 1. Fold each glob's per-file hashes into one entry, keyed by the
	//    glob so the user can tell from the SQLite row what changed.
	//    Files are keyed by worktree-relative path: unique within the
	//    glob, and identical across worktrees so templates stay shared.
	inputHashes := map[string]string{}
	for _, w := range walks {
		relHash := make(map[string]string, len(w.hashByAbs))
		for abs, h := range w.hashByAbs {
			rel, err := filepath.Rel(worktreePath, abs)
			if err != nil {
				rel = abs
			}
			relHash[filepath.ToSlash(rel)] = h
		}
		var sb strings.Builder
		for _, k := range sortedKeys(relHash) {
			sb.WriteString(k + ":" + relHash[k] + "\n")
		}
		inputHashes[w.glob] = sb.String()
	}

	// 2. Hash every dump file in declared ORDER and fold them into a
	//    single DumpHashHex. Order matters: two dumps in different
	//    sequence can produce different DB state. A single dump's hash
	//    is the file's own hash.
	dumpHash := ""
	if len(d.Dump) > 0 {
		absPaths := make([]string, 0, len(d.Dump))
		for _, dn := range d.Dump {
			absPaths = append(absPaths, filepath.Join(worktreePath, dn.Path))
		}
		hashes, err := snapshot.LockfileHashesForWithCache(ctx, st, absPaths)
		if err != nil {
			return snapshot.Key{}, fmt.Errorf("hash the dump files of %s: %w", d.Engine, err)
		}
		if len(d.Dump) == 1 {
			dumpHash = hashes[absPaths[0]]
		} else {
			h := blake3.New(32, nil)
			for i, dn := range d.Dump {
				// Encode the user-declared (repo-relative) path so
				// duplicate basenames in different subdirs don't
				// collide, and so the worktree absolute path doesn't
				// leak into the hash (which would break cross-
				// worktree reuse — see snapshot.FormatVersion v5).
				_, _ = h.Write([]byte(dn.Path))
				_, _ = h.Write([]byte{0})
				_, _ = h.Write([]byte(hashes[absPaths[i]]))
				_, _ = h.Write([]byte{0})
			}
			dumpHash = hex.EncodeToString(h.Sum(nil))
		}
	}

	// 3. Hash the migrate + seed run-strings + env maps. Changing
	// what the user told us to run is itself an input change.
	cmdHash := commandsHash(d)

	// Stash command hash + dump hash in lockfileHashes (the snapshot
	// Key already has a string-map field for ancillary inputs).
	if cmdHash != "" {
		inputHashes["__commands__"] = cmdHash
	}
	return snapshot.New(d.Engine, engineVersion, d.Connection, "", "", dumpHash, inputHashes), nil
}

// FingerprintReport is what InspectFingerprint surfaces to callers
// (notably the MCP inputs_fingerprint tool) — the current fingerprint
// for one configured database, the inputs that fed it, and whether
// a matching cached snapshot exists on disk.
type FingerprintReport struct {
	Engine            string                `json:"engine"`
	EngineVersion     string                `json:"engine_version"`
	SourceDB          string                `json:"source_db"`
	TemplateName      string                `json:"template_name"`
	Fingerprint       string                `json:"fingerprint"`
	DumpHash          string                `json:"dump_hash,omitempty"`
	InputHashes       map[string]string     `json:"input_hashes"`
	CommandsHash      string                `json:"commands_hash,omitempty"`
	CachedSnapshot    *store.SnapshotRecord `json:"cached_snapshot,omitempty"`
	CacheHitAvailable bool                  `json:"cache_hit_available"`
	Error             string                `json:"error,omitempty"`
}

// InspectFingerprint computes the snapshot fingerprint for one
// configured database without doing any cold-build work — pure read
// path. Used by the MCP `inputs_fingerprint` tool so agents can
// answer "why did this prepare cold-build instead of hitting cache?"
// without rummaging through every input file by hand.
//
// engineVersion is supplied by the caller because probing it requires
// engine I/O, which is the MCP tool's responsibility (not this
// pure-CPU helper's). Pass an empty string if you only need a
// preview — the returned fingerprint won't match the cached one
// (engine version is mixed into the hash) but the per-input hashes
// will be accurate.
func InspectFingerprint(
	ctx context.Context,
	st *store.Store,
	d config.StoreConfig,
	worktreePath, sourceDB, engineVersion string,
) FingerprintReport {
	key, err := computeSnapshotKey(ctx, st, d, worktreePath, engineVersion)
	if err != nil {
		return FingerprintReport{Engine: d.Engine, EngineVersion: engineVersion, SourceDB: sourceDB, Error: err.Error()}
	}
	rep := FingerprintReport{
		Engine:        d.Engine,
		EngineVersion: engineVersion,
		SourceDB:      sourceDB,
		TemplateName:  key.TemplateName(),
		Fingerprint:   key.Fingerprint(),
		DumpHash:      key.DumpHashHex,
		InputHashes:   map[string]string{},
	}
	for k, v := range key.LockfileHashes {
		if k == "__commands__" {
			rep.CommandsHash = v
			continue
		}
		rep.InputHashes[k] = v
	}
	if st != nil {
		rec, err := st.LookupSnapshot(ctx, key.Fingerprint())
		if err != nil {
			rep.Error = fmt.Sprintf("look up the cached snapshot %s: %v", key.Fingerprint(), err)
			return rep
		}
		if rec != nil {
			rep.CachedSnapshot = rec
			rep.CacheHitAvailable = true
		}
	}
	return rep
}

// vectorsFromWalks renders the ancestor vectors (the per-input ordered
// file vectors stored alongside a snapshot so FindAncestorSnapshot can
// detect a content-prefix ancestor) from a completed input walk: each
// `stores.<id>.inputs[]` glob contributes one vector of repo-relative
// paths with per-file content hashes (keyed by absolute path so
// duplicate basenames in different subdirs don't collide). Empty or
// missing globs contribute no entry.
func vectorsFromWalks(worktreePath string, walks []inputWalk) map[string]store.InputVector {
	out := map[string]store.InputVector{}
	for _, w := range walks {
		vec := make(store.InputVector, 0, len(w.hashByAbs))
		for abs, h := range w.hashByAbs {
			rel, relErr := filepath.Rel(worktreePath, abs)
			if relErr != nil {
				rel = filepath.Base(abs)
			}
			vec = append(vec, store.FileHash{Path: rel, Hash: h})
		}
		sort.Slice(vec, func(i, j int) bool { return vec[i].Path < vec[j].Path })
		out[w.glob] = vec
	}
	return out
}

// commandsHash digests the user-declared migrate/seed run strings
// and env maps. If the user changes what gets run, the fingerprint
// flips — even when the input files themselves don't change.
func commandsHash(d config.StoreConfig) string {
	parts := []string{}
	if d.Migrate != nil {
		parts = append(parts, "migrate.run="+d.Migrate.Run)
		for _, k := range sortedKeys(d.Migrate.Env) {
			parts = append(parts, "migrate.env."+k+"="+d.Migrate.Env[k])
		}
	}
	if d.Seed != nil {
		parts = append(parts, "seed.run="+d.Seed.Run)
		for _, k := range sortedKeys(d.Seed.Env) {
			parts = append(parts, "seed.env."+k+"="+d.Seed.Env[k])
		}
	}
	// Rollback is deliberately NOT folded in: it affects only the build
	// *transformation* (how an edited template is rebuilt), never the
	// template's content or which migrations `migrate` applies. Folding
	// it would force needless rebuilds on a rollback-config change and,
	// worse, break rollback-ancestor matching the first time a user adds
	// a `rollback:` block (every prior template would carry a different
	// commands hash). Templates built with the same migrate+seed are
	// valid rollback ancestors regardless of rollback config.
	if len(parts) == 0 {
		return ""
	}
	h := blake3.New(32, nil)
	for _, p := range parts {
		_, _ = h.Write([]byte(p))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// sortedKeys returns the keys of `m` in sorted order.
func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ── Template-cache design notes ─────────────────────────────────
//
// MySQL and Postgres prepare paths follow a "EnsureTemplate then
// parallel FanoutClones" shape:
//
//   1. Hash every input that affects schema/data into a Key
//      (see computeSnapshotKey above).
//   2. Look up the Key in the SQLite snapshots table. If the engine
//      still has a matching template database alive, skip step 3.
//   3. Cold build: drop+recreate source, load dump, run migrations,
//      `SnapshotCreate(source, templateName)` to rename/copy the
//      populated state to a deterministic template-DB name keyed
//      off the fingerprint.
//   4. `fanOutClones` opens N parallel connections and restores
//      the template into each per-worker clone DB.
//
// Mongo / Redis / Elasticsearch don't yet have steps 2-3: each
// prepare just drops the per-worktree namespace and lets the app
// populate it on first write. To bring them up to MySQL/Postgres
// parity we need three primitives per engine:
//
//   • Dump(ctx, sourceNs, dumpPath) error
//     A way to serialise the populated state to disk under
//     treeman's snapshot cache dir, OR an in-engine "rename to
//     template name" primitive equivalent to MySQL's RENAME TABLE
//     dance + Postgres's CREATE DATABASE … TEMPLATE.
//   • EnsureTemplate(ctx, templateName, build func()) error
//     Build the template once; subsequent prepares find it ready.
//   • Clone(ctx, templateName, cloneName) error
//     Fast copy from template → per-worktree namespace. For ES this
//     is `POST /<template>/_clone/<clone>` (with a read-only flip
//     on the source). For Mongo it's mongodump|mongorestore or a
//     filesystem copy of the WiredTiger files. For Redis it's
//     `DEBUG RELOAD` against a per-worker DB index, or per-key
//     DUMP/RESTORE.
//
// All three engines also need a seed mechanism to populate the
// template the first time (postcreate hooks already serve this,
// but they fire per-worktree, not per-fingerprint). A future
// `stores.<id>.seed:` field could capture the one-time bootstrap
// command — runs once into the template, never per worktree.
//

// resolveCloneNames renders the names of the store's worker copies:
// workers.name with `{name}` the store's rendered name source and
// `{n}` each worker number.
func resolveCloneNames(w *config.WorkersSpec, source string, tplCtx template.Context, repoRoot string) ([]string, error) {
	n := WorkerCount(w, repoRoot)
	if n == 0 {
		return nil, nil
	}
	named := tplCtx.WithName(source)
	out := make([]string, 0, n)
	for i := uint32(1); i <= n; i++ {
		name, err := template.Render(w.Name, named.WithN(int(i)))
		if err != nil {
			return nil, fmt.Errorf("render workers.name %q: %w", w.Name, err)
		}
		out = append(out, name)
	}
	return out, nil
}

// WorkerCount is the number of test-clone worker copies w pre-warms
// for the repo at repoRoot: its fixed count, or `auto` detected from
// the project's test framework, capped at MaxTestClones. 0 when w is
// nil or pre-warming is disabled.
func WorkerCount(w *config.WorkersSpec, repoRoot string) uint32 {
	if w == nil {
		return 0
	}
	if !w.Count.Auto {
		return w.Count.Fixed
	}
	n := test_framework.DetectedCloneCount(repoRoot)
	if n == 0 {
		n = test_framework.NumCPUs()
	}
	return min(n, config.MaxTestClones)
}

// TeardownDatabases drops the worktree's namespaces (DropDatabases)
// and, with a worktree id, records the outcome on the worktree row
// (RecordTeardownOutcome).
func TeardownDatabases(
	ctx context.Context,
	cfg *config.Config,
	sl string,
	repoID, worktreeID int64,
	st *store.Store,
	slots *CloneSlots,
) error {
	err := DropDatabases(ctx, cfg, sl, repoID, worktreeID, st, slots)
	if worktreeID <= 0 {
		return err
	}
	return errors.Join(err, RecordTeardownOutcome(ctx, st, worktreeID, err))
}

// DropDatabases drops every per-worktree namespace declared by
// cfg.Stores and returns every engine's failure, joined in StoreIDs
// order. A store a private server serves has nothing on the shared
// server, so it is not connected to at all; its private server is
// retired. One engine failing doesn't stop the others: a missing redis
// must not block dropping mysql. It leaves the worktree row's
// teardown outcome to the caller.
//
// Engines tear down in parallel: each one drives a different driver
// (mysql + mongo + redis + ES) so there's no shared connection pool
// to contend on, and a slow ES delete-by-prefix shouldn't gate the
// fast mysql DROP DATABASE.
func DropDatabases(
	ctx context.Context,
	cfg *config.Config,
	sl string,
	repoID, worktreeID int64,
	st *store.Store,
	slots *CloneSlots,
) error {
	tplCtx := template.FromSlug(slug.Slug{Value: sl, Source: slug.SourceTicket}, cfg.RedisDBRange())
	if worktreeID > 0 {
		if err := retireWorktreeEphemerals(ctx, st, worktreeID); err != nil {
			return err
		}
	}
	wtPath, err := teardownWorktreePath(ctx, st, worktreeID)
	if err != nil {
		return fmt.Errorf("teardown slug %s: %w", sl, err)
	}
	linked, err := privateStoresLinked(ctx, cfg, st, worktreeID)
	if err != nil {
		return fmt.Errorf("teardown slug %s: %w", sl, err)
	}

	ids := cfg.StoreIDs()
	errs := make([]error, len(ids))
	var wg sync.WaitGroup
	for i, id := range ids {
		d := cfg.Stores[id]
		if servedPrivately(linked, d) {
			continue
		}
		wg.Go(func() {
			err := teardownOne(ctx, cfg, d, tplCtx, sl, repoID, worktreeID, wtPath, st, slots)
			if err == nil {
				return
			}
			_ = st.WriteEvent(ctx, store.LevelWarn, store.EvtDBTeardownError,
				err.Error(), repoID, worktreeID, "", 0, nil)
			errs[i] = fmt.Errorf("teardown %s store %s (slug %s): %w", d.Engine, id, sl, err)
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// RecordTeardownOutcome stores a worktree's teardown result on its row.
// A failure is kept as its teardown_error, and the daemon retries it
// after the row is marked deleted. The worktree's active-branch markers
// stay, so the retry still captures each branch_scoped namespace into
// its durable before dropping it. A success clears the error and every
// marker, including markers for stores since removed from config, so
// a worktree re-created at the same path starts clean.
func RecordTeardownOutcome(ctx context.Context, st *store.Store, worktreeID int64, teardownErr error) error {
	if teardownErr != nil {
		if err := st.SetTeardownError(ctx, worktreeID, teardownErr.Error()); err != nil {
			return fmt.Errorf("record teardown error for worktree %d: %w", worktreeID, err)
		}
		return nil
	}
	if err := st.ClearActiveBranchesForWorktree(ctx, worktreeID); err != nil {
		return fmt.Errorf("clear active-branch markers for worktree %d: %w", worktreeID, err)
	}
	if err := st.ClearTeardownError(ctx, worktreeID); err != nil {
		return fmt.Errorf("clear teardown error for worktree %d: %w", worktreeID, err)
	}
	return nil
}

// connPool holds one connect outcome per (engine family, connection
// name) for batch teardowns: dialing per database means N x engines
// full connect + ping + container-resolve handshakes, which dominates
// a main-wt purge over long branch history (#88). A failed connect is
// kept too, so an engine that is down is dialled once per batch and
// every later database on it fails with that same error (#271). Named
// blocks dial separately from the singular default (#44).
type connPool map[teardownConnKey]pooledConn

type teardownConnKey struct {
	fam  engine.Family
	name string
}

type pooledConn struct {
	conn engine_conn.Conn
	err  error
}

func (p connPool) get(
	ctx context.Context,
	cfg *config.Config,
	fam engine.Family,
	name string,
	connect connectFunc,
) (engine_conn.Conn, error) {
	key := teardownConnKey{fam, name}
	if c, ok := p[key]; ok {
		return c.conn, c.err
	}
	conn, _, err := connect(ctx, cfg, fam, name)
	if err != nil {
		p[key] = pooledConn{err: err}
		return nil, err
	}
	p[key] = pooledConn{conn: conn}
	return conn, nil
}

func (p connPool) closeAll() {
	for _, c := range p {
		if c.conn != nil {
			_ = c.conn.Close()
		}
	}
}

func teardownWorktreePath(ctx context.Context, st *store.Store, worktreeID int64) (string, error) {
	if worktreeID == 0 {
		return "", nil
	}
	p, err := st.WorktreePathByID(ctx, worktreeID)
	if err != nil {
		return "", fmt.Errorf("look up the path of worktree %d: %w", worktreeID, err)
	}
	return p, nil
}

type connectFunc func(context.Context, *config.Config, engine.Family, string) (engine_conn.Conn, bool, error)

type batchTeardown struct {
	cfg                *config.Config
	repoID, worktreeID int64
	wtPath             string
	st                 *store.Store
	connect            connectFunc
	slots              *CloneSlots
	pool               connPool
}

type batchSlug struct {
	slug, desc string
}

func newBatchTeardown(
	cfg *config.Config,
	repoID, worktreeID int64,
	wtPath string,
	st *store.Store,
	connect connectFunc,
	slots *CloneSlots,
) *batchTeardown {
	return &batchTeardown{
		cfg: cfg, repoID: repoID, worktreeID: worktreeID, wtPath: wtPath,
		st: st, connect: connect, slots: slots, pool: connPool{},
	}
}

func (b *batchTeardown) run(ctx context.Context, targets []batchSlug) (int, error) {
	defer b.pool.closeAll()
	purged := 0
	var errs []error
	for _, t := range targets {
		if err := b.slug(ctx, t.slug); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", t.desc, err))
			continue
		}
		purged++
	}
	return purged, errors.Join(errs...)
}

func (b *batchTeardown) slug(ctx context.Context, sl string) error {
	tplCtx := template.FromSlug(slug.Slug{Value: sl, Source: slug.SourceTicket}, b.cfg.RedisDBRange())
	var errs []error
	for _, id := range b.cfg.StoreIDs() {
		d := b.cfg.Stores[id]
		if err := b.database(ctx, d, sl, tplCtx); err != nil {
			errs = append(errs, fmt.Errorf("stores.%s (%s): %w", id, d.Engine, err))
		}
	}
	return errors.Join(errs...)
}

func (b *batchTeardown) database(ctx context.Context, d config.StoreConfig, sl string, tplCtx template.Context) error {
	if d.Per == config.PerBranch {
		return teardownBranchScoped(ctx, b.cfg, d, slug.Slug{Value: sl}, b.repoID, b.worktreeID, b.st)
	}
	fam, ok := engine.Canonical(d.Engine)
	if !ok || !engine_conn.Configured(b.cfg, fam, d.Connection) {
		return nil
	}
	target, err := teardownTarget(b.cfg, b.wtPath, d, fam, tplCtx)
	if err != nil {
		return err
	}
	conn, err := b.pool.get(ctx, b.cfg, fam, d.Connection, b.connect)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	admit := teardownAdmission(b.slots, conn, fam, d)
	return teardownGeneric(ctx, string(fam), target, sl, b.repoID, b.worktreeID, b.st,
		func(ctx context.Context, t string) (int, error) {
			return dropOwned(ctx, conn, b.st, store.CloneOwner{Engine: fam, Connection: d.Connection, Source: t}, admit)
		})
}

func teardownOne(
	ctx context.Context,
	cfg *config.Config,
	d config.StoreConfig,
	tplCtx template.Context,
	sl string,
	repoID, worktreeID int64,
	wtPath string,
	st *store.Store,
	slots *CloneSlots,
) error {
	// per-branch stores tear down through the engine-agnostic
	// swap layer: capture the current branch into its durable copy,
	// drop the active namespace, keep the per-branch durable copies.
	if d.Per == config.PerBranch {
		return teardownBranchScoped(ctx, cfg, d, slug.Slug{Value: sl}, repoID, worktreeID, st)
	}
	fam, ok := engine.Canonical(d.Engine)
	if !ok {
		// Unknown engine — log + event so a typo'd `engine: postgress`
		// doesn't turn worktree teardown into a silent no-op (same
		// shape as the cold-build sibling-wipe that originally hid in
		// the event log).
		_ = st.WriteEvent(ctx, store.LevelWarn, store.EvtDBTeardownSkip,
			fmt.Sprintf("teardown skipped: unknown engine %q (allowed: %s)", d.Engine, engine.KnownList()),
			repoID, worktreeID, "", 0, map[string]any{
				"engine": d.Engine, "slug": sl,
			})
		return nil
	}
	// Engine isn't wired up — nothing was ever created. Silent skip,
	// matching the prepare side.
	if !engine_conn.Configured(cfg, fam, d.Connection) {
		return nil
	}
	target, err := teardownTarget(cfg, wtPath, d, fam, tplCtx)
	if err != nil {
		return err
	}
	conn, _, err := engine_conn.Connect(ctx, cfg, fam, d.Connection)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	admit := teardownAdmission(slots, conn, fam, d)
	return teardownGeneric(ctx, string(fam), target, sl, repoID, worktreeID, st,
		func(ctx context.Context, t string) (int, error) {
			return dropOwned(ctx, conn, st, store.CloneOwner{Engine: fam, Connection: d.Connection, Source: t}, admit)
		})
}

// teardownGeneric drops the already-rendered per-worktree `target`
// (database name or key/index prefix) via `drop` and writes the `db_drop`
// event — the shared tail of teardownOne, kept separate so the event
// shape lives in one place.
func teardownGeneric(
	ctx context.Context,
	engineLabel, target, sl string,
	repoID, worktreeID int64,
	st *store.Store,
	drop func(context.Context, string) (int, error),
) error {
	count, err := drop(ctx, target)
	if err != nil {
		return err
	}
	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtDBDrop,
		fmt.Sprintf("%s: %s (%d)", engineLabel, target, count),
		repoID, worktreeID, "", 0, map[string]any{
			"engine": engineLabel, "slug": sl, "target": target, "count": count,
		})
	return nil
}
