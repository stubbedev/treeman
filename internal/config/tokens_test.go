package config

import (
	"strings"
	"testing"
)

type tokenField int

const (
	fieldName tokenField = iota
	fieldMain
	fieldWorkersName
	fieldStepEnv
	fieldStepEnvUnserved
	fieldPatch
	fieldServiceEnv
)

func (f tokenField) String() string {
	return [...]string{"name", "main", "workers.name", "step env", "step env of a redis store", "patch", "service env"}[f]
}

func (f tokenField) config(token string) Config {
	stores := map[string]StoreConfig{
		"app":   {Engine: "mysql", Name: "app_{slug}"},
		"cache": {Engine: "redis", Name: "cache_{slug}_"},
	}
	cfg := Config{Ports: map[string]PortSpec{"web": {Range: PortRange{Min: 8000, Max: 8099}}}}
	app := stores["app"]
	switch f {
	case fieldName:
		app.Name = "app_{slug}_" + token
	case fieldMain:
		app.Main = "app_" + token
	case fieldWorkersName:
		app.Workers = &WorkersSpec{Count: ClonesSetting{Fixed: 2}, Name: "app_{n}_" + token}
	case fieldStepEnv:
		app.Migrate = &Step{Run: "true", Env: map[string]string{"V": token}}
	case fieldStepEnvUnserved:
		cache := stores["cache"]
		cache.Migrate = &Step{Run: "true", Env: map[string]string{"V": token}}
		stores["cache"] = cache
	case fieldPatch:
		cfg.Files = map[string]FileRule{".env": {Mode: FilePatch, Set: map[string]string{"V": token}}}
	case fieldServiceEnv:
		cfg.Services = map[string]ServiceConfig{"web": {Run: "true", Port: "web", Env: map[string]string{"V": token}}}
	}
	stores["app"] = app
	cfg.Stores = stores
	return cfg
}

// TestTokensFollowTheFieldTable pins which token each field accepts:
// the slug family everywhere, ports and stores in step env and
// patches, the store being built in its own workers.name and step
// env, its server only in a step of a store served at an address, and
// the worker number only in workers.name.
func TestTokensFollowTheFieldTable(t *testing.T) {
	all := []tokenField{fieldName, fieldMain, fieldWorkersName, fieldStepEnv, fieldStepEnvUnserved, fieldPatch, fieldServiceEnv}
	refs := []tokenField{fieldStepEnv, fieldStepEnvUnserved, fieldPatch, fieldServiceEnv}
	allowed := map[string][]tokenField{
		"{slug}":             all,
		"{slug_dash}":        all,
		"{slug_redis_queue}": all,
		"{slug_redis_cache}": all,
		"{port.web}":         refs,
		"{store.app.name}":   refs,
		"{store.app.host}":   refs,
		"{store.app.port}":   refs,
		"{store.cache.name}": refs,
		"{store.cache.host}": nil,
		"{name}":             {fieldWorkersName, fieldStepEnv, fieldStepEnvUnserved},
		"{host}":             {fieldStepEnv},
		"{port}":             {fieldStepEnv},
		"{n}":                nil,
	}
	for token, fields := range allowed {
		for _, f := range all {
			t.Run(f.String()+"/"+token, func(t *testing.T) {
				cfg := f.config(token)
				err := cfg.Validate()
				want := false
				for _, ok := range fields {
					want = want || ok == f
				}
				if want && err != nil {
					t.Fatalf("want %s valid in %s, got %v", token, f, err)
				}
				if !want && err == nil {
					t.Fatalf("want %s rejected in %s", token, f)
				}
			})
		}
	}
}

// TestOldTokensFailWithTheirReplacement loads configs written with
// the positional and underscore tokens the named ones replaced and
// checks each error names the key to write instead.
func TestOldTokensFailWithTheirReplacement(t *testing.T) {
	const head = "ports:\n  web: [8000, 8099]\nstores:\n  app:\n    engine: mysql\n    name: app_{slug}\n  logs:\n    engine: mongodb\n    name: logs_{slug}\n"
	for _, tc := range []struct{ doc, want string }{
		{head + "files:\n  .env:\n    set: {DB: \"{db:0}\"}\n", "unknown template key {db:0} (replaced by {store.app.name})"},
		{head + "files:\n  .env:\n    set: {DB: \"{db:1}\"}\n", "unknown template key {db:1} (replaced by {store.logs.name})"},
		{head + "files:\n  .env:\n    set: {H: \"{db_host:0}\"}\n", "unknown template key {db_host:0} (replaced by {store.app.host})"},
		{head + "files:\n  .env:\n    set: {P: \"{db_port:0}\"}\n", "unknown template key {db_port:0} (replaced by {store.app.port})"},
		{head + "files:\n  .env:\n    set: {URL: \"{port_web}\"}\n", "unknown template key {port_web} (replaced by {port.web})"},
		{strings.Replace(head, "name: app_{slug}\n", "name: app_{slug}\n    migrate: {run: x, env: {DB: \"{target_db}\"}}\n", 1), "unknown template key {target_db} (replaced by {name})"},
		{strings.Replace(head, "name: app_{slug}\n", "name: app_{slug}\n    migrate: {run: x, env: {H: \"{target_host}\"}}\n", 1), "unknown template key {target_host} (replaced by {host})"},
		{strings.Replace(head, "name: app_{slug}\n", "name: app_{slug}\n    migrate: {run: x, env: {P: \"{target_port}\"}}\n", 1), "unknown template key {target_port} (replaced by {port})"},
	} {
		cfg, err := Parse([]byte(tc.doc), "c.yaml")
		if err != nil {
			t.Fatalf("parse %q: %v", tc.doc, err)
		}
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("Validate() = %v, want it to contain %q", err, tc.want)
		}
	}
}
