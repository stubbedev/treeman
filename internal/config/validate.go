package config

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/stubbedev/treeman/internal/engine"
	"github.com/stubbedev/treeman/internal/template"
)

// Validate runs cross-field consistency checks that can't be
// expressed in YAML tags or per-type UnmarshalYAML hooks. Caller is
// expected to invoke this after LoadLayered / LoadLayeredForWorktree
// so a broken config surfaces at load time rather than at the first
// driver-connect / DB-name-render that trips over it.
//
// All findings are gathered into a single error via errors.Join so
// users see every problem in one pass instead of fixing them one at
// a time.
func (c *Config) Validate() error {
	var errs []error

	if c.Connections.Mysql != nil {
		errs = appendIfErr(errs, c.Connections.Mysql.validate("connections.mysql"))
	}
	if c.Connections.Postgres != nil {
		errs = appendIfErr(errs, c.Connections.Postgres.validate("connections.postgres"))
	}
	if c.Connections.Mongodb != nil {
		errs = appendIfErr(errs, c.Connections.Mongodb.validate("connections.mongodb"))
	}
	if c.Connections.Redis != nil {
		errs = appendIfErr(errs, c.Connections.Redis.validate("connections.redis"))
	}
	if c.Connections.Elasticsearch != nil {
		errs = appendIfErr(errs, c.Connections.Elasticsearch.validate("connections.elasticsearch"))
	}
	if c.Connections.S3 != nil {
		errs = appendIfErr(errs, c.Connections.S3.validate("connections.s3"))
	}
	for name, m := range c.Connections.MysqlNamed {
		errs = appendIfErr(errs, m.validate("connections.mysql."+name))
	}
	for name, r := range c.Connections.RedisNamed {
		errs = appendIfErr(errs, r.validate("connections.redis."+name))
	}

	refs := c.refs()
	ports := refs.Ports
	for _, id := range c.StoreIDs() {
		d := c.Stores[id]
		path := "stores." + id
		if !IDPattern.MatchString(id) {
			errs = append(errs, fmt.Errorf("%s: store id %q must match %s", path, id, IDPattern))
		}
		errs = appendIfErr(errs, d.validate(path, refs))
		errs = appendIfErr(errs, c.validateConnectionSelector(path, &d))
		errs = append(errs, c.validatePrivateServer(path, d, ports)...)
		errs = appendIfErr(errs, c.validateMain(path, d))
	}

	seenMain := make(map[uint16]string, len(c.Ports))
	for _, name := range c.PortSlotNames() {
		spec := c.Ports[name]
		errs = appendIfErr(errs, validatePortSlot(name, spec))
		if spec.Main == 0 {
			continue
		}
		if other, dup := seenMain[spec.Main]; dup {
			errs = append(errs, fmt.Errorf("ports.%s: main %d is already the main port of ports.%s", name, spec.Main, other))
			continue
		}
		seenMain[spec.Main] = name
	}

	for _, name := range slices.Sorted(maps.Keys(c.Setup)) {
		if !IDPattern.MatchString(name) {
			errs = append(errs, fmt.Errorf("setup.%s: step name %q must match %s", name, name, IDPattern))
		}
		errs = append(errs, validateSetupStep("setup."+name, c.Setup[name])...)
	}

	for _, path := range slices.Sorted(maps.Keys(c.Files)) {
		errs = appendIfErr(errs, validateFileRule(path, c.Files[path], template.Scope{Refs: &refs}))
	}

	errs = append(errs, c.validateServices(refs)...)
	errs = appendIfErr(errs, validateNotifications(c.Notifications))

	return errors.Join(errs...)
}

