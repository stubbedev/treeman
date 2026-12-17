// Package init_gen renders a `.treeman.yaml` scaffold tailored to
// what a given repo looks like on disk.
//
// Detection drives what gets emitted; the runtime never re-detects.
// Every directive treeman acts on at runtime lives in the YAML this
// package writes. Shared by `treeman init` (CLI) and the MCP
// `init_repo` tool so neither has to shell out.
package init_gen

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v4"

	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/internal/config"
	enginepkg "github.com/stubbedev/treeman/internal/engine"
	"github.com/stubbedev/treeman/internal/hooks"
	"github.com/stubbedev/treeman/internal/migrations/framework"
	"github.com/stubbedev/treeman/internal/schema"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/yaml_patch"
)

// ScaffoldRegistry returns the detectors a scaffold consults: the
// built-ins plus the custom `frameworks:` of the global config, the
// only layer that exists before the repo has a `.treeman.yaml`.
func ScaffoldRegistry() (*framework.Registry, error) {
	gcfg, err := config.LoadGlobal()
	if err != nil {
		return nil, fmt.Errorf("load the global config for its custom frameworks: %w", err)
	}
	return framework.RegistryFor(&gcfg), nil
}

// WriteYAML scaffolds a `.treeman.yaml` under cwd from the frameworks
// detected there. Returns the absolute target path, whether a new file
// was created (false when the file already existed and force was
// true), and the body bytes.
func WriteYAML(cwd string, force bool, detected []framework.Spec) (path string, created bool, body string, err error) {
	target := filepath.Join(cwd, ".treeman.yaml")
	_, statErr := os.Stat(target)
	exists := statErr == nil
	if exists && !force {
		return target, false, "", cli_err.Classify(
			cli_err.KindConflict,
			fmt.Errorf("%s already exists (pass --force to overwrite)", target),
		)
	}
	body = RenderTemplate(cwd, detected)
	if err := os.WriteFile(target, []byte(body), 0o644); err != nil {
		return target, false, "", err
	}
	return target, !exists, body, nil
}

// AppendEngines activates a stores: block in an existing scaffold for
// each requested engine (`treeman init --engine`, #71): the
// no-framework template leaves the block as a comment, which left
// users at a dead end. Each engine gets a minimal store keyed by its
// family — a name plus workers for name-scoped engines, a name alone
// for prefix-scoped ones — mirroring what the framework-driven
// template path emits. Engines whose FAMILY is already present are
// skipped (idempotent), aliases canonicalise to one family, unknown
// names are rejected with the known list, and a family whose id is
// already taken by another engine's store is an error.
func AppendEngines(path string, engines []string) error {
	body, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(body, &doc); err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return fmt.Errorf("%s: not a YAML mapping", path)
	}
	root := doc.Content[0]

	name := filepath.Base(mustAbs(filepath.Dir(path)))
	stores := mappingValue(root, "stores")
	if stores == nil || stores.Kind != yaml.MappingNode {
		stores = mapNode()
		mapSet(root, "stores", stores)
	}
	existing := map[enginepkg.Family]bool{}
	for i := 1; i < len(stores.Content); i += 2 {
		if v := mappingValue(stores.Content[i], "engine"); v != nil {
			if fam, ok := enginepkg.Canonical(v.Value); ok {
				existing[fam] = true
			}
		}
	}

	added := false
	for _, eng := range engines {
		fam, ok := enginepkg.Canonical(eng)
		if !ok {
			return fmt.Errorf("unknown engine %q (known: %s)", eng, enginepkg.KnownList())
		}
		if existing[fam] {
			continue
		}
		id := storeID(fam)
		if mappingValue(stores, id) != nil {
			return fmt.Errorf("%s: stores.%s already exists with another engine; add the %s store by hand", path, id, eng)
		}
		existing[fam] = true
		mapSet(stores, id, engineEntry(name, eng, fam))
		added = true
	}
	if !added {
		return nil
	}

	out, err := yaml_patch.Marshal(&doc)
	if err != nil {
		return err
	}
	return os.WriteFile(path, out, 0o644)
}

// storeID is the id a scaffolded store of family fam gets. Families
// are deduplicated, so the ids are unique.
func storeID(fam enginepkg.Family) string {
	return string(fam)
}

