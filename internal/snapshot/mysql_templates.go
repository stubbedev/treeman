package snapshot

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/db/mysql/ephemeral"
	"github.com/stubbedev/treeman/internal/engine"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/worktree_lock"
)

const templateBuildPrefix = "."

var errTemplateInUse = errors.New("in use by a running build or copy")

func templatesRoot() (string, error) {
	return ephemeral.TemplateDir("")
}

func TemplateBuildDir(fingerprint, runID string) (string, error) {
	root, err := templatesRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, templateBuildPrefix+fingerprint+"-"+runID), nil
}

func buildFingerprint(name string) (string, bool) {
	rest, ok := strings.CutPrefix(name, templateBuildPrefix)
	if !ok {
		return "", false
	}
	fp, _, ok := strings.Cut(rest, "-")
	return fp, ok && fp != ""
}

func templateLockHeld(fingerprint string) (bool, error) {
	dir, err := ephemeral.TemplateDir(fingerprint)
	if err != nil {
		return false, err
	}
	held, err := worktree_lock.Held(worktree_lock.EphemeralTemplate, dir)
	if err != nil {
		return false, fmt.Errorf("probe the build lock of the mysql template datadir %s: %w", dir, err)
	}
	return held, nil
}

func tryLockTemplate(fingerprint string) (release func(), ok bool, err error) {
	dir, err := ephemeral.TemplateDir(fingerprint)
	if err != nil {
		return nil, false, err
	}
	release, ok, err = worktree_lock.TryAcquire(worktree_lock.EphemeralTemplate, dir)
	if err != nil {
		return nil, false, fmt.Errorf("lock the mysql template datadir %s: %w", dir, err)
	}
	return release, ok, nil
}

func removeMysqlTemplate(ctx context.Context, st *store.Store, fingerprint string) error {
	if err := ephemeral.RemoveTemplate(fingerprint); err != nil {
		return err
	}
	return st.DeleteMysqlTemplate(ctx, fingerprint)
}

func collectMysqlTemplate(ctx context.Context, st *store.Store, fingerprint string) (bool, error) {
	release, ok, err := tryLockTemplate(fingerprint)
	if err != nil || !ok {
		return false, err
	}
	defer release()
	return collectLockedMysqlTemplate(ctx, st, fingerprint)
}

func collectLockedMysqlTemplate(ctx context.Context, st *store.Store, fingerprint string) (bool, error) {
	if IsPinned(fingerprint) {
		return false, nil
	}
	return true, removeMysqlTemplate(ctx, st, fingerprint)
}

type templateSweep struct {
	eventType string
	logPrefix string
	reason    string
}

func collectMysqlTemplates(ctx context.Context, st *store.Store, templates []store.MysqlTemplate, sw templateSweep) {
	for _, t := range templates {
		removed, err := collectMysqlTemplate(ctx, st, t.Fingerprint)
		if err != nil {
			slog.Warn(sw.logPrefix, "fingerprint", t.Fingerprint, "err", err)
			continue
		}
		if !removed {
			continue
		}
		writeTemplateEvent(context.WithoutCancel(ctx), st, sw.eventType, t, sw.reason)
	}
}

func writeTemplateEvent(ctx context.Context, st *store.Store, eventType string, t store.MysqlTemplate, reason string) {
	_ = st.WriteEvent(ctx, store.LevelInfo, eventType,
		fmt.Sprintf("removed the mysql template datadir %s (%s)", t.Fingerprint, reason),
		t.RepoID, 0, "", 0, map[string]string{
			"engine":      string(engine.FamilyMySQL),
			"fingerprint": t.Fingerprint,
		})
}

func EvictExcessMysqlTemplates(ctx context.Context, cfg *config.Config, st *store.Store, repoID int64) {
	capPerRepo := cfg.Snapshots.ResolvedCapPerRepo()
	if capPerRepo == 0 {
		return
	}
	templates, err := st.ListMysqlTemplatesBeyond(ctx, repoID, capPerRepo)
	if err != nil {
		slog.Warn("mysql template cap sweep query", "repo_id", repoID, "err", err)
		return
	}
	collectMysqlTemplates(ctx, st, templates, templateSweep{
		eventType: store.EvtSnapshotsEvictCap,
		logPrefix: "mysql template cap sweep",
		reason:    fmt.Sprintf("over cap_per_repo=%d", capPerRepo),
	})
}

