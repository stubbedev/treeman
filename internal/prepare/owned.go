package prepare

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/db/adapter"
	"github.com/stubbedev/treeman/internal/db/engine_conn"
	dbfile "github.com/stubbedev/treeman/internal/db/file_db"
	"github.com/stubbedev/treeman/internal/engine"
	"github.com/stubbedev/treeman/internal/git_cmd"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/template"
)

// teardownTarget renders the namespace a worktree owns for d from its
// name: the database name for name-scoped engines, the key / index /
// bucket prefix for prefix-scoped ones, and the absolute file path for
// the file family, resolved against
// worktreePath like prepare resolves it. An empty result is an error:
// dropping "" would reach every namespace on the server.
func teardownTarget(
	cfg *config.Config,
	worktreePath string,
	d config.StoreConfig,
	fam engine.Family,
	tplCtx template.Context,
) (string, error) {
	target, err := template.Render(d.Name, tplCtx)
	if err != nil {
		return "", fmt.Errorf("%s: render name %q: %w", fam, d.Name, err)
	}
	if target == "" {
		return "", fmt.Errorf("%s: name %q renders empty; refusing to drop every namespace", fam, d.Name)
	}
	if fam == engine.FamilyFile {
		return dbfile.SourcePathFor(cfg, d.Connection, worktreePath, target)
	}
	return target, nil
}

// dropOwned drops what a worktree owns under owner.Source and returns
// the count dropped. Prefix-scoped engines own their whole prefix, and
// the file family owns the file plus its sidecars and clones, so both
// reap through DropMatching. Name-scoped server engines drop exact
// names only: the source itself plus every test clone recorded for it
// when it was created, a page at a time, each drop admitted by admit
// and each clone forgotten once its drop succeeds. A prefix drop there
// would also take any sibling database whose name merely starts with
// the source, which is every linked worktree when a store's `main`
// binds a bare name.
func dropOwned(
	ctx context.Context,
	conn engine_conn.Conn,
	st *store.Store,
	owner store.CloneOwner,
	admit adapter.Gate,
) (int, error) {
	if !ownsClonesByName(owner.Engine) {
		return conn.DropMatching(ctx, owner.Source)
	}
	dropper, ok := conn.(engine_conn.DatabaseDropper)
	if !ok {
		return 0, fmt.Errorf("%s: connection cannot drop a single database", owner.Engine)
	}
	dropped := 0
	var errs []error
	pending := []string{owner.Source}
	for after := ""; ; {
		clones, listErr := st.ListTestClones(ctx, owner, after, clonePageSize)
		gone, err := dropper.DropDatabases(ctx, append(pending, clones...), admit)
		pending = nil
		dropped += len(gone)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", owner.Engine, err))
		}
		gone = slices.DeleteFunc(gone, func(n string) bool { return n == owner.Source })
		if err := st.ForgetTestClones(ctx, owner, gone); err != nil {
			errs = append(errs, err)
		}
		if listErr != nil {
			return dropped, errors.Join(append(errs, listErr)...)
		}
		if len(clones) < clonePageSize {
			return dropped, errors.Join(errs...)
		}
		after = clones[len(clones)-1]
	}
}

func teardownAdmission(slots *CloneSlots, conn engine_conn.Conn, fam engine.Family, d config.StoreConfig) adapter.Gate {
	ep, ok := conn.(engine_conn.Endpointer)
	if !ok {
		return adapter.Ungated
	}
	host, port := ep.Endpoint()
	return fanoutBudget{server: slots.server(newServerKey(fam, host, port))}.dropGate(d.Fanout, d.Engine)
}

const clonePageSize = int(config.MaxTestClones)

func ownsClonesByName(fam engine.Family) bool {
	return fam.Scope() != engine.ScopePrefix && fam != engine.FamilyFile
}

func ownCloneNames(
	ctx context.Context,
	st *store.Store,
	d config.StoreConfig,
	source string,
	tplCtx template.Context,
	worktreePath string,
) ([]string, error) {
	clones, err := resolveCloneNames(d.Workers, source, tplCtx, worktreePath)
	if err != nil || len(clones) == 0 {
		return clones, err
	}
	fam, ok := engine.Canonical(d.Engine)
	if !ok {
		return nil, fmt.Errorf("record the test clones of %s: unknown engine %q", source, d.Engine)
	}
	if !ownsClonesByName(fam) {
		return clones, nil
	}
	if err := st.RecordTestClones(ctx, store.CloneOwner{Engine: fam, Connection: d.Connection, Source: source}, clones); err != nil {
		return nil, err
	}
	return clones, nil
}

func legacyCloneNames(
	ctx context.Context,
	conn engine_conn.Conn,
	target string,
	workers *config.WorkersSpec,
	tplCtx template.Context,
) ([]string, error) {
	prefix, suffix, ok, err := clonePattern(workers, target, tplCtx)
	if err != nil || !ok {
		return nil, err
	}
	live, err := conn.ListMatching(ctx, prefix)
	if err != nil {
		return nil, fmt.Errorf("list test clones under %q: %w", prefix, err)
	}
	var names []string
	for _, n := range live {
		if n != target && isCloneName(n, prefix, suffix) {
			names = append(names, n)
		}
	}
	return names, nil
}

