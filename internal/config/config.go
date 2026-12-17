// Package config loads `.treeman.yaml` plus the layered global +
// per-repo + per-worktree-local overrides.
//
// YAML round-trip parity is a requirement: loading and re-emitting
// a config must not silently drop unknown fields, so adding a new
// field requires touching both the struct and the test fixtures.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/invopop/jsonschema"
	orderedmap "github.com/pb33f/ordered-map/v2"
	"go.yaml.in/yaml/v4"

	"github.com/stubbedev/treeman/internal/slug"
)

// Config is the top-level structure of a `.treeman.yaml` plus the
// global `~/.config/treeman/config.yaml`.
type Config struct {
	// Other config files to merge BEFORE this file's own keys
	// (depth-first, cycle-checked). Paths are relative to the
	// including file. Lets a fleet of repos share one
	// `stores:`/`connections:` fragment (#78).
	Include []string `yaml:"include,omitempty" scope:"both"`

	// Daemon process settings: stderr log level and lifecycle slots. Typically lives in
	// the user-global config.
	Daemon DaemonConfig `yaml:"daemon,omitempty" scope:"global"`

	// Connection blocks per supported engine (MySQL, Postgres,
	// MongoDB, Redis, Elasticsearch). Treeman dials these to create
	// per-worktree clone databases, run migrations.
	Connections ConnectionsConfig `yaml:"connections,omitempty" scope:"both"`

	// Snapshot retention/eviction policy for cached post-migration
	// template snapshots: per-repo cap, per-source keep, max age,
	// max total size, GC cadence.
	Snapshots SnapshotsConfig `yaml:"snapshots,omitempty" scope:"global"`

	// Retention for `per: branch` durable copies: how long a branch's
	// preserved databases survive unused while the branch still exists.
	Durables DurablesConfig `yaml:"durables,omitempty" scope:"both"`

	// Worktree creation behaviour: root path and when setup runs.
	Worktrees WorktreesConfig `yaml:"worktrees,omitempty" scope:"both"`

	// EnvSources is the ordered list of `.env*` files the credential
	// resolver consults when looking up DB passwords and other
	// secrets. Later entries override earlier ones. Empty means no
	// env files are read — `treeman init` scaffolds a
	// framework-tailored `env_sources` list.
	// Per-worktree rewriting of these files lives in `files:`.
	EnvSources []string `yaml:"env_sources,omitempty" scope:"repo"`

	// Files declares what treeman does to paths in each worktree,
	// keyed by path relative to the worktree root: `link` (symlink
	// from the main worktree), `copy` (copy from the main worktree),
	// or a mapping with `copy: true` and `set` (copy, then patch the
	// copy), `format:` (driver; default from the extension) and `set`
	// (key path → template). A bare link or copy key may be a glob
	// expanded against the main worktree; a key with `set` must be a
	// literal path. Values are applied in lexical key order: links,
	// then copies, then patches. Nothing here applies to the main
	// worktree.
	//
	// Supports dotenv key=value files, phpunit.xml `<env>` blocks,
	// generic YAML, JSON, TOML, and INI. Each patched file is wired
	// through git's clean/smudge filter so the rewrite is hidden from
	// `git status` while still letting `git pull` / `git checkout`
	// overwrite the file on incoming changes (the smudge filter
	// re-applies the per-worktree value on the way back to the
	// working tree).
	//
	// Re-applied on every `treeman worktree setup` so a branch switch
	// inside an existing worktree re-evaluates each patch against
	// the new HEAD's slug.
	Files map[string]FileRule `yaml:"files,omitempty" scope:"repo"`

	// Stores the project owns, keyed by id. An id matches
	// `^[a-z][a-z0-9_]*$` and names the store in events, CLI filters
	// and logs. Each store pairs an engine with its per-worktree name,
	// dump, migration source and test workers. Code that walks the
	// stores does so in StoreIDs order.
	Stores map[string]StoreConfig `yaml:"stores,omitempty" scope:"repo"`

	// Setup is the worktree's dependency setup, keyed by step name
	// (matching `^[a-z][a-z0-9_]*$`). Steps run in parallel after the
	// worktree's files are brought in and before engine prepare; the
	// commands inside one step run in sequence. A step has `run`
	// (string or list), `cwd`, `continue_on_error` and the container
	// keys of Action.
	Setup map[string]SetupStep `yaml:"setup,omitempty" scope:"repo"`

	// Lifecycle hooks fired around worktree create/delete/checkout,
	// after `treeman db reset`, and on watched-file changes. A flat
	// block of event-keyed action lists (ready, checkout, delete,
	// deleted, reset, change); see HooksConfig. Dispatched non-blocking
	// via the daemon; when the daemon is unreachable they run inline
	// (blocking) in the CLI.
	Hooks HooksConfig `yaml:"hooks,omitempty" scope:"repo"`

	// DebounceMs is the file-watcher debounce window in
	// milliseconds. Coalesces editor save bursts into one re-prep
	// dispatch. Default 500.
	DebounceMs uint64 `yaml:"debounce_ms,omitempty" scope:"both"`

	// User-defined migration frameworks keyed by name. Use this when
	// the built-in framework presets don't cover your tool — declare
	// the markers, migration dirs, file pattern, lockfiles, and
	// engine hint explicitly.
	Frameworks map[string]CustomFramework `yaml:"frameworks,omitempty" scope:"both"`

	// Logs retention. Daemon-side prune drops rows older than
	// `keep_days` from the events, hook_runs, and hook_log_chunks
	// tables on a fixed interval. Set 0 to keep forever (no prune).
	Logs LogsConfig `yaml:"logs,omitempty" scope:"global"`

	// AutoFetch policy. Daemon-side periodic `git fetch --all --prune`
	// per registered repo, followed by a fast-forward (`merge
	// --ff-only @{u}`) or rebase per active worktree, per
	// `auto_fetch.mode`. Skips dirty trees, non-ff branches, and
	// upstreamless branches. Enabled by default at a 15-minute cadence.
	AutoFetch AutoFetchConfig `yaml:"auto_fetch,omitempty" scope:"both"`

	// MainWorktree opts the repo's main checkout (repo root) into the
	// same watcher-driven prepare/migrate/teardown lifecycle that
	// linked `.worktrees/<slug>` checkouts already get. Off by default
	// — flipping it on for an existing repo will start creating
	// per-branch databases when the user switches branches at the
	// repo root.
	MainWorktree MainWorktreeConfig `yaml:"main_worktree,omitempty" scope:"repo"`

	// Ports declares per-worktree port slots. Each entry is a named
	// slot with a port range; treeman allocates a free port per slot
	// at `worktree create` time and exposes it via the `{port.<slot>}`
	// template token (usable in `files.<path>.set` values and step
	// `env` values) and the TREEMAN_PORT_<SLOT> variable of hooks.
	// Persisted in SQLite so the assignment survives across daemon
	// restarts; freed on `worktree delete`.
	//
	// Use slot names that match the role they fill in your app (e.g.
	// `octane`, `webpack`, `reverb`) — the name shows up in every
	// `{port.<slot>}` reference and in `worktree show` output. A slot name
	// matches ^[a-z][a-z0-9_]*$, like a store id.
	Ports map[string]PortSpec `yaml:"ports,omitempty" scope:"both"`

	// Services declares per-worktree long-running processes keyed by
	// service id (matching ^[a-z][a-z0-9_-]*$): dev servers, asset
	// servers, websocket servers, queue workers. A service has a
	// `port:` naming a `ports:` slot, a `with:` naming another service,
	// or both; treemand listens on its public port and starts the
	// process on a free internal loopback port passed as `$PORT` when a
	// connection arrives, stopping it `idle` after the last connection
	// closed. `with:` followers start and stop with their anchor. A
	// portless service can also declare `wake:` to start from Redis
	// keyspace activity and to outlive its anchor until it idles.
	Services map[string]ServiceConfig `yaml:"services,omitempty" scope:"repo"`

	// Status configures the `treeman status` widget output (icons,
	// labels, hover lines, custom bar formats). Lives in the global
	// config since the widget aggregates worktrees across every repo.
	Status StatusConfig `yaml:"status,omitempty" scope:"global"`

	// Notifications opts into desktop notifications (notify-send on
	// Linux, the native banner via osascript on macOS) when a worktree
	// changes lifecycle state. Off by default. Lives in the global
	// config since the daemon that emits them is a single cross-repo
	// process.
	Notifications NotificationsConfig `yaml:"notifications,omitempty" scope:"global"`

	redisDBRange slug.RedisDBRange
	load         *loadState
}

// StatusConfig configures `treeman status` — the bar/waybar widget
// that aggregates worktree health across every registered repo. Each
// active worktree falls into one of four buckets:
//
//	stable  — ready (last finalize succeeded, or never ran)
//	up      — being prepared (finalize in progress)
//	down    — being torn down (teardown in progress)
//	failed  — last finalize errored
//
// All knobs below feed the `{key}` template syntax used elsewhere in
// `.treeman.yaml` (no separate templating engine). The built-in
// `--format` values are `table`, `icon`, `hover` and `waybar`; entries
// in `formats` add or override named single-line formats.
type StatusConfig struct {
	// Icons holds the glyph for each bucket. Exposed to format
	// templates as `{icon_stable}` / `{icon_up}` / `{icon_down}` /
	// `{icon_failed}`, plus `{icon}` for the worst non-empty bucket.
	// Defaults to Nerd Font glyphs; set an icon to a single space to
	// suppress it (an empty string falls back to the default).
	Icons StatusBuckets `yaml:"icons,omitempty"`

	// Labels holds the text label for each bucket. Exposed as
	// `{label_stable}` etc. Defaults to the bucket name.
	Labels StatusBuckets `yaml:"labels,omitempty"`

	// Separator joins the segments of the built-in `icon` line and is
	// exposed to templates as `{sep}`. Default " | ".
	Separator string `yaml:"separator,omitempty"`

	// Header is the `{key}` template for each repo heading in the
	// built-in `hover` format. Tokens: `{repo}`, `{total}`,
	// `{stable}`, `{up}`, `{down}`, `{failed}` (repo-scoped counts)
	// and `{services}` (running services in the repo).
	// Default "{repo}  ({total})".
	Header string `yaml:"header,omitempty"`

	// Row is the `{key}` template for each worktree line in the
	// built-in `hover` format. Tokens: `{branch}`, `{slug}`,
	// `{state}`, `{bucket}`, `{main}`, `{state_suffix}`, `{path}`,
	// `{icon}` and `{services}` (running services of the worktree).
	// Default "  {main}{branch}{state_suffix}".
	Row string `yaml:"row,omitempty"`

	// MainMarker is substituted for `{main}` on a repo's main-worktree
	// row (empty string on linked worktrees). Default "★ ".
	MainMarker string `yaml:"main_marker,omitempty"`

	// Formats declares named single-line `{key}` templates selectable
	// with `treeman status --format <name>`. A name matching the
	// built-in `icon` line overrides it; the structured built-ins
	// `hover`/`waybar`/`json` are reserved and cannot be overridden.
	// Available tokens match
	// the `icon` line: `{total}`, `{stable}`, `{up}`, `{down}`,
	// `{failed}`, `{icon_*}`, `{icon}`, `{label_*}`, `{services}`
	// (running services across all worktrees), `{class}`, `{sep}`.
	// A flat template cannot express the multi-line hover
	// body — customize that with `header` / `row` instead.
	Formats map[string]string `yaml:"formats,omitempty"`
}

// StatusBuckets carries one string per worktree bucket. Reused for
// both the `icons` and `labels` maps so the four bucket names stay in
// lockstep across the schema.
type StatusBuckets struct {
	Stable string `yaml:"stable,omitempty"`
	Up     string `yaml:"up,omitempty"`
	Down   string `yaml:"down,omitempty"`
	Failed string `yaml:"failed,omitempty"`
}

// AutoFetchConfig — `auto_fetch:` block. Periodic daemon-side
// `git fetch --all --prune` per registered repo, followed by a best-
// effort `git merge --ff-only @{u}` per active worktree. Pull is
// safe: it skips when the working tree is dirty, when the branch
// has no upstream, or when the merge would not be a fast-forward.
// Each failure logs a warning and the loop continues.
//
// Use `enabled: false` (per-repo `.treeman.yaml` override) to opt a
// repo out, e.g. when a separate scheduler already pulls or when
// network policy forbids unsolicited fetches.
type AutoFetchConfig struct {
	// Enabled toggles the loop. Default true. A pointer would let the
	// schema distinguish "unset" from "explicit false", but defaults
	// are applied centrally in applyDefaults and there is no
	// inheritance subtlety — a missing key means "use default".
	Enabled *bool `yaml:"enabled,omitempty"`

	// Cadence in minutes. Default 15. Minimum 1 (values below are
	// clamped at use-site to avoid a runaway tight loop on a typo).
	IntervalMinutes uint32 `yaml:"interval_minutes,omitempty"`

	// Mode controls how a worktree's HEAD is advanced after fetch.
	//   - "ff" (default): `git merge --ff-only @{u}`. Refuses on
	//     divergence; user's unpushed commits are never touched.
	//   - "rebase": `git rebase --autostash @{u}`. Replays local
	//     commits on top of upstream. Auto-aborts on conflict so the
	//     working tree never lands in a half-rebased state.
	// Opt-in only — keep the safe ff path as the default.
	Mode string `yaml:"mode,omitempty" jsonschema:"enum=ff,enum=rebase"`
}

// IsEnabled returns the resolved on/off value, treating nil
// (`enabled:` unset) as the default-on case.
func (a AutoFetchConfig) IsEnabled() bool {
	if a.Enabled == nil {
		return true
	}
	return *a.Enabled
}

// ResolvedMode normalises Mode into the canonical "ff" / "rebase"
// values, defaulting to "ff" for any unknown / empty string.
func (a AutoFetchConfig) ResolvedMode() string {
	switch a.Mode {
	case "rebase":
		return "rebase"
	default:
		return "ff"
	}
}

// NotificationsConfig — `notifications:` block. Opt-in desktop
// notifications fired by the daemon when a worktree crosses a lifecycle
// status boundary. Backend is auto-detected per OS (notify-send on
// Linux, `osascript -e 'display notification'` on macOS); platforms
// without a known sender silently no-op.
//
// Each notification is keyed to one of the four `treeman status`
// buckets:
//   - stable: a worktree finished preparing and is ready (finalize done)
//   - up:     a worktree began preparing (finalize started)
//   - down:   a worktree began tearing down
//   - failed: a worktree's finalize errored
//
// `up` and `down` are transient and chatty, so the default
// (`events:` unset) only notifies on `stable` + `failed` — ready and
// errored, the two resting states worth surfacing. Set `events:`
// explicitly to opt into the transient ones, or to a subset.
type NotificationsConfig struct {
	// Enabled toggles the whole feature. Off by default — every
	// existing install sees zero behaviour change until it's set.
	Enabled bool `yaml:"enabled,omitempty"`

	// Events is the set of status buckets that fire a notification.
	// Allowed values: stable, up, down, failed. When unset (nil) the
	// default of [stable, failed] applies (see applyDefaults). An
	// explicit empty list (`events: []`) disables every bucket while
	// leaving the feature otherwise "enabled" — useful as a base for a
	// per-repo override that re-adds buckets.
	Events []string `yaml:"events,omitempty" jsonschema:"enum=stable,enum=up,enum=down,enum=failed"`

	// Backend forces a specific sender instead of OS auto-detection.
	// Allowed values: auto (default), notify-send, osascript, none.
	// `none` disables sending without unsetting `enabled` — handy to
	// mute notifications on one host while keeping the shared config.
	Backend string `yaml:"backend,omitempty" jsonschema:"enum=auto,enum=notify-send,enum=osascript,enum=none"`
}

// NotifyOn reports whether the given status bucket should fire a
// notification under this config. A disabled config never fires.
func (n NotificationsConfig) NotifyOn(bucket string) bool {
	if !n.Enabled {
		return false
	}
	return slices.Contains(n.Events, bucket)
}

// MainWorktreeConfig — `main_worktree:` block. Opt-in handle that
// promotes the repo root into a first-class worktree so the daemon's
// HEAD watcher, file watcher, and prepare orchestration treat it the
// same as a `.worktrees/<slug>` linked checkout. Off by default; flip
// `enabled: true` to start producing per-branch databases at the
// repo root.
//
// One knob today (Enabled). The branch-switch policy is implicit:
// FinalizeWorktree re-runs against the new branch's slug, which uses
// the snapshot cache so a re-visit of any previously-seen branch is
// a near-instant clone. Drop/keep policies will land as additional
// fields once their teardown plumbing exists — premature wiring of
// `on_branch_switch` would have shipped a config surface no code
// consumed.
type MainWorktreeConfig struct {
	// Enabled toggles main-worktree enrollment for this repo. Default false
	// — every existing install sees zero behaviour change until the
	// flag is set. Once true, the daemon ensures a worktrees row with
	// is_main=1 exists for the repo, spawns the per-worktree HEAD + file
	// watchers against the repo root, and re-runs prepare on every
	// branch switch.
	Enabled bool `yaml:"enabled,omitempty"`
}

// DurablesConfig — `durables:` block. A `per: branch` durable is
// dropped as soon as its local branch is gone; this bounds the ones
// whose branch lingers. Dropping one discards the branch's saved
// database state: checking the branch out again re-seeds it from the
// parent branch, the base branch's durable or the dump, then migrates.
type DurablesConfig struct {
	// MaxAgeDays drops a durable not captured or used to seed
	// a child branch within N days, on the daemon's GC sweep
	// (`snapshots.gc_interval_minutes`). The durable a live worktree's
	// active namespace currently mirrors is never dropped. Negative
	// keeps durables forever. Default 30.
	MaxAgeDays int `yaml:"max_age_days,omitempty"`
}

// LogsConfig — `logs:` block. One knob: how long to keep events +
// hook_runs + their attached log chunks. The daemon's prune loop
// applies the cutoff per table; chunks cascade via FK so dropping
// a hook_runs row also drops its captured stdout/stderr.
type LogsConfig struct {
	// KeepDays sets the retention window in days. Rows older than
	// `now - keep_days * 24h` are removed on each daemon prune tick.
	// 0 disables pruning (keep forever). Default 14 when unset.
	KeepDays *int `yaml:"keep_days,omitempty"`
}

const DefaultLogKeepDays = 14

func (l LogsConfig) ResolvedKeepDays() int {
	if l.KeepDays == nil {
		return DefaultLogKeepDays
	}
	return *l.KeepDays
}

// DaemonConfig — `daemon:` block. `log_level` and `lifecycle_slots`
// are user-tunable; the socket path and event-log location are derived from
// $XDG_RUNTIME_DIR / $XDG_STATE_HOME respectively and are not
// configurable through YAML (one source of truth — the runtime
// dirs the OS already manages).
type DaemonConfig struct {
	// Log level for daemon stderr: `debug`, `info` (default),
	// `warn`, `error`. Read once at startup; reload by restarting
	// the daemon. Hook output is always captured regardless.
	LogLevel string `yaml:"log_level,omitempty"`

	// How many worktree finalizes (setup hooks + engine prepare) and
	// teardowns the daemon runs at once, across every repo. Further
	// ones wait in the `queued` state for a free slot. Default 3.
	// Read once at startup; reload by restarting the daemon.
	LifecycleSlots uint `yaml:"lifecycle_slots,omitempty"`
}

