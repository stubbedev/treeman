package doctor

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/hooks"
	"github.com/stubbedev/treeman/internal/resolve"
)

// checkHooks probes one thing: a `setup:` step that installs
// dependencies with the framework's boot scripts still armed.
//
// That phase runs before the engine databases exist, so a package
// manager whose post-install script boots the app (Laravel's
// `post-autoload-dump` → `artisan package:discover` / `vendor:publish`,
// an npm `postinstall` that runs the framework CLI) queries a database
// that is not there yet and dies with "Unknown database". The failure is
// non-deterministic — it only lands when the boot happens to touch the
// DB (issue #27: a `random_int(1, 50)` prune gate in a Telescope
// listener, so 2 of 9 concurrent creates failed) — and it costs the
// whole cold install first, 39 s to 164 s, before surfacing.
//
// The contract is documented, but nothing enforced it, so a repo could
// carry the unguarded hook for weeks. This turns it into a warn at
// config-load time.
func checkHooks(repoRoot string) Result {
	cfg, err := resolve.LoadResolved(repoRoot)
	if err != nil {
		return Result{Name: hooksCheck, Status: StatusSkip, Detail: "config not loadable: " + err.Error()}
	}
	if len(cfg.Setup) == 0 {
		return Result{Name: hooksCheck, Status: StatusSkip, Detail: fmt.Sprintf("no %s steps", hooks.Setup)}
	}
	bootScripts := repoBootScripts(repoRoot)

	var risky, missing, hints []string
	for _, name := range sortedSetupSteps(cfg) {
		step := cfg.Setup[name]
		for _, cmd := range step.Run {
			mgr, ok := installManagerIn(cmd)
			if !ok {
				continue
			}
			if len(step.Inputs) == 0 {
				suggestion := fmt.Sprintf("add `inputs: [%s]` to setup.%s so treeman skips it when they are unchanged",
					strings.Join(mgr.inputs, ", "), name)
				missing = append(missing, fmt.Sprintf("setup.%s: %q declares no inputs (suggested lockfile: %s)", name, cmd, mgr.lockfile))
				hints = append(hints, suggestion)
			}
			if manifest := bootingPackageManager(cmd); manifest != "" && bootScripts[manifest] != "" && !scriptsDisarmed(cmd, manifest) {
				risky = append(risky, fmt.Sprintf("%q (%s runs %s)", cmd, manifest, bootScripts[manifest]))
			}
		}
	}
	if len(risky) == 0 && len(missing) == 0 {
		detail := fmt.Sprintf("%d %s step(s); no unguarded dependency install", len(cfg.Setup), hooks.Setup)
		if len(bootScripts) == 0 {
			detail = fmt.Sprintf("%d %s step(s); no framework boot scripts in the repo's manifests", len(cfg.Setup), hooks.Setup)
		}
		return Result{Name: hooksCheck, Status: StatusOK, Detail: detail}
	}
	var details, allHints []string
	if len(risky) > 0 {
		details = append(details, fmt.Sprintf(
			"%s installs dependencies with framework boot scripts armed, but the engine databases do not exist in that phase: %s",
			hooks.Setup, strings.Join(risky, "; ")))
		allHints = append(allHints, fmt.Sprintf(
			"disarm the scripts in this phase (`composer install --no-scripts` / `npm install --ignore-scripts`) and re-run them from "+
				"%s, or move the whole install there — see the Laravel recipe in docs/configuration.md#hooks",
			hooks.Ready))
	}
	if len(missing) > 0 {
		details = append(details, "setup steps install dependencies without inputs: "+strings.Join(missing, "; "))
		allHints = append(allHints, strings.Join(hints, "; "))
	}
	return Result{
		Name:   hooksCheck,
		Status: StatusWarn,
		Detail: strings.Join(details, "; "),
		Hint:   strings.Join(allHints, "; "),
	}
}

