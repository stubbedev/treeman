package snapshot

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"time"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/db/engineconn"
	"github.com/stubbedev/treeman/internal/engine"
	"github.com/stubbedev/treeman/internal/store"
)

// Orphan is one engine-side template namespace no snapshots row
// references, with the spares found next to it. It can never be
// cache-hit, restored from, or collected by the row-driven GC sweeps,
// so the doctor probe surfaces it and DropOrphans reclaims the space.
type Orphan struct {
	Family     engine.Family
	Connection string
	// Name is the orphaned template namespace: a database name for
	// name-scoped engines, an index or key prefix for ES and Redis.
	Name   string
	Spares []string
}

type OrphanAudit struct {
	Orphans  []Orphan
	Settled  []store.PendingCreate
	InFlight []store.PendingCreate
}

type pendingTemplates interface {
	ListPendingCreates(ctx context.Context, kind store.PendingKind) ([]store.PendingCreateRow, error)
	PendingCreateInFlight(r store.PendingCreateRow, now time.Time) (bool, error)
}

func sortedConnKeys[V any](m map[connKey]V) []connKey {
	return slices.SortedFunc(maps.Keys(m), func(a, b connKey) int {
		return cmp.Or(cmp.Compare(a.fam, b.fam), cmp.Compare(a.name, b.name))
	})
}

func FindOrphans(ctx context.Context, cfg *config.Config, st pendingTemplates, now time.Time) (OrphanAudit, error) {
	rows, err := st.ListPendingCreates(ctx, store.PendingTemplate)
	if err != nil {
		return OrphanAudit{}, err
	}
	var audit OrphanAudit
	groups := map[connKey][]store.PendingCreate{}
	for _, r := range rows {
		if r.Recorded {
			audit.Settled = append(audit.Settled, r.PendingCreate)
			continue
		}
		if !engineconn.Configured(cfg, r.Engine, r.Connection) {
			continue
		}
		inFlight, err := st.PendingCreateInFlight(r, now)
		if err != nil {
			return audit, err
		}
		if inFlight {
			audit.InFlight = append(audit.InFlight, r.PendingCreate)
			continue
		}
		k := connKey{r.Engine, r.Connection}
		groups[k] = append(groups[k], r.PendingCreate)
	}
	for _, k := range sortedConnKeys(groups) {
		conn, _, err := engineconn.Connect(ctx, cfg, k.fam, k.name)
		if err != nil {
			return audit, fmt.Errorf("connect %s %q to probe its pending templates: %w", k.fam, k.name, err)
		}
		err = auditPending(ctx, conn, k, groups[k], &audit)
		_ = conn.Close()
		if err != nil {
			return audit, err
		}
	}
	return audit, nil
}

func auditPending(ctx context.Context, conn engineconn.Conn, k connKey, pending []store.PendingCreate, audit *OrphanAudit) error {
	names := make([]string, len(pending))
	for i, p := range pending {
		names[i] = p.Name
	}
	live, err := existing(ctx, conn, names)
	if err != nil {
		return fmt.Errorf("probe the pending %s templates %v: %w", k.fam, names, err)
	}
	for _, p := range pending {
		spares, err := ExistingSpares(ctx, conn, k.fam, p.Name, 1)
		if err != nil {
			return err
		}
		if !live[p.Name] && len(spares) == 0 {
			audit.Settled = append(audit.Settled, p)
			continue
		}
		audit.Orphans = append(audit.Orphans, Orphan{Family: k.fam, Connection: k.name, Name: p.Name, Spares: spares})
	}
	return nil
}

func existing(ctx context.Context, conn engineconn.Conn, names []string) (map[string]bool, error) {
	out := make(map[string]bool, len(names))
	if prober, ok := conn.(engineconn.NameProber); ok {
		found, err := prober.ExistingNames(ctx, names)
		if err != nil {
			return nil, err
		}
		for _, n := range found {
			out[n] = true
		}
		return out, nil
	}
	for _, n := range names {
		ok, err := conn.Exists(ctx, n)
		if err != nil {
			return nil, fmt.Errorf("probe %s: %w", n, err)
		}
		out[n] = ok
	}
	return out, nil
}