// DefaultLifecycleSlots is daemon.lifecycle_slots when unset.
const DefaultLifecycleSlots = 3

// ConnectionsConfig — `connections:` block.
type ConnectionsConfig struct {
	// MySQL / MariaDB / TiDB connection. Set when any `stores:`
	// entry uses one of those engines. Treeman dials this server to
	// create clones, dump templates.
	Mysql *MysqlConn `yaml:"mysql,omitempty"`

	// PostgreSQL connection. Required when any `stores:` entry
	// uses `engine: postgres` (or the `postgresql` alias).
	Postgres *PostgresConn `yaml:"postgres,omitempty"`

	// MongoDB connection. URI form (`mongodb://...`); host/port get
	// rewritten at dial time when a `container` ref is set.
	Mongodb *MongoConn `yaml:"mongodb,omitempty"`

	// Redis connection. URL form (`redis://...`); ContainerRef
	// semantics match MongoDB.
	Redis *RedisConn `yaml:"redis,omitempty"`

	// Elasticsearch / OpenSearch connection. HTTP URL form.
	Elasticsearch *EsConn `yaml:"elasticsearch,omitempty"`

	// S3-compatible object storage connection (AWS S3, MinIO, RustFS,
	// Garage, Ceph RGW, Backblaze B2, Cloudflare R2, ...). Required when any
	// `stores:` entry uses `engine: s3`. One connection serves many
	// per-worktree buckets named via the entry's `name`.
	S3 *S3Conn `yaml:"s3,omitempty"`

	// File-backed engines (sqlite / duckdb). Entirely optional — files
	// need no server, so the family works with no connections block at
	// all. `base_dir` relocates the per-worktree database files (and
	// their cached templates) outside the worktree; by default each
	// file lives at its rendered `name` path inside the
	// worktree.
	Sqlite *SqliteConn `yaml:"sqlite,omitempty"`

	// Named connection blocks, `connections.<family>.<name>: {...}`.
	// Filled by UnmarshalYAML when a family key holds a mapping of
	// mappings instead of a single connection block; a store
	// selects one with `connection: <name>`. The singular fields above
	// remain the implicit default (selector omitted, one block per
	// family). Not schema-tagged: the generated schema describes both
	// shapes via anyOf (see schema.injectNamedConnections).
	//
	//	connections:
	//	  postgres:
	//	    app:
	//	      host: db-main
	//	    analytics:
	//	      host: db-reporting
	//	stores:
	//	  app: { engine: postgres, name: "app_{slug}", connection: app }
	//	  bi: { engine: postgres, name: "bi_{slug}", connection: analytics }
	MysqlNamed         map[string]*MysqlConn    `yaml:"-"`
	PostgresNamed      map[string]*PostgresConn `yaml:"-"`
	MongodbNamed       map[string]*MongoConn    `yaml:"-"`
	RedisNamed         map[string]*RedisConn    `yaml:"-"`
	ElasticsearchNamed map[string]*EsConn       `yaml:"-"`
	S3Named            map[string]*S3Conn       `yaml:"-"`
	SqliteNamed        map[string]*SqliteConn   `yaml:"-"`
}

// SqliteConn is the (optional) connection block for the file-backed
// engine family. There is nothing to dial; the only knob is where the
// per-worktree database files live.
type SqliteConn struct {
	// BaseDir is the directory per-worktree database files are placed
	// in (the rendered `name` file name is joined onto it).
	// Empty means "inside the worktree", the default. Templates are
	// cached as siblings of the rendered files, so keep the directory
	// on the same filesystem as the worktrees to get reflink
	// (copy-on-write) clones.
	BaseDir string `yaml:"base_dir,omitempty"`
}

// ContainerRef points a connection at a running container or compose
// service: treeman rewrites the connection's `Host`/`Port` via
// `<engine> inspect` before dialing, so you don't have to hardcode a
// published port.
//
// `Container` (optional): when set, treeman runs `<engine> inspect`
// on the container and uses either its published host-port mapping
// (preferred — works on macOS / Windows Docker Desktop) or its
// bridge-network IP (Linux) in place of `Host` before dialing.
//
// `ComposeService` is the alternative reference for docker-compose
// users: treeman matches the standard compose labels
// (`com.docker.compose.service` + `com.docker.compose.project`) and
// uses the matching running container. `ComposeProject` defaults to
// $COMPOSE_PROJECT_NAME when unset.
//
// `Network` (optional) pins which docker network's IP to use when
// the container is attached to several (compose adds a project
// network alongside any explicit ones).
//
// `ContainerEngine` is the engine binary — `docker` (default),
// `podman`, `nerdctl`, `finch`. Any binary that supports
// `inspect` and `ps --filter label=...` works.
//
// When treeman itself runs inside a container (devcontainer, CI,
// etc.) and the engine socket isn't reachable, the inspect path is
// skipped and the configured `Host` is used as-is — which on a
// shared compose network is just the sibling service name. As a
// final fallback `host.docker.internal` is probed for host-loopback
// reachability.
type ContainerRef struct {
	// Container name or ID. When set, treeman runs
	// `<engine> inspect` on this container and rewrites the host/port
	// using its published port mapping (macOS, Windows Docker
	// Desktop) or bridge-network IP (Linux). Mutually exclusive with
	// `compose_service`.
	Container string `yaml:"container,omitempty"`

	// Docker Compose service name. Treeman finds the matching
	// container by the standard compose labels
	// (`com.docker.compose.service` + `com.docker.compose.project`).
	// Mutually exclusive with `container`.
	ComposeService string `yaml:"compose_service,omitempty"`

	// Docker Compose project name (the `-p` flag value). Defaults to
	// $COMPOSE_PROJECT_NAME, which compose itself derives from the
	// parent directory name. Only meaningful with `compose_service`.
	ComposeProject string `yaml:"compose_project,omitempty"`

	// Container engine binary: `docker` (default), `podman`,
	// `nerdctl`, `finch`. Any binary that supports
	// `inspect` and `ps --filter label=...` works. OrbStack users
	// keep the `docker` default — its CLI is a docker symlink.
	ContainerEngine string `yaml:"container_engine,omitempty"`

	// Docker network name. When the container is attached to several
	// networks (compose adds a project network alongside any
	// explicit ones) this pins which network's IP treeman uses.
	Network string `yaml:"container_network,omitempty"`
}

// MysqlConn — host/port/user. `Password` is runtime-only; never
// serialised. The resolver fills it from the repo's `.env*` files
// + process env (and finally the container's own env when a
// ContainerRef is set).
type MysqlConn struct {
	// Hostname or IP the daemon dials. Defaults to `127.0.0.1`.
	// Ignored when `container` or `compose_service` is set and the
	// engine socket is reachable — the container's published port or
	// network IP is used instead.
	Host string `yaml:"host,omitempty"`

	// TCP port. Defaults to 3306. Same container-rewriting rules as
	// `host`.
	Port uint16 `yaml:"port,omitempty"`

	// Database user. Required. Should have privileges to
	// CREATE/DROP databases (for clones).
	User string `yaml:"user"`

	// Password is either a literal value or a `$NAME` / `${NAME}`
	// reference to an env var. Refs are resolved from
	// `env_sources:` files + the process env + (last resort) the
	// container's own env vars when a ContainerRef is set.
	//
	// Use a ref in any setup beyond local dev — embedding a literal
	// password in committed YAML is a security anti-pattern.
	Password string `yaml:"password,omitempty"`

	// Maximum open connections in the daemon's pool to this server.
	// Defaults to 8 when the connection is auto-resolved from env; if
	// you configure the connection explicitly and omit this, the Go
	// sql driver's own pooling default applies. Raise only if the
	// server is provisioned for it (max_connections raised, etc.).
	PoolMax uint32 `yaml:"pool_max,omitempty"`

	// Character set for CREATE DATABASE (clones, snapshots,
	// templates). Defaults to utf8mb4. Set this + collation together
	// when your production/CI server uses different conventions
	// (e.g. MySQL 8's utf8mb4_0900_ai_ci) — provisioning clones with
	// a collation that differs from the app's real server causes
	// subtle comparison and ordering divergences.
	Charset string `yaml:"charset,omitempty"`

	// Collation for CREATE DATABASE. Defaults to utf8mb4_unicode_ci
	// (the pre-8.0 compatible choice). Must be valid for the chosen
	// charset on the target server.
	Collation string `yaml:"collation,omitempty"`

	ContainerRef `yaml:",inline"`
}

// UnmarshalYAML accepts either a bare DSN string
// (`mysql://user:pass@host:port/db`) or the structured object.
// DSN form is for the common dev case where one URL captures
// everything. Use the structured form when you need fine-grained
// fields like `container`, `pool_max`, or container refs.
//
// DSN trade-offs:
//   - Password is embedded in the URL — fine for dev, never for prod.
//     For prod use `password: $ENVNAME` in the structured form.
//   - Container/compose refs aren't expressible in a single URL —
//     drop down to the structured form when you need them.
func (c *MysqlConn) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		return parseMysqlDSN(node.Value, c)
	}
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("mysql connection (line %d): want a DSN string or mapping", node.Line)
	}
	return node.Decode((*plainMysqlConn)(c))
}

type plainMysqlConn MysqlConn

func (*MysqlConn) walkKeys(w *keyWalker, node *yaml.Node, at keyPath) {
	walkMapping[plainMysqlConn](w, node, at)
}

// JSONSchema for MysqlConn: scalar DSN OR full structured object.
// sqlConnStructSchema reflects the structured-object form shared by the
// MySQL and Postgres connection types — they carry the identical field
// set, so the schema is generated once here. MySQL extras (charset,
// collation) are layered on by mysqlStructSchema.
func sqlConnStructSchema() *jsonschema.Schema {
	r := &jsonschema.Reflector{Anonymous: true, ExpandedStruct: true, FieldNameTag: "yaml"}
	return r.Reflect(&struct {
		Host         string       `yaml:"host,omitempty"`
		Port         uint16       `yaml:"port,omitempty"`
		User         string       `yaml:"user"`
		Password     string       `yaml:"password,omitempty"`
		PoolMax      uint32       `yaml:"pool_max,omitempty"`
		ContainerRef ContainerRef `yaml:",inline"`
	}{})
}

// mysqlStructSchema is sqlConnStructSchema plus the MySQL-only
// CREATE DATABASE knobs (charset, collation) — Postgres has no
// equivalent, so the shared form stays untouched.
func mysqlStructSchema() *jsonschema.Schema {
	r := &jsonschema.Reflector{Anonymous: true, ExpandedStruct: true, FieldNameTag: "yaml"}
	return r.Reflect(&struct {
		Host         string       `yaml:"host,omitempty"`
		Port         uint16       `yaml:"port,omitempty"`
		User         string       `yaml:"user"`
		Password     string       `yaml:"password,omitempty"`
		PoolMax      uint32       `yaml:"pool_max,omitempty"`
		Charset      string       `yaml:"charset,omitempty"`
		Collation    string       `yaml:"collation,omitempty"`
		ContainerRef ContainerRef `yaml:",inline"`
	}{})
}

// dsnOrStructSchema wraps the shared structured form in a OneOf with the
// bare-DSN string alternative. `dsnDesc` documents the string form;
// `desc` is the overall connection description. `structSchema` allows
// engines with extra fields (MySQL) to swap in their own structured form.
func dsnOrStructSchema(dsnDesc, desc string, structSchema *jsonschema.Schema) *jsonschema.Schema {
	if structSchema == nil {
		structSchema = sqlConnStructSchema()
	}
	return &jsonschema.Schema{
		OneOf: []*jsonschema.Schema{
			{Type: "string", Description: dsnDesc},
			structSchema,
		},
		Description: desc,
	}
}

func (MysqlConn) JSONSchema() *jsonschema.Schema {
	return dsnOrStructSchema(
		"DSN: `mysql://user:pass@host:port/dbname`. Equivalent to the structured form below.",
		"MySQL connection — bare DSN string OR structured object.",
		mysqlStructSchema(),
	)
}

// dsnParts holds the fields parsed from a URL-style DSN. The has* flags
// preserve the "field was present in the DSN" distinction so the caller
// only overwrites its struct's defaults for values the DSN actually
// specified (a bare `user@host` must not blank an existing password).
type dsnParts struct {
	host        string
	port        uint16
	hasPort     bool
	user        string
	hasUser     bool
	password    string
	hasPassword bool
}

// parseConnDSN parses host/port/user/password from a URL-style DSN,
// validating the scheme against `schemes`. `label` prefixes error
// messages; `schemeHint` is the human-readable accepted-scheme string in
// the scheme error. Shared by the mysql and postgres DSN parsers.
func parseConnDSN(dsn, label, schemeHint string, schemes ...string) (dsnParts, error) {
	var p dsnParts
	u, err := url.Parse(dsn)
	if err != nil {
		return p, fmt.Errorf("parse %s DSN: %w", label, err)
	}
	if !slices.Contains(schemes, u.Scheme) {
		return p, fmt.Errorf("%s DSN: scheme must be %s, got %q", label, schemeHint, u.Scheme)
	}
	p.host = u.Hostname()
	if ps := u.Port(); ps != "" {
		n, err := strconv.Atoi(ps)
		if err != nil {
			return p, fmt.Errorf("%s DSN port: %w", label, err)
		}
		if n < 0 || n > 65535 {
			return p, fmt.Errorf("%s DSN port out of range: %d", label, n)
		}
		p.port = uint16(n)
		p.hasPort = true
	}
	if u.User != nil {
		p.hasUser = true
		p.user = u.User.Username()
		if pw, ok := u.User.Password(); ok {
			p.password = pw
			p.hasPassword = true
		}
	}
	return p, nil
}

// applyDSNParts writes the parsed DSN fields into a connection struct's
// host/port/user/password, only for fields the DSN actually specified.
func applyDSNParts(p dsnParts, host *string, port *uint16, user, password *string) {
	*host = p.host
	if p.hasPort {
		*port = p.port
	}
	if p.hasUser {
		*user = p.user
		if p.hasPassword {
			*password = p.password
		}
	}
}

func parseMysqlDSN(dsn string, cfg *MysqlConn) error {
	p, err := parseConnDSN(dsn, "mysql", "mysql(:|maria:)//", "mysql", "mariadb")
	if err != nil {
		return err
	}
	applyDSNParts(p, &cfg.Host, &cfg.Port, &cfg.User, &cfg.Password)
	return nil
}

// PostgresConn — same shape as MysqlConn.
type PostgresConn struct {
	// Hostname or IP. Defaults to `127.0.0.1`. ContainerRef overrides
	// it at dial time when set.
	Host string `yaml:"host,omitempty"`

	// TCP port. Defaults to 5432.
	Port uint16 `yaml:"port,omitempty"`

	// Database role. Required. Needs the CREATEDB privilege to clone
	// databases (clones issue `CREATE DATABASE … TEMPLATE`).
	User string `yaml:"user"`

	// Password is either a literal value or a `$NAME` / `${NAME}`
	// env-var reference. See MysqlConn.Password for the resolution
	// order and the security warning about literals.
	Password string `yaml:"password,omitempty"`

	// Maximum open connections in the daemon's pool.
	PoolMax      uint32 `yaml:"pool_max,omitempty"`
	ContainerRef `       yaml:",inline"`
}

// UnmarshalYAML accepts either a bare DSN string
// (`postgres://user:pass@host:port/db`) or the structured object.
// Mirrors MysqlConn — see its doc-comment for the trade-offs.
func (c *PostgresConn) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		return parsePostgresDSN(node.Value, c)
	}
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("postgres connection (line %d): want a DSN string or mapping", node.Line)
	}
	return node.Decode((*plainPostgresConn)(c))
}

type plainPostgresConn PostgresConn

func (*PostgresConn) walkKeys(w *keyWalker, node *yaml.Node, at keyPath) {
	walkMapping[plainPostgresConn](w, node, at)
}

// JSONSchema for PostgresConn: scalar DSN OR full structured object.
func (PostgresConn) JSONSchema() *jsonschema.Schema {
	return dsnOrStructSchema(
		"DSN: `postgres://user:pass@host:port/dbname?sslmode=disable`. Equivalent to the structured form below.",
		"Postgres connection — bare DSN string OR structured object.",
		nil,
	)
}

// parsePostgresDSN fills cfg from a URL-form DSN.
func parsePostgresDSN(dsn string, cfg *PostgresConn) error {
	p, err := parseConnDSN(dsn, "postgres", "postgres(ql)://", "postgres", "postgresql")
	if err != nil {
		return err
	}
	applyDSNParts(p, &cfg.Host, &cfg.Port, &cfg.User, &cfg.Password)
	return nil
}

// MongoConn — `mongodb://…` URI. When a ContainerRef is set, the
// URI's host/port are rewritten at dial time.
type MongoConn struct {
	// MongoDB connection URI (`mongodb://[user:pass@]host:port/[...]`).
	// Required. Literal or a whole-field `$NAME` / `${NAME}` env-var
	// ref. When a ContainerRef is set, host/port are rewritten
	// at dial time using the container's published mapping or IP.
	URI string `yaml:"uri"`

	// Maximum open connections in the driver's pool (maxPoolSize).
	// Defaults to the driver's own default when unset. Same knob as
	// the SQL engines' pool_max.
	PoolMax      uint32 `yaml:"pool_max,omitempty"`
	ContainerRef `       yaml:",inline"`
}

func (c *MongoConn) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		c.URI = node.Value
		return nil
	}
	return node.Decode((*plainMongoConn)(c))
}

type plainMongoConn MongoConn

func (*MongoConn) walkKeys(w *keyWalker, node *yaml.Node, at keyPath) {
	walkMapping[plainMongoConn](w, node, at)
}

func (MongoConn) JSONSchema() *jsonschema.Schema { return uriOrMap("mongodb", "uri") }

// RedisConn — `redis://…` URL. Same ContainerRef semantics as MongoConn.
type RedisConn struct {
	// Redis connection URL (`redis://[:pass@]host:port[/db]`).
	// Required. Literal or a whole-field `$NAME` / `${NAME}` env-var
	// ref. ContainerRef rewrites host/port at dial time.
	URL string `yaml:"url"`

	// Maximum connections in the driver's pool (PoolSize). Defaults to
	// the driver's own default when unset. Same knob as the SQL
	// engines' pool_max.
	PoolMax uint32 `yaml:"pool_max,omitempty"`

	// Lower bound of the logical-DB window the per-worktree
	// `{slug_redis_queue}` / `{slug_redis_cache}` tokens map into. Default
	// 6. Lower this (together with db_max) for hosted Redis tiers or
	// proxies that expose fewer than 16 logical DBs. Values outside
	// 0..15 are rejected at load.
	DBMin *int `yaml:"db_min,omitempty"`

	// Upper bound of the logical-DB window. Default 15.
	DBMax *int `yaml:"db_max,omitempty"`

	ContainerRef `yaml:",inline"`
}

