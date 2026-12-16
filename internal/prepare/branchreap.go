package prepare

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/gitcmd"
	"github.com/stubbedev/treeman/internal/store"
)

// ReapBranchDurables drops every branch_scoped durable copy belonging to
// `branch` across all of the repo's worktrees. The daemon calls it right
// after it prunes a now-deleted local branch (upstream gone + provably
// merged), so a branch's preserved per-branch databases don't outlive the
// branch.
//
// Because the branch name is known at call time, the durable name is computed
// FORWARD via durable(active, branch) — no reverse lookup of the one-way hash,
// no bookkeeping table. Each (worktree, branch_scoped db) pair yields one
// candidate durable; the existence gate means worktrees that never held the
// branch are silently skipped.
//
// Only the durable copy is ever touched, never the active namespace a live
// worktree connects to. So a mis-rendered active namespace can at worst leave
// a durable un-reaped (a leak) — it can never drop live data.
func ReapBranchDurables(ctx context.Context, cfg *config.Config, st *store.Store, repoID int64, branch string) {
	if branch == "" {
		return
	}
	ReapBranchDurablesMany(ctx, cfg, st, repoID, []string{branch})
}

// ReapBranchDurablesMany is the batched form of ReapBranchDurables:
// a mass prune of P branches costs ONE worktree listing, ONE
// main-worktree overlay, and ONE engine connect per branch_scoped
// database — the per-branch shape paid P listings and P connects, and
// PxDxW serial catalog probes either way. Drops, row deletions and
// branch_reap events are identical to calling the single-branch
// reaper P times (#72).
func ReapBranchDurablesMany(ctx context.Context, cfg *config.Config, st *store.Store, repoID int64, branches []string) {
	filtered := make([]string, 0, len(branches))
	for _, b := range branches {
		if b != "" {
			filtered = append(filtered, b)
		}
	}
	if len(filtered) == 0 {
		return
	}
	worktrees, err := st.ListWorktreesForRepo(ctx, repoID)
	if err != nil {
		slog.Warn("reap durables: list worktrees", "repo_id", repoID, "err", err)
		return
	}
	if len(worktrees) == 0 {
		return
	}

	// The main worktree renders its active namespace from the main_worktree
	// overlay (bare, slug-free names); linked worktrees use the base
	// templates. Build the overlaid view once on a shallow copy so the
	// caller's cfg.Databases is left untouched (the overlay reslices into a
	// fresh backing array).
	mainCfg := *cfg
	config.ApplyMainWorktreeOverlay(&mainCfg)

	for i, d := range cfg.Databases {
		if !d.BranchScoped {
			continue
		}
		scope, _, ok := branchScopeFor(d.Engine)
		if !ok {
			continue
		}
		// Reap only touches hash-derived durable namespaces, which never
		// collide with a sibling's prefix — no sibling filter needed.
		eng, closeEng, err := connectBranchEngine(ctx, cfg, st, d.Engine, d.Connection, nil, d.PhysicalCloneMinBytes)
		if err != nil {
			slog.Warn("reap durables: connect engine", "engine", d.Engine, "err", err)
			closeEng()
			continue
		}
		if eng == nil {
			closeEng()
			continue
		}
		targets := make([]reapTarget, 0, len(worktrees))
		for _, wt := range worktrees {
			dbForWt := d
			if wt.IsMain && i < len(mainCfg.Databases) {
				dbForWt = mainCfg.Databases[i]
			}
			active, err := activeNamespace(dbForWt, scope, wt.Slug, cfg.RedisDBRange())
			if err != nil {
				continue
			}
			targets = append(targets, reapTarget{wtID: wt.ID, active: active})
		}
		reapViaEngine(ctx, eng, st, repoID, targets, filtered)
		closeEng()
	}
}

// reapTarget pairs a worktree row id with the active namespace name
// rendered for it under one branch_scoped database.
type reapTarget struct {
	wtID   int64
	active string
}

