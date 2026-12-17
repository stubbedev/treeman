package snapshot

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/db/engine_conn"
	"github.com/stubbedev/treeman/internal/engine"
	"github.com/stubbedev/treeman/internal/store"
)

// TestNameScopedTemplatePattern pins the orphan probe's name matcher:
// only treeman-derived template shapes match (current, legacy, spare
// family), and the captured base folds spares onto their template.
// User databases — whatever they're called — must never match.
func TestNameScopedTemplatePattern(t *testing.T) {
	cases := []struct {
		name string
		base string // "" = no match
	}{
		{"_tm_0123456789abcdef", "_tm_0123456789abcdef"},
		{"_tm_0123456789abcdef_spare1", "_tm_0123456789abcdef"},
		{"_tm_0123456789abcdef_spare16", "_tm_0123456789abcdef"},
		{"_tm_tmpl_mysql_0123456789abcdef", "_tm_tmpl_mysql_0123456789abcdef"},
		{"_tm_tmpl_postgres_0123456789abcdef_spare2", "_tm_tmpl_postgres_0123456789abcdef"},
		{"_tm_0123456789abcde", ""},        // 15 hex chars
		{"_tm_0123456789abcdefg", ""},      // 17th char not hex boundary
		{"_tm_0123456789abcdef_w1", ""},    // test-clone style suffix
		{"app_feature_x", ""},              // user DB
		{"tm_0123456789abcdef", ""},        // ES form must not match name-scoped
		{"_tm_XYZ4567890ABCDEF", ""},       // uppercase/non-hex
		{"_tm_0123456789abcdef_spare", ""}, // spare without slot
	}
	for _, tc := range cases {
		m := nameScopedTemplate.FindStringSubmatch(tc.name)
		got := ""
		if m != nil {
			got = m[1]
		}
		if got != tc.base {
			t.Errorf("nameScopedTemplate(%q) base = %q, want %q", tc.name, got, tc.base)
		}
	}
}

// TestESTemplatePrefixPattern: ES index names fold onto their
// row-recorded `tm_<hex16>_` prefix; user indexes never match.
func TestESTemplatePrefixPattern(t *testing.T) {
	cases := []struct {
		name string
		base string
	}{
		{"tm_0123456789abcdef_products", "tm_0123456789abcdef_"},
		{"tm_0123456789abcdef_orders_v2", "tm_0123456789abcdef_"},
		{"tm_0123456789abcde_products", ""}, // 15 hex chars
		{"team_metrics", ""},
		{"_tm_0123456789abcdef", ""}, // name-scoped form must not match ES
	}
	for _, tc := range cases {
		m := esTemplatePrefix.FindStringSubmatch(tc.name)
		got := ""
		if m != nil {
			got = m[1]
		}
		if got != tc.base {
			t.Errorf("esTemplatePrefix(%q) base = %q, want %q", tc.name, got, tc.base)
		}
	}
}

type namespaceConn struct {
	countingDropConn
	live   map[string]bool
	listed []string
	probes *int
}

func (c namespaceConn) Exists(_ context.Context, n string) (bool, error) { return c.live[n], nil }

func (c namespaceConn) ExistingNames(_ context.Context, names []string) ([]string, error) {
	*c.probes++
	var out []string
	for _, n := range names {
		if c.live[n] {
			out = append(out, n)
		}
	}
	return out, nil
}

func (c namespaceConn) ListMatching(context.Context, string) ([]string, error) { return c.listed, nil }

func TestAuditPendingProbesOnlyThePendingNames(t *testing.T) {
	const live, gone, spareOnly = "_tm_aaaaaaaaaaaaaaaa", "_tm_bbbbbbbbbbbbbbbb", "_tm_cccccccccccccccc"
	probes := 0
	conn := namespaceConn{
		live: map[string]bool{
			live: true, SpareName(live, 2): true,
			SpareName(spareOnly, 1): true,
			"_tm_dddddddddddddddd":  true,
		},
		probes: &probes,
	}
	k := connKey{engine.FamilyMySQL, ""}
	names := []string{live, gone, spareOnly}
	pending := make([]store.PendingCreateRow, 0, len(names))
	for _, n := range names {
		pending = append(pending, store.PendingCreateRow{Kind: store.PendingTemplate, Engine: k.fam, Name: n})
	}
	var audit OrphanAudit
	if err := auditPending(context.Background(), conn, k, pending, &audit); err != nil {
		t.Fatal(err)
	}
	want := []Orphan{
		{Family: k.fam, Name: live, Spares: []string{SpareName(live, 2)}, pending: &pending[0]},
		{Family: k.fam, Name: spareOnly, Spares: []string{SpareName(spareOnly, 1)}, pending: &pending[2]},
	}
	if !reflect.DeepEqual(audit.Orphans, want) {
		t.Errorf("orphans = %+v, want %+v (an unpending namespace is never looked at)", audit.Orphans, want)
	}
	if len(audit.Settled) != 1 || audit.Settled[0].Name != gone {
		t.Errorf("settled = %+v, want the create that left nothing behind", audit.Settled)
	}
	if probes != 1+len(pending) {
		t.Errorf("probed %d times, want one batch for the templates and one per template for its spares", probes)
	}
}