func (c *RedisConn) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		c.URL = node.Value
		return nil
	}
	return node.Decode((*plainRedisConn)(c))
}

type plainRedisConn RedisConn

func (*RedisConn) walkKeys(w *keyWalker, node *yaml.Node, at keyPath) {
	walkMapping[plainRedisConn](w, node, at)
}

// validate checks the db window: bounds must land inside Redis's
// logical-DB space (0..15) and min must not exceed max. Shadows the
// promoted ContainerRef.validate so the ContainerRef check still runs.
func (c *RedisConn) validate(path string) error {
	err := c.ContainerRef.validate(path)
	if err != nil {
		return err
	}
	if _, err := c.DBRange(); err != nil {
		return fmt.Errorf("%s: db_min/db_max: %w", path, err)
	}
	return nil
}

// DBRange resolves the window the slug → redis-index derivation maps
// into, with the slug package's default bounds for unset db_min /
// db_max.
func (c *RedisConn) DBRange() (slug.RedisDBRange, error) {
	lo, hi := slug.DefaultRedisDBMin, slug.DefaultRedisDBMax
	if c.DBMin != nil {
		lo = *c.DBMin
	}
	if c.DBMax != nil {
		hi = *c.DBMax
	}
	return slug.NewRedisDBRange(lo, hi)
}

// RedisDBRange is the window `{slug_redis_queue}` / `{slug_redis_cache}`
// render into for this config: connections.redis db_min/db_max as
// resolved at load, or the default window.
func (c *Config) RedisDBRange() slug.RedisDBRange { return c.redisDBRange }

func resolveRedisDBRange(redis *RedisConn) (slug.RedisDBRange, error) {
	if redis == nil {
		return slug.DefaultRedisDBRange(), nil
	}
	return redis.DBRange()
}

func (RedisConn) JSONSchema() *jsonschema.Schema {
	s := uriOrMap("redis", "url")
	// Layer the redis-only db-window knobs into the structured branch.
	for _, sch := range s.OneOf {
		if sch.Type == "object" && sch.Properties != nil {
			for _, field := range []string{"db_min", "db_max"} {
				sch.Properties.Set(field, &jsonschema.Schema{
					Type:        "integer",
					Minimum:     json.Number("0"),
					Maximum:     json.Number("15"),
					Description: "Bound of the logical-DB window the {slug_redis_queue}/{slug_redis_cache} tokens map into (default window 6..15). Lower for hosted Redis tiers exposing fewer than 16 DBs.",
				})
			}
		}
	}
	return s
}

// EsConn — Elasticsearch / OpenSearch HTTP URL. Same ContainerRef
// semantics as MongoConn.
type EsConn struct {
	// Elasticsearch / OpenSearch HTTP URL
	// (`http://host:9200` or `https://...`). Required. Literal or a
	// whole-field `$NAME` / `${NAME}` env-var ref.
	// ContainerRef rewrites host/port at dial time.
	URL string `yaml:"url"`

	// Maximum simultaneous HTTP connections to the cluster
	// (http.Transport.MaxConnsPerHost). Defaults to the Go HTTP
	// default when unset. Same knob as the SQL engines' pool_max.
	PoolMax      uint32 `yaml:"pool_max,omitempty"`
	ContainerRef `       yaml:",inline"`
}

func (c *EsConn) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		c.URL = node.Value
		return nil
	}
	return node.Decode((*plainEsConn)(c))
}

type plainEsConn EsConn

func (*EsConn) walkKeys(w *keyWalker, node *yaml.Node, at keyPath) {
	walkMapping[plainEsConn](w, node, at)
}

func (EsConn) JSONSchema() *jsonschema.Schema { return uriOrMap("elasticsearch", "url") }

// S3Conn — connection to an S3-compatible object store. Covers AWS
// S3, MinIO, RustFS, Garage, Ceph RGW, Backblaze B2, Cloudflare R2,
// and any service that speaks the S3 API.
//
// `Endpoint` is the base URL the SDK dials (e.g. `http://localhost:9000`
// for a local MinIO/RustFS/Garage; leave empty for AWS S3 — the SDK picks the
// regional endpoint). When a ContainerRef is set, host/port in the
// endpoint URL are rewritten at dial time using the container's
// published port (or bridge IP), and empty `AccessKey` / `SecretKey`
// are read from the container's env (MINIO_ROOT_USER/PASSWORD,
// MINIO_ACCESS_KEY/SECRET_KEY, RUSTFS_ACCESS_KEY/SECRET_KEY,
// AWS_ACCESS_KEY_ID/SECRET_ACCESS_KEY).
//
// `UsePathStyle` toggles path-style addressing (`endpoint/bucket/key`)
// vs virtual-host-style (`bucket.endpoint/key`). MinIO, RustFS and
// Garage require path-style; AWS S3 supports either but virtual-host is the
// default. Set true for any non-AWS endpoint.
//
// Every string field (`Endpoint`, `Region`, `AccessKey`, `SecretKey`)
// accepts either a literal or a `$NAME` / `${NAME}` env-var ref (same
// resolution chain as MysqlConn.Password — resolved from the repo's
// `env_sources` files).
type S3Conn struct {
	// Endpoint URL the SDK dials (e.g. `http://localhost:9000`). Leave
	// empty to use the AWS-SDK default endpoint for `Region`. Literal
	// or `$NAME` / `${NAME}` env-var ref.
	Endpoint string `yaml:"endpoint,omitempty"`

	// Region. Defaults to `us-east-1` (the AWS-SDK default that MinIO,
	// RustFS and Garage also accept). Required for AWS S3 outside us-east-1.
	// Literal or `$NAME` / `${NAME}` env-var ref.
	Region string `yaml:"region,omitempty"`

	// Access key id. Literal or `$NAME` / `${NAME}` env-var ref.
	AccessKey string `yaml:"access_key,omitempty"`

	// Secret access key. Literal or `$NAME` / `${NAME}` env-var ref.
	SecretKey string `yaml:"secret_key,omitempty"`

	// Use path-style addressing (`endpoint/bucket/key`). Required for
	// MinIO, RustFS and Garage; optional for AWS S3.
	UsePathStyle bool `yaml:"use_path_style,omitempty"`

	ContainerRef `yaml:",inline"`
}

func (c *S3Conn) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("s3 connection (line %d): want a mapping", node.Line)
	}
	return node.Decode((*plainS3Conn)(c))
}

type plainS3Conn S3Conn

func (*S3Conn) walkKeys(w *keyWalker, node *yaml.Node, at keyPath) {
	walkMapping[plainS3Conn](w, node, at)
}

func (S3Conn) JSONSchema() *jsonschema.Schema {
	r := &jsonschema.Reflector{Anonymous: true, ExpandedStruct: true, FieldNameTag: "yaml"}
	return r.Reflect(&struct {
		Endpoint     string       `yaml:"endpoint,omitempty"`
		Region       string       `yaml:"region,omitempty"`
		AccessKey    string       `yaml:"access_key,omitempty"`
		SecretKey    string       `yaml:"secret_key,omitempty"`
		UsePathStyle bool         `yaml:"use_path_style,omitempty"`
		ContainerRef ContainerRef `yaml:",inline"`
	}{})
}

// uriOrMap builds a polymorphic schema for the Mongo/Redis/ES
// connection blocks: scalar URI string OR a structured object that
// pairs the URI field with the embedded ContainerRef.
func uriOrMap(engine, urlField string) *jsonschema.Schema {
	objProps := orderedmap.New[string, *jsonschema.Schema]()
	objProps.Set(urlField, &jsonschema.Schema{Type: "string"})
	objProps.Set(
		"pool_max",
		&jsonschema.Schema{
			Type:        "integer",
			Minimum:     json.Number("0"),
			Description: "Max connections in the driver's pool. Optional override; unset lets the driver default + the server-aware clone fanout govern concurrency.",
		},
	)
	objProps.Set("container", &jsonschema.Schema{Type: "string"})
	objProps.Set("compose_service", &jsonschema.Schema{Type: "string"})
	objProps.Set("compose_project", &jsonschema.Schema{Type: "string"})
	objProps.Set("container_engine", &jsonschema.Schema{Type: "string"})
	objProps.Set("container_network", &jsonschema.Schema{Type: "string"})
	return &jsonschema.Schema{
		OneOf: []*jsonschema.Schema{
			{Type: "string", Description: "Bare URL/URI. Equivalent to `{" + urlField + ": <this string>}`."},
			{Type: "object", Properties: objProps, Required: []string{urlField}, AdditionalProperties: jsonschema.FalseSchema},
		},
		Description: engine + " connection — bare URL string OR structured object.",
	}
}

// SnapshotsConfig — `snapshots:` block. Carries the retention /
// eviction policies for cached engine templates. Snapshot state
// lives entirely in SQLite + the engines themselves (template DBs);
// no on-disk cache directory needs configuring.
//
// `CapPerRepo` is the hard cap that triggers eviction on every
// `RecordSnapshot`. LRU rows above the cap are dropped immediately
// (in a background goroutine) so a busy worktree workflow never
// accumulates unbounded cached templates per repo.
//
// `KeepPerSource`, `MaxAgeDays`, `MaxTotalGb`, `GcIntervalMinutes`
// drive the periodic daemon-side sweep; they're not consulted by
// the inline-on-write eviction path.
type SnapshotsConfig struct {
	// Hard cap on cached snapshots per repository. Eviction runs
	// inline on every `RecordSnapshot`: rows above the cap (LRU
	// order) are dropped immediately in a background goroutine.
	// Default 8 when unset. Set to 0 to disable the inline cap (rely
	// on the periodic sweep only).
	CapPerRepo *uint32 `yaml:"cap_per_repo,omitempty"`

	// Periodic-sweep policy: keep at most N snapshots per `source`
	// (a stable key derived from migration content). Default 500.
	KeepPerSource uint32 `yaml:"keep_per_source,omitempty"`

	// Periodic-sweep policy: drop snapshots older than N days.
	// Default 30.
	MaxAgeDays uint32 `yaml:"max_age_days,omitempty"`

	// Periodic-sweep policy: drop oldest snapshots once the cache
	// dir exceeds N gigabytes on disk. Default 50.
	MaxTotalGb uint32 `yaml:"max_total_gb,omitempty"`

	// Cadence (minutes) of the daemon's periodic snapshot-sweep
	// goroutine. Default 60.
	GcIntervalMinutes uint32 `yaml:"gc_interval_minutes,omitempty"`
}

const DefaultSnapshotCapPerRepo uint32 = 8

func (c SnapshotsConfig) ResolvedCapPerRepo() uint32 {
	if c.CapPerRepo == nil {
		return DefaultSnapshotCapPerRepo
	}
	return *c.CapPerRepo
}

// PortSpec — one entry in the top-level `ports:` block. Declares the
// inclusive `[min, max]` TCP port range treeman will allocate from
// when assigning this slot to a new worktree, and optionally the
// fixed port the main worktree uses. Treeman picks the first free
// port in the range that is both (a) not bound by an active TCP
// listener on `127.0.0.1` and (b) not already recorded in the
// `worktree_ports` table for another live worktree. Main ports are
// used as declared and need not be free when recorded.
//
// YAML shape:
//
//	ports:
//	  octane:
//	    range: [8000, 8999]
//	    main: 8000
//	  webpack:
//	    range: [3000, 3999]
//
// or the shorthand form:
//
//	ports:
//	  reverb: [6001, 6999]
type PortSpec struct {
	// Range is the inclusive [min, max] port range. Min and max must
	// satisfy 1 ≤ min ≤ max ≤ 65535. Required.
	Range PortRange `yaml:"range"`

	// Main is the fixed port the main worktree uses for this slot. It
	// must be outside Range and unique across slots.
	Main uint16 `yaml:"main,omitempty"`
}

// PortRange is an inclusive `[min, max]` port range.
type PortRange struct {
	Min uint16
	Max uint16
}

// UnmarshalYAML accepts either the structured `{range: [min, max], main: port}`
// form or the shorthand `[min, max]` two-element sequence.
func (p *PortSpec) UnmarshalYAML(node *yaml.Node) error {
	switch node.Kind {
	case yaml.SequenceNode:
		return p.Range.UnmarshalYAML(node)
	case yaml.MappingNode:
		if err := node.Decode((*plainPortSpec)(p)); err != nil {
			return err
		}
		for key := range mappingPairs(node) {
			if key.Value == "main" && p.Main == 0 {
				return fmt.Errorf("port spec (line %d): main must be a non-zero port", key.Line)
			}
		}
		return nil
	default:
		return fmt.Errorf("port spec (line %d): want a mapping or [min, max] sequence", node.Line)
	}
}

type plainPortSpec PortSpec

func (*PortSpec) walkKeys(w *keyWalker, node *yaml.Node, at keyPath) {
	walkMapping[plainPortSpec](w, node, at)
}

// UnmarshalYAML accepts a `[min, max]` two-element sequence.
func (r *PortRange) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.SequenceNode || len(node.Content) != 2 {
		return fmt.Errorf("port range (line %d): want a [min, max] two-element sequence", node.Line)
	}
	var nums [2]uint16
	for i, child := range node.Content {
		if child.Kind != yaml.ScalarNode {
			return fmt.Errorf("port range (line %d): entries must be integers", child.Line)
		}
		n, err := strconv.ParseUint(child.Value, 10, 16)
		if err != nil {
			return fmt.Errorf("port range (line %d): %q: %w", child.Line, child.Value, err)
		}
		nums[i] = uint16(n)
	}
	r.Min, r.Max = nums[0], nums[1]
	return nil
}

// JSONSchema documents the shorthand-or-mapping shape.
func (PortSpec) JSONSchema() *jsonschema.Schema {
	rangeSchema := &jsonschema.Schema{
		Type:        "array",
		Items:       &jsonschema.Schema{Type: "integer", Minimum: json.Number("1"), Maximum: json.Number("65535")},
		MinItems:    new(uint64(2)),
		MaxItems:    new(uint64(2)),
		Description: "Inclusive [min, max] TCP port range.",
	}
	props := orderedmap.New[string, *jsonschema.Schema]()
	props.Set("range", rangeSchema)
	props.Set("main", &jsonschema.Schema{
		Type:        "integer",
		Minimum:     json.Number("1"),
		Maximum:     json.Number("65535"),
		Description: "Fixed TCP port for the main worktree; must be outside range and unique across slots.",
	})
	return &jsonschema.Schema{
		OneOf: []*jsonschema.Schema{
			rangeSchema,
			{
				Type:                 "object",
				Properties:           props,
				Required:             []string{"range"},
				AdditionalProperties: jsonschema.FalseSchema,
				Description:          "Structured port-spec mapping.",
			},
		},
		Description: "Per-worktree port slot: an inclusive [min, max] range and an optional fixed main worktree port. Shorthand `[min, max]` is accepted; the long form is `{range: [min, max], main: port}`.",
	}
}

// WorktreesConfig — `worktrees:` block.
type WorktreesConfig struct {
	// Path (relative to the main worktree) where new worktrees are
	// created. Defaults to `.worktrees`. Override with e.g.
	// `../foo-worktrees` for the sibling-dir convention.
	Root string `yaml:"root,omitempty"`

	// When a new worktree runs its setup (setup steps, engine prepare,
	// ready hooks). `on-use` (the default) leaves a new worktree
	// dormant, with only its checkout, files, ports and patches, until
	// its setup is asked for.
	// `on-create` runs setup as soon as the worktree is created.
	Setup SetupMode `yaml:"setup,omitempty" jsonschema:"enum=on-use,enum=on-create,default=on-use"`
}

// SetupMode selects when a new worktree runs its setup.
type SetupMode string

const (
	SetupOnUse    SetupMode = "on-use"
	SetupOnCreate SetupMode = "on-create"
)

// UnmarshalYAML accepts `on-use` or `on-create` and rejects anything
// else, so a typo fails the config load instead of silently leaving
// every new worktree dormant.
func (m *SetupMode) UnmarshalYAML(node *yaml.Node) error {
	switch mode := SetupMode(node.Value); mode {
	case SetupOnUse, SetupOnCreate:
		*m = mode
	default:
		return fmt.Errorf("worktrees.setup (line %d): want %q or %q, got %q",
			node.Line, SetupOnUse, SetupOnCreate, node.Value)
	}
	return nil
}

// FileMode is what treeman does to one path in a new worktree: link
// it from the main worktree, copy it from the main worktree, or patch
// it in place with per-worktree values.
type FileMode string

const (
	FileLink  FileMode = "link"
	FileCopy  FileMode = "copy"
	FilePatch FileMode = "patch"
)

// FileRule is the value of one `files:` entry. It is the bare string
// `link` or `copy`, or a mapping with `copy` (bool, default false),
// `format` (driver; default from the extension) and `set` (key path →
// template). A mapping with `copy: true` copies from the main worktree
// and then patches the copy; `set` alone patches a tracked file through
// git's clean/smudge filter. A mapping needs `copy: true` or a non-empty
// `set`; `set` needs a literal path, not a glob.
//
// Values in `set:` accept `{slug}`, `{slug_dash}`, `{slug_redis_queue}`,
// `{slug_redis_cache}`, `{port.<slot>}`, `{store.<id>.name}`, and
// `{store.<id>.host}` / `{store.<id>.port}`. Validated at config-load
// time — unknown keys fail loud.
//
// The driver is picked from `format:` when set, otherwise auto-
// detected from the file extension:
//
//	dotenv  — `.env`, `.env.*`
//	phpunit — `.xml`, `.xml.dist` (phpunit.xml `<env>` blocks)
//	yaml    — `.yaml`, `.yml`
//	json    — `.json`
//	toml    — `.toml`
//	ini     — `.ini`, `.cfg`
//
// Path syntax inside `set:` is uniform across drivers:
//
//	dotenv / phpunit  — flat key (e.g. `DB_DATABASE`)
//	ini               — `section.key` (top-level keys allowed too)
//	yaml / json / toml — dotted path, optionally with `[N]` indices
//	                    (e.g. `services[0].host`)
//
// Each patched file is wired through git's clean/smudge filter so
// the rewrite is hidden from `git status` while still letting
// `git pull` / `git checkout` overwrite the file on incoming
// changes — the daemon's HEAD watcher (or the smudge filter itself)
// re-applies the patch after. The file must be tracked by git for
// the filter to engage; gitignored files are patched in-place
// without any git interaction.
//
// Tools that do not run git filters (libgit2, and through it Nix)
// must still see a patched file as modified, or Nix caches the
// patched content under the commit and other worktrees at that
// commit fail with a narHash mismatch. treeman therefore sets
// `core.checkStat=minimal` in the repository and moves each patched
// file to a fresh inode after staging: git compares only mtime and
// size and keeps the file clean, while libgit2 compares the inode,
// rehashes the file and reports the tree dirty. Nix warns that the
// tree is dirty in patched worktrees, and libgit2-based git clients
// list patched files as modified.
type FileRule struct {
	// Mode is link, copy, or patch.
	Mode FileMode

	// Format is the rewrite driver. Optional — leave unset to
	// auto-detect from the file extension. Explicit when the extension
	// is ambiguous (e.g. `phpunit` for a `.xml` that isn't standard XML).
	Format string

	// Set is the key path → value-template map. Path syntax depends on
	// the driver (see the type doc-comment).
	Set map[string]string
}