func SweepMysqlTemplatesByAge(ctx context.Context, cfg *config.Config, st *store.Store, now time.Time) {
	days := cfg.Snapshots.MaxAgeDays
	if days == 0 {
		return
	}
	cutoff := now.Add(-time.Duration(days) * 24 * time.Hour).UnixMilli()
	templates, err := st.ListMysqlTemplatesOlderThan(ctx, cutoff)
	if err != nil {
		slog.Warn("mysql template age sweep query", "err", err)
		return
	}
	collectMysqlTemplates(ctx, st, templates, templateSweep{
		eventType: store.EvtSnapshotsEvictAge,
		logPrefix: "mysql template age sweep",
		reason:    fmt.Sprintf("older than %dd", days),
	})
}

func purgeMysqlTemplates(ctx context.Context, st *store.Store, repoID int64) (int, []error) {
	owned, err := st.ListMysqlTemplatesOfRepo(ctx, repoID)
	if err != nil {
		return 0, []error{err}
	}
	unowned, err := st.ListUnownedMysqlTemplates(ctx)
	if err != nil {
		return 0, []error{err}
	}
	var (
		removed int
		errs    []error
	)
	for _, t := range slices.Concat(owned, unowned) {
		if err := ctx.Err(); err != nil {
			errs = append(errs, fmt.Errorf("purge stopped before the mysql template datadir %s: %w", t.Fingerprint, err))
			break
		}
		gone, err := collectMysqlTemplate(context.WithoutCancel(ctx), st, t.Fingerprint)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !gone {
			errs = append(errs, fmt.Errorf("keep the mysql template datadir %s: %w", t.Fingerprint, errTemplateInUse))
			continue
		}
		removed++
		writeTemplateEvent(context.WithoutCancel(ctx), st, store.EvtSnapshotsPurge, t, "purged")
	}
	return removed, errs
}

type TemplateDatadirAudit struct {
	Abandoned    []string
	Unrecorded   []string
	Dangling     []string
	StalePending []store.PendingCreate
}

func (a TemplateDatadirAudit) Empty() bool {
	return len(a.Abandoned)+len(a.Unrecorded)+len(a.Dangling)+len(a.StalePending) == 0
}

type templateDatadirRows interface {
	MysqlTemplateFingerprints(ctx context.Context) (map[string]bool, error)
	ListPendingCreates(ctx context.Context, kind store.PendingKind) ([]store.PendingCreateRow, error)
	PendingCreateInFlight(r store.PendingCreateRow, now time.Time) (bool, error)
	TryLockPendingCreate(p store.PendingCreate) (release func(), ok bool, err error)
	AdoptMysqlTemplate(ctx context.Context, fingerprint string) error
	DeleteMysqlTemplate(ctx context.Context, fingerprint string) error
	ClearPendingCreate(ctx context.Context, p store.PendingCreate) error
}

func listTemplateDirs(root string) ([]fs.DirEntry, error) {
	entries, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list the mysql template datadirs in %s: %w", root, err)
	}
	return slices.DeleteFunc(entries, func(e fs.DirEntry) bool { return !e.IsDir() }), nil
}

func FindTemplateDatadirOrphans(ctx context.Context, st templateDatadirRows, now time.Time) (TemplateDatadirAudit, error) {
	root, err := templatesRoot()
	if err != nil {
		return TemplateDatadirAudit{}, err
	}
	entries, err := listTemplateDirs(root)
	if err != nil {
		return TemplateDatadirAudit{}, err
	}
	recorded, err := st.MysqlTemplateFingerprints(ctx)
	if err != nil {
		return TemplateDatadirAudit{}, err
	}
	var audit TemplateDatadirAudit
	present := make(map[string]bool, len(entries))
	for _, e := range entries {
		name := e.Name()
		fp, building := buildFingerprint(name)
		if !building {
			present[name] = true
			if !recorded[name] {
				audit.Unrecorded = append(audit.Unrecorded, name)
			}
			continue
		}
		held, err := templateLockHeld(fp)
		if err != nil {
			return audit, err
		}
		if !held {
			audit.Abandoned = append(audit.Abandoned, name)
		}
	}
	for _, fp := range slices.Sorted(maps.Keys(recorded)) {
		if !present[fp] {
			audit.Dangling = append(audit.Dangling, fp)
		}
	}
	pending, err := st.ListPendingCreates(ctx, store.PendingTemplateDatadir)
	if err != nil {
		return audit, err
	}
	for _, r := range pending {
		inFlight, err := st.PendingCreateInFlight(r, now)
		if err != nil {
			return audit, err
		}
		if r.Recorded || !inFlight {
			audit.StalePending = append(audit.StalePending, r.PendingCreate)
		}
	}
	return audit, nil
}