// validateNotifications rejects unknown `events:` buckets and an
// unrecognised `backend:`, so a typo (`stabel`, `notifysend`) surfaces
// at config-load instead of silently never firing.
func validateNotifications(n NotificationsConfig) error {
	var errs []error
	allowedBuckets := []string{"stable", "up", "down", "failed"}
	for i, b := range n.Events {
		if !slices.Contains(allowedBuckets, b) {
			errs = appendIfErr(errs, fmt.Errorf(
				"notifications.events[%d]: unknown bucket %q (allowed: %s)",
				i, b, strings.Join(allowedBuckets, ", ")))
		}
	}
	switch n.Backend {
	case "", "auto", "notify-send", "osascript", "none":
	default:
		errs = appendIfErr(errs, fmt.Errorf(
			"notifications.backend: unknown backend %q (allowed: auto, notify-send, osascript, none)", n.Backend))
	}
	return errors.Join(errs...)
}

// PortSlotNames returns the declared port slot names in stable
// (sorted) order. Used by config-load validation to decide which
// `{port.<slot>}` tokens may be referenced, and by the allocator to
// drive its per-slot allocation loop.
func (c *Config) PortSlotNames() []string {
	if len(c.Ports) == 0 {
		return nil
	}
	names := make([]string, 0, len(c.Ports))
	for name := range c.Ports {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// MainPorts returns the fixed ports the main worktree uses, keyed by
// slot name. Slots without a main port are omitted.
func (c *Config) MainPorts() map[string]uint16 {
	ports := make(map[string]uint16, len(c.Ports))
	for name, spec := range c.Ports {
		if spec.Main != 0 {
			ports[name] = spec.Main
		}
	}
	return ports
}

// IDPattern is what a store id and a port slot name match, so each
// reads the same in a `{store.<id>.*}` / `{port.<slot>}` token and in
// the TREEMAN_STORE_<ID>_* / TREEMAN_PORT_<SLOT> variables of commands.
var IDPattern = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// ServiceIDPattern is what a service id matches.
var ServiceIDPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

// validatePrivateServer checks what `server: private` needs beyond the
// store itself: a container-backed MySQL connection and a declared
// port slot. A port slot or an idle period without a private server
// is rejected.
func (c *Config) validatePrivateServer(path string, d StoreConfig, ports []string) []error {
	var errs []error
	if d.Server != ServerPrivate {
		if d.Port != "" {
			errs = append(errs, fmt.Errorf("%s: port %q needs server: %s", path, d.Port, ServerPrivate))
		}
		if d.Idle != 0 {
			errs = append(errs, fmt.Errorf("%s: idle needs server: %s", path, ServerPrivate))
		}
		return errs
	}
	if d.Port == "" {
		errs = append(errs, fmt.Errorf("%s: server: %s needs port: <slot> naming the private server's ports: slot", path, ServerPrivate))
	} else {
		errs = appendIfErr(errs, validatePortSlotRef(path, d.Port, ports))
	}
	conn, err := c.Connections.ResolveMysql(d.Connection)
	if err == nil && conn != nil && conn.Container == "" && conn.ComposeService == "" {
		errs = append(errs, fmt.Errorf(
			"%s: server: %s runs the shared server's image, so its mysql connection needs container or compose_service",
			path, ServerPrivate))
	}
	return errs
}

// validateServices checks every `services:` entry: ids, required run, a
// port or with, known and uniquely used port slots, with targets (known,
// acyclic, rooted at a service with a port), relative cwd inside the
// worktree, and env templates.
func (c *Config) validateServices(refs template.Refs) []error {
	if len(c.Services) == 0 {
		return nil
	}
	ids := slices.Sorted(maps.Keys(c.Services))
	ports := c.PortSlotNames()
	seenPort := make(map[string]string, len(c.Services))
	var errs []error
	for _, id := range ids {
		svc := c.Services[id]
		path := "services." + id
		if !ServiceIDPattern.MatchString(id) {
			errs = append(errs, fmt.Errorf("%s: service id %q must match %s", path, id, ServiceIDPattern))
		}
		if strings.TrimSpace(svc.Run) == "" {
			errs = append(errs, fmt.Errorf("%s: run is required (one long-running command line, executed with /bin/sh -c)", path))
		}
		if svc.Port == "" && svc.With == "" {
			errs = append(errs, fmt.Errorf("%s: needs port: <slot>, with: <service>, or both", path))
		}
		if svc.Port != "" {
			errs = appendIfErr(errs, validatePortSlotRef(path, svc.Port, ports))
			if other, dup := seenPort[svc.Port]; dup {
				errs = append(errs, fmt.Errorf("%s: port %q is already used by services.%s", path, svc.Port, other))
			} else {
				seenPort[svc.Port] = id
			}
		}
		if svc.With != "" {
			errs = appendIfErr(errs, validateServiceWith(path, id, svc.With, c.Services))
		}
		errs = append(errs, c.validateServiceWake(path+".wake", svc)...)
		if err := svc.ValidateBusy(); err != nil {
			errs = append(errs, fmt.Errorf("%s.busy: %w", path, err))
		}
		errs = appendIfErr(errs, validateServiceCwd(path, svc.Cwd))
		for _, k := range slices.Sorted(maps.Keys(svc.Env)) {
			errs = appendIfErr(errs, validateTemplate(fmt.Sprintf("%s.env[%s]", path, k), svc.Env[k], template.Scope{Refs: &refs}))
		}
	}
	return errs
}

func validatePortSlotRef(path, slot string, ports []string) error {
	if !slices.Contains(ports, slot) {
		return fmt.Errorf("%s: port %q is not a declared ports: slot (declared: %s)", path, slot, strings.Join(ports, ", "))
	}
	return nil
}

func validateServiceWith(path, id, with string, services map[string]ServiceConfig) error {
	seen := map[string]bool{id: true}
	hasPort := false
	cur := with
	for {
		if seen[cur] {
			return fmt.Errorf("%s: with forms a cycle through %q", path, cur)
		}
		seen[cur] = true
		target, ok := services[cur]
		if !ok {
			return fmt.Errorf("%s: with names unknown service %q", path, cur)
		}
		if target.Port != "" {
			hasPort = true
		}
		if target.With == "" {
			break
		}
		cur = target.With
	}
	if !hasPort {
		return fmt.Errorf("%s: with %q must name a service that has a port (directly or through its with chain's root)", path, with)
	}
	return nil
}

func validateServiceCwd(path, cwd string) error {
	if cwd == "" {
		return nil
	}
	if filepath.IsAbs(cwd) || strings.HasPrefix(cwd, "/") || strings.HasPrefix(cwd, "\\") {
		return fmt.Errorf("%s.cwd: %q must be a relative path inside the worktree", path, cwd)
	}
	clean := filepath.Clean(cwd)
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return fmt.Errorf("%s.cwd: %q must stay inside the worktree", path, cwd)
	}
	return nil
}

// validateMain checks the store's main-worktree name. A per-branch
// store in an enabled main worktree needs a slug-free one: the main
// checkout's `.env` is not patched, so treeman must swap the bare name
// the app already connects to.
func (c *Config) validateMain(path string, d StoreConfig) error {
	if d.Main != "" {
		if err := validateTemplate(path+".main", d.Main, template.Scope{}); err != nil {
			return err
		}
		if err := d.validateNameForFamily(path+".main", d.Main); err != nil {
			return err
		}
	}
	if !c.MainWorktree.Enabled || d.Per != PerBranch {
		return nil
	}
	if d.Main == "" {
		return fmt.Errorf(
			"%s: per: branch with main_worktree.enabled needs main: the main worktree's .env is not patched, so treeman must swap the bare name the app already connects to",
			path,
		)
	}
	if strings.Contains(d.Main, "{slug") {
		return fmt.Errorf(
			"%s: per: branch with main_worktree.enabled needs a slug-free main (got %q): the main worktree's .env is not patched, so treeman must swap the bare name the app already connects to",
			path,
			d.Main,
		)
	}
	return nil
}

// refs is what `{port.<slot>}` and `{store.<id>.*}` may reference:
// every port slot and every store, each store mapped to whether
// `{store.<id>.host}` / `.port` resolve for it.
func (c *Config) refs() template.Refs {
	stores := make(map[string]bool, len(c.Stores))
	for id, d := range c.Stores {
		fam, _ := engine.Canonical(d.Engine)
		stores[id] = fam.HasHostPort()
	}
	return template.Refs{Ports: c.PortSlotNames(), Stores: stores}
}

// Server is the address the connection's host and port configure,
// with the documented defaults of 127.0.0.1 and 3306.
func (c *MysqlConn) Server() template.Server {
	return serverOrDefault(c.Host, c.Port, 3306)
}

// Server is the address the connection's host and port configure,
// with the documented defaults of 127.0.0.1 and 5432.
func (c *PostgresConn) Server() template.Server {
	return serverOrDefault(c.Host, c.Port, 5432)
}

func serverOrDefault(host string, port, defaultPort uint16) template.Server {
	srv := template.Server{Host: host, Port: port}
	if srv.Host == "" {
		srv.Host = "127.0.0.1"
	}
	if srv.Port == 0 {
		srv.Port = defaultPort
	}
	return srv
}

// validateSetupStep checks the worktree-relative paths of one setup
// step: inputs are globs, outputs are literal paths, and neither may
// escape the worktree.
func validateSetupStep(path string, step SetupStep) []error {
	var errs []error
	for i, in := range step.Inputs {
		if err := validateWorktreeRelativePath(fmt.Sprintf("%s.inputs[%d]", path, i), in); err != nil {
			errs = append(errs, err)
		}
	}
	for i, out := range step.Outputs {
		at := fmt.Sprintf("%s.outputs[%d]", path, i)
		if err := validateWorktreeRelativePath(at, out); err != nil {
			errs = append(errs, err)
		} else if HasGlobMeta(out) {
			errs = append(errs, fmt.Errorf("%s: %q must be a literal path (outputs do not expand globs)", at, out))
		}
	}
	return errs
}

func validateWorktreeRelativePath(path, value string) error {
	if value == "" {
		return fmt.Errorf("%s: path must not be empty", path)
	}
	if filepath.IsAbs(value) || strings.HasPrefix(value, "/") || strings.HasPrefix(value, "\\") {
		return fmt.Errorf("%s: %q must be a relative path inside the worktree", path, value)
	}
	slash := strings.ReplaceAll(value, "\\", "/")
	for seg := range strings.SplitSeq(slash, "/") {
		if seg == ".." {
			return fmt.Errorf("%s: %q must not escape the worktree (no %q segments)", path, value, "..")
		}
	}
	return nil
}

func validatePortSlot(name string, spec PortSpec) error {
	if !IDPattern.MatchString(name) {
		return fmt.Errorf("ports.%s: slot name %q must match %s", name, name, IDPattern)
	}
	if spec.Range.Min == 0 || spec.Range.Max == 0 {
		return fmt.Errorf("ports[%s]: range [min, max] must be non-zero", name)
	}
	if spec.Range.Min > spec.Range.Max {
		return fmt.Errorf("ports[%s]: range invalid (min %d > max %d)", name, spec.Range.Min, spec.Range.Max)
	}
	if spec.Main != 0 && spec.Main >= spec.Range.Min && spec.Main <= spec.Range.Max {
		return fmt.Errorf("ports.%s: main %d is inside range [%d, %d]", name, spec.Main, spec.Range.Min, spec.Range.Max)
	}
	return nil
}

// validateTemplate wraps template.Validate with a path-prefixed error
// so users see exactly which YAML field carries the typo.
func validateTemplate(path, tmpl string, sc template.Scope) error {
	if err := template.Validate(tmpl, sc); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

func validateFileRule(file string, rule FileRule, sc template.Scope) error {
	if len(rule.Set) == 0 {
		return nil
	}
	at := "files." + file
	if HasGlobMeta(file) {
		return fmt.Errorf("%s: a glob path cannot use set (set needs a literal path)", at)
	}
	var errs []error
	for _, k := range slices.Sorted(maps.Keys(rule.Set)) {
		errs = appendIfErr(errs, validateTemplate(fmt.Sprintf("%s.set[%s]", at, k), rule.Set[k], sc))
	}
	return errors.Join(errs...)
}

func appendIfErr(errs []error, err error) []error {
	if err == nil {
		return errs
	}
	return append(errs, err)
}

// validate guards the MySQL connection knobs the driver interpolates
// into DDL. charset/collation land verbatim in CREATE DATABASE
// statements, so values beyond plain identifier characters are
// rejected at load time instead of reaching the SQL layer.
func (c *MysqlConn) validate(path string) error {
	err := c.ContainerRef.validate(path)
	var errs []error
	errs = appendIfErr(errs, err)
	for _, f := range []struct{ name, val string }{
		{"charset", c.Charset},
		{"collation", c.Collation},
	} {
		if f.val == "" {
			continue
		}
		if !safeMySQLIdent(f.val) {
			errs = append(errs, fmt.Errorf(
				"%s.%s: %q is not a valid MySQL identifier (letters, digits, underscore)",
				path, f.name, f.val))
		}
	}
	return errors.Join(errs...)
}

// safeMySQLIdent accepts the shape every real charset/collation name
// has (utf8mb4, utf8mb4_0900_ai_ci, binary, latin1_swedish_ci).
func safeMySQLIdent(s string) bool {
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
		default:
			return false
		}
	}
	return s != ""
}

