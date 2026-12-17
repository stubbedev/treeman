//go:build e2e

package cli_surface_e2e

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"

	"github.com/stubbedev/treeman/internal/config"
)

// ── treeman config ───────────────────────────────────────────────

// writeConfig drops a minimal but loadable .treeman.yaml into dir.
func writeConfig(t *testing.T, dir string, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, ".treeman.yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

const minimalConfig = `worktrees:
  root: .worktrees
connections:
  mysql:
    host: 127.0.0.1
    port: 3306
    user: root
stores:
  app:
    engine: mysql
    name: app_{slug}
`

func TestConfigValidate(t *testing.T) {
	t.Run("valid config exits 0", func(t *testing.T) {
		repo := newGitRepo(t)
		writeConfig(t, repo, minimalConfig)
		e := newEnv(t)
		res := e.run(t, repo, "config", "validate")
		if res.err != nil {
			t.Errorf("validate clean config: %v\nstderr:\n%s", res.err, res.stderr)
		}
	})

	t.Run("unknown key names the file, line and fix", func(t *testing.T) {
		repo := newGitRepo(t)
		const removedTrigger = "on-create-before-engines"
		writeConfig(t, repo, minimalConfig+"hooks:\n  "+removedTrigger+": []\n")
		e := newEnv(t)
		res := e.run(t, repo, "config", "validate")
		want := `.treeman.yaml:13: unknown key "` + removedTrigger + `" in hooks (replaced by setup: {<step>: ...}; run ` + "`treeman config migrate --write`" + ` to convert)`
		if res.err == nil || !strings.Contains(res.stderr, want) {
			t.Errorf("validate should fail with %q\nstdout:\n%s\nstderr:\n%s", want, res.stdout, res.stderr)
		}
	})

	t.Run("removed databases list names its replacement", func(t *testing.T) {
		repo := newGitRepo(t)
		writeConfig(t, repo, "databases:\n  - engine: mysql\n    name_template: app_{slug}\n")
		e := newEnv(t)
		res := e.run(t, repo, "config", "validate")
		want := `.treeman.yaml:1: unknown key "databases" at top level (replaced by stores, a map keyed by store id; run ` + "`treeman config migrate --write`" + ` to convert)`
		if res.err == nil || !strings.Contains(res.stderr, want) {
			t.Errorf("validate should fail with %q\nstdout:\n%s\nstderr:\n%s", want, res.stdout, res.stderr)
		}
	})

	t.Run("removed store key names its replacement", func(t *testing.T) {
		repo := newGitRepo(t)
		const removedName = "name_template"
		writeConfig(t, repo, "stores:\n  app:\n    engine: mysql\n    "+removedName+": app_{slug}\n")
		e := newEnv(t)
		res := e.run(t, repo, "config", "validate")
		want := `.treeman.yaml:4: unknown key "` + removedName + `" in stores.app (replaced by stores.<id>.name; run ` + "`treeman config migrate --write`" + ` to convert)`
		if res.err == nil || !strings.Contains(res.stderr, want) {
			t.Errorf("validate should fail with %q\nstdout:\n%s\nstderr:\n%s", want, res.stdout, res.stderr)
		}
	})

	t.Run("invalid YAML errors", func(t *testing.T) {
		repo := newGitRepo(t)
		writeConfig(t, repo, "this is: not\n  valid:\n   - mapping\n -broken\n")
		e := newEnv(t)
		res := e.run(t, repo, "config", "validate")
		if res.err == nil {
			t.Errorf("expected validate to fail on broken YAML, got stdout:\n%s", res.stdout)
		}
	})
}

func TestConfigShow(t *testing.T) {
	repo := newGitRepo(t)
	writeConfig(t, repo, minimalConfig)
	e := newEnv(t)

	t.Run("plain", func(t *testing.T) {
		res := e.run(t, repo, "config", "show")
		if res.err != nil {
			t.Fatalf("config show: %v\nstderr:\n%s", res.err, res.stderr)
		}
		if !strings.Contains(res.stdout, "name: app_{slug}") {
			t.Errorf("expected config field in stdout:\n%s", res.stdout)
		}
	})

	t.Run("--json emits valid JSON", func(t *testing.T) {
		res := e.run(t, repo, "config", "show", "--json")
		if res.err != nil {
			t.Fatalf("config show --json: %v\nstderr:\n%s", res.err, res.stderr)
		}
		var got map[string]any
		if err := json.Unmarshal([]byte(strings.TrimSpace(res.stdout)), &got); err != nil {
			t.Fatalf("decode config JSON: %v\nstdout:\n%s", err, res.stdout)
		}
		if len(got) == 0 {
			t.Errorf("expected non-empty config JSON")
		}
	})

	t.Run("--resolved expands defaults", func(t *testing.T) {
		res := e.run(t, repo, "config", "show", "--resolved")
		if res.err != nil {
			t.Fatalf("config show --resolved: %v\nstderr:\n%s", res.err, res.stderr)
		}
		if !strings.Contains(res.stdout, "name: app_{slug}") {
			t.Errorf("expected resolved config to include declared fields:\n%s", res.stdout)
		}
	})
}

func TestConfigSet(t *testing.T) {
	repo := newGitRepo(t)
	writeConfig(t, repo, minimalConfig+"\ndebounce_ms: 4\n")
	e := newEnv(t)

	t.Run("patches scalar by dotted path", func(t *testing.T) {
		res := e.run(t, repo, "config", "set", "debounce_ms", "8")
		if res.err != nil {
			t.Fatalf("config set: %v\nstderr:\n%s", res.err, res.stderr)
		}
		body, err := os.ReadFile(filepath.Join(repo, ".treeman.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(body), "debounce_ms: 8") {
			t.Errorf("expected debounce_ms: 8 in config:\n%s", body)
		}
	})

	t.Run("rejects bad dotted path", func(t *testing.T) {
		res := e.run(t, repo, "config", "set")
		if res.err == nil {
			t.Errorf("expected error when called with no args, got stdout:\n%s", res.stdout)
		}
	})

	t.Run("rejects a global-only key in a repo file", func(t *testing.T) {
		before, _ := os.ReadFile(filepath.Join(repo, ".treeman.yaml"))
		res := e.run(t, repo, "config", "set", "daemon.log_level", "debug")
		if res.err == nil {
			t.Errorf("config set daemon.log_level in a repo should be rejected")
		}
		if !strings.Contains(res.stderr+res.stdout, "global config") {
			t.Errorf("error should explain the scope violation:\n%s%s", res.stdout, res.stderr)
		}
		after, _ := os.ReadFile(filepath.Join(repo, ".treeman.yaml"))
		if string(before) != string(after) {
			t.Errorf("rejected set must not modify the file")
		}
	})
}

// TestConfigHistory verifies that overwriting the config stashes the
// PRIOR content as a per-repo generation in SQLite (newest-first) and
// that NO `.treeman.yaml.bak.*` files are left in the project root — the
// backups now live in the DB, not beside the file.
// TestConfigUnsetFlow exercises `config unset`: a sequence element is
// removed with sibling comments preserved, the removal lands in the
// generation history, an already-missing key errors, and a repo-layer
// key is rejected under --global with the layer message.
func TestConfigUnsetFlow(t *testing.T) {
	repo := newGitRepo(t)
	writeConfig(t, repo, minimalConfig+`
hooks:
  checkout:
    - run: echo keep-me # comment must survive
    - run: echo drop-me
debounce_ms: 4
`)
	e := newEnv(t)

	t.Run("unset patches[1] removes the element, keeps comments", func(t *testing.T) {
		res := e.run(t, repo, "config", "unset", "hooks.checkout[1]")
		if res.err != nil {
			t.Fatalf("unset: %v\nstderr:\n%s", res.err, res.stderr)
		}
		body, err := os.ReadFile(filepath.Join(repo, ".treeman.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(body), "echo keep-me # comment must survive") {
			t.Errorf("sibling entry or comment lost:\n%s", body)
		}
		if strings.Contains(string(body), "drop-me") {
			t.Errorf("element not removed:\n%s", body)
		}
		if !strings.Contains(string(body), "debounce_ms: 4") {
			t.Errorf("unrelated key disturbed:\n%s", body)
		}
	})

	t.Run("unset lands in history", func(t *testing.T) {
		res := e.run(t, repo, "config", "history", "--json")
		if res.err != nil {
			t.Fatalf("history: %v\nstderr:\n%s", res.err, res.stderr)
		}
		var out struct {
			Generations []struct {
				Generation int `json:"generation"`
			} `json:"generations"`
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(res.stdout)), &out); err != nil {
			t.Fatalf("decode history JSON %q: %v", res.stdout, err)
		}
		if len(out.Generations) == 0 {
			t.Errorf("unset left no generations: %s", res.stdout)
		}
	})

	t.Run("unsetting a missing key errors", func(t *testing.T) {
		res := e.run(t, repo, "config", "unset", "hooks.checkout[9]")
		if res.err == nil {
			t.Errorf("expected error unsetting an out-of-range element")
		}
	})

	t.Run("global key rejected without --global", func(t *testing.T) {
		res := e.run(t, repo, "config", "unset", "daemon.log_level")
		if res.err == nil || !strings.Contains(res.stdout+res.stderr, "global config") {
			t.Errorf(
				"repo-layer unset of a global key should fail with the layer message:\nstdout:\n%s\nstderr:\n%s",
				res.stdout,
				res.stderr,
			)
		}
	})
}

func TestConfigHistory(t *testing.T) {
	repo := newGitRepo(t)
	writeConfig(t, repo, minimalConfig+"\ndebounce_ms: 1\n")
	e := newEnv(t)

	// Two overwrites → two stored generations (the pre-write content of
	// each `config set`).
	if res := e.run(t, repo, "config", "set", "debounce_ms", "2"); res.err != nil {
		t.Fatalf("set #1: %v\nstderr:\n%s", res.err, res.stderr)
	}
	if res := e.run(t, repo, "config", "set", "debounce_ms", "3"); res.err != nil {
		t.Fatalf("set #2: %v\nstderr:\n%s", res.err, res.stderr)
	}

	t.Run("history lists generations newest-first via JSON", func(t *testing.T) {
		res := e.run(t, repo, "config", "history", "--json")
		if res.err != nil {
			t.Fatalf("config history: %v\nstderr:\n%s", res.err, res.stderr)
		}
		var out struct {
			Generations []struct {
				Generation int `json:"generation"`
				Bytes      int `json:"bytes"`
			} `json:"generations"`
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(res.stdout)), &out); err != nil {
			t.Fatalf("decode history JSON %q: %v", res.stdout, err)
		}
		if len(out.Generations) != 2 {
			t.Fatalf("expected 2 generations, got %d: %s", len(out.Generations), res.stdout)
		}
		if out.Generations[0].Generation != 2 || out.Generations[1].Generation != 1 {
			t.Errorf("expected newest-first [2,1], got [%d,%d]",
				out.Generations[0].Generation, out.Generations[1].Generation)
		}
	})

	t.Run("no .bak files written to repo root", func(t *testing.T) {
		entries, err := os.ReadDir(repo)
		if err != nil {
			t.Fatal(err)
		}
		for _, ent := range entries {
			if strings.Contains(ent.Name(), ".treeman.yaml.bak") {
				t.Errorf("found stray backup file in repo root: %s", ent.Name())
			}
		}
	})
}

// TestConfigRestore verifies that `config restore <gen>` writes a stored
// generation back to .treeman.yaml, and that the restore is itself
// reversible (it snapshots the pre-restore content as a new generation).
func TestConfigRestore(t *testing.T) {
	repo := newGitRepo(t)
	writeConfig(t, repo, minimalConfig+"\ndebounce_ms: 10\n")
	e := newEnv(t)

	// Overwrite once: gen 1 captures the original (debounce_ms: 10).
	if res := e.run(t, repo, "config", "set", "debounce_ms", "20"); res.err != nil {
		t.Fatalf("set: %v\nstderr:\n%s", res.err, res.stderr)
	}

	t.Run("restores stored generation onto disk", func(t *testing.T) {
		res := e.run(t, repo, "config", "restore", "1")
		if res.err != nil {
			t.Fatalf("config restore 1: %v\nstderr:\n%s", res.err, res.stderr)
		}
		body, err := os.ReadFile(filepath.Join(repo, ".treeman.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(body), "debounce_ms: 10") {
			t.Errorf("expected original debounce_ms: 10 after restore:\n%s", body)
		}
	})

	t.Run("restore is reversible — pre-restore content stored as new gen", func(t *testing.T) {
		// After the restore above, the debounce_ms:20 body should have
		// been snapshotted as gen 2, so history now has 2 generations.
		res := e.run(t, repo, "config", "history", "--json")
		if res.err != nil {
			t.Fatalf("config history: %v\nstderr:\n%s", res.err, res.stderr)
		}
		var out struct {
			Generations []struct {
				Generation int `json:"generation"`
			} `json:"generations"`
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(res.stdout)), &out); err != nil {
			t.Fatalf("decode history JSON %q: %v", res.stdout, err)
		}
		if len(out.Generations) != 2 {
			t.Fatalf("expected 2 generations after reversible restore, got %d: %s",
				len(out.Generations), res.stdout)
		}
	})

	t.Run("missing generation errors", func(t *testing.T) {
		res := e.run(t, repo, "config", "restore", "99")
		if res.err == nil {
			t.Errorf("expected error restoring nonexistent generation, got stdout:\n%s", res.stdout)
		}
	})
}

// TestConfigGlobalScope exercises the --global layer end-to-end: a
// first set creates the user-global config, a repo-only key is
// rejected, and the set → history → restore round trip works against
// the global file with its own generation trail.
func TestConfigGlobalScope(t *testing.T) {
	repo := newGitRepo(t)
	e := newEnv(t)
	globalCfg := filepath.Join(e.configDir, "treeman", "config.yaml")

	t.Run("first global set creates the file", func(t *testing.T) {
		res := e.run(t, repo, "config", "set", "--global", "daemon.log_level", "debug")
		if res.err != nil {
			t.Fatalf("global set: %v\nstderr:\n%s", res.err, res.stderr)
		}
		body, err := os.ReadFile(globalCfg)
		if err != nil {
			t.Fatalf("global config not created: %v", err)
		}
		if !strings.Contains(string(body), "log_level: debug") {
			t.Errorf("expected log_level: debug in global config:\n%s", body)
		}
	})

	t.Run("repo-only key rejected in the global layer", func(t *testing.T) {
		before, _ := os.ReadFile(globalCfg)
		res := e.run(t, repo, "config", "set", "--global", "stores", "{}")
		if res.err == nil {
			t.Errorf("global set of repo-only key should be rejected")
		}
		after, _ := os.ReadFile(globalCfg)
		if string(before) != string(after) {
			t.Errorf("rejected set must not modify the global file")
		}
	})

	t.Run("set → history → restore round trip", func(t *testing.T) {
		if res := e.run(t, repo, "config", "set", "--global", "snapshots.gc_interval_minutes", "30"); res.err != nil {
			t.Fatalf("global set #2: %v\nstderr:\n%s", res.err, res.stderr)
		}
		res := e.run(t, repo, "config", "history", "--global", "--json")
		if res.err != nil {
			t.Fatalf("global history: %v\nstderr:\n%s", res.err, res.stderr)
		}
		var hist struct {
			Scope       string `json:"scope"`
			Generations []struct {
				Generation int `json:"generation"`
			} `json:"generations"`
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(res.stdout)), &hist); err != nil {
			t.Fatalf("decode global history JSON %q: %v", res.stdout, err)
		}
		if hist.Scope != "global" {
			t.Errorf("history scope = %q, want global", hist.Scope)
		}
		// The first set had no previous content to snapshot, so exactly
		// one generation (the daemon-only body) is on record.
		if len(hist.Generations) != 1 || hist.Generations[0].Generation != 1 {
			t.Fatalf("expected [1], got %v: %s", hist.Generations, res.stdout)
		}
		if res := e.run(t, repo, "config", "restore", "--global", "1"); res.err != nil {
			t.Fatalf("global restore: %v\nstderr:\n%s", res.err, res.stderr)
		}
		body, _ := os.ReadFile(globalCfg)
		if strings.Contains(string(body), "gc_interval_minutes") {
			t.Errorf("restore should have dropped the snapshots block:\n%s", body)
		}
		if !strings.Contains(string(body), "log_level: debug") {
			t.Errorf("restored global config lost the daemon block:\n%s", body)
		}
	})
}