func FixTemplateDatadirOrphans(ctx context.Context, st templateDatadirRows, audit TemplateDatadirAudit) error {
	root, err := templatesRoot()
	if err != nil {
		return err
	}
	var errs []error
	for _, name := range audit.Abandoned {
		errs = append(errs, removeAbandonedBuild(root, name))
	}
	for _, fp := range audit.Unrecorded {
		errs = append(errs, st.AdoptMysqlTemplate(ctx, fp))
	}
	for _, fp := range audit.Dangling {
		errs = append(errs, forgetDanglingTemplate(ctx, st, root, fp))
	}
	for _, p := range audit.StalePending {
		errs = append(errs, clearIdlePending(ctx, st, p))
	}
	return errors.Join(errs...)
}

func clearIdlePending(ctx context.Context, st templateDatadirRows, p store.PendingCreate) error {
	release, ok, err := st.TryLockPendingCreate(p)
	if err != nil || !ok {
		return err
	}
	defer release()
	return st.ClearPendingCreate(ctx, p)
}

func SweepTemplateDatadirOrphans(ctx context.Context, st templateDatadirRows, now time.Time) (TemplateDatadirAudit, error) {
	audit, err := FindTemplateDatadirOrphans(ctx, st, now)
	if err != nil {
		return audit, fmt.Errorf("audit the mysql template datadirs: %w", err)
	}
	if err := FixTemplateDatadirOrphans(ctx, st, audit); err != nil {
		return audit, fmt.Errorf("clean up the mysql template datadirs: %w", err)
	}
	return audit, nil
}

func removeAbandonedBuild(root, name string) error {
	fp, ok := buildFingerprint(name)
	if !ok {
		return fmt.Errorf("remove the abandoned mysql template build %s: not a build directory name", name)
	}
	release, locked, err := tryLockTemplate(fp)
	if err != nil || !locked {
		return err
	}
	defer release()
	dir := filepath.Join(root, name)
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("remove the abandoned mysql template build %s: %w", dir, err)
	}
	return nil
}

func forgetDanglingTemplate(ctx context.Context, st templateDatadirRows, root, fingerprint string) error {
	dir := filepath.Join(root, fingerprint)
	switch _, err := os.Lstat(dir); {
	case err == nil:
		return nil
	case !errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("check the mysql template datadir %s: %w", dir, err)
	}
	return st.DeleteMysqlTemplate(ctx, fingerprint)
}

type TemplateDatadirUsage struct {
	Count int
	Bytes int64
}

func MysqlTemplateUsage() (TemplateDatadirUsage, error) {
	root, err := templatesRoot()
	if err != nil {
		return TemplateDatadirUsage{}, err
	}
	entries, err := listTemplateDirs(root)
	if err != nil {
		return TemplateDatadirUsage{}, err
	}
	var usage TemplateDatadirUsage
	for _, e := range entries {
		if _, building := buildFingerprint(e.Name()); !building {
			usage.Count++
		}
		n, err := treeBytes(filepath.Join(root, e.Name()))
		if err != nil {
			return usage, err
		}
		usage.Bytes += n
	}
	return usage, nil
}

func MysqlTemplateBytes(fingerprint string) (int64, error) {
	dir, err := ephemeral.TemplateDir(fingerprint)
	if err != nil {
		return 0, err
	}
	return treeBytes(dir)
}

func treeBytes(dir string) (int64, error) {
	var total int64
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		total += info.Size()
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return total, nil
	}
	if err != nil {
		return total, fmt.Errorf("measure the size of %s: %w", dir, err)
	}
	return total, nil
}
