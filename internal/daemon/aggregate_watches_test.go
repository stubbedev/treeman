package daemon

import (
	"testing"

	"github.com/stubbedev/treeman/internal/config"
)

// TestAggregateWatchesTagsByDB asserts every input glob is projected
// into a WatcherPath tagged with the owning store id and its label, in StoreIDs order.
func TestAggregateWatchesTagsByDB(t *testing.T) {
	cfg := &config.Config{
		Stores: map[string]config.StoreConfig{
			"mysql": {
				Engine: "mysql",
				Inputs: []config.Input{
					{Glob: "db1/migrations/**/*.sql", Label: "migrations"},
					{Glob: "db1/fixtures/**/*.yaml", Label: "fixtures"},
				},
			},
			"postgres": {
				Engine: "postgres",
				Inputs: []config.Input{
					{Glob: "db2/migrations/**/*.sql"}, // no label
				},
			},
		},
	}
	out := aggregateWatches(cfg)
	if len(out) != 3 {
		t.Fatalf("paths=%d, want 3", len(out))
	}
	cases := []struct {
		idx   int
		glob  string
		store string
		label string
	}{
		{0, "db1/migrations/**/*.sql", "mysql", "migrations"},
		{1, "db1/fixtures/**/*.yaml", "mysql", "fixtures"},
		{2, "db2/migrations/**/*.sql", "postgres", ""},
	}
	for _, c := range cases {
		got := out[c.idx]
		if got.Glob != c.glob {
			t.Errorf("paths[%d].glob = %q, want %q", c.idx, got.Glob, c.glob)
		}
		if got.Store != c.store {
			t.Errorf("paths[%d].Store = %q, want %q", c.idx, got.Store, c.store)
		}
		if got.Label != c.label {
			t.Errorf("paths[%d].Label = %q, want %q", c.idx, got.Label, c.label)
		}
	}
}
