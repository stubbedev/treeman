package config

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// Shared pointers for StoreConfig.PhysicalCloneMinBytes cases —
// the field is *int64 so config can distinguish "unset" from 0
// ("always attempt the physical clone path").
var (
	zeroInt64 = int64(0)
	someInt64 = int64(1 << 20)
	negInt64  = int64(-1)
)

func TestValidate(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
		want string // substring of error; empty = no error
	}{
		{
			name: "empty config is valid",
			cfg:  Config{},
			want: "",
		},
		{
			name: "container and compose_service mutually exclusive",
			cfg: Config{
				Connections: ConnectionsConfig{
					Mysql: &MysqlConn{
						Container:      "db",
						ComposeService: "mysql",
					},
				},
			},
			want: "mutually exclusive",
		},
		{
			name: "mysql charset identifier-like is valid",
			cfg: Config{
				Connections: ConnectionsConfig{
					Mysql: &MysqlConn{Charset: "utf8mb4", Collation: "utf8mb4_0900_ai_ci"},
				},
			},
			want: "",
		},
		{
			name: "mysql charset with SQL metacharacters rejected",
			cfg: Config{
				Connections: ConnectionsConfig{
					Mysql: &MysqlConn{Charset: "utf8mb4; DROP DATABASE x"},
				},
			},
			want: "connections.mysql.charset",
		},
		{
			name: "mysql collation with quote rejected",
			cfg: Config{
				Connections: ConnectionsConfig{
					Mysql: &MysqlConn{Collation: "utf8'x"},
				},
			},
			want: "connections.mysql.collation",
		},
		{
			name: "redis db window within 0..15 is valid",
			cfg: Config{
				Connections: ConnectionsConfig{
					Redis: &RedisConn{URL: "redis://localhost:6379/0", DBMin: new(0), DBMax: new(0)},
				},
			},
			want: "",
		},
		{
			name: "redis db_min above 15 rejected",
			cfg: Config{
				Connections: ConnectionsConfig{
					Redis: &RedisConn{URL: "redis://localhost:6379/0", DBMin: new(16)},
				},
			},
			want: "min 16 outside logical DB space",
		},
		{
			name: "redis db_min above db_max rejected",
			cfg: Config{
				Connections: ConnectionsConfig{
					Redis: &RedisConn{URL: "redis://localhost:6379/0", DBMin: new(9), DBMax: new(3)},
				},
			},
			want: "min 9 > max 3",
		},
		{
			name: "database engine required",
			cfg: Config{
				Stores: map[string]StoreConfig{"store": {Name: "x_{slug}"}},
			},
			want: "engine is required",
		},
		{
			name: "database engine unknown",
			cfg: Config{
				Stores: map[string]StoreConfig{"sqlite3": {Engine: "sqlite3", Name: "x_{slug}"}},
			},
			want: "unknown engine",
		},
		{
			name: "name required for mysql",
			cfg: Config{
				Stores: map[string]StoreConfig{"mysql": {Engine: "mysql"}},
			},
			want: `stores.mysql: name is required for engine "mysql"`,
		},
		{
			name: "redis with a key prefix name ok",
			cfg: Config{
				Stores: map[string]StoreConfig{"redis": {Engine: "redis", Name: "app:{slug}:"}},
			},
			want: "",
		},
		{
			name: "elasticsearch with an index prefix name ok",
			cfg: Config{
				Stores: map[string]StoreConfig{"elasticsearch": {Engine: "elasticsearch", Name: "app_{slug}_"}},
			},
			want: "",
		},
		{
			name: "redis without name rejected",
			cfg: Config{
				Stores: map[string]StoreConfig{"redis": {Engine: "redis"}},
			},
			want: "name is required for engine \"redis\"",
		},
		{
			name: "name without a slug key rejected",
			cfg: Config{
				Stores: map[string]StoreConfig{"mysql": {Engine: "mysql", Name: "app_testing"}},
			},
			want: "must contain {slug} or {slug_dash}",
		},
		{
			name: "prefix name without a slug key rejected",
			cfg: Config{
				Stores: map[string]StoreConfig{"elasticsearch": {Engine: "elasticsearch", Name: "app_"}},
			},
			want: "must contain {slug} or {slug_dash}",
		},
		{
			name: "slug_dash satisfies the slug requirement",
			cfg: Config{
				Stores: map[string]StoreConfig{"s3": {Engine: "s3", Name: "myapp-{slug_dash}"}},
			},
			want: "",
		},
		{
			name: "workers name without {n} rejected",
			cfg: Config{
				Stores: map[string]StoreConfig{"mysql": {
					Engine:  "mysql",
					Name:    "app_{slug}",
					Workers: &WorkersSpec{Count: ClonesSetting{Fixed: 2}, Name: "app_{slug}_test"},
				}},
			},
			want: "stores.mysql.workers.name: \"app_{slug}_test\" must contain {n} exactly once",
		},
		{
			name: "workers name with {n} twice rejected",
			cfg: Config{
				Stores: map[string]StoreConfig{"mysql": {
					Engine:  "mysql",
					Name:    "app_{slug}",
					Workers: &WorkersSpec{Count: ClonesSetting{Fixed: 2}, Name: "{name}_{n}_{n}"},
				}},
			},
			want: "must contain {n} exactly once (found 2)",
		},
		{
			name: "workers name may use the store name",
			cfg: Config{
				Stores: map[string]StoreConfig{"mysql": {
					Engine:  "mysql",
					Name:    "app_{slug}",
					Workers: &WorkersSpec{Count: ClonesSetting{Auto: true}, Name: DefaultWorkersName},
				}},
			},
			want: "",
		},
		{
			name: "store name may not use {name}",
			cfg: Config{
				Stores: map[string]StoreConfig{"mysql": {Engine: "mysql", Name: "{name}_{slug}"}},
			},
			want: "stores.mysql.name: unknown template key {name}",
		},
		{
			name: "main may bind a bare name",
			cfg: Config{
				Stores: map[string]StoreConfig{"mysql": {
					Engine:  "mysql",
					Name:    "app_{slug}",
					Main:    "app",
					Workers: &WorkersSpec{Count: ClonesSetting{Fixed: 2}, Name: DefaultWorkersName},
				}},
			},
			want: "",
		},
		{
			name: "main with an unknown key rejected",
			cfg: Config{
				Stores: map[string]StoreConfig{"mysql": {Engine: "mysql", Name: "app_{slug}", Main: "app_{slag}"}},
			},
			want: "stores.mysql.main: unknown template key {slag}",
		},
		{
			name: "store id must start with a letter",
			cfg: Config{
				Stores: map[string]StoreConfig{"1app": {Engine: "mysql", Name: "app_{slug}"}},
			},
			want: `stores.1app: store id "1app" must match ^[a-z][a-z0-9_]*$`,
		},
		{
			name: "store id rejects upper case and dashes",
			cfg: Config{
				Stores: map[string]StoreConfig{"App-db": {Engine: "mysql", Name: "app_{slug}"}},
			},
			want: `store id "App-db" must match`,
		},
		{
			name: "store id with digits and underscores is valid",
			cfg: Config{
				Stores: map[string]StoreConfig{"app_2": {Engine: "mysql", Name: "app_{slug}"}},
			},
			want: "",
		},
		{
			name: "valid config is valid",
			cfg: Config{
				Stores: map[string]StoreConfig{
					"mysql": {Engine: "mysql", Name: "app_{slug}"},
					"redis": {Engine: "redis", Name: "app:{slug}:"},
				},
			},
			want: "",
		},
		{
			name: "port range min greater than max",
			cfg: Config{
				Ports: map[string]PortSpec{"octane": {Range: PortRange{Min: 9000, Max: 8000}}},
			},
			want: "range invalid",
		},
		{
			name: "port slot name must match the id pattern",
			cfg: Config{
				Ports: map[string]PortSpec{"web-1": {Range: PortRange{Min: 8000, Max: 8999}}},
			},
			want: `ports.web-1: slot name "web-1" must match ^[a-z][a-z0-9_]*$`,
		},
		{
			name: "port range zero",
			cfg: Config{
				Ports: map[string]PortSpec{"octane": {Range: PortRange{Min: 0, Max: 0}}},
			},
			want: "must be non-zero",
		},
		{
			name: "port main outside its range is valid",
			cfg: Config{
				Ports: map[string]PortSpec{
					"web":    {Range: PortRange{Min: 8001, Max: 8100}, Main: 8000},
					"assets": {Range: PortRange{Min: 3001, Max: 3100}, Main: 3000},
				},
			},
			want: "",
		},
		{
			name: "port main inside its range rejected",
			cfg: Config{
				Ports: map[string]PortSpec{"web": {Range: PortRange{Min: 8001, Max: 8100}, Main: 8050}},
			},
			want: "ports.web: main 8050 is inside range [8001, 8100]",
		},
		{
			name: "port main shared by two slots rejected",
			cfg: Config{
				Ports: map[string]PortSpec{
					"assets": {Range: PortRange{Min: 3001, Max: 3100}, Main: 8000},
					"web":    {Range: PortRange{Min: 8001, Max: 8100}, Main: 8000},
				},
			},
			want: "ports.web: main 8000 is already the main port of ports.assets",
		},
		{
			name: "patch may reference declared port slot",
			cfg: Config{
				Ports: map[string]PortSpec{"octane": {Range: PortRange{Min: 8000, Max: 8999}}},
				Files: map[string]FileRule{".env": {
					Set: map[string]string{"OCTANE_PORT": "{port.octane}"},
				}},
			},
			want: "",
		},
		{
			name: "patch referencing undeclared port slot fails",
			cfg: Config{
				Ports: map[string]PortSpec{"octane": {Range: PortRange{Min: 8000, Max: 8999}}},
				Files: map[string]FileRule{".env": {
					Set: map[string]string{"WEBPACK_PORT": "{port.webpack}"},
				}},
			},
			want: "unknown template key {port.webpack} (declared ports: slots: octane)",
		},
		{
			name: "patch port token without any ports declared fails",
			cfg: Config{
				Files: map[string]FileRule{".env": {
					Set: map[string]string{"OCTANE_PORT": "{port.octane}"},
				}},
			},
			want: "unknown template key {port.octane} (no ports: slots are declared)",
		},
		{
			name: "per branch and workers are mutually exclusive",
			cfg: Config{
				Stores: map[string]StoreConfig{"mysql": {
					Engine:  "mysql",
					Name:    "app_{slug}",
					Per:     PerBranch,
					Workers: &WorkersSpec{Name: "app_{slug}_test_{n}"},
				}},
			},
			want: "stores.mysql: per: branch and workers are mutually exclusive",
		},
		{
			name: "per branch rejects fanout",
			cfg: Config{
				Stores: map[string]StoreConfig{"postgres": {
					Engine: "postgres",
					Name:   "app_{slug}",
					Per:    PerBranch,
					Fanout: 8,
				}},
			},
			want: "stores.postgres: per: branch and fanout are mutually exclusive",
		},
		{
			name: "per branch alone is valid",
			cfg: Config{
				Stores: map[string]StoreConfig{"mysql": {
					Engine: "mysql",
					Name:   "app_{slug}",
					Per:    PerBranch,
				}},
			},
			want: "",
		},
		{
			name: "prewarm on postgres is valid",
			cfg: Config{
				Stores: map[string]StoreConfig{"postgres": {
					Engine:  "postgres",
					Name:    "app_{slug}",
					Prewarm: 2,
				}},
			},
			want: "",
		},
		{
			name: "prewarm accepts capability-bearing engines",
			cfg: Config{
				Stores: map[string]StoreConfig{
					"mysql":    {Engine: "mysql", Name: "app_{slug}", Prewarm: 2},
					"postgres": {Engine: "postgres", Name: "app_{slug}", Prewarm: 2},
				},
			},
			want: "",
		},
		{
			name: "prewarm rejects engines without the spare capability",
			cfg: Config{
				Stores: map[string]StoreConfig{"redis": {
					Engine:  "redis",
					Name:    "app:{slug}:",
					Prewarm: 2,
				}},
			},
			want: "prewarm is not supported",
		},
		{
			name: "prewarm accepts the maximum",
			cfg: Config{
				Stores: map[string]StoreConfig{"mysql": {Engine: "mysql", Name: "app_{slug}", Prewarm: MaxPrewarm}},
			},
			want: "",
		},
		{
			name: "prewarm above the maximum is refused naming the database",
			cfg: Config{
				Stores: map[string]StoreConfig{
					"mysql":    {Engine: "mysql", Name: "app_{slug}"},
					"postgres": {Engine: "postgres", Name: "app_{slug}", Prewarm: MaxPrewarm + 1},
				},
			},
			want: fmt.Sprintf("stores.postgres: prewarm %d exceeds the maximum of %d spares", MaxPrewarm+1, MaxPrewarm),
		},
		{
			name: "workers accepts the maximum",
			cfg: Config{
				Stores: map[string]StoreConfig{"mysql": {
					Engine: "mysql",
					Name:   "app_{slug}",
					Workers: &WorkersSpec{
						Count: ClonesSetting{Fixed: MaxTestClones},
						Name:  "app_{slug}_test_{n}",
					},
				}},
			},
			want: "",
		},
		{
			name: "workers above the maximum is refused naming the store",
			cfg: Config{
				Stores: map[string]StoreConfig{
					"mysql": {Engine: "mysql", Name: "app_{slug}"},
					"postgres": {Engine: "postgres", Name: "app_{slug}", Workers: &WorkersSpec{
						Count: ClonesSetting{Fixed: MaxTestClones + 1},
						Name:  "app_{slug}_test_{n}",
					}},
				},
			},
			want: fmt.Sprintf("stores.postgres.workers.count: %d exceeds the maximum of %d workers",
				MaxTestClones+1, MaxTestClones),
		},
		{
			name: "prewarm rejects per branch",
			cfg: Config{
				Stores: map[string]StoreConfig{"postgres": {
					Engine:  "postgres",
					Name:    "app_{slug}",
					Per:     PerBranch,
					Prewarm: 1,
				}},
			},
			want: "stores.postgres: per: branch and prewarm are mutually exclusive",
		},
		{
			name: "physical_clone_min_bytes on mysql is valid",
			cfg: Config{
				Stores: map[string]StoreConfig{"mysql": {
					Engine:                "mysql",
					Name:                  "app_{slug}",
					PhysicalCloneMinBytes: &zeroInt64,
				}},
			},
			want: "",
		},
		{
			name: "physical_clone_min_bytes accepts an alias engine",
			cfg: Config{
				Stores: map[string]StoreConfig{"mariadb": {
					Engine:                "mariadb",
					Name:                  "app_{slug}",
					PhysicalCloneMinBytes: &someInt64,
				}},
			},
			want: "",
		},
		{
			name: "physical_clone_min_bytes rejects non-mysql engines",
			cfg: Config{
				Stores: map[string]StoreConfig{"postgres": {
					Engine:                "postgres",
					Name:                  "app_{slug}",
					PhysicalCloneMinBytes: &someInt64,
				}},
			},
			want: "physical_clone_min_bytes is mysql-only",
		},
		{
			name: "physical_clone_min_bytes rejects negatives",
			cfg: Config{
				Stores: map[string]StoreConfig{"mysql": {
					Engine:                "mysql",
					Name:                  "app_{slug}",
					PhysicalCloneMinBytes: &negInt64,
				}},
			},
			want: "physical_clone_min_bytes must be >= 0",
		},
		{
			name: "per branch + main_worktree.enabled needs main",
			cfg: Config{
				Stores: map[string]StoreConfig{"mysql": {
					Engine: "mysql",
					Name:   "app_{slug}",
					Per:    PerBranch,
				}},
				MainWorktree: MainWorktreeConfig{Enabled: true},
			},
			want: "stores.mysql: per: branch with main_worktree.enabled needs main",
		},
		{
			name: "per branch + main_worktree.enabled with slug-bearing main rejected",
			cfg: Config{
				Stores: map[string]StoreConfig{"mysql": {
					Engine: "mysql",
					Name:   "app_{slug}",
					Main:   "app_{slug}_main",
					Per:    PerBranch,
				}},
				MainWorktree: MainWorktreeConfig{Enabled: true},
			},
			want: `needs a slug-free main (got "app_{slug}_main")`,
		},
		{
			name: "per branch + main_worktree.enabled with bare main is valid",
			cfg: Config{
				Stores: map[string]StoreConfig{"mysql": {
					Engine: "mysql",
					Name:   "app_{slug}",
					Main:   "app",
					Per:    PerBranch,
				}},
				MainWorktree: MainWorktreeConfig{Enabled: true},
			},
			want: "",
		},
		{
			name: "per branch without main is valid while the main worktree is off",
			cfg: Config{
				Stores: map[string]StoreConfig{"mysql": {Engine: "mysql", Name: "app_{slug}", Per: PerBranch}},
			},
			want: "",
		},
		{
			name: "per branch redis + main_worktree.enabled needs main",
			cfg: Config{
				Stores: map[string]StoreConfig{"redis": {
					Engine: "redis",
					Name:   "{slug}:",
					Per:    PerBranch,
				}},
				MainWorktree: MainWorktreeConfig{Enabled: true},
			},
			want: "stores.redis: per: branch with main_worktree.enabled needs main",
		},
		{
			name: "s3 missing name",
			cfg: Config{
				Stores: map[string]StoreConfig{"s3": {Engine: "s3"}},
			},
			want: "name is required for engine \"s3\"",
		},
		{
			name: "s3 name literal too short",
			cfg: Config{
				Stores: map[string]StoreConfig{"s3": {Engine: "s3", Name: "dev-{slug}"}},
			},
			want: `stores.s3.name: literal portion "dev-" is too short`,
		},
		{
			name: "s3 main literal too short",
			cfg: Config{
				Stores: map[string]StoreConfig{"s3": {Engine: "s3", Name: "myapp-{slug}", Main: "dev"}},
			},
			want: `stores.s3.main: literal portion "dev" is too short`,
		},
		{
			name: "s3 main with a long literal is valid",
			cfg: Config{
				Stores: map[string]StoreConfig{"s3": {Engine: "s3", Name: "myapp-{slug}", Main: "myapp-dev"}},
			},
			want: "",
		},
		{
			name: "s3 rejects dump",
			cfg: Config{
				Stores: map[string]StoreConfig{"s3": {
					Engine: "s3",
					Name:   "myapp-{slug}",
					Dump:   DumpList{{Path: "dump.sql"}},
				}},
			},
			want: "engine \"s3\" does not support `dump:`",
		},
		{
			name: "s3 accepts per branch",
			cfg: Config{
				Stores: map[string]StoreConfig{"s3": {
					Engine: "s3",
					Name:   "myapp-{slug}",
					Per:    PerBranch,
				}},
			},
			want: "",
		},
		{
			name: "s3 rejects workers",
			cfg: Config{
				Stores: map[string]StoreConfig{"s3": {
					Engine:  "s3",
					Name:    "myapp-{slug}",
					Workers: &WorkersSpec{Name: "x"},
				}},
			},
			want: "engine \"s3\" does not support `workers:`",
		},
		{
			name: "s3 rejects migrate",
			cfg: Config{
				Stores: map[string]StoreConfig{"s3": {
					Engine:  "s3",
					Name:    "myapp-{slug}",
					Migrate: &Step{Run: "./mig.sh"},
				}},
			},
			want: "engine \"s3\" does not support `migrate:`",
		},
		{
			name: "s3 rejects seed",
			cfg: Config{
				Stores: map[string]StoreConfig{"s3": {
					Engine: "s3",
					Name:   "myapp-{slug}",
					Seed:   &Step{Run: "./seed.sh"},
				}},
			},
			want: "engine \"s3\" does not support `seed:`",
		},
		{
			name: "s3 with long literal prefix is valid",
			cfg: Config{
				Stores: map[string]StoreConfig{"s3": {
					Engine: "s3",
					Name:   "myapp-{slug}",
				}},
			},
			want: "",
		},
		{
			name: "per worktree slug name on main worktree is fine",
			cfg: Config{
				Stores: map[string]StoreConfig{"mysql": {
					Engine: "mysql",
					Name:   "app_{slug}",
				}},
				MainWorktree: MainWorktreeConfig{Enabled: true},
			},
			want: "",
		},
		{
			name: "step env may reference a sibling store by id",
			cfg: Config{
				Stores: map[string]StoreConfig{
					"app": {
						Engine:   "mysql",
						Name:     "app_testing_{slug}",
						Migrate:  &Step{Run: "./mig.sh", Env: map[string]string{"MONGO_DB_DATABASE": "{store.logs.name}"}},
						Rollback: &Step{Run: "./rb.sh", Env: map[string]string{"MONGO_DB_DATABASE": "{store.logs.name}"}},
						Seed:     &Step{Run: "./seed.sh", Env: map[string]string{"MONGO_DB_DATABASE": "{store.logs.name}"}},
					},
					"logs": {Engine: "mongodb", Name: "logs_testing_{slug}"},
				},
			},
			want: "",
		},
		{
			name: "step env store id not declared",
			cfg: Config{
				Stores: map[string]StoreConfig{"mysql": {
					Engine:  "mysql",
					Name:    "app_{slug}",
					Migrate: &Step{Run: "./mig.sh", Env: map[string]string{"MONGO_DB_DATABASE": "{store.logs.name}"}},
				}},
			},
			want: "stores.mysql.migrate.env[MONGO_DB_DATABASE]: unknown template key {store.logs.name} (declared stores: mysql)",
		},
		{
			name: "store token outside step env",
			cfg: Config{
				Stores: map[string]StoreConfig{
					"mysql":   {Engine: "mysql", Name: "app_{slug}_{store.mysql_2.name}"},
					"mysql_2": {Engine: "mysql", Name: "other_{slug}"},
				},
			},
			want: "stores.mysql.name: unknown template key {store.mysql_2.name} (not valid in this field)",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := c.cfg.Validate()
			if c.want == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", c.want)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %q should contain %q", err, c.want)
			}
		})
	}
}