// reapViaEngine probes and drops every (target x branch) durable pair
// through one already-connected engine, writing the row deletion + the
// branch_reap event per drop. Shared by the single-branch and batched
// reapers so their observable behavior cannot drift.
func reapViaEngine(
	ctx context.Context,
	eng *branchEngine,
	st *store.Store,
	repoID int64,
	targets []reapTarget,
	branches []string,
) {
	for _, tgt := range targets {
		for _, branch := range branches {
			dur := eng.durable(tgt.active, branch)
			exists, err := eng.drv.Exists(ctx, dur)
			if err != nil {
				slog.Warn("reap durables: probe", "engine", eng.engine, "durable", dur, "err", err)
				continue
			}
			if !exists {
				continue
			}
			if err := eng.drv.DropDurable(ctx, dur); err != nil {
				slog.Warn("reap durables: drop", "engine", eng.engine,
					"durable", dur, "branch", branch, "err", err)
				continue
			}
			if err := st.DeleteBranchDurable(ctx, repoID, dur); err != nil {
				slog.Warn("reap durables: forget dropped durable", "engine", eng.engine,
					"durable", dur, "branch", branch, "err", err)
			}
			_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtBranchReap,
				fmt.Sprintf("%s: dropped durable for deleted branch %q (active=%s)", eng.engine, branch, tgt.active),
				repoID, tgt.wtID, "", 0, map[string]string{
					"engine":  eng.engine,
					"branch":  branch,
					"durable": dur,
					"active":  tgt.active,
				})
		}
	}
}

// ReapOrphanDurables drops every TRACKED branch_scoped durable whose branch no
// longer exists as a local git ref, and removes its tracking row. It is the
// catch-all that ReapBranchDurables structurally can't be: that reaper
// forward-computes one just-deleted branch's durable name across LIVE
// worktrees, so it misses durables left by a removed worktree or a branch
// deleted out-of-band (the source of the 511-orphan-index leak). This sweep
// enumerates the recorded pool instead and drops by stored NAME — no hash
// re-derivation, no dependence on the worktree still existing.
//
// `repoRoot` is the repo's main checkout, used to list local branches. On a
// git error (or a repo with no listable branches) it declines to drop
// anything rather than risk wiping live durables.
func ReapOrphanDurables(ctx context.Context, cfg *config.Config, st *store.Store, repoID int64, repoRoot string) {
	durables, err := st.ListBranchDurables(ctx, repoID)
	if err != nil {
		slog.Warn("reap orphan durables: list", "repo_id", repoID, "err", err)
		return
	}
	if len(durables) == 0 {
		return
	}
	live, err := gitcmd.LocalBranches(ctx, repoRoot)
	if err != nil {
		slog.Warn("reap orphan durables: list branches", "repo_id", repoID, "err", err)
		return
	}
	if len(live) == 0 {
		// Couldn't enumerate branches (transient git error, or a worktree
		// with no refs) — declining to drop is the safe default; the next
		// tick retries once git is readable.
		return
	}

	var orphans []store.BranchDurableRow
	for _, d := range durables {
		if _, alive := live[d.Branch]; !alive {
			orphans = append(orphans, d)
		}
	}
	dropTrackedDurables(ctx, cfg, st, repoID, orphans, "orphan_branch_gone",
		func(d store.BranchDurableRow) string {
			return fmt.Sprintf("%s: dropped orphan durable for absent branch %q (active=%s)", d.Engine, d.Branch, d.DBKey)
		})
}

