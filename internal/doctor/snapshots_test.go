package doctor

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/store"
)

func TestSnapshotsCheckFailsOnAnUnreadableSnapshotTable(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "treeman.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := st.EnsureRepo(ctx, "/tmp/repo", "repo"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.ExecContext(ctx, "DROP TABLE snapshots"); err != nil {
		t.Fatal(err)
	}
	got := checkSnapshots(ctx, &config.Config{}, st, "/tmp/repo", Commands{Rerun: "doctor", Fix: "doctor --fix"})
	if got.Status != StatusFail || !strings.Contains(got.Detail, "/tmp/repo") {
		t.Fatalf("an unreadable snapshot table must fail the check naming the repo, not report a zero total; got %+v", got)
	}
}
