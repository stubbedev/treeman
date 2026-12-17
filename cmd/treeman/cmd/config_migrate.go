package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/urfave/cli/v3"
	"go.yaml.in/yaml/v4"

	"github.com/stubbedev/treeman/internal/atomic_file"
	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/ui"
	"github.com/stubbedev/treeman/pkg/cli_out"
)

func configMigrate() *cli.Command {
	return withSeeAlso(withExamples(withArgs(withResult[cli_out.ConfigMigration](&cli.Command{
		Name:  "migrate",
		Usage: "Convert an old config to the current format",
		Description: `With no file, converts every layer of the current repo that exists:
.treeman.yaml, .treeman.local.yaml, hierarchical fragments, the global
config, and the files they include.

Default prints a unified diff per changed file and exits 0.
--write snapshots each changed file to config history and rewrites it
in place (temp file + rename).
--check exits 1 when any file would change.`,
		Flags: []cli.Flag{
			&cli.BoolFlag{Name: "write", Usage: "rewrite the converted files in place and record their prior content in config history"},
			&cli.BoolFlag{Name: "check", Aliases: []string{"c"}, Usage: "exit 1 when any file would change"},
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			return runConfigMigrate(ctx, c.Args().Slice(), c.Bool("write"), c.Bool("check"))
		},
	}), configMigrateSpec),
		`treeman config migrate`,
		`treeman config migrate --write`,
		`treeman config migrate --check .treeman.yaml`,
	), "treeman config show", "treeman config history")
}

var configMigrateSpec = argsSpec{usage: "[file...]", max: -1}

type migrateTarget struct {
	path     string
	diff     string
	oldBody  []byte
	newBody  []byte
	display  string
	changed  bool
	warnings []string
	written  bool
}

func runConfigMigrate(ctx context.Context, args []string, write, check bool) error {
	if write && check {
		return cli_err.Usagef("--write and --check are mutually exclusive")
	}
	paths, repoRoot, err := discoverMigratePaths(args)
	if err != nil {
		return err
	}
	targets := make([]migrateTarget, len(paths))
	inputs := make([]config.MigrateFile, len(paths))
	for i, p := range paths {
		body, err := os.ReadFile(p)
		if err != nil {
			return fmt.Errorf("read %s for migration: %w", p, err)
		}
		targets[i] = migrateTarget{path: p, oldBody: body, display: displayConfigPath(p, repoRoot)}
		inputs[i] = config.MigrateFile{Path: p, Body: body}
	}
	migrated, err := config.MigrateFiles(inputs)
	if err != nil {
		return fmt.Errorf("migrate config: %w", err)
	}
	doc := cli_out.ConfigMigration{Files: make([]cli_out.ConfigMigrateFile, len(migrated))}
	var diffs strings.Builder
	for i, mf := range migrated {
		t := &targets[i]
		t.newBody = mf.Body
		t.changed = mf.Changed
		t.warnings = mf.Warnings
		if t.changed {
			doc.Changed = true
			t.diff = unifiedDiff(t.display, t.oldBody, t.newBody)
			diffs.WriteString(t.diff)
		}
		doc.Files[i] = cli_out.ConfigMigrateFile{
			File:     t.display,
			Changed:  t.changed,
			Diff:     t.diff,
			Warnings: slices.Clone(t.warnings),
		}
	}
	if write && doc.Changed {
		if err := writeMigratedTargets(ctx, repoRoot, targets); err != nil {
			return err
		}
		doc.Written = true
	}
	out := ui.OutputFrom(ctx)
	for _, t := range targets {
		for _, w := range t.warnings {
			out.Warn("%s: %s", t.display, w)
		}
	}
	if write {
		for _, t := range targets {
			if t.written {
				out.Success("migrated %s", t.display)
			}
		}
	}
	if err := out.Result(doc, func(w io.Writer) {
		_, _ = io.WriteString(w, diffs.String())
	}); err != nil {
		return err
	}
	if check && doc.Changed {
		return fmt.Errorf("%d config file(s) need migration; run `treeman config migrate --write`", changedCount(targets))
	}
	return nil
}

func changedCount(targets []migrateTarget) int {
	n := 0
	for _, t := range targets {
		if t.changed {
			n++
		}
	}
	return n
}