// ReapExpiredDurables drops every tracked durable of repoID unused for
// cfg.Durables.MaxAgeDays, even though its branch still exists. The
// branch-gone reapers never touch those, so a long-lived local branch
// kept its databases forever. The durable a live worktree's active
// namespace mirrors is exempt (see ListBranchDurablesUnusedSince), and
// the caller must not run this while a finalize is in flight: a
// prepare may be about to resume one of these durables.
func ReapExpiredDurables(ctx context.Context, cfg *config.Config, st *store.Store, repoID int64, now time.Time) {
	if cfg.Durables.MaxAgeDays < 0 {
		return
	}
	maxAge := time.Duration(cfg.Durables.MaxAgeDays) * 24 * time.Hour
	expired, err := st.ListBranchDurablesUnusedSince(ctx, repoID, now.Add(-maxAge).UnixMilli())
	if err != nil {
		slog.Warn("reap expired durables: list", "repo_id", repoID, "err", err)
		return
	}
	dropTrackedDurables(ctx, cfg, st, repoID, expired, "expired",
		func(d store.BranchDurableRow) string {
			return fmt.Sprintf("%s: dropped durable for branch %q unused for over %d days (active=%s)",
				d.Engine, d.Branch, cfg.Durables.MaxAgeDays, d.DBKey)
		})
}

// dropTrackedDurables drops each tracked durable by its recorded name
// and deletes its tracking row, connecting each engine once. Engines
// are visited in sorted order so runs are reproducible. describe
// writes the branch_reap event message; reason is its payload reason.
func dropTrackedDurables(
	ctx context.Context,
	cfg *config.Config,
	st *store.Store,
	repoID int64,
	durables []store.BranchDurableRow,
	reason string,
	describe func(store.BranchDurableRow) string,
) {
	byEngine := map[string][]store.BranchDurableRow{}
	for _, d := range durables {
		byEngine[d.Engine] = append(byEngine[d.Engine], d)
	}
	engines := slices.Sorted(maps.Keys(byEngine))
	for _, eng := range engines {
		// Drops go by exact recorded name, so no sibling filter is needed.
		be, closeEng, cerr := connectBranchEngine(ctx, cfg, st, eng, "", nil, nil)
		if cerr != nil {
			slog.Warn("drop tracked durables: connect engine", "engine", eng, "reason", reason, "err", cerr)
			closeEng()
			continue
		}
		if be == nil {
			closeEng()
			continue
		}
		for _, d := range byEngine[eng] {
			if err := be.drv.DropDurable(ctx, d.DurableName); err != nil {
				slog.Warn("drop tracked durables: drop", "engine", eng, "reason", reason,
					"durable", d.DurableName, "branch", d.Branch, "err", err)
				continue
			}
			if err := st.DeleteBranchDurable(ctx, repoID, d.DurableName); err != nil {
				slog.Warn("drop tracked durables: forget dropped durable", "engine", eng, "reason", reason,
					"durable", d.DurableName, "branch", d.Branch, "err", err)
			}
			_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtBranchReap, describe(d),
				repoID, d.WorktreeID, "", 0, map[string]string{
					"engine":  eng,
					"branch":  d.Branch,
					"durable": d.DurableName,
					"active":  d.DBKey,
					"reason":  reason,
				})
		}
		closeEng()
	}
}

// esDurableMarker is the index-name prefix branchEngine.durable emits for the
// elasticsearch scope ("tmbs_<16hex>_"). Disjoint from the snapshot-cache
// marker ("tm_"), the active clone prefix ("kho_"), and base data
// ("client_*"/"dev_*"), so a prefix scan for it can only ever match treeman ES
// branch durables.
const esDurableMarker = "tmbs_"

// esDurablePrefix extracts the durable family prefix "tmbs_<16hex>_" from an ES
// index name, mirroring branchEngine.durable for the prefix/elasticsearch
// scope. ok=false for any name that isn't a treeman ES durable — snapshot-cache
// (`tm_`), active clones (`kho_`), and base data (`client_*`/`dev_*`) all fall
// through untouched, so the reconcile can never reach live or cached data.
func esDurablePrefix(index string) (string, bool) {
	rest, ok := strings.CutPrefix(index, esDurableMarker)
	if !ok {
		return "", false
	}
	// bsHash emits exactly 16 lowercase-hex chars, followed by the trailing '_'.
	if len(rest) < 17 || rest[16] != '_' || !isBSHash(rest[:16]) {
		return "", false
	}
	return esDurableMarker + rest[:16] + "_", true
}