// nameScopedTemplate matches the database names treeman derives for
// cached templates on name-scoped engines: the current `_tm_<hex16>`
// form, the legacy `_tm_tmpl_<engine>_<hex16>` form, and either's
// pre-warmed `_spare<n>` family members. Capture group 1 is the base
// template name, group 2 the spare suffix.
var nameScopedTemplate = regexp.MustCompile(`^(_tm_(?:tmpl_[a-z]+_)?[0-9a-f]{16})(_spare[0-9]+)?$`)

// esTemplatePrefix matches index names under an ES template prefix
// (`tm_<hex16>_<index>`); capture group 1 is the row-recorded prefix.
var esTemplatePrefix = regexp.MustCompile(`^(tm_[0-9a-f]{16}_)`)

// redisTemplatePrefix matches key prefixes under a Redis snapshot
// template (`_tm:<hex16>:…`); capture group 1 is the row-recorded
// prefix.
var redisTemplatePrefix = regexp.MustCompile(`^(_tm:[0-9a-f]{16}:)`)

var legacyFamilies = []engine.Family{
	engine.FamilyMySQL, engine.FamilyPostgres, engine.FamilyMongo, engine.FamilyES,
	engine.FamilyRedis,
}

type templateNames interface {
	ListAllTemplateNames(ctx context.Context) (map[string]bool, error)
	ListPendingCreates(ctx context.Context, kind store.PendingKind) ([]store.PendingCreateRow, error)
}

func FindLegacyOrphans(ctx context.Context, cfg *config.Config, st templateNames) (OrphanAudit, error) {
	known, err := st.ListAllTemplateNames(ctx)
	if err != nil {
		return OrphanAudit{}, fmt.Errorf("list snapshot rows: %w", err)
	}
	pending, err := st.ListPendingCreates(ctx, store.PendingTemplate)
	if err != nil {
		return OrphanAudit{}, err
	}
	var audit OrphanAudit
	for _, fam := range legacyFamilies {
		if !engineconn.Configured(cfg, fam, "") {
			continue
		}
		conn, _, err := engineconn.Connect(ctx, cfg, fam, "")
		if err != nil {
			return audit, fmt.Errorf("connect %s: %w", fam, err)
		}
		orphans, err := listLegacyOrphans(ctx, conn, fam, withPending(known, pending, fam))
		_ = conn.Close()
		if err != nil {
			return audit, fmt.Errorf("list %s templates: %w", fam, err)
		}
		audit.Orphans = append(audit.Orphans, orphans...)
	}
	return audit, nil
}

func withPending(known map[string]bool, pending []store.PendingCreateRow, fam engine.Family) map[string]bool {
	out := maps.Clone(known)
	for _, p := range pending {
		if p.Engine == fam && p.Connection == "" {
			out[p.Name] = true
		}
	}
	return out
}

func listLegacyOrphans(ctx context.Context, conn engineconn.Conn, fam engine.Family, known map[string]bool) ([]Orphan, error) {
	prefix, re := "_tm_", nameScopedTemplate
	switch fam {
	case engine.FamilyES:
		prefix, re = "tm_", esTemplatePrefix
	case engine.FamilyRedis:
		prefix, re = "_tm:", redisTemplatePrefix
	case engine.FamilyMySQL, engine.FamilyPostgres, engine.FamilyMongo, engine.FamilyS3, engine.FamilyFile:
	}
	names, err := conn.ListMatching(ctx, prefix)
	if err != nil {
		return nil, err
	}
	byBase := map[string]*Orphan{}
	var order []string
	for _, n := range names {
		m := re.FindStringSubmatch(n)
		if m == nil || known[m[1]] {
			continue
		}
		o, seen := byBase[m[1]]
		if !seen {
			o = &Orphan{Family: fam, Name: m[1]}
			byBase[m[1]] = o
			order = append(order, m[1])
		}
		if len(m) > 2 && m[2] != "" {
			o.Spares = append(o.Spares, n)
		}
	}
	slices.Sort(order)
	out := make([]Orphan, 0, len(order))
	for _, base := range order {
		out = append(out, *byBase[base])
	}
	return out, nil
}

