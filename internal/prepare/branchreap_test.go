package prepare

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/engine"
	"github.com/stubbedev/treeman/internal/store"
)

// TestESDurablePrefix pins the orphan-reconcile classifier: it must recognise a
// treeman ES branch durable ("tmbs_<16hex>_…") and its family prefix, and must
// reject every other ES index family the reconcile must never touch — snapshot
// cache (`tm_`), active clones (`kho_`), and base data (`client_*`/`dev_*`). A
// false positive here would drop live or cached data.
func TestESDurablePrefix(t *testing.T) {
	cases := []struct {
		name       string
		index      string
		wantPrefix string
		wantOK     bool
	}{
		{"durable with appended index", "tmbs_eef6294a51701034__client_48_category_232_pim_end", "tmbs_eef6294a51701034_", true},
		{"durable bare prefix", "tmbs_1a7984f692fa4bab_", "tmbs_1a7984f692fa4bab_", true},
		{"snapshot cache template rejected", "tm_eef6294a51701034_client_48", "", false},
		{"active clone rejected", "kho_kon_12660_client_44_category_210_pim_end", "", false},
		{"base files alias rejected", "client_411_files_alias", "", false},
		{"base dev index rejected", "dev_client_48_category_232_pim_tree", "", false},
		{"hash too short rejected", "tmbs_abc_client", "", false},
		{"non-hex hash rejected", "tmbs_zzzzzzzzzzzzzzzz_client", "", false},
		{"missing trailing underscore rejected", "tmbs_eef6294a51701034client", "", false},
		{"empty rejected", "", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := esDurablePrefix(tc.index)
			if ok != tc.wantOK || got != tc.wantPrefix {
				t.Fatalf("esDurablePrefix(%q) = (%q, %t), want (%q, %t)",
					tc.index, got, ok, tc.wantPrefix, tc.wantOK)
			}
		})
	}
}

// TestDurableFamily pins the untracked-durable classifier: only names that
// are EXACTLY a durable spelling for the engine are candidates. A user
// database that merely starts with the marker, a snapshot-cache template, or
// an active namespace must never be classified as a durable.
func TestDurableFamily(t *testing.T) {
	cases := []struct {
		eng, name, want string
		ok              bool
	}{
		{"mysql", "_tmbs_472a70bcdcaf376e", "_tmbs_472a70bcdcaf376e", true},
		{"postgres", "_tmbs_472a70bcdcaf376e", "_tmbs_472a70bcdcaf376e", true},
		{"mongodb", "_tmbs_42a1486876c3f122", "_tmbs_42a1486876c3f122", true},
		{"s3", "tmbs-a5c39fdc93ed9974", "tmbs-a5c39fdc93ed9974", true},
		{"elasticsearch", "tmbs_d5f5a4d6a4833f19__client_1", "tmbs_d5f5a4d6a4833f19_", true},
		{"mysql", "_tmbs_472a70bcdcaf376e_extra", "", false},
		{"mysql", "_tmbs_472a70bcdcaf376", "", false},
		{"mysql", "_tmbs_472A70BCDCAF376E", "", false},
		{"mysql", "_tm_472a70bcdcaf376e", "", false},
		{"mysql", "kontainer", "", false},
		{"s3", "tmbs-a5c39fdc93ed9974-media", "", false},
		{"s3", "kontainer-dev-admin", "", false},
		{"redis", "_tmbs:472a70bcdcaf376e:", "", false},
	}
	for _, tc := range cases {
		got, ok := durableFamily(tc.eng, tc.name)
		if ok != tc.ok || got != tc.want {
			t.Errorf("durableFamily(%q, %q) = (%q, %t), want (%q, %t)", tc.eng, tc.name, got, ok, tc.want, tc.ok)
		}
	}
}

func TestPendingByTargetKeepsOnlyConfiguredTargets(t *testing.T) {
	row := func(eng engine.Family, conn, name string) store.PendingCreateRow {
		return store.PendingCreateRow{
			Kind: store.PendingDurable, Engine: eng, Connection: conn, Name: name,
		}
	}
	mysqlMain := durableTarget{"mysql", ""}
	got := pendingByTarget([]store.PendingCreateRow{
		row(engine.FamilyMySQL, "", "_tmbs_main"),
		row(engine.FamilyMySQL, "other", "_tmbs_elsewhere"),
		row(engine.FamilyPostgres, "", "_tmbs_unconfigured"),
	}, map[durableTarget]bool{mysqlMain: true})
	if len(got) != 1 || len(got[mysqlMain]) != 1 || got[mysqlMain][0].Name != "_tmbs_main" {
		t.Fatalf("grouped = %+v; want only the capture on a configured target", got)
	}
}

type probingNS struct {
	*fakeNS
	probes int
	drops  []string
}

func (p *probingNS) Exists(ctx context.Context, ns string) (bool, error) {
	p.probes++
	return p.fakeNS.Exists(ctx, ns)
}

func (p *probingNS) DropDurable(_ context.Context, durable string) error {
	p.drops = append(p.drops, durable)
	return nil
}

