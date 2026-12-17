//go:build e2e

package cli_surface_e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// ── treeman init ─────────────────────────────────────────────────

func TestInit(t *testing.T) {
	t.Run("creates .treeman.yaml in fresh git repo", func(t *testing.T) {
		repo := newGitRepo(t)
		e := newEnv(t)

		res := e.run(t, repo, "init")
		if res.err != nil {
			t.Fatalf("init: %v\nstderr:\n%s", res.err, res.stderr)
		}
		if _, err := os.Stat(filepath.Join(repo, ".treeman.yaml")); err != nil {
			t.Fatalf(".treeman.yaml not created: %v", err)
		}
	})

	t.Run("--json reports created+bytes+path", func(t *testing.T) {
		repo := newGitRepo(t)
		e := newEnv(t)

		res := e.run(t, repo, "init", "--json")
		if res.err != nil {
			t.Fatalf("init --json: %v\nstderr:\n%s", res.err, res.stderr)
		}
		var got map[string]any
		if err := json.Unmarshal([]byte(strings.TrimSpace(res.stdout)), &got); err != nil {
			t.Fatalf("decode init JSON %q: %v", res.stdout, err)
		}
		for _, k := range []string{"created", "bytes", "path"} {
			if _, ok := got[k]; !ok {
				t.Errorf("init JSON missing %q: %v", k, got)
			}
		}
		if got["created"] != true {
			t.Errorf("expected created=true, got %v", got["created"])
		}
	})

	t.Run("refuses overwrite without --force", func(t *testing.T) {
		repo := newGitRepo(t)
		e := newEnv(t)

		_ = e.run(t, repo, "init")
		// Second call without --force should error and leave the file
		// in place.
		res := e.run(t, repo, "init")
		if res.err == nil {
			t.Errorf("expected non-zero exit on repeat init without --force")
		}
	})

	t.Run("--force overwrites", func(t *testing.T) {
		repo := newGitRepo(t)
		e := newEnv(t)

		_ = e.run(t, repo, "init")
		res := e.run(t, repo, "init", "--force")
		if res.err != nil {
			t.Errorf("init --force: %v\nstderr:\n%s", res.err, res.stderr)
		}
	})
}

// ── doctor diagnostics (slug + framework) ────────────────────────

func doctorJSON(t *testing.T, e *env, repo string) map[string]any {
	t.Helper()
	res := e.run(t, repo, "doctor", "--json")
	if strings.TrimSpace(res.stdout) == "" {
		t.Fatalf("doctor --json printed nothing: %v\nstderr:\n%s", res.err, res.stderr)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(res.stdout)), &got); err != nil {
		t.Fatalf("decode doctor JSON %q: %v", res.stdout, err)
	}
	return got
}

func frameworkNames(t *testing.T, got map[string]any, key string) []string {
	t.Helper()
	fw, ok := got["framework"].(map[string]any)
	if !ok {
		t.Fatalf("doctor JSON missing framework object: %v", got)
	}
	items, ok := fw[key].([]any)
	if !ok {
		t.Fatalf("doctor JSON framework.%s is not an array: %v", key, fw)
	}
	names := make([]string, 0, len(items))
	for _, item := range items {
		if m, ok := item.(map[string]any); ok {
			if name, ok := m["name"].(string); ok {
				names = append(names, name)
			}
		}
	}
	return names
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func TestDoctorSlugDiagnostic(t *testing.T) {
	repo := newGitRepo(t)
	e := newEnv(t)
	got := doctorJSON(t, e, repo)
	slug, ok := got["slug"].(map[string]any)
	if !ok {
		t.Fatalf("doctor JSON missing slug object: %v", got)
	}
	if value, _ := slug["slug"].(string); value == "" {
		t.Errorf("doctor slug diagnostic is empty: %v", slug)
	}
	if path, _ := slug["path"].(string); path != repo {
		t.Errorf("doctor slug path = %q, want %q", path, repo)
	}
}

func TestDoctorFrameworkDiagnostic(t *testing.T) {
	t.Run("empty repo reports no frameworks", func(t *testing.T) {
		repo := newGitRepo(t)
		e := newEnv(t)
		got := doctorJSON(t, e, repo)
		if names := frameworkNames(t, got, "migration"); len(names) != 0 {
			t.Errorf("empty repo migration frameworks = %v, want none", names)
		}
		if names := frameworkNames(t, got, "test"); len(names) != 0 {
			t.Errorf("empty repo test frameworks = %v, want none", names)
		}
	})

	t.Run("detects django via manage.py", func(t *testing.T) {
		repo := newGitRepo(t)
		if err := os.WriteFile(filepath.Join(repo, "manage.py"), []byte("#!/usr/bin/env python\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(repo, "myapp", "migrations"), 0o755); err != nil {
			t.Fatal(err)
		}
		e := newEnv(t)
		got := doctorJSON(t, e, repo)
		if !containsString(frameworkNames(t, got, "migration"), "django") {
			t.Errorf("doctor JSON migration frameworks lack django: %v", frameworkNames(t, got, "migration"))
		}
	})

	t.Run("detects user-defined frameworks: block", func(t *testing.T) {
		repo := newGitRepo(t)
		if err := os.WriteFile(filepath.Join(repo, "myframework.config"), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		yaml := `frameworks:
  acme-migrate:
    markers: ["myframework.config"]
    migration_dirs: ["db/acme"]
    file_pattern: "*.sql"
    engine_hint: postgres
`
		if err := os.WriteFile(filepath.Join(repo, ".treeman.yaml"), []byte(yaml), 0o644); err != nil {
			t.Fatal(err)
		}
		e := newEnv(t)
		got := doctorJSON(t, e, repo)
		if !containsString(frameworkNames(t, got, "migration"), "acme-migrate") {
			t.Errorf("doctor JSON migration frameworks lack acme-migrate: %v", frameworkNames(t, got, "migration"))
		}
	})
}
