// Package template renders the `{key}` placeholders used by
// `.treeman.yaml`'s patches `set:` map, store `name:` / `main:` /
// `workers.name:` strings, and `migrate.env:` / `seed.env:` value
// templates.
//
// Known keys:
//
//	{slug}              — the slug value (e.g. proj_1234)
//	{slug_dash}         — underscores replaced with hyphens
//	{slug_redis_queue}  — cksum-derived DB index inside the context's
//	                     connections.redis db_min..db_max window
//	                     (default 6..15)
//	{slug_redis_cache}  — same window, distinct from queue
//	{n}                 — test worker index (only valid when
//	                     `.WithN()` was used on the context)
//	{name}              — the store's rendered name, inside its
//	                     `workers.name` (only valid when `.WithName()`
//	                     was used on the context)
//	{target_db}         — resolved per-run database name / key prefix
//	                     (only valid when `.WithTargetDB()` was used —
//	                     i.e. inside `migrate.env:` / `seed.env:` values
//	                     after the store `name` rendered)
//	{port_<name>}       — per-worktree port for the slot named `<name>`
//	                     declared in the top-level `ports:` block. Only
//	                     valid when `.WithPorts()` populated the context.
//	{target_host}       — host of the server the step runs against
//	{target_port}       — port of the server the step runs against
//	                     (both only valid when `.WithTargetServer()` was
//	                     used, i.e. inside a MySQL database's step env)
//	{db:<index>}        — the rendered namespace of the <index>th store
//	                     (stores in id order) in the current context.
//	                     Only valid when `.WithDBs()` populated the
//	                     context: step env values and patches.
//	{db_host:<index>}   — host of the server holding the <index>th store
//	{db_port:<index>}   — port of the server holding the <index>th store
//	                     (both only for a MySQL database; an ephemeral
//	                     server replaces the configured one while it
//	                     serves the worktree)
//
// Unknown keys fail loudly (RenderError.UnknownKey) so a YAML typo
// doesn't silently render as empty and quietly break some downstream
// query.
package template

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/stubbedev/treeman/internal/slug"
)

// Context carries the substitution values.
type Context struct {
	Slug         string
	SlugDash     string
	RedisDBRange slug.RedisDBRange
	N            int // valid only when HasN is true
	HasN         bool
	Name         string // valid only when HasName is true
	HasName      bool
	TargetDB     string // valid only when HasTargetDB is true
	HasTargetDB  bool
	TargetServer *Server // nil outside a step that targets a network server
	// Ports holds per-worktree port assignments keyed by the slot
	// name declared in the top-level `ports:` block. Tokens of the
	// form `{port_<name>}` resolve to ports[name]. Empty map means
	// "no ports allocated for this context"; rendering a `{port_*}`
	// token against an empty map returns RenderError.UnknownKey.
	Ports map[string]uint16
	// DBs holds the rendered namespace (database name, key prefix or
	// file path) of every store in this context,
	// in StoreIDs order. Tokens of the form `{db:<index>}`
	// resolve to DBs[index], so a step that migrates several engines at
	// once can point each sibling connection at its own per-context
	// namespace instead of the worktree's `.env` (#132).
	DBs []DB
}

// Server is the network address a database is reached at.
type Server struct {
	Host string
	Port uint16
}

// DB is one store as the context sees it: its rendered
// namespace and, for a network engine, the server that holds it.
type DB struct {
	Name   string
	Server *Server
}

// FromSlug builds a Context from a Slug and the redis-db window of the
// config it renders for. The `N` field stays unset until WithN is
// called.
func FromSlug(s slug.Slug, redisDBRange slug.RedisDBRange) Context {
	return Context{
		Slug:         s.Value,
		SlugDash:     s.Dashed(),
		RedisDBRange: redisDBRange,
	}
}

// WithN returns a copy with the paratest replica index set.
func (c Context) WithN(n int) Context {
	c.N = n
	c.HasN = true
	return c
}

// WithName returns a copy whose `{name}` resolves to the store's
// rendered name, for its workers' name template.
func (c Context) WithName(name string) Context {
	c.Name = name
	c.HasName = true
	return c
}

// WithTargetDB returns a copy with the resolved per-run database
// name / key prefix set. Used by the migration runner so
// `migrate.env:` / `seed.env:` values can reference `{target_db}`
// after the store `name` already rendered.
func (c Context) WithTargetDB(db string) Context {
	c.TargetDB = db
	c.HasTargetDB = true
	return c
}