// clonePattern renders the parts of workers.name around its single
// `{n}`, with `{name}` the store's rendered name source. ok is false
// when the store has no workers.
func clonePattern(workers *config.WorkersSpec, source string, tplCtx template.Context) (prefix, suffix string, ok bool, err error) {
	if workers == nil {
		return "", "", false, nil
	}
	before, after, found := strings.Cut(workers.Name, "{n}")
	if !found {
		return "", "", false, fmt.Errorf("workers.name %q has no {n}", workers.Name)
	}
	named := tplCtx.WithName(source)
	if prefix, err = template.Render(before, named); err != nil {
		return "", "", false, fmt.Errorf("render workers.name %q: %w", workers.Name, err)
	}
	if suffix, err = template.Render(after, named); err != nil {
		return "", "", false, fmt.Errorf("render workers.name %q: %w", workers.Name, err)
	}
	return prefix, suffix, true, nil
}

// isCloneName reports whether name is prefix + a decimal index + suffix.
func isCloneName(name, prefix, suffix string) bool {
	mid, ok := strings.CutPrefix(name, prefix)
	if !ok {
		return false
	}
	if mid, ok = strings.CutSuffix(mid, suffix); !ok || mid == "" {
		return false
	}
	for i := range len(mid) {
		if mid[i] < '0' || mid[i] > '9' {
			return false
		}
	}
	return true
}

func AdoptLegacyTestClones(ctx context.Context, cfg *config.Config, st *store.Store, repoID int64) (int, error) {
	return adoptLegacyTestClones(ctx, cfg, st, repoID, engine_conn.Connect)
}

func adoptLegacyTestClones(
	ctx context.Context,
	cfg *config.Config,
	st *store.Store,
	repoID int64,
	connect func(context.Context, *config.Config, engine.Family, string) (engine_conn.Conn, bool, error),
) (int, error) {
	worktrees, err := st.ListWorktreesForRepo(ctx, repoID)
	if err != nil {
		return 0, fmt.Errorf("list the worktrees of repo %d: %w", repoID, err)
	}
	var linked, main []template.Context
	var errs []error
	window := cfg.RedisDBRange()
	for _, w := range worktrees {
		if !w.IsMain {
			linked = append(linked, template.FromSlug(slug.Slug{Value: w.Slug, Source: slug.SourceTicket}, window))
			continue
		}
		slugs, err := mainWorktreeSlugs(ctx, w)
		if err != nil {
			errs = append(errs, err)
		}
		for _, sl := range slugs {
			main = append(main, template.FromSlug(sl, window))
		}
	}
	mainCfg := cfg.ForMain()
	pool := connPool{}
	defer pool.closeAll()
	adopted := 0
	for _, id := range cfg.StoreIDs() {
		for _, set := range []struct {
			d        config.StoreConfig
			contexts []template.Context
		}{{cfg.Stores[id], linked}, {mainCfg.Stores[id], main}} {
			n, err := adoptDatabaseClones(ctx, cfg, st, pool, connect, set.d, set.contexts)
			adopted += n
			errs = append(errs, err)
		}
	}
	return adopted, errors.Join(errs...)
}

func mainWorktreeSlugs(ctx context.Context, w store.WorktreeRow) ([]slug.Slug, error) {
	current := slug.Slug{Value: w.Slug, Source: slug.SourceMain}
	branches, err := git_cmd.LocalBranches(ctx, w.Path)
	if err != nil {
		return []slug.Slug{current}, fmt.Errorf("main worktree %s: %w", w.Path, err)
	}
	out := []slug.Slug{current}
	for _, b := range slices.Sorted(maps.Keys(branches)) {
		if sl := slug.ForMain(w.Path, b); sl.Value != current.Value {
			out = append(out, sl)
		}
	}
	return out, nil
}

func adoptDatabaseClones(
	ctx context.Context,
	cfg *config.Config,
	st *store.Store,
	pool connPool,
	connect func(context.Context, *config.Config, engine.Family, string) (engine_conn.Conn, bool, error),
	d config.StoreConfig,
	contexts []template.Context,
) (int, error) {
	fam, ok := engine.Canonical(d.Engine)
	if len(contexts) == 0 || d.Per == config.PerBranch || d.Workers == nil || !ok || !ownsClonesByName(fam) ||
		!engine_conn.Configured(cfg, fam, d.Connection) {
		return 0, nil
	}
	conn, err := pool.get(ctx, cfg, fam, d.Connection, connect)
	if err != nil {
		return 0, fmt.Errorf("connect %s %q: %w", fam, d.Connection, err)
	}
	adopted := 0
	var errs []error
	seen := map[string]bool{}
	for _, tplCtx := range contexts {
		target, err := teardownTarget(cfg, "", d, fam, tplCtx)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if seen[target] {
			continue
		}
		seen[target] = true
		names, err := legacyCloneNames(ctx, conn, target, d.Workers, tplCtx)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", target, err))
			continue
		}
		if err := st.RecordTestClones(ctx, store.CloneOwner{Engine: fam, Connection: d.Connection, Source: target}, names); err != nil {
			errs = append(errs, err)
			continue
		}
		adopted += len(names)
	}
	return adopted, errors.Join(errs...)
}