// TestValidateFileFamily locks the file-backed engines' (sqlite /
// duckdb) constraints: the name IS the database file path, so it and
// `main` must be relative and stay inside the worktree (or base_dir);
// `per: branch` has no file-family meaning; and a duckdb store can't
// execute .sql dumps from Go.
func TestValidateFileFamily(t *testing.T) {
	cases := []struct {
		name string
		d    StoreConfig
		want string
	}{
		{
			name: "sqlite with relative path ok",
			d:    StoreConfig{Engine: "sqlite", Name: "data/{slug}.db"},
			want: "",
		},
		{
			name: "duckdb with base-file dump ok",
			d: StoreConfig{
				Engine: "duckdb",
				Name:   "warehouse/{slug}.duckdb",
				Dump:   DumpList{{Path: "fixtures/seed.duckdb"}},
			},
			want: "",
		},
		{
			name: "sqlite with .sql dump ok",
			d: StoreConfig{
				Engine: "sqlite",
				Name:   "data/{slug}.db",
				Dump:   DumpList{{Path: "fixtures/schema.sql"}},
			},
			want: "",
		},
		{
			name: "absolute name rejected",
			d:    StoreConfig{Engine: "sqlite", Name: "/tmp/app.db"},
			want: `stores.app.name: "/tmp/app.db" must be a relative path`,
		},
		{
			name: "absolute main rejected",
			d:    StoreConfig{Engine: "sqlite", Name: "data/{slug}.db", Main: "/tmp/app.db"},
			want: `stores.app.main: "/tmp/app.db" must be a relative path`,
		},
		{
			name: "main escaping the worktree rejected",
			d:    StoreConfig{Engine: "sqlite", Name: "data/{slug}.db", Main: "../app.db"},
			want: "stores.app.main",
		},
		{
			name: "slug-free file name ok",
			d:    StoreConfig{Engine: "sqlite", Name: "data/app.db"},
			want: "",
		},
		{
			name: "dotdot escape rejected",
			d:    StoreConfig{Engine: "sqlite", Name: "data/../../escape.db"},
			want: `escape`,
		},
		{
			name: "per branch rejected",
			d:    StoreConfig{Engine: "sqlite", Name: "data/{slug}.db", Per: PerBranch},
			want: "does not support `per: branch`",
		},
		{
			name: "duckdb .sql dump rejected",
			d: StoreConfig{
				Engine: "duckdb",
				Name:   "warehouse/{slug}.duckdb",
				Dump:   DumpList{{Path: "fixtures/schema.sql"}},
			},
			want: ".sql",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := (&Config{Stores: map[string]StoreConfig{"app": c.d}}).Validate()
			if c.want == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", c.want)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %q should contain %q", err, c.want)
			}
		})
	}
}

