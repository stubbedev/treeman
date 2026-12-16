package store

import (
	"context"
	"testing"
)

func TestBranchMigratedRoundTrip(t *testing.T) {
	ctx := context.Background()
	st, _, wtID := openTestStoreWithWt(t)

	// No record yet.
	if _, ok, err := st.GetBranchMigrated(ctx, wtID, "app", "develop"); err != nil || ok {
		t.Fatalf("expected no record, got ok=%t err=%v", ok, err)
	}

	// Set → read back.
	if err := st.SetBranchMigrated(ctx, wtID, "app", "develop", "fp1"); err != nil {
		t.Fatal(err)
	}
	got, ok, err := st.GetBranchMigrated(ctx, wtID, "app", "develop")
	if err != nil || !ok || got != "fp1" {
		t.Fatalf("got=%q ok=%t err=%v, want fp1", got, ok, err)
	}

	// Per-branch isolation: a different branch is independent.
	if err := st.SetBranchMigrated(ctx, wtID, "app", "feature", "fp2"); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := st.GetBranchMigrated(ctx, wtID, "app", "develop"); got != "fp1" {
		t.Errorf("develop fingerprint leaked: %q", got)
	}

	// Upsert overwrites the same (wt, db_key, branch).
	if err := st.SetBranchMigrated(ctx, wtID, "app", "develop", "fp1b"); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := st.GetBranchMigrated(ctx, wtID, "app", "develop"); got != "fp1b" {
		t.Errorf("after upsert got %q, want fp1b", got)
	}

	// ClearForKey wipes every branch of one db_key.
	if err := st.ClearBranchMigratedForKey(ctx, wtID, "app"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := st.GetBranchMigrated(ctx, wtID, "app", "develop"); ok {
		t.Error("develop record should be cleared")
	}
	if _, ok, _ := st.GetBranchMigrated(ctx, wtID, "app", "feature"); ok {
		t.Error("feature record should be cleared by ForKey")
	}

	// ClearForWorktree wipes a second db_key too.
	if err := st.SetBranchMigrated(ctx, wtID, "other", "develop", "fp3"); err != nil {
		t.Fatal(err)
	}
	if err := st.ClearBranchMigratedForWorktree(ctx, wtID); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := st.GetBranchMigrated(ctx, wtID, "other", "develop"); ok {
		t.Error("ForWorktree should clear every db_key")
	}
}

func TestActiveMigratedFP(t *testing.T) {
	ctx := context.Background()
	st, repoID, wtID := openTestStoreWithWt(t)

	if _, ok, err := st.ActiveMigratedFP(ctx, repoID, "app_a"); err != nil || ok {
		t.Fatalf("no owner: ok=%t err=%v, want unknown", ok, err)
	}
	if err := st.SetActiveBranch(ctx, repoID, wtID, "app_a", "develop", "mysql"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := st.ActiveMigratedFP(ctx, repoID, "app_a"); err != nil || ok {
		t.Fatalf("owner never migrated: ok=%t err=%v, want unknown", ok, err)
	}
	if err := st.SetBranchMigrated(ctx, wtID, "app_a", "feature", "fp-other"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := st.ActiveMigratedFP(ctx, repoID, "app_a"); err != nil || ok {
		t.Fatalf("only another branch migrated: ok=%t err=%v, want unknown", ok, err)
	}
	if err := st.SetBranchMigrated(ctx, wtID, "app_a", "develop", "fp-A"); err != nil {
		t.Fatal(err)
	}
	if fp, ok, err := st.ActiveMigratedFP(ctx, repoID, "app_a"); err != nil || !ok || fp != "fp-A" {
		t.Fatalf("got %q ok=%t err=%v, want fp-A", fp, ok, err)
	}
	if _, ok, err := st.ActiveMigratedFP(ctx, repoID+1, "app_a"); err != nil || ok {
		t.Fatalf("other repo: ok=%t err=%v, want unknown", ok, err)
	}
}

func TestClearBranchMigratedDropsOneBranch(t *testing.T) {
	ctx := context.Background()
	st, _, wtID := openTestStoreWithWt(t)
	for _, b := range []string{"develop", "feature"} {
		if err := st.SetBranchMigrated(ctx, wtID, "app", b, "fp-"+b); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.ClearBranchMigrated(ctx, wtID, "app", "develop"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := st.GetBranchMigrated(ctx, wtID, "app", "develop"); err != nil || ok {
		t.Fatalf("develop still recorded (ok=%t err=%v)", ok, err)
	}
	if got, ok, err := st.GetBranchMigrated(ctx, wtID, "app", "feature"); err != nil || !ok || got != "fp-feature" {
		t.Fatalf("feature = %q ok=%t err=%v, want fp-feature kept", got, ok, err)
	}
}