// WithTargetServer returns a copy whose `{target_host}` and
// `{target_port}` resolve to srv.
func (c Context) WithTargetServer(srv Server) Context {
	c.TargetServer = &srv
	return c
}

// WithPorts returns a copy with the per-worktree port slots set.
// A nil/empty map clears any previously-set ports.
func (c Context) WithPorts(ports map[string]uint16) Context {
	if len(ports) == 0 {
		c.Ports = nil
		return c
	}
	dup := make(map[string]uint16, len(ports))
	maps.Copy(dup, ports)
	c.Ports = dup
	return c
}

// WithDBs returns a copy with the per-context namespaces of every
// store set, in StoreIDs order.
func (c Context) WithDBs(dbs []DB) Context {
	c.DBs = slices.Clone(dbs)
	return c
}

// RenderError reports a typo or unsupported key in a template.
type RenderError struct {
	UnknownKey  string
	UnmatchedAt int
}

func (e *RenderError) Error() string {
	if e.UnknownKey != "" {
		return "unknown template key: " + e.UnknownKey
	}
	return fmt.Sprintf("unmatched '{' at offset %d", e.UnmatchedAt)
}

// Render replaces every `{key}` in `tmpl` with the matching field
// from ctx. Errors when an unknown key is encountered or a `{` has
// no closing `}`.
func Render(tmpl string, ctx Context) (string, error) {
	return renderWith(tmpl, func(key string) (string, bool) { return lookup(key, ctx) })
}

// RenderMap renders the same `{key}` placeholder syntax as Render but
// resolves keys against a flat map rather than the slug-centric
// Context. Used by `treeman status` so its format strings share one
// templating convention with the rest of `.treeman.yaml` instead of
// introducing a second engine. Unknown keys fail loudly, same as
// Render, so a typo in a status format surfaces immediately.
func RenderMap(tmpl string, vals map[string]string) (string, error) {
	return renderWith(tmpl, func(key string) (string, bool) {
		v, ok := vals[key]
		return v, ok
	})
}

// Keys returns every `{key}` tmpl references, in order of appearance
// and with repeats. Errors on an unmatched `{`.
func Keys(tmpl string) ([]string, error) {
	var keys []string
	_, err := renderWith(tmpl, func(key string) (string, bool) {
		keys = append(keys, key)
		return "", true
	})
	return keys, err
}

// renderWith is the shared `{key}` scanner. lookup resolves a key to
// its replacement; returning ok=false triggers RenderError.UnknownKey.
// A `${...}` sequence is PASSED THROUGH untouched — dollar-braced
// interpolation belongs to the env layer (envfile.ExpandVars), which
// runs after {key} rendering (#78).
func renderWith(tmpl string, lookup func(key string) (string, bool)) (string, error) {
	var b strings.Builder
	b.Grow(len(tmpl))
	i := 0
	for i < len(tmpl) {
		if tmpl[i] == '$' && i+1 < len(tmpl) && tmpl[i+1] == '{' {
			end := strings.IndexByte(tmpl[i+2:], '}')
			if end >= 0 {
				b.WriteString(tmpl[i : i+2+end+1])
				i += 2 + end + 1
				continue
			}
		}
		if tmpl[i] != '{' {
			b.WriteByte(tmpl[i])
			i++
			continue
		}
		rest := tmpl[i+1:]
		end := strings.IndexByte(rest, '}')
		if end < 0 {
			return "", &RenderError{UnmatchedAt: i}
		}
		key := rest[:end]
		val, ok := lookup(key)
		if !ok {
			return "", &RenderError{UnknownKey: key}
		}
		b.WriteString(val)
		i += 1 + end + 1
	}
	return b.String(), nil
}

// Scope enables optional keys at validation time. Store `name`
// strings render before the per-run DB name exists, so
// `{target_db}` is illegal there; `migrate.env:` / `seed.env:`
// values render after, so it's legal. `{n}` is only valid in
// templates the paratest fan-out renders per replica. AllowedPorts
// lists the slot names that `{port_<name>}` tokens may reference;
// nil means "no port tokens allowed in this scope". DBCount is the
// number of stores `{db:<index>}` may reference; 0
// means "no db tokens allowed in this scope".
type Scope struct {
	AllowN            bool
	AllowName         bool
	AllowTargetDB     bool
	AllowTargetServer bool
	AllowedPorts      []string
	DBCount           int
	DBServers         []bool
}