func (w *WorkersSpec) validate(path string) []error {
	var errs []error
	errs = appendIfErr(errs, validateWorkersName(path+".name", w.Name))
	if w.Count.Fixed > MaxTestClones {
		errs = append(errs, fmt.Errorf(
			"%s.count: %d exceeds the maximum of %d workers", path, w.Count.Fixed, MaxTestClones))
	}
	return errs
}

// validateWorkersName checks a workers.name: known keys only, and
// exactly one {n}. Without {n} every worker renders the same name;
// teardown matches workers as <before {n}><digits><after {n}>, so a
// second {n} would make its names unmatchable.
func validateWorkersName(path, tmpl string) error {
	if err := validateTemplate(path, tmpl, template.Scope{N: true, Name: true}); err != nil {
		return err
	}
	keys, err := template.Keys(tmpl)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if n := countKey(keys, "n"); n != 1 {
		return fmt.Errorf("%s: %q must contain {n} exactly once (found %d) so each worker gets its own name", path, tmpl, n)
	}
	return nil
}

// validateWorktreeScoped checks that a store's name renders a
// different namespace per worktree. Without a slug key every worktree
// shares one namespace, and tearing one down drops it for all. `main`
// is exempt: the main worktree is a single checkout and may bind a
// bare name.
func validateWorktreeScoped(path, tmpl string) error {
	keys, err := template.Keys(tmpl)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if countKey(keys, "slug")+countKey(keys, "slug_dash") == 0 {
		return fmt.Errorf("%s: %q must contain {slug} or {slug_dash} so each worktree gets its own namespace", path, tmpl)
	}
	return nil
}

