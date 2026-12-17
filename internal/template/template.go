// Package template renders the `{key}` placeholders used by
// `.treeman.yaml`'s patches `set:` map, store `name:` / `main:` /
// `workers.name:` strings, and store step `env:` values.
//
// Known keys:
//
//	{slug}               — the slug value (e.g. proj_1234)
//	{slug_dash}          — underscores replaced with hyphens
//	{slug_redis_queue}   — cksum-derived DB index inside the context's
//	                      connections.redis db_min..db_max window
//	                      (default 6..15)
//	{slug_redis_cache}   — same window, distinct from queue
//	{port.<slot>}        — the worktree's port in the `ports:` slot
//	                      (only valid when `.WithPorts()` declared it)
//	{store.<id>.name}    — the store's current name in this worktree
//	{store.<id>.host}    — host of the server holding the store
//	{store.<id>.port}    — port of the server holding the store
//	                      (all three only valid when `.WithStores()`
//	                      declared the store; host and port only for a
//	                      store served at an address)
//	{name}               — the store being built: its rendered name
//	                      inside its `workers.name`, the database a
//	                      step runs against inside its step `env`
//	                      (only valid when `.WithName()` was used)
//	{host}, {port}       — the server a step runs against (only valid
//	                      when `.WithServer()` was used)
//	{n}                  — worker index (only valid when `.WithN()`
//	                      was used)
//
// Unknown keys fail loudly (RenderError) so a YAML typo doesn't
// silently render as empty and quietly break some downstream query.
// A key an earlier config format used fails with the key that
// replaced it.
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
	Server       *Server // nil outside a step that targets a network server
	// Ports holds per-worktree port assignments keyed by the slot
	// name declared in the top-level `ports:` block.
	Ports map[string]uint16
	// Stores holds every store of this context keyed by its id, so a
	// step or patch can point at a sibling store's current name and
	// address instead of repeating it.
	Stores map[string]StoreRef
}

// Server is the network address a database is reached at.
type Server struct {
	Host string
	Port uint16
}

// StoreRef is one store as the context sees it: its rendered name
// and, for a store served at an address, the server that holds it.
type StoreRef struct {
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

// WithN returns a copy with the worker index set.
func (c Context) WithN(n int) Context {
	c.N = n
	c.HasN = true
	return c
}

// WithName returns a copy whose `{name}` resolves to the name of the
// store being built.
func (c Context) WithName(name string) Context {
	c.Name = name
	c.HasName = true
	return c
}

// WithServer returns a copy whose `{host}` and `{port}` resolve to srv.
func (c Context) WithServer(srv Server) Context {
	c.Server = &srv
	return c
}

// WithPorts returns a copy with the per-worktree port slots set.
// A nil/empty map clears any previously-set ports.
func (c Context) WithPorts(ports map[string]uint16) Context {
	if len(ports) == 0 {
		c.Ports = nil
		return c
	}
	c.Ports = maps.Clone(ports)
	return c
}

// WithStores returns a copy with every store of the context set,
// keyed by store id.
func (c Context) WithStores(stores map[string]StoreRef) Context {
	c.Stores = maps.Clone(stores)
	return c
}

// RenderError reports a typo, an unsupported key or an unmatched `{`
// in a template. Hint, when set, names what to write instead or the
// valid choices.
type RenderError struct {
	Key         string
	Hint        string
	UnmatchedAt int
}

func (e *RenderError) Error() string {
	if e.Key == "" {
		return fmt.Sprintf("unmatched '{' at offset %d", e.UnmatchedAt)
	}
	msg := "unknown template key {" + e.Key + "}"
	if e.Hint != "" {
		msg += " (" + e.Hint + ")"
	}
	return msg
}

// Render replaces every `{key}` in `tmpl` with the matching field
// from ctx. Errors when an unknown key is encountered or a `{` has
// no closing `}`.
func Render(tmpl string, ctx Context) (string, error) {
	return renderWith(tmpl, ctx.lookup)
}

// RenderMap renders the same `{key}` placeholder syntax as Render but
// resolves keys against a flat map rather than the slug-centric
// Context. Used by `treeman status` so its format strings share one
// templating convention with the rest of `.treeman.yaml` instead of
// introducing a second engine. Unknown keys fail loudly, same as
// Render, so a typo in a status format surfaces immediately.
func RenderMap(tmpl string, vals map[string]string) (string, error) {
	return renderWith(tmpl, func(key string) (string, error) {
		if v, ok := vals[key]; ok {
			return v, nil
		}
		return "", &RenderError{Key: key}
	})
}

// Keys returns every `{key}` tmpl references, in order of appearance
// and with repeats. Errors on an unmatched `{`.
func Keys(tmpl string) ([]string, error) {
	var keys []string
	_, err := renderWith(tmpl, func(key string) (string, error) {
		keys = append(keys, key)
		return "", nil
	})
	return keys, err
}

// renderWith is the shared `{key}` scanner. lookup resolves a key to
// its replacement or the error that rejects it. A `${...}` sequence is
// PASSED THROUGH untouched — dollar-braced interpolation belongs to
// the env layer (envfile.ExpandVars), which runs after {key} rendering
// (#78).
func renderWith(tmpl string, lookup func(key string) (string, error)) (string, error) {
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
		val, err := lookup(rest[:end])
		if err != nil {
			return "", err
		}
		b.WriteString(val)
		i += 1 + end + 1
	}
	return b.String(), nil
}