func writeMigratedTargets(ctx context.Context, repoRoot string, targets []migrateTarget) error {
	st, err := openDefaultStore(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	for i := range targets {
		t := &targets[i]
		if !t.changed {
			continue
		}
		histRoot := configHistoryRoot(repoRoot, t.path)
		if _, err := st.SnapshotConfig(ctx, histRoot, t.path, t.oldBody); err != nil {
			return fmt.Errorf("snapshot %s before migrating it: %w", t.path, err)
		}
		if err := atomic_file.Write(t.path, t.newBody, 0o644); err != nil {
			return fmt.Errorf("write migrated %s: %w", t.path, err)
		}
		t.written = true
	}
	return nil
}

func configHistoryRoot(repoRoot, path string) string {
	if repoRoot != "" {
		if rel, err := filepath.Rel(repoRoot, path); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return repoRoot
		}
	}
	return filepath.Dir(path)
}

func displayConfigPath(path, repoRoot string) string {
	cwd, err := os.Getwd()
	if err == nil {
		if rel, rerr := filepath.Rel(cwd, path); rerr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return filepath.ToSlash(rel)
		}
	}
	if repoRoot != "" {
		if rel, rerr := filepath.Rel(
			repoRoot,
			path,
		); rerr == nil && rel != ".." &&
			!strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return filepath.ToSlash(rel)
		}
	}
	return filepath.ToSlash(path)
}

func discoverMigratePaths(args []string) (paths []string, repoRoot string, err error) {
	explicit := len(args) > 0
	var roots []string
	if explicit {
		repoRoot, roots, err = explicitMigrateRoots(args)
	} else {
		repoRoot, roots, err = repoMigrateRoots()
	}
	if err != nil {
		return nil, repoRoot, err
	}
	collector := &includeCollector{seen: map[string]bool{}, stack: map[string]bool{}}
	for _, root := range roots {
		if err := collector.walk(root, explicit); err != nil {
			return nil, repoRoot, err
		}
	}
	return collector.paths, repoRoot, nil
}

func explicitMigrateRoots(args []string) (repoRoot string, roots []string, err error) {
	repoRoot, _ = resolveRepo()
	for _, arg := range args {
		abs, err := absPath(arg)
		if err != nil {
			return repoRoot, nil, err
		}
		info, err := os.Stat(abs)
		if err != nil {
			return repoRoot, nil, fmt.Errorf("config file %s: %w", abs, err)
		}
		if info.IsDir() {
			return repoRoot, nil, fmt.Errorf("config file %s: is a directory", abs)
		}
		roots = append(roots, abs)
	}
	return repoRoot, roots, nil
}

func repoMigrateRoots() (repoRoot string, roots []string, err error) {
	repoRoot, err = resolveRepo()
	if err != nil {
		return "", nil, fmt.Errorf("find the repo whose config layers to migrate: %w", err)
	}
	if gp, ok := config.GlobalConfigPath(); ok {
		ok, err := existingConfigFile(gp)
		if err != nil {
			return repoRoot, nil, err
		}
		if ok {
			roots = append(roots, filepath.Clean(gp))
		}
	}
	for _, candidate := range []string{
		filepath.Join(repoRoot, ".treeman.yaml"),
		filepath.Join(repoRoot, ".treeman.local.yaml"),
	} {
		ok, err := existingConfigFile(candidate)
		if err != nil {
			return repoRoot, nil, err
		}
		if ok {
			roots = append(roots, candidate)
		}
	}
	fragments, err := nestedConfigFragments(repoRoot)
	if err != nil {
		return repoRoot, nil, err
	}
	return repoRoot, append(roots, fragments...), nil
}

func existingConfigFile(path string) (bool, error) {
	_, err := os.Stat(path)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, os.ErrNotExist):
		return false, nil
	default:
		return false, fmt.Errorf("stat %s: %w", path, err)
	}
}

type includeCollector struct {
	seen  map[string]bool
	stack map[string]bool
	paths []string
}

func (c *includeCollector) walk(path string, required bool) error {
	path = filepath.Clean(path)
	if c.stack[path] {
		return fmt.Errorf("include cycle at %s", path)
	}
	body, readErr := os.ReadFile(path)
	if readErr != nil {
		if errors.Is(readErr, os.ErrNotExist) && !required {
			return nil
		}
		return fmt.Errorf("read config %s: %w", path, readErr)
	}
	var includeDoc struct {
		Include []string `yaml:"include"`
	}
	if err := yaml.Unmarshal(body, &includeDoc); err != nil {
		return fmt.Errorf("parse include list in %s: %w", path, err)
	}
	c.stack[path] = true
	for _, inc := range includeDoc.Include {
		if inc == "" {
			return fmt.Errorf("include list in %s has an empty entry", path)
		}
		if !filepath.IsAbs(inc) {
			inc = filepath.Join(filepath.Dir(path), inc)
		}
		if err := c.walk(filepath.Clean(inc), false); err != nil {
			return err
		}
	}
	delete(c.stack, path)
	if !c.seen[path] {
		c.seen[path] = true
		c.paths = append(c.paths, path)
	}
	return nil
}

