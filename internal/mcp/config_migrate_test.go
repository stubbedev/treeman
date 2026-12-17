package mcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/config"
)

func TestConfigWriteAndSetRejectOldConfigKeys(t *testing.T) {
	ctx := context.Background()
	repo := newTempRepo(t)
	t.Setenv("TREEMAN_DB_PATH", filepath.Join(t.TempDir(), "t.db"))
	cfgPath := filepath.Join(repo, ".treeman.yaml")
	orig := "worktrees:\n  root: .worktrees\n"
	if err := os.WriteFile(cfgPath, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, body, want string
	}{
		{"databases list", "databases:\n  - engine: mysql\n    name_template: app_{slug}\n", "treeman config migrate --write"},
		{"old hook trigger", "hooks:\n  create-before-engines:\n    - run: make\n", "treeman config migrate --write"},
		{"old patches", "patches:\n  - file: .env\n    set: {A: x}\n", "treeman config migrate --write"},
		{"old store key", "stores:\n  app:\n    engine: mysql\n    name_template: app_{slug}\n", "treeman config migrate --write"},
	} {
		t.Run("config_write/"+tc.name, func(t *testing.T) {
			if _, _, err := configWriteTool(ctx, nil, configWriteIn{Repo: repo, Body: tc.body}); err == nil {
				t.Fatalf("config_write accepted old config shape %q", tc.body)
			} else if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %v does not point at %q", err, tc.want)
			}
			body, _ := os.ReadFile(cfgPath)
			if string(body) != orig {
				t.Errorf("rejected config_write modified the file:\n%s", body)
			}
		})
	}
	for _, tc := range []struct {
		name, path string
		value      any
	}{
		{"databases", "databases", []any{map[string]any{"engine": "mysql"}}},
		{"old hook trigger", "hooks.create-before-engines", []any{}},
		{"old store key", "stores.app.name_template", "app_{slug}"},
	} {
		t.Run("config_set/"+tc.name, func(t *testing.T) {
			if _, _, err := configSetTool(ctx, nil, configSetIn{Repo: repo, Path: tc.path, Value: tc.value}); err == nil {
				t.Fatalf("config_set accepted old config key %q", tc.path)
			} else if !strings.Contains(err.Error(), "treeman config migrate --write") {
				t.Errorf("error %v does not point at config migrate", err)
			}
			body, _ := os.ReadFile(cfgPath)
			if string(body) != orig {
				t.Errorf("rejected config_set modified the file:\n%s", body)
			}
		})
	}
	t.Run("config_write accepts the new shape", func(t *testing.T) {
		body := "worktrees:\n  root: .worktrees\nstores:\n  app:\n    engine: mysql\n    name: app_{slug}\n    workers:\n      count: 2\n      name: 'app_{slug}_test_{n}'\nhooks:\n  ready:\n    - run: echo ready\n"
		if _, _, err := configWriteTool(ctx, nil, configWriteIn{Repo: repo, Body: body}); err != nil {
			t.Fatalf("config_write rejected the current shape: %v", err)
		}
	})
}

func TestRedactCoversNewConfigCredentialPaths(t *testing.T) {
	for _, tc := range []struct {
		name string
		v    any
		want string
	}{
		{
			"store step env",
			config.Config{Stores: map[string]config.StoreConfig{
				"app": {Engine: "mysql", Name: "app_{slug}", Migrate: &config.Step{Run: "x", Env: map[string]string{"DB_PASSWORD": secret, "DB_HOST": "db"}}},
			}},
			"DB_PASSWORD",
		},
		{
			"service env",
			config.Config{Services: map[string]config.ServiceConfig{
				"web": {Run: "x", Port: "web", Env: map[string]string{"API_TOKEN": secret}},
			}},
			"API_TOKEN",
		},
		{
			"named connection",
			config.Config{Connections: config.ConnectionsConfig{PostgresNamed: map[string]*config.PostgresConn{
				"reporting": {Host: "db", Password: secret},
			}}},
			"reporting",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := redactMap(map[string]any{"config": tc.v})
			if err != nil {
				t.Fatal(err)
			}
			b, err := json.Marshal(out)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(b), secret) {
				t.Errorf("secret leaked through %s redaction: %s", tc.name, b)
			}
			if !strings.Contains(string(b), tc.want) {
				t.Errorf("redaction removed the key name %q: %s", tc.want, b)
			}
		})
	}
	for _, path := range []string{
		"stores.app.migrate.env.DB_PASSWORD",
		"services.web.env.API_TOKEN",
		"connections.postgres.reporting.password",
	} {
		got := redactJSONAt(path, `"`+secret+`"`)
		if strings.Contains(got, secret) {
			t.Errorf("redactJSONAt(%s) leaked: %s", path, got)
		}
	}
}