func countKey(keys []string, key string) int {
	n := 0
	for _, k := range keys {
		if k == key {
			n++
		}
	}
	return n
}

// validate enforces that container / compose_service are not both
// set; both can be empty (= use cfg.Host directly).
func (r ContainerRef) validate(path string) error {
	if r.Container != "" && r.ComposeService != "" {
		return fmt.Errorf("%s: container and compose_service are mutually exclusive (%q + %q)",
			path, r.Container, r.ComposeService)
	}
	return nil
}

// validateS3 enforces the object-store constraints for an `engine: s3`
// store, whose name renders the per-worktree bucket name. The object
// store has no schema, so dump/migrate/seed are rejected (populate the
// bucket from a `hooks.ready` action). `per: branch` IS supported —
// each branch keeps its own durable bucket copied server-side — but
// workers (fingerprint-cached snapshot fan-out) are not.
const s3PopulateHint = "populate the bucket from a `hooks.ready` action"

func (d StoreConfig) validateS3(path string) error {
	if d.Dump != nil {
		return fmt.Errorf(
			"%s: engine \"s3\" does not support `dump:` (object store has no dump format; %s)",
			path, s3PopulateHint,
		)
	}
	if d.Workers != nil {
		return fmt.Errorf("%s: engine \"s3\" does not support `workers:` (no snapshot fan-out)", path)
	}
	if d.Migrate != nil {
		return fmt.Errorf(
			"%s: engine \"s3\" does not support `migrate:` (object stores have no schema; %s)",
			path, s3PopulateHint,
		)
	}
	if d.Seed != nil {
		return fmt.Errorf("%s: engine \"s3\" does not support `seed:` (%s with fixtures)", path, s3PopulateHint)
	}
	return nil
}