// isBSHash reports whether s is exactly a bsHash: 16 lowercase-hex chars.
func isBSHash(s string) bool {
	if len(s) != 16 {
		return false
	}
	for i := range 16 {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// untrackedMarker is the name prefix branchEngine.durable emits for each
// engine the legacy untracked-durable sweep lists. Redis is absent: its
// durables are key prefixes inside one keyspace, and enumerating them
// means a full SCAN of the live keyspace.
var untrackedMarker = map[string]string{
	"mysql":         "_tmbs_",
	"postgres":      "_tmbs_",
	"mongodb":       "_tmbs_",
	"s3":            "tmbs-",
	"elasticsearch": esDurableMarker,
}

// durableFamily maps an engine-side name to the durable it belongs to, as
// branchEngine.durable spells it (and as branch_durables stores it). The
// name-scoped engines and S3 hold one durable per database/bucket, so the
// name must be EXACTLY marker+bsHash; ES durables are index families
// sharing a "tmbs_<hash>_" prefix. ok=false for anything else, so a user
// database that merely starts with the marker is never touched.
func durableFamily(eng, name string) (string, bool) {
	if eng == "elasticsearch" {
		return esDurablePrefix(name)
	}
	marker, ok := untrackedMarker[eng]
	if !ok {
		return "", false
	}
	rest, ok := strings.CutPrefix(name, marker)
	if !ok || !isBSHash(rest) {
		return "", false
	}
	return name, true
}

// listDurableCandidates lists the engine-side names starting with the
// engine's durable marker. ok=false for an adapter with no listing.
func listDurableCandidates(ctx context.Context, drv nsDriver, marker string) ([]string, bool, error) {
	var names []string
	var err error
	switch a := drv.(type) {
	case mysqlNS:
		names, err = a.d.ListMatching(ctx, marker)
	case postgresNS:
		names, err = a.d.ListMatching(ctx, marker)
	case mongoNS:
		names, err = a.d.ListMatching(ctx, marker)
	case s3NS:
		names, err = a.d.ListMatching(ctx, marker)
	case esNS:
		names, err = a.d.ListMatching(ctx, marker)
	default:
		return nil, false, nil
	}
	return names, true, err
}

type durableTarget struct{ engine, connection string }

func branchScopedTargets(cfg *config.Config) map[durableTarget]bool {
	targets := map[durableTarget]bool{}
	for _, d := range cfg.Databases {
		if !d.BranchScoped {
			continue
		}
		if _, eng, ok := branchScopeFor(d.Engine); ok {
			targets[durableTarget{eng, d.Connection}] = true
		}
	}
	return targets
}

func sortedTargets[V any](m map[durableTarget]V) []durableTarget {
	return slices.SortedFunc(maps.Keys(m), func(a, b durableTarget) int {
		return cmp.Or(cmp.Compare(a.engine, b.engine), cmp.Compare(a.connection, b.connection))
	})
}

func ReapUntrackedDurables(ctx context.Context, cfg *config.Config, st *store.Store, repoID int64, now time.Time) {
	recoverPendingMoves(ctx, cfg, st, repoID, now)
	pending, err := st.ListPendingCreates(ctx, store.PendingDurable)
	if err != nil {
		slog.Warn("reap untracked durables: list pending captures", "err", err)
		_ = st.WriteEvent(ctx, store.LevelWarn, store.EvtBranchReap,
			fmt.Sprintf("skipped the untracked-durable sweep: reading the pending captures failed: %v", err),
			repoID, 0, "", 0, map[string]string{"error": err.Error()})
		return
	}
	groups := pendingByTarget(pending, branchScopedTargets(cfg))
	for _, t := range sortedTargets(groups) {
		be, closeEng, err := connectBranchEngine(ctx, cfg, st, t.engine, t.connection, nil, nil)
		if err != nil {
			slog.Warn("reap untracked durables: connect engine", "engine", t.engine, "connection", t.connection, "err", err)
		}
		if be != nil {
			reapPendingDurables(ctx, be, st, repoID, groups[t], now)
		}
		closeEng()
	}
}

func recoverPendingMoves(ctx context.Context, cfg *config.Config, st *store.Store, repoID int64, now time.Time) {
	pending, err := st.ListPendingCreates(ctx, store.PendingMove)
	if err != nil {
		slog.Warn("recover interrupted moves: list pending moves", "err", err)
		_ = st.WriteEvent(ctx, store.LevelWarn, store.EvtBranchReap,
			fmt.Sprintf("skipped recovering interrupted moves: reading the pending moves failed: %v", err),
			repoID, 0, "", 0, map[string]string{"error": err.Error()})
		return
	}
	groups := pendingByTarget(pending, branchScopedTargets(cfg))
	for _, t := range sortedTargets(groups) {
		be, closeEng, err := connectBranchEngine(ctx, cfg, st, t.engine, t.connection, nil, nil)
		if err != nil {
			slog.Warn("recover interrupted moves: connect engine", "engine", t.engine, "connection", t.connection, "err", err)
		}
		if be != nil {
			recoverMoves(ctx, be, st, repoID, groups[t], now)
		}
		closeEng()
	}
}

func recoverMoves(
	ctx context.Context,
	be *branchEngine,
	st *store.Store,
	repoID int64,
	pending []store.PendingCreateRow,
	now time.Time,
) {
	mover, ok := be.drv.(namespaceMover)
	if !ok {
		slog.Warn("recover interrupted moves: the engine cannot move namespaces", "engine", be.engine, "pending", len(pending))
		return
	}
	for _, p := range pending {
		inFlight, err := st.PendingCreateInFlight(p, now)
		if err != nil {
			slog.Warn("recover interrupted moves: probe the move's lock", "engine", be.engine, "active", p.Name, "err", err)
			continue
		}
		if inFlight {
			continue
		}
		record, err := st.PendingDetail(ctx, p.PendingCreate)
		if err == nil {
			err = mover.RecoverMove(ctx, p.Name, record)
		}
		if err != nil {
			slog.Warn("recover interrupted moves: recover", "engine", be.engine, "active", p.Name, "err", err)
			_ = st.WriteEvent(ctx, store.LevelError, store.EvtBranchReap,
				fmt.Sprintf("%s: recovering the interrupted move of %s failed, keeping its record: %v", be.engine, p.Name, err),
				repoID, 0, "", 0, map[string]string{"engine": be.engine, "active": p.Name, "error": err.Error()})
			continue
		}
		if err := st.ClearPendingCreate(ctx, p.PendingCreate); err != nil {
			slog.Warn("recover interrupted moves: clear the pending move", "engine", be.engine, "active", p.Name, "err", err)
		}
	}
}

func pendingByTarget(pending []store.PendingCreateRow, targets map[durableTarget]bool) map[durableTarget][]store.PendingCreateRow {
	groups := map[durableTarget][]store.PendingCreateRow{}
	for _, p := range pending {
		t := durableTarget{string(p.Engine), p.Connection}
		if targets[t] {
			groups[t] = append(groups[t], p)
		}
	}
	return groups
}

func reapPendingDurables(
	ctx context.Context,
	be *branchEngine,
	st *store.Store,
	repoID int64,
	pending []store.PendingCreateRow,
	now time.Time,
) {
	for _, p := range pending {
		if !p.Recorded {
			inFlight, err := st.PendingCreateInFlight(p, now)
			if err != nil {
				slog.Warn("reap untracked durables: probe the capture's lock", "engine", be.engine, "durable", p.Name, "err", err)
				continue
			}
			if inFlight {
				continue
			}
			exists, err := be.drv.Exists(ctx, p.Name)
			if err != nil {
				slog.Warn("reap untracked durables: probe", "engine", be.engine, "durable", p.Name, "err", err)
				continue
			}
			if exists {
				if err := dropUntrackedDurable(ctx, be, st, repoID, p.Name, "orphan_untracked"); err != nil {
					slog.Warn("reap untracked durables: drop", "engine", be.engine, "durable", p.Name, "err", err)
					continue
				}
			}
		}
		if err := st.ClearPendingCreate(ctx, p.PendingCreate); err != nil {
			slog.Warn("reap untracked durables: clear the pending capture", "engine", be.engine, "durable", p.Name, "err", err)
		}
	}
}

func dropUntrackedDurable(ctx context.Context, be *branchEngine, st *store.Store, repoID int64, durable, reason string) error {
	if err := be.drv.DropDurable(ctx, durable); err != nil {
		return fmt.Errorf("drop the untracked %s durable %s: %w", be.engine, durable, err)
	}
	_ = st.WriteEvent(ctx, store.LevelInfo, store.EvtBranchReap,
		fmt.Sprintf("%s: dropped untracked durable %q (no branch_durables row in any repo)", be.engine, durable),
		repoID, 0, "", 0, map[string]string{
			"engine":  be.engine,
			"durable": durable,
			"reason":  reason,
		})
	return nil
}

func SweepLegacyUntrackedDurables(ctx context.Context, cfg *config.Config, st *store.Store, repoID int64) ([]string, error) {
	pending, err := st.ListPendingCreates(ctx, store.PendingDurable)
	if err != nil {
		return nil, err
	}
	inFlight := map[durableTarget]map[string]bool{}
	for _, p := range pending {
		t := durableTarget{string(p.Engine), p.Connection}
		if inFlight[t] == nil {
			inFlight[t] = map[string]bool{}
		}
		inFlight[t][p.Name] = true
	}
	var dropped []string
	var errs []error
	for _, t := range sortedTargets(branchScopedTargets(cfg)) {
		if _, listable := untrackedMarker[t.engine]; !listable {
			continue
		}
		names, err := sweepLegacyEngine(ctx, cfg, st, repoID, t, inFlight[t])
		dropped = append(dropped, names...)
		if err != nil {
			errs = append(errs, fmt.Errorf("sweep the %s %q durables: %w", t.engine, t.connection, err))
		}
	}
	return dropped, errors.Join(errs...)
}

func sweepLegacyEngine(
	ctx context.Context,
	cfg *config.Config,
	st *store.Store,
	repoID int64,
	t durableTarget,
	inFlight map[string]bool,
) ([]string, error) {
	be, closeEng, err := connectBranchEngine(ctx, cfg, st, t.engine, t.connection, nil, nil)
	defer closeEng()
	if err != nil {
		return nil, err
	}
	if be == nil {
		return nil, nil
	}
	keep, err := st.ListAllDurableNamesByEngine(ctx, t.engine)
	if err != nil {
		return nil, fmt.Errorf("read the durable registry: %w", err)
	}
	names, _, err := listDurableCandidates(ctx, be.drv, untrackedMarker[t.engine])
	if err != nil {
		return nil, err
	}
	untracked := map[string]bool{}
	for _, n := range names {
		fam, ok := durableFamily(t.engine, n)
		if !ok || inFlight[fam] {
			continue
		}
		if _, referenced := keep[fam]; !referenced {
			untracked[fam] = true
		}
	}
	var dropped []string
	var errs []error
	for _, fam := range slices.Sorted(maps.Keys(untracked)) {
		if err := dropUntrackedDurable(ctx, be, st, repoID, fam, "legacy_untracked"); err != nil {
			errs = append(errs, err)
			continue
		}
		dropped = append(dropped, fam)
	}
	return dropped, errors.Join(errs...)
}