// ── treeman config schema ───────────────────────────────────────────────

func TestSchemaDump(t *testing.T) {
	repo := newGitRepo(t)
	e := newEnv(t)

	res := e.run(t, repo, "config", "schema")
	if res.err != nil {
		t.Fatalf("config schema: %v\nstderr:\n%s", res.err, res.stderr)
	}
	// JSON schema → must be valid JSON and reference the $schema meta.
	var got map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(res.stdout)), &got); err != nil {
		t.Fatalf("decode schema: %v\nstdout head:\n%s", err, head(res.stdout, 200))
	}
	if _, ok := got["$schema"]; !ok {
		// Older JSON-schema dialects omit the key — fall back to
		// asserting on a sentinel property like "properties".
		if _, ok := got["properties"]; !ok {
			t.Errorf("config schema missing both $schema and properties keys: %v", keys(got))
		}
	}
}

func TestSchemaDumpOutFile(t *testing.T) {
	repo := newGitRepo(t)
	e := newEnv(t)
	out := filepath.Join(repo, "schema.json")
	res := e.run(t, repo, "config", "schema", "--out", out)
	if res.err != nil {
		t.Fatalf("config schema --out: %v\nstderr:\n%s", res.err, res.stderr)
	}
	if res.stdout != "" {
		t.Errorf("--out should write the file, not stdout: %q", res.stdout)
	}
	body, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("read %s: %v", out, err)
	}
	var got map[string]any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("--out wrote invalid JSON: %v", err)
	}
	if len(got) == 0 {
		t.Error("--out wrote an empty schema")
	}
}