// engineEntry builds one stores: entry for `engine`. The shape
// follows the template path in RenderTemplate: name-scoped engines
// (mysql/postgres/mongo) get a name + workers; prefix-scoped engines
// (redis/es/s3) get a name alone, a bucket name for S3. The
// spare-capable families also scaffold prewarm, where the knob is
// valid.
func engineEntry(name, engine string, fam enginepkg.Family) *yaml.Node {
	db := mapNode("engine", scalar(engine))
	if fam == enginepkg.FamilyS3 {
		mapSet(db, "name", scalar(bucketName(name)))
		return db
	}
	if fam.Scope() == enginepkg.ScopePrefix {
		mapSet(db, "name", scalar(name+"_{slug}:"))
		return db
	}
	mapSet(db, "name", scalar(testingName(name)))
	mapSet(db, "workers", scalar("auto"))
	scaffoldPrewarm(db, fam)
	return db
}

// bucketName is the name template of a scaffolded S3 store: the repo
// name in the characters a bucket allows, then `-{slug_dash}`. A short
// repo name is padded so the literal prefix reaches
// config.MinS3LiteralPrefix, and a long one is cut so the longest slug
// still fits a bucket name.
func bucketName(repo string) string {
	literal := bucketSafe(repo)
	if len(literal)+1 < config.MinS3LiteralPrefix {
		literal = strings.TrimPrefix(literal+"-bucket", "-")
	}
	maxLiteral := config.MaxS3BucketNameLen - slug.MaxLen - 1
	literal = strings.TrimRight(literal[:min(len(literal), maxLiteral)], "-")
	return literal + "-{slug_dash}"
}

