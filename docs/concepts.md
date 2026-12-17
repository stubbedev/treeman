# Concepts

## Worktrees and the registry

treeman manages **linked worktrees**: the extra checkouts `git worktree
add` creates, by default under `.worktrees/` in the repository. Every
worktree treeman creates or adopts gets a row in its SQLite registry,
which also holds the event log, the snapshot table and port
allocations. `treeman registry register` adopts a worktree created
without treeman.

The main checkout is left alone unless you opt it in; see
[the main worktree](#the-main-worktree).

## Slugs

Every worktree has a **slug**, the identifier all of its per-worktree
names are rendered from. It is derived, never stored by hand:

| Worktree | Slug | Example |
|---|---|---|
| directory name contains a ticket key (`[A-Z]+-\d+`) | ticket + path tag | `proj_123_33a85ab4` |
| anything else | path tag | `wt_33a85ab4` |
| main checkout (when enrolled) | branch + branch tag | `main_develop_1ed51c85` |

The tag is a hash of the worktree's path (or, for the main checkout, of
the branch name), so two worktrees never share a slug.
`TREEMAN_SLUG_SUFFIX` folds an extra value into every tag, which keeps
concurrent CI jobs apart. `treeman doctor --json` reports the slug for the
current path (and `treeman worktree get slug` for a registered worktree).

A linked worktree's slug is derived once, when it is registered, and
then stays with its registration. A worktree moved with
`git worktree move` keeps its slug, and with it its databases and
patched `.env`: `treeman doctor` reports it as moved, and
`treeman registry repair` (or `treeman registry register <new path>`)
moves the registration. A worktree whose registration was dropped and
created anew can take its old slug back with
`treeman registry register --slug <old slug> <path>`.