func TestLegacyOrphansFoldSparesOntoUnknownTemplates(t *testing.T) {
	const known, orphan = "_tm_aaaaaaaaaaaaaaaa", "_tm_bbbbbbbbbbbbbbbb"
	conn := namespaceConn{listed: []string{
		known, SpareName(known, 1),
		SpareName(orphan, 20), orphan,
		"_tm_user_database",
	}}
	got, err := listLegacyOrphans(context.Background(), conn, engine.FamilyMySQL, map[string]bool{known: true})
	if err != nil {
		t.Fatal(err)
	}
	want := []Orphan{{Family: engine.FamilyMySQL, Name: orphan, Spares: []string{SpareName(orphan, 20)}}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("legacy orphans = %+v, want %+v", got, want)
	}
}

func TestLegacySweepNeverListsAPendingTemplate(t *testing.T) {
	const pending, onReplica = "_tm_aaaaaaaaaaaaaaaa", "_tm_bbbbbbbbbbbbbbbb"
	conn := namespaceConn{listed: []string{pending, SpareName(pending, 1), onReplica}}
	known := withPending(map[string]bool{}, []store.PendingCreateRow{
		{Kind: store.PendingTemplate, Engine: engine.FamilyMySQL, Name: pending},
		{Kind: store.PendingTemplate, Engine: engine.FamilyPostgres, Name: onReplica},
		{
			Kind:       store.PendingTemplate,
			Engine:     engine.FamilyMySQL,
			Connection: "replica",
			Name:       onReplica,
		},
	}, engine.FamilyMySQL)
	got, err := listLegacyOrphans(context.Background(), conn, engine.FamilyMySQL, known)
	if err != nil {
		t.Fatal(err)
	}
	want := []Orphan{{Family: engine.FamilyMySQL, Name: onReplica}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("legacy orphans = %+v, want %+v (a create treeman wrote ahead on this server is FindOrphans' to judge)", got, want)
	}
}