// Scope names the optional keys a field may use, for validation at
// config load. Store `name` strings render before any store exists,
// so they take the empty Scope; `{n}` and `{name}` are only valid
// where a store renders its workers or runs its steps. Refs is nil in
// a field where `{port.<slot>}` and `{store.<id>.*}` are not valid.
type Scope struct {
	N      bool
	Name   bool
	Server bool
	Refs   *Refs
}

// Refs is what `{port.<slot>}` and `{store.<id>.*}` may reference: the
// declared port slots, and the declared store ids each mapped to
// whether the store is served at a host and port.
type Refs struct {
	Ports  []string
	Stores map[string]bool
}

// Validate checks that `tmpl` only references known keys allowed by
// `sc`. Returns nil when the template would render cleanly in a
// context holding everything sc allows. Use this at config-load time
// so a YAML typo (`{slag}`, `{port.typo}`) is caught before a worktree
// create / prepare run trips over it.
func Validate(tmpl string, sc Scope) error {
	ctx := FromSlug(slug.Slug{Value: "x"}, slug.DefaultRedisDBRange())
	if sc.N {
		ctx = ctx.WithN(0)
	}
	if sc.Name {
		ctx = ctx.WithName("x")
	}
	if sc.Server {
		ctx = ctx.WithServer(Server{Host: "x", Port: 1})
	}
	if sc.Refs == nil {
		if err := rejectRefs(tmpl); err != nil {
			return err
		}
		_, err := Render(tmpl, ctx)
		return err
	}
	_, err := Render(tmpl, ctx.WithPorts(sc.Refs.ports()).WithStores(sc.Refs.stores()))
	return err
}

func rejectRefs(tmpl string) error {
	keys, err := Keys(tmpl)
	if err != nil {
		return err
	}
	for _, key := range keys {
		if strings.HasPrefix(key, portPrefix) || strings.HasPrefix(key, storePrefix) {
			return &RenderError{Key: key, Hint: "not valid in this field"}
		}
	}
	return nil
}

func (r Refs) ports() map[string]uint16 {
	ports := make(map[string]uint16, len(r.Ports))
	for _, name := range r.Ports {
		ports[name] = 1
	}
	return ports
}

func (r Refs) stores() map[string]StoreRef {
	stores := make(map[string]StoreRef, len(r.Stores))
	for id, served := range r.Stores {
		ref := StoreRef{Name: "x"}
		if served {
			ref.Server = &Server{Host: "x", Port: 1}
		}
		stores[id] = ref
	}
	return stores
}

const (
	portPrefix  = "port."
	storePrefix = "store."
)

// storeFields are the fields `{store.<id>.<field>}` resolves.
var storeFields = []string{"name", "host", "port"}