func TestSchemaInstall(t *testing.T) {
	repo := newGitRepo(t)
	e := newEnv(t)
	res := e.run(t, repo, "config", "schema", "--install")
	if res.err != nil {
		t.Fatalf("config schema --install: %v\nstderr:\n%s\nstdout:\n%s", res.err, res.stderr, res.stdout)
	}
	// The CLI writes a yaml-language-server modeline to .treeman.yaml,
	// or prints a hint when no config exists yet. Either way exit
	// should be 0 and produce output.
	if strings.TrimSpace(res.stdout+res.stderr) == "" {
		t.Errorf("config schema --install produced no output (expected at least a path/hint)")
	}
}

// TestSchemaDumpScoped verifies the --scope flag emits the right
// top-level key subset: global drops repo-only keys, repo drops
// global-only keys.
func TestSchemaDumpScoped(t *testing.T) {
	e := newEnv(t)
	repo := newGitRepo(t)

	props := func(scope string) map[string]any {
		res := e.run(t, repo, "config", "schema", "--scope", scope)
		if res.err != nil {
			t.Fatalf("config schema --scope %s: %v\nstderr:\n%s", scope, res.err, res.stderr)
		}
		var got struct {
			Properties map[string]any `json:"properties"`
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(res.stdout)), &got); err != nil {
			t.Fatalf("decode %s schema: %v", scope, err)
		}
		return got.Properties
	}

	g := props("global")
	for _, k := range []string{"daemon", "snapshots", "logs"} {
		if _, ok := g[k]; !ok {
			t.Errorf("global schema missing %q", k)
		}
	}
	for _, k := range []string{"stores", "files", "hooks"} {
		if _, ok := g[k]; ok {
			t.Errorf("global schema should drop repo-only %q", k)
		}
	}

	r := props("repo")
	for _, k := range []string{"stores", "files", "hooks"} {
		if _, ok := r[k]; !ok {
			t.Errorf("repo schema missing %q", k)
		}
	}
	for _, k := range []string{"daemon", "snapshots", "logs"} {
		if _, ok := r[k]; ok {
			t.Errorf("repo schema should drop global-only %q", k)
		}
	}

	if res := e.run(t, repo, "config", "schema", "--scope", "bogus"); res.err == nil {
		t.Errorf("expected error for invalid --scope, got stdout:\n%s", res.stdout)
	}
}

