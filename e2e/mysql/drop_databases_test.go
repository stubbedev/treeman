//go:build e2e

package mysql_e2e

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	dbmysql "github.com/stubbedev/treeman/internal/db/mysql"
)

func createLinkedSchemas(ctx context.Context, t *testing.T, admin *dbmysql.Driver, chains [][]string) {
	t.Helper()
	for _, chain := range chains {
		createSchemas(ctx, t, admin, chain...)
		for i, n := range chain {
			stmts := []string{
				"CREATE TABLE `" + n + "`.parent (id INT PRIMARY KEY) ENGINE=InnoDB",
				"CREATE TABLE `" + n + "`.child (id INT PRIMARY KEY, parent_id INT, " +
					"FOREIGN KEY (parent_id) REFERENCES `" + n + "`.parent (id)) ENGINE=InnoDB",
			}
			if i > 0 {
				prev := chain[i-1]
				stmts = append(stmts, "CREATE TABLE `"+prev+"`.next_link (id INT PRIMARY KEY, parent_id INT, "+
					"FOREIGN KEY (parent_id) REFERENCES `"+n+"`.parent (id)) ENGINE=InnoDB")
			}
			for _, s := range stmts {
				if _, err := admin.DB.ExecContext(ctx, s); err != nil {
					t.Fatalf("%s: %v", s, err)
				}
			}
		}
	}
}

type barrierGate struct {
	mu     sync.Mutex
	want   int
	active int
	peak   int
	full   chan struct{}
}

func newBarrierGate(want int) *barrierGate {
	return &barrierGate{want: want, full: make(chan struct{})}
}

func (g *barrierGate) admit(ctx context.Context) (func(), error) {
	g.mu.Lock()
	g.active++
	g.peak = max(g.peak, g.active)
	if g.active == g.want {
		close(g.full)
	}
	g.mu.Unlock()
	select {
	case <-g.full:
	case <-ctx.Done():
		return nil, fmt.Errorf("only %d of %d drops ran at once: %w", g.peakSeen(), g.want, ctx.Err())
	}
	return func() {
		g.mu.Lock()
		g.active--
		g.mu.Unlock()
	}, nil
}

func (g *barrierGate) peakSeen() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.peak
}

func TestDropDatabasesDropsLinkedSchemasTogetherAndUnlinkedOnesConcurrently(t *testing.T) {
	waitMySQL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	admin, err := dbmysql.Connect(ctx, *buildConfig().Connections.Mysql)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })

	chains := make([][]string, 3)
	var names []string
	for c := range chains {
		for i := range 3 {
			n := fmt.Sprintf("tm_fk_drop_%d_%d", c, i)
			chains[c] = append(chains[c], n)
			names = append(names, n)
		}
	}
	createLinkedSchemas(ctx, t, admin, chains)

	gate := newBarrierGate(len(chains))
	admitCtx, cancelAdmit := context.WithTimeout(ctx, 30*time.Second)
	defer cancelAdmit()
	dropped, err := admin.DropDatabases(admitCtx, names, gate.admit)
	if err != nil {
		t.Fatalf("drop the linked schemas: %v", err)
	}
	if !slices.Equal(dropped, names) {
		t.Errorf("dropped = %v, want every schema %v", dropped, names)
	}
	if p := gate.peakSeen(); p != len(chains) {
		t.Errorf("peak concurrent drops = %d, want one per linked chain, %d at once", p, len(chains))
	}
	for _, n := range names {
		if schemaExists(ctx, t, admin, n) {
			t.Errorf("%s survived its drop", n)
		}
	}
}