// Validate checks that `tmpl` only references known keys allowed by
// `sc`. Returns nil when the template would render cleanly with the
// matching `WithN` / `WithTargetDB` / `WithPorts` already applied.
// Use this at config-load time so a YAML typo (`{target-db}`,
// `{slag}`, `{port_typo}`) is caught before a worktree create /
// prepare run trips over it.
func Validate(tmpl string, sc Scope) error {
	ctx := FromSlug(slug.Slug{Value: "x"}, slug.DefaultRedisDBRange())
	if sc.AllowN {
		ctx = ctx.WithN(0)
	}
	if sc.AllowName {
		ctx = ctx.WithName("x")
	}
	if sc.AllowTargetDB {
		ctx = ctx.WithTargetDB("x")
	}
	if len(sc.AllowedPorts) > 0 {
		ports := make(map[string]uint16, len(sc.AllowedPorts))
		for _, name := range sc.AllowedPorts {
			ports[name] = 1
		}
		ctx = ctx.WithPorts(ports)
	}
	if sc.AllowTargetServer {
		ctx = ctx.WithTargetServer(Server{Host: "x", Port: 1})
	}
	if sc.DBCount > 0 {
		ctx.DBs = make([]DB, sc.DBCount)
		for i := range ctx.DBs {
			if i < len(sc.DBServers) && sc.DBServers[i] {
				ctx.DBs[i].Server = &Server{Host: "x", Port: 1}
			}
		}
	}
	_, err := Render(tmpl, ctx)
	return err
}

func lookup(key string, ctx Context) (string, bool) {
	switch key {
	case "slug":
		return ctx.Slug, true
	case "slug_dash":
		return ctx.SlugDash, true
	case "slug_redis_queue":
		queueDB, _ := redisIndices(ctx)
		return queueDB, true
	case "slug_redis_cache":
		_, cacheDB := redisIndices(ctx)
		return cacheDB, true
	case "n":
		if !ctx.HasN {
			return "", false
		}
		return strconv.Itoa(ctx.N), true
	case "name":
		if !ctx.HasName {
			return "", false
		}
		return ctx.Name, true
	case "target_db":
		if !ctx.HasTargetDB {
			return "", false
		}
		return ctx.TargetDB, true
	case "target_host":
		if ctx.TargetServer == nil {
			return "", false
		}
		return ctx.TargetServer.Host, true
	case "target_port":
		if ctx.TargetServer == nil {
			return "", false
		}
		return strconv.Itoa(int(ctx.TargetServer.Port)), true
	}
	if name, ok := strings.CutPrefix(key, "port_"); ok {
		if port, exists := ctx.Ports[name]; exists {
			return strconv.Itoa(int(port)), true
		}
		return "", false
	}
	if idx, ok := strings.CutPrefix(key, "db:"); ok {
		db, found := lookupDB(idx, ctx.DBs)
		return db.Name, found
	}
	return lookupServer(key, ctx.DBs)
}

func redisIndices(ctx Context) (queueDB, cacheDB string) {
	q, c := slug.Slug{Value: ctx.Slug}.RedisIndices(ctx.RedisDBRange)
	return strconv.Itoa(int(q)), strconv.Itoa(int(c))
}

// lookupServer resolves `{db_host:<index>}` and `{db_port:<index>}`.
func lookupServer(key string, dbs []DB) (string, bool) {
	idx, isHost := strings.CutPrefix(key, "db_host:")
	if !isHost {
		var isPort bool
		if idx, isPort = strings.CutPrefix(key, "db_port:"); !isPort {
			return "", false
		}
	}
	db, found := lookupDB(idx, dbs)
	if !found || db.Server == nil {
		return "", false
	}
	if isHost {
		return db.Server.Host, true
	}
	return strconv.Itoa(int(db.Server.Port)), true
}

// lookupDB resolves the `<index>` of a `{db:<index>}` token. Only a
// plain decimal index inside the declared stores resolves; signs,
// spaces and out-of-range indices are unknown keys.
func lookupDB(idx string, dbs []DB) (DB, bool) {
	if idx == "" || strings.Trim(idx, "0123456789") != "" {
		return DB{}, false
	}
	n, err := strconv.Atoi(idx)
	if err != nil || n >= len(dbs) {
		return DB{}, false
	}
	return dbs[n], true
}