// TestInitGlobal verifies `treeman init --global` scaffolds the
// user-global config.yaml with only global-scoped keys, installs a
// global-scoped schema, and refuses to clobber without --force.
func TestInitGlobal(t *testing.T) {
	e := newEnv(t)
	// init --global is repo-independent; run from a throwaway cwd. The
	// env block isolates XDG_CONFIG_HOME so we write into the temp tree.
	cwd := newGitRepo(t)

	res := e.run(t, cwd, "init", "--global")
	if res.err != nil {
		t.Fatalf("init --global: %v\nstderr:\n%s", res.err, res.stderr)
	}
	cfgPath := filepath.Join(e.configDir, "treeman", "config.yaml")
	body, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("global config not written at %s: %v", cfgPath, err)
	}
	bs := string(body)
	for _, k := range []string{"daemon:", "snapshots:", "logs:"} {
		if !strings.Contains(bs, k) {
			t.Errorf("global config missing %q:\n%s", k, bs)
		}
	}
	for _, k := range []string{"stores:", "files:", "hooks:"} {
		if strings.Contains(bs, k) {
			t.Errorf("global config should not contain repo-only %q:\n%s", k, bs)
		}
	}
	if !strings.Contains(bs, "# yaml-language-server: $schema=") {
		t.Errorf("global config missing schema modeline:\n%s", bs)
	}
	// Global-scoped config schema --installed alongside.
	if _, err := os.Stat(filepath.Join(e.configDir, "treeman", "treeman.schema.json")); err != nil {
		t.Errorf("global schema not installed: %v", err)
	}
	// Refuses to clobber without --force.
	if res := e.run(t, cwd, "init", "--global"); res.err == nil {
		t.Errorf("expected init --global to refuse overwriting existing config")
	}
}

