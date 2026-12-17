package snapshot

import (
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/store"
)

func connectionless(connection string) store.ConnectionlessSnapshot {
	lock := map[string]string{"composer.lock": "abc"}
	key := New("mysql", "8.0", connection, "", "", "dump", lock)
	return store.ConnectionlessSnapshot{
		Fingerprint: key.Fingerprint(), Engine: "mysql", EngineVersion: "8.0", DumpHash: "dump", LockfileHashes: lock,
	}
}

func TestOwningConnectionComesFromTheConfiguredDatabase(t *testing.T) {
	two := &config.Config{Stores: map[string]config.StoreConfig{
		"mysql": {
			Engine: "mysql",
		},
		"mariadb":  {Engine: "mariadb", Connection: "replica"},
		"postgres": {Engine: "postgres", Connection: "pg"},
	}}
	one := &config.Config{Stores: map[string]config.StoreConfig{"mysql": {Engine: "mysql", Connection: "replica"}}}
	for _, c := range []struct {
		what string
		row  store.ConnectionlessSnapshot
		cfg  *config.Config
		want string
	}{
		{"the fingerprint proves a named connection", connectionless("replica"), two, "replica"},
		{"the fingerprint proves the default connection", connectionless(""), two, ""},
		{"the only connection the repo configures the engine on", connectionless("gone"), one, "replica"},
	} {
		got, err := OwningConnection(c.row, c.cfg)
		if err != nil || got != c.want {
			t.Errorf("%s: OwningConnection = %q, %v; want %q", c.what, got, err, c.want)
		}
	}
}

func TestOwningConnectionRefusesToGuess(t *testing.T) {
	two := &config.Config{
		Stores: map[string]config.StoreConfig{"mysql": {Engine: "mysql"}, "mysql_2": {Engine: "mysql", Connection: "replica"}},
	}
	if got, err := OwningConnection(
		connectionless("gone"),
		two,
	); err == nil ||
		!strings.Contains(err.Error(), "refusing to guess") {
		t.Errorf("ambiguous connections: OwningConnection = %q, %v; want a refusal", got, err)
	}
	none := &config.Config{Stores: map[string]config.StoreConfig{"postgres": {Engine: "postgres"}}}
	if got, err := OwningConnection(
		connectionless("gone"),
		none,
	); err == nil ||
		!strings.Contains(err.Error(), "no longer configures") {
		t.Errorf("unconfigured engine: OwningConnection = %q, %v; want a refusal", got, err)
	}
}
