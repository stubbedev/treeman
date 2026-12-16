package doctor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/stubbedev/treeman/internal/config"
	dbmysql "github.com/stubbedev/treeman/internal/db/mysql"
	"github.com/stubbedev/treeman/internal/prepare"
	"github.com/stubbedev/treeman/internal/resolve"
	"github.com/stubbedev/treeman/internal/snapshot"
	"github.com/stubbedev/treeman/internal/store"
)

func checkSnapshots(ctx context.Context, repoRoot string, cmds Commands) Result {
	cfg, err := resolve.LoadResolved(repoRoot)
	if err != nil {
		return Result{Name: snapshotsCheck, Status: StatusSkip, Detail: "config not loadable: " + err.Error()}
	}
	if len(cfg.Databases) == 0 {
		return Result{Name: snapshotsCheck, Status: StatusSkip, Detail: "no databases configured"}
	}
	st, err := openStore(ctx)
	if err != nil {
		return Result{Name: snapshotsCheck, Status: StatusFail, Detail: err.Error()}
	}
	defer func() { _ = st.Close() }()
	return snapshotsOf(ctx, &cfg, st, repoRoot, cmds)
}

func snapshotsOf(ctx context.Context, cfg *config.Config, st *store.Store, repoRoot string, cmds Commands) Result {
	templates, totalBytes, err := snapshotTotals(ctx, st, repoRoot)
	if err != nil {
		return Result{Name: snapshotsCheck, Status: StatusFail, Detail: err.Error()}
	}
	detail := fmt.Sprintf("%d cached template(s) (cap %d), %.1f MiB recorded across repos",
		len(templates), cfg.Snapshots.ResolvedCapPerRepo(), float64(totalBytes)/(1<<20))
	warn := func(what string, err error) Result {
		return Result{Name: snapshotsCheck, Status: StatusWarn, Detail: detail + "; " + what + ": " + err.Error()}
	}
	footprint, err := snapshot.FootprintSummary(ctx, cfg)
	if footprint != "" {
		detail += "; " + footprint
	}
	if err != nil {
		return warn("measure the engine-side footprint", err)
	}
	counts, err := snapshot.SpareCounts(ctx, cfg, templates)
	if err != nil {
		return warn("count pre-warmed spares", err)
	}
	if len(counts) > 0 {
		total := 0
		for _, n := range counts {
			total += n
		}
		detail += fmt.Sprintf(", %d pre-warmed spare(s) across %d template(s)", total, len(counts))
	}
	audit, err := snapshot.FindOrphans(ctx, cfg, st, time.Now())
	if err != nil {
		return Result{
			Name:   snapshotsCheck,
			Status: StatusWarn,
			Detail: detail + " — orphan probe incomplete: " + err.Error(),
			Hint:   "an engine was unreachable; start it and re-run " + cmds.Rerun,
		}
	}
	conns, err := cfg.MysqlConnections()
	if err != nil {
		return warn("resolve the mysql connections", err)
	}
	strained, err := dbmysql.StrainedDictionaries(ctx, conns)
	if err != nil {
		return warn("measure the mysql data dictionary", err)
	}
	if len(audit.InFlight) > 0 {
		detail += fmt.Sprintf(", %d template create(s) in flight", len(audit.InFlight))
	}
	usage, err := snapshot.MysqlTemplateUsage()
	if err != nil {
		return warn("measure the mysql template datadirs", err)
	}
	detail += fmt.Sprintf(", %d mysql template datadir(s), %.1f MiB on disk", usage.Count, float64(usage.Bytes)/(1<<20))
	datadirs, err := snapshot.FindTemplateDatadirOrphans(ctx, st, time.Now())
	if err != nil {
		return warn("audit the mysql template datadirs", err)
	}
	var warnings, hints []string
	if !datadirs.Empty() {
		warnings = append(warnings, templateDatadirSummary(datadirs))
		hints = append(hints, "reconcile with: "+cmds.Fix)
	}
	if len(audit.Orphans) > 0 {
		warnings = append(warnings, fmt.Sprintf("%d ORPHAN template(s) holding disk: %s", len(audit.Orphans), orphanList(audit.Orphans)))
		hints = append(hints, "reclaim with: "+cmds.Fix)
	}
	if len(strained) > 0 {
		warnings = append(warnings, "data dictionary large enough to slow prepare: "+strings.Join(strained, "; "))
		hints = append(hints, "if most of those tables are treeman's, tighten snapshots and branch durable retention; "+
			"otherwise drop unused databases or raise innodb_buffer_pool_size")
	}
	if len(warnings) > 0 {
		return Result{
			Name:   snapshotsCheck,
			Status: StatusWarn,
			Detail: detail + "; " + strings.Join(warnings, "; "),
			Hint:   strings.Join(hints, "; "),
		}
	}
	return Result{Name: snapshotsCheck, Status: StatusOK, Detail: detail}
}

func orphanList(orphans []snapshot.Orphan) string {
	names := make([]string, 0, len(orphans))
	for _, o := range orphans {
		name := fmt.Sprintf("%s:%s", o.Family, o.Name)
		if len(o.Spares) > 0 {
			name += fmt.Sprintf(" (+%d spare(s))", len(o.Spares))
		}
		names = append(names, name)
	}
	return strings.Join(names, ", ")
}