// bucketSafe lowercases s and turns every run of characters a bucket
// name does not allow into one hyphen, trimmed from both ends.
func bucketSafe(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	dash := false
	for _, r := range strings.ToLower(s) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
			dash = false
			continue
		}
		if !dash {
			b.WriteByte('-')
			dash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

// testingName is the name template of the scaffolded test store.
func testingName(name string) string {
	return name + "_testing_{slug}"
}

func scaffoldPrewarm(db *yaml.Node, fam enginepkg.Family) {
	if !config.PrewarmCapableEngines[string(fam)] {
		return
	}
	mapSet(db, "prewarm", scalar("2"))
	mapKeyNode(db, "prewarm").LineComment = "spare clones pre-restored from the template; cache-hit creates claim one by renaming it into place"
}

// storesNode assembles the stores: block: one store per hinted
// framework (family-deduped), then DATABASE_URL inference for
// hint-only detections, then the loud last-resort mysql guess.
func storesNode(cwd, name string, detected []framework.Spec) *yaml.Node {
	stores := mapNode()
	seen := map[enginepkg.Family]bool{}
	for _, spec := range detected {
		if spec.EngineHint == "" {
			continue
		}
		fam, ok := enginepkg.Canonical(spec.EngineHint)
		if !ok || seen[fam] {
			continue
		}
		seen[fam] = true
		mapSet(stores, storeID(fam), frameworkDbEntry(name, spec))
	}
	if len(stores.Content) > 0 {
		return stores
	}
	if eng := inferEngineFromEnv(cwd); eng != "" {
		fam, _ := enginepkg.Canonical(eng)
		entry := engineEntry(name, eng, fam)
		mapKeyNode(entry, "engine").HeadComment = "engine inferred from DATABASE_URL — add a migrate.run block when the framework's CLI is known"
		mapSet(stores, storeID(fam), entry)
		return stores
	}
	// Last-resort fallback: no hint, no env evidence. Keep the
	// historical mysql default but say so loudly.
	guess := detected[0]
	guess.EngineHint = string(enginepkg.FamilyMySQL)
	entry := frameworkDbEntry(name, guess)
	mapKeyNode(entry, "engine").HeadComment = "guessed engine: mysql — no framework hint or DATABASE_URL evidence; change this if your primary DB differs"
	mapSet(stores, storeID(enginepkg.FamilyMySQL), entry)
	return stores
}

// frameworkDbEntry builds the full framework-driven store:
// the engine entry plus the framework's migrate command (and rollback
// / inputs when the preset ships them).
func frameworkDbEntry(name string, spec framework.Spec) *yaml.Node {
	db := mapNode(
		"engine", scalar(spec.EngineHint),
		"name", scalar(testingName(name)),
		"migrate", migrateBlock(spec),
	)
	// Optional rollback block: only for frameworks with a clean
	// step-based "undo last N migrations" CLI. Lets treeman re-apply
	// an edited already-applied migration via rollback + re-migrate
	// instead of a full cold rebuild. See StoreConfig.Rollback.
	if spec.RollbackRun != "" {
		mapSet(db, "rollback", rollbackBlock(spec))
	}
	mapSet(db, "inputs", inputNodes(spec))
	mapSet(db, "workers", scalar("auto"))
	if fam, ok := enginepkg.Canonical(spec.EngineHint); ok {
		scaffoldPrewarm(db, fam)
	}
	return db
}

// inferEngineFromEnv picks mysql or postgres from DATABASE_URL — the
// process env first, then a repo-root .env — so a hintless framework
// (e.g. rails) on a known engine still scaffolds the right one. ""
// when neither source yields a usable scheme.
func inferEngineFromEnv(cwd string) string {
	lookup := func(key string) string {
		if v, ok := os.LookupEnv(key); ok {
			return v
		}
		body, err := os.ReadFile(filepath.Join(cwd, ".env"))
		if err != nil {
			return ""
		}
		for line := range strings.SplitSeq(string(body), "\n") {
			line = strings.TrimSpace(line)
			line = strings.TrimPrefix(line, "export ")
			if k, v, found := strings.Cut(line, "="); found && strings.TrimSpace(k) == key {
				return strings.Trim(strings.TrimSpace(v), "\"'")
			}
		}
		return ""
	}
	scheme, _, _ := strings.Cut(lookup("DATABASE_URL"), "://")
	switch strings.ToLower(scheme) {
	case "postgres", "postgresql", "pg":
		return "postgres"
	case "mysql", "mariadb":
		return "mysql"
	default:
		return ""
	}
}

// mappingValue returns the value node for `key` in a mapping node, or
// nil when absent / not a mapping.
func mappingValue(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func mustAbs(p string) string {
	a, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	return a
}

// WriteGlobalYAML scaffolds the user-global `config.yaml` at
// config.GlobalConfigPath(). Returns the target path, whether a new
// file was created, and the body. Refuses to clobber an existing file
// unless force is set. The parent dir is created if missing.
func WriteGlobalYAML(force bool) (path string, created bool, body string, err error) {
	target, ok := config.GlobalConfigPath()
	if !ok {
		return "", false, "", errors.New("cannot resolve global config path (no home dir)")
	}
	_, statErr := os.Stat(target)
	exists := statErr == nil
	if exists && !force {
		return target, false, "", cli_err.Classify(
			cli_err.KindConflict,
			fmt.Errorf("%s already exists (pass --force to overwrite)", target),
		)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return target, false, "", err
	}
	body = RenderGlobalTemplate()
	if err := os.WriteFile(target, []byte(body), 0o644); err != nil {
		return target, false, "", err
	}
	return target, !exists, body, nil
}

// RenderGlobalTemplate returns a commented `~/.config/treeman/config.yaml`
// scaffold covering only the keys that make sense machine-wide (daemon,
// snapshots, logs, auto_fetch, notifications). Repo-only blocks
// (stores, files, setup, hooks, …) are intentionally omitted — those
// belong in a per-repo `.treeman.yaml`. Pure function; no disk writes.
//
// The modeline points at the global schema file installed alongside it
// (config.GlobalConfigPath's sibling) so editors validate the file
// against the global-scoped schema, flagging repo-only keys.
func RenderGlobalTemplate() string {
	root := mapNode()
	root.HeadComment = "yaml-language-server: $schema=" + schema.GlobalURL +
		"\n\ntreeman user-global config — machine-wide defaults shared by every repo.\n" +
		"Repo-specific blocks (stores, files, setup, hooks, main_worktree, env_sources)\n" +
		"belong in each project's .treeman.yaml, not here."

	// daemon: process-level settings (global-only). Plain scalars render
	// unquoted, so `info`/`30`/`true` parse as the right YAML types.
	daemon := mapNode(
		"log_level", scalar("info"),
		"lifecycle_slots", scalar(strconv.Itoa(config.DefaultLifecycleSlots)),
	)
	mapKeyNode(daemon, "log_level").LineComment = "debug | info | warn | error"
	mapKeyNode(daemon, "lifecycle_slots").LineComment = "finalizes + teardowns run at once; the rest queue"
	mapSet(root, "daemon", daemon)

	// snapshots: machine-wide template cache + retention (global-only).
	snapshots := mapNode(
		"cap_per_repo", scalar(strconv.FormatUint(uint64(config.DefaultSnapshotCapPerRepo), 10)),
		"keep_per_source", scalar("500"),
		"max_age_days", scalar("30"),
		"max_total_gb", scalar("20"),
	)
	mapKeyNode(snapshots, "cap_per_repo").HeadComment = "post-migration template cache eviction policy"
	mapKeyNode(snapshots, "cap_per_repo").LineComment = "LRU cap per repo"
	mapKeyNode(snapshots, "keep_per_source").LineComment = "max templates kept per migration-content source"
	mapSet(root, "snapshots", snapshots)

	// logs: daemon prune of the shared event log (global-only).
	logs := mapNode("keep_days", scalar(strconv.Itoa(config.DefaultLogKeepDays)))
	mapKeyNode(logs, "keep_days").LineComment = "0 keeps forever"
	mapSet(root, "logs", logs)

	// auto_fetch: daemon periodic git fetch cadence (default; repos may
	// opt out with `auto_fetch: {enabled: false}`).
	af := mapNode(
		"enabled", scalar("true"),
		"interval_minutes", scalar("15"),
	)
	mapSet(root, "auto_fetch", af)

	// notifications: desktop banners on lifecycle changes (global-only,
	// off by default).
	notif := mapNode("enabled", scalar("false"))
	mapKeyNode(notif, "enabled").HeadComment = "desktop notifications on worktree lifecycle changes"
	mapSet(root, "notifications", notif)

	doc := &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{root}}
	out, err := yaml_patch.Marshal(doc)
	if err != nil {
		return "daemon:\n  log_level: info\n"
	}
	return string(out)
}

// RenderTemplate returns a fully-declarative `.treeman.yaml` body for
// `cwd` given the frameworks detected there. Pure function — no disk
// writes — so it can be exercised in unit tests against fixture trees.
//
// Builds a yaml.Node AST and marshals it through yaml_patch.Marshal
// so the rendering rules (two-space indent, comment placement) match
// what config_set produces when patching the file later. Explanatory
// comments ride on HeadComment / LineComment fields so the output
// stays self-documenting without ad-hoc string concatenation.
func RenderTemplate(cwd string, detected []framework.Spec) string {
	name := filepath.Base(cwd)
	has := func(p string) bool {
		_, err := os.Stat(filepath.Join(cwd, p))
		return err == nil
	}

	jsPkgMgr := detectJSPkgMgr(cwd)
	hasGoMod := has("go.mod")
	hasComposer := has("composer.json")
	frontendDir := ""
	for _, candidate := range []string{"frontend", "resources/js", "client", "ui"} {
		if has(filepath.Join(candidate, "package.json")) {
			frontendDir = candidate
			break
		}
	}

	root := mapNode()
	// HeadComment on the root mapping becomes the file's first line —
	// the yaml-language-server modeline that wires editor hinting.
	root.HeadComment = "yaml-language-server: $schema=" + schema.URL

	// worktrees:
	mapSet(root, "worktrees", mapNode(
		"root", scalar(".worktrees"),
	))

	// env_sources: read-list for the credential resolver (files
	// live in the top-level `files:` block).
	envSources := defaultEnvSourcesFor(detected, has)
	if len(envSources) > 0 {
		sources := seqNode()
		for _, s := range envSources {
			sources.Content = append(sources.Content, scalar(s))
		}
		sources.LineComment = "files read in order, last wins"
		mapSet(root, "env_sources", sources)
	}

	// files: — what treeman does to paths in each new worktree. `.env`
	// is copied from the main worktree; for Laravel projects
	// `.env.testing` is patched with DB_TEST_DATABASE through the
	// clean/smudge filter. Driver is auto-detected from the `.env`
	// extension.
	files := mapNode(".env", scalar("copy"))
	if hasFrameworkNamed(detected, "laravel") {
		files.Content = append(files.Content,
			scalar(".env.testing"),
			mapNode("set", mapNode("DB_TEST_DATABASE", scalar(testingName(name)))),
		)
	}
	mapSet(root, "files", files)

	// stores: — one store per detected framework with a non-empty
	// EngineHint, deduped by engine family (#70: the old code took
	// detected[0] and guessed mysql, so a Rails+Postgres repo got a
	// mysql block). With no hinted framework, the engine is inferred
	// from DATABASE_URL in the process env or a repo-root .env before
	// falling back to mysql with a loud comment.
	if len(detected) > 0 {
		mapSet(root, "stores", storesNode(cwd, name, detected))
	}

	setup := mapNode()
	if hasComposer {
		mapSet(setup, "composer", setupStep("composer install --no-interaction --prefer-dist", ""))
	}
	if jsPkgMgr != "" {
		mapSet(setup, "node", setupStep(jsInstallCmd(jsPkgMgr), ""))
	}
	if frontendDir != "" && jsPkgMgr != "" {
		mapSet(setup, "node_frontend", setupStep(jsInstallCmd(jsPkgMgr), frontendDir))
	}
	if hasGoMod {
		mapSet(setup, "go", setupStep("go mod download", ""))
	}
	if len(setup.Content) == 0 {
		setup.Style = yaml.FlowStyle
		setup.HeadComment = "add install steps here — steps run in parallel;\nuse run: [step1, step2] for commands that run in sequence inside one step."
	}
	mapSet(root, hooks.Setup.String(), setup)
	if len(detected) == 0 {
		mapKeyNode(root, hooks.Setup.String()).HeadComment = "stores: {} — add a store above when DB scaffolding is needed."
	}
	ready := seqNode()
	ready.Style = yaml.FlowStyle
	hooksNode := mapNode(hooks.Ready.String(), ready)
	mapKeyNode(hooksNode, hooks.Ready.String()).LineComment = "commands that need the prepared databases run here"
	mapSet(root, "hooks", hooksNode)
	if dev := devServerFor(detected); dev != "" {
		mapKeyNode(root, "hooks").FootComment = "services:\n  web:\n    run: " + dev + "\n    port: web"
	}

	doc := &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{root}}
	body, err := yaml_patch.Marshal(doc)
	if err != nil {
		// Falls back to a minimal stub so callers always get something
		// loadable. Should never trigger — the builders above only
		// emit well-formed nodes.
		return "worktrees:\n  root: .worktrees\n"
	}
	return string(body)
}