func TestFixLeavesATemplateWhoseCreateIsStillRunning(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	tpl := filepath.Join(t.TempDir(), "_tm_eeeeeeeeeeeeeeee.db")
	if err := os.WriteFile(tpl, []byte("half-built"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	pc := store.PendingCreate{Kind: store.PendingTemplate, Engine: engine.FamilyFile, Name: tpl}
	end, err := st.BeginPendingCreate(ctx, pc)
	if err != nil {
		t.Fatal(err)
	}
	afterLease := time.Now().Add(store.PendingCreateLease + time.Minute)

	fix := func(what string, now time.Time) OrphanAudit {
		t.Helper()
		audit, err := FindOrphans(ctx, cfg, st, now)
		if err != nil {
			t.Fatalf("%s: find orphans: %v", what, err)
		}
		if _, errs := DropOrphans(ctx, cfg, st, audit); len(errs) > 0 {
			t.Fatalf("%s: drop orphans: %v", what, errs)
		}
		return audit
	}
	stillRunning := func(what string, audit OrphanAudit) {
		t.Helper()
		if len(audit.Orphans) != 0 || len(audit.InFlight) != 1 || audit.InFlight[0].Name != tpl {
			t.Errorf("%s: audit = %+v; want the create reported in flight, not orphaned", what, audit)
		}
		if _, err := os.Stat(tpl); err != nil {
			t.Errorf("%s: the template being built was dropped: %v", what, err)
		}
		if rows, err := st.ListPendingCreates(ctx, store.PendingTemplate); err != nil || len(rows) != 1 {
			t.Errorf("%s: pending creates = %+v, %v; the running create must stay written ahead", what, rows, err)
		}
	}

	stillRunning("creator holds the lock past the lease", fix("held", afterLease))
	end()
	stillRunning("creator gone, younger than the lease", fix("young", time.Now()))

	audit := fix("stranded", afterLease)
	if len(audit.Orphans) != 1 || audit.Orphans[0].Name != tpl {
		t.Fatalf("audit = %+v; want the stranded create orphaned once its creator is gone and its lease ran out", audit)
	}
	if _, err := os.Stat(tpl); !os.IsNotExist(err) {
		t.Errorf("the stranded template survived the fix: %v", err)
	}
}

func writeAheadStale(t *testing.T, st *store.Store, p store.PendingCreate) {
	t.Helper()
	if _, err := st.DB.ExecContext(context.Background(),
		`INSERT INTO pending_creates(kind, engine, connection, name, created_at) VALUES (?, ?, ?, ?, ?)`,
		p.Kind, p.Engine, p.Connection, p.Name, time.Now().Add(-2*store.PendingCreateLease).UnixMilli()); err != nil {
		t.Fatalf("write ahead the stale pending %s %s: %v", p.Kind, p.Name, err)
	}
}

func TestDropLeavesATemplateWhoseCreateBeginsAfterTheAudit(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	tpl := filepath.Join(t.TempDir(), "_tm_abababababababab.db")
	if err := os.WriteFile(tpl, []byte("stranded"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	pc := store.PendingCreate{Kind: store.PendingTemplate, Engine: engine.FamilyFile, Name: tpl}
	writeAheadStale(t, st, pc)
	audit, err := FindOrphans(ctx, cfg, st, time.Now())
	if err != nil || len(audit.Orphans) != 1 {
		t.Fatalf("audit = %+v, %v; want the stranded create orphaned", audit, err)
	}
	end, err := st.BeginPendingCreate(ctx, pc)
	if err != nil {
		t.Fatal(err)
	}

	kept := func(what string) {
		t.Helper()
		if dropped, errs := DropOrphans(ctx, cfg, st, audit); dropped != 0 || len(errs) > 0 {
			t.Errorf("%s: DropOrphans = %d, %v; want nothing dropped", what, dropped, errs)
		}
		if _, err := os.Stat(tpl); err != nil {
			t.Errorf("%s: the template of the create that began after the audit was dropped: %v", what, err)
		}
		if rows, err := st.ListPendingCreates(ctx, store.PendingTemplate); err != nil || len(rows) != 1 {
			t.Errorf("%s: pending creates = %+v, %v; want the new create's record kept", what, rows, err)
		}
	}
	kept("create holds its lock")
	end()
	kept("create finished after the audit")
}

func TestLegacyDropLeavesATemplateWhoseCreateStartsAfterTheAudit(t *testing.T) {
	ctx := context.Background()
	const tpl = "_tm_acacacacacacacac"
	dropped := &[]string{}
	connect := func(context.Context, *config.Config, engine.Family, string) (engine_conn.Conn, bool, error) {
		return namespaceConn{mu: &sync.Mutex{}, dropped: dropped}, true, nil
	}
	orphans, err := listLegacyOrphans(ctx, namespaceConn{listed: []string{tpl}}, engine.FamilyMySQL, map[string]bool{})
	if err != nil || len(orphans) != 1 {
		t.Fatalf("legacy orphans = %+v, %v; want the unrecorded template", orphans, err)
	}
	audit := OrphanAudit{Orphans: orphans}
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	end, err := st.BeginPendingCreate(ctx, store.PendingCreate{Kind: store.PendingTemplate, Engine: engine.FamilyMySQL, Name: tpl})
	if err != nil {
		t.Fatal(err)
	}

	kept := func(what string) {
		t.Helper()
		if n, errs := dropOrphans(ctx, &config.Config{}, connect, st, audit); n != 0 || len(errs) > 0 || len(*dropped) != 0 {
			t.Errorf("%s: dropOrphans = %d, %v, dropped %v; want the template kept", what, n, errs, *dropped)
		}
	}
	kept("create holds its lock")
	if err := st.RecordSnapshot(ctx, store.SnapshotRecord{
		Fingerprint: "fp-legacy", Engine: "mysql", SourceDB: "app", TemplateName: tpl,
	}); err != nil {
		t.Fatal(err)
	}
	end()
	kept("create recorded its template")
}

func TestSparesOnANamedConnectionAreCountedAndDroppedWithTheirTemplate(t *testing.T) {
	ctx := context.Background()
	const tpl, replica = "_tm_ffffffffffffffff", "replica"
	spares := []string{SpareName(tpl, 1), SpareName(tpl, 2)}
	dropped := &[]string{}
	probes := 0
	connect := func(_ context.Context, _ *config.Config, _ engine.Family, name string) (engine_conn.Conn, bool, error) {
		if name != replica {
			return nil, false, nil
		}
		return namespaceConn{
			mu:      &sync.Mutex{},
			dropped: dropped,
			live:    map[string]bool{tpl: true, spares[0]: true, spares[1]: true},
			probes:  &probes,
		}, true, nil
	}
	cfg := &config.Config{}
	counts, err := spareCounts(ctx, cfg, connect, []store.SnapshotEvictionCandidate{
		{Engine: "mysql", TemplateName: tpl, Connection: replica},
	})
	if err != nil || counts[tpl] != len(spares) {
		t.Fatalf("spare counts = %v, %v; want the %d spares on the %s connection", counts, err, len(spares), replica)
	}
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	audit := OrphanAudit{Orphans: []Orphan{{Family: engine.FamilyMySQL, Connection: replica, Name: tpl, Spares: spares}}}
	n, errs := dropOrphans(ctx, cfg, connect, st, audit)
	if n != 1 || len(errs) > 0 {
		t.Fatalf("dropOrphans = %d, %v; want the orphan dropped on %s", n, errs, replica)
	}
	if want := append([]string{tpl}, spares...); !reflect.DeepEqual(*dropped, want) {
		t.Errorf("dropped %v; want the template with its spares %v", *dropped, want)
	}
}