func templateDatadirSummary(a snapshot.TemplateDatadirAudit) string {
	var parts []string
	if len(a.Unrecorded) > 0 {
		parts = append(
			parts,
			fmt.Sprintf("%d mysql template datadir(s) without a record: %s", len(a.Unrecorded), strings.Join(a.Unrecorded, ", ")),
		)
	}
	if len(a.Abandoned) > 0 {
		parts = append(parts, fmt.Sprintf("%d abandoned mysql template build(s): %s", len(a.Abandoned), strings.Join(a.Abandoned, ", ")))
	}
	if len(a.Dangling) > 0 {
		parts = append(
			parts,
			fmt.Sprintf("%d mysql template record(s) without a datadir: %s", len(a.Dangling), strings.Join(a.Dangling, ", ")),
		)
	}
	if len(a.StalePending) > 0 {
		parts = append(parts, fmt.Sprintf("%d stale mysql template build record(s)", len(a.StalePending)))
	}
	return strings.Join(parts, "; ")
}

func dropOrphanTemplates(ctx context.Context, repoRoot string) error {
	cfg, err := resolve.LoadResolved(repoRoot)
	if err != nil {
		return fmt.Errorf("load the config of %s: %w", repoRoot, err)
	}
	st, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	audit, err := snapshot.FindOrphans(ctx, &cfg, st, time.Now())
	if err != nil {
		return fmt.Errorf("find the orphan templates of %s: %w", repoRoot, err)
	}
	_, errs := snapshot.DropOrphans(ctx, &cfg, st, audit)
	if _, err := snapshot.SweepTemplateDatadirOrphans(ctx, st, time.Now()); err != nil {
		errs = append(errs, err)
	}
	if len(errs) > 0 {
		return fmt.Errorf("drop the orphan templates of %s: %w", repoRoot, errors.Join(errs...))
	}
	return nil
}

func openStore(ctx context.Context) (*store.Store, error) {
	p, err := store.DefaultDBPath()
	if err != nil {
		return nil, fmt.Errorf("resolve the treeman store path: %w", err)
	}
	st, err := store.Open(ctx, p)
	if err != nil {
		return nil, fmt.Errorf("open the treeman store %s: %w", p, err)
	}
	return st, nil
}

func snapshotTotals(ctx context.Context, st *store.Store, repoRoot string) ([]store.SnapshotEvictionCandidate, int64, error) {
	repoID, err := st.LookupRepoID(ctx, repoRoot)
	if err != nil {
		return nil, 0, fmt.Errorf("look up repo %s: %w", repoRoot, err)
	}
	var templates []store.SnapshotEvictionCandidate
	if repoID != 0 {
		if templates, err = st.ListSnapshotsForRepo(ctx, repoID); err != nil {
			return nil, 0, fmt.Errorf("list the cached templates of %s: %w", repoRoot, err)
		}
	}
	totalBytes, err := st.SumSnapshotBytes(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("sum the cached template sizes: %w", err)
	}
	return templates, totalBytes, nil
}

func legacySweep(ctx context.Context, repoRoot string) Result {
	if repoRoot == "" {
		return Result{Name: legacySweepName, Status: StatusSkip, Detail: "not inside a git repo"}
	}
	cfg, err := resolve.LoadResolved(repoRoot)
	if err != nil {
		return Result{Name: legacySweepName, Status: StatusFail, Detail: "load the config of " + repoRoot + ": " + err.Error()}
	}
	st, err := openStore(ctx)
	if err != nil {
		return Result{Name: legacySweepName, Status: StatusFail, Detail: err.Error()}
	}
	defer func() { _ = st.Close() }()
	repoID, err := st.LookupRepoID(ctx, repoRoot)
	if err != nil {
		return Result{Name: legacySweepName, Status: StatusFail, Detail: fmt.Sprintf("look up repo %s: %v", repoRoot, err)}
	}
	var errs []error
	audit, err := snapshot.FindLegacyOrphans(ctx, &cfg, st)
	if err != nil {
		errs = append(errs, fmt.Errorf("list the template namespaces: %w", err))
	}
	templates, dropErrs := snapshot.DropOrphans(ctx, &cfg, st, audit)
	errs = append(errs, dropErrs...)
	durables, err := prepare.SweepLegacyUntrackedDurables(ctx, &cfg, st, repoID)
	if err != nil {
		errs = append(errs, err)
	}
	stages, err := snapshot.SweepLegacyRestoreStages(ctx, &cfg, st, time.Now())
	if err != nil {
		errs = append(errs, fmt.Errorf("sweep the restore stages: %w", err))
	}
	clones, err := prepare.AdoptLegacyTestClones(ctx, &cfg, st, repoID)
	if err != nil {
		errs = append(errs, fmt.Errorf("adopt the unrecorded test clones: %w", err))
	}
	detail := fmt.Sprintf(
		"dropped %d orphan template(s), %d untracked durable(s) and %d restore stage schema(s) that predate pending-create records; "+
			"recorded %d test clone(s) created before clone names were recorded, for teardown to drop by name",
		templates,
		len(durables),
		len(stages),
		clones,
	)
	if len(errs) > 0 {
		return Result{Name: legacySweepName, Status: StatusFail, Detail: detail + "; " + errors.Join(errs...).Error()}
	}
	return Result{Name: legacySweepName, Status: StatusOK, Detail: detail}
}
