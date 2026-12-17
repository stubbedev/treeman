# Configuration reference

Auto-generated from the `config.Config` Go types (the same
reflection that produces `schemas/treeman.schema.json`).
Run `just sync-docs` after touching a config field to refresh.
For worked examples and guidance see [configuration.md](configuration.md).

## Config layers

treeman reads config from two files that merge into one effective config:

1. **User-global** — `~/.config/treeman/config.yaml` (`$XDG_CONFIG_HOME/treeman/config.yaml`). Machine-wide defaults shared by every repo. Scaffold it with `treeman init --global`.
2. **Per-repo** — `<repo>/.treeman.yaml` (plus an optional git-ignored `.treeman.local.yaml` overlay). Project-specific settings.

Later layers override earlier ones: mappings merge per key (a `null` entry removes an inherited entry), while lists replace wholesale. Each top-level key has a **scope** that determines which file it may appear in — a key in the wrong file is a hard error at load time (no flag relaxes it):

- **global** — only valid in the user-global config.
- **repo** — only valid in a repo `.treeman.yaml`.
- **both** — valid in either; the global value is the default, a repo value overrides it.

| Key | Scope |
|-----|-------|
| `include` | both |
| `daemon` | global |
| `connections` | both |
| `snapshots` | global |
| `durables` | both |
| `worktrees` | both |
| `env_sources` | repo |
| `files` | repo |
| `stores` | repo |
| `setup` | repo |
| `hooks` | repo |
| `debounce_ms` | both |
| `frameworks` | both |
| `logs` | global |
| `auto_fetch` | both |
| `main_worktree` | repo |
| `ports` | both |
| `services` | repo |
| `status` | global |
| `notifications` | global |

## Generated examples

Complete examples covering every key valid in each layer, generated from the schema (placeholder values — replace with real ones).

### User-global `~/.config/treeman/config.yaml`

```yaml
# Other config files to merge BEFORE this file's own keys
include:
    - '...'
# Daemon process settings: stderr log level and lifecycle slots. Typically lives in
daemon:
    log_level: '...'
    lifecycle_slots: 0
# Connection blocks per supported engine (MySQL, Postgres,
connections:
    mysql: '...'
    postgres: '...'
    mongodb: '...'
    redis: '...'
    elasticsearch: '...'
    s3:
        endpoint: '...'
        region: '...'
        access_key: '...'
        secret_key: '...'
        use_path_style: false
        container: '...'
        compose_service: '...'
        compose_project: '...'
        container_engine: '...'
        container_network: '...'
    sqlite:
        base_dir: '...'
# Snapshot retention/eviction policy for cached post-migration
snapshots:
    cap_per_repo: 0
    keep_per_source: 0
    max_age_days: 0
    max_total_gb: 0
    gc_interval_minutes: 0
# Retention for `per: branch` durable copies: how long a branch's
durables:
    max_age_days: 0
# Worktree creation behaviour: root path and when setup runs.
worktrees:
    root: '...'
    setup: on-use
# DebounceMs is the file-watcher debounce window in
debounce_ms: 0
# User-defined migration frameworks keyed by name. Use this when
frameworks:
    <name>:
        markers:
            - '...'
        migration_dirs:
            - '...'
        file_pattern: '...'
        lockfiles:
            - '...'
        engine_hint: '...'
        migrate_run: '...'
        migrate_env:
            <name>: '...'
        rollback_run: '...'
        rollback_env:
            <name>: '...'
# Logs retention. Daemon-side prune drops rows older than
logs:
    keep_days: 0
# AutoFetch policy. Daemon-side periodic `git fetch --all --prune`
auto_fetch:
    enabled: false
    interval_minutes: 0
    mode: ff
# Ports declares per-worktree port slots. Each entry is a named
ports:
    <name>:
        - 0
# Status configures the `treeman status` widget output (icons,
status:
    icons:
        stable: '...'
        up: '...'
        down: '...'
        failed: '...'
    labels:
        stable: '...'
        up: '...'
        down: '...'
        failed: '...'
    separator: '...'
    header: '...'
    row: '...'
    main_marker: '...'
    formats:
        <name>: '...'
# Notifications opts into desktop notifications (notify-send on
notifications:
    enabled: false
    events:
        - stable
    backend: auto
```

### Per-repo `.treeman.yaml`

```yaml
# Other config files to merge BEFORE this file's own keys
include:
    - '...'
# Connection blocks per supported engine (MySQL, Postgres,
connections:
    mysql: '...'
    postgres: '...'
    mongodb: '...'
    redis: '...'
    elasticsearch: '...'
    s3:
        endpoint: '...'
        region: '...'
        access_key: '...'
        secret_key: '...'
        use_path_style: false
        container: '...'
        compose_service: '...'
        compose_project: '...'
        container_engine: '...'
        container_network: '...'
    sqlite:
        base_dir: '...'
# Retention for `per: branch` durable copies: how long a branch's
durables:
    max_age_days: 0
# Worktree creation behaviour: root path and when setup runs.
worktrees:
    root: '...'
    setup: on-use
# EnvSources is the ordered list of `.env*` files the credential
env_sources:
    - '...'
# Files declares what treeman does to paths in each worktree,
files:
    <name>: link
# Stores the project owns, keyed by id. An id matches
stores:
    <name>:
        engine: mysql
        connection: '...'
        name: '...'
        main: '...'
        per: worktree
        dump: '...'
        migrate:
            run: '...'
            env:
                <name>: '...'
        rollback:
            run: '...'
            env:
                <name>: '...'
        seed:
            run: '...'
            env:
                <name>: '...'
        inputs:
            - '...'
        workers: auto
        fanout: 0
        prewarm: 0
        physical_clone_min_bytes: 0
        server: shared
        port: '...'
        idle: '...'
        capture: always
# Setup is the worktree's dependency setup, keyed by step name
setup:
    <name>:
        run: '...'
        continue_on_error: false
        cwd: '...'
        container: '...'
        compose_service: '...'
        compose_project: '...'
        container_engine: '...'
        container_network: '...'
        inputs:
            - '...'
        outputs:
            - '...'
# Lifecycle hooks fired around worktree create/delete/checkout,
hooks:
    ready:
        - run: '...'
          continue_on_error: false
          cwd: '...'
          container: '...'
          compose_service: '...'
          compose_project: '...'
          container_engine: '...'
          container_network: '...'
    checkout:
        - run: '...'
          continue_on_error: false
          cwd: '...'
          container: '...'
          compose_service: '...'
          compose_project: '...'
          container_engine: '...'
          container_network: '...'
    delete:
        - run: '...'
          continue_on_error: false
          cwd: '...'
          container: '...'
          compose_service: '...'
          compose_project: '...'
          container_engine: '...'
          container_network: '...'
    deleted:
        - run: '...'
          continue_on_error: false
          cwd: '...'
          container: '...'
          compose_service: '...'
          compose_project: '...'
          container_engine: '...'
          container_network: '...'
    reset:
        - run: '...'
          continue_on_error: false
          cwd: '...'
          container: '...'
          compose_service: '...'
          compose_project: '...'
          container_engine: '...'
          container_network: '...'
    change:
        - run: '...'
          continue_on_error: false
          cwd: '...'
          container: '...'
          compose_service: '...'
          compose_project: '...'
          container_engine: '...'
          container_network: '...'
          match: '...'
# DebounceMs is the file-watcher debounce window in
debounce_ms: 0
# User-defined migration frameworks keyed by name. Use this when
frameworks:
    <name>:
        markers:
            - '...'
        migration_dirs:
            - '...'
        file_pattern: '...'
        lockfiles:
            - '...'
        engine_hint: '...'
        migrate_run: '...'
        migrate_env:
            <name>: '...'
        rollback_run: '...'
        rollback_env:
            <name>: '...'
# AutoFetch policy. Daemon-side periodic `git fetch --all --prune`
auto_fetch:
    enabled: false
    interval_minutes: 0
    mode: ff
# MainWorktree opts the repo's main checkout (repo root) into the
main_worktree:
    enabled: false
# Ports declares per-worktree port slots. Each entry is a named
ports:
    <name>:
        - 0
# Services declares per-worktree long-running processes keyed by
services:
    <name>:
        run: '...'
        port: '...'
        with: '...'
        idle: never
        ready: '...'
        stop: '...'
        cwd: '...'
        env:
            <name>: '...'
        wake:
            redis:
                connection: '...'
                db: '...'
                keys: '...'
        busy: '...'
```

