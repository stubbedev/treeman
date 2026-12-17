package worktree

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/test_socket"
	"github.com/stubbedev/treeman/pkg/rpc"
)

// withTempStore points TREEMAN_DB_PATH at a per-test temp sqlite,
// opens it, and returns the open *Store. The store is closed on
// test cleanup.
func withTempStore(t *testing.T) *store.Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "treeman.db")
	t.Setenv("TREEMAN_DB_PATH", dbPath)
	withoutDaemon(t)
	st, err := store.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func withoutDaemon(t *testing.T) {
	t.Helper()
	t.Setenv(rpc.SocketEnv, test_socket.Path(t, "no-daemon.sock"))
}