const (
	// MinS3LiteralPrefix is the shortest literal an S3 store's name may
	// start with, and the shortest prefix teardown drops buckets by.
	MinS3LiteralPrefix = 6
	// MaxS3BucketNameLen is the longest name S3 accepts for a bucket.
	MaxS3BucketNameLen = 63
)

// validateS3Name enforces a non-trivial literal prefix (everything
// before the first `{` template token) on a bucket name template.
// Teardown matches buckets by literal prefix across the whole AWS
// account, so a generic "dev" / "test" would reap unrelated buckets.
// Mirrors the runtime guard in s3.Driver.DropMatching.
func validateS3Name(path, tmpl string) error {
	literal, _, _ := strings.Cut(tmpl, "{")
	if len(literal) < MinS3LiteralPrefix {
		return fmt.Errorf(
			"%s: literal portion %q is too short (%d < %d) — S3 buckets share an account-wide namespace; use a project-specific literal like \"myapp-{slug}\" so teardown can't reap unrelated buckets",
			path,
			literal,
			len(literal),
			MinS3LiteralPrefix,
		)
	}
	return nil
}

// validateFilePath enforces that a file-backed store's name template,
// which renders the database file path, stays relative and inside the
// worktree (or under connections.sqlite.base_dir).
func validateFilePath(path, tmpl string) error {
	if strings.HasPrefix(tmpl, "/") || strings.HasPrefix(tmpl, "\\") {
		return fmt.Errorf(
			"%s: %q must be a relative path (the file is placed inside the worktree, or under connections.sqlite.base_dir)",
			path, tmpl,
		)
	}
	for seg := range strings.SplitSeq(tmpl, "/") {
		if seg == ".." {
			return fmt.Errorf("%s: %q must not escape the worktree (no %q segments)", path, tmpl, "..")
		}
	}
	return nil
}