// migrateBlock renders the `stores.<id>.migrate:` mapping for a
// scaffolded framework — the shell command and the env-var overrides
// that point the framework's migrate CLI at the per-run template DB.
// Env keys are sorted so the emitted YAML is deterministic.
func migrateBlock(spec framework.Spec) *yaml.Node {
	return stepBlock(spec.MigrateRun, spec.MigrateEnv)
}

// rollbackBlock renders the optional `stores.<id>.rollback:` mapping —
// the framework's step-based rollback CLI plus the same DB-targeting
// env as migrate. Only emitted for frameworks that declare RollbackRun.
func rollbackBlock(spec framework.Spec) *yaml.Node {
	return stepBlock(spec.RollbackRun, spec.RollbackEnv)
}

// stepBlock renders a `{run, env}` step mapping. Env keys are sorted so
// the emitted YAML is deterministic.
func stepBlock(run string, envMap map[string]string) *yaml.Node {
	out := mapNode("run", scalar(run))
	if len(envMap) > 0 {
		envKeys := make([]string, 0, len(envMap))
		for k := range envMap {
			envKeys = append(envKeys, k)
		}
		sort.Strings(envKeys)
		env := mapNode()
		for _, k := range envKeys {
			mapSet(env, k, scalar(envMap[k]))
		}
		mapSet(out, "env", env)
	}
	return out
}