// plainFileRule is the mapping form of FileRule.
type plainFileRule struct {
	Copy   bool              `yaml:"copy,omitempty"`
	Format string            `yaml:"format,omitempty" jsonschema:"enum=dotenv,enum=phpunit,enum=yaml,enum=json,enum=toml,enum=ini"`
	Set    map[string]string `yaml:"set,omitempty"`
}

// UnmarshalYAML accepts the bare strings `link` and `copy`, or a
// `{copy, format, set}` mapping.
func (r *FileRule) UnmarshalYAML(node *yaml.Node) error {
	switch node.Kind {
	case yaml.ScalarNode:
		switch mode := FileMode(node.Value); mode {
		case FileLink, FileCopy:
			r.Mode = mode
			return nil
		default:
			return fmt.Errorf("files (line %d): want %q, %q, or a mapping with copy/set, got %q",
				node.Line, FileLink, FileCopy, node.Value)
		}
	case yaml.MappingNode:
		var p plainFileRule
		if err := node.Decode(&p); err != nil {
			return err
		}
		if !p.Copy && len(p.Set) == 0 {
			return fmt.Errorf("files (line %d): a mapping needs copy: true or a non-empty set", node.Line)
		}
		if len(p.Set) == 0 && p.Format != "" {
			return fmt.Errorf("files (line %d): format needs set", node.Line)
		}
		r.Format = p.Format
		r.Set = p.Set
		if p.Copy {
			r.Mode = FileCopy
		} else {
			r.Mode = FilePatch
		}
		return nil
	default:
		return fmt.Errorf("files (line %d): want %q, %q, or a mapping with copy/set", node.Line, FileLink, FileCopy)
	}
}

func (*FileRule) walkKeys(w *keyWalker, node *yaml.Node, at keyPath) {
	walkMapping[plainFileRule](w, node, at)
}

// MarshalYAML emits the same value shape the rule is written in: the
// bare strings `link` and `copy`, or the `{copy, format, set}` mapping.
func (r FileRule) MarshalYAML() (any, error) {
	if (r.Mode == FileLink || r.Mode == FileCopy) && len(r.Set) == 0 && r.Format == "" {
		return string(r.Mode), nil
	}
	return plainFileRule{
		Copy:   r.Mode == FileCopy,
		Format: r.Format,
		Set:    r.Set,
	}, nil
}

// JSONSchema documents the bare-string-or-mapping shape.
func (FileRule) JSONSchema() *jsonschema.Schema {
	props := orderedmap.New[string, *jsonschema.Schema]()
	props.Set("copy", &jsonschema.Schema{
		Type:        "boolean",
		Default:     false,
		Description: "Copy the path from the main worktree before applying set.",
	})
	props.Set("format", &jsonschema.Schema{
		Type:        "string",
		Enum:        []any{"dotenv", "phpunit", "yaml", "json", "toml", "ini"},
		Description: "Rewrite driver. Omit to auto-detect from the file extension.",
	})
	props.Set("set", &jsonschema.Schema{
		Type:                 "object",
		AdditionalProperties: &jsonschema.Schema{Type: "string"},
		Description:          "Key path → template of the per-worktree values to rewrite. Needs a literal path, not a glob.",
	})
	return &jsonschema.Schema{
		OneOf: []*jsonschema.Schema{
			{
				Type:        "string",
				Enum:        []any{string(FileLink), string(FileCopy)},
				Description: "Symlink (`link`) or copy (`copy`) from the main worktree. The key may be a glob.",
			},
			{
				Type:                 "object",
				Properties:           props,
				AdditionalProperties: jsonschema.FalseSchema,
				Description:          "Mapping: `copy: true` and/or `set:`, with an optional `format:`. A mapping needs copy: true or a non-empty set.",
			},
		},
		Description: "What treeman does to this path in a new worktree: `link`, `copy`, or a mapping with copy/format/set.",
	}
}

// HooksConfig — `hooks:` block. A flat set of event-keyed action
// lists. Each key's value is a list of Actions that fire when that
// event happens. Actions in the same list run in parallel; the key
// itself names the event, so there's no separate `when:` field
// anywhere.
//
// Events (all optional — omit any you don't need):
//
//   - ready — during `worktree create`, after engine prepare. Use
//     when actions need a populated database (cache warming, seed
//     verification). Setup steps (the `setup:` map) run before the
//     engine databases exist, so dependency installs belong there.
//   - checkout — fires when the HEAD watcher sees a branch switch
//     inside an existing worktree, as the last step of the finalize
//     that switch re-runs: after engine prepare has finished the
//     per-branch capture/restore and after ready, so its actions see
//     the new branch's restored data. A switch made while a finalize
//     runs fires it once the queued re-run completes; a re-run that
//     fails or is deferred by a merge/rebase in progress does not
//     fire it. A failing checkout action is recorded but does not
//     fail the finalize.
//   - delete — during `worktree delete`, in the checkout, before it
//     is removed and before any DB drop. Graceful shutdown: drain
//     queues, docker compose stop.
//   - deleted — after `worktree delete` has removed the checkout, once
//     the background engine cleanup has dropped the DBs. The checkout
//     is gone, so actions run with the repo root as cwd;
//     TREEMAN_WORKTREE and TREEMAN_SLUG still name the deleted
//     worktree. External notifications (Slack, CDN purge) that should
//     announce only once the data is gone. Both delete events undo
//     setup, so the delete of a dormant worktree (never set up) runs
//     neither.
//   - reset — during `treeman db reset` (CLI and the MCP db_reset
//     tool), after every reset per-branch namespace has been re-seeded
//     and after ready. The active namespace keeps its name across a
//     reset, so this is where caches keyed on the database name are
//     flushed.
//   - change — fires when any `stores.<id>.inputs[]` glob matches a
//     filesystem event. Each action can optionally `match: <label>` to
//     filter by the input entry's label.
//
// Daemon execution is always non-blocking from the CLI's
// perspective — each list of actions dispatches in parallel.
type HooksConfig struct {
	// OnReady — actions fire after setup steps and engine prepare complete.
	OnReady []Action `yaml:"ready,omitempty"`

	// OnCheckout — actions fire when the HEAD watcher detects a branch
	// switch inside an existing worktree, once the finalize that switch
	// re-runs has completed: the per-branch capture/restore is finished
	// and ready has run.
	OnCheckout []Action `yaml:"checkout,omitempty"`

	// OnDelete — actions fire in the checkout on delete, before it is
	// removed and before any DB drop.
	OnDelete []Action `yaml:"delete,omitempty"`

	// OnDeleted — actions fire on delete once the checkout is removed
	// and the background engine cleanup has dropped the DBs, with the
	// repo root as cwd.
	OnDeleted []Action `yaml:"deleted,omitempty"`

	// OnReset — actions fire after `treeman db reset` has re-seeded
	// every reset per-branch namespace and ready has run.
	OnReset []Action `yaml:"reset,omitempty"`

	// OnChange — actions fire when any `stores.<id>.inputs[]` glob
	// matches a filesystem event. Each action can optionally
	// `match: <label>` to fire only when the matched input entry
	// carries that label; actions without `match:` fire for every
	// input event (any engine, any label).
	//
	// The subprocess receives extra env vars naming the trigger:
	//   TREEMAN_WATCH_PATH   — absolute path that fired
	//   TREEMAN_WATCH_LABEL  — the label on the matched watch entry (or "")
	//   TREEMAN_WATCH_ENGINE — engine of the owning store (mysql, postgres, …)
	//   TREEMAN_WATCH_DB_NAME — rendered name of the owning store
	OnChange []FilteredAction `yaml:"change,omitempty"`
}

// SetupStep is one named step of the `setup:` map. Its shape is an
// Action: `run`, `cwd`, `continue_on_error` and the container keys,
// plus optional `inputs` and `outputs`.
// Steps run in parallel; commands inside a step run in sequence.
type SetupStep struct {
	Action `yaml:",inline"`

	// Inputs are globs relative to the worktree root whose contents
	// determine whether the step may be skipped. A step without inputs
	// always runs.
	Inputs []string `yaml:"inputs,omitempty"`

	// Outputs are paths relative to the worktree root that the step
	// produces. A step with inputs runs when any output is missing. A
	// due step whose outputs are all missing may seed them by reflink
	// from a sibling worktree before it runs, so outputs must be safe
	// to copy between worktrees and be reconciled by the step.
	Outputs []string `yaml:"outputs,omitempty"`
}

func (s *SetupStep) UnmarshalYAML(node *yaml.Node) error {
	decoded, err := decodeSetupStep("setup step", node)
	if err != nil {
		return err
	}
	*s = decoded
	return nil
}

// MarshalYAML writes the step as its action mapping plus inputs/outputs.
func (s SetupStep) MarshalYAML() (any, error) {
	return plainSetupStep{plainAction: plainAction(s.Action), Inputs: s.Inputs, Outputs: s.Outputs}, nil
}

// Action — one entry in a `hooks.<event>` list or one `setup:` step.
// Every action is a mapping; there are no shorthand forms.
//
//   - `run` is the work, as either a single shell string (one
//     command) or a list of shell strings (sequenced steps chained
//     with `&&`).
//   - `cwd` is the group-level working directory; all steps in the
//     action share it. Use multiple actions if you need different
//     cwds.
//   - `container` / `compose_service` (mutually exclusive) run the
//     action inside the named container. `compose_service` resolves
//     the running container via the standard compose labels; either
//     way each step is wrapped in `<container_engine> exec <id> sh -c`
//     and chained with `&&`. The container keys are the same
//     ContainerRef keys a connection block takes.
//
// Actions within one event's list run in parallel; steps within
// one action run sequentially.
type Action struct {
	// Run is the shell command(s) for this action. The YAML accepts
	// either a single string or a list of strings; either way the
	// in-memory form is the list. Required.
	Run []string `yaml:"run"`

	ContinueOnError bool `yaml:"continue_on_error,omitempty"`

	// Cwd is the working directory for every step in this action.
	// Relative paths resolve against the worktree root (host) or
	// against the container's WORKDIR (when wrapped). Optional.
	Cwd string `yaml:"cwd,omitempty"`

	// ContainerRef names the container every step is exec'd in.
	// Unset runs the steps on the host.
	ContainerRef `yaml:",inline"`
}

// JSONSchema describes the YAML shape — one map per action, with
// `run` accepting string OR []string.
func (Action) JSONSchema() *jsonschema.Schema {
	props := orderedmap.New[string, *jsonschema.Schema]()
	props.Set("run", runSchema("Shell work for this action. String = single step; list = sequenced steps chained with `&&`. Required."))
	props.Set("continue_on_error", &jsonschema.Schema{
		Type:        "boolean",
		Default:     false,
		Description: "Allow a non-zero command exit without aborting later lifecycle phases. Still waits for completion and records the failure. Rendering and launch errors remain fatal.",
	})
	props.Set("cwd", &jsonschema.Schema{
		Type:        "string",
		Description: "Working directory for every step in this action. Relative paths resolve against the worktree root (host) or container WORKDIR (when wrapped).",
	})
	props.Set("container", &jsonschema.Schema{
		Type:        "string",
		Description: "Container name or ID. When set, every step is wrapped in `<engine> exec`. Mutually exclusive with `compose_service`.",
	})
	props.Set("compose_service", &jsonschema.Schema{
		Type:        "string",
		Description: "Docker Compose service name. Resolves the container via compose labels and wraps every step in `<engine> exec`. Mutually exclusive with `container`.",
	})
	props.Set("compose_project", &jsonschema.Schema{
		Type:        "string",
		Description: "Docker Compose project name (`-p` flag). Defaults to $COMPOSE_PROJECT_NAME or parent dir name. Only meaningful with `compose_service`.",
	})
	props.Set("container_engine", &jsonschema.Schema{
		Type:        "string",
		Description: "Container engine binary used for the exec wrap: `docker` (default), `podman`, `nerdctl`, `finch`.",
	})
	props.Set("container_network", &jsonschema.Schema{
		Type:        "string",
		Description: "Docker network to prefer when the container is attached to several. Part of the container lookup key shared with connection blocks.",
	})
	return &jsonschema.Schema{
		Type:                 "object",
		Properties:           props,
		Required:             []string{"run"},
		AdditionalProperties: jsonschema.FalseSchema,
		Description:          "One action: a `run` (string or list of strings) plus optional cwd + container wrapping.",
	}
}

// plainAction is Action without its UnmarshalYAML, so the non-`run`
// keys decode through yaml.v3's own field rules.
type plainAction Action

// plainSetupStep is SetupStep without its UnmarshalYAML, so the keys
// other than `run` decode through yaml.v3's own field rules.
type plainSetupStep struct {
	plainAction `         yaml:",inline"`
	Inputs      []string `yaml:"inputs,omitempty"`
	Outputs     []string `yaml:"outputs,omitempty"`
}

// UnmarshalYAML decodes one action map. Accepts both `run: string`
// and `run: [string, ...]`.
func (a *Action) UnmarshalYAML(node *yaml.Node) error {
	decoded, err := decodeAction("action", node)
	if err != nil {
		return err
	}
	*a = decoded
	return nil
}

func decodeAction(owner string, node *yaml.Node) (Action, error) {
	run, rest, err := splitRun(owner, node)
	if err != nil {
		return Action{}, err
	}
	var decoded plainAction
	if err := rest.Decode(&decoded); err != nil {
		return Action{}, fmt.Errorf("%s (line %d): %w", owner, node.Line, err)
	}
	cmds, err := decodeRun(owner, run)
	if err != nil {
		return Action{}, err
	}
	decoded.Run = cmds
	if err := decoded.validate(fmt.Sprintf("%s (line %d)", owner, node.Line)); err != nil {
		return Action{}, err
	}
	return Action(decoded), nil
}

func decodeSetupStep(owner string, node *yaml.Node) (SetupStep, error) {
	run, rest, err := splitRun(owner, node)
	if err != nil {
		return SetupStep{}, err
	}
	var decoded plainSetupStep
	if err := rest.Decode(&decoded); err != nil {
		return SetupStep{}, fmt.Errorf("%s (line %d): %w", owner, node.Line, err)
	}
	cmds, err := decodeRun(owner, run)
	if err != nil {
		return SetupStep{}, err
	}
	decoded.Run = cmds
	if err := decoded.validate(fmt.Sprintf("%s (line %d)", owner, node.Line)); err != nil {
		return SetupStep{}, err
	}
	return SetupStep{Action: Action(decoded.plainAction), Inputs: decoded.Inputs, Outputs: decoded.Outputs}, nil
}

func splitRun(owner string, node *yaml.Node) (*yaml.Node, *yaml.Node, error) {
	if node.Kind != yaml.MappingNode {
		return nil, nil, fmt.Errorf(
			"%s (line %d): want a mapping; bare strings + list shorthands have been removed — wrap each action in `{ run: ... }`",
			owner, node.Line,
		)
	}
	var run *yaml.Node
	rest := *node
	rest.Content = make([]*yaml.Node, 0, len(node.Content))
	for key, value := range mappingPairs(node) {
		if key.Value == "run" {
			run = value
			continue
		}
		rest.Content = append(rest.Content, key, value)
	}
	if run == nil {
		return nil, nil, fmt.Errorf("%s (line %d): `run:` is required", owner, node.Line)
	}
	return run, &rest, nil
}

func (*Action) walkKeys(w *keyWalker, node *yaml.Node, at keyPath) {
	walkMapping[plainAction](w, node, at)
}

func (*SetupStep) walkKeys(w *keyWalker, node *yaml.Node, at keyPath) {
	walkMapping[plainSetupStep](w, node, at)
}

func (SetupStep) JSONSchema() *jsonschema.Schema {
	s := Action{}.JSONSchema()
	s.Properties.Set("inputs", &jsonschema.Schema{
		Type:        "array",
		Items:       &jsonschema.Schema{Type: "string"},
		Description: "Globs relative to the worktree root whose contents determine whether the step may be skipped. A step without inputs always runs.",
	})
	s.Properties.Set("outputs", &jsonschema.Schema{
		Type:        "array",
		Items:       &jsonschema.Schema{Type: "string"},
		Description: "Paths relative to the worktree root that the step produces. A step with inputs runs when any output is missing.",
	})
	s.Description = "One named setup step: a `run` (string or list of strings) plus optional cwd, container wrapping, inputs and outputs. Steps run in parallel; commands inside a step run in sequence."
	return s
}

func decodeRun(owner string, run *yaml.Node) ([]string, error) {
	switch run.Kind {
	case yaml.ScalarNode:
		return []string{run.Value}, nil
	case yaml.SequenceNode:
		cmds := make([]string, 0, len(run.Content))
		for _, child := range run.Content {
			if child.Kind != yaml.ScalarNode {
				return nil, fmt.Errorf("%s (line %d): every entry in `run:` must be a string", owner, child.Line)
			}
			cmds = append(cmds, child.Value)
		}
		return cmds, nil
	default:
		return nil, fmt.Errorf("%s (line %d): `run:` must be a string or list of strings", owner, run.Line)
	}
}

func runSchema(description string) *jsonschema.Schema {
	return &jsonschema.Schema{
		OneOf: []*jsonschema.Schema{
			{Type: "string", Description: "Single shell command executed via `sh -c`."},
			{Type: "array", Items: &jsonschema.Schema{Type: "string"}, Description: "Ordered list of shell commands chained with `&&`."},
		},
		Description: description,
	}
}

const MaxPrewarm uint32 = 16

func (StoreConfig) JSONSchemaExtend(s *jsonschema.Schema) {
	prewarm, ok := s.Properties.Get("prewarm")
	if !ok {
		panic("config: the StoreConfig schema has no prewarm property to bound")
	}
	prewarm.Maximum = json.Number(strconv.FormatUint(uint64(MaxPrewarm), 10))
}