func (c Context) lookup(key string) (string, error) {
	switch key {
	case "slug":
		return c.Slug, nil
	case "slug_dash":
		return c.SlugDash, nil
	case "slug_redis_queue":
		queueDB, _ := c.redisIndices()
		return queueDB, nil
	case "slug_redis_cache":
		_, cacheDB := c.redisIndices()
		return cacheDB, nil
	case "n":
		if !c.HasN {
			return "", &RenderError{Key: key}
		}
		return strconv.Itoa(c.N), nil
	case "name":
		if !c.HasName {
			return "", &RenderError{Key: key}
		}
		return c.Name, nil
	case "host", "port":
		if c.Server == nil {
			return "", &RenderError{Key: key}
		}
		return c.Server.field(key), nil
	}
	if slot, ok := strings.CutPrefix(key, portPrefix); ok {
		return c.lookupPort(key, slot)
	}
	if rest, ok := strings.CutPrefix(key, storePrefix); ok {
		return c.lookupStore(key, rest)
	}
	return "", &RenderError{Key: key, Hint: c.replacement(key)}
}

func (c Context) lookupPort(key, slot string) (string, error) {
	port, ok := c.Ports[slot]
	if !ok {
		return "", &RenderError{Key: key, Hint: declared("ports: slots", slices.Sorted(maps.Keys(c.Ports)))}
	}
	return strconv.Itoa(int(port)), nil
}

func (c Context) lookupStore(key, rest string) (string, error) {
	id, field, ok := strings.Cut(rest, ".")
	ref, known := c.Stores[id]
	if !known {
		return "", &RenderError{Key: key, Hint: declared("stores", c.storeIDs())}
	}
	if !ok || !slices.Contains(storeFields, field) {
		return "", &RenderError{Key: key, Hint: "a store's fields are " + strings.Join(storeFields, ", ")}
	}
	if field == "name" {
		return ref.Name, nil
	}
	if ref.Server == nil {
		return "", &RenderError{Key: key, Hint: fmt.Sprintf("store %q is not served at a host and port", id)}
	}
	return ref.Server.field(field), nil
}

func (s Server) field(name string) string {
	if name == "host" {
		return s.Host
	}
	return strconv.Itoa(int(s.Port))
}

func (c Context) storeIDs() []string {
	return slices.Sorted(maps.Keys(c.Stores))
}

func declared(what string, names []string) string {
	if len(names) == 0 {
		return "no " + what + " are declared"
	}
	return "declared " + what + ": " + strings.Join(names, ", ")
}

// replacement names the key that replaced a key of an earlier config
// format (#274), or "" for a key that never existed. A positional
// `{db:<index>}` names the store at that index in id order, the order
// it resolved in.
func (c Context) replacement(key string) string {
	switch key {
	case "target_db":
		return replacedBy("{name}")
	case "target_host":
		return replacedBy("{host}")
	case "target_port":
		return replacedBy("{port}")
	}
	if slot, ok := strings.CutPrefix(key, "port_"); ok {
		return replacedBy("{" + portPrefix + slot + "}")
	}
	for _, positional := range positionalStoreKeys {
		if idx, ok := strings.CutPrefix(key, positional.prefix); ok {
			return replacedBy("{" + storePrefix + c.storeAt(idx) + "." + positional.field + "}")
		}
	}
	return ""
}

var positionalStoreKeys = []struct{ prefix, field string }{
	{"db:", "name"}, {"db_host:", "host"}, {"db_port:", "port"},
}

func (c Context) storeAt(idx string) string {
	ids := c.storeIDs()
	n, err := strconv.Atoi(idx)
	if err != nil || n < 0 || n >= len(ids) {
		return "<id>"
	}
	return ids[n]
}

func replacedBy(key string) string {
	return "replaced by " + key
}

func (c Context) redisIndices() (queueDB, cacheDB string) {
	q, cache := slug.Slug{Value: c.Slug}.RedisIndices(c.RedisDBRange)
	return strconv.Itoa(int(q)), strconv.Itoa(int(cache))
}