func sortedSetupSteps(cfg config.Config) []string {
	names := make([]string, 0, len(cfg.Setup))
	for name := range cfg.Setup {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

type installManager struct {
	name     string
	manifest string
	inputs   []string
	lockfile string
	commands []string
}

var installManagers = []installManager{
	{
		name:     "pnpm",
		manifest: "npm",
		inputs:   []string{"package.json", "pnpm-lock.yaml"},
		lockfile: "pnpm-lock.yaml",
		commands: []string{"pnpm install"},
	},
	{name: "bun", manifest: "npm", inputs: []string{"package.json", "bun.lock"}, lockfile: "bun.lock", commands: []string{"bun install"}},
	{
		name:     "yarn",
		manifest: "npm",
		inputs:   []string{"package.json", "yarn.lock"},
		lockfile: "yarn.lock",
		commands: []string{"yarn install"},
	},
	{
		name:     "npm",
		manifest: "npm",
		inputs:   []string{"package.json", "package-lock.json"},
		lockfile: "package-lock.json",
		commands: []string{"npm install", "npm ci"},
	},
	{
		name:     "composer",
		manifest: "composer",
		inputs:   []string{"composer.json", "composer.lock"},
		lockfile: "composer.lock",
		commands: []string{"composer install", "composer update", "composer dump-autoload"},
	},
	{name: "uv", inputs: []string{"pyproject.toml", "uv.lock"}, lockfile: "uv.lock", commands: []string{"uv sync", "uv pip install"}},
	{name: "poetry", inputs: []string{"pyproject.toml", "poetry.lock"}, lockfile: "poetry.lock", commands: []string{"poetry install"}},
	{name: "pip", inputs: []string{"requirements.txt"}, lockfile: "requirements.txt", commands: []string{"pip install"}},
	{name: "go", inputs: []string{"go.mod", "go.sum"}, lockfile: "go.sum", commands: []string{"go mod download"}},
	{name: "cargo", inputs: []string{"Cargo.toml", "Cargo.lock"}, lockfile: "Cargo.lock", commands: []string{"cargo fetch"}},
	{name: "bundle", inputs: []string{"Gemfile", "Gemfile.lock"}, lockfile: "Gemfile.lock", commands: []string{"bundle install"}},
}

func installManagerIn(step string) (installManager, bool) {
	s := strings.ToLower(step)
	for _, m := range installManagers {
		for _, cmd := range m.commands {
			if strings.Contains(s, cmd) {
				return m, true
			}
		}
	}
	return installManager{}, false
}

// reEnvGuard matches an inline env assignment at the start of the step
// or of a chained segment — `DB_DATABASE=… composer install`, the guard
// shape issue #27 asks to be treated as deliberate.
var reEnvGuard = regexp.MustCompile(`(^|&&\s*|;\s*|\|\|\s*)[A-Za-z_][A-Za-z0-9_]*=`)

// bootingPackageManager classifies a hook step as a dependency install
// whose post-install scripts can boot the app. Returns the manifest key
// ("composer" / "npm") the scripts would come from, or "".
func bootingPackageManager(step string) string {
	mgr, ok := installManagerIn(step)
	if !ok {
		return ""
	}
	return mgr.manifest
}

// scriptsDisarmed reports whether the step already opts out of the
// post-install scripts, or prefixes an env guard.
func scriptsDisarmed(step, mgr string) bool {
	s := strings.ToLower(step)
	flag := "--no-scripts"
	if mgr == "npm" {
		flag = "--ignore-scripts"
	}
	return strings.Contains(s, flag) || reEnvGuard.MatchString(step)
}

// repoBootScripts reads composer.json / package.json and reports, per
// manifest key, the install script that boots the framework — the thing
// that turns a dependency install into an app boot. Returns only the
// entries whose script actually invokes a framework CLI; a manifest
// whose post-install hook just moves files is not a problem here.
func repoBootScripts(repoRoot string) map[string]string {
	out := map[string]string{}
	type manifest struct {
		file    string
		key     string
		scripts []string
	}
	for _, m := range []manifest{
		{"composer.json", "composer", []string{"post-autoload-dump", "post-install-cmd", "post-update-cmd"}},
		{"package.json", "npm", []string{"postinstall", "prepare"}},
	} {
		body, err := os.ReadFile(filepath.Join(repoRoot, m.file))
		if err != nil {
			continue
		}
		var doc struct {
			Scripts map[string]json.RawMessage `json:"scripts"`
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			continue
		}
		for _, name := range m.scripts {
			raw, ok := doc.Scripts[name]
			if !ok {
				continue
			}
			if cmd := frameworkCommandIn(string(raw)); cmd != "" {
				out[m.key] = name + " → " + cmd
				break
			}
		}
	}
	return out
}

// frameworkCommandIn returns the first framework CLI referenced in a
// raw script value (string or array of strings, hence the substring
// scan over the raw JSON), or "".
func frameworkCommandIn(raw string) string {
	for _, cli := range []string{"artisan", "bin/console", "bin/rails", "manage.py", "craft", "yii"} {
		if strings.Contains(raw, cli) {
			return cli
		}
	}
	return ""
}