// StoreConfig — one `stores:` entry. The `engine` discriminator
// gates which sub-fields are valid.
//
// `Fanout` is the optional override for the outer concurrency cap
// during clone restore + DropMatching. Leave unset (omitempty / 0)
// to use the safe per-engine default from internal/prepare. Raise
// only if the server is provisioned for it (max_connections raised,
// PG pg_database lock contention acceptable, etc.). On MySQL and
// Postgres the daemon also holds the restores of every worktree on one
// server to that cap together, so concurrent creates queue instead of
// multiplying it.
type StoreConfig struct {
	// Engine discriminator. Gates which connection block is dialed
	// and which sub-fields (dump, migrations, namespaces) are valid.
	// `postgresql` is an alias for `postgres`; `opensearch` is an
	// alias for `elasticsearch`; `valkey` and `dragonfly` are aliases
	// for `redis` (same wire protocol, same key-prefix scoping).
	// The rendered schema's enum is injected from engine.Known by
	// schema.Reflect, so the alias list lives in exactly one place.
	Engine string `yaml:"engine"`

	// Connection selects a named block from `connections.<family>`
	// (see ConnectionsConfig's named-blocks docs). Omitted means the
	// singular block — valid when the family declares one. Required
	// when the family declares ONLY named blocks, and always an error
	// when it names a block that doesn't exist. Two entries on one
	// family with different `connection:` values prepare on different
	// servers (monorepo services, app+reporting splits).
	Connection string `yaml:"connection,omitempty"`

	// Name is the template of the store's per-worktree namespace. The
	// engine decides what it names: a database (MySQL, Postgres,
	// MongoDB), a key prefix (Redis), an index prefix (Elasticsearch /
	// OpenSearch), a bucket (S3) or a file path relative to the
	// worktree (SQLite / DuckDB). Supports `{slug}`, `{slug_dash}`,
	// `{slug_redis_queue}` and `{slug_redis_cache}` (see the `template`
	// package). Example: `app_{slug}` → `app_feature-x`. Required, and
	// outside the file engines it must contain `{slug}` or
	// `{slug_dash}` so each worktree gets its own namespace. A
	// prefix-scoped engine's app must honour the prefix — Laravel's
	// `CACHE_PREFIX`, Rails `Rails.cache.options[:namespace]`, ioredis
	// `keyPrefix`, etc.
	Name string `yaml:"name"`

	// Main is the store's name in the main worktree (the repo root),
	// when `main_worktree.enabled` is set. Unset means the main
	// worktree renders Name against its own slug. Required, and
	// slug-free, for a `per: branch` store when the main worktree is
	// enabled: the main checkout's `.env` is not patched, so treeman
	// must swap the bare name the app already connects to.
	Main string `yaml:"main,omitempty"`

	// Per selects what one copy of the store belongs to. `worktree`
	// (default) gives every worktree its own namespace, rebuilt from
	// the cached template. `branch` turns the store into a
	// git-for-databases working copy: the app always talks to one
	// stable namespace per checkout, while treeman keeps a durable
	// per-branch copy of its contents and swaps them in and out as the
	// branch changes.
	//
	// With `per: branch` the active namespace is fixed per checkout,
	// so the app's connection string is patched once and never
	// churns: the main worktree uses `main`; a linked worktree renders
	// `name` against its branch-independent slug, so switching
	// branches inside the worktree doesn't rename its namespace.
	//
	// Lifecycle, driven by HEAD changes + create/delete:
	//   - create / first switch onto a branch → seed the active
	//     namespace from the branch's own durable copy (resume) or,
	//     failing that, from its parent branch's data (tracked
	//     upstream, via the main worktree or a sibling worktree), or
	//     `dump`, or empty.
	//   - switch off a branch → capture the active namespace into that
	//     branch's durable copy first (manual data changes live on).
	//   - switch back → restore that durable copy. `treeman db reset`
	//     drops the durable copy + re-seeds from the live parent.
	//
	// Every engine except the file engines participates: name-scoped
	// engines swap whole databases; prefix-scoped engines swap the
	// key/index namespace under the rendered name; S3 copies buckets.
	//
	// Mutually exclusive with `workers`, `fanout`, `prewarm` and
	// `server: private`: a per-branch store is a stateful snapshot the
	// app mutates in place, not a reproducible source for throwaway
	// parallel-test copies.
	//
	// Postgres caveats (both stem from `CREATE DATABASE … TEMPLATE`,
	// which needs exclusive access to its source):
	//   - Capturing a branch on a switch briefly force-disconnects every
	//     session on the active database (the swap fences it and
	//     terminates backends), so the app momentarily loses its DB
	//     connections and must reconnect. Expected; not data loss.
	//   - Seeding a branch from its parent branch's LIVE database fails
	//     while other sessions are connected to the parent (treeman does
	//     NOT force-terminate another worktree's connections). Close
	//     those connections, or set `dump` to seed from the dump.
	// MySQL/MongoDB copy logically and have neither constraint.
	Per StoreScope `yaml:"per,omitempty"`

	// Source dump(s) used to seed the source DB before migrate/seed
	// run. Each path is relative to the repo root. Treeman hashes
	// every dump into the snapshot key, so changes invalidate the
	// cache. Three shapes:
	//
	//   dump: seed.sql                       # bare string
	//   dump: { path: seed.sql, optional: true }  # mapping
	//   dump:                                # sequence
	//     - base.sql
	//     - { path: extras.sql, optional: true }
	//
	// Sequence entries load in declared ORDER, so a base schema dump
	// followed by per-feature patches is supported without splicing
	// them into one file. Order matters for the fingerprint too —
	// reordering reproducible dumps is a content change.
	Dump DumpList `yaml:"dump,omitempty"`

	// Migrate is the shell command that brings a freshly-loaded
	// source DB up to the current schema. Required when any input
	// glob matches migration files; optional otherwise (e.g. a DB
	// that's purely seed-driven).
	Migrate *Step `yaml:"migrate,omitempty"`

	// Rollback is the OPTIONAL shell command that unwinds the most
	// recently applied migrations, used to keep templates correct when
	// an *already-applied* migration's content is edited. Treeman runs
	// it against a clone of the prior template, then re-runs Migrate
	// forward — the only path that re-applies an edit to a migration
	// whose ledger row is baked into the source dump.
	//
	// Treeman injects the number of migrations to unwind as the env var
	// TREEMAN_ROLLBACK_STEPS; reference it in Run, e.g.
	//   rollback: { run: "php artisan migrate:rollback --step=$TREEMAN_ROLLBACK_STEPS" }
	// (Run is passed verbatim to `sh -c`; only Env values are
	// `{placeholder}`-rendered, so use the shell env var, not a brace
	// placeholder.)
	//
	// WARNING: rollback runs the migration's CURRENT down() — the edited
	// file on disk — not the original down() that matched the applied
	// schema. For edits that change down(), or for lossy/irreversible
	// down()s, this can produce a wrong or failing schema. Treeman
	// hard-falls-back to a full cold rebuild on ANY rollback or migrate
	// error, so a broken down() degrades to "slow but correct", never
	// "fast but wrong"-at-the-engine — but a down() that *succeeds* while
	// not faithfully inverting up() is the user's responsibility. A prior
	// template built from a source ahead of the branch (migrations the
	// branch does not contain) or holding a migration file the branch
	// removed is never chosen — the branch has no down() for it and
	// step-based CLIs skip it silently, baking the schema change into the
	// template — so those divergences always cold-rebuild.
	//
	// Migrations present only on the branch (e.g. earlier-dated files
	// merged in from another branch) are never unwound: they are
	// pending, so the prior template is restored and Migrate applies
	// them forward without running Rollback. They then run after
	// later-dated migrations that are already applied, unlike a cold
	// build, which applies everything in date order. Treeman records
	// which migrate run applied each file, because Laravel unwinds the
	// newest run first while Rails, Ecto and golang-migrate unwind by
	// date; TREEMAN_ROLLBACK_STEPS is widened until both orders unwind
	// the same migrations. Leave this unset to disable the rollback path
	// entirely (cold rebuild only).
	Rollback *Step `yaml:"rollback,omitempty"`

	// Seed is the shell command that populates non-migration data
	// (fixtures, ES mappings, Redis warm-cache keys, etc.). Runs
	// AFTER dump-load + migrate as the final cold-build step,
	// before treeman snapshots the populated state into the
	// template DB.
	Seed *Step `yaml:"seed,omitempty"`

	// Inputs declare every file that determines this database's
	// template state. Each entry:
	//   1. Contributes a hash to the snapshot fingerprint (so any
	//      change auto-invalidates the cached template).
	//   2. Subscribes fsnotify in a set-up worktree so changes trigger
	//      a re-prep; a dormant worktree does not watch its inputs.
	//   3. Carries an optional `label:` that `hooks.change`
	//      actions can match against.
	//
	// Glob patterns are repo-root-relative. Every matched file is
	// content-hashed (BLAKE3); a content, add, or remove moves the
	// fingerprint.
	//
	// Cache-hit vs cold-build is derived purely from the input
	// hashes — there's no separate `on: rebuild` knob. If you want
	// to force a rebuild, change an input.
	Inputs []Input `yaml:"inputs,omitempty"`

	// Workers pre-warms one copy of the store per parallel test
	// worker (paratest, pytest-xdist, Jest workers, …). Either a count
	// (`auto` or an integer) or `{count, name}`; see WorkersSpec.
	Workers *WorkersSpec `yaml:"workers,omitempty"`

	// Outer concurrency cap for clone restore + DropMatching.
	// Defaults to the per-engine safe value from internal/prepare.
	// Range 0–64. Raise only if the server is provisioned
	// (max_connections, PG pg_database lock contention, etc.).
	Fanout uint32 `yaml:"fanout,omitempty" jsonschema:"minimum=0,maximum=64"`

	// Prewarm keeps N spare clones pre-restored from this database's
	// cached template (MySQL and Postgres; rejected at config load for
	// other engines). A cache-hit prepare claims a spare instead of
	// copying the template per restore: Postgres renames the spare
	// database over the target (`ALTER DATABASE … RENAME`), MySQL moves
	// the spare's tables into the target with one `RENAME TABLE` and
	// replays the template's views and triggers. Both are metadata-only
	// and independent of data size. A claim consumes its spare; a
	// detached replenisher then tops the pool back up. Spares are
	// named `<template>_spare<n>`, survive worktree teardown (they
	// belong to the template cache, not a worktree), and are dropped
	// with their template on snapshot eviction. Range 0–16; default
	// 0 (off). Mutually exclusive with `per: branch`.
	Prewarm uint32 `yaml:"prewarm,omitempty" jsonschema:"minimum=0"`

	// PhysicalCloneMinBytes is the MySQL-only source-size floor (in
	// bytes) at or above which snapshots switch from the logical
	// INSERT…SELECT loader to InnoDB transferable tablespaces. Below
	// the floor logical is faster (physical pays a fixed per-table
	// FLUSH/copy/IMPORT cost that dominates for many-small-tables
	// schemas); at or above it physical wins because tablespaces copy
	// at disk speed instead of row speed. Raise it when physical
	// clone's per-table overhead swamps a wide-and-tiny schema even at
	// size; lower it to take the disk-speed win earlier on a large
	// dataset. Default 1073741824 (1 GiB). The TREEMAN_MYSQL_PHYSICAL_MIN_BYTES
	// env var overrides this key (config < env) — e2e tests set it to 0
	// to exercise the physical path on small fixtures; a value that is
	// not a non-negative integer fails every MySQL connect. Rejected at
	// config load for non-MySQL engines so the knob never reads as
	// dead config.
	PhysicalCloneMinBytes *int64 `yaml:"physical_clone_min_bytes,omitempty" jsonschema:"minimum=0"`

	// Server selects where the store's source and workers are served.
	// `shared` (default) uses the configured connection. `private`
	// serves a linked worktree's source and workers from a private
	// mysqld that runs only while a client is connected: treemand
	// listens on the worktree's `port` slot, the first connection
	// boots the server on a reflink copy of a template datadir built
	// once per migration fingerprint, and the server and its data are
	// removed `idle` after the last connection closes. Each activation
	// starts from the template; nothing is built on the shared server
	// for the worktree. The main worktree keeps using the shared
	// server. Patches reach the store through `{store.<id>.name}`,
	// `{store.<id>.host}` and `{store.<id>.port}`; `migrate.env` /
	// `seed.env` must point at `{host}` / `{port}`. MySQL with
	// `workers`, `port` and a container connection only.
	Server ServerMode `yaml:"server,omitempty"`

	// Port names the `ports:` slot of the private server. Required
	// with `server: private`, rejected otherwise.
	Port string `yaml:"port,omitempty"`

	// Idle is how long a private server keeps running after its last
	// client disconnected, as a Go duration (`90s`, `10m`). Default
	// 10m. Only with `server: private`.
	Idle Duration `yaml:"idle,omitempty"`

	// Capture decides when a `per: branch` store's switch or teardown
	// may skip copying the active namespace into the branch's durable
	// copy. `always` (default) copies unless the engine proves nothing
	// was written. `append-only` declares that the app only inserts and
	// deletes documents and never updates one in place, which lets
	// MongoDB prove "nothing written" from each collection's document
	// count and newest `_id`. Only valid on a `per: branch` MongoDB
	// store: the other engines either expose a sound write signal
	// without it or have none it could enable.
	Capture CaptureMode `yaml:"capture,omitempty"`
}

type CaptureMode string

const (
	CaptureAlways     CaptureMode = ""
	CaptureAppendOnly CaptureMode = "append-only"
)

const captureAlwaysName = "always"

func (m *CaptureMode) UnmarshalYAML(node *yaml.Node) error {
	return decodePairEnum("capture", node, captureAlwaysName, CaptureAppendOnly, m)
}

// decodePairEnum decodes a two-valued string enum whose zero value is
// spelt defaultName in YAML, rejecting any other value and any
// non-scalar node.
func decodePairEnum[T ~string](owner string, node *yaml.Node, defaultName string, other T, out *T) error {
	value, err := scalarValue(owner, node)
	if err != nil {
		return err
	}
	switch value {
	case "", defaultName:
		*out = ""
	case string(other):
		*out = other
	default:
		return fmt.Errorf("%s (line %d): want %q or %q, got %q", owner, node.Line, defaultName, other, value)
	}
	return nil
}

// pairEnumSchema is the schema of a decodePairEnum value.
func pairEnumSchema[T ~string](defaultName string, other T, description string) *jsonschema.Schema {
	return &jsonschema.Schema{
		Type:        "string",
		Enum:        []any{defaultName, string(other)},
		Default:     defaultName,
		Description: description,
	}
}

// scalarValue is the value of a node that must be a scalar.
func scalarValue(owner string, node *yaml.Node) (string, error) {
	if node.Kind != yaml.ScalarNode {
		return "", fmt.Errorf("%s (line %d): want a string", owner, node.Line)
	}
	return node.Value, nil
}

func (CaptureMode) JSONSchema() *jsonschema.Schema {
	return pairEnumSchema(captureAlwaysName, CaptureAppendOnly,
		"`always` (default): copy the active namespace on every branch switch and teardown unless the engine proves it unwritten. "+
			"`append-only`: the app never updates a document in place, so MongoDB may skip the copy when no collection's document count or newest `_id` moved. `per: branch` MongoDB only.")
}

// StoreScope is what one copy of a store belongs to. The zero value
// is PerWorktree.
type StoreScope string

const (
	PerWorktree StoreScope = ""
	PerBranch   StoreScope = "branch"
)

const perWorktreeName = "worktree"

func (p *StoreScope) UnmarshalYAML(node *yaml.Node) error {
	return decodePairEnum("per", node, perWorktreeName, PerBranch, p)
}

// String is the scope's name in config, output and the JSON object:
// "worktree" for the default, "branch" for PerBranch.
func (p StoreScope) String() string {
	if p == PerBranch {
		return string(PerBranch)
	}
	return perWorktreeName
}

func (StoreScope) JSONSchema() *jsonschema.Schema {
	return pairEnumSchema(perWorktreeName, PerBranch,
		"`worktree` (default): every worktree gets its own namespace, restored from the cached template. "+
			"`branch`: one stable namespace per checkout whose contents are captured and swapped per branch.")
}

// ServerMode is where a store's source and workers are served. The
// zero value is ServerShared.
type ServerMode string

const (
	ServerShared  ServerMode = ""
	ServerPrivate ServerMode = "private"
)

const serverSharedName = "shared"

func (m *ServerMode) UnmarshalYAML(node *yaml.Node) error {
	return decodePairEnum("server", node, serverSharedName, ServerPrivate, m)
}

// String is the server mode's name in config and the JSON object:
// "shared" for the default, "private" for ServerPrivate.
func (m ServerMode) String() string {
	if m == ServerPrivate {
		return string(ServerPrivate)
	}
	return serverSharedName
}

func (ServerMode) JSONSchema() *jsonschema.Schema {
	return pairEnumSchema(serverSharedName, ServerPrivate,
		"`shared` (default): the configured connection's server. "+
			"`private`: a linked worktree's store is served by a private mysqld that runs only while a client is connected. MySQL with `workers`, `port` and a container connection only.")
}

// DefaultPrivateServerIdle is how long a private server outlives its
// last client when `idle` is not set.
const DefaultPrivateServerIdle = 10 * time.Minute

// PrivateServerIdle is how long the store's private server outlives
// its last client.
func (d StoreConfig) PrivateServerIdle() time.Duration {
	if d.Idle == 0 {
		return DefaultPrivateServerIdle
	}
	return time.Duration(d.Idle)
}

// Duration is a positive Go duration string in YAML (`90s`, `10m`).
type Duration time.Duration

func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	parsed, err := parsePositiveDuration("duration", node)
	if err != nil {
		return err
	}
	*d = Duration(parsed)
	return nil
}

func parsePositiveDuration(owner string, node *yaml.Node) (time.Duration, error) {
	value, err := scalarValue(owner, node)
	if err != nil {
		return 0, err
	}
	parsed, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("%s (line %d): %w", owner, node.Line, err)
	}
	if parsed <= 0 {
		return 0, fmt.Errorf("%s (line %d): want a positive duration, got %q", owner, node.Line, value)
	}
	return parsed, nil
}

func (d Duration) MarshalYAML() (any, error) {
	return time.Duration(d).String(), nil
}

func (Duration) JSONSchema() *jsonschema.Schema {
	return &jsonschema.Schema{
		Type:        "string",
		Pattern:     durationPattern,
		Description: "A positive Go duration, such as `90s` or `10m`.",
	}
}