// inputNodes builds the `stores.<id>.inputs:` sequence from a
// detected framework. Each (migration_dir, file_glob) pair becomes
// one entry; each lockfile becomes another, marked `kind: lockfile` so
// a lockfile change never counts as a rollback step. All entries are
// content-hashed — there is no per-entry hash mode anymore.
func inputNodes(spec framework.Spec) *yaml.Node {
	type entry struct {
		glob, label string
		kind        config.InputKind
	}
	var entries []entry
	seen := map[string]struct{}{}
	add := func(glob, label string, kind config.InputKind) {
		if _, dup := seen[glob]; dup {
			return
		}
		seen[glob] = struct{}{}
		entries = append(entries, entry{glob: glob, label: label, kind: kind})
	}
	for _, dir := range spec.MigrationDirs {
		for _, pat := range spec.FileGlobs {
			add(dir+"/**/"+pat, "migrations", config.InputKindMigrations)
		}
	}
	for _, lf := range spec.Lockfiles {
		add(lf, "lockfile", config.InputKindLockfile)
	}
	seq := seqNode()
	for _, e := range entries {
		m := mapNode("glob", scalar(e.glob))
		if e.label != "" {
			mapSet(m, "label", scalar(e.label))
		}
		if e.kind != config.InputKindMigrations {
			mapSet(m, "kind", scalar(string(e.kind)))
		}
		seq.Content = append(seq.Content, m)
	}
	return seq
}