// validateFile enforces the file-backed family's constraints (sqlite
// / duckdb). There is no server-side namespace, so `per: branch`
// doesn't apply; dump / migrate / seed / workers all work, with one
// caveat: duckdb files can't execute .sql dumps from Go, so a duckdb
// store seeds by copying a base file.
func (d StoreConfig) validateFile(path string) error {
	if d.Per == PerBranch {
		return fmt.Errorf(
			"%s: engine %q does not support `per: branch` (no server to hold a per-branch durable namespace; the default per-worktree model is the isolation)",
			path,
			d.Engine,
		)
	}
	if d.Engine == "duckdb" {
		for _, dump := range d.Dump {
			if strings.HasSuffix(strings.ToLower(dump.Path), ".sql") {
				return fmt.Errorf(
					"%s: engine \"duckdb\" cannot execute .sql dump %q (no SQL executable from Go) — seed by copying a base .duckdb file, or use engine \"sqlite\" for .sql dumps",
					path,
					dump.Path,
				)
			}
		}
	}
	return nil
}

// validateFamily dispatches the families with constraint rules beyond
// the shared engine checks. Families without extra rules fall through
// with no error.
func (d StoreConfig) validateFamily(fam engine.Family, path string) error {
	switch fam {
	case engine.FamilyS3:
		return d.validateS3(path)
	case engine.FamilyFile:
		return d.validateFile(path)
	default:
		return nil
	}
}