// ServiceConfig — one entry in the top-level `services:` block: a
// long-running command treeman runs per worktree on demand, keyed by
// service id (^[a-z][a-z0-9_-]*$).
//
// YAML shape:
//
//	services:
//	  web:
//	    run: php artisan serve --port=$PORT
//	    port: web
//	    idle: 10m
//	    ready: 60s
//	    stop: 10s
//	    cwd: .
//	    env:
//	      APP_URL: "http://localhost:{port.web}"
//	  queue:
//	    run: php artisan queue:work
//	    with: web
//	    wake:
//	      redis:
//	        connection: default
//	        db: "{slug_redis_queue}"
//	        keys: "app-{slug}:queues:*"
//
// A service needs `port:`, `with:`, or both. With `port:` treeman
// listens on the worktree's port in that slot and starts the process
// on a free loopback port passed as `$PORT` when a connection arrives.
// The process must bind `$PORT`, never the public port. With `with:`
// it starts and stops alongside the named service, which must have a
// port directly or through its own `with:` chain's root. A port slot is
// used by at most one service. `wake:` is only valid on a service
// without a port.
//
// Environment values accept the slug family, `{port.<slot>}` and
// `{store.<id>.*}`. On the main worktree a service with a port needs
// its slot to declare `main:`.
type ServiceConfig struct {
	// Run is the long-running command line, executed with `/bin/sh -c`.
	// It must stay in the foreground and listen on `$PORT`, the free
	// loopback port treeman provides at each start. Required.
	Run string `yaml:"run"`

	// Port names the `ports:` slot whose public port clients use.
	// Treeman listens on that port and starts the service when a
	// connection arrives. A service has `port:`, `with:`, or both.
	Port string `yaml:"port,omitempty"`

	// With names the service this one runs alongside: it starts when
	// that service starts and stops when it stops; a service with `wake:`
	// outlives the anchor's stop and stops `idle` after the last wake
	// event instead. The target must have
	// a `port:` directly or through its own `with:` chain's root; `with:`
	// may not form a cycle.
	With string `yaml:"with,omitempty"`

	// Idle is how long the service keeps running after its last client
	// disconnected, as a Go duration (`90s`, `10m`) or `never` to keep it
	// up. Default 10m.
	Idle IdleSetting `yaml:"idle,omitempty"`

	// Ready is how long starting the process plus the first accepted
	// connection may take, as a Go duration (`60s`, `2m`). It does not
	// bound the setup of a dormant worktree, which runs before the
	// process starts. Default 60s.
	Ready Duration `yaml:"ready,omitempty"`

	// Stop is the SIGTERM-to-SIGKILL grace, as a Go duration (`10s`).
	// Default 10s.
	Stop Duration `yaml:"stop,omitempty"`

	// Cwd is the working directory, relative to the worktree root and
	// staying inside it. Default `.`.
	Cwd string `yaml:"cwd,omitempty"`

	// Env holds extra environment variables for the process. Values are
	// templates using the slug family, `{port.<slot>}` and
	// `{store.<id>.*}`.
	Env map[string]string `yaml:"env,omitempty"`

	// Wake starts this portless service from an external event. Only
	// valid on a service without a `port:`. While the anchor runs the
	// service follows it; once the anchor stops, it keeps running and
	// stops `idle` after the last matching event, counting from the
	// anchor's stop.
	Wake *WakeConfig `yaml:"wake,omitempty"`

	// Busy is a command line, run like `run:` with the service's
	// environment, when the service's idle timer fires. Exit 0 means the
	// service is still working: it keeps running and is checked again
	// after another `idle`. Exit 1 means it is done: it stops for
	// idleness. Any other exit, a run longer than 30s or a failure to
	// start is reported as the service's error and keeps it running, so
	// a broken check never kills work. Only valid on a service that idles:
	// one with `port:` or `wake:` and an `idle:` other than `never`.
	Busy string `yaml:"busy,omitempty"`
}

// ErrBusyWithoutIdleStop is the error of a `busy:` check on a service
// that never stops for idleness, so the check would never run.
var ErrBusyWithoutIdleStop = errors.New(
	"busy is only allowed on a service that stops for idleness: one with port or wake and an idle other than never",
)

// IdlesOut reports whether the service stops for idleness: it has a port
// or a wake trigger, and its idle setting is not never.
func (s ServiceConfig) IdlesOut() bool {
	return !s.Idle.Never && (s.Port != "" || s.Wake != nil)
}

// ValidateBusy rejects a `busy:` check the service would never run.
func (s ServiceConfig) ValidateBusy() error {
	if strings.TrimSpace(s.Busy) == "" || s.IdlesOut() {
		return nil
	}
	return ErrBusyWithoutIdleStop
}

const (
	DefaultServiceIdle  = 10 * time.Minute
	DefaultServiceReady = 60 * time.Second
	DefaultServiceStop  = 10 * time.Second
)

// IdleSetting is a service's `idle:` duration or the word `never`.
type IdleSetting struct {
	Never    bool
	Duration time.Duration
}

func (s *IdleSetting) UnmarshalYAML(node *yaml.Node) error {
	value, err := scalarValue("idle", node)
	if err != nil {
		return err
	}
	if value == idleNever {
		*s = IdleSetting{Never: true}
		return nil
	}
	parsed, err := parsePositiveDuration("idle", node)
	if err != nil {
		return err
	}
	*s = IdleSetting{Duration: parsed}
	return nil
}

func (s IdleSetting) MarshalYAML() (any, error) {
	if s.Never {
		return idleNever, nil
	}
	return s.Duration.String(), nil
}

func (IdleSetting) JSONSchema() *jsonschema.Schema {
	return &jsonschema.Schema{
		Description: "Time to keep the service running after its last client disconnected: a positive Go duration (`90s`, `10m`), or `never` to keep it up. Default 10m.",
		OneOf: []*jsonschema.Schema{
			{
				Type:        "string",
				Enum:        []any{idleNever},
				Description: "Keep the service running after its last client disconnects.",
			},
			{
				Type:        "string",
				Pattern:     durationPattern,
				Description: "A positive Go duration, such as `90s` or `10m`.",
			},
		},
	}
}

const idleNever = "never"

const durationPattern = `^([0-9]+(\.[0-9]+)?(ns|us|µs|ms|s|m|h))+$`

// Input declares one source of file state that contributes to the
// template fingerprint AND triggers a re-prep when it changes.
// Replaces the older split between `migrations.migration_dirs`,
// `migrations.file_globs`, `migrations.lockfiles`, and
// the old per-database `watch[]`. Unifying makes the cache-key derivation
// transparent: every input is hashed; nothing else is. Watches
// always trigger best-effort re-prep — there's no separate
// `on: rebuild` override.
type Input struct {
	// Glob pattern (relative to repo root). Supports `**` recursion.
	// Required.
	Glob string `yaml:"glob"`

	// Optional label that `hooks.change` actions can match
	// against via their `match:` field. Multiple entries can share a
	// label so one action handles a logical group of file types.
	Label string `yaml:"label,omitempty"`

	// Kind says whether the matched files are migration-ledger entries
	// (the default) or a lockfile. Both are hashed into the fingerprint,
	// but only ledger files count toward a rollback's step count: a
	// changed lockfile rebuilds from the ancestor template by migrating
	// forward, never by unwinding the newest migration.
	Kind InputKind `yaml:"kind,omitempty"`
}

// InputKind classifies an Input's files for rollback-ancestor matching.
// The zero value is InputKindMigrations.
type InputKind string

const (
	InputKindMigrations InputKind = ""
	InputKindLockfile   InputKind = "lockfile"
)

const inputKindMigrationsName = "migrations"

// UnmarshalYAML accepts `migrations` or `lockfile` and rejects anything
// else, so a typo fails the config load instead of silently counting a
// lockfile as a migration.
func (k *InputKind) UnmarshalYAML(node *yaml.Node) error {
	return decodePairEnum("input kind", node, inputKindMigrationsName, InputKindLockfile, k)
}

// LockfileGlobs returns the globs of every input declared
// `kind: lockfile`.
func LockfileGlobs(inputs []Input) map[string]struct{} {
	out := map[string]struct{}{}
	for _, in := range inputs {
		if in.Kind == InputKindLockfile {
			out[in.Glob] = struct{}{}
		}
	}
	return out
}

// JSONSchema documents the polymorphic shape: an Input is either a
// bare glob string (shorthand for `{glob: <string>}`) or a full
// `{glob, label, kind}` mapping. All inputs are content-hashed; there is no
// per-entry hash mode (the historical `filename` shortcut relied on an
// append-only-migrations assumption that wasn't actually enforced).
func (Input) JSONSchema() *jsonschema.Schema {
	props := orderedmap.New[string, *jsonschema.Schema]()
	props.Set("glob", &jsonschema.Schema{Type: "string", Description: "Glob pattern (repo-root-relative). Required."})
	props.Set("label", &jsonschema.Schema{Type: "string", Description: "Optional label for `hooks.change` matchers."})
	props.Set("kind", &jsonschema.Schema{
		Type:        "string",
		Enum:        []any{inputKindMigrationsName, string(InputKindLockfile)},
		Default:     inputKindMigrationsName,
		Description: "`migrations` (default): files are migration-ledger entries, counted as rollback steps. `lockfile`: hashed into the fingerprint but never unwound; a change migrates forward from the ancestor template.",
	})
	return &jsonschema.Schema{
		OneOf: []*jsonschema.Schema{
			{Type: "string", Description: "Bare glob string. Equivalent to `{glob: <this string>}`."},
			{
				Type:                 "object",
				Properties:           props,
				Required:             []string{"glob"},
				AdditionalProperties: jsonschema.FalseSchema,
				Description:          "Full input mapping with optional label and kind.",
			},
		},
		Description: "One source of file state for the template fingerprint. Bare string OR full mapping.",
	}
}

// UnmarshalYAML accepts either a bare glob string or a mapping.
func (i *Input) UnmarshalYAML(node *yaml.Node) error {
	switch node.Kind {
	case yaml.ScalarNode:
		i.Glob = node.Value
		return nil
	case yaml.MappingNode:
		return node.Decode((*plainInput)(i))
	default:
		return fmt.Errorf("input (line %d): want a string or mapping", node.Line)
	}
}

type plainInput Input

func (*Input) walkKeys(w *keyWalker, node *yaml.Node, at keyPath) {
	walkMapping[plainInput](w, node, at)
}

// FilteredAction is an Action with an optional `match:` that
// filters which watch labels can trigger it. Used by
// `hooks.change`.
type FilteredAction struct {
	// Match restricts the action to a set of watch labels. Accepts
	// either a single string (`match: migrations`) or a list of
	// strings (`match: [migrations, seeders]`). Empty/missing means
	// the action fires for ANY watch event (any engine, any label).
	Match []string `yaml:"match,omitempty"`

	// Embedded Action: same shape as the universal hooks Action
	// (run, cwd, container, …).
	Action `yaml:",inline"`
}

// JSONSchema documents the string|[]string polymorphism for `match:`.
func (FilteredAction) JSONSchema() *jsonschema.Schema {
	// Pull in Action's schema for the base shape, then layer `match:`
	// on top so editor hints describe the whole filtered action.
	base := Action{}.JSONSchema()
	if base.Properties != nil {
		base.Properties.Set("match", &jsonschema.Schema{
			OneOf: []*jsonschema.Schema{
				{Type: "string", Description: "Single watch label to match."},
				{
					Type:        "array",
					Items:       &jsonschema.Schema{Type: "string"},
					Description: "Set of watch labels; the action fires when any of them matches.",
				},
			},
			Description: "Restrict this action to watch events carrying one of the named labels. Omit to fire for every event.",
		})
	}
	base.Description = "On-change action with optional label filter. Same shape as a hook Action plus a `match:` field (string or list)."
	return base
}

// UnmarshalYAML peels off the `match:` field (accepting either a
// scalar or a sequence) and delegates the remaining keys to
// Action's UnmarshalYAML.
func (f *FilteredAction) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("change action (line %d): want a mapping", node.Line)
	}
	rest := *node
	rest.Content = make([]*yaml.Node, 0, len(node.Content))
	for key, v := range mappingPairs(node) {
		if key.Value != "match" {
			rest.Content = append(rest.Content, key, v)
			continue
		}
		switch v.Kind {
		case yaml.ScalarNode:
			if v.Value != "" {
				f.Match = []string{v.Value}
			}
		case yaml.SequenceNode:
			f.Match = make([]string, 0, len(v.Content))
			for _, child := range v.Content {
				if child.Kind != yaml.ScalarNode {
					return fmt.Errorf("change (line %d): every `match` entry must be a string label", child.Line)
				}
				f.Match = append(f.Match, child.Value)
			}
		default:
			return fmt.Errorf("change (line %d): `match` must be a string or list of strings", v.Line)
		}
	}
	return f.Action.UnmarshalYAML(&rest)
}

// filteredActionKeys declares the keys of a FilteredAction mapping:
// `match` plus every Action key.
type filteredActionKeys struct {
	Match       []string `yaml:"match"`
	plainAction `         yaml:",inline"`
}

func (*FilteredAction) walkKeys(w *keyWalker, node *yaml.Node, at keyPath) {
	walkMapping[filteredActionKeys](w, node, at)
}

// Matches reports whether this action's label filter accepts an
// event carrying `label`. An empty Match list (wildcard) matches
// everything; otherwise the label must equal one of the listed
// strings.
func (f FilteredAction) Matches(label string) bool {
	if len(f.Match) == 0 {
		return true
	}
	return slices.Contains(f.Match, label)
}

// Step is one user-declared shell command executed against a target
// database. Used by both `stores.<id>.migrate:` and
// `stores.<id>.seed:` — the same shape, different lifecycle slots.
//
// The framework's CLI reads its target DB from its own config — for
// most stacks that's a connection string the user already keeps in
// `.env` (or wires up in `config/database.yml`, `data-source.ts`,
// etc.). Treeman builds per-worktree template databases with names
// like `myapp_template_feature-x` and needs to redirect the command
// at *that* DB, not the one the committed `.env` references. The
// `Env` map says which env-var names to override; values are
// rendered through the same `template` pass that produces the
// per-run DB name. The scaffold convention is to set `DB_NAME`
// (Laravel's preset uses the framework-native `DB_DATABASE`); the
// user weaves `${DB_NAME}` into the relevant slot of their Run
// command (typically inside a DSN) or wires their config to read
// it. Supported substitutions:
//
//	{name}              — resolved per-run database name / key prefix
//	{host}, {port}      — the server the step runs against (MySQL and
//	                      Postgres stores)
//	{slug}              — the slug value
//	{slug_dash}         — slug with underscores → hyphens
//	{slug_redis_queue}  — slug-derived Redis queue DB index (db_min..db_max, default 6..15)
//	{slug_redis_cache}  — slug-derived Redis cache DB index (same window)
//	{port.<slot>}       — the worktree's port in a `ports:` slot
//	{store.<id>.name}   — the current name of any store in this
//	                      worktree, for a step that also migrates a
//	                      sibling engine
//	{store.<id>.host},
//	{store.<id>.port}   — where that store is served (MySQL and
//	                      Postgres stores)
//
// Unknown keys fail loud at config-load time. Treeman also exports
// `TREEMAN_TARGET_DB` to the subprocess unconditionally as a safety
// net for tooling that wants the resolved name without a custom env
// mapping.
type Step struct {
	// Run is the shell command treeman invokes via `sh -c`. The YAML
	// accepts a single string or a list of strings; a list runs each
	// command in its own subshell, in order, chained with `&&`.
	// Required; an empty Run aborts `prepare` with a clear error.
	Run string `yaml:"run"`

	// Env is a map of env-var names to value templates. Each entry
	// is set on the subprocess (overriding the framework's config
	// file). See the type doc-comment for the full list of supported
	// `{placeholder}` keys; literal values pass through unchanged.
	Env map[string]string `yaml:"env,omitempty"`
}

func (s *Step) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("step (line %d): want a mapping with `run:`", node.Line)
	}
	rest := *node
	rest.Content = make([]*yaml.Node, 0, len(node.Content))
	for key, value := range mappingPairs(node) {
		if key.Value == "run" {
			cmds, err := decodeRun("step", value)
			if err != nil {
				return err
			}
			value = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: ChainCommands(cmds)}
		}
		rest.Content = append(rest.Content, key, value)
	}
	return rest.Decode((*plainStep)(s))
}

type plainStep Step

func (*Step) walkKeys(w *keyWalker, node *yaml.Node, at keyPath) {
	walkMapping[plainStep](w, node, at)
}

func (Step) JSONSchemaExtend(s *jsonschema.Schema) {
	run, _ := s.Properties.Get("run")
	s.Properties.Set("run", runSchema(run.Description))
}

func ChainCommands(cmds []string) string {
	if len(cmds) == 1 {
		return cmds[0]
	}
	wrapped := make([]string, len(cmds))
	for i, cmd := range cmds {
		wrapped[i] = "( " + cmd + " )"
	}
	return strings.Join(wrapped, " && ")
}

// DumpList is the resolved value of the `dump:` config key. It accepts
// three input shapes — a bare path string, a single mapping, or a
// SEQUENCE of either — and yields an ordered list of DumpSpec entries.
// See the field comment on StoreConfig.Dump for the YAML forms.
type DumpList []DumpSpec

// UnmarshalYAML accepts string, mapping, or sequence(of string|mapping).
// DumpSpec already handles string-or-mapping itself, so this just
// dispatches on top-level shape and recurses for sequence entries.
func (l *DumpList) UnmarshalYAML(node *yaml.Node) error {
	switch node.Kind {
	case yaml.ScalarNode, yaml.MappingNode:
		var d DumpSpec
		if err := node.Decode(&d); err != nil {
			return err
		}
		*l = DumpList{d}
		return nil
	case yaml.SequenceNode:
		out := make(DumpList, len(node.Content))
		for i, child := range node.Content {
			if err := child.Decode(&out[i]); err != nil {
				return fmt.Errorf("dump[%d] (line %d): %w", i, child.Line, err)
			}
		}
		*l = out
		return nil
	default:
		return fmt.Errorf("dump (line %d): want a string, mapping, or sequence", node.Line)
	}
}

func (*DumpList) walkKeys(w *keyWalker, node *yaml.Node, at keyPath) {
	node = dealias(node)
	if node.Kind != yaml.SequenceNode {
		w.walk(node, reflect.TypeFor[DumpSpec](), at)
		return
	}
	w.walk(node, reflect.TypeFor[[]DumpSpec](), at)
}

// JSONSchema documents the polymorphic shape (string / mapping / array).
func (DumpList) JSONSchema() *jsonschema.Schema {
	single := DumpSpec{}.JSONSchema()
	// DumpSpec.JSONSchema returns a oneOf [string, mapping]. Flatten
	// those into the DumpList oneOf alongside the new array form so
	// docs surface every accepted shape side by side.
	opts := append([]*jsonschema.Schema{}, single.OneOf...)
	opts = append(opts, &jsonschema.Schema{
		Type:        "array",
		Items:       single,
		Description: "Ordered list of dumps (each a string or mapping); loaded in declared order. Order is part of the snapshot fingerprint.",
	})
	return &jsonschema.Schema{
		OneOf:       opts,
		Description: "Source dump(s). Accepts a bare path string, a single mapping, or an ordered array of either.",
	}
}