## Top-level keys

### `include` *(array of string)* _[both]_

Other config files to merge BEFORE this file's own keys
(depth-first, cycle-checked). Paths are relative to the
including file. Lets a fleet of repos share one
`stores:`/`connections:` fragment (#78).

### `daemon` *([DaemonConfig](#daemonconfig))* _[global]_

Daemon process settings: stderr log level and lifecycle slots. Typically lives in
the user-global config.

### `connections` *([ConnectionsConfig](#connectionsconfig))* _[both]_

Connection blocks per supported engine (MySQL, Postgres,
MongoDB, Redis, Elasticsearch). Treeman dials these to create
per-worktree clone databases, run migrations.

### `snapshots` *([SnapshotsConfig](#snapshotsconfig))* _[global]_

Snapshot retention/eviction policy for cached post-migration
template snapshots: per-repo cap, per-source keep, max age,
max total size, GC cadence.

### `durables` *([DurablesConfig](#durablesconfig))* _[both]_

Retention for `per: branch` durable copies: how long a branch's
preserved databases survive unused while the branch still exists.

### `worktrees` *([WorktreesConfig](#worktreesconfig))* _[both]_

Worktree creation behaviour: root path and when setup runs.

### `env_sources` *(array of string)* _[repo]_

EnvSources is the ordered list of `.env*` files the credential
resolver consults when looking up DB passwords and other
secrets. Later entries override earlier ones. Empty means no
env files are read — `treeman init` scaffolds a
framework-tailored `env_sources` list.
Per-worktree rewriting of these files lives in `files:`.

### `files` *(map of name → [FileRule](#filerule))* _[repo]_

Files declares what treeman does to paths in each worktree,
keyed by path relative to the worktree root: `link` (symlink
from the main worktree), `copy` (copy from the main worktree),
or a mapping with `copy: true` and `set` (copy, then patch the
copy), `format:` (driver; default from the extension) and `set`
(key path → template). A bare link or copy key may be a glob
expanded against the main worktree; a key with `set` must be a
literal path. Values are applied in lexical key order: links,
then copies, then patches. Nothing here applies to the main
worktree.

Supports dotenv key=value files, phpunit.xml `<env>` blocks,
generic YAML, JSON, TOML, and INI. Each patched file is wired
through git's clean/smudge filter so the rewrite is hidden from
`git status` while still letting `git pull` / `git checkout`
overwrite the file on incoming changes (the smudge filter
re-applies the per-worktree value on the way back to the
working tree).

Re-applied on every `treeman worktree setup` so a branch switch
inside an existing worktree re-evaluates each patch against
the new HEAD's slug.

### `stores` *(map of name → [StoreConfig](#storeconfig))* _[repo]_

Stores the project owns, keyed by id. An id matches
`^[a-z][a-z0-9_]*$` and names the store in events, CLI filters
and logs. Each store pairs an engine with its per-worktree name,
dump, migration source and test workers. Code that walks the
stores does so in StoreIDs order.

### `setup` *(map of name → [SetupStep](#setupstep))* _[repo]_

Setup is the worktree's dependency setup, keyed by step name
(matching `^[a-z][a-z0-9_]*$`). Steps run in parallel after the
worktree's files are brought in and before engine prepare; the
commands inside one step run in sequence. A step has `run`
(string or list), `cwd`, `continue_on_error` and the container
keys of Action.

### `hooks` *([HooksConfig](#hooksconfig))* _[repo]_

Lifecycle hooks fired around worktree create/delete/checkout,
after `treeman db reset`, and on watched-file changes. A flat
block of event-keyed action lists (ready, checkout, delete,
deleted, reset, change); see HooksConfig. Dispatched non-blocking
via the daemon; when the daemon is unreachable they run inline
(blocking) in the CLI.

### `debounce_ms` *(integer)* _[both]_

DebounceMs is the file-watcher debounce window in
milliseconds. Coalesces editor save bursts into one re-prep
dispatch. Default 500.

### `frameworks` *(map of name → [CustomFramework](#customframework))* _[both]_

User-defined migration frameworks keyed by name. Use this when
the built-in framework presets don't cover your tool — declare
the markers, migration dirs, file pattern, lockfiles, and
engine hint explicitly.

### `logs` *([LogsConfig](#logsconfig))* _[global]_

Logs retention. Daemon-side prune drops rows older than
`keep_days` from the events, hook_runs, and hook_log_chunks
tables on a fixed interval. Set 0 to keep forever (no prune).

### `auto_fetch` *([AutoFetchConfig](#autofetchconfig))* _[both]_

AutoFetch policy. Daemon-side periodic `git fetch --all --prune`
per registered repo, followed by a fast-forward (`merge
--ff-only @{u}`) or rebase per active worktree, per
`auto_fetch.mode`. Skips dirty trees, non-ff branches, and
upstreamless branches. Enabled by default at a 15-minute cadence.

### `main_worktree` *([MainWorktreeConfig](#mainworktreeconfig))* _[repo]_

MainWorktree opts the repo's main checkout (repo root) into the
same watcher-driven prepare/migrate/teardown lifecycle that
linked `.worktrees/<slug>` checkouts already get. Off by default
— flipping it on for an existing repo will start creating
per-branch databases when the user switches branches at the
repo root.

### `ports` *(map of name → [PortSpec](#portspec))* _[both]_

Ports declares per-worktree port slots. Each entry is a named
slot with a port range; treeman allocates a free port per slot
at `worktree create` time and exposes it via the `{port.<slot>}`
template token (usable in `files.<path>.set` values and step
`env` values) and the TREEMAN_PORT_<SLOT> variable of hooks.
Persisted in SQLite so the assignment survives across daemon
restarts; freed on `worktree delete`.

Use slot names that match the role they fill in your app (e.g.
`octane`, `webpack`, `reverb`) — the name shows up in every
`{port.<slot>}` reference and in `worktree show` output. A slot name
matches ^[a-z][a-z0-9_]*$, like a store id.

### `services` *(map of name → [ServiceConfig](#serviceconfig))* _[repo]_

Services declares per-worktree long-running processes keyed by
service id (matching ^[a-z][a-z0-9_-]*$): dev servers, asset
servers, websocket servers, queue workers. A service has a
`port:` naming a `ports:` slot, a `with:` naming another service,
or both; treemand listens on its public port and starts the
process on a free internal loopback port passed as `$PORT` when a
connection arrives, stopping it `idle` after the last connection
closed. `with:` followers start and stop with their anchor. A
portless service can also declare `wake:` to start from Redis
keyspace activity and to outlive its anchor until it idles.

### `status` *([StatusConfig](#statusconfig))* _[global]_

Status configures the `treeman status` widget output (icons,
labels, hover lines, custom bar formats). Lives in the global
config since the widget aggregates worktrees across every repo.

### `notifications` *([NotificationsConfig](#notificationsconfig))* _[global]_

Notifications opts into desktop notifications (notify-send on
Linux, the native banner via osascript on macOS) when a worktree
changes lifecycle state. Off by default. Lives in the global
config since the daemon that emits them is a single cross-repo
process.

## Types

### Action

One action: a `run` (string or list of strings) plus optional cwd + container wrapping.

#### `run` *(one of: string, array of string)* — **required**

Shell work for this action. String = single step; list = sequenced steps chained with `&&`. Required.

#### `continue_on_error` *(boolean)*

Allow a non-zero command exit without aborting later lifecycle phases. Still waits for completion and records the failure. Rendering and launch errors remain fatal.

#### `cwd` *(string)*

Working directory for every step in this action. Relative paths resolve against the worktree root (host) or container WORKDIR (when wrapped).

#### `container` *(string)*

Container name or ID. When set, every step is wrapped in `<engine> exec`. Mutually exclusive with `compose_service`.

#### `compose_service` *(string)*

Docker Compose service name. Resolves the container via compose labels and wraps every step in `<engine> exec`. Mutually exclusive with `container`.

#### `compose_project` *(string)*

Docker Compose project name (`-p` flag). Defaults to $COMPOSE_PROJECT_NAME or parent dir name. Only meaningful with `compose_service`.

#### `container_engine` *(string)*

Container engine binary used for the exec wrap: `docker` (default), `podman`, `nerdctl`, `finch`.

#### `container_network` *(string)*

Docker network to prefer when the container is attached to several. Part of the container lookup key shared with connection blocks.

### AutoFetchConfig

AutoFetchConfig — `auto_fetch:` block. Periodic daemon-side
`git fetch --all --prune` per registered repo, followed by a best-
effort `git merge --ff-only @{u}` per active worktree. Pull is
safe: it skips when the working tree is dirty, when the branch
has no upstream, or when the merge would not be a fast-forward.
Each failure logs a warning and the loop continues.

Use `enabled: false` (per-repo `.treeman.yaml` override) to opt a
repo out, e.g. when a separate scheduler already pulls or when
network policy forbids unsolicited fetches.

#### `enabled` *(boolean)*

Enabled toggles the loop. Default true. A pointer would let the
schema distinguish "unset" from "explicit false", but defaults
are applied centrally in applyDefaults and there is no
inheritance subtlety — a missing key means "use default".

#### `interval_minutes` *(integer)*

Cadence in minutes. Default 15. Minimum 1 (values below are
clamped at use-site to avoid a runaway tight loop on a typo).

#### `mode` *(string)*

Mode controls how a worktree's HEAD is advanced after fetch.
  - "ff" (default): `git merge --ff-only @{u}`. Refuses on
    divergence; user's unpushed commits are never touched.
  - "rebase": `git rebase --autostash @{u}`. Replays local
    commits on top of upstream. Auto-aborts on conflict so the
    working tree never lands in a half-rebased state.
Opt-in only — keep the safe ff path as the default.

_Allowed: `ff`, `rebase`_

### CaptureMode

`always` (default): copy the active namespace on every branch switch and teardown unless the engine proves it unwritten. `append-only`: the app never updates a document in place, so MongoDB may skip the copy when no collection's document count or newest `_id` moved. `per: branch` MongoDB only.

### ConnectionsConfig

ConnectionsConfig — `connections:` block.

#### `mysql` *(one of: [MysqlConn](#mysqlconn), map of name → [MysqlConn](#mysqlconn))*

MySQL / MariaDB / TiDB connection. Set when any `stores:`
entry uses one of those engines. Treeman dials this server to
create clones, dump templates.

#### `postgres` *(one of: [PostgresConn](#postgresconn), map of name → [PostgresConn](#postgresconn))*

PostgreSQL connection. Required when any `stores:` entry
uses `engine: postgres` (or the `postgresql` alias).

#### `mongodb` *(one of: [MongoConn](#mongoconn), map of name → [MongoConn](#mongoconn))*

MongoDB connection. URI form (`mongodb://...`); host/port get
rewritten at dial time when a `container` ref is set.

#### `redis` *(one of: [RedisConn](#redisconn), map of name → [RedisConn](#redisconn))*

Redis connection. URL form (`redis://...`); ContainerRef
semantics match MongoDB.

#### `elasticsearch` *(one of: [EsConn](#esconn), map of name → [EsConn](#esconn))*

Elasticsearch / OpenSearch connection. HTTP URL form.

#### `s3` *(one of: [S3Conn](#s3conn), map of name → [S3Conn](#s3conn))*

S3-compatible object storage connection (AWS S3, MinIO, RustFS,
Garage, Ceph RGW, Backblaze B2, Cloudflare R2, ...). Required when any
`stores:` entry uses `engine: s3`. One connection serves many
per-worktree buckets named via the entry's `name`.

#### `sqlite` *(one of: [SqliteConn](#sqliteconn), map of name → [SqliteConn](#sqliteconn))*

File-backed engines (sqlite / duckdb). Entirely optional — files
need no server, so the family works with no connections block at
all. `base_dir` relocates the per-worktree database files (and
their cached templates) outside the worktree; by default each
file lives at its rendered `name` path inside the
worktree.

### CustomFramework

CustomFramework — `frameworks:` entry, lets users declare
migration frameworks treeman doesn't know about natively. Added to
the detector registry (via RegistryFor) consulted by `treeman
`treeman doctor`, the MCP `fw_detect` tool and
the `treeman init` scaffold; init reads the entries from the global
config, since the repo config does not exist yet when it scaffolds.
At runtime treeman watches `stores.<id>.inputs[]` directly.

#### `markers` *(array of string)* — **required**

Files (relative to repo root) whose presence indicates this
framework is in use. All markers must be present for
`treeman doctor` to recognise the framework.
Example: `["alembic.ini", "migrations/env.py"]`.

#### `migration_dirs` *(array of string)* — **required**

Glob patterns for the directories holding migration files.
Carried on the detection Spec reported by `treeman doctor`;
`treeman init` combines each with
`file_pattern` into a scaffolded `stores.<id>.inputs[]` entry.

#### `file_pattern` *(string)* — **required**

Glob pattern for individual migration files within
`migration_dirs`. Example: `[0-9]*_*.py` (alembic) or
`V*__*.sql` (flyway).

#### `lockfiles` *(array of string)*

Lockfiles (e.g. `requirements.txt`, `pyproject.toml`,
`composer.lock`) carried on the detection Spec. `treeman init`
scaffolds each as a `kind: lockfile` entry under
`stores.<id>.inputs[]`, which folds it into the snapshot hash.

#### `engine_hint` *(string)*

Optional hint about the database engine this framework
targets — `mysql`, `postgres`, etc. `treeman init` scaffolds a
`stores:` entry for this engine.

#### `migrate_run` *(string)*

MigrateRun is the shell command `treeman init` writes into the
scaffolded `stores.<id>.migrate.run` field (e.g. `php artisan
migrate --force`). Declaring it lets an unlisted framework get a
runnable migrate block instead of a hand-written one (#74).

#### `migrate_env` *(object)*

MigrateEnv is the env-var override map `treeman init` writes into
`stores.<id>.migrate.env`. Each value may use the `{name}`
placeholder so the runtime substitutes the per-run template DB.

#### `rollback_run` *(string)*

RollbackRun is the shell command `treeman init` writes into the
optional `stores.<id>.rollback.run` field. Treeman injects the
step count via the TREEMAN_ROLLBACK_STEPS env var, so the command
references it directly.

#### `rollback_env` *(object)*

RollbackEnv is the env-var override map for the rollback command.

### DaemonConfig

DaemonConfig — `daemon:` block. `log_level` and `lifecycle_slots`
are user-tunable; the socket path and event-log location are derived from
$XDG_RUNTIME_DIR / $XDG_STATE_HOME respectively and are not
configurable through YAML (one source of truth — the runtime
dirs the OS already manages).

#### `log_level` *(string)*

Log level for daemon stderr: `debug`, `info` (default),
`warn`, `error`. Read once at startup; reload by restarting
the daemon. Hook output is always captured regardless.

#### `lifecycle_slots` *(integer)*

How many worktree finalizes (setup hooks + engine prepare) and
teardowns the daemon runs at once, across every repo. Further
ones wait in the `queued` state for a free slot. Default 3.
Read once at startup; reload by restarting the daemon.

### DumpList

Source dump(s). Accepts a bare path string, a single mapping, or an ordered array of either.

### DurablesConfig

DurablesConfig — `durables:` block. A `per: branch` durable is
dropped as soon as its local branch is gone; this bounds the ones
whose branch lingers. Dropping one discards the branch's saved
database state: checking the branch out again re-seeds it from the
parent branch, the base branch's durable or the dump, then migrates.

#### `max_age_days` *(integer)*

MaxAgeDays drops a durable not captured or used to seed
a child branch within N days, on the daemon's GC sweep
(`snapshots.gc_interval_minutes`). The durable a live worktree's
active namespace currently mirrors is never dropped. Negative
keeps durables forever. Default 30.

### Duration

A positive Go duration, such as `90s` or `10m`.

### EsConn

elasticsearch connection — bare URL string OR structured object.

### FileRule

What treeman does to this path in a new worktree: `link`, `copy`, or a mapping with copy/format/set.

### FilteredAction

On-change action with optional label filter. Same shape as a hook Action plus a `match:` field (string or list).

#### `run` *(one of: string, array of string)* — **required**

Shell work for this action. String = single step; list = sequenced steps chained with `&&`. Required.

#### `continue_on_error` *(boolean)*

Allow a non-zero command exit without aborting later lifecycle phases. Still waits for completion and records the failure. Rendering and launch errors remain fatal.

#### `cwd` *(string)*

Working directory for every step in this action. Relative paths resolve against the worktree root (host) or container WORKDIR (when wrapped).

#### `container` *(string)*

Container name or ID. When set, every step is wrapped in `<engine> exec`. Mutually exclusive with `compose_service`.

#### `compose_service` *(string)*

Docker Compose service name. Resolves the container via compose labels and wraps every step in `<engine> exec`. Mutually exclusive with `container`.

#### `compose_project` *(string)*

Docker Compose project name (`-p` flag). Defaults to $COMPOSE_PROJECT_NAME or parent dir name. Only meaningful with `compose_service`.

#### `container_engine` *(string)*

Container engine binary used for the exec wrap: `docker` (default), `podman`, `nerdctl`, `finch`.

#### `container_network` *(string)*

Docker network to prefer when the container is attached to several. Part of the container lookup key shared with connection blocks.

#### `match` *(one of: string, array of string)*

Restrict this action to watch events carrying one of the named labels. Omit to fire for every event.

### HooksConfig

HooksConfig — `hooks:` block. A flat set of event-keyed action
lists. Each key's value is a list of Actions that fire when that
event happens. Actions in the same list run in parallel; the key
itself names the event, so there's no separate `when:` field
anywhere.

Events (all optional — omit any you don't need):

  - ready — during `worktree create`, after engine prepare. Use
    when actions need a populated database (cache warming, seed
    verification). Setup steps (the `setup:` map) run before the
    engine databases exist, so dependency installs belong there.
  - checkout — fires when the HEAD watcher sees a branch switch
    inside an existing worktree, as the last step of the finalize
    that switch re-runs: after engine prepare has finished the
    per-branch capture/restore and after ready, so its actions see
    the new branch's restored data. A switch made while a finalize
    runs fires it once the queued re-run completes; a re-run that
    fails or is deferred by a merge/rebase in progress does not
    fire it. A failing checkout action is recorded but does not
    fail the finalize.
  - delete — during `worktree delete`, in the checkout, before it
    is removed and before any DB drop. Graceful shutdown: drain
    queues, docker compose stop.
  - deleted — after `worktree delete` has removed the checkout, once
    the background engine cleanup has dropped the DBs. The checkout
    is gone, so actions run with the repo root as cwd;
    TREEMAN_WORKTREE and TREEMAN_SLUG still name the deleted
    worktree. External notifications (Slack, CDN purge) that should
    announce only once the data is gone. Both delete events undo
    setup, so the delete of a dormant worktree (never set up) runs
    neither.
  - reset — during `treeman db reset` (CLI and the MCP db_reset
    tool), after every reset per-branch namespace has been re-seeded
    and after ready. The active namespace keeps its name across a
    reset, so this is where caches keyed on the database name are
    flushed.
  - change — fires when any `stores.<id>.inputs[]` glob matches a
    filesystem event. Each action can optionally `match: <label>` to
    filter by the input entry's label.

Daemon execution is always non-blocking from the CLI's
perspective — each list of actions dispatches in parallel.

#### `ready` *(array of [Action](#action))*

OnReady — actions fire after setup steps and engine prepare complete.

#### `checkout` *(array of [Action](#action))*

OnCheckout — actions fire when the HEAD watcher detects a branch
switch inside an existing worktree, once the finalize that switch
re-runs has completed: the per-branch capture/restore is finished
and ready has run.

#### `delete` *(array of [Action](#action))*

OnDelete — actions fire in the checkout on delete, before it is
removed and before any DB drop.

#### `deleted` *(array of [Action](#action))*

OnDeleted — actions fire on delete once the checkout is removed
and the background engine cleanup has dropped the DBs, with the
repo root as cwd.

#### `reset` *(array of [Action](#action))*

OnReset — actions fire after `treeman db reset` has re-seeded
every reset per-branch namespace and ready has run.

#### `change` *(array of [FilteredAction](#filteredaction))*

OnChange — actions fire when any `stores.<id>.inputs[]` glob
matches a filesystem event. Each action can optionally
`match: <label>` to fire only when the matched input entry
carries that label; actions without `match:` fire for every
input event (any engine, any label).

The subprocess receives extra env vars naming the trigger:
  TREEMAN_WATCH_PATH   — absolute path that fired
  TREEMAN_WATCH_LABEL  — the label on the matched watch entry (or "")
  TREEMAN_WATCH_ENGINE — engine of the owning store (mysql, postgres, …)
  TREEMAN_WATCH_DB_NAME — rendered name of the owning store

### IdleSetting

Time to keep the service running after its last client disconnected: a positive Go duration (`90s`, `10m`), or `never` to keep it up. Default 10m.

### Input

One source of file state for the template fingerprint. Bare string OR full mapping.

### LogsConfig

LogsConfig — `logs:` block. One knob: how long to keep events +
hook_runs + their attached log chunks. The daemon's prune loop
applies the cutoff per table; chunks cascade via FK so dropping
a hook_runs row also drops its captured stdout/stderr.

#### `keep_days` *(integer)*

KeepDays sets the retention window in days. Rows older than
`now - keep_days * 24h` are removed on each daemon prune tick.
0 disables pruning (keep forever). Default 14 when unset.

### MainWorktreeConfig

MainWorktreeConfig — `main_worktree:` block. Opt-in handle that
promotes the repo root into a first-class worktree so the daemon's
HEAD watcher, file watcher, and prepare orchestration treat it the
same as a `.worktrees/<slug>` linked checkout. Off by default; flip
`enabled: true` to start producing per-branch databases at the
repo root.

One knob today (Enabled). The branch-switch policy is implicit:
FinalizeWorktree re-runs against the new branch's slug, which uses
the snapshot cache so a re-visit of any previously-seen branch is
a near-instant clone. Drop/keep policies will land as additional
fields once their teardown plumbing exists — premature wiring of
`on_branch_switch` would have shipped a config surface no code
consumed.

#### `enabled` *(boolean)*

Enabled toggles main-worktree enrollment for this repo. Default false
— every existing install sees zero behaviour change until the
flag is set. Once true, the daemon ensures a worktrees row with
is_main=1 exists for the repo, spawns the per-worktree HEAD + file
watchers against the repo root, and re-runs prepare on every
branch switch.

### MongoConn

mongodb connection — bare URL string OR structured object.

### MysqlConn

MySQL connection — bare DSN string OR structured object.

### NotificationsConfig

NotificationsConfig — `notifications:` block. Opt-in desktop
notifications fired by the daemon when a worktree crosses a lifecycle
status boundary. Backend is auto-detected per OS (notify-send on
Linux, `osascript -e 'display notification'` on macOS); platforms
without a known sender silently no-op.

Each notification is keyed to one of the four `treeman status`
buckets:
  - stable: a worktree finished preparing and is ready (finalize done)
  - up:     a worktree began preparing (finalize started)
  - down:   a worktree began tearing down
  - failed: a worktree's finalize errored

`up` and `down` are transient and chatty, so the default
(`events:` unset) only notifies on `stable` + `failed` — ready and
errored, the two resting states worth surfacing. Set `events:`
explicitly to opt into the transient ones, or to a subset.

#### `enabled` *(boolean)*

Enabled toggles the whole feature. Off by default — every
existing install sees zero behaviour change until it's set.

#### `events` *(array of string)*

Events is the set of status buckets that fire a notification.
Allowed values: stable, up, down, failed. When unset (nil) the
default of [stable, failed] applies (see applyDefaults). An
explicit empty list (`events: []`) disables every bucket while
leaving the feature otherwise "enabled" — useful as a base for a
per-repo override that re-adds buckets.

#### `backend` *(string)*

Backend forces a specific sender instead of OS auto-detection.
Allowed values: auto (default), notify-send, osascript, none.
`none` disables sending without unsetting `enabled` — handy to
mute notifications on one host while keeping the shared config.

_Allowed: `auto`, `notify-send`, `osascript`, `none`_

### PortSpec

Per-worktree port slot: an inclusive [min, max] range and an optional fixed main worktree port. Shorthand `[min, max]` is accepted; the long form is `{range: [min, max], main: port}`.

### PostgresConn

Postgres connection — bare DSN string OR structured object.

### RedisConn

redis connection — bare URL string OR structured object.

### RedisWake

#### `connection` *(string)*

#### `db` *(string)* — **required**

#### `keys` *(string)* — **required**

### S3Conn

#### `endpoint` *(string)*

#### `region` *(string)*

#### `access_key` *(string)*

#### `secret_key` *(string)*

#### `use_path_style` *(boolean)*

#### `container` *(string)*

#### `compose_service` *(string)*

#### `compose_project` *(string)*

#### `container_engine` *(string)*

#### `container_network` *(string)*

### ServerMode

`shared` (default): the configured connection's server. `private`: a linked worktree's store is served by a private mysqld that runs only while a client is connected. MySQL with `workers`, `port` and a container connection only.

### ServiceConfig

ServiceConfig — one entry in the top-level `services:` block: a
long-running command treeman runs per worktree on demand, keyed by
service id (^[a-z][a-z0-9_-]*$).

YAML shape:

	services:
	  web:
	    run: php artisan serve --port=$PORT
	    port: web
	    idle: 10m
	    ready: 60s
	    stop: 10s
	    cwd: .
	    env:
	      APP_URL: "http://localhost:{port.web}"
	  queue:
	    run: php artisan queue:work
	    with: web
	    wake:
	      redis:
	        connection: default
	        db: "{slug_redis_queue}"
	        keys: "app-{slug}:queues:*"

A service needs `port:`, `with:`, or both. With `port:` treeman
listens on the worktree's port in that slot and starts the process
on a free loopback port passed as `$PORT` when a connection arrives.
The process must bind `$PORT`, never the public port. With `with:`
it starts and stops alongside the named service, which must have a
port directly or through its own `with:` chain's root. A port slot is
used by at most one service. `wake:` is only valid on a service
without a port.

Environment values accept the slug family, `{port.<slot>}` and
`{store.<id>.*}`. On the main worktree a service with a port needs
its slot to declare `main:`.

#### `run` *(string)* — **required**

Run is the long-running command line, executed with `/bin/sh -c`.
It must stay in the foreground and listen on `$PORT`, the free
loopback port treeman provides at each start. Required.

#### `port` *(string)*

Port names the `ports:` slot whose public port clients use.
Treeman listens on that port and starts the service when a
connection arrives. A service has `port:`, `with:`, or both.

#### `with` *(string)*

With names the service this one runs alongside: it starts when
that service starts and stops when it stops; a service with `wake:`
outlives the anchor's stop and stops `idle` after the last wake
event instead. The target must have
a `port:` directly or through its own `with:` chain's root; `with:`
may not form a cycle.

#### `idle` *([IdleSetting](#idlesetting))*

Idle is how long the service keeps running after its last client
disconnected, as a Go duration (`90s`, `10m`) or `never` to keep it
up. Default 10m.

#### `ready` *([Duration](#duration))*

Ready is how long starting the process plus the first accepted
connection may take, as a Go duration (`60s`, `2m`). It does not
bound the setup of a dormant worktree, which runs before the
process starts. Default 60s.

#### `stop` *([Duration](#duration))*

Stop is the SIGTERM-to-SIGKILL grace, as a Go duration (`10s`).
Default 10s.

#### `cwd` *(string)*

Cwd is the working directory, relative to the worktree root and
staying inside it. Default `.`.

#### `env` *(object)*

Env holds extra environment variables for the process. Values are
templates using the slug family, `{port.<slot>}` and
`{store.<id>.*}`.

#### `wake` *([WakeConfig](#wakeconfig))*

Wake starts this portless service from an external event. Only
valid on a service without a `port:`. While the anchor runs the
service follows it; once the anchor stops, it keeps running and
stops `idle` after the last matching event, counting from the
anchor's stop.

#### `busy` *(string)*

Busy is a command line, run like `run:` with the service's
environment, when the service's idle timer fires. Exit 0 means the
service is still working: it keeps running and is checked again
after another `idle`. Exit 1 means it is done: it stops for
idleness. Any other exit, a run longer than 30s or a failure to
start is reported as the service's error and keeps it running, so
a broken check never kills work. Only valid on a service that idles:
one with `port:` or `wake:` and an `idle:` other than `never`.

### SetupStep

One named setup step: a `run` (string or list of strings) plus optional cwd, container wrapping, inputs and outputs. Steps run in parallel; commands inside a step run in sequence.

#### `run` *(one of: string, array of string)* — **required**

Shell work for this action. String = single step; list = sequenced steps chained with `&&`. Required.

#### `continue_on_error` *(boolean)*

Allow a non-zero command exit without aborting later lifecycle phases. Still waits for completion and records the failure. Rendering and launch errors remain fatal.

#### `cwd` *(string)*

Working directory for every step in this action. Relative paths resolve against the worktree root (host) or container WORKDIR (when wrapped).

#### `container` *(string)*

Container name or ID. When set, every step is wrapped in `<engine> exec`. Mutually exclusive with `compose_service`.

#### `compose_service` *(string)*

Docker Compose service name. Resolves the container via compose labels and wraps every step in `<engine> exec`. Mutually exclusive with `container`.

#### `compose_project` *(string)*

Docker Compose project name (`-p` flag). Defaults to $COMPOSE_PROJECT_NAME or parent dir name. Only meaningful with `compose_service`.

#### `container_engine` *(string)*

Container engine binary used for the exec wrap: `docker` (default), `podman`, `nerdctl`, `finch`.

#### `container_network` *(string)*

Docker network to prefer when the container is attached to several. Part of the container lookup key shared with connection blocks.

#### `inputs` *(array of string)*

Globs relative to the worktree root whose contents determine whether the step may be skipped. A step without inputs always runs.

#### `outputs` *(array of string)*

Paths relative to the worktree root that the step produces. A step with inputs runs when any output is missing.

### SnapshotsConfig

SnapshotsConfig — `snapshots:` block. Carries the retention /
eviction policies for cached engine templates. Snapshot state
lives entirely in SQLite + the engines themselves (template DBs);
no on-disk cache directory needs configuring.

`CapPerRepo` is the hard cap that triggers eviction on every
`RecordSnapshot`. LRU rows above the cap are dropped immediately
(in a background goroutine) so a busy worktree workflow never
accumulates unbounded cached templates per repo.

`KeepPerSource`, `MaxAgeDays`, `MaxTotalGb`, `GcIntervalMinutes`
drive the periodic daemon-side sweep; they're not consulted by
the inline-on-write eviction path.

#### `cap_per_repo` *(integer)*

Hard cap on cached snapshots per repository. Eviction runs
inline on every `RecordSnapshot`: rows above the cap (LRU
order) are dropped immediately in a background goroutine.
Default 8 when unset. Set to 0 to disable the inline cap (rely
on the periodic sweep only).

#### `keep_per_source` *(integer)*

Periodic-sweep policy: keep at most N snapshots per `source`
(a stable key derived from migration content). Default 500.

#### `max_age_days` *(integer)*

Periodic-sweep policy: drop snapshots older than N days.
Default 30.

#### `max_total_gb` *(integer)*

Periodic-sweep policy: drop oldest snapshots once the cache
dir exceeds N gigabytes on disk. Default 50.

#### `gc_interval_minutes` *(integer)*

Cadence (minutes) of the daemon's periodic snapshot-sweep
goroutine. Default 60.

### SqliteConn

SqliteConn is the (optional) connection block for the file-backed
engine family. There is nothing to dial; the only knob is where the
per-worktree database files live.

#### `base_dir` *(string)*

BaseDir is the directory per-worktree database files are placed
in (the rendered `name` file name is joined onto it).
Empty means "inside the worktree", the default. Templates are
cached as siblings of the rendered files, so keep the directory
on the same filesystem as the worktrees to get reflink
(copy-on-write) clones.

### StatusBuckets

StatusBuckets carries one string per worktree bucket. Reused for
both the `icons` and `labels` maps so the four bucket names stay in
lockstep across the schema.

#### `stable` *(string)*

#### `up` *(string)*

#### `down` *(string)*

#### `failed` *(string)*

### StatusConfig

StatusConfig configures `treeman status` — the bar/waybar widget
that aggregates worktree health across every registered repo. Each
active worktree falls into one of four buckets:

	stable  — ready (last finalize succeeded, or never ran)
	up      — being prepared (finalize in progress)
	down    — being torn down (teardown in progress)
	failed  — last finalize errored

All knobs below feed the `{key}` template syntax used elsewhere in
`.treeman.yaml` (no separate templating engine). The built-in
`--format` values are `table`, `icon`, `hover` and `waybar`; entries
in `formats` add or override named single-line formats.

#### `icons` *([StatusBuckets](#statusbuckets))*

Icons holds the glyph for each bucket. Exposed to format
templates as `{icon_stable}` / `{icon_up}` / `{icon_down}` /
`{icon_failed}`, plus `{icon}` for the worst non-empty bucket.
Defaults to Nerd Font glyphs; set an icon to a single space to
suppress it (an empty string falls back to the default).

#### `labels` *([StatusBuckets](#statusbuckets))*

Labels holds the text label for each bucket. Exposed as
`{label_stable}` etc. Defaults to the bucket name.

#### `separator` *(string)*

Separator joins the segments of the built-in `icon` line and is
exposed to templates as `{sep}`. Default " | ".

#### `header` *(string)*

Header is the `{key}` template for each repo heading in the
built-in `hover` format. Tokens: `{repo}`, `{total}`,
`{stable}`, `{up}`, `{down}`, `{failed}` (repo-scoped counts)
and `{services}` (running services in the repo).
Default "{repo}  ({total})".

#### `row` *(string)*

Row is the `{key}` template for each worktree line in the
built-in `hover` format. Tokens: `{branch}`, `{slug}`,
`{state}`, `{bucket}`, `{main}`, `{state_suffix}`, `{path}`,
`{icon}` and `{services}` (running services of the worktree).
Default "  {main}{branch}{state_suffix}".

#### `main_marker` *(string)*

MainMarker is substituted for `{main}` on a repo's main-worktree
row (empty string on linked worktrees). Default "★ ".

#### `formats` *(object)*

Formats declares named single-line `{key}` templates selectable
with `treeman status --format <name>`. A name matching the
built-in `icon` line overrides it; the structured built-ins
`hover`/`waybar`/`json` are reserved and cannot be overridden.
Available tokens match
the `icon` line: `{total}`, `{stable}`, `{up}`, `{down}`,
`{failed}`, `{icon_*}`, `{icon}`, `{label_*}`, `{services}`
(running services across all worktrees), `{class}`, `{sep}`.
A flat template cannot express the multi-line hover
body — customize that with `header` / `row` instead.

### Step

Step is one user-declared shell command executed against a target
database. Used by both `stores.<id>.migrate:` and
`stores.<id>.seed:` — the same shape, different lifecycle slots.

The framework's CLI reads its target DB from its own config — for
most stacks that's a connection string the user already keeps in
`.env` (or wires up in `config/database.yml`, `data-source.ts`,
etc.). Treeman builds per-worktree template databases with names
like `myapp_template_feature-x` and needs to redirect the command
at *that* DB, not the one the committed `.env` references. The
`Env` map says which env-var names to override; values are
rendered through the same `template` pass that produces the
per-run DB name. The scaffold convention is to set `DB_NAME`
(Laravel's preset uses the framework-native `DB_DATABASE`); the
user weaves `${DB_NAME}` into the relevant slot of their Run
command (typically inside a DSN) or wires their config to read
it. Supported substitutions:

	{name}              — resolved per-run database name / key prefix
	{host}, {port}      — the server the step runs against (MySQL and
	                      Postgres stores)
	{slug}              — the slug value
	{slug_dash}         — slug with underscores → hyphens
	{slug_redis_queue}  — slug-derived Redis queue DB index (db_min..db_max, default 6..15)
	{slug_redis_cache}  — slug-derived Redis cache DB index (same window)
	{port.<slot>}       — the worktree's port in a `ports:` slot
	{store.<id>.name}   — the current name of any store in this
	                      worktree, for a step that also migrates a
	                      sibling engine
	{store.<id>.host},
	{store.<id>.port}   — where that store is served (MySQL and
	                      Postgres stores)

Unknown keys fail loud at config-load time. Treeman also exports
`TREEMAN_TARGET_DB` to the subprocess unconditionally as a safety
net for tooling that wants the resolved name without a custom env
mapping.

#### `run` *(one of: string, array of string)* — **required**

Run is the shell command treeman invokes via `sh -c`. The YAML
accepts a single string or a list of strings; a list runs each
command in its own subshell, in order, chained with `&&`.
Required; an empty Run aborts `prepare` with a clear error.

#### `env` *(object)*

Env is a map of env-var names to value templates. Each entry
is set on the subprocess (overriding the framework's config
file). See the type doc-comment for the full list of supported
`{placeholder}` keys; literal values pass through unchanged.

### StoreConfig

StoreConfig — one `stores:` entry. The `engine` discriminator
gates which sub-fields are valid.

`Fanout` is the optional override for the outer concurrency cap
during clone restore + DropMatching. Leave unset (omitempty / 0)
to use the safe per-engine default from internal/prepare. Raise
only if the server is provisioned for it (max_connections raised,
PG pg_database lock contention acceptable, etc.). On MySQL and
Postgres the daemon also holds the restores of every worktree on one
server to that cap together, so concurrent creates queue instead of
multiplying it.

#### `engine` *(string)* — **required**

Engine discriminator. Gates which connection block is dialed
and which sub-fields (dump, migrations, namespaces) are valid.
`postgresql` is an alias for `postgres`; `opensearch` is an
alias for `elasticsearch`; `valkey` and `dragonfly` are aliases
for `redis` (same wire protocol, same key-prefix scoping).
The rendered schema's enum is injected from engine.Known by
schema.Reflect, so the alias list lives in exactly one place.

_Allowed: `mysql`, `mariadb`, `tidb`, `postgres`, `postgresql`, `mongodb`, `redis`, `valkey`, `dragonfly`, `elasticsearch`, `opensearch`, `s3`, `sqlite`, `duckdb`_

#### `connection` *(string)*

Connection selects a named block from `connections.<family>`
(see ConnectionsConfig's named-blocks docs). Omitted means the
singular block — valid when the family declares one. Required
when the family declares ONLY named blocks, and always an error
when it names a block that doesn't exist. Two entries on one
family with different `connection:` values prepare on different
servers (monorepo services, app+reporting splits).

#### `name` *(string)* — **required**

Name is the template of the store's per-worktree namespace. The
engine decides what it names: a database (MySQL, Postgres,
MongoDB), a key prefix (Redis), an index prefix (Elasticsearch /
OpenSearch), a bucket (S3) or a file path relative to the
worktree (SQLite / DuckDB). Supports `{slug}`, `{slug_dash}`,
`{slug_redis_queue}` and `{slug_redis_cache}` (see the `template`
package). Example: `app_{slug}` → `app_feature-x`. Required, and
outside the file engines it must contain `{slug}` or
`{slug_dash}` so each worktree gets its own namespace. A
prefix-scoped engine's app must honour the prefix — Laravel's
`CACHE_PREFIX`, Rails `Rails.cache.options[:namespace]`, ioredis
`keyPrefix`, etc.

#### `main` *(string)*

Main is the store's name in the main worktree (the repo root),
when `main_worktree.enabled` is set. Unset means the main
worktree renders Name against its own slug. Required, and
slug-free, for a `per: branch` store when the main worktree is
enabled: the main checkout's `.env` is not patched, so treeman
must swap the bare name the app already connects to.

#### `per` *([StoreScope](#storescope))*

Per selects what one copy of the store belongs to. `worktree`
(default) gives every worktree its own namespace, rebuilt from
the cached template. `branch` turns the store into a
git-for-databases working copy: the app always talks to one
stable namespace per checkout, while treeman keeps a durable
per-branch copy of its contents and swaps them in and out as the
branch changes.

With `per: branch` the active namespace is fixed per checkout,
so the app's connection string is patched once and never
churns: the main worktree uses `main`; a linked worktree renders
`name` against its branch-independent slug, so switching
branches inside the worktree doesn't rename its namespace.

Lifecycle, driven by HEAD changes + create/delete:
  - create / first switch onto a branch → seed the active
    namespace from the branch's own durable copy (resume) or,
    failing that, from its parent branch's data (tracked
    upstream, via the main worktree or a sibling worktree), or
    `dump`, or empty.
  - switch off a branch → capture the active namespace into that
    branch's durable copy first (manual data changes live on).
  - switch back → restore that durable copy. `treeman db reset`
    drops the durable copy + re-seeds from the live parent.

Every engine except the file engines participates: name-scoped
engines swap whole databases; prefix-scoped engines swap the
key/index namespace under the rendered name; S3 copies buckets.

Mutually exclusive with `workers`, `fanout`, `prewarm` and
`server: private`: a per-branch store is a stateful snapshot the
app mutates in place, not a reproducible source for throwaway
parallel-test copies.

Postgres caveats (both stem from `CREATE DATABASE … TEMPLATE`,
which needs exclusive access to its source):
  - Capturing a branch on a switch briefly force-disconnects every
    session on the active database (the swap fences it and
    terminates backends), so the app momentarily loses its DB
    connections and must reconnect. Expected; not data loss.
  - Seeding a branch from its parent branch's LIVE database fails
    while other sessions are connected to the parent (treeman does
    NOT force-terminate another worktree's connections). Close
    those connections, or set `dump` to seed from the dump.
MySQL/MongoDB copy logically and have neither constraint.

#### `dump` *([DumpList](#dumplist))*

Source dump(s) used to seed the source DB before migrate/seed
run. Each path is relative to the repo root. Treeman hashes
every dump into the snapshot key, so changes invalidate the
cache. Three shapes:

  dump: seed.sql                       # bare string
  dump: { path: seed.sql, optional: true }  # mapping
  dump:                                # sequence
    - base.sql
    - { path: extras.sql, optional: true }

Sequence entries load in declared ORDER, so a base schema dump
followed by per-feature patches is supported without splicing
them into one file. Order matters for the fingerprint too —
reordering reproducible dumps is a content change.

#### `migrate` *([Step](#step))*

Migrate is the shell command that brings a freshly-loaded
source DB up to the current schema. Required when any input
glob matches migration files; optional otherwise (e.g. a DB
that's purely seed-driven).

#### `rollback` *([Step](#step))*

Rollback is the OPTIONAL shell command that unwinds the most
recently applied migrations, used to keep templates correct when
an *already-applied* migration's content is edited. Treeman runs
it against a clone of the prior template, then re-runs Migrate
forward — the only path that re-applies an edit to a migration
whose ledger row is baked into the source dump.

Treeman injects the number of migrations to unwind as the env var
TREEMAN_ROLLBACK_STEPS; reference it in Run, e.g.
  rollback: { run: "php artisan migrate:rollback --step=$TREEMAN_ROLLBACK_STEPS" }
(Run is passed verbatim to `sh -c`; only Env values are
`{placeholder}`-rendered, so use the shell env var, not a brace
placeholder.)

WARNING: rollback runs the migration's CURRENT down() — the edited
file on disk — not the original down() that matched the applied
schema. For edits that change down(), or for lossy/irreversible
down()s, this can produce a wrong or failing schema. Treeman
hard-falls-back to a full cold rebuild on ANY rollback or migrate
error, so a broken down() degrades to "slow but correct", never
"fast but wrong"-at-the-engine — but a down() that *succeeds* while
not faithfully inverting up() is the user's responsibility. A prior
template built from a source ahead of the branch (migrations the
branch does not contain) or holding a migration file the branch
removed is never chosen — the branch has no down() for it and
step-based CLIs skip it silently, baking the schema change into the
template — so those divergences always cold-rebuild.

Migrations present only on the branch (e.g. earlier-dated files
merged in from another branch) are never unwound: they are
pending, so the prior template is restored and Migrate applies
them forward without running Rollback. They then run after
later-dated migrations that are already applied, unlike a cold
build, which applies everything in date order. Treeman records
which migrate run applied each file, because Laravel unwinds the
newest run first while Rails, Ecto and golang-migrate unwind by
date; TREEMAN_ROLLBACK_STEPS is widened until both orders unwind
the same migrations. Leave this unset to disable the rollback path
entirely (cold rebuild only).

#### `seed` *([Step](#step))*

Seed is the shell command that populates non-migration data
(fixtures, ES mappings, Redis warm-cache keys, etc.). Runs
AFTER dump-load + migrate as the final cold-build step,
before treeman snapshots the populated state into the
template DB.

#### `inputs` *(array of [Input](#input))*

Inputs declare every file that determines this database's
template state. Each entry:
  1. Contributes a hash to the snapshot fingerprint (so any
     change auto-invalidates the cached template).
  2. Subscribes fsnotify in a set-up worktree so changes trigger
     a re-prep; a dormant worktree does not watch its inputs.
  3. Carries an optional `label:` that `hooks.change`
     actions can match against.

Glob patterns are repo-root-relative. Every matched file is
content-hashed (BLAKE3); a content, add, or remove moves the
fingerprint.

Cache-hit vs cold-build is derived purely from the input
hashes — there's no separate `on: rebuild` knob. If you want
to force a rebuild, change an input.

#### `workers` *([WorkersSpec](#workersspec))*

Workers pre-warms one copy of the store per parallel test
worker (paratest, pytest-xdist, Jest workers, …). Either a count
(`auto` or an integer) or `{count, name}`; see WorkersSpec.

#### `fanout` *(integer)*

Outer concurrency cap for clone restore + DropMatching.
Defaults to the per-engine safe value from internal/prepare.
Range 0–64. Raise only if the server is provisioned
(max_connections, PG pg_database lock contention, etc.).

_min: 0 · max: 64_

#### `prewarm` *(integer)*

Prewarm keeps N spare clones pre-restored from this database's
cached template (MySQL and Postgres; rejected at config load for
other engines). A cache-hit prepare claims a spare instead of
copying the template per restore: Postgres renames the spare
database over the target (`ALTER DATABASE … RENAME`), MySQL moves
the spare's tables into the target with one `RENAME TABLE` and
replays the template's views and triggers. Both are metadata-only
and independent of data size. A claim consumes its spare; a
detached replenisher then tops the pool back up. Spares are
named `<template>_spare<n>`, survive worktree teardown (they
belong to the template cache, not a worktree), and are dropped
with their template on snapshot eviction. Range 0–16; default
0 (off). Mutually exclusive with `per: branch`.

_min: 0 · max: 16_

#### `physical_clone_min_bytes` *(integer)*

PhysicalCloneMinBytes is the MySQL-only source-size floor (in
bytes) at or above which snapshots switch from the logical
INSERT…SELECT loader to InnoDB transferable tablespaces. Below
the floor logical is faster (physical pays a fixed per-table
FLUSH/copy/IMPORT cost that dominates for many-small-tables
schemas); at or above it physical wins because tablespaces copy
at disk speed instead of row speed. Raise it when physical
clone's per-table overhead swamps a wide-and-tiny schema even at
size; lower it to take the disk-speed win earlier on a large
dataset. Default 1073741824 (1 GiB). The TREEMAN_MYSQL_PHYSICAL_MIN_BYTES
env var overrides this key (config < env) — e2e tests set it to 0
to exercise the physical path on small fixtures; a value that is
not a non-negative integer fails every MySQL connect. Rejected at
config load for non-MySQL engines so the knob never reads as
dead config.

_min: 0_

#### `server` *([ServerMode](#servermode))*

Server selects where the store's source and workers are served.
`shared` (default) uses the configured connection. `private`
serves a linked worktree's source and workers from a private
mysqld that runs only while a client is connected: treemand
listens on the worktree's `port` slot, the first connection
boots the server on a reflink copy of a template datadir built
once per migration fingerprint, and the server and its data are
removed `idle` after the last connection closes. Each activation
starts from the template; nothing is built on the shared server
for the worktree. The main worktree keeps using the shared
server. Patches reach the store through `{store.<id>.name}`,
`{store.<id>.host}` and `{store.<id>.port}`; `migrate.env` /
`seed.env` must point at `{host}` / `{port}`. MySQL with
`workers`, `port` and a container connection only.

#### `port` *(string)*

Port names the `ports:` slot of the private server. Required
with `server: private`, rejected otherwise.

#### `idle` *([Duration](#duration))*

Idle is how long a private server keeps running after its last
client disconnected, as a Go duration (`90s`, `10m`). Default
10m. Only with `server: private`.

#### `capture` *([CaptureMode](#capturemode))*

Capture decides when a `per: branch` store's switch or teardown
may skip copying the active namespace into the branch's durable
copy. `always` (default) copies unless the engine proves nothing
was written. `append-only` declares that the app only inserts and
deletes documents and never updates one in place, which lets
MongoDB prove "nothing written" from each collection's document
count and newest `_id`. Only valid on a `per: branch` MongoDB
store: the other engines either expose a sound write signal
without it or have none it could enable.

### StoreScope

`worktree` (default): every worktree gets its own namespace, restored from the cached template. `branch`: one stable namespace per checkout whose contents are captured and swapped per branch.

### WakeConfig

#### `redis` *([RedisWake](#rediswake))*

### WorkersSpec

Worker copies pre-warmed for parallel test runners: `auto`, a count, or `{count, name}`. Copies are named `{name}_test_{n}` unless `name` says otherwise.

### WorktreesConfig

WorktreesConfig — `worktrees:` block.

#### `root` *(string)*

Path (relative to the main worktree) where new worktrees are
created. Defaults to `.worktrees`. Override with e.g.
`../foo-worktrees` for the sibling-dir convention.

#### `setup` *(string)*

When a new worktree runs its setup (setup steps, engine prepare,
ready hooks). `on-use` (the default) leaves a new worktree
dormant, with only its checkout, files, ports and patches, until
its setup is asked for.
`on-create` runs setup as soon as the worktree is created.

_Allowed: `on-use`, `on-create`_