type pendingClearer interface {
	ClearPendingCreate(ctx context.Context, p store.PendingCreate) error
}

func DropOrphans(ctx context.Context, cfg *config.Config, st pendingClearer, audit OrphanAudit) (dropped int, errs []error) {
	return dropOrphans(ctx, cfg, engineconn.Connect, st, audit)
}

func dropOrphans(
	ctx context.Context,
	cfg *config.Config,
	connect connectFunc,
	st pendingClearer,
	audit OrphanAudit,
) (dropped int, errs []error) {
	conns := map[connKey]engineconn.Conn{}
	defer func() {
		for _, c := range conns {
			_ = c.Close()
		}
	}()
	for _, o := range audit.Orphans {
		k := connKey{o.Family, o.Connection}
		conn, ok := conns[k]
		if !ok {
			c, configured, err := connect(ctx, cfg, o.Family, o.Connection)
			if !configured || err != nil {
				errs = append(errs, fmt.Errorf("connect %s %q: configured=%v err=%w", o.Family, o.Connection, configured, err))
				continue
			}
			conns[k] = c
			conn = c
		}
		if err := conn.DropSnapshot(ctx, o.Name); err != nil {
			errs = append(errs, fmt.Errorf("drop %s %s: %w", o.Family, o.Name, err))
			continue
		}
		if err := dropNames(ctx, conn, o.Family, o.Spares); err != nil {
			errs = append(errs, fmt.Errorf("drop the spares of %s %s: %w", o.Family, o.Name, err))
			continue
		}
		if err := st.ClearPendingCreate(ctx, store.PendingCreate{
			Kind: store.PendingTemplate, Engine: o.Family, Connection: o.Connection, Name: o.Name,
		}); err != nil {
			errs = append(errs, err)
			continue
		}
		dropped++
	}
	for _, p := range audit.Settled {
		if err := st.ClearPendingCreate(ctx, p); err != nil {
			errs = append(errs, err)
		}
	}
	return dropped, errs
}

func SpareCounts(ctx context.Context, cfg *config.Config, templates []store.SnapshotEvictionCandidate) (map[string]int, error) {
	return spareCounts(ctx, cfg, engineconn.Connect, templates)
}

func spareCounts(
	ctx context.Context,
	cfg *config.Config,
	connect connectFunc,
	templates []store.SnapshotEvictionCandidate,
) (map[string]int, error) {
	groups := map[connKey][]string{}
	for _, t := range templates {
		fam, ok := engine.Canonical(t.Engine)
		if !ok || !config.PrewarmCapableEngines[string(fam)] {
			continue
		}
		k := connKey{fam, t.Connection}
		groups[k] = append(groups[k], t.TemplateName)
	}
	out := map[string]int{}
	for _, k := range sortedConnKeys(groups) {
		if err := countSpares(ctx, cfg, connect, k, groups[k], out); err != nil {
			return nil, fmt.Errorf("count the %s %q spares: %w", k.fam, k.name, err)
		}
	}
	return out, nil
}

func countSpares(ctx context.Context, cfg *config.Config, connect connectFunc, k connKey, templates []string, out map[string]int) error {
	conn, configured, err := connect(ctx, cfg, k.fam, k.name)
	if !configured {
		return errors.New("connection not configured")
	}
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	prober, ok := conn.(engineconn.NameProber)
	if !ok {
		return fmt.Errorf("%s: the connection cannot probe spares by name", k.fam)
	}
	owner := map[string]string{}
	names := make([]string, 0, len(templates)*int(config.MaxPrewarm))
	for _, t := range templates {
		for _, n := range spareNames(t, 1) {
			owner[n] = t
			names = append(names, n)
		}
	}
	found, err := prober.ExistingNames(ctx, names)
	if err != nil {
		return err
	}
	for _, n := range found {
		out[owner[n]]++
	}
	return nil
}