// DumpSpec — one entry of a StoreConfig.Dump list. Accepts either
// a bare string (`dump: storage/dumps/seed.sql.gz`) or a full
// mapping (`dump: { path: ..., optional: true }`).
//
// Supported engines + formats:
//
//   - MySQL/MariaDB/TiDB: plain `.sql` text dumps (mysqldump output)
//   - Postgres:            plain `.sql` text dumps (pg_dump --format=plain)
//   - MongoDB:             `mongodump --archive` archives (binary)
//   - Elasticsearch/OS:    `_bulk`-format NDJSON
//
// Compression (gzip / zstd / bzip2 / xz) is auto-detected from the
// file's magic bytes — extension is not consulted. Same single
// `dump:` field works for `seed.sql`, `seed.sql.gz`, `seed.sql.zst`,
// `dump.archive.gz`, etc.
type DumpSpec struct {
	// Path to the dump file relative to the worktree checkout root.
	// The file is hashed into the snapshot key so changes invalidate
	// cached snapshots.
	Path string `yaml:"path"`

	// When true, a missing dump file is not an error — treeman will
	// build the template from migrations / seed alone. Use for
	// greenfield projects that haven't created a baseline dump yet.
	Optional bool `yaml:"optional,omitempty"`

	// SourceDB names the database the archive was originally dumped
	// from (e.g. `production` if you ran `mongodump --db=production`).
	// MongoDB only — treeman remaps that DB's collections into the
	// per-worktree target DB via mongorestore's --nsFrom/--nsTo.
	// Leave empty to skip the rename (the archive must already use
	// the target DB name). Ignored by MySQL/Postgres/ES drivers.
	SourceDB string `yaml:"source_db,omitempty"`
}

// JSONSchema documents the bare-string-or-mapping shape.
func (DumpSpec) JSONSchema() *jsonschema.Schema {
	props := orderedmap.New[string, *jsonschema.Schema]()
	props.Set(
		"path",
		&jsonschema.Schema{
			Type:        "string",
			Description: "Dump file path, relative to the worktree checkout root. A gitignored dump the worktree lacks is symlinked from the main checkout. Required.",
		},
	)
	props.Set("optional", &jsonschema.Schema{Type: "boolean", Description: "When true, missing dump is not an error."})
	props.Set(
		"source_db",
		&jsonschema.Schema{
			Type:        "string",
			Description: "MongoDB only: the database the archive was dumped from; remapped into the per-worktree target DB via mongorestore --nsFrom/--nsTo. Ignored by other engines.",
		},
	)
	return &jsonschema.Schema{
		OneOf: []*jsonschema.Schema{
			{Type: "string", Description: "Bare path string. Equivalent to `{path: <this string>}`."},
			{
				Type:                 "object",
				Properties:           props,
				Required:             []string{"path"},
				AdditionalProperties: jsonschema.FalseSchema,
				Description:          "Full dump mapping with optional `optional` + `source_db`.",
			},
		},
		Description: "Source dump file. Bare string OR `{path, optional, source_db}` mapping.",
	}
}

// UnmarshalYAML accepts either a bare path string or a mapping.
func (d *DumpSpec) UnmarshalYAML(node *yaml.Node) error {
	switch node.Kind {
	case yaml.ScalarNode:
		d.Path = node.Value
		return nil
	case yaml.MappingNode:
		return node.Decode((*plainDumpSpec)(d))
	default:
		return fmt.Errorf("dump (line %d): want a string or mapping", node.Line)
	}
}

type plainDumpSpec DumpSpec

func (*DumpSpec) walkKeys(w *keyWalker, node *yaml.Node, at keyPath) {
	walkMapping[plainDumpSpec](w, node, at)
}

// WorkersSpec — `workers:`. One copy of the store per parallel test
// worker (paratest, pest, pytest-xdist, Jest workers, Go `-parallel`,
// cargo nextest, …), restored from the store's cached template. The
// scalar form is the count alone and names the copies
// DefaultWorkersName.
type WorkersSpec struct {
	// Count of worker copies to pre-warm. `auto` detects the project's
	// test framework and pre-warms one copy per CPU (`runtime.NumCPU`)
	// when that framework clones per-worker, otherwise 1 (falling back
	// to the CPU count when no framework is detected), capped at the
	// maximum. An integer overrides; 0 disables pre-warming. Range
	// 0–128.
	Count ClonesSetting `yaml:"count"`

	// Name is the template of a worker copy's name: the store's own
	// placeholders, `{name}` (the store's rendered name in this
	// worktree) and `{n}` (the 1-based worker number), which must
	// appear exactly once. Default `{name}_test_{n}`, the name
	// Laravel's parallel testing derives.
	Name string `yaml:"name,omitempty"`
}

// DefaultWorkersName is the worker name template a `workers:` without
// `name` uses.
const DefaultWorkersName = "{name}_test_{n}"

type plainWorkersSpec WorkersSpec

// UnmarshalYAML accepts a count (`auto` or an integer) or a
// `{count, name}` mapping, and fills in DefaultWorkersName.
func (w *WorkersSpec) UnmarshalYAML(node *yaml.Node) error {
	switch node.Kind {
	case yaml.ScalarNode:
		if err := node.Decode(&w.Count); err != nil {
			return fmt.Errorf("workers (line %d): %w", node.Line, err)
		}
	case yaml.MappingNode:
		if !hasKey(node, "count") {
			return fmt.Errorf("workers (line %d): the mapping form needs count", node.Line)
		}
		if err := node.Decode((*plainWorkersSpec)(w)); err != nil {
			return err
		}
	default:
		return fmt.Errorf("workers (line %d): want a count or a {count, name} mapping", node.Line)
	}
	if w.Name == "" {
		w.Name = DefaultWorkersName
	}
	return nil
}

func hasKey(node *yaml.Node, key string) bool {
	for k := range mappingPairs(node) {
		if k.Value == key {
			return true
		}
	}
	return false
}

func (*WorkersSpec) walkKeys(w *keyWalker, node *yaml.Node, at keyPath) {
	walkMapping[plainWorkersSpec](w, node, at)
}

// JSONSchema documents the count-or-mapping shape.
func (WorkersSpec) JSONSchema() *jsonschema.Schema {
	count := ClonesSetting{}.JSONSchema()
	props := orderedmap.New[string, *jsonschema.Schema]()
	props.Set("count", count)
	props.Set("name", &jsonschema.Schema{
		Type:        "string",
		Default:     DefaultWorkersName,
		Description: "Template of a worker copy's name: the slug placeholders, `{name}` (the store's rendered name) and `{n}` (the worker number) exactly once.",
	})
	opts := append([]*jsonschema.Schema{}, count.OneOf...)
	opts = append(opts, &jsonschema.Schema{
		Type:                 "object",
		Properties:           props,
		Required:             []string{"count"},
		AdditionalProperties: jsonschema.FalseSchema,
		Description:          "Count plus a worker name template.",
	})
	return &jsonschema.Schema{
		OneOf: opts,
		Description: "Worker copies pre-warmed for parallel test runners: `auto`, a count, or `{count, name}`. " +
			"Copies are named `" + DefaultWorkersName + "` unless `name` says otherwise.",
	}
}

// clonesAuto is the sentinel worker count selecting CPU-based
// auto-sizing (vs an explicit integer).
const clonesAuto = "auto"

const MaxTestClones uint32 = 128

// ClonesSetting — the worker count: `auto | <integer>`.
type ClonesSetting struct {
	Auto  bool
	Fixed uint32
}

// JSONSchema overrides the reflection-generated schema. The YAML
// shape is `auto` (string literal) or a non-negative integer; the
// reflected `{Auto, Fixed}` struct shape is an internal detail.
func (ClonesSetting) JSONSchema() *jsonschema.Schema {
	return &jsonschema.Schema{
		Description: "Number of worker copies to pre-warm. " +
			"Either the literal string `auto` (treeman detects the test " +
			"framework and uses the CPU count for per-worker runners) or a " +
			"non-negative integer (0 disables pre-warming).",
		OneOf: []*jsonschema.Schema{
			{
				Type:        "string",
				Enum:        []any{clonesAuto},
				Description: "Detect the test framework and pre-warm one clone per CPU when it parallelizes per-worker (else 1).",
			},
			{
				Type:        "integer",
				Minimum:     json.Number("0"),
				Maximum:     json.Number(strconv.FormatUint(uint64(MaxTestClones), 10)),
				Description: "Explicit clone count. 0 disables pre-warming entirely.",
			},
		},
	}
}

// UnmarshalYAML parses `auto` or a non-negative integer.
func (c *ClonesSetting) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		if node.Value == clonesAuto || node.Value == "" {
			c.Auto = true
			return nil
		}
		var n uint32
		if err := node.Decode(&n); err != nil {
			return fmt.Errorf("count: want 'auto' or non-negative integer, got %q", node.Value)
		}
		c.Fixed = n
		return nil
	}
	return errors.New("count: want scalar")
}

// WatcherPath is the internal projection of an Input that the
// fsnotify driver subscribes to. Users never write this type
// directly — they declare `stores.<id>.inputs[]` and treeman
// aggregates them into WatcherPaths at watcher-start time.
type WatcherPath struct {
	// Filesystem glob (relative to repo root). Supports `**` recursion.
	Glob string `yaml:"-" json:"-"`
	// Label passes through from the originating Input so hook
	// matchers can filter on it.
	Label string `yaml:"-" json:"-"`
	// Store is the id of the originating store.
	Store string `yaml:"-" json:"-"`
}

// CustomFramework — `frameworks:` entry, lets users declare
// migration frameworks treeman doesn't know about natively. Added to
// the detector registry (via RegistryFor) consulted by `treeman
// `treeman doctor`, the MCP `fw_detect` tool and
// the `treeman init` scaffold; init reads the entries from the global
// config, since the repo config does not exist yet when it scaffolds.
// At runtime treeman watches `stores.<id>.inputs[]` directly.
type CustomFramework struct {
	// Files (relative to repo root) whose presence indicates this
	// framework is in use. All markers must be present for
	// `treeman doctor` to recognise the framework.
	// Example: `["alembic.ini", "migrations/env.py"]`.
	Markers []string `yaml:"markers"`

	// Glob patterns for the directories holding migration files.
	// Carried on the detection Spec reported by `treeman doctor`;
	// `treeman init` combines each with
	// `file_pattern` into a scaffolded `stores.<id>.inputs[]` entry.
	MigrationDirs []string `yaml:"migration_dirs"`

	// Glob pattern for individual migration files within
	// `migration_dirs`. Example: `[0-9]*_*.py` (alembic) or
	// `V*__*.sql` (flyway).
	FilePattern string `yaml:"file_pattern"`

	// Lockfiles (e.g. `requirements.txt`, `pyproject.toml`,
	// `composer.lock`) carried on the detection Spec. `treeman init`
	// scaffolds each as a `kind: lockfile` entry under
	// `stores.<id>.inputs[]`, which folds it into the snapshot hash.
	Lockfiles []string `yaml:"lockfiles,omitempty"`

	// Optional hint about the database engine this framework
	// targets — `mysql`, `postgres`, etc. `treeman init` scaffolds a
	// `stores:` entry for this engine.
	EngineHint string `yaml:"engine_hint,omitempty"`

	// MigrateRun is the shell command `treeman init` writes into the
	// scaffolded `stores.<id>.migrate.run` field (e.g. `php artisan
	// migrate --force`). Declaring it lets an unlisted framework get a
	// runnable migrate block instead of a hand-written one (#74).
	MigrateRun string `yaml:"migrate_run,omitempty"`

	// MigrateEnv is the env-var override map `treeman init` writes into
	// `stores.<id>.migrate.env`. Each value may use the `{name}`
	// placeholder so the runtime substitutes the per-run template DB.
	MigrateEnv map[string]string `yaml:"migrate_env,omitempty"`

	// RollbackRun is the shell command `treeman init` writes into the
	// optional `stores.<id>.rollback.run` field. Treeman injects the
	// step count via the TREEMAN_ROLLBACK_STEPS env var, so the command
	// references it directly.
	RollbackRun string `yaml:"rollback_run,omitempty"`

	// RollbackEnv is the env-var override map for the rollback command.
	RollbackEnv map[string]string `yaml:"rollback_env,omitempty"`
}

const (
	layerGlobal = "global"
	layerRepo   = "repo"
)

// LoadGlobal returns the user-global config alone (no repo or
// repo-local overlay). Used by the daemon at startup to read fields
// that need to be live before any repo is known — the daemon: block. Missing global file → defaults-only Config.
//
// An explicit config (`--config` / TREEMAN_CONFIG) replaces the global
// file for this standalone load and is exempt from the global-layer
// scope check: it is chosen per invocation, so it may also carry
// repo-scoped keys (stores, patches, hooks, …) for a checkout that has
// no `.treeman.yaml` of its own, e.g. a CI build. The layered loaders
// read the regular global file first, then the repo layers, and merge
// the explicit config last.
func LoadGlobal() (Config, error) {
	cfg, _, err := LoadGlobalFiles()
	return cfg, err
}

// LoadGlobalFiles is LoadGlobal plus the config files it read, for
// cache invalidation and config watching.
func LoadGlobalFiles() (cfg Config, files []string, err error) {
	defer func() { cfg.load = nil }()
	g, ok := GlobalConfigPath()
	if !ok {
		applyDefaults(&cfg)
		return cfg, nil, nil
	}
	layer := layerGlobal
	if explicitGlobalConfigPath() != "" {
		layer = ""
		if _, statErr := os.Stat(g); statErr != nil {
			return cfg, []string{filepath.Clean(g)}, fmt.Errorf("explicit config %s: %w", g, statErr)
		}
	}
	if layer == "" {
		files, err = mergeYAMLFile(&cfg, g)
	} else {
		files, err = mergeYAMLFileScoped(&cfg, g, layer)
	}
	if err != nil {
		return cfg, files, err
	}
	applyDefaults(&cfg)
	return cfg, files, nil
}

// checkLayerScope hard-rejects top-level keys that don't belong in the
// given layer: a `scope:"global"` key (daemon, snapshots, logs, status,
// notifications) in a repo `.treeman.yaml`, or a `scope:"repo"` key
// (stores, patches, hooks, main_worktree, env_sources) in the
// user-global config. `scope:"both"` keys are allowed in either. `layer`
// is "global" or "repo". Missing/empty files pass. Unknown keys are left
// to the decoder, which rejects them — this only polices placement of
// recognised keys.
//
// This is a hard break: there is no flag to relax it. The layered merge
// makes a misplaced key silently inert (e.g. a repo `daemon:` block the
// daemon never reads), so surfacing it as an error is strictly better
// than the old silent-no-op behaviour.
func checkLayerScope(path, layer string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read %s: %w", path, err)
	}
	return checkScopeBytes(b, path, layer)
}

// checkScopeBytes is checkLayerScope against an in-memory body, with
// `label` used in the error message (a path or a generic word like
// "config"). Empty / non-mapping / unparseable bodies pass — the merge
// step surfaces any real parse error with its own wording.
func checkScopeBytes(b []byte, label, layer string) error {
	if len(bytes.TrimSpace(b)) == 0 {
		return nil
	}
	// Unparseable / non-mapping bodies pass — the merge step surfaces
	// real parse errors with its own wording. A parse failure leaves
	// root.Content empty, so the mapping guard below catches it too.
	var root yaml.Node
	_ = yaml.Unmarshal(b, &root)
	if len(root.Content) == 0 || root.Content[0].Kind != yaml.MappingNode {
		return nil
	}
	scopes := FieldScopes()
	mapping := root.Content[0]
	other := otherLayer(layer)
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		key := mapping.Content[i].Value
		if scopes[key] == other {
			return fmt.Errorf("%s: key %q belongs in the %s config, not the %s config — %s",
				label, key, other, layer, scopeHint(other))
		}
	}
	return nil
}

// CheckBodyScope validates that every top-level key in a config body
// belongs in `layer` ("global" or "repo"). Used by config_write /
// config_restore to reject a misplaced key at WRITE time rather than
// letting it land on disk and hard-fail at the next load.
func CheckBodyScope(body []byte, layer string) error {
	return checkScopeBytes(body, "config", layer)
}

// CheckKeyInLayer validates a single top-level key against `layer`.
// Used by config_set (which patches one dotted path) so setting e.g.
// `daemon.log_level` in a repo file is refused up front. Unknown keys
// (scope "" or "both") always pass.
func CheckKeyInLayer(key, layer string) error {
	if FieldScopes()[key] == otherLayer(layer) {
		other := otherLayer(layer)
		return fmt.Errorf("key %q belongs in the %s config, not the %s config — %s",
			key, other, layer, scopeHint(other))
	}
	return nil
}

func otherLayer(layer string) string {
	if layer == layerGlobal {
		return layerRepo
	}
	return layerGlobal
}

// scopeHint points the user at the right file for a misplaced key.
func scopeHint(scope string) string {
	if scope == layerGlobal {
		gp, _ := defaultGlobalConfigPath()
		return "move it to " + gp + " (or run `treeman init --global`)"
	}
	return "move it to the repo's .treeman.yaml"
}

type configLayer struct {
	path  string
	scope string
}

func checkExplicitConfig() (string, error) {
	explicit := explicitGlobalConfigPath()
	if explicit == "" {
		return "", nil
	}
	if _, err := os.Stat(explicit); err != nil {
		return filepath.Clean(explicit), fmt.Errorf("explicit config %s: %w", explicit, err)
	}
	return explicit, nil
}

func loadLayers(cfg *Config, layers []configLayer) ([]string, error) {
	var files []string
	for _, layer := range layers {
		var more []string
		var err error
		if layer.scope == "" {
			more, err = mergeYAMLFile(cfg, layer.path)
		} else {
			more, err = mergeYAMLFileScoped(cfg, layer.path, layer.scope)
		}
		files = append(files, more...)
		if err != nil {
			return files, err
		}
	}
	return files, nil
}

// LoadLayered reads global + repo + repo-local YAML files into a
// merged Config. Later layers override earlier: mapping keys merge
// recursively, while scalars and sequences replace. An explicit
// `--config` / TREEMAN_CONFIG layer merges last, after the repo layers.
// Missing files are ignored.
func LoadLayered(repoRoot string) (Config, error) {
	cfg, _, err := LoadLayeredFiles(repoRoot)
	return cfg, err
}

// LoadLayeredFiles is LoadLayered plus the config files it read, for
// cache invalidation and config watching.
func LoadLayeredFiles(repoRoot string) (cfg Config, files []string, err error) {
	defer func() { cfg.load = nil }()
	explicit, err := checkExplicitConfig()
	if err != nil {
		if explicit != "" {
			files = append(files, explicit)
		}
		return cfg, files, err
	}
	var layers []configLayer
	if g, ok := defaultGlobalConfigPath(); ok {
		layers = append(layers, configLayer{path: g, scope: layerGlobal})
	}
	if repoRoot != "" {
		for _, p := range repoLayerFiles(repoRoot) {
			layers = append(layers, configLayer{path: p, scope: layerRepo})
		}
	}
	if explicit != "" {
		layers = append(layers, configLayer{path: explicit})
	}
	files, err = loadLayers(&cfg, layers)
	if err != nil {
		return cfg, files, err
	}
	return cfg, files, finishLoad(&cfg)
}

// LoadLayeredForWorktree mirrors LoadLayered but also overlays the
// worktree's own `.treeman.local.yaml` plus any hierarchical
// fragments. Used by the daemon's per-worktree fanout.
func LoadLayeredForWorktree(mainRoot, wtRoot string) (Config, error) {
	cfg, _, err := LoadLayeredForWorktreeFiles(mainRoot, wtRoot)
	return cfg, err
}

