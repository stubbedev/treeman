package config

import (
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestStoresDecode(t *testing.T) {
	cfg, err := Parse([]byte(`
stores:
  search:
    engine: elasticsearch
    name: idx_{slug}
    main: dev
    per: branch
  app:
    engine: mysql
    connection: primary
    name: app_{slug}
    main: app
    per: worktree
  test:
    engine: mysql
    name: app_testing_{slug}
    workers: auto
    server: private
    port: mysql_test
    idle: 90s
  fixed:
    engine: postgres
    name: fx_{slug}
    workers: 3
    server: shared
  named:
    engine: postgres
    name: nm_{slug}
    workers: {count: auto, name: "nm_{slug}_w{n}"}
`), "c.yaml")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]StoreConfig{
		"search": {Engine: "elasticsearch", Name: "idx_{slug}", Main: "dev", Per: PerBranch},
		"app":    {Engine: "mysql", Connection: "primary", Name: "app_{slug}", Main: "app", Per: PerWorktree},
		"test": {
			Engine: "mysql", Name: "app_testing_{slug}", Server: ServerPrivate, Port: "mysql_test", Idle: Duration(90 * time.Second),
			Workers: &WorkersSpec{Count: ClonesSetting{Auto: true}, Name: DefaultWorkersName},
		},
		"fixed": {
			Engine: "postgres", Name: "fx_{slug}", Server: ServerShared,
			Workers: &WorkersSpec{Count: ClonesSetting{Fixed: 3}, Name: DefaultWorkersName},
		},
		"named": {
			Engine: "postgres", Name: "nm_{slug}",
			Workers: &WorkersSpec{Count: ClonesSetting{Auto: true}, Name: "nm_{slug}_w{n}"},
		},
	}
	if !reflect.DeepEqual(cfg.Stores, want) {
		t.Fatalf("stores:\n got %+v\nwant %+v", cfg.Stores, want)
	}
	if got := cfg.StoreIDs(); !slices.Equal(got, []string{"app", "fixed", "named", "search", "test"}) {
		t.Fatalf("StoreIDs = %v, want the ids sorted", got)
	}
}

func TestStoresDecodeRejects(t *testing.T) {
	for _, tc := range []struct{ name, store, want string }{
		{"unknown per", "per: brnach", `per (line 6): want "worktree" or "branch", got "brnach"`},
		{"per as a mapping", "per: {branch: true}", "per (line 6): want a string"},
		{"unknown server", "server: privat", `server (line 6): want "shared" or "private", got "privat"`},
		{"workers mapping without count", `workers: {name: "x_{n}"}`, "workers (line 6): the mapping form needs count"},
		{"workers sequence", "workers: [1]", "workers (line 6): want a count or a {count, name} mapping"},
		{"workers count not a number", "workers: lots", "count: want 'auto' or non-negative integer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := "stores:\n  app:\n    engine: mysql\n    name: app_{slug}\n\n    " + tc.store + "\n"
			_, err := Parse([]byte(doc), "c.yaml")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %v should contain %q", err, tc.want)
			}
		})
	}
}

func TestForMainReplacesNamesAndNothingElse(t *testing.T) {
	workers := &WorkersSpec{Count: ClonesSetting{Fixed: 2}, Name: DefaultWorkersName}
	cfg := Config{
		DebounceMs:   250,
		MainWorktree: MainWorktreeConfig{Enabled: true},
		Stores: map[string]StoreConfig{
			"app":   {Engine: "mysql", Name: "app_{slug}", Main: "app", Per: PerBranch, Fanout: 4},
			"test":  {Engine: "mysql", Name: "app_testing_{slug}", Main: "app_testing", Workers: workers},
			"cache": {Engine: "redis", Name: "c_{slug}:"},
		},
	}
	before := maps.Clone(cfg.Stores)

	main := cfg.ForMain()

	want := map[string]StoreConfig{
		"app":   {Engine: "mysql", Name: "app", Main: "app", Per: PerBranch, Fanout: 4},
		"test":  {Engine: "mysql", Name: "app_testing", Main: "app_testing", Workers: workers},
		"cache": {Engine: "redis", Name: "c_{slug}:"},
	}
	if !reflect.DeepEqual(main.Stores, want) {
		t.Fatalf("ForMain stores:\n got %+v\nwant %+v", main.Stores, want)
	}
	main.Stores = cfg.Stores
	if !reflect.DeepEqual(main, cfg) {
		t.Fatalf("ForMain changed more than store names:\n got %+v\nwant %+v", main, cfg)
	}
	if !reflect.DeepEqual(cfg.Stores, before) {
		t.Fatalf("ForMain mutated the receiver's stores: %+v", cfg.Stores)
	}
}

func TestHasPerBranchStore(t *testing.T) {
	cfg := Config{Stores: map[string]StoreConfig{"app": {Engine: "mysql"}}}
	if cfg.HasPerBranchStore() {
		t.Fatal("a per-worktree store is not per branch")
	}
	cfg.Stores["dev"] = StoreConfig{Engine: "mysql", Per: PerBranch}
	if !cfg.HasPerBranchStore() {
		t.Fatal("a per: branch store was missed")
	}
}

func TestStoreIdleRejectsANonPositiveOrMalformedDuration(t *testing.T) {
	for _, idle := range []string{"0s", "-1m", "ten minutes", "10"} {
		_, err := Parse([]byte("stores:\n  test:\n    engine: mysql\n    name: t_{slug}\n    idle: "+idle+"\n"), "c.yaml")
		if err == nil || !strings.Contains(err.Error(), "duration (line 5)") {
			t.Errorf("idle: %s: err = %v; want a duration error on line 5", idle, err)
		}
	}
}

func TestPrivateServerIdleDefaultsToTenMinutes(t *testing.T) {
	if got := (StoreConfig{}).PrivateServerIdle(); got != 10*time.Minute {
		t.Fatalf("PrivateServerIdle() = %s; want 10m", got)
	}
	if got := (StoreConfig{Idle: Duration(time.Minute)}).PrivateServerIdle(); got != time.Minute {
		t.Fatalf("PrivateServerIdle() = %s; want 1m", got)
	}
}
