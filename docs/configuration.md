# Configuration

treeman reads config from two files that merge into one effective
config, last-write-wins. An older config file fails to load with a hint to
`treeman config migrate --write`; see [Migrating config](migrating-config.md)
for the rename table.

1. `~/.config/treeman/config.yaml` — **user-global**, machine-wide defaults shared by every repo. Scaffold with `treeman init --global`.
2. `<repo>/.treeman.yaml` — **per-repo**, committed. Plus an optional `.treeman.local.yaml` overlay (gitignored).

Mapping values (`stores`, `files`, `setup`, `services`, `ports`,
`frameworks`, and nested mappings) merge per key across layers, and a
`null` entry removes the inherited entry (`stores: {search: null}`).
Lists (`inputs`, `run`, hook lists, `env_sources`,
`notifications.events`) replace wholesale. Files included with
`include:` obey the scope of the file that includes them.

Each top-level key has a **scope** that decides which file it may live
in. **This is a hard rule — a key in the wrong file is an error at load
time, with no flag to relax it** (the layered merge made a misplaced key
silently inert, so it's surfaced loudly instead). Editors enforce it too:
`.treeman.yaml` validates against the repo-scoped schema and the global
config against the global-scoped one (`treeman config schema --install` /
`treeman init --global` wire the right modeline).

| Scope | Keys | Lives in |
|-------|------|----------|
| **global** | `daemon`, `snapshots`, `logs`, `status`, `notifications` | `~/.config/treeman/config.yaml` only |
| **repo** | `stores`, `files`, `setup`, `hooks`, `services`, `main_worktree`, `env_sources` | `.treeman.yaml` only |
| **both** | `connections`, `worktrees`, `auto_fetch`, `ports`, `frameworks`, `debounce_ms` | either (global = default, repo overrides) |

For the full per-key reference + auto-generated examples see
[config-reference.md](config-reference.md).

### Per-repo `.treeman.yaml`

```yaml
# yaml-language-server: $schema=https://raw.githubusercontent.com/stubbedev/treeman/master/schemas/treeman.schema.json

worktrees:
  root: .worktrees                # default
  setup: on-use                   # default; `on-create` runs setup as soon as a worktree is created

files:                            # what treeman does to paths in each worktree, keyed by path
  .env: copy                      # copied from main (patched per-branch with copy: true + set:)
  node_modules: link              # symlinked from main (shared read-only cache)
  .env.testing:
    set:
      DB_TEST_DATABASE: "myapp_testing_{slug}"

env_sources:                       # credential-resolver READ list
  - .env
  - .env.testing

# The whole `connections:` block is optional — treeman auto-resolves
# credentials from `.env` / `.env.testing` (Laravel `DB_*`,
# Spring-Boot `SPRING_DATASOURCE_*`, MySQL/PG/Redis component vars).
# Declare anything below only when you want to override the auto-
# detected value. `connections` is scope "both": set machine-wide
# defaults in the global config, override per-repo here.
connections:
  mysql:
    host: 127.0.0.1
    port: 3306
    user: root
    password: $MYSQL_ROOT_PASSWORD     # overrides .env DB_PASSWORD
  postgres:
    host: 127.0.0.1
    port: 5432
    user: postgres
    password: $PGPASSWORD
  mongodb: { uri: "mongodb://127.0.0.1:27017" }
  redis:   { url: "redis://127.0.0.1:6379" }
  elasticsearch: { url: "http://127.0.0.1:9200" }

stores:                                   # keyed by store id: [a-z][a-z0-9_]*
  testing:
    engine: mysql                          # mysql|mariadb|tidb|postgres|postgresql|mongodb|redis|elasticsearch|opensearch|s3|sqlite|duckdb
    name: "myapp_testing_{slug}"           # database name, key/index prefix, bucket or file path, per engine
    main: "myapp_testing"                  # optional: the name in the main worktree (main_worktree.enabled)
    dump: { path: storage/dumps/seed.sql.gz }  # resolved in the worktree; a gitignored dump is symlinked from main
    fanout: 0                              # 0 = safe per-engine default (mysql 4, pg GOMAXPROCS, mongo 6, es 8).
                                           # raise only if the server is provisioned (max_connections bumped, etc.).
    prewarm: 0                             # MySQL/Postgres: keep N spare clones pre-restored from the cached
                                           # template; a cache-hit create claims one by renaming it into place
                                           # (ALTER DATABASE … RENAME on Postgres, RENAME TABLE on MySQL;
                                           # size-independent) instead of a full template copy.
                                           # The pool replenishes in the background and is dropped with its
                                           # template on eviction. See `treeman snapshots list` (SPARES column).
    migrate:                               # shell command + env-var redirects (point the CLI at the per-run template DB)
      run: "php artisan migrate --force"   # or a list of commands, each in its own subshell, chained with &&
      env:
        DB_DATABASE: "{name}"
        DB_TEST_DATABASE: "{name}"
    inputs:                                # files folded into the snapshot key; also watched for changes
      - { glob: "database/migrations/**/*.php", label: migrations }
      - composer.lock                      # bare string = glob with no label
    workers: auto                          # parallel-test-runner fan-out: auto | <n> | {count, name}
                                           # auto = one copy per CPU when the detected framework parallelizes per-worker;
                                           # copies are named {name}_test_{n} (myapp_testing_<slug>_test_1, …)

setup:
  # Setup steps run in PARALLEL after files are brought in and BEFORE
  # engine prepare. `run:` takes a string (one command) or a list
  # (commands run in sequence with `&&` — failure short-circuits).
  composer:                             # engine DBs do not exist yet in setup
    run:
      - composer install --no-interaction --prefer-dist
      - composer run-script post-autoload-dump
  node:
    run: yarn install --frozen-lockfile
  frontend:                             # multi-command step with cwd
    cwd: frontend
    run:
      - yarn install
      - yarn build:dev

hooks:
  # Each event key holds a list of actions; actions in the same list run
  # in PARALLEL. `run:` takes a string or a list chained with `&&`.
  ready:                                # fires after engine prepare
    - run: php artisan cache:clear
  delete:                               # fires BEFORE engine drop + git remove
    - run: "echo dropping caches"
  change:                               # filtered by `match:` against input labels
    - match: migrations                    # accepts string or list (e.g. [migrations, seeders])
      run: "echo migrations changed"

debounce_ms: 500                         # file-watcher coalesce window (scope "both")
```

### User-global `~/.config/treeman/config.yaml`

Machine-wide settings. `daemon`, `snapshots`, `logs`, `status`, and
`notifications` are **only** valid here — putting them in a repo
`.treeman.yaml` is a hard error.

```yaml
daemon:
  log_level: info                          # debug | info | warn | error
                                           # (socket path is derived from $XDG_RUNTIME_DIR — not configurable)

snapshots:
  cap_per_repo: 8                          # hard cap per repo, LRU evicts on new generation
  keep_per_source: 500                     # max templates kept per migration-content source
  max_age_days: 30                         # drop templates unused this long (0 = off)
  max_total_gb: 50                         # evict largest-first above this total (0 = off)
  gc_interval_minutes: 60                  # daemon background sweep cadence

logs:
  keep_days: 14                            # daemon prunes the shared event log; 0 keeps forever

durables:                                  # scope "both" — a repo may override
  max_age_days: 30                         # drop per-branch durables unused this long; negative keeps forever

auto_fetch:                                # scope "both" — global default cadence; a repo may opt out
  enabled: true
  interval_minutes: 15

notifications:
  enabled: false                           # desktop banners on worktree lifecycle changes
```

## Templated names

Several config fields are template strings rendered per worktree.
Every token names what it refers to; none refers to a store or port by
position:

| Token | Meaning |
|---|---|
| `{slug}` | `proj_123_33a85ab4` |
| `{slug_dash}` | `proj-123-33a85ab4` |
| `{slug_redis_queue}` | `9` — checksum-derived Redis DB index inside `connections.redis` `db_min`–`db_max` (default 6–15) |
| `{slug_redis_cache}` | `12` — checksum-derived Redis DB index inside the same window, distinct from queue |
| `{port.<slot>}` | the worktree's port in the `ports:` slot (e.g. `{port.octane}`) |
| `{store.<id>.name}` | the store's current name in this worktree |
| `{store.<id>.host}` / `{store.<id>.port}` | where the store is served for this worktree: its connection's address, or its private server while one serves the worktree (MySQL and Postgres stores) |
| `{name}` | the store being built: its rendered name inside its `workers.name`, the database a step runs against inside its own `migrate` / `rollback` / `seed` env |
| `{host}` / `{port}` | the server a step runs against (in a MySQL or Postgres store's step env) |
| `{n}` | worker index, 1-based (only in `workers.name`) |

Where each is valid:

| Field | slug family | `{port.*}` | `{store.*}` | `{name}` `{host}` `{port}` | `{n}` |
|---|---|---|---|---|---|
| `stores.<id>.name`, `.main` | yes | no | no | no | no |
| `stores.<id>.workers.name` | yes | no | no | `{name}` only | exactly once |
| step `env` values | yes | yes | yes | yes | no |
| `files.<path>.set` values | yes | yes | yes | no | no |
| hook `run`, `cwd` | not templated; hooks get environment variables instead | | | | |

A token that names an undeclared store or port slot fails at config
load with the list of declared ones. Store ids and port slot names both
match `^[a-z][a-z0-9_]*$`. The positional and underscore spellings of
earlier versions (`{db:<index>}`, `{db_host:<index>}`,
`{db_port:<index>}`, `{port_<slot>}`, `{target_db}`, `{target_host}`,
`{target_port}`) fail to load with the token that replaced them.

Hooks receive, next to `TREEMAN_MAIN_ROOT`, `TREEMAN_WORKTREE`,
`TREEMAN_SLUG` and `TREEMAN_IS_MAIN`, a `TREEMAN_PORT_<SLOT>` variable
for every allocated port slot and `TREEMAN_STORE_<ID>_NAME` for every
store, plus `TREEMAN_STORE_<ID>_HOST` and `_PORT` where the store has
an address (slot and id upper-cased).

A store's `name` must contain `{slug}` or `{slug_dash}`, so each
worktree gets its own namespace. The file engines are exempt, because
their path resolves inside the worktree. A `workers.name` must contain
`{n}` exactly once; it defaults to `{name}_test_{n}`, the name Laravel's
parallel testing derives. A store's `main` may bind a bare name
(`app_dev`), since the main checkout is a single worktree; an S3 `main`
is held to the same six-character literal prefix as its `name`. Teardown drops exactly the names it owns: the source database,
plus every test clone recorded for it. Each clone name is recorded in the
store before the clone is created, so a clone count that later shrinks
still has its higher-numbered clones dropped, and teardown never lists
the server's databases. Worktrees prepared before treeman recorded clone
names have their live clones recorded by one `treeman doctor --fix
--legacy-sweep` run; their next prepare records only the clones it
creates. For the main worktree that run records the clones of the
checked-out branch and of every other local branch, named from each
store's `main` as prepare names them. A worker count is at most 128;
`workers: auto` stops at 128 on larger machines.

`{store.<id>.name}` is for a step that migrates more than one engine at
once (Laravel runs MySQL and MongoDB migrations in one `php artisan
migrate`), and for `files:` set values, so a store's name is written once. Every
connection the step does not redirect falls through to the worktree's
`.env`, i.e. the dev databases, so point each sibling at its own store.
It resolves after each store's `main` applies, so the main worktree gets
its `main` name and linked worktrees the slugged one:

```yaml
stores:
  app:
    engine: mysql
    name: "app_testing_{slug}"
    migrate:
      run: "php artisan migrate --force"
      env:
        DB_DATABASE: "{name}"
        MONGO_DB_DATABASE: "{store.logs.name}"
  logs:
    engine: mongodb
    name: "logs_testing_{slug}"
```

## Fully declarative — no hidden defaults

treeman runs against what `.treeman.yaml` says, not what it
guesses from filesystem markers. Init helpers (`treeman init`,
`treeman doctor`) inspect the repo and write the corresponding
YAML; once written, those fields are authoritative. If a migration
glob lives somewhere unusual, change `inputs:` and the next prepare
sees it — no recompile, no rebuild of treeman, no per-framework
code path. The same applies to env files: only what
`env_sources:` lists is read.

The built-in framework presets exist solely as init-time templates
and are listed by `treeman doctor`. Copy fields in by hand for
custom layouts.

### When setup runs

A new worktree is **dormant** until its setup is asked for: it has its
checkout, `files:` links and copies, ports and patches, but no setup step
has run and no engine holds anything for it. Setup is the `setup:` steps,
prepare and the `hooks.ready` actions. It runs for a dormant worktree when you ask for it
(`treeman worktree setup`). Once a worktree has
been set up, a branch switch re-runs setup as before; in a dormant
worktree a branch switch only re-applies `files:`, ports and patches,
and an edited input has no database to rebuild. Deleting a dormant
worktree runs no delete hook and connects to no engine.

`worktrees.setup: on-create` restores eager setup: every new worktree
runs its setup right after it is created. The main worktree is always
set up.

## Setup steps and hooks

The `setup:` map declares the worktree's dependency setup. Each key is a
named step matching `^[a-z][a-z0-9_]*$`; steps run in **parallel**, and the
commands inside one step run in **sequence**. A step has `run` (string or
list), `cwd`, `continue_on_error` and the container keys below. Setup runs
after `files:` bring-in + patches and **before the engine databases exist**;
logs are named `setup-<step>.log` in `.treeman-hooks/`.

A step may declare `inputs:` (globs relative to the worktree root whose
contents determine whether it may be skipped) and `outputs:` (literal
paths relative to the worktree root that the step produces). A step is
skipped when it declares inputs, the hash of its definition and matched
input files equals the hash recorded when it last succeeded in this
worktree, and every output exists. A step without inputs always runs.
`treeman worktree finalize --force-setup` (and the MCP `hook_run` tool
with `phase: setup`) ignores the recorded hashes and runs every step.
`treeman doctor` warns when a setup step runs a known package manager
without declaring inputs and suggests its lockfile.

Before a due step with `outputs:` runs in a worktree where none of its
outputs exists, treeman seeds them by reflink from a sibling worktree
when the filesystem supports reflinks between the two: an exact input-hash
match first, otherwise the main worktree, otherwise the most recently
visited set-up worktree that has the outputs. The step always still runs
after seeding and reconciles what was copied, so `outputs:` must be safe
to copy between worktrees and then be reconciled by the step — installed
trees often carry absolute paths, caches or generated metadata that only
the package manager can repair for the new worktree.

Each key under `hooks:` is an event name, and its value is a list of
**actions**. Actions in the same list run in **parallel**; the `run:` field
inside one action is the action's command list — commands chain sequentially
with `&&` so the first non-zero exit aborts the rest of that action. Every
step and action must be a mapping with at minimum a `run:` field
(bare-string entries like `"composer install"` were removed in 2.x).

```yaml
setup:
  composer:
    run: "composer install --no-interaction"
  node:
    run: [yarn install, yarn build]
    cwd: frontend

hooks:
  ready:
    # single-command action — `run:` is a string
    - run: "php artisan cache:clear"

    # action that pins cwd (host-side) and runs ONE command
    - cwd: frontend
      run: "yarn build"

    # multi-command action — commands chain with &&, abort on first failure
    - cwd: frontend
      run:
        - "yarn install"
        - "yarn build:dev"
```

Available events: `ready`, `checkout`, `delete`, `deleted`, `reset`,
`change`. Setup runs before treeman touches its managed engines; `ready`
runs after engine prepare. Worktree creation is async-dispatched: the CLI
returns a queued result, while the daemon waits for each phase before
proceeding to the next lifecycle phase.

`delete` runs in the checkout before it is removed. `deleted` runs after
the checkout is gone, once the background engine cleanup has dropped the
worktree's databases, so its actions run with the repo root as cwd and
their logs go under `$XDG_STATE_HOME/treeman/lifecycle-logs/`, as for a
worktree removed with plain `git worktree remove`. `TREEMAN_WORKTREE` and
`TREEMAN_SLUG` still name the deleted worktree.

### Flushing caches after a branch switch or reset

A `per: branch` store keeps the same active name (`app_<slug>`)
across branch switches and `treeman db reset`, so an application cache
that hashes the database name into its keys (Laravel Lada cache, a
Redis-backed query cache) keeps serving results from the old contents.
Two triggers fire once the data under that name has changed:

- `checkout` runs last in the finalize a branch switch re-runs: after
  engine prepare has finished the per-branch capture/restore and
  after `ready`. Its actions see the new branch's restored data. A switch
  made while a finalize is running fires it once the queued re-run
  completes; a re-run that fails, or is deferred by a merge or rebase in
  progress, does not fire it. A failing `checkout` action is recorded and
  logged but does not fail the finalize.
- `reset` runs after `treeman db reset` (and the MCP `db_reset` tool) has
  re-seeded every reset namespace, after `ready`. Its runs are recorded
  under `treeman logs hooks` like any other phase.

```yaml
hooks:
  checkout:
    - run: php artisan lada-cache:flush --no-interaction
  reset:
    - run: php artisan lada-cache:flush --no-interaction
```

`setup` and the hook events can also be run on demand with
`treeman hook run <event>` (for example `treeman hook run checkout` /
`treeman hook run reset`).

### Optional hook failures

Hooks are fatal at lifecycle barriers by default: a failed `setup` step
prevents database preparation, and a failed `ready` action fails finalize.
Set **`continue_on_error: true`** on an independent step or action to
allow its non-zero command exit without aborting subsequent phases:

```yaml
setup:
  composer:
    run: "composer install --no-interaction --no-scripts"
  frontend:
    cwd: frontend
    run: "npm ci"
    continue_on_error: true
hooks:
  ready:
    - run: "composer install --no-interaction"
```

Here an invalid frontend lockfile still fails `npm ci`, but databases are
prepared and `ready` actions run if the required Composer install
succeeds. Keep prerequisites for database migrations fatal. The setting
applies to the whole step or action, not individual commands. Commands still
short-circuit on failure, sibling steps/actions still run in parallel, and
the daemon still **waits** for completion: this is non-fatal, not
fire-and-forget execution.
Omitting the field or setting it to `false` preserves fail-fast behavior.
Rendering/container-resolution errors, process launch errors, and lifecycle
cancellation are not suppressed.

The failed exit code and captured output remain in hook history. The daemon's
create completion summary (`worktree:create:end` in `treeman logs tail --follow`)
reports non-fatal failures with commands and hook log IDs. `treeman worktree show`
displays **ready (warnings)** with that summary; `treeman logs hooks --all --show ID`
retrieves the failed hook runs and their full output. The immediate
create response only reports that setup was queued, since hooks finish later.
A successful retry with `treeman worktree setup` clears the current warning
state without erasing historical failures. Standalone hook runs continue to
report actual exit codes, including opted-in failures.

### The `setup:` contract

`setup:` runs after `files:` bring-in + patches but **before the engine
databases exist**. Dependency installs belong there so `migrate` finds
`vendor/` — but a package manager whose post-install script boots the
framework (Laravel's `post-autoload-dump` → `artisan package:discover` /
`vendor:publish`, an npm `postinstall` that calls the framework CLI)
connects to a database that is not there yet and dies with
`SQLSTATE[HY000] [1049] Unknown database`.

It fails *intermittently*: only the boots that happen to touch the DB
break, so the same config can pass eight creates and fail the ninth —
after paying the full cold install first. `treeman doctor` now warns on
this shape (`hooks` check) instead of letting you discover it from a
two-minute failure.

Two working recipes for a Laravel repo. Pick one:

```yaml
# A — split it: resolve deps early (so migrate sees vendor/), run the
#     boot scripts once the databases exist.
setup:
  composer:
    run: "composer install --no-interaction --no-scripts"
hooks:
  ready:
    - run: "composer install --no-interaction"      # scripts armed, DB exists
    - run: "yarn install --frozen-lockfile"
```

```yaml
# B — move it: the whole install after engines. Simpler; only valid when
#     nothing in the migrate/seed step needs vendor/ before it runs.
hooks:
  ready:
    - run: "composer install --no-interaction"
    - run: "yarn install --frozen-lockfile"
```

`--no-scripts` (composer) / `--ignore-scripts` (npm, yarn, pnpm, bun) is
what disarms the boot. An inline env guard on the step
(`DB_DATABASE=… composer install`) counts as deliberate too and silences
the doctor warning.

Per-step env vars are only available on `stores.<id>.migrate.env`
and `stores.<id>.seed.env` (the framework-runner step), not on
hook actions. Use the inherited shell environment + `cwd:` to
control hook subprocesses.

### Running steps and hooks inside a container

Setup steps and hook actions accept a `container:` (or `compose_service:`)
directive that wraps every command in `<engine> exec` so the command runs
inside the named container rather than on the host. Useful for
`composer install`, `npm ci`, `php artisan migrate`,
`bundle install`, … that depend on the dev container's toolchain.

```yaml
setup:
  composer:
    run: "composer install"
    container: myapp-php
hooks:
  ready:
    # Single-command action, in a named container.
    - { run: "composer install", container: myapp-php }

    # Multi-command action, in a compose service.
    - compose_service: app
      compose_project: myapp
      run:
        - "npm ci"
        - "php artisan migrate"
```

A step or action takes the same container keys as a connection block
(`container`, `compose_service`, `compose_project`, `container_engine`,
`container_network`; see [Connecting to DBs in a container](#connecting-to-dbs-in-a-container)),
so a container resolves identically for setup, hooks and engines.

`action.cwd` becomes `-w <cwd>` on the `exec` call (interpreted
inside the container's filesystem). Leave unset to use the
container's `WORKDIR`.

Any other key in an action is an error naming the keys an action
accepts. The removed `engine:` key reports `rename it to
container_engine:`, and `in_container:` reports `rename it to
container:`.

### Hook environment variables

Every hook subprocess inherits the user's `worktree create`-time env (PATH,
shims, `.env`-loaded vars). When `direnv` is on that PATH, the environment of
the directory the command runs in is applied on top, exactly as direnv's shell
hook would on `cd`, so tools that only a `.envrc` provides (`use flake`,
`layout php`, …) resolve without wrapping each command in `direnv exec`. The
same environment applies to every store's `migrate`, `rollback` and
`seed` step. A `.envrc` that direnv refuses to load (blocked, or failing)
fails the hook or step with direnv's message; run `direnv allow` in the
worktree, or whitelist the worktree root in `direnv.toml`.

Loading the environment is limited to 10 minutes. A cold `use flake` build
can take longer; the error then says that the load timed out, after how long,
and what the limit was. The nix daemon keeps building after the timeout, so
treemand re-runs a create that failed this way on its own, up to three times
(after 30 seconds, 2 minutes and 8 minutes). Until a create's
setup step has succeeded, prepare refuses to run against the worktree
(`treeman db prepare`, `treeman db reset`, the MCP prepare tools, watch re-prepares):
its migrate steps would run without what setup installs.

Hooks additionally get four scoping variables treeman sets unconditionally:

| Variable           | Value                                                                  |
| ------------------ | ---------------------------------------------------------------------- |
| `TREEMAN_MAIN_ROOT`| Absolute path of the repo root (`git rev-parse --show-toplevel`).      |
| `TREEMAN_WORKTREE` | Absolute path of the worktree firing the hook.                         |
| `TREEMAN_SLUG`     | The slug used to name resources for this run (e.g. `kon_1234_1a2b3c4d`, `main_develop_5e6f7a8b`). |
| `TREEMAN_IS_MAIN`  | `"1"` when the firing worktree is the repo root with main-worktree enabled, else `"0"`. Branch on this to skip dev-only setup on linked worktrees, or vice versa. |

`change` hooks additionally receive `TREEMAN_WATCH_PATH`,
`TREEMAN_WATCH_LABEL`, `TREEMAN_WATCH_ENGINE`, `TREEMAN_WATCH_DB_NAME`
so the script can branch on the trigger details.

```yaml
hooks:
  ready:
    - run: |
        if [ "$TREEMAN_IS_MAIN" = "1" ]; then
          composer install --no-dev
        else
          composer install
        fi
```

## Main worktree

By default, treeman only manages **linked** worktrees under
`worktrees.root`. The repo root checkout is invisible to the
watcher — branch switches there don't trigger prepare, and the
checkout doesn't get its own per-branch databases.

`main_worktree:` opts the repo root into the same lifecycle. Once
enabled, flipping a branch at the repo root produces per-branch
databases keyed by `main_<branch>_<tag>`, where the tag is a hash of
the exact branch name (instead of every non-ticket
branch collapsing to one path-hash slug), and the checkout / change /
setup / ready hooks fire against the repo root the same way they do for
linked worktrees.

```yaml
main_worktree:
  enabled: true
stores:
  app:
    engine: mysql
    name: "app_{slug}"     # linked worktrees
    main: "app"            # the repo root: the bare name its .env already uses
    per: branch
```

A store's `main` names it in the main worktree; without one the main
worktree renders `name` against its `main_<branch>_<tag>` slug. A
`per: branch` store needs a slug-free `main` once the main worktree is
enabled, because the repo root's `.env` is not patched. The main
worktree uses the store's own `workers` and `fanout`, with worker names
derived from `main` (`app_test_1`, …).

A port slot can declare the main worktree's fixed port next to the
range for linked worktrees. The main port must lie outside the range
and be unique across slots; `{port.<slot>}` resolves to it in the main
worktree, and a slot without `main` is a render error there.

```yaml
ports:
  web:    {range: [8001, 8100], main: 8000}
  assets: {range: [3001, 3100], main: 3000}
  ws:     [6002, 6100]
```

Flip on with `treeman main enable` — this patches `.treeman.yaml`,
asks the daemon to reload, then dispatches a finalize against the
repo root so setup and ready hooks run immediately. Reverse with
`treeman main disable` (config flag flips, watcher stops, databases
remain). Add `--purge` to drop every per-branch DB the
`main_<branch>` slug owns across all local branches.

`treeman worktree show main` reports the main worktree's identity,
enrollment state and branch-aware slug.

## Services

`services:` declares a worktree's long-running processes — app server,
asset dev server with hot reload, websocket server, queue worker — keyed
by service id (matching `^[a-z][a-z0-9_-]*$`). Nothing runs while the
worktree is idle: treemand listens on each service's public port and
starts its process when a connection arrives.

Inspect and control them with `treeman service ls` (or `ls --all`),
`up`, `down`, `restart`, `logs` and `open` — see the
[CLI reference](cli.md#treeman-service).

```yaml
ports:
  web:    {range: [8001, 8100]}
  assets: {range: [3001, 3100]}
  ws:     {range: [6002, 6100]}

services:
  web:
    run: php artisan serve --port=$PORT
    port: web                  # a slot from `ports:`; the public port clients use
    idle: 10m                  # stop this long after the last connection closed. Default 10m. `never` keeps it up
    busy: ./bin/busy           # optional: exit 0 to keep running past idle, 1 to stop
    ready: 60s                 # how long start plus first accept may take. Default 60s
    stop: 10s                  # SIGTERM-to-SIGKILL grace. Default 10s
    cwd: .                     # relative to the worktree root
    env:                       # values are templates
      APP_URL: "http://localhost:{port.web}"
  assets:
    run: pnpm dev --port $PORT
    port: assets
  ws:
    run: php artisan reverb:start --port=$PORT
    port: ws
  queue:
    run: php artisan queue:work
    with: web                  # no port of its own: runs while `web` runs
    wake:
      redis:
        db: "{slug_redis_queue}"
        keys: "app-{slug}:queues:*"
```

Rules:

- A service has a `port:`, a `with:`, or both.
  - `port:` names a slot from `ports:`. Treeman listens on the
    worktree's port in that slot and starts the service when a
    connection arrives.
  - `with: <service>` starts this service whenever that service starts
    and stops it when that service stops, unless it also has `wake:`
    (see below). For a service that also has a
    port, this pre-warms it. `with:` may not form a cycle, must name an
    existing service, and that service must have a port directly or
    through its own `with:` chain's root. A port slot is used by at most
    one service.
- `run:` is one long-running command line, executed with `/bin/sh -c`.
  It must stay in the foreground.
- The process is told where to listen through `$PORT`, a free loopback
  port chosen at each start. **It must not bind the public port:**
  treeman holds that port and relays connections to the process. Every
  other reference — patched files, URLs, other services — keeps using
  the public port, via `{port.<slot>}`.
- A service with a port on the main worktree needs its slot to declare
  `main:`; otherwise the service is not available there and `treeman
  doctor` says so.
- `cwd:` is relative to the worktree root and must stay inside it.
- `wake:` starts a portless service from an external event. While the
  anchor runs, the service follows the anchor and the wake timer is
  ignored. When the anchor does not run, a matching event starts the
  service, and it stops `idle:` after the last matching event. When the
  anchor stops, a running wake service does not stop with it: it
  switches to wake semantics and stops `idle:` after the last matching
  event, the idle clock starting at the anchor's stop. A job that is
  still running is not killed because the anchor idled out.
- Environment of the process: the worktree's hook environment, `PORT`,
  the `TREEMAN_*` variables (including `TREEMAN_PORT_<SLOT>` and
  `TREEMAN_STORE_<ID>_*`), then the rendered `env:` map. Values in
  `env:` accept the slug placeholders, `{port.<slot>}` and
  `{store.<id>.*}`.
- `busy:` keeps a service that is still working from being stopped for
  idleness (see below).

### Keeping a busy service running

`idle:` measures connections (or, for a wake service, matching events),
which suits a web or websocket server. A queue worker can be in the
middle of a long job with no connection and no event. `busy:` is a
command line that treemand runs when the idle timer fires, before it
stops the service:

```yaml
services:
  queue:
    run: vendor/bin/laraveld queue --grace 10m
    with: octane
    wake:
      redis: {db: "{slug_redis_queue}", keys: "app-{slug}:queues:*"}
    busy: vendor/bin/laraveld status --busy
    idle: 10m
    stop: 11m
```

- Exit 0 means busy: the service keeps running and is checked again
  after another `idle:`.
- Exit 1 means not busy: the service stops for idleness as it would
  without `busy:`.
- Any other exit, a run longer than 30s or a failure to start the
  command keeps the service running and reports the error, with the
  command's output, as a `service:error` event and in the `error` of
  `treeman service ls`. A broken check is loud and never kills work.
  A check should exit 1, not fail, when it can tell nothing is running.
- The command runs like `run:`: `/bin/sh -c` in `cwd:` with the
  service's environment, including `$PORT` while a service with a port
  runs.
- `busy:` is valid only on a service that stops for idleness: one with
  `port:` or `wake:` and an `idle:` other than `never`. A portless
  follower without `wake:` stops with its anchor, so give the anchor
  the `busy:` check instead.
- Keep `stop:` above the worker's own shutdown grace, so a stop that
  does happen lets a running job finish.

### Waking a portless service from Redis

A queue worker has no port of its own, so `with: web` runs it only
while `web` runs. `wake.redis` wakes it from Redis keyspace activity
instead: a push to a matching queue key starts the worker even when the
app is down, and the worker stops `idle:` after the last matching event.
The anchor is not started by a wake event; `with:` still starts the
worker with the anchor and keeps it running while the anchor runs. When
the anchor stops, the worker keeps running and stops `idle:` after the
last matching event (counting from the anchor's stop if none came
since), so a long job is not cut off when the app goes quiet.

Keyspace events fire only on writes, so a single job that runs longer
than `idle:` produces no events while it runs. Give the worker a
[`busy:` check](#keeping-a-busy-service-running) so a running job keeps
it up, and `stop:` above the worker's own shutdown grace.

```yaml
connections:
  redis: redis://127.0.0.1:6379/0
services:
  queue:
    run: php artisan queue:work
    with: web
    wake:
      redis:
        connection: default     # optional named `connections.redis` block
        db: "{slug_redis_queue}" # logical DB index to watch
        keys: "app-{slug}:queues:*"
    idle: 5m
```

- `wake:` is valid only on a service without a `port:`.
- `connection:` names a block under `connections.redis`; omitted uses
  the singular `connections.redis` block.
- `db:` renders to an integer inside the connection's `db_min`..`db_max`
  window.
- `keys:` is a non-empty Redis glob pattern; it accepts only the slug
  family of template placeholders.

Redis keyspace notifications must carry `K` and the list and sorted-set
classes `l` and `z` (`A` covers the classes, not `K`), so the setting is
`notify-keyspace-events Klz` or a superset. treemand reads the current
value with `CONFIG GET` and sets the union with `Klz` through
`CONFIG SET`. On a managed Redis that refuses `CONFIG`, it emits one
`service:error` naming the exact setting to apply and leaves wake
disabled; `with:` keeps working.

The setting has a cost: while it is on, Redis publishes one keyspace
message for every write to a watched key class, whether or not any
worktree is watching it. Wake is an optimisation on top of `with:` —
use it for services that must react to work while their anchor is down,
not as a replacement for `with:`.

### The `$PORT` contract

The process listens on `$PORT`, a loopback port treeman chooses at each
start; the service's public port stays owned by treemand so it can
accept, relay and idle-stop connections. A common mistake is invoking a
dev server without `--port=$PORT` (or `-p $PORT`, or passing `$PORT` to
`runserver`) so it binds its default or configured public port. Because
treemand already listens there, the process exits immediately with an
address-already-in-use error — for example Laravel prints `Failed to
listen on 127.0.0.1:8000` / `Address already in use`, and the same
`bind: address already in use` reaches the service log for Node,
Python and Rails servers. `treeman logs` records a `service:error` for
that service. Pass `$PORT` to the dev server's port flag and point all
other URLs at `{port.<slot>}`.

Validation rejects an invalid description at config load, naming the
service and the rule: a service with neither `port:` nor `with:`, an
unknown port slot, a slot used by two services, a `with:` cycle or
unknown target, `wake:` on a service with a port, a `wake.redis` db
outside the connection's window or keys template using a non-slug
placeholder, a malformed or non-positive duration, an absolute `cwd:`
or one escaping the worktree, and an env template using an unknown
placeholder.

A connection to a service of a **dormant** worktree runs the worktree's
setup first while the connection is held open, so the first request
takes as long as setup does. The `ready:` timeout covers the service
process, not that setup; setup is bounded by the finalize watchdog and
the client decides how long it waits. Running `treeman worktree
finalize` ahead of time avoids the wait. When setup fails, the held
connections close, `service:error` carries the setup error, the
worktree reads `error`, and later connections fail without rerunning
setup until a `treeman worktree finalize` succeeds.

## Example: per-stack `stores:` entries

`treeman init` writes these for you when it detects the matching
framework. Copy + paste under the `stores:` map of an existing
`.treeman.yaml` to add a stack.

**Rails + Postgres** (db/migrate, Gemfile.lock invalidates):

```yaml
test:
  engine: postgres
  name: "myapp_test_{slug}"
  migrate:
    run: "bin/rails db:migrate"
    env: { DB_NAME: "{name}" }
  inputs:
    - { glob: "db/migrate/**/*.rb", label: migrations }
    - Gemfile.lock
  workers:
    count: auto           # auto = one copy per CPU (framework detected, not worker-config parsed)
    name: "myapp_test_{slug}_w{n}"
```

**Django + Postgres** (auto-discovered app `migrations/` dirs):

```yaml
test:
  engine: postgres
  name: "myapp_test_{slug}"
  migrate:
    run: "python manage.py migrate --noinput"
    env: { DB_NAME: "{name}" }
  inputs:
    - { glob: "**/migrations/[0-9]*_*.py", label: migrations }
    - poetry.lock
    - Pipfile.lock
    - requirements.txt
  workers:
    count: auto           # auto = one copy per CPU (framework detected, not worker-config parsed)
    name: "myapp_test_{slug}_w{n}"
```

**golang-migrate + Postgres**:

```yaml
test:
  engine: postgres
  name: "svc_test_{slug}"
  migrate:
    # The CLI needs -path + -database; pull the DSN from
    # DATABASE_URL so treeman's per-run substitution can swap the
    # database portion.
    run: 'migrate -path migrations -database "$DATABASE_URL" up'
    env:
      DATABASE_URL: "postgres://user:password@127.0.0.1:5432/{name}?sslmode=disable"
  inputs:
    - { glob: "migrations/**/*.up.sql", label: migrations }
    - { glob: "services/*/migrations/**/*.up.sql", label: migrations }
    - go.sum
  workers:
    count: 4              # explicit count; Go's `-parallel` is per-package
    name: "svc_test_{slug}_w{n}"
```

**sqlx-cli + Postgres** (sqlx allows in-place migration edits — content hashing catches them):

```yaml
test:
  engine: postgres
  name: "app_test_{slug}"
  migrate:
    run: "sqlx migrate run"
    env:
      # sqlx-cli reads DATABASE_URL natively.
      DATABASE_URL: "postgres://user:password@127.0.0.1:5432/{name}?sslmode=disable"
  inputs:
    # every matched file is content-hashed, so an in-place edit
    # moves the fingerprint and rebuilds the snapshot.
    - "migrations/**/*.sql"
    - "crates/*/migrations/**/*.sql"
    - Cargo.lock
  workers: auto           # copies named app_test_<slug>_test_<n>
```

## Private MySQL servers

Restoring a MySQL schema with hundreds of tables into N test clones is
DDL-bound, and the shared server serialises that DDL: a worktree waits
minutes for databases that hold almost no data, and deleting it drops
them all again. `server: private` on a MySQL store with `workers`
serves each linked worktree's copy from a private mysqld instead.

- Once per migration fingerprint, treeman builds a **template datadir**
  in a private mysqld that runs the shared container's image with its
  `sql_mode`, charset, collation and accounts, and without fsync. It
  loads the dumps and migrates, or, when the datadir of an ancestor
  fingerprint exists, copies that and applies only the new migrations,
  then clones the source into the test clones and shuts down cleanly.
  A worktree's setup, and every re-prepare after a migration change or
  a branch switch, builds this template and nothing else: no database
  is created on the shared server for the worktree.
- treemand listens on the worktree's `port` slot, at
  `127.0.0.1:<port>`, from the moment the worktree exists. The **first
  connection** gets a reflink copy of the template datadir and a
  private mysqld booted on it, in about a second; treemand relays the
  connection to it. The worktree's files point at that fixed address
  and are never re-patched.
- When the last connection has been closed for `idle` (default `10m`),
  the server and its datadir are removed. The next connection starts
  again from the template, so test data never carries over between
  runs. A server still serving an older fingerprint after a migration
  change stops as soon as its last client disconnects (an
  `ephemeral:stale` event says when clients keep it serving).
- The main worktree keeps using the shared server: its files are not
  patched. Deleting a linked worktree removes its private server and
  opens no connection to the shared server for that store. No private
  server survives a daemon restart.

The first connection to a **dormant** worktree, or to one whose
fingerprint no template exists for yet, waits for the setup and the
template build (`ephemeral:template:start` in `treeman logs`) before
the server greets it, and a client with a short read timeout may give
up first. `treeman worktree setup` ahead of the first test run does
that work up front.

`files:` patches must reach the database through tokens, so treeman can
point them at whichever server serves it, and the steps must target the
server they run against. `port` names the `ports:` slot of the private
server, `idle` how long it outlives its last client, and the connection
must be a container (or compose service) whose image the private server
runs:

```yaml
connections:
  mysql: {host: 127.0.0.1, port: 3306, user: root, container: app-mysql}
ports:
  mysql_test: {range: [33060, 33159]}
stores:
  test:
    engine: mysql
    name: "app_testing_{slug}"
    server: private
    port: mysql_test
    idle: 10m
    workers: auto
    migrate:
      run: php artisan migrate --force
      env: {DB_DATABASE: "{name}", DB_HOST: "{host}", DB_PORT: "{port}"}
files:
  .env.testing:
    format: dotenv
    set: {DB_DATABASE: "{store.test.name}", DB_HOST: "{store.test.host}", DB_PORT: "{store.test.port}"}
```

Inside a private server the databases carry a fixed pseudo slug, so one
template datadir serves every worktree; in a linked worktree
`{store.<id>.name}` renders that name, and `{store.<id>.host}` /
`{store.<id>.port}` the address treemand listens on. Template datadirs live next
to the treeman store and are removed with their snapshot.

## Credential resolution from .env

treeman reads env files **only when** `env_sources:` is declared.
There is no implicit default — the runtime never reads files you
didn't list. `treeman init` writes an `env_sources:` block matching
the framework it detected (Laravel → `.env.testing` etc.); edit the
list to suit.

```yaml
env_sources:                # files read in order, last wins
  - .env
  - .env.testing        # baseline for tests
  - .env.testing.local  # per-dev overrides
```

Relative paths resolve against the repo root; absolute paths are
honoured as-is so you can pull from outside the repo (e.g. a
shared secret store).

When `env_sources:` resolves to a non-empty environment, the
resolver fills any unset fields in the `connections:` block.
Supported flavours per engine:

| Engine | Env vars treeman reads (first non-empty wins) |
|---|---|
| MySQL | `DB_TEST_*` → `DB_*` (Laravel); `MYSQL_URL`; `SPRING_DATASOURCE_URL` (jdbc:mysql://…) + `SPRING_DATASOURCE_{USERNAME,PASSWORD}`; `MYSQL_PASSWORD` / `MYSQL_PWD` |
| Postgres | `DB_TEST_*` → `DB_*` (Laravel); `DATABASE_URL`; `PG*` (`PGHOST`, `PGPORT`, `PGUSER`, `PGPASSWORD`); `SPRING_DATASOURCE_URL` (jdbc:postgresql://…) |
| MongoDB | `MONGODB_URI` / `MONGO_URL` / `DATABASE_URL`; `MONGO_DB_HOST` + `MONGO_DB_PORT` composed; `SPRING_DATA_MONGODB_*` |
| Redis | `REDIS_URL`; `REDIS_HOST` + `REDIS_PORT` + `REDIS_PASSWORD` composed; literal `null` / `(null)` passwords skipped |
| Elasticsearch | `ELASTICSEARCH_URL` / `ELASTICSEARCH_HOSTS` (auto-prefixes `http://` if missing) |

Practical effect: a Laravel repo whose `.env.testing` carries the
canonical `DB_HOST=mysql / DB_USERNAME=root / DB_PASSWORD=secret`
needs **no** `connections:` block in `.treeman.yaml`. The same
goes for Spring-Boot apps with `SPRING_DATASOURCE_URL`, etc.

YAML always wins where present — declare a field only when you
want to override the env value.

## Connecting to DBs in a container

If your MySQL / Postgres / Mongo / Redis / Elasticsearch runs in a
container, set `container:` (raw container name) or
`compose_service:` (docker-compose service name) on the connection
block. treeman runs `<engine> inspect` and dials whichever of these
works:

1. **Published host port** — `127.0.0.1:<HOST_PORT>` when
   `-p HOST:CONTAINER` / `ports:` publishes the in-container port.
   Cross-platform; works on macOS, Windows, Linux, Colima,
   OrbStack, Docker Desktop, Podman, nerdctl, finch, lima.
2. **Bridge-network IP** — falls back to the container's IP on the
   chosen network (Linux + OrbStack route this directly).
3. **`host.docker.internal`** — final fallback when treeman is
   running *inside* a container and the configured host isn't
   reachable.

Lookups are cached for 30s; a connection failure auto-invalidates
so a container restart settles within one retry.

```yaml
connections:
  mysql:
    container: myapp-mysql        # raw container name (`docker run --name`)
    container_engine: docker      # docker | podman | nerdctl | finch | …
    container_network: myapp_net  # optional: pin which network's IP to use
    port: 3306                    # internal port; defaults to engine default
    user: root
    password: $MYSQL_ROOT_PASSWORD   # or omit — see "Container env" below

  postgres:
    compose_service: db           # docker-compose service name (alternative to container:)
    compose_project: myapp        # defaults to $COMPOSE_PROJECT_NAME if unset
    user: postgres

  mongodb:
    container: myapp-mongo
    uri: "mongodb://placeholder:27017"   # host:port rewritten at dial time
```

**Container env autodiscovery.** When `password:` is unset and
the resolver still has no password from env files, treeman pulls
`MYSQL_ROOT_PASSWORD` / `POSTGRES_PASSWORD` straight out of the
container's `Config.Env`. Skip the password block when you've
already declared the secret on the container itself.

**Engines.** Anything that supports `inspect` and `ps --filter
label=...` works — `docker`, `podman`, `nerdctl`, `finch`. Default
is `docker`. OrbStack users keep the default — its CLI is a docker
symlink, so `container_engine: docker` already drives it.

**Running treeman inside a devcontainer.** treeman detects
`/.dockerenv`, `/run/.containerenv`, `REMOTE_CONTAINERS=true` and
`DEVCONTAINER=true`. When inside a container, the inspect path is
skipped if the engine socket isn't reachable — your configured
`host:` is used as-is, so on a shared compose network just write
the sibling service name (`host: db`) and it resolves via the
compose-provided DNS. As a last resort `host.docker.internal` is
probed before erroring.

## Alternate global config

Use `treeman --config ./config.yaml <command>` or
`TREEMAN_CONFIG=./config.yaml treeman <command>` to add an explicit
config layer on top of the regular layers. A non-empty flag wins over
`TREEMAN_CONFIG`; empty values fall through to the next source, then to
`$XDG_CONFIG_HOME/treeman/config.yaml` (or `~/.config/treeman/config.yaml`).
Relative override paths resolve from the invocation's working directory.
An explicitly selected missing file is an error; a missing default file
still uses built-in defaults. The regular global file is read first, then
the repo / repo-local / worktree-local layers, and the explicit file is
merged last.

The default global file accepts only global and shared keys. An explicit
file may also carry repo-scoped keys (`stores`, `files`, `hooks`,
`main_worktree`, `env_sources`), so a checkout without a `.treeman.yaml`
of its own, such as a CI build, can be driven by one committed file:
`treeman --config ci/treeman.yaml prepare --no-daemon`.

The override applies only to config loaded by that foreground invocation.
It is not sent over RPC: an already-running daemon, its watchers, and
jobs executed by it retain the daemon's own config. Auto-started daemons
(and `treeman daemon start`) do not inherit `TREEMAN_CONFIG` from the CLI.
To deliberately configure a daemon, start `TREEMAN_CONFIG=/absolute/config.yaml
treemand` directly or set that environment in its service definition.