// ─── yaml.Node builders ──────────────────────────────────────────

func scalar(v string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Value: v}
}

// mapNode constructs a mapping. Arguments alternate key (string) +
// value (*yaml.Node).
func mapNode(kv ...any) *yaml.Node {
	n := &yaml.Node{Kind: yaml.MappingNode}
	for i := 0; i+1 < len(kv); i += 2 {
		key, _ := kv[i].(string)
		val, _ := kv[i+1].(*yaml.Node)
		n.Content = append(n.Content, scalar(key), val)
	}
	return n
}

func mapSet(m *yaml.Node, key string, value *yaml.Node) {
	m.Content = append(m.Content, scalar(key), value)
}

func seqNode(items ...*yaml.Node) *yaml.Node {
	n := &yaml.Node{Kind: yaml.SequenceNode}
	n.Content = append(n.Content, items...)
	return n
}

// setupStep wraps a shell command and optional cwd in the `{run, cwd}`
// shape the setup runner expects.
func setupStep(cmd, cwd string) *yaml.Node {
	n := mapNode("run", scalar(cmd))
	if cwd != "" {
		mapSet(n, "cwd", scalar(cwd))
	}
	return n
}

// mapKeyNode returns the key scalar node matching `name` inside a
// MappingNode, or nil. Used to attach LineComment / HeadComment to
// the key (the scalar that prints "name:") rather than its value.
func mapKeyNode(m *yaml.Node, name string) *yaml.Node {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == name {
			return m.Content[i]
		}
	}
	return nil
}

func defaultEnvSourcesFor(detected []framework.Spec, has func(string) bool) []string {
	candidates := []string{".env", ".env.local"}
	if hasFrameworkNamed(detected, "laravel") {
		candidates = append(candidates, ".env.testing", ".env.testing.local")
	} else if hasFrameworkNamed(detected, "rails", "django") {
		candidates = append(candidates, ".env.test", ".env.test.local")
	}
	var out []string
	for _, c := range candidates {
		if has(c) {
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		out = candidates[:1]
	}
	return out
}

func hasFrameworkNamed(specs []framework.Spec, names ...string) bool {
	for _, s := range specs {
		if slices.Contains(names, s.Name) {
			return true
		}
	}
	return false
}

func devServerFor(specs []framework.Spec) string {
	for _, s := range specs {
		if s.DevServer != "" {
			return s.DevServer
		}
	}
	return ""
}

// detectJSPkgMgr returns "yarn", "pnpm", "npm", "bun", or "deno"
// based on lockfile presence — or "" when there's no package.json.
// Precedence matches the lockfile that pins the toolchain version.
func detectJSPkgMgr(cwd string) string {
	has := func(p string) bool {
		_, err := os.Stat(filepath.Join(cwd, p))
		return err == nil
	}
	switch {
	case has("deno.lock") || has("deno.json"):
		return "deno"
	case has("bun.lockb"):
		return "bun"
	case has("pnpm-lock.yaml"):
		return "pnpm"
	case has("yarn.lock"):
		return "yarn"
	case has("package-lock.json"):
		return "npm"
	case has("package.json"):
		return "npm"
	}
	return ""
}

func jsInstallCmd(mgr string) string {
	switch mgr {
	case "yarn":
		return "yarn install --frozen-lockfile"
	case "pnpm":
		return "pnpm install --frozen-lockfile"
	case "bun":
		return "bun install --frozen-lockfile"
	case "deno":
		return "deno install --lock=deno.lock"
	case "npm":
		return "npm ci"
	}
	return "npm ci"
}