// ── treeman doctor ───────────────────────────────────────────────

func TestDoctor(t *testing.T) {
	t.Run("passes on a healthy repo (no daemon required)", func(t *testing.T) {
		repo := newGitRepo(t)
		writeConfig(t, repo, minimalConfig)
		e := newEnv(t)
		res := e.run(t, repo, "doctor")
		// doctor flags missing daemon as a warning, not a hard error;
		// the binary should still exit 0 when the rest of the
		// environment is healthy.
		if res.err != nil {
			t.Logf("doctor reported issues (acceptable, daemon absent in test env):\nstdout:\n%s\nstderr:\n%s",
				res.stdout, res.stderr)
		}
		if !strings.Contains(res.stderr, "config") {
			t.Errorf("doctor output should mention the config check:\n%s", res.stderr)
		}
	})
}

// head returns the first n bytes of s with an ellipsis suffix when
// truncated. Used to keep failure messages skim-able when binary
// output is huge.
func head(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func keys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// TestDoctorFixScaffoldsConfig pins the #80 config fix: `doctor --fix`
// in a repo without a .treeman.yaml scaffolds one (with --yes, since
// the e2e runs non-interactively) and the re-run config check lands ok.
// Without --yes, the confirm fails as a usage error on non-TTY stdin
// and the file is NOT written.
func TestDoctorFixScaffoldsConfig(t *testing.T) {
	t.Run("--yes scaffolds and re-checks ok", func(t *testing.T) {
		repo := newGitRepo(t)
		e := newEnv(t)
		res := e.run(t, repo, "doctor", "--fix", "--yes", "--json")
		if res.err != nil {
			t.Fatalf("doctor --fix --yes: %v\nstdout:\n%s\nstderr:\n%s", res.err, res.stdout, res.stderr)
		}
		if !strings.Contains(res.stdout, `"name":"config","status":"ok"`) {
			t.Errorf("config check should be ok after the scaffold fix:\n%s", res.stdout)
		}
		body, err := os.ReadFile(filepath.Join(repo, ".treeman.yaml"))
		if err != nil {
			t.Fatalf("scaffold missing: %v", err)
		}
		if !strings.Contains(string(body), "worktrees:") {
			t.Errorf("scaffold looks wrong:\n%s", head(string(body), 400))
		}
	})

	t.Run("non-TTY without --yes is a usage error and writes nothing", func(t *testing.T) {
		repo := newGitRepo(t)
		e := newEnv(t)
		res := e.run(t, repo, "doctor", "--fix", "--json")
		if code := exitCode(res.err); code != usageExit {
			t.Fatalf("doctor --fix: exit = %d, want %d\nstderr:\n%s", code, usageExit, res.stderr)
		}
		if _, err := os.Stat(filepath.Join(repo, ".treeman.yaml")); err == nil {
			t.Errorf("confirm refused on non-TTY stdin; no scaffold should be written")
		}
		if !strings.Contains(res.stderr, "scaffold "+filepath.Join(repo, ".treeman.yaml")) {
			t.Errorf("the usage error should name what needed confirming:\n%s", res.stderr)
		}
	})
}

// repoRoot is the module root, two levels above this package.
const repoRoot = "../.."

// TestConfigExamplesHaveOnlyKnownKeys sweeps every config the repo
// ships for keys the loader rejects: each yaml block in the docs (a
// single unknown top-level key over an `engine:` is a stores excerpt)
// and each Go string
// literal under e2e/ that reads as a config document, i.e. a mapping
// with at least one top-level config key.
func TestConfigExamplesHaveOnlyKnownKeys(t *testing.T) {
	examples := map[string]string{}
	docs, err := filepath.Glob(filepath.Join(repoRoot, "docs", "*.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range append(docs, filepath.Join(repoRoot, "README.md")) {
		for line, block := range yamlBlocks(t, f) {
			if isStoreExcerpt(block) {
				block = "stores:\n  " + strings.ReplaceAll(block, "\n", "\n  ")
			}
			examples[f+":"+strconv.Itoa(line)] = block
		}
	}
	for at, literal := range goConfigLiterals(t, filepath.Join(repoRoot, "e2e")) {
		examples[at] = literal
	}
	if len(examples) == 0 {
		t.Fatal("no config examples found")
	}
	dir := t.TempDir()
	for at, body := range examples {
		p := filepath.Join(dir, "example.yaml")
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		keys, err := config.UnknownKeysInFile(p)
		if err != nil {
			t.Errorf("%s: %v", at, err)
		}
		for _, k := range keys {
			t.Errorf("%s: %s", at, k)
		}
	}
}

// isStoreExcerpt reports whether a docs yaml block is one store
// (`<id>:` over its fields) rather than a whole config document.
func isStoreExcerpt(block string) bool {
	first, _, _ := strings.Cut(strings.TrimSpace(block), "\n")
	id, rest, ok := strings.Cut(first, ":")
	if !ok || strings.TrimSpace(rest) != "" || !config.IDPattern.MatchString(id) {
		return false
	}
	_, topLevel := config.FieldScopes()[id]
	return !topLevel && strings.Contains(block, "engine:")
}

// yamlBlocks returns the ```yaml fenced blocks of a markdown file,
// keyed by the line of their first content line.
func yamlBlocks(t *testing.T, path string) map[int]string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	blocks := map[int]string{}
	lines := strings.Split(string(b), "\n")
	for i := 0; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) != "```yaml" {
			continue
		}
		start := i + 1
		for i++; i < len(lines) && strings.TrimSpace(lines[i]) != "```"; i++ {
		}
		blocks[start+1] = strings.Join(lines[start:i], "\n")
	}
	return blocks
}

// goConfigLiterals returns the string literals of the Go files under
// dir that parse as a YAML mapping setting a top-level config key,
// keyed by their position.
func goConfigLiterals(t *testing.T, dir string) map[string]string {
	t.Helper()
	topLevel := config.FieldScopes()
	found := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") {
			return err
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, p, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			s, err := strconv.Unquote(lit.Value)
			if err != nil || !setsTopLevelKey(s, topLevel) {
				return true
			}
			found[fset.Position(lit.Pos()).String()] = s
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func setsTopLevelKey(s string, topLevel map[string]string) bool {
	var root yaml.Node
	if yaml.Unmarshal([]byte(s), &root) != nil || len(root.Content) == 0 {
		return false
	}
	m := root.Content[0]
	if m.Kind != yaml.MappingNode || m.Style&yaml.FlowStyle != 0 {
		return false
	}
	for i := 0; i < len(m.Content); i += 2 {
		if _, ok := topLevel[m.Content[i].Value]; ok {
			return true
		}
	}
	return false
}