func TestValidatePrivateServer(t *testing.T) {
	workers := &WorkersSpec{Count: ClonesSetting{Fixed: 2}, Name: DefaultWorkersName}
	redirected := &Step{Run: "migrate", Env: map[string]string{
		"DB_DATABASE": "{name}", "DB_HOST": "{host}", "DB_PORT": "{port}",
	}}
	valid := StoreConfig{
		Engine: "mysql", Name: "app_{slug}", Workers: workers, Migrate: redirected,
		Server: ServerPrivate, Port: "mysql_test",
	}
	validCfg := func(d StoreConfig) Config {
		return Config{
			Connections: ConnectionsConfig{Mysql: &MysqlConn{User: "root", Container: "db"}},
			Ports:       map[string]PortSpec{"mysql_test": {Range: PortRange{Min: 33000, Max: 33099}}},
			Stores:      map[string]StoreConfig{"test": d},
		}
	}
	cases := []struct {
		name string
		edit func(*Config, *StoreConfig)
		want string
	}{
		{name: "valid", edit: func(*Config, *StoreConfig) {}},
		{
			name: "mariadb rejected",
			edit: func(_ *Config, d *StoreConfig) { d.Engine = "mariadb" },
			want: "stores.test: server: private is mysql-only",
		},
		{
			name: "workers required",
			edit: func(_ *Config, d *StoreConfig) { d.Workers = nil },
			want: "stores.test: server: private needs workers",
		},
		{
			name: "per branch rejected",
			edit: func(_ *Config, d *StoreConfig) { d.Per = PerBranch },
			want: "stores.test: per: branch and server: private are mutually exclusive",
		},
		{
			name: "port required",
			edit: func(_ *Config, d *StoreConfig) { d.Port = "" },
			want: "stores.test: server: private needs port: <slot>",
		},
		{
			name: "port must name a declared slot",
			edit: func(_ *Config, d *StoreConfig) { d.Port = "mysql_tset" },
			want: `stores.test: port "mysql_tset" is not a declared ports: slot (declared: mysql_test)`,
		},
		{
			name: "port without a private server rejected",
			edit: func(_ *Config, d *StoreConfig) { d.Server = ServerShared },
			want: `stores.test: port "mysql_test" needs server: private`,
		},
		{
			name: "idle without a private server rejected",
			edit: func(_ *Config, d *StoreConfig) { d.Server, d.Port, d.Idle = ServerShared, "", Duration(time.Minute) },
			want: "stores.test: idle needs server: private",
		},
		{
			name: "container connection required",
			edit: func(c *Config, _ *StoreConfig) { c.Connections.Mysql = &MysqlConn{User: "root"} },
			want: "stores.test: server: private runs the shared server's image, so its mysql connection needs container or compose_service",
		},
		{
			name: "migrate env must target the private server",
			edit: func(_ *Config, d *StoreConfig) {
				d.Migrate = &Step{Run: "migrate", Env: map[string]string{"DB_HOST": "{host}"}}
			},
			want: "stores.test.migrate.env: server: private builds the template on a private server, so a value must use {port}",
		},
		{
			name: "seed env must target the private server",
			edit: func(_ *Config, d *StoreConfig) { d.Seed = &Step{Run: "seed"} },
			want: "stores.test.seed.env: server: private builds the template on a private server, so a value must use {host}",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := valid
			cfg := validCfg(d)
			c.edit(&cfg, &d)
			cfg.Stores["test"] = d
			err := cfg.Validate()
			if c.want == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %v should contain %q", err, c.want)
			}
		})
	}
}