func nestedConfigFragments(repoRoot string) ([]string, error) {
	skip := map[string]bool{
		".git": true, ".worktrees": true, "node_modules": true, "vendor": true,
		".direnv": true, ".cache": true,
	}
	var out []string
	err := filepath.WalkDir(repoRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != repoRoot && skip[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() == ".treeman.yaml" && path != filepath.Join(repoRoot, ".treeman.yaml") {
			out = append(out, path)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("find hierarchical config fragments under %s: %w", repoRoot, err)
	}
	slices.SortFunc(out, func(a, b string) int {
		da := strings.Count(filepath.ToSlash(a), "/")
		db := strings.Count(filepath.ToSlash(b), "/")
		if da != db {
			return da - db
		}
		return strings.Compare(a, b)
	})
	return out, nil
}

type diffOp struct {
	kind      byte
	line      string
	oldBefore int
	newBefore int
}

func splitDiffLines(b []byte) []string {
	if len(b) == 0 {
		return nil
	}
	s := string(b)
	s = strings.TrimSuffix(s, "\n")
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = strings.TrimSuffix(lines[i], "\r")
	}
	return lines
}

func unifiedDiff(display string, oldBody, newBody []byte) string {
	ops := buildDiffOps(splitDiffLines(oldBody), splitDiffLines(newBody))
	var changes []int
	for idx, op := range ops {
		if op.kind != ' ' {
			changes = append(changes, idx)
		}
	}
	if len(changes) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "--- a/%s\n+++ b/%s\n", display, display)
	const contextLines = 3
	for ci := 0; ci < len(changes); {
		start := max(0, changes[ci]-contextLines)
		end := min(len(ops), changes[ci]+contextLines+1)
		ci++
		for ci < len(changes) && changes[ci]-contextLines <= end {
			end = min(len(ops), changes[ci]+contextLines+1)
			ci++
		}
		emitDiffHunk(&b, ops[start:end])
	}
	return b.String()
}

func buildDiffOps(oldLines, newLines []string) []diffOp {
	n, m := len(oldLines), len(newLines)
	dp := make([][]int, n+1)
	for i := range dp {
		dp[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			switch {
			case oldLines[i] == newLines[j]:
				dp[i][j] = dp[i+1][j+1] + 1
			case dp[i+1][j] >= dp[i][j+1]:
				dp[i][j] = dp[i+1][j]
			default:
				dp[i][j] = dp[i][j+1]
			}
		}
	}
	ops := make([]diffOp, 0, n+m)
	i, j := 0, 0
	for i < n || j < m {
		switch {
		case i < n && j < m && oldLines[i] == newLines[j]:
			ops = append(ops, diffOp{kind: ' ', line: oldLines[i], oldBefore: i, newBefore: j})
			i++
			j++
		case j < m && (i == n || dp[i][j+1] > dp[i+1][j]):
			ops = append(ops, diffOp{kind: '+', line: newLines[j], oldBefore: i, newBefore: j})
			j++
		default:
			ops = append(ops, diffOp{kind: '-', line: oldLines[i], oldBefore: i, newBefore: j})
			i++
		}
	}
	return ops
}

func emitDiffHunk(b *strings.Builder, ops []diffOp) {
	oldCount, newCount := 0, 0
	for _, op := range ops {
		if op.kind != '+' {
			oldCount++
		}
		if op.kind != '-' {
			newCount++
		}
	}
	oldStart := ops[0].oldBefore + 1
	newStart := ops[0].newBefore + 1
	if ops[0].kind == '+' || oldCount == 0 {
		oldStart = ops[0].oldBefore
	}
	if ops[0].kind == '-' || newCount == 0 {
		newStart = ops[0].newBefore
	}
	fmt.Fprintf(b, "@@ -%d,%d +%d,%d @@\n", oldStart, oldCount, newStart, newCount)
	for _, op := range ops {
		b.WriteByte(op.kind)
		b.WriteString(op.line)
		b.WriteByte('\n')
	}
}