// validateNameForFamily applies the family's rules on what a store
// name may render: a bucket with a project-specific literal prefix
// for S3, a path inside the worktree for the file engines. Both
// `name` and `main` are held to them.
func (d StoreConfig) validateNameForFamily(path, tmpl string) error {
	fam, ok := engine.Canonical(d.Engine)
	if !ok {
		return nil
	}
	switch fam {
	case engine.FamilyS3:
		return validateS3Name(path, tmpl)
	case engine.FamilyFile:
		return validateFilePath(path, tmpl)
	default:
		return nil
	}
}

// validateName checks the store's per-worktree name: set, rendering
// only known keys, held to the family's rules and (outside the file
// family, whose default base is the worktree itself) referencing a
// slug key.
func (d StoreConfig) validateName(fam engine.Family, path string) error {
	if d.Name == "" {
		return fmt.Errorf("%s: name is required for engine %q (used to compute the per-worktree namespace)", path, d.Engine)
	}
	if err := validateTemplate(path+".name", d.Name, template.Scope{}); err != nil {
		return err
	}
	if err := d.validateNameForFamily(path+".name", d.Name); err != nil {
		return err
	}
	if fam == engine.FamilyFile {
		return nil
	}
	return validateWorktreeScoped(path+".name", d.Name)
}

// validate enforces that Engine is present and recognized, that the
// name is usable for the engine, and that every template string only
// references placeholders the rendering stage actually populates. The
// template checks catch typos (`{slag}`, `{n}` outside
// workers.name) at load time instead of at the first prepare run.
func (d StoreConfig) validate(path string, refs template.Refs) error {
	if d.Engine == "" {
		return fmt.Errorf("%s: engine is required (one of: %s)", path, engine.KnownList())
	}
	fam, ok := engine.Canonical(d.Engine)
	if !ok {
		return fmt.Errorf("%s: unknown engine %q (allowed: %s)", path, d.Engine, engine.KnownList())
	}
	if err := d.validateName(fam, path); err != nil {
		return err
	}
	if err := d.validateFamily(fam, path); err != nil {
		return err
	}

	var errs []error
	stepEnv := template.Scope{Name: true, Server: fam.HasHostPort(), Refs: &refs}
	for _, step := range d.steps() {
		for k, v := range step.Env {
			errs = appendIfErr(errs, validateTemplate(fmt.Sprintf("%s.%s.env[%s]", path, step.name, k), v, stepEnv))
		}
	}
	if d.Workers != nil {
		errs = append(errs, d.Workers.validate(path+".workers")...)
	}
	errs = append(errs, d.validatePerBranch(path)...)
	errs = append(errs, d.validatePrewarm(path)...)
	errs = append(errs, d.validatePhysicalCloneMinBytes(path)...)
	errs = append(errs, d.validateServer(path)...)
	errs = append(errs, d.validateCapture(path)...)
	return errors.Join(errs...)
}

type namedStep struct {
	name string
	*Step
}

// steps lists the store's declared steps by their key.
func (d StoreConfig) steps() []namedStep {
	var out []namedStep
	for _, s := range []namedStep{{"migrate", d.Migrate}, {"rollback", d.Rollback}, {"seed", d.Seed}} {
		if s.Step != nil {
			out = append(out, s)
		}
	}
	return out
}

// validatePerBranch rejects what contradicts `per: branch`. A
// per-branch store is a stateful snapshot the app mutates in place;
// workers, spares and the private server are throwaway, reproducible
// copies of a migrations-only template. The two models contradict
// each other, so the combination fails at config-load instead of
// silently ignoring one.
func (d StoreConfig) validatePerBranch(path string) []error {
	if d.Per != PerBranch {
		return nil
	}
	var errs []error
	for _, conflict := range []struct {
		set  bool
		name string
	}{
		{d.Workers != nil, "workers"},
		{d.Fanout > 0, "fanout"},
		{d.Prewarm > 0, "prewarm"},
		{d.Server == ServerPrivate, "server: " + string(ServerPrivate)},
	} {
		if conflict.set {
			errs = append(errs, fmt.Errorf(
				"%s: per: branch and %s are mutually exclusive — a per-branch store is a stateful snapshot, not a reproducible source for throwaway copies",
				path,
				conflict.name,
			))
		}
	}
	return errs
}

