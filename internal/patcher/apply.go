// Apply orchestrates one `files:` set rule: pick the driver
// (explicit `format:` or extension auto-detect), render every value
// template through the template package, dispatch the in-memory
// rewrite, and write the result to disk. Git's clean/smudge filter
// is wired separately by EnsureFilter — Apply just produces the
// patched file content; the filter handles `git status` / `git
// pull` interactions.
package patcher

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/env_file"
	"github.com/stubbedev/treeman/internal/template"
)

// ApplyResult is the per-file outcome of one Patch application.
type ApplyResult struct {
	File    string  // relative path from the YAML
	Outcome Outcome // Updated / Unchanged / Missing
	Driver  string  // dotenv | phpunit | yaml | json | toml | ini
}

// Apply executes one Patch against the given worktree. Returns
// Missing+nil error when the target file isn't present (caller may
// log + continue). Returns an error only on bad config or write
// failure.
func Apply(p config.PatchRule, worktreePath string, tplCtx template.Context) (ApplyResult, error) {
	if len(p.Set) == 0 {
		return ApplyResult{}, fmt.Errorf("patch %s: `set:` is empty", p.File)
	}
	driver := strings.ToLower(strings.TrimSpace(p.Format))
	if driver == "" {
		driver = detectFormat(p.File)
	}
	if driver == "" {
		return ApplyResult{}, fmt.Errorf("patch %s: cannot infer format from extension; set `format:` explicitly", p.File)
	}
	rendered, err := renderTemplates(p.File, p.Set, tplCtx)
	if err != nil {
		return ApplyResult{}, err
	}
	abs := filepath.Join(worktreePath, p.File)
	if err := insideWorktree(worktreePath, abs); err != nil {
		return ApplyResult{}, fmt.Errorf("patch %s: %w", p.File, err)
	}
	var outcome Outcome
	switch driver {
	case DriverDotenv:
		outcome, err = PatchEnvFile(abs, pairsFrom(rendered))
	case DriverPhpunit, DriverPhpunitEnv:
		outcome, err = PatchPhpunitFile(abs, pairsFrom(rendered))
	case DriverYAML:
		outcome, err = PatchYAMLFile(abs, rendered)
	case DriverJSON:
		outcome, err = PatchJSONFile(abs, rendered)
	case DriverTOML:
		outcome, err = PatchTOMLFile(abs, rendered)
	case DriverINI:
		outcome, err = PatchINIFile(abs, rendered)
	default:
		return ApplyResult{}, fmt.Errorf("patch %s: unknown format %q (want dotenv|phpunit|yaml|json|toml|ini)", p.File, driver)
	}
	if err != nil {
		return ApplyResult{}, fmt.Errorf("patch %s: %w", p.File, err)
	}
	return ApplyResult{File: p.File, Outcome: outcome, Driver: driver}, nil
}

// insideWorktree refuses a patch target that resolves outside the
// worktree — through a files link entry or any other symlink —
// since patching it would write this worktree's values into another
// checkout's file. A missing target passes; the driver reports it.
func insideWorktree(worktreePath, target string) error {
	root, err := filepath.EvalSymlinks(worktreePath)
	if err != nil {
		return fmt.Errorf("resolve worktree %s: %w", worktreePath, err)
	}
	resolved, err := filepath.EvalSymlinks(target)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("resolve %s: %w", target, err)
	}
	rel, err := filepath.Rel(root, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf(
			"%s resolves to %s, outside the worktree %s (through a symlink or files link entry); refusing to patch another checkout's file",
			target,
			resolved,
			root,
		)
	}
	return nil
}

// detectFormat picks a driver from a file path. Returns "" when the
// extension is unknown so the caller can demand explicit `format:`.
func detectFormat(file string) string {
	base := strings.ToLower(filepath.Base(file))
	// `.env`, `.env.local`, `.env.testing.local` — all dotenv. Match
	// on prefix so `.env-flavour` variants line up.
	if base == ".env" || strings.HasPrefix(base, ".env.") || strings.HasSuffix(base, ".env") {
		return DriverDotenv
	}
	ext := filepath.Ext(base)
	// Strip `.dist` from e.g. `phpunit.xml.dist` so the real format
	// extension (.xml) is what we match on.
	if ext == ".dist" {
		ext = filepath.Ext(strings.TrimSuffix(base, ".dist"))
	}
	switch ext {
	case ".yaml", ".yml":
		return DriverYAML
	case ".json":
		return DriverJSON
	case ".toml":
		return DriverTOML
	case ".ini", ".cfg":
		return DriverINI
	case ".xml":
		// Default XML driver is phpunit since that's the only XML
		// shape we know how to edit. Users with other XML files
		// should set `format:` explicitly (and we'll error since
		// we don't have a generic XML driver).
		return DriverPhpunit
	}
	return ""
}

func renderTemplates(file string, raw map[string]string, tplCtx template.Context) (map[string]string, error) {
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		s, err := template.Render(v, tplCtx)
		if err != nil {
			return nil, fmt.Errorf("patch %s: render value for %q: %w", file, k, err)
		}
		// {key} rendering first, then ${VAR} env interpolation — the
		// escape hatch for per-machine values (absolute paths,
		// usernames, local ports outside ports:) (#78).
		out[k] = env_file.ExpandVars(s, nil)
	}
	return out, nil
}

func pairsFrom(m map[string]string) []Pair {
	out := make([]Pair, 0, len(m))
	for _, k := range sortedKeys(m) {
		out = append(out, Pair{Key: k, Value: m[k]})
	}
	return out
}
