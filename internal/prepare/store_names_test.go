package prepare

import (
	"reflect"
	"testing"

	"github.com/stubbedev/treeman/internal/config"
)

// TestStoreNamesMatchTheDatabasesShape renders the stores the config
// rework converts each old `databases:` shape into and asserts the
// names the old shape rendered: the source, the linked worktree's
// workers, the main worktree's namespace and the durable copies.
// Persisted state is keyed by these names, so they must not move. The
// main worktree's workers are the one deliberate change: they derive
// from `main` through the default `{name}_test_{n}`.
func TestStoreNamesMatchTheDatabasesShape(t *testing.T) {
	const (
		linkedSlug = "feat_x"
		mainSlug   = "main_develop"
		branch     = "feature/x"
	)
	cases := []struct {
		name   string
		store  string
		linked []PlanEntry
		main   []PlanEntry
	}{
		{
			name: "name_template + test_clones + main_worktree overlay name",
			store: `
stores:
  test:
    engine: mysql
    name: app_testing_{slug}
    main: app_testing
    workers: 2
`,
			linked: []PlanEntry{{
				Store: "test", Engine: "mysql", Kind: "template",
				Names: []string{"app_testing_feat_x", "app_testing_feat_x_test_1", "app_testing_feat_x_test_2"},
			}},
			main: []PlanEntry{{
				Store: "test", Engine: "mysql", Kind: "template",
				Names: []string{"app_testing", "app_testing_test_1", "app_testing_test_2"},
			}},
		},
		{
			name: "explicit test_clones.name_template",
			store: `
stores:
  test:
    engine: postgres
    name: pg_{slug}
    workers: {count: 1, name: "pg_{slug}_w{n}"}
`,
			linked: []PlanEntry{{
				Store: "test", Engine: "postgres", Kind: "template",
				Names: []string{"pg_feat_x", "pg_feat_x_w1"},
			}},
			main: []PlanEntry{{
				Store: "test", Engine: "postgres", Kind: "template",
				Names: []string{"pg_main_develop", "pg_main_develop_w1"},
			}},
		},
		{
			name: "branch_scoped name_template + main_worktree overlay",
			store: `
stores:
  app:
    engine: mysql
    name: app_{slug}
    main: app
    per: branch
`,
			linked: []PlanEntry{{
				Store: "app", Engine: "mysql", Kind: "branch_scoped",
				Names: []string{"app_feat_x", "_tmbs_" + bsHash("app_feat_x|"+branch)},
			}},
			main: []PlanEntry{{
				Store: "app", Engine: "mysql", Kind: "branch_scoped",
				Names: []string{"app", "_tmbs_" + bsHash("app|"+branch)},
			}},
		},
		{
			name: "key_prefix",
			store: `
stores:
  cache:
    engine: redis
    name: "c_{slug}:"
`,
			linked: []PlanEntry{{Store: "cache", Engine: "redis", Kind: "prefix", Names: []string{"c_feat_x:"}}},
			main:   []PlanEntry{{Store: "cache", Engine: "redis", Kind: "prefix", Names: []string{"c_main_develop:"}}},
		},
		{
			name: "branch_scoped s3 key_prefix + main_worktree overlay key_prefix",
			store: `
stores:
  uploads:
    engine: s3
    name: myapp-{slug_dash}
    main: myapp-dev
    per: branch
`,
			linked: []PlanEntry{{
				Store: "uploads", Engine: "s3", Kind: "branch_scoped",
				Names: []string{"myapp-feat-x", "tmbs-" + bsHash("myapp-feat-x|"+branch)},
			}},
			main: []PlanEntry{{
				Store: "uploads", Engine: "s3", Kind: "branch_scoped",
				Names: []string{"myapp-dev", "tmbs-" + bsHash("myapp-dev|"+branch)},
			}},
		},
		{
			name: "file name_template",
			store: `
stores:
  local:
    engine: sqlite
    name: data/{slug}.db
`,
			linked: []PlanEntry{{Store: "local", Engine: "sqlite", Kind: "template", Names: []string{"data/feat_x.db"}}},
			main:   []PlanEntry{{Store: "local", Engine: "sqlite", Kind: "template", Names: []string{"data/main_develop.db"}}},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg, err := config.Parse([]byte(c.store), "c.yaml")
			if err != nil {
				t.Fatal(err)
			}
			linked, err := PreviewTeardown(&cfg, t.TempDir(), "/wt", linkedSlug, branch)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(linked, c.linked) {
				t.Errorf("linked worktree names:\n got %+v\nwant %+v", linked, c.linked)
			}
			mainCfg := cfg.ForMain()
			main, err := PreviewTeardown(&mainCfg, t.TempDir(), "/repo", mainSlug, branch)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(main, c.main) {
				t.Errorf("main worktree names:\n got %+v\nwant %+v", main, c.main)
			}
		})
	}
}