func (d StoreConfig) validateCapture(path string) []error {
	if d.Capture == CaptureAlways {
		return nil
	}
	var errs []error
	if fam, ok := engine.Canonical(d.Engine); !ok || fam != engine.FamilyMongo {
		errs = append(errs, fmt.Errorf(
			"%s: capture: %s is mongodb-only — engine %q either proves a capture redundant without it or cannot at all",
			path, d.Capture, d.Engine))
	}
	if d.Per != PerBranch {
		errs = append(errs, fmt.Errorf(
			"%s: capture: %s needs per: branch — only a per-branch store captures its data", path, d.Capture))
	}
	return errs
}

func (d StoreConfig) validateServer(path string) []error {
	if d.Server != ServerPrivate {
		return nil
	}
	var errs []error
	if d.Engine != "mysql" {
		errs = append(errs, fmt.Errorf("%s: server: %s is mysql-only, not %q", path, ServerPrivate, d.Engine))
	}
	if d.Workers == nil {
		errs = append(errs, fmt.Errorf("%s: server: %s needs workers", path, ServerPrivate))
	}
	for _, step := range d.steps() {
		if step.name == "rollback" {
			continue
		}
		for _, token := range []string{"{host}", "{port}"} {
			if !envReferences(step.Env, token) {
				errs = append(errs, fmt.Errorf(
					"%s.%s.env: server: %s builds the template on a private server, so a value must use %s",
					path, step.name, ServerPrivate, token))
			}
		}
	}
	return errs
}

func envReferences(env map[string]string, token string) bool {
	for _, v := range env {
		if strings.Contains(v, token) {
			return true
		}
	}
	return false
}

// PrewarmCapableEngines lists the engine families whose driver
// implements the spare capabilities (engineconn.SnapshotCreator +
// SpareClaimer): Postgres claims spares by renaming the spare database,
// MySQL by moving its tables with RENAME TABLE. It lives here because
// engineconn imports config — a cycle would result the other way —
// and engineconn's tests cross-check that every listed family's conn
// really implements both interfaces, so the set can't drift.
var PrewarmCapableEngines = map[string]bool{
	"mysql":    true,
	"postgres": true,
}

// validatePrewarm guards `stores.<id>.prewarm`. Accepts any family
// whose driver implements the spare capabilities (#53) and rejects
// the rest rather than silently ignoring, so the knob never reads as
// dead config.
func (d StoreConfig) validatePrewarm(path string) []error {
	if d.Prewarm == 0 {
		return nil
	}
	var errs []error
	fam, ok := engine.Canonical(d.Engine)
	if !ok || !PrewarmCapableEngines[string(fam)] {
		errs = append(errs, fmt.Errorf(
			"%s: prewarm is not supported for engine %q (capable: mysql, postgres) — it has no cheap spare-claim path",
			path, d.Engine))
	}
	if d.Prewarm > MaxPrewarm {
		errs = append(errs, fmt.Errorf(
			"%s: prewarm %d exceeds the maximum of %d spares", path, d.Prewarm, MaxPrewarm))
	}
	return errs
}

// validatePhysicalCloneMinBytes guards `stores.<id>.physical_clone_min_bytes`.
// The threshold only feeds MySQL's physical-vs-logical strategy probe;
// reject rather than silently ignore on other engines so the knob
// never reads as dead config.
func (d StoreConfig) validatePhysicalCloneMinBytes(path string) []error {
	if d.PhysicalCloneMinBytes == nil {
		return nil
	}
	var errs []error
	if fam, ok := engine.Canonical(d.Engine); !ok || fam != engine.FamilyMySQL {
		errs = append(errs, fmt.Errorf(
			"%s: physical_clone_min_bytes is mysql-only — engine %q has no physical clone path",
			path, d.Engine))
	}
	if *d.PhysicalCloneMinBytes < 0 {
		errs = append(errs, fmt.Errorf("%s: physical_clone_min_bytes must be >= 0", path))
	}
	return errs
}