Config fields such as a store's `name` reference the slug through
[template tokens](configuration.md#templated-names):
`myapp_testing_{slug}` becomes `myapp_testing_proj_123_33a85ab4`.

## Namespaces per engine

Each store under `stores:` gets its own namespace per worktree. treeman
talks to the engines over their wire protocols (Go `database/sql`, the
official MongoDB, Redis and Elasticsearch SDKs); it never shells out to
`mysql`, `psql`, `mongosh` or `redis-cli`.

| Engine | Aliases | Isolation |
|---|---|---|
| MySQL | `mariadb`, `tidb` | separate database |
| PostgreSQL | `postgresql` | separate database |
| MongoDB | | separate database |
| Redis | `valkey`, `dragonfly` | key prefix in DB 0 |
| Elasticsearch | `opensearch` | index-name prefix |
| S3-compatible storage | | per-worktree bucket (lifecycle only) |
| SQLite | `duckdb` | separate file |

## The prepare pipeline

`db prepare` brings a worktree's stores up to date. For each store:

1. **ensure**: create the namespace if it is missing.
2. **dump**: load the configured seed dump.
3. **migrate**: run your migrate (and seed) command against it, with
   env overrides pointing the command at the per-run database.
4. **snapshot**: keep the result as a cached template.
5. **replicate**: clone the template into the worktree's database and
   its parallel-test clones.

Steps 2–4 are skipped on a cache hit. The snapshot key is a content
fingerprint of the engine and its version, the dump, and every file
listed under `inputs:` (migrations, lockfiles). It does not include the
branch or the database name, so every worktree whose inputs match
reuses one template, and creating the tenth worktree of a branch costs a
clone, not a migration run. Changing an input moves the fingerprint and
the next prepare rebuilds. See [snapshots](snapshots.md) for the cache
and its retention rules.

## Lifecycle

`treeman worktree create` checks the branch out, applies its `files:`
links, copies and patches, allocates ports and registers the worktree. The
worktree is then **dormant**: it does checkout-level work only, in
about a second and without waiting for a lifecycle slot. Its setup runs
on first use:

1. `setup` steps (dependency installs; steps run in parallel)
2. prepare
3. `hooks.ready` actions (anything that boots the app)

| Trigger | Why it counts as use |
|---|---|
| `treeman worktree setup` | explicit request |
| `treeman worktree create --setup` | explicit request at create |
| `treeman go` (any selector: branch, `-`, `main`, a path) | a person is about to work there; setup starts in the background and the `cd` happens at once |
| `treeman db prepare`, `treeman db reset` (CLI and MCP) | they need databases; dependencies are installed first |

`worktrees.setup: on-create` sets every new worktree up right away
instead. A worktree created by `git worktree add`, by `treeman worktree
create` without `--setup`, or by a script that never visits it stays
dormant. A branch switch re-runs setup only in a worktree that has been
set up.

Deletion mirrors it: `hooks.delete` actions in the checkout,
then the checkout removal, which frees the path and the ports and ends
the delete. The database drops and the `hooks.deleted` actions
follow as a background engine cleanup under a lifecycle slot; the hooks
run with the repo root as cwd, since the checkout is gone. Re-creating
the same branch meanwhile is fine: its prepare waits for the cleanup to
finish, so a `per: branch` store resumes the data the deleted
worktree captured. `treeman worktree delete --foreground` returns once
the cleanup is done too. A cleanup a daemon restart cut off resumes
when the daemon starts again. A dormant worktree has nothing to undo,
so its delete is the checkout removal alone: no hook, no engine
connection, no lifecycle slot. `checkout` hooks
fire on a branch switch, once the finalize it re-runs has restored the
new branch's per-branch data; `hooks.reset` actions fire after
`treeman db reset` has re-seeded; `hooks.change` actions fire when a
watched input changes. Actions in one hook list run in parallel.

`treeman status`, `treeman worktree list` and the MCP status tool report
each worktree as one of:

| State | Meaning |
|---|---|
| `dormant` | checked out, setup not run yet; it runs on first use (`treeman go`, `db prepare`, `worktree setup`) |
| `queued` | a create or delete is waiting for one of the daemon's `daemon.lifecycle_slots` (default 3) |
| `preparing` | a create, `db prepare` or `db reset` is running |
| `ready` | the last create, prepare or db reset succeeded |
| `deferred` | paused while a merge, rebase, cherry-pick or revert is in progress; resumes when it finishes |
| `error` | the last create, prepare, db reset or teardown failed; retry with `treeman worktree setup` |
| `teardown` | delete is running |

Every step writes events to the log. `treeman logs tail --follow` shows
them live, `treeman worktree show <name>` summarises one worktree, and
[events](events.md) lists every event type.

## The daemon

`treemand` is a per-user daemon that runs hooks and prepares, watches
every worktree's HEAD and the inputs of the set-up ones with fsnotify
(a dormant worktree costs one watched directory, its git dir), fetches
upstream on a timer (`auto_fetch`),
sweeps old snapshots and logs, and serialises work per worktree. At
most `daemon.lifecycle_slots` setups and deletes (default 3) run at
once across every repo; the rest wait in the `queued` state. A create
that leaves its worktree dormant, and the delete of a dormant worktree,
take no slot. The
`treeman` CLI and the MCP server talk to it over a unix socket that only
the owning user can connect to.

When the daemon is unreachable, commands fall back to running the same
work in-process, so nothing is stranded. `--require-daemon` (or
`TREEMAN_REQUIRE_DAEMON=1`) turns that fallback into an error. CI uses
the in-process path on purpose: see [CI without a daemon](ci.md).
[Internals](internals.md) covers the socket, RPC and storage layout.

## Configuration layers

Config comes from `~/.config/treeman/config.yaml` (machine-wide) and
`.treeman.yaml` in the repository (committed), plus an optional
gitignored `.treeman.local.yaml`. Every key has a scope that decides
which file it may live in, and a key in the wrong file is a load error.
See [configuration](configuration.md).

## The main worktree

By default the repository's own checkout is not managed. With
`main_worktree.enabled: true` (or `treeman main enable`), it joins the
same lifecycle: each branch checked out at the repo root gets its own
databases under a `main_<branch>_<tag>` slug, or under the store's
`main` name, and the hooks fire there too. See [main worktree](configuration.md#main-worktree).