// LoadLayeredForWorktreeFiles is LoadLayeredForWorktree plus the
// config files it read, for cache invalidation and config watching.
func LoadLayeredForWorktreeFiles(mainRoot, wtRoot string) (cfg Config, files []string, err error) {
	defer func() { cfg.load = nil }()
	explicit, err := checkExplicitConfig()
	if err != nil {
		if explicit != "" {
			files = append(files, explicit)
		}
		return cfg, files, err
	}
	var layers []configLayer
	if g, ok := defaultGlobalConfigPath(); ok {
		layers = append(layers, configLayer{path: g, scope: layerGlobal})
	}
	repoFiles := repoLayerFiles(mainRoot)
	// Hierarchical fragments (#66): a monorepo subdir may carry its
	// own .treeman.yaml. It applies ONLY to worktrees under that
	// subdir — the directory location is the scope filter — so the
	// shipped monorepo-aware detectors (`services/*/migrations`,
	// `apps/*/drizzle`) have a config layer that can serve them.
	// Shallow fragments merge first so deeper ones override.
	repoFiles = append(repoFiles, fragmentPaths(mainRoot, wtRoot)...)
	if wtRoot != "" && wtRoot != mainRoot {
		repoFiles = append(repoFiles, filepath.Join(wtRoot, ".treeman.local.yaml"))
	}
	for _, p := range repoFiles {
		layers = append(layers, configLayer{path: p, scope: layerRepo})
	}
	if explicit != "" {
		layers = append(layers, configLayer{path: explicit})
	}
	files, err = loadLayers(&cfg, layers)
	if err != nil {
		return cfg, files, err
	}
	return cfg, files, finishLoad(&cfg)
}

// fragmentPaths returns a `.treeman.yaml` path for every directory
// between mainRoot (exclusive) and wtRoot (inclusive), shallow first.
// Worktrees outside mainRoot (or wtRoot == mainRoot) get none.
func fragmentPaths(mainRoot, wtRoot string) []string {
	if mainRoot == "" || wtRoot == "" || wtRoot == mainRoot {
		return nil
	}
	rel, err := filepath.Rel(mainRoot, wtRoot)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil
	}
	parts := strings.Split(rel, string(filepath.Separator))
	out := make([]string, 0, len(parts))
	cur := mainRoot
	for _, part := range parts {
		cur = filepath.Join(cur, part)
		out = append(out, filepath.Join(cur, ".treeman.yaml"))
	}
	return out
}

func finishLoad(cfg *Config) error {
	applyDefaults(cfg)
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("config invalid: %w", err)
	}
	window, err := resolveRedisDBRange(cfg.Connections.Redis)
	if err != nil {
		return fmt.Errorf("config invalid: connections.redis: %w", err)
	}
	cfg.redisDBRange = window
	return nil
}

// loadState accumulates the raw YAML mappings of every layer merged
// into one config so mapping values merge per key recursively across
// files. It lives on Config only while a load is in flight.
type loadState struct {
	root  *yaml.Node
	files []string
	seen  map[string]struct{}
}

func (s *loadState) recordFile(path string) {
	if s.seen == nil {
		s.seen = map[string]struct{}{}
	}
	if _, ok := s.seen[path]; ok {
		return
	}
	s.seen[path] = struct{}{}
	s.files = append(s.files, path)
}

func (s *loadState) merge(d document) {
	top := documentMapping(d.root)
	if top == nil {
		return
	}
	if top.Kind != yaml.MappingNode {
		s.root = top
		return
	}
	if s.root == nil {
		s.root = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	}
	if s.root.Kind != yaml.MappingNode {
		return
	}
	mergeConfigMapping(s.root, top)
}

func (s *loadState) decode() (Config, error) {
	var cfg Config
	if s.root == nil {
		return cfg, nil
	}
	doc := &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{s.root}}
	if err := doc.Load(&cfg, yaml.WithKnownFields()); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func documentMapping(root *yaml.Node) *yaml.Node {
	if root == nil {
		return nil
	}
	root = dealias(root)
	if root.Kind == yaml.DocumentNode {
		if len(root.Content) == 0 {
			return nil
		}
		return dealias(root.Content[0])
	}
	return root
}

type nodePair struct {
	key   *yaml.Node
	value *yaml.Node
}

func mappingEntries(node *yaml.Node) []nodePair {
	var out []nodePair
	seen := map[string]struct{}{}
	collectMappingEntries(node, seen, &out)
	return out
}

func collectMappingEntries(node *yaml.Node, seen map[string]struct{}, out *[]nodePair) {
	node = dealias(node)
	if node.Kind != yaml.MappingNode {
		return
	}
	var merges []*yaml.Node
	for i := 0; i+1 < len(node.Content); i += 2 {
		key := dealias(node.Content[i])
		value := dealias(node.Content[i+1])
		if key.ShortTag() == mergeTag {
			merges = append(merges, value)
			continue
		}
		if _, ok := seen[key.Value]; ok {
			continue
		}
		seen[key.Value] = struct{}{}
		*out = append(*out, nodePair{key: key, value: value})
	}
	for _, merged := range merges {
		if merged.Kind == yaml.SequenceNode {
			for _, item := range merged.Content {
				collectMappingEntries(item, seen, out)
			}
			continue
		}
		collectMappingEntries(merged, seen, out)
	}
}

func mergeConfigMapping(dst, src *yaml.Node) {
	for _, entry := range mappingEntries(src) {
		idx := findMappingKey(dst, entry.key.Value)
		if isKeyedCollection(entry.key.Value) && entry.value.Kind == yaml.MappingNode {
			var target *yaml.Node
			if idx >= 0 && dealias(dst.Content[idx+1]).Kind == yaml.MappingNode {
				target = dealias(dst.Content[idx+1])
			} else {
				target = mappingNodeLike(entry.value)
				if idx >= 0 {
					dst.Content[idx+1] = target
				} else {
					dst.Content = append(dst.Content, entry.key, target)
				}
			}
			mergeMapping(target, entry.value, true)
			continue
		}
		if idx < 0 {
			dst.Content = append(dst.Content, entry.key, entry.value)
			continue
		}
		old := dealias(dst.Content[idx+1])
		if old.Kind == yaml.MappingNode && entry.value.Kind == yaml.MappingNode {
			mergeMapping(old, entry.value, false)
			continue
		}
		dst.Content[idx+1] = entry.value
	}
}

func mergeMapping(dst, src *yaml.Node, deleteNulls bool) {
	for _, entry := range mappingEntries(src) {
		if deleteNulls && isNullNode(entry.value) {
			if idx := findMappingKey(dst, entry.key.Value); idx >= 0 {
				removeMappingPair(dst, idx)
			}
			continue
		}
		idx := findMappingKey(dst, entry.key.Value)
		if idx < 0 {
			dst.Content = append(dst.Content, entry.key, entry.value)
			continue
		}
		old := dealias(dst.Content[idx+1])
		if old.Kind == yaml.MappingNode && entry.value.Kind == yaml.MappingNode {
			mergeMapping(old, entry.value, false)
			continue
		}
		dst.Content[idx+1] = entry.value
	}
}

func mappingNodeLike(src *yaml.Node) *yaml.Node {
	return &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Line: src.Line, Column: src.Column}
}

func findMappingKey(dst *yaml.Node, key string) int {
	for i := 0; i+1 < len(dst.Content); i += 2 {
		if dealias(dst.Content[i]).Value == key {
			return i
		}
	}
	return -1
}

func removeMappingPair(dst *yaml.Node, idx int) {
	dst.Content = slices.Delete(dst.Content, idx, idx+2)
}

func isNullNode(node *yaml.Node) bool {
	node = dealias(node)
	return node.Kind == yaml.ScalarNode && node.ShortTag() == nullTag
}

const nullTag = "!!null"

var keyedCollectionSet = func() map[string]struct{} {
	out := make(map[string]struct{})
	for _, name := range KeyedCollections() {
		out[name] = struct{}{}
	}
	return out
}()

func isKeyedCollection(key string) bool {
	_, ok := keyedCollectionSet[key]
	return ok
}

// KeyedCollections returns the top-level Config keys whose values are
// maps keyed by name: stores, files, setup, services, ports and
// frameworks.
func KeyedCollections() []string {
	keys, _ := yamlKeys(reflect.TypeFor[Config]())
	var out []string
	for _, k := range keys {
		if k.Field.Type.Kind() == reflect.Map {
			out = append(out, k.Name)
		}
	}
	return out
}

// mergeYAMLFile merges the file at path, and the fragments it includes,
// over cfg and returns every path considered while reading them. A
// missing file merges nothing.
func mergeYAMLFile(cfg *Config, path string) ([]string, error) {
	return mergeYAMLFileScoped(cfg, path, "")
}

func mergeYAMLFileScoped(cfg *Config, path, layer string) ([]string, error) {
	if cfg.load == nil {
		cfg.load = &loadState{}
	}
	state := cfg.load
	start := len(state.files)
	err := documentVisitor{
		layer:  layer,
		onPath: state.recordFile,
		visit: func(d document) error {
			if d.root == nil {
				return nil
			}
			if keys := d.unknownKeys(); len(keys) > 0 {
				return &UnknownKeysError{Keys: keys}
			}
			state.merge(d)
			next, err := state.decode()
			if err != nil {
				return fmt.Errorf("parse %s: %w", d.path, err)
			}
			next.load = state
			*cfg = next
			return nil
		},
	}.walk(filepath.Clean(path), []string{filepath.Clean(path)})
	return slices.Clone(state.files[start:]), err
}

// Parse decodes one config body on its own, with the loader's
// strictness; label names the body in errors.
func Parse(body []byte, label string) (Config, error) {
	var cfg Config
	d, err := parseDocument(label, body)
	if err != nil {
		return cfg, err
	}
	if d.root == nil {
		return cfg, nil
	}
	if keys := d.unknownKeys(); len(keys) > 0 {
		return cfg, &UnknownKeysError{Keys: keys}
	}
	state := &loadState{}
	state.merge(d)
	cfg, err = state.decode()
	if err != nil {
		return cfg, fmt.Errorf("parse %s: %w", label, err)
	}
	return cfg, nil
}

// UnknownKeysInFile lists every unknown key of the config file at path
// and of the fragments it includes, so all of them can be reported at
// once. A missing file has none.
func UnknownKeysInFile(path string) ([]UnknownKey, error) {
	var found []UnknownKey
	err := visitDocuments(path, func(d document) error {
		found = append(found, d.unknownKeys()...)
		return nil
	})
	return found, err
}

// LayerFiles lists the config files LoadLayered may merge for
// repoRoot, in merge order: the regular global config, the repo's own
// two layers, then an explicit config override when selected.
func LayerFiles(repoRoot string) []string {
	var files []string
	if g, ok := defaultGlobalConfigPath(); ok {
		files = append(files, g)
	}
	files = append(files, repoLayerFiles(repoRoot)...)
	if explicit := explicitGlobalConfigPath(); explicit != "" {
		files = append(files, filepath.Clean(explicit))
	}
	return files
}

func repoLayerFiles(repoRoot string) []string {
	return []string{
		filepath.Join(repoRoot, ".treeman.yaml"),
		filepath.Join(repoRoot, ".treeman.local.yaml"),
	}
}

// document is one parsed config file; root is nil for an empty file.
type document struct {
	path string
	root *yaml.Node
}

func parseDocument(path string, body []byte) (document, error) {
	d := document{path: path}
	if len(bytes.TrimSpace(body)) == 0 {
		return d, nil
	}
	var root yaml.Node
	if err := yaml.Unmarshal(body, &root); err != nil {
		return d, fmt.Errorf("parse %s: %w", path, err)
	}
	if len(root.Content) > 0 {
		d.root = &root
	}
	return d, nil
}

// visitDocuments calls visit on every document the file at path
// merges: its includes first, depth-first (the including file
// overrides the fragment, same later-wins semantics as the layer
// stack), then the file itself. Include paths are relative to the
// including file; a cycle is an error.
func visitDocuments(path string, visit func(document) error) error {
	return documentVisitor{visit: visit}.walk(filepath.Clean(path), []string{filepath.Clean(path)})
}

type documentVisitor struct {
	layer  string
	onPath func(path string)
	visit  func(document) error
}

func (v documentVisitor) walk(path string, chain []string) error {
	if v.onPath != nil {
		v.onPath(path)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read %s: %w", path, err)
	}
	if v.layer != "" {
		if err := checkScopeBytes(body, path, v.layer); err != nil {
			return err
		}
	}
	d, err := parseDocument(path, body)
	if err != nil {
		return err
	}
	includes, err := d.includes()
	if err != nil {
		return err
	}
	for _, inc := range includes {
		if slices.Contains(chain, inc) {
			return fmt.Errorf("include cycle: %s already in the chain", inc)
		}
		if err := v.walk(inc, append(slices.Clip(chain), inc)); err != nil {
			return err
		}
	}
	return v.visit(d)
}

// includes reads the document's `include:` list straight from its
// node, resolved against the document's directory.
func (d document) includes() ([]string, error) {
	if d.root == nil {
		return nil, nil
	}
	top := dealias(d.root.Content[0])
	if top.Kind != yaml.MappingNode {
		return nil, nil
	}
	var out []string
	for key, value := range mappingPairs(top) {
		if key.Value != includeKey {
			continue
		}
		var incs []string
		if err := value.Load(&incs); err != nil {
			return nil, fmt.Errorf("parse includes in %s: %w", d.path, err)
		}
		for _, inc := range incs {
			if !filepath.IsAbs(inc) {
				inc = filepath.Join(filepath.Dir(d.path), inc)
			}
			out = append(out, filepath.Clean(inc))
		}
	}
	return out, nil
}

const includeKey = "include"

func (d document) unknownKeys() []UnknownKey {
	if d.root == nil {
		return nil
	}
	return unknownKeys(d.path, d.root)
}

// applyDefaults fills in the canonical defaults: daemon log level,
// worktree root, snapshot retention policy, watcher debounce,
// auto-fetch interval, and notification buckets. logs.keep_days and
// snapshots.cap_per_repo resolve their defaults on read, so an
// explicit 0 keeps its documented meaning.
func applyDefaults(cfg *Config) {
	if cfg.Daemon.LogLevel == "" {
		cfg.Daemon.LogLevel = "info"
	}
	if cfg.Daemon.LifecycleSlots == 0 {
		cfg.Daemon.LifecycleSlots = DefaultLifecycleSlots
	}
	if cfg.Worktrees.Root == "" {
		// `<main>/.worktrees/` is the default sibling-style layout.
		// Override per-repo with e.g. `worktrees.root: ../foo-worktrees`
		// for the parent-dir convention.
		cfg.Worktrees.Root = ".worktrees"
	}
	if cfg.Worktrees.Setup == "" {
		cfg.Worktrees.Setup = SetupOnUse
	}
	if cfg.Snapshots.KeepPerSource == 0 {
		cfg.Snapshots.KeepPerSource = 500
	}
	if cfg.Snapshots.MaxAgeDays == 0 {
		cfg.Snapshots.MaxAgeDays = 30
	}
	if cfg.Snapshots.MaxTotalGb == 0 {
		cfg.Snapshots.MaxTotalGb = 50
	}
	if cfg.Snapshots.GcIntervalMinutes == 0 {
		cfg.Snapshots.GcIntervalMinutes = 60
	}
	if cfg.DebounceMs == 0 {
		cfg.DebounceMs = 500
	}
	if cfg.Durables.MaxAgeDays == 0 {
		cfg.Durables.MaxAgeDays = 30
	}
	if cfg.AutoFetch.IntervalMinutes == 0 {
		cfg.AutoFetch.IntervalMinutes = 15
	}
	// Default notification buckets: the two resting states (ready +
	// errored). nil means "key absent" → apply default; an explicit
	// `events: []` is left empty (notify on nothing).
	if cfg.Notifications.Events == nil {
		cfg.Notifications.Events = []string{"stable", "failed"}
	}
	applyServiceDefaults(cfg)
	applyStatusDefaults(cfg)
}

func applyServiceDefaults(cfg *Config) {
	for id, svc := range cfg.Services {
		if !svc.Idle.Never && svc.Idle.Duration == 0 {
			svc.Idle = IdleSetting{Duration: DefaultServiceIdle}
		}
		if svc.Ready == 0 {
			svc.Ready = Duration(DefaultServiceReady)
		}
		if svc.Stop == 0 {
			svc.Stop = Duration(DefaultServiceStop)
		}
		cfg.Services[id] = svc
	}
}

// applyStatusDefaults fills the `status:` block defaults — separator,
// templates, per-bucket labels, and Nerd Font icon glyphs. Split out
// of applyDefaults to keep that function's branch count under the
// cyclomatic-complexity gate.
func applyStatusDefaults(cfg *Config) {
	if cfg.Status.Separator == "" {
		cfg.Status.Separator = " | "
	}
	if cfg.Status.Header == "" {
		cfg.Status.Header = "{repo}  ({total})"
	}
	if cfg.Status.Row == "" {
		cfg.Status.Row = "  {main}{branch}{state_suffix}"
	}
	if cfg.Status.MainMarker == "" {
		cfg.Status.MainMarker = "★ "
	}
	if cfg.Status.Labels.Stable == "" {
		cfg.Status.Labels.Stable = "stable"
	}
	if cfg.Status.Labels.Up == "" {
		cfg.Status.Labels.Up = "up"
	}
	if cfg.Status.Labels.Down == "" {
		cfg.Status.Labels.Down = "down"
	}
	if cfg.Status.Labels.Failed == "" {
		cfg.Status.Labels.Failed = "failed"
	}
	// Nerd Font glyphs per bucket (Material Design, U+F14Cx). Written
	// as \U escapes so they survive source round-trips. Set an icon to
	// a single space in YAML to suppress it (empty re-triggers these).
	if cfg.Status.Icons.Stable == "" {
		cfg.Status.Icons.Stable = "\U000f14cf" // md-circle (stable)
	}
	if cfg.Status.Icons.Up == "" {
		cfg.Status.Icons.Up = "\U000f14ca" // md-arrow-up (preparing)
	}
	if cfg.Status.Icons.Down == "" {
		cfg.Status.Icons.Down = "\U000f14cb" // md-arrow-down (teardown)
	}
	if cfg.Status.Icons.Failed == "" {
		cfg.Status.Icons.Failed = "\U000f14cc" // md-alert (failed)
	}
}

// FieldScopes maps each top-level `Config` yaml key to its declared
// `scope:` struct tag — "global", "repo", or "both". A field with no
// scope tag defaults to "both" (it then appears in every scoped schema,
// so a newly-added field is never silently dropped). Consumed by the
// schema generator to emit global- vs repo-scoped variants and by
// `config init` to decide which keys to scaffold.
func FieldScopes() map[string]string {
	keys, _ := yamlKeys(reflect.TypeFor[Config]())
	out := make(map[string]string, len(keys))
	for _, k := range keys {
		scope := k.Field.Tag.Get("scope")
		if scope == "" {
			scope = "both"
		}
		out[k.Name] = scope
	}
	return out
}
