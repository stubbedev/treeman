package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/snapshot"
	"github.com/stubbedev/treeman/internal/store"
)

func TestBackfillSetsTheConnectionOfPreConnectionSnapshots(t *testing.T) {
	st, cleanup := setup(t)
	defer cleanup()
	ctx := context.Background()
	repo := t.TempDir()
	doc := `auto_fetch:
  enabled: false
connections:
  mysql:
    primary:
      host: db-main
      user: app
    replica:
      host: db-replica
      user: app
databases:
  - engine: mysql
    name_template: "app_{slug}"
    connection: primary
  - engine: mysql
    name_template: "reports_{slug}"
    connection: replica
`
	if err := os.WriteFile(filepath.Join(repo, ".treeman.yaml"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	repoID, err := st.Store.EnsureRepo(ctx, repo, "repo")
	if err != nil {
		t.Fatal(err)
	}
	lock := map[string]string{"composer.lock": "abc"}
	onReplica := snapshot.New("mysql", "8.0", "replica", "", "", "", lock)
	unprovable := snapshot.New("mysql", "7.9", "retired", "", "", "", lock)
	for _, key := range []snapshot.Key{onReplica, unprovable} {
		if err := st.Store.RecordSnapshot(ctx, store.SnapshotRecord{
			Fingerprint: key.Fingerprint(), Engine: "mysql", EngineVersion: key.EngineVersion, SourceDB: "app",
			TemplateName: key.TemplateName(), LockfileHashes: lock, RepoID: repoID,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.Store.DB.ExecContext(
			ctx,
			`INSERT INTO snapshot_connection_backfill(fingerprint) VALUES (?)`,
			key.Fingerprint(),
		); err != nil {
			t.Fatal(err)
		}
	}

	errs := backfillSnapshotConnections(ctx, st.Store)
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), unprovable.Fingerprint()) ||
		!strings.Contains(errs[0].Error(), "refusing to guess") {
		t.Fatalf("errors = %v; want exactly one refusal, for the snapshot no configured connection proves", errs)
	}
	rec, err := st.Store.LookupSnapshot(ctx, onReplica.Fingerprint())
	if err != nil || rec == nil || rec.Connection != "replica" {
		t.Fatalf("snapshot built on replica = %+v, %v; want its connection backfilled", rec, err)
	}
	rec, err = st.Store.LookupSnapshot(ctx, unprovable.Fingerprint())
	if err != nil || rec == nil || rec.Connection != "" {
		t.Fatalf("ambiguous snapshot = %+v, %v; want it left unchanged", rec, err)
	}
	left, err := st.Store.ListConnectionBackfill(ctx)
	if err != nil || len(left) != 1 || left[0].Fingerprint != unprovable.Fingerprint() {
		t.Fatalf("queued after backfill = %+v, %v; want only the refused snapshot, retried next start", left, err)
	}
}

func TestLoadRepoConfigNamesAMissingOrUnregisteredOwner(t *testing.T) {
	st, cleanup := setup(t)
	defer cleanup()
	ctx := context.Background()
	for _, tc := range []struct {
		repoID int64
		want   string
	}{
		{0, "no repo owns it"},
		{4242, "no repo with id 4242"},
	} {
		if rc := loadRepoConfig(ctx, st.Store, tc.repoID); rc.err == nil || !strings.Contains(rc.err.Error(), tc.want) {
			t.Errorf("loadRepoConfig(%d) error = %v; want one containing %q", tc.repoID, rc.err, tc.want)
		}
	}
}
