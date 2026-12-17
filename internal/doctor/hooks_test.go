package doctor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestCheckHooksBootScriptGuard covers the three verdicts issue #27 asks
// for: an unguarded install in setup warns, the same install with the
// scripts disarmed (flag or env guard) is ok, and a repo whose manifests
// boot nothing is ok regardless of the setup step.
func TestCheckHooksBootScriptGuard(t *testing.T) {
	const composerBoots = `{"scripts":{"post-autoload-dump":["@php artisan package:discover --ansi"]}}`
	const composerInert = `{"scripts":{"post-autoload-dump":["echo hi"]}}`

	cases := []struct {
		name     string
		composer string
		hook     string
		want     Status
	}{
		{"unguarded install warns", composerBoots, "composer install --no-interaction", "warn"},
		{"no-scripts is fine", composerBoots, "composer install --no-scripts", "ok"},
		{"env guard is fine", composerBoots, "DB_DATABASE=none composer install", "ok"},
		{"inert boot script is fine", composerInert, "composer install", "ok"},
		{"unrelated step is fine", composerBoots, "git pull --ff-only", "ok"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			repo := t.TempDir()
			write := func(name, body string) {
				if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			write("composer.json", c.composer)
			write(".treeman.yaml", "setup:\n  deps:\n    run: \""+c.hook+"\"\n    inputs: [composer.json, composer.lock]\n")
			if got := checkHooks(repo); got.Status != c.want {
				t.Errorf("status = %q, want %q (detail: %s)", got.Status, c.want, got.Detail)
			}
		})
	}
}

// A repo with no setup steps has nothing to check.
func TestCheckHooksNoBeforeEnginesSkips(t *testing.T) {
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, ".treeman.yaml"), []byte("stores: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := checkHooks(repo); got.Status != "skip" {
		t.Errorf("status = %q, want skip (detail: %s)", got.Status, got.Detail)
	}
}

func TestCheckHooksWarnsOnInstallStepWithoutInputs(t *testing.T) {
	for _, tc := range []struct {
		name     string
		hook     string
		lockfile string
	}{
		{"composer", "composer install --no-interaction", "composer.lock"},
		{"npm", "npm ci", "package-lock.json"},
		{"yarn", "yarn install", "yarn.lock"},
		{"pnpm", "pnpm install", "pnpm-lock.yaml"},
		{"bun", "bun install", "bun.lock"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			if err := os.WriteFile(filepath.Join(repo, ".treeman.yaml"),
				[]byte("setup:\n  deps:\n    run: \""+tc.hook+"\"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			got := checkHooks(repo)
			if got.Status != StatusWarn {
				t.Fatalf("status = %q, want warn (detail: %s)", got.Status, got.Detail)
			}
			if !strings.Contains(got.Detail, "setup.deps") || !strings.Contains(got.Detail, tc.lockfile) {
				t.Errorf("detail = %q, want the step and the lockfile %s", got.Detail, tc.lockfile)
			}
			if !strings.Contains(got.Hint, "inputs:") || !strings.Contains(got.Hint, tc.lockfile) {
				t.Errorf("hint = %q, want an inputs suggestion naming %s", got.Hint, tc.lockfile)
			}
		})
	}
}

func TestCheckHooksAcceptsInstallStepWithInputsAndNonInstalls(t *testing.T) {
	for _, cfg := range []string{
		"setup:\n  deps:\n    run: \"composer install --no-interaction\"\n    inputs: [composer.json, composer.lock]\n",
		"setup:\n  deps:\n    run: \"git pull --ff-only\"\n",
	} {
		repo := t.TempDir()
		if err := os.WriteFile(filepath.Join(repo, ".treeman.yaml"), []byte(cfg), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := checkHooks(repo); got.Status != StatusOK {
			t.Errorf("status = %q, want ok (detail: %s, hint: %s)", got.Status, got.Detail, got.Hint)
		}
	}
}