func TestReapPendingDurablesProbesOnlyPendingNames(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	fake := newFakeNS()
	fake.data["_tmbs_stranded"] = map[string]string{"a": "1"}
	fake.data["_tmbs_recorded"] = map[string]string{"a": "1"}
	fake.data["_tmbs_unrelated"] = map[string]string{"a": "1"}
	ns := &probingNS{fakeNS: fake}
	be := &branchEngine{drv: ns, engine: "mysql"}
	recorded := map[string]bool{"_tmbs_stranded": false, "_tmbs_gone": false, "_tmbs_recorded": true}
	for name := range recorded {
		end, err := st.BeginPendingCreate(ctx, store.PendingCreate{Kind: store.PendingDurable, Engine: engine.FamilyMySQL, Name: name})
		if err != nil {
			t.Fatal(err)
		}
		end()
	}
	pending, err := st.ListPendingCreates(ctx, store.PendingDurable)
	if err != nil {
		t.Fatal(err)
	}
	for i := range pending {
		pending[i].Recorded = recorded[pending[i].Name]
	}
	reapPendingDurables(ctx, be, st, 0, pending, time.Now().Add(store.PendingCreateLease+time.Minute))
	if !slices.Equal(ns.drops, []string{"_tmbs_stranded"}) {
		t.Errorf("dropped %v; want only the stranded capture (a recorded one is tracked, the unrelated one never pending)", ns.drops)
	}
	if ns.probes != 2 {
		t.Errorf("probed %d names; want one probe per unrecorded pending capture", ns.probes)
	}
	left, err := st.ListPendingCreates(ctx, store.PendingDurable)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Errorf("pending captures left %+v; every settled one must be cleared", left)
	}
}

func TestReapPendingDurablesLeavesACaptureInFlight(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	fake := newFakeNS()
	fake.data["_tmbs_young"] = map[string]string{"a": "1"}
	fake.data["_tmbs_held"] = map[string]string{"a": "1"}
	ns := &probingNS{fakeNS: fake}
	be := &branchEngine{drv: ns, engine: "mysql"}
	begin := func(name string) (store.PendingCreateRow, func()) {
		pc := store.PendingCreate{Kind: store.PendingDurable, Engine: engine.FamilyMySQL, Name: name}
		end, err := st.BeginPendingCreate(ctx, pc)
		if err != nil {
			t.Fatal(err)
		}
		pc.CreatedAt = time.Now().UnixMilli()
		return store.PendingCreateRow{PendingCreate: pc}, end
	}
	young, endYoung := begin("_tmbs_young")
	endYoung()
	held, endHeld := begin("_tmbs_held")
	defer endHeld()

	reapPendingDurables(ctx, be, st, 0, []store.PendingCreateRow{young}, time.Now())
	reapPendingDurables(ctx, be, st, 0, []store.PendingCreateRow{held}, time.Now().Add(store.PendingCreateLease+time.Minute))
	if len(ns.drops) != 0 {
		t.Errorf("dropped %v; a capture younger than the lease or whose creator holds its lock is still running", ns.drops)
	}
	left, err := st.ListPendingCreates(ctx, store.PendingDurable)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 2 {
		t.Errorf("pending captures left %+v; both in-flight captures must stay pending", left)
	}
}

func TestReapPendingDurablesLeavesACaptureThatBeginsAfterTheListing(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	const name = "_tmbs_retaken"
	fake := newFakeNS()
	fake.data[name] = map[string]string{"a": "1"}
	ns := &probingNS{fakeNS: fake}
	be := &branchEngine{drv: ns, engine: "mysql"}
	pc := store.PendingCreate{Kind: store.PendingDurable, Engine: engine.FamilyMySQL, Name: name}
	end, err := st.BeginPendingCreate(ctx, pc)
	if err != nil {
		t.Fatal(err)
	}
	end()
	pending, err := st.ListPendingCreates(ctx, store.PendingDurable)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending captures = %+v, %v", pending, err)
	}
	end, err = st.BeginPendingCreate(ctx, pc)
	if err != nil {
		t.Fatal(err)
	}
	defer end()

	reapPendingDurables(ctx, be, st, 0, pending, time.Now().Add(store.PendingCreateLease+time.Minute))
	if len(ns.drops) != 0 || ns.probes != 0 {
		t.Errorf("dropped %v after %d probes; a capture that took its lock after the listing is still running", ns.drops, ns.probes)
	}
	if left, err := st.ListPendingCreates(ctx, store.PendingDurable); err != nil || len(left) != 1 {
		t.Errorf("pending captures left %+v, %v; the running capture must stay pending", left, err)
	}
}

type lockCheckingNS struct {
	*probingNS
	st      *store.Store
	pending store.PendingCreate
	taken   bool
}

func (n *lockCheckingNS) Exists(ctx context.Context, ns string) (bool, error) {
	release, ok, err := n.st.TryLockPendingCreate(n.pending)
	if err != nil {
		return false, err
	}
	if ok {
		n.taken = true
		release()
	}
	return n.probingNS.Exists(ctx, ns)
}

func TestReapPendingDurablesHoldsTheCaptureLockAcrossTheDrop(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	const name = "_tmbs_stranded"
	fake := newFakeNS()
	fake.data[name] = map[string]string{"a": "1"}
	pc := store.PendingCreate{Kind: store.PendingDurable, Engine: engine.FamilyMySQL, Name: name}
	ns := &lockCheckingNS{probingNS: &probingNS{fakeNS: fake}, st: st, pending: pc}
	be := &branchEngine{drv: ns, engine: "mysql"}
	end, err := st.BeginPendingCreate(ctx, pc)
	if err != nil {
		t.Fatal(err)
	}
	end()
	pending, err := st.ListPendingCreates(ctx, store.PendingDurable)
	if err != nil {
		t.Fatal(err)
	}

	reapPendingDurables(ctx, be, st, 0, pending, time.Now().Add(store.PendingCreateLease+time.Minute))
	if ns.taken {
		t.Error("a capture took its lock between the reaper's check and its drop")
	}
	if !slices.Equal(ns.drops, []string{name}) {
		t.Errorf("dropped %v; want the stranded capture", ns.drops)
	}
	if left, err := st.ListPendingCreates(ctx, store.PendingDurable); err != nil || len(left) != 0 {
		t.Errorf("pending captures left %+v, %v; want the stranded one cleared", left, err)
	}
}
