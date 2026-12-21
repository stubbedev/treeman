# CLI reference

Auto-generated from the `treeman` binary's command tree.
Run `just sync-docs` after touching any subcommand to refresh.

## Output contract

**Streams.** stdout carries a command's result and nothing else.
Progress, spinners, status lines, hints, warnings and errors go to
stderr. A command whose result exists only as JSON (`config set`,
`doctor`, …) prints nothing on stdout without `--json`.

**Modes.** Chosen by global flags, valid on every command:

- default: human text when stdout is a terminal, plain otherwise;
- `--plain`: plain text — tables are tab-separated, one record per line,
  with no header, no rule lines, no colour and no truncation;
- `--json`: one JSON document on stdout. A command that streams
  (`logs tail --follow`) prints JSON Lines instead, one object per
  line; its help says so. Commands that dispatch work to the daemon
  (`db prepare`, `db reset`, `db save`, `hook run`, `snapshots prune|purge`)
  run it to completion with `--json` so they can print its result.

`--quiet` (`-q`) drops progress, status lines and hints from stderr;
errors still print.

**JSON shapes.** Keys are snake_case; an absent value is `null`, never
`0` or `""`, and an empty list is `[]`. Every time is an RFC 3339
string in UTC with millisecond precision under a key ending in `_at`;
every duration is integer milliseconds under a key ending in `_ms`. A
worktree is the same object whichever command returns it. Every
document is described in [the JSON reference](cli-json.md).

**Errors.** A failing command exits non-zero (see [Exit codes](#exit-codes)).
With `--json` it writes one line to stderr and nothing to stdout:

    {"error": {"code": "not_found", "message": "no worktree matches \"x\" …"}}

A command acting on several targets (`worktree delete a b`,
`worktree gc`) prints its result for the targets it completed even when
others failed, and then exits non-zero. [Exit codes](#exit-codes) lists
every code with its exit status.

**Pager.** Nothing is paged by default. `--pager` pages the output of the
commands with long output (`logs`, `config show`) through `$PAGER`
(`less -FRX` when unset) when stdout is a terminal.

**Colour.** `--color auto|always|never` and `NO_COLOR` decide, and plain and
JSON output are never coloured.

## Global flags

Valid on every command, before or after the subcommand.

Flags follow GNU conventions: every flag has a long `--name` (a value
as `--name value` or `--name=value`), common ones also a one-letter
short option, and short options bundle (`-qf` is `-q -f`).

On stderr a command prints its outcome, warnings and how to fix a
failure; `--verbose` adds progress detail, tips and the detailed form
of results that have one, and `--quiet` leaves only errors.

| Flag | Usage |
|---|---|
| `-C`, `--directory` | run as if treeman was started in this directory instead of the current one (as git -C) |
| `--config` | user-global config file (overrides TREEMAN_CONFIG) |
| `--color` | when to colorize output: auto \| always \| never (NO_COLOR beats always) |
| `-y`, `--yes` | answer yes to every confirmation, saying on stderr what was assumed; without it a confirmation needs a terminal |
| `--json` | print the result as one JSON document (JSON Lines for a stream) and a failure as one JSON line on stderr |
| `--plain` | print the result as plain text: tab-separated columns, no header, no colour, no truncation (the default when stdout is not a terminal) |
| `-q`, `--quiet` | print no progress, status lines or hints on stderr; errors still print |
| `-v`, `--verbose` | also print progress detail and tips on stderr, and the detailed form of results that have one |
| `--require-daemon` | fail instead of falling back to in-process execution when treemand is unreachable (or set TREEMAN_REQUIRE_DAEMON=1) |

## Naming a worktree

Every command whose object is a worktree takes it as an optional
`[worktree]` argument (`worktree delete` takes several), and `-w` on the
log commands accepts the same words. All of them are resolved by one
function, in the repo of the current directory (see `-C`):

| Selector | Meaning |
|---|---|
| empty or `.` | the worktree containing the current directory |
| `-` | the previously visited worktree of the repo |
| `main` | the repo's main worktree, unless a worktree has the branch `main` (the branch wins) |
| `#<id>` | the registry id, as `worktree list` and `worktree show` print it |
| a path: absolute, or starting with `./`, `../` or `~/` | the registered worktree containing that directory |
| anything else | a name: an exact branch, else an exact slug, else a directory basename |

A selector that matches nothing exits 4 with the closest names; a name
that matches several worktrees at the same rank exits 1 listing them
with their paths. A name is never read as a path. `db prepare`, `db`,
`hook run`, `worktree setup` and `worktree delete` also accept a
directory (or `main`) whose checkout is not registered yet.

`treeman go <worktree|branch>` takes the same selector and creates the
branch's worktree when nothing matches; `--no-create` fails with exit 4
instead.

Run a command for another repo, or from outside one, with the global
`-C <dir>`, as with git. `--repo` remains only where it filters a
command that spans every registered repo (`status`, `worktree list`,
`worktree gc`, `logs purge`, `daemon reload`).

## Commands

### `treeman go <worktree|branch>`

Print a worktree directory, creating it if needed

The worktree is named as in [Naming a worktree](#naming-a-worktree).

```
Prints the directory to cd into on stdout and nothing else.
The argument is a worktree selector: a branch, slug, directory basename,
path, #id, "-" for the previous worktree, or "main" for the main
worktree. When nothing matches exactly, the argument is matched as part
of a name: case-insensitively and on whole segments (KON-14779 finds
feature/KON-14779-portal, not feature/KON-147790), against the worktrees'
branches and the local and remote branches. A single match is taken, a
branch without a worktree getting one created; several open the picker
filtered by the argument in a terminal and fail otherwise. When nothing
matches at all, in a terminal a name without a prefix (no "/") goes
through the branch wizard; otherwise a valid branch name gets its
worktree created and its path printed, except that a ticket key is
refused rather than becoming a bare branch. --no-create never creates
and never opens the wizard. treeman go never checks a branch out in the
main worktree; use git switch there.

In a terminal a new worktree's path is printed before its files are
there: the daemon checks them out and sets the worktree up in the
background. Without a terminal the files are in place first. --wait
blocks until the worktree's setup has finished, failing when it failed.
--follow opens $SHELL in the worktree instead of printing it, so you land
there without a shell shim; exit that shell to return.

Without an argument a picker lists the worktrees and branches. Enter goes
to the highlighted one; Ctrl+C, or Enter on a query nothing matches,
creates a new branch's worktree through the branch wizard, seeded with
the query (so a ticket key the fuzzy list buries still gets its own
worktree); Esc quits.
```

Examples:

```
cd "$(treeman go feature/x)"
cd "$(treeman go -)"
cd "$(treeman go main)"
treeman go -f feature/x
```

See also: `treeman worktree show`, `treeman shell-init`.

`--json`: see [treeman go](cli-json.md#treeman-go).

| Flag | Usage |
|---|---|
| `-f`, `--follow` | open $SHELL in the worktree instead of printing its directory (needs a terminal) |
| `-b`, `--from` | base branch when creating a new worktree |
| `--no-create` | fail instead of creating a worktree when nothing matches |
| `--wait` | block until the work this command started has finished, exiting non-zero if it failed (default: dispatch and return) |
| `-t`, `--timeout` | with --wait: give up after this long and exit 5; the work keeps running (default: no limit) |

### `treeman worktree`

Manage worktrees and their lifecycle

Examples:

```
treeman worktree
treeman worktree list
```

See also: `treeman go`, `treeman worktree create`.

### `treeman worktree create <branch>`

Create a worktree end-to-end

```
Creates a linked worktree, patches the env files, registers it
in SQLite, then hands the rest to the daemon: links, copies and ports.
The worktree stays dormant (no setup hooks, no databases) until it is
first used: `treeman go` into it, `treeman db prepare`,
`treeman db reset` or `treeman worktree setup` sets it up.
--setup sets it up right away instead. Default is dispatch-and-return;
--wait subscribes to the run's events and blocks until finalize
completes (its live progress lines are plain text on stderr,
machine-parseable when piped).

Prints the new worktree's path (with --json, the worktree object); its
progress goes to stderr.
```

Examples:

```
treeman worktree create PROJ-1234
treeman worktree create feature/x --from origin/develop
treeman worktree create feature/x --setup --wait
cd "$(treeman worktree create feat)"
```

See also: `treeman worktree delete`, `treeman worktree setup`, `treeman go`.

`--json`: see [treeman worktree create](cli-json.md#treeman-worktree-create).

| Flag | Usage |
|---|---|
| `-b`, `--from` | base branch |
| `-p`, `--path` | explicit worktree path |
| `-s`, `--setup` | run setup now instead of on first use |
| `--skip-hooks` | checkout only: no create hooks, no databases (links/copies/patches still applied inline) |
| `--skip-prepare` | run hooks/links/copies/patches but provision no databases |
| `--no-fetch` | skip the pre-create `git fetch origin <base>` (defaults on so new branches pick up upstream commits) |
| `--wait` | block until the work this command started has finished, exiting non-zero if it failed (default: dispatch and return) |
| `-t`, `--timeout` | with --wait: give up after this long and exit 5; the work keeps running (default: no limit) |

### `treeman worktree delete [worktree...]`

Delete a worktree and its databases

The worktree is named as in [Naming a worktree](#naming-a-worktree).

```
Runs teardown hooks + DB teardown + git worktree remove, then
removes the registry row. The teardown is dispatched to the daemon
over the RPC socket — the CLI returns immediately. --wait instead
blocks until the teardown is complete, its background engine cleanup
included (live spinner on a TTY). If the daemon can't be reached (even after
autostart), the teardown runs in-process instead (blocks until done).

Processes still using the worktree (their working directory,
executable, or an open or mapped file is inside it) are stopped
first, each one named: SIGTERM, then SIGKILL after 5 seconds. The
daemon does the stopping, so the CLI does not wait for it; a process
that survives fails the teardown and leaves the worktree intact. The
invoking shell and treemand's own processes are left alone; the
teardown stops treemand's.

Several targets may be given, and the no-argument picker is a
Tab-toggle multi-select — both delete every named worktree in one
invocation.

Each target is resolved before anything is deleted; one that matches
no worktree fails the whole command. A target that fails, or whose
destroy confirmation is declined, is skipped: the others are still
deleted, the result lists the skipped ones with why, and the command
exits non-zero.
```

Examples:

```
treeman worktree delete PROJ-1234
treeman worktree delete PROJ-1234 --wait
treeman worktree delete PROJ-1234 PROJ-5678
treeman worktree delete '#12'
treeman worktree delete /path/to/wt --force
```

See also: `treeman worktree setup`, `treeman worktree gc`.

`--json`: see [treeman worktree delete](cli-json.md#treeman-worktree-delete).

| Flag | Usage |
|---|---|
| `--force` | delete although the directory is gone (a stale registry entry) or a teardown already looks in progress, and carry on past a failed git worktree remove |
| `-n`, `--dry-run` | resolve the target + print the git state and the per-engine drop plan; change nothing, connect nowhere |
| `--detached` | run the teardown inline instead of dispatching it to the daemon |
| `--wait` | block until the work this command started has finished, exiting non-zero if it failed (default: dispatch and return) |
| `-t`, `--timeout` | with --wait: give up after this long and exit 5; the work keeps running (default: no limit) |

### `treeman worktree list`

List active worktrees

Examples:

```
treeman worktree list
treeman worktree list --columns branch,path
treeman worktree list --all
```

See also: `treeman worktree show`, `treeman worktree branches`.

`--json`: see [treeman worktree list](cli-json.md#treeman-worktree-list).

| Flag | Usage |
|---|---|
| `-c`, `--columns` | comma-separated columns in display order: branch, state, ports, age, path, slug, id, repo, status, services, size, head, visited |
| `-S`, `--state` | only worktrees in this lifecycle state; repeatable |
| `-s`, `--sort` | branch \| age (newest first) \| visited (most recent first) \| id |
| `--repo` | only the worktrees of the repo at this path |
| `-a`, `--all` | list every registered repo (default: the cwd's repo when inside one, every repo otherwise) |

### `treeman worktree show [worktree]`

Show a worktree's identity, ports and stores

The worktree is named as in [Naming a worktree](#naming-a-worktree).

```
Defaults to the worktree containing the current directory.
```

Examples:

```
treeman worktree show
treeman worktree show PROJ-1234
treeman worktree show main
```

See also: `treeman worktree get`, `treeman logs -w <worktree>`, `treeman db status`.

`--json`: see [treeman worktree show](cli-json.md#treeman-worktree-show).

### `treeman worktree get <field>... [worktree]`

Print one or more facts about a worktree

The worktree is named as in [Naming a worktree](#naming-a-worktree).

```
Fields:
  branch
  id
  path
  port.<slot>
  repo
  slug
  state
  store.<id>.host
  store.<id>.name
  store.<id>.port
  url.<slot>
```

Examples:

```
treeman worktree get path
treeman worktree get port.web PROJ-1234
treeman worktree get state
```

See also: `treeman worktree show`, `treeman worktree env`.

`--json`: see [treeman worktree get](cli-json.md#treeman-worktree-get).

### `treeman worktree env [worktree]`

Print a worktree's TREEMAN_* variables

The worktree is named as in [Naming a worktree](#naming-a-worktree).

Examples:

```
treeman worktree env
eval "$(treeman worktree env --export)"
treeman worktree env PROJ-1234
```

See also: `treeman worktree get`, `treeman hook run`.

`--json`: see [treeman worktree env](cli-json.md#treeman-worktree-env).

| Flag | Usage |
|---|---|
| `-e`, `--export` | prefix each line with `export ` for `eval "$(treeman worktree env --export)"` |

### `treeman worktree wait [worktree]`

Wait for a worktree's finalize to finish

The worktree is named as in [Naming a worktree](#naming-a-worktree).

```
Returns when the worktree's newest finalize ends, printing the
worktree (with --json, its object). The finalize that follows a plain
create leaves the worktree dormant (no setup hooks, no databases), so
the wait ends there. To block until its databases exist, run
`treeman worktree create <branch> --setup --wait` or
`treeman worktree setup <worktree> --wait` instead.
```

Examples:

```
treeman worktree wait
treeman worktree wait PROJ-1234 --timeout 60s
```

See also: `treeman worktree setup`, `treeman worktree create`.

`--json`: see [treeman worktree wait](cli-json.md#treeman-worktree-wait).

| Flag | Usage |
|---|---|
| `-t`, `--timeout` | give up after this long and exit 5; the work keeps running (default: no limit) |

### `treeman worktree setup [worktree]`

Set up a worktree's steps and databases

The worktree is named as in [Naming a worktree](#naming-a-worktree).

Examples:

```
treeman worktree setup
treeman worktree setup PROJ-1234 --wait
treeman worktree setup --local
```

See also: `treeman worktree create`, `treeman worktree wait`, `treeman db prepare`.

`--json`: see [treeman worktree setup](cli-json.md#treeman-worktree-setup).

| Flag | Usage |
|---|---|
| `-l`, `--local` | run setup + prepare in this process instead of dispatching to the daemon |
| `--force-setup` | ignore recorded setup-step hashes and run every setup step |
| `--wait` | block until the work this command started has finished, exiting non-zero if it failed (default: dispatch and return) |
| `-t`, `--timeout` | with --wait: give up after this long and exit 5; the work keeps running (default: no limit) |

### `treeman worktree sync [path]`

Fetch and advance worktrees to upstream

Examples:

```
treeman worktree sync
treeman worktree sync --all
treeman worktree sync --status
```

See also: `treeman worktree list`, `treeman logs tail`.

`--json`: see [treeman worktree sync](cli-json.md#treeman-worktree-sync).

| Flag | Usage |
|---|---|
| `-a`, `--all` | sync every registered repo |
| `-s`, `--status` | print sync status only; do not fetch |

### `treeman worktree gc`

Reclaim disk from merged or stale worktrees

```
Plans and executes a reclaim across every registered repo
(or one repo with --repo):

  --merged     worktrees whose branch is contained in the default
               branch (or --merged=<ref>) are DELETED (full teardown:
               hooks, databases, git worktree remove, registry row).
               Dirty or unpushed worktrees are skipped with a warning.
  --stale <d>  worktrees with no activity (events, last visit, HEAD
               commit) within <d> (e.g. 30d) get their regenerable
               cache dirs removed (node_modules, vendor, storage, …) —
               the checkout, branch, and registry row stay; a later
               finalize rebuilds them.

Processes still using a worktree are stopped first, as in
worktree delete.

With no selector, --stale 30d applies (the safe default). --dry-run
prints the plan and reclaimable bytes without touching anything.
```

Examples:

```
treeman worktree gc --dry-run
treeman worktree gc --merged
treeman worktree gc --stale 30d
```

See also: `treeman worktree delete`, `treeman worktree list`.

`--json`: see [treeman worktree gc](cli-json.md#treeman-worktree-gc).

| Flag | Usage |
|---|---|
| `--repo` | only the worktrees of the repo at this path (default: every registered repo) |
| `-m`, `--merged` | delete worktrees whose branch is merged into the default branch (or =<ref>) |
| `--stale` | duration without activity after which caches are reclaimed (e.g. 30d; '' disables) |
| `-n`, `--dry-run` | print the plan + reclaimable bytes; change nothing |
| `--wait` | block until the work this command started has finished, exiting non-zero if it failed (default: dispatch and return) |
| `-t`, `--timeout` | with --wait: give up after this long and exit 5; the work keeps running (default: no limit) |

### `treeman worktree branches`

List branches and their worktree occupancy

Examples:

```
treeman worktree branches
treeman worktree branches --available
```

See also: `treeman worktree list`, `treeman go`.

`--json`: see [treeman worktree branches](cli-json.md#treeman-worktree-branches).

| Flag | Usage |
|---|---|
| `-l`, `--local-only` | only branches with a local ref |
| `--remote-only` | only branches that exist on origin but not locally |
| `-a`, `--available` | only branches not currently occupying a live worktree |

### `treeman service`

Inspect and control a worktree's on-demand services

### `treeman service ls [worktree]`

List services and their state

The worktree is named as in [Naming a worktree](#naming-a-worktree).

Examples:

```
treeman service ls --all
```

See also: `treeman service up`, `treeman service logs`.

`--json`: see [treeman service ls](cli-json.md#treeman-service-ls).

| Flag | Usage |
|---|---|
| `-a`, `--all` | list the services of every worktree |

### `treeman service up [name...] [worktree]`

Start services now without waiting for a connection

The worktree is named as in [Naming a worktree](#naming-a-worktree).

Examples:

```
treeman service up
```

See also: `treeman service ls`.

`--json`: see [treeman service up](cli-json.md#treeman-service-up).

### `treeman service down [name...] [worktree]`

Stop services; the next connection starts them again

The worktree is named as in [Naming a worktree](#naming-a-worktree).

Examples:

```
treeman service down
```

See also: `treeman service ls`.

`--json`: see [treeman service down](cli-json.md#treeman-service-down).

### `treeman service restart [name...] [worktree]`

Stop and restart services

The worktree is named as in [Naming a worktree](#naming-a-worktree).

Examples:

```
treeman service restart
```

See also: `treeman service ls`.

`--json`: see [treeman service restart](cli-json.md#treeman-service-restart).

### `treeman service logs <name> [worktree]`

Print a service's log file directly

The worktree is named as in [Naming a worktree](#naming-a-worktree).

Examples:

```
treeman service logs web -n 100
```

See also: `treeman service ls`.

| Flag | Usage |
|---|---|
| `-f`, `--follow` | stream new log output as it is written |
| `-n`, `--lines` | lines of the log to print before following |

### `treeman service open [name] [worktree]`

Print the URL of a service

The worktree is named as in [Naming a worktree](#naming-a-worktree).

Examples:

```
treeman service open web
```

See also: `treeman service ls`.

`--json`: see [treeman service open](cli-json.md#treeman-service-open).

### `treeman hook`

Run hook phases for a worktree

### `treeman hook run <setup|ready|checkout|delete|deleted|reset> [worktree]`

Run a hook phase in a worktree

The worktree is named as in [Naming a worktree](#naming-a-worktree).

Examples:

```
treeman hook run setup
treeman hook run ready PROJ-1234 --wait
```

See also: `treeman worktree setup`, `treeman logs hooks`.

`--json`: see [treeman hook run](cli-json.md#treeman-hook-run).

| Flag | Usage |
|---|---|
| `--wait` | block until the work this command started has finished, exiting non-zero if it failed (default: dispatch and return) |
| `-t`, `--timeout` | with --wait: give up after this long and exit 5; the work keeps running (default: no limit) |

### `treeman db`

Manage a worktree's database stores

### `treeman db prepare [worktree]`

Build or refresh the worktree's stores

The worktree is named as in [Naming a worktree](#naming-a-worktree).

```
Default is dispatch-and-return; --wait blocks until the
prepare finished. With --json it always runs to completion and prints
the per-database outcomes.
```

Examples:

```
treeman db prepare
treeman db prepare PROJ-1234 --wait
treeman db prepare --no-daemon
treeman db prepare --fresh
```

See also: `treeman db reset`, `treeman db status`, `treeman worktree setup`.

`--json`: see [treeman db prepare](cli-json.md#treeman-db-prepare).

| Flag | Usage |
|---|---|
| `--no-daemon` | run synchronously in this process without connecting to or starting a daemon (for CI) |
| `-n`, `--dry-run` | render the per-database pipeline plan (source dbs, dumps, migrate/seed commands, fanout) without executing anything |
| `--fresh` | restore every templated database and its test clones from the cached template even when they are already at the current fingerprint (discards state left by earlier test runs) |
| `--wait` | block until the work this command started has finished, exiting non-zero if it failed (default: dispatch and return) |
| `-t`, `--timeout` | with --wait: give up after this long and exit 5; the work keeps running (default: no limit) |

### `treeman db reset [worktree]`

Re-sync branch-scoped stores from the base

The worktree is named as in [Naming a worktree](#naming-a-worktree).

```
Operates on the worktree containing the current directory unless named.
```

Examples:

```
treeman db reset
treeman db reset PROJ-1234
treeman db reset --engine postgres --wait
```

See also: `treeman db prepare`, `treeman db save`.

`--json`: see [treeman db reset](cli-json.md#treeman-db-reset).

| Flag | Usage |
|---|---|
| `-e`, `--engine` | restrict the reset to one engine family (mysql, postgres, mongodb, redis, elasticsearch; aliases like mariadb/postgresql/valkey/dragonfly accepted) |
| `-n`, `--dry-run` | list the branch_scoped namespaces that would be dropped + re-seeded; change nothing, connect nowhere |
| `--wait` | block until the work this command started has finished, exiting non-zero if it failed (default: dispatch and return) |
| `-t`, `--timeout` | with --wait: give up after this long and exit 5; the work keeps running (default: no limit) |

### `treeman db save [worktree]`

Save branch-scoped stores into durable copies

The worktree is named as in [Naming a worktree](#naming-a-worktree).

```
Operates on the worktree containing the current directory unless named.
```

Examples:

```
treeman db save
treeman db save PROJ-1234 --wait
```

See also: `treeman db reset`, `treeman db prepare`.

`--json`: see [treeman db save](cli-json.md#treeman-db-save).

| Flag | Usage |
|---|---|
| `-e`, `--engine` | restrict the save to one engine family (mysql, postgres, mongodb, redis, elasticsearch; aliases like mariadb/postgresql/valkey/dragonfly accepted) |
| `--wait` | block until the work this command started has finished, exiting non-zero if it failed (default: dispatch and return) |
| `-t`, `--timeout` | with --wait: give up after this long and exit 5; the work keeps running (default: no limit) |

### `treeman db status [worktree]`

Show each store's name, scope and last build

The worktree is named as in [Naming a worktree](#naming-a-worktree).

```
Operates on the worktree containing the current directory unless named.
```

Examples:

```
treeman db status
treeman db status PROJ-1234
```

See also: `treeman worktree show`, `treeman db prepare`.

`--json`: see [treeman db status](cli-json.md#treeman-db-status).

### `treeman snapshots`

Inspect or purge cached templates

### `treeman snapshots list`

List cached snapshots for this repo

Examples:

```
treeman snapshots list
```

See also: `treeman snapshots prune`, `treeman snapshots purge`.

`--json`: see [treeman snapshots list](cli-json.md#treeman-snapshots-list).

### `treeman snapshots prune`

Delete snapshot rows for missing templates

Examples:

```
treeman snapshots prune
treeman snapshots prune --wait
```

See also: `treeman snapshots list`, `treeman snapshots purge`.

`--json`: see [treeman snapshots prune](cli-json.md#treeman-snapshots-prune).

| Flag | Usage |
|---|---|
| `--wait` | block until the work this command started has finished, exiting non-zero if it failed (default: dispatch and return) |
| `-t`, `--timeout` | with --wait: give up after this long and exit 5; the work keeps running (default: no limit) |

### `treeman snapshots purge`

Drop every cached snapshot for this repo

Examples:

```
treeman snapshots purge --wait
```

See also: `treeman snapshots list`, `treeman snapshots prune`.

`--json`: see [treeman snapshots purge](cli-json.md#treeman-snapshots-purge).

| Flag | Usage |
|---|---|
| `--wait` | block until the work this command started has finished, exiting non-zero if it failed (default: dispatch and return) |
| `-t`, `--timeout` | with --wait: give up after this long and exit 5; the work keeps running (default: no limit) |

### `treeman logs`

Query the event log (defaults to tail)

Examples:

```
treeman logs
treeman logs --follow
```

See also: `treeman logs tail`, `treeman logs grep`, `treeman logs hooks`.

`--json`: see [treeman logs](cli-json.md#treeman-logs).

| Flag | Usage |
|---|---|
| `-n`, `--limit` | max events to return |
| `-f`, `--follow` | stream new events as they arrive (with --json: one JSON object per line) |
| `-a`, `--all` | show events from every worktree (defeats the cwd auto-filter) |
| `-l`, `--level` | filter by level (debug\|info\|warn\|error); repeatable |
| `-t`, `--event-type` | filter by exact event_type; repeatable |
| `-p`, `--phase` | filter by phase (precreate\|postcreate\|...); repeatable |
| `-s`, `--since` | only events newer than this (e.g. 10m, 2h, 2026-05-21T00:00) |
| `--payload` | substring match against payload_json |
| `--pager` | page the output through $PAGER (less -FRX when unset) when stdout is a terminal |
| `-w`, `--worktree` | only the events of this worktree (named as a [worktree] argument is) |

### `treeman logs tail`

Print recent events, streaming with --follow

```
--json prints the events as one array; with --follow it prints one
event per line (JSON Lines) as they arrive. --pager pages the output
through $PAGER (default: less -FRX) when stdout is a terminal.
```

Examples:

```
treeman logs
treeman logs --follow
treeman logs -w PROJ-1234 --level warn --level error
treeman logs tail
treeman logs tail --follow
treeman logs tail -w PROJ-1234 --level warn --level error
treeman logs tail --since 5m --json | jq .
treeman logs tail --event-type worktree:create:end --event-type worktree:create:start
```

See also: `treeman logs grep`, `treeman logs hooks`, `treeman logs purge`.

`--json`: see [treeman logs tail](cli-json.md#treeman-logs-tail).

| Flag | Usage |
|---|---|
| `-n`, `--limit` | max events to return |
| `-f`, `--follow` | stream new events as they arrive (with --json: one JSON object per line) |
| `-a`, `--all` | show events from every worktree (defeats the cwd auto-filter) |
| `-l`, `--level` | filter by level (debug\|info\|warn\|error); repeatable |
| `-t`, `--event-type` | filter by exact event_type; repeatable |
| `-p`, `--phase` | filter by phase (precreate\|postcreate\|...); repeatable |
| `-s`, `--since` | only events newer than this (e.g. 10m, 2h, 2026-05-21T00:00) |
| `--payload` | substring match against payload_json |
| `--pager` | page the output through $PAGER (less -FRX when unset) when stdout is a terminal |
| `-w`, `--worktree` | only the events of this worktree (named as a [worktree] argument is) |

### `treeman logs grep <pattern>`

Search events whose message matches a pattern

Examples:

```
treeman logs grep "snapshot cache"
treeman logs grep "^prepare" --regex
treeman logs grep checksum --search-payload --level info
```

See also: `treeman logs tail`, `treeman logs purge`.

`--json`: see [treeman logs grep](cli-json.md#treeman-logs-grep).

| Flag | Usage |
|---|---|
| `-n`, `--limit` | max events to return |
| `-f`, `--follow` | stream new events as they arrive (with --json: one JSON object per line) |
| `-a`, `--all` | show events from every worktree (defeats the cwd auto-filter) |
| `-l`, `--level` | filter by level (debug\|info\|warn\|error); repeatable |
| `-t`, `--event-type` | filter by exact event_type; repeatable |
| `-p`, `--phase` | filter by phase (precreate\|postcreate\|...); repeatable |
| `-s`, `--since` | only events newer than this (e.g. 10m, 2h, 2026-05-21T00:00) |
| `--payload` | substring match against payload_json |
| `--pager` | page the output through $PAGER (less -FRX when unset) when stdout is a terminal |
| `-w`, `--worktree` | only the events of this worktree (named as a [worktree] argument is) |
| `-e`, `--regex` | treat the pattern as a Go regexp instead of a substring |
| `--search-payload` | search the payload_json column instead of the message |

### `treeman logs hooks [worktree]`

Show recent hook runs for a worktree

The worktree is named as in [Naming a worktree](#naming-a-worktree).

```
The worktree argument is optional — when omitted, the worktree
containing the current working directory is used. Pass --all to
span every worktree (e.g. when running from outside any repo).

--show takes a hook_run id (from the ID column) and writes the
captured merged stdout+stderr to stdout verbatim — ANSI escapes
included, so the original terminal colors round-trip.
```

Examples:

```
treeman logs hooks
treeman logs hooks PROJ-1234
treeman logs hooks --all
treeman logs hooks --show 42
```

See also: `treeman logs tail`, `treeman logs purge`.

`--json`: see [treeman logs hooks](cli-json.md#treeman-logs-hooks).

| Flag | Usage |
|---|---|
| `-n`, `--limit` | max rows |
| `-a`, `--all` | show hook runs from every worktree (skips cwd auto-resolve) |
| `-s`, `--show` | render captured stdout+stderr for the given hook_run id |
| `--view` | with --show: interactive scroll/search viewer (/ jump, n/N repeat, q quit) instead of a verbatim dump |
| `--pager` | page the output through $PAGER (less -FRX when unset) when stdout is a terminal |

### `treeman logs purge`

Delete event-log rows by filter

```
At least one filter must be supplied so an unfiltered call can
never wipe the whole table.
```

Examples:

```
treeman logs purge --older-than 30d
treeman logs purge --worktree PROJ-1234
treeman logs purge --level debug --older-than 7d
```

See also: `treeman logs tail`, `treeman logs hooks`.

`--json`: see [treeman logs purge](cli-json.md#treeman-logs-purge).

| Flag | Usage |
|---|---|
| `--repo` | only the events of the repo at this path (default: every registered repo) |
| `-w`, `--worktree` | only the events of this worktree (named as a [worktree] argument is) |
| `-o`, `--older-than` | duration (24h, 7d) or RFC3339 cutoff |
| `-l`, `--level` | filter by level (debug\|info\|warn\|error); repeatable |
| `-t`, `--event-type` | filter by exact event_type; repeatable |

### `treeman status`

Summarize worktree health across all repos

```
Aggregates every active worktree across all registered repos into
four buckets — stable (ready), up (queued or preparing), down (queued
or tearing down), failed (last finalize or teardown errored) — and
renders them. A deleted worktree stays listed, tearing down, until
the background drop of its databases has finished, and as failed
while that drop keeps failing.

Formats (--format):
  table   aligned per-worktree table, colored states + relative age
          (default when stdout is a TTY)
  icon    one-line counter, plain text (default when piped)
  hover   per-repo grouped detail, plain text (the "cal-style" block)
  waybar  {"text","tooltip","class"} JSON for a waybar custom module
  <name>  a custom single-line {key} format from status.formats

The global --json prints the raw aggregated shape (counts + per-repo
worktrees) whatever the format.

Icons, labels, separators, the hover header/row templates, and custom
formats are all configured under the global config's status: block.
```

Examples:

```
treeman status
treeman status --format waybar
treeman status --watch
```

See also: `treeman worktree list`, `treeman daemon status`.

`--json`: see [treeman status](cli-json.md#treeman-status).

| Flag | Usage |
|---|---|
| `-o`, `--format` | table \| icon \| hover \| waybar \| <name from status.formats> (default: table on a TTY, else icon) |
| `--repo` | only the worktrees of the repo at this path (default: every registered repo) |
| `--watch` | re-render in place on an interval until Ctrl-C (terminal formats only; see --watch-interval) |
| `-n`, `--watch-interval` | refresh interval for --watch (e.g. 2s, 500ms) |

### `treeman doctor`

Check the local treeman setup and report fixes

```
Prints one line per check on stderr and a verdict; the checks,
the framework diagnostic and the current worktree's slug are the result
with --json. Exits non-zero when a check failed.
```

Examples:

```
treeman doctor
treeman doctor --fix
```

See also: `treeman daemon status`, `treeman config validate`.

`--json`: see [treeman doctor](cli-json.md#treeman-doctor).

| Flag | Usage |
|---|---|
| `--fix` | auto-apply remediations: `daemon` (start via daemonctl), `config` (scaffold after confirm), `schema` (install), `registry` (repair), `snapshots` (drop orphans); re-runs the probe so the printed result reflects the post-fix state |
| `--legacy-sweep` | with --fix: also list every template, durable, mysql restore-stage and test-clone namespace on each engine once to drop the leftovers created before treeman recorded pending creates and record the test clones of existing worktrees (reads the whole server; never runs otherwise) |

### `treeman init`

Scaffold a tailored .treeman.yaml config

Examples:

```
treeman init
treeman init --engine mysql,postgres
treeman init --global
```

See also: `treeman config schema --install`, `treeman doctor`.

`--json`: see [treeman init](cli-json.md#treeman-init).

| Flag | Usage |
|---|---|
| `--force` | overwrite an existing config file |
| `-g`, `--global` | scaffold the user-global ~/.config/treeman/config.yaml (machine-wide defaults) instead of a per-repo .treeman.yaml |
| `-e`, `--engine` | comma-separated engines to activate in stores: (e.g. mysql,postgres,redis) — emits minimal blocks when detection found no framework |
| `-i`, `--interactive` | pick engines from a terminal picker instead of --engine (needs a terminal) |

### `treeman config`

Inspect and edit the config

### `treeman config show`

Print the resolved config

Examples:

```
treeman config show
treeman config show --resolved
treeman config show --pager
```

See also: `treeman config validate`, `treeman config set`.

`--json`: see [treeman config show](cli-json.md#treeman-config-show).

| Flag | Usage |
|---|---|
| `--resolved` | also print the connection each engine resolves to |
| `--pager` | page the output through $PAGER (less -FRX when unset) when stdout is a terminal |

### `treeman config validate`

Validate that the config loads

Examples:

```
treeman config validate
```

See also: `treeman config show`, `treeman doctor`.

`--json`: see [treeman config validate](cli-json.md#treeman-config-validate).

### `treeman config set <path> <value>`

Set a config field by dotted path

```
<value> is parsed as JSON when possible (so 30, true, "x", ["a","b"] all
work) and falls back to a literal string otherwise.
```

Examples:

```
treeman config set stores.app.engine mariadb
treeman config set files.vendor link
treeman config set --global snapshots.gc_interval_minutes 30
```

See also: `treeman config unset`, `treeman config restore`.

`--json`: see [treeman config set](cli-json.md#treeman-config-set).

| Flag | Usage |
|---|---|
| `-g`, `--global` | edit the user-global ~/.config/treeman/config.yaml instead of .treeman.yaml |

### `treeman config unset <path>`

Remove a config key by dotted path

Examples:

```
treeman config unset files.vendor
treeman config unset files.node_modules
treeman config unset --global daemon.log_level
```

See also: `treeman config set`, `treeman config restore`.

`--json`: see [treeman config unset](cli-json.md#treeman-config-unset).

| Flag | Usage |
|---|---|
| `-g`, `--global` | edit the user-global ~/.config/treeman/config.yaml instead of .treeman.yaml |

### `treeman config history`

List stored config generations

Examples:

```
treeman config history
treeman config history --global
```

See also: `treeman config restore`, `treeman config set`.

`--json`: see [treeman config history](cli-json.md#treeman-config-history).

| Flag | Usage |
|---|---|
| `-g`, `--global` | list generations of the user-global config instead of .treeman.yaml |

### `treeman config restore <generation>`

Restore a stored config generation

Examples:

```
treeman config restore 3
treeman config restore --global 1
```

See also: `treeman config history`, `treeman config set`.

`--json`: see [treeman config restore](cli-json.md#treeman-config-restore).

| Flag | Usage |
|---|---|
| `-g`, `--global` | restore a generation of the user-global config instead of .treeman.yaml |

### `treeman config schema`

Print or install the config JSON Schema

```
Without --install the schema is printed on stdout (or written to
--out). With --install it is written to schemas/treeman.schema.json in the
repo (or the user-global path with --global, or the upstream URL with
--url) and the # yaml-language-server modeline is updated to match.
```

Examples:

```
treeman config schema
treeman config schema --scope repo --out schemas/treeman.schema.json
treeman config schema --install
treeman config schema --install --global
treeman config schema --install --url
```

See also: `treeman init`, `treeman config validate`.

`--json`: see [treeman config schema](cli-json.md#treeman-config-schema).

| Flag | Usage |
|---|---|
| `-i`, `--install` | write the schema to the config's schema path and update the modeline instead of printing it |
| `-o`, `--out` | write the printed schema to this file instead of stdout |
| `-s`, `--scope` | schema keys to include: full (default, every key) \| global \| repo |
| `-g`, `--global` | with --install: write to the user-global path instead of <repo>/schemas/ |
| `-u`, `--url` | with --install: skip the file write and point the modeline at the upstream URL |

### `treeman config migrate [file...]`

Convert an old config to the current format

```
With no file, converts every layer of the current repo that exists:
.treeman.yaml, .treeman.local.yaml, hierarchical fragments, the global
config, and the files they include.

Default prints a unified diff per changed file and exits 0.
--write snapshots each changed file to config history and rewrites it
in place (temp file + rename).
--check exits 1 when any file would change.
```

Examples:

```
treeman config migrate
treeman config migrate --write
treeman config migrate --check .treeman.yaml
```

See also: `treeman config show`, `treeman config history`.

`--json`: see [treeman config migrate](cli-json.md#treeman-config-migrate).

| Flag | Usage |
|---|---|
| `--write` | rewrite the converted files in place and record their prior content in config history |
| `-c`, `--check` | exit 1 when any file would change |

### `treeman daemon`

Start, stop and inspect treemand

### `treeman daemon start`

Start treemand in the background

Examples:

```
treeman daemon start
```

See also: `treeman daemon status`, `treeman daemon stop`.

`--json`: see [treeman daemon start](cli-json.md#treeman-daemon-start).

### `treeman daemon stop`

Stop treemand gracefully

Examples:

```
treeman daemon stop
```

See also: `treeman daemon start`, `treeman daemon status`.

### `treeman daemon reload`

Reload the daemon's config and watchers

Examples:

```
treeman daemon reload
treeman -C /abs/path daemon reload
```

See also: `treeman daemon start`, `treeman daemon status`.

| Flag | Usage |
|---|---|
| `--repo` | only the configs of the repo at this path (default: every registered repo) |

### `treeman daemon status`

Show whether treemand is running

```
Exits 0 whether or not the daemon is up (a stopped daemon is a
status, not an error) — pass --fail-if-down for scripting gates, which
escalates a missing/mismatched daemon to exit code 3. With --verbose,
print the live runtime snapshot instead (watchers, in-flight setups and
teardowns, auto-fetch backoffs); --json returns that full snapshot.
```

Examples:

```
treeman daemon status
treeman daemon status --verbose
treeman daemon status --fail-if-down
```

See also: `treeman daemon start`, `treeman daemon install`.

`--json`: see [treeman daemon status](cli-json.md#treeman-daemon-status).

| Flag | Usage |
|---|---|
| `--fail-if-down` | exit 3 when the daemon is unreachable (or speaks the wrong protocol) instead of 0 |

### `treeman daemon install`

Install the treemand auto-start unit

Examples:

```
treeman daemon install
```

See also: `treeman daemon uninstall`, `treeman daemon start`.

### `treeman daemon uninstall`

Remove the treemand auto-start unit

Examples:

```
treeman daemon uninstall
```

See also: `treeman daemon install`.

### `treeman registry`

Maintain the worktree registry

### `treeman registry list`

List repos enrolled in the registry

```
Reads the SQLite registry directly (no daemon round-trip), so it
works while the daemon is down. A repo is enrolled the first time
treeman touches it (worktree create, db prepare, or daemon watch); drop one
with `treeman registry remove`.
```

Examples:

```
treeman registry list
```

See also: `treeman registry remove`, `treeman registry repair`.

`--json`: see [treeman registry list](cli-json.md#treeman-registry-list).

### `treeman registry repair`

Reconcile the registry with git worktrees

Examples:

```
treeman registry repair
```

See also: `treeman registry list`.

`--json`: see [treeman registry repair](cli-json.md#treeman-registry-repair).

### `treeman registry remove`

Remove a repo from the registry

```
Refuses by default when any worktree row under the repo is still
active (deleted_at IS NULL) — that almost always means running
services, on-disk checkouts, or per-worktree databases. Pass --force
to remove anyway; this only deletes registry rows and never destroys
external resources.
```

Examples:

```
treeman -C /abs/path registry remove
treeman -C /abs/path registry remove --force
treeman -C /abs/path registry remove --yes
```

See also: `treeman registry list`, `treeman registry repair`.

`--json`: see [treeman registry remove](cli-json.md#treeman-registry-remove).

| Flag | Usage |
|---|---|
| `--force` | remove even when active worktrees exist |

### `treeman registry register [path]`

Register an existing worktree checkout

Examples:

```
treeman registry register .
treeman registry register /path/to/wt --branch feature/x
```

See also: `treeman registry unregister`, `treeman worktree show`.

`--json`: see [treeman registry register](cli-json.md#treeman-registry-register).

| Flag | Usage |
|---|---|
| `-b`, `--branch` | branch to record for the worktree |
| `-s`, `--slug` | adopt this slug (and so the databases named after it), e.g. the old slug of a worktree registered anew after a move |

### `treeman registry unregister [path]`

Mark a worktree deleted in the registry

Examples:

```
treeman registry unregister .
treeman registry unregister /path/to/wt
```

See also: `treeman registry register`.

`--json`: see [treeman registry unregister](cli-json.md#treeman-registry-unregister).

### `treeman main`

Manage main-worktree enrollment

### `treeman main enable`

Enroll the repo root as a worktree

Examples:

```
treeman main enable
treeman main enable --wait
```

See also: `treeman main disable`, `treeman worktree show main`.

`--json`: see [treeman main enable](cli-json.md#treeman-main-enable).

| Flag | Usage |
|---|---|
| `--wait` | block until the work this command started has finished, exiting non-zero if it failed (default: dispatch and return) |
| `-t`, `--timeout` | with --wait: give up after this long and exit 5; the work keeps running (default: no limit) |

### `treeman main disable`

Disable the repo root worktree

Examples:

```
treeman main disable
treeman main disable --purge
```

See also: `treeman main enable`.

`--json`: see [treeman main disable](cli-json.md#treeman-main-disable).

| Flag | Usage |
|---|---|
| `-p`, `--purge` | after disabling, drop every per-branch DB the main_<branch> slug owns (current branch + every local branch). Engine resources only — the worktrees row stays soft-deleted for resurrection. |

### `treeman shell-init <shell>`

Print the tm shell shim for a shell

```
Prints a shell function that is treeman under a short name, with the
same completion, and that wraps treeman go so the shell can cd to the
directory it prints. Load it from the binary so it can never be older
than the binary:

  zsh:  eval "$(treeman shell-init zsh)"
  bash: eval "$(treeman shell-init bash)"
  fish: treeman shell-init fish | source

--name defines the function, and its completion, under another name,
e.g. eval "$(treeman shell-init zsh --name gwt)" defines gwt. Load it
once per name you want. The default shims are checked in under contrib/
and regenerated by `just sync-docs`.

tm                                pick a worktree or branch to cd to (ctrl+c creates one from the query)
tm [-b <base>] <worktree|branch>  cd to the worktree (creating it from <base> if needed)
tm go [...]                       the same as without go, for a worktree named like a treeman command
tm -                              cd to the previously visited worktree
tm main                           cd to the main worktree (with arguments it runs treeman main)
tm rm [--force]                   delete the current worktree (flags go to worktree delete), then cd to the main worktree; refused in the main worktree
tm ls                             list worktrees (treeman worktree list)
tm <command> [...]                run treeman <command> [...], completed as treeman completes it
```

Examples:

```
eval "$(treeman shell-init zsh)"
eval "$(treeman shell-init zsh --name gwt)"
treeman shell-init fish | source
```

See also: `treeman go`.

| Flag | Usage |
|---|---|
| `-n`, `--name` | name of the shell function to define (a shell identifier) |

### `treeman tui`

Open the full-screen worktree dashboard

```
Opens the worktree dashboard with the live daemon event stream. Needs a terminal.
```

Examples:

```
treeman tui
```

See also: `treeman worktree list`, `treeman logs tail --follow`.

### `treeman git`

Run common git workflow tasks

### `treeman git commit [initial message words...]`

Commit with a branch ticket prefix

Examples:

```
treeman git commit PROJ-1234 fix the bug
treeman git commit "fix the bug"
```

See also: `treeman git amend`, `treeman git push`.

### `treeman git push`

Push the current branch to origin

Examples:

```
treeman git push
```

See also: `treeman git pull`, `treeman git sync-branch`.

### `treeman git add [paths to pre-stage...]`

Stage files interactively

Examples:

```
treeman git add
treeman git add internal/ cmd/
```

See also: `treeman git commit`, `treeman git discard`.

### `treeman git diff [branch]`

Diff the worktree or compare a branch

Examples:

```
treeman git diff
treeman git diff main
treeman git diff main --patch
```

See also: `treeman git status`, `treeman git log`.

| Flag | Usage |
|---|---|
| `-p`, `--pick` | pick the comparison branch interactively |
| `--patch` | write the diff to <cur>--<target>.diff instead of paging |

### `treeman git status`

Show a short git status

Examples:

```
treeman git status
```

See also: `treeman git diff`, `treeman worktree show`.

### `treeman git switch [branch]`

Switch this worktree to a branch, creating it if needed

Examples:

```
treeman git switch
treeman git switch develop
treeman git switch feature/KON-1234-new-thing
```

See also: `treeman go`, `treeman git pull`.

### `treeman git pull`

Pull the current branch from origin

Examples:

```
treeman git pull
treeman git pull --all
treeman git pull --base
```

See also: `treeman git fetch`, `treeman git push`.

| Flag | Usage |
|---|---|
| `-a`, `--all` | pull all branches |
| `-p`, `--pick` | pull a selected origin branch |
| `-b`, `--base` | pull the origin branch the current branch was forked off |

### `treeman git fetch`

Fetch from origin or every remote

Examples:

```
treeman git fetch
treeman git fetch --all
```

See also: `treeman git pull`, `treeman worktree sync`.

| Flag | Usage |
|---|---|
| `-a`, `--all` | fetch from every remote |

### `treeman git stash`

Stash all local changes

Examples:

```
treeman git stash
```

See also: `treeman git stash pop`, `treeman git wipe`.

### `treeman git stash pop`

Pop a selected stash

Examples:

```
treeman git stash pop
```

See also: `treeman git stash`, `treeman git wipe`.

### `treeman git stash clear`

Drop the entire stash stack

Examples:

```
treeman git stash clear
```

See also: `treeman git stash`, `treeman git wipe`.

### `treeman git wipe`

Wipe local changes and drop them

Examples:

```
treeman git wipe
treeman git wipe --all
```

See also: `treeman git stash`, `treeman git discard`.

| Flag | Usage |
|---|---|
| `-a`, `--all` | also clear the entire stash stack |

### `treeman git log [filter words...]`

Browse commits with cherry-pick and revert

Examples:

```
treeman git log
treeman git log PROJ-1234
```

See also: `treeman git amend`, `treeman git undo`.

| Flag | Usage |
|---|---|
| `-n`, `--limit` | number of commits to load |

### `treeman git amend`

Amend the last commit

Examples:

```
treeman git amend
treeman git amend --no-edit
```

See also: `treeman git undo`, `treeman git fixup`.

| Flag | Usage |
|---|---|
| `--no-edit` | keep the existing message; just fold in staged changes |

### `treeman git undo`

Undo the last commit, keeping changes staged

Examples:

```
treeman git undo
```

See also: `treeman git amend`, `treeman git fixup`.

### `treeman git discard`

Discard changes on selected files

Examples:

```
treeman git discard
```

See also: `treeman git wipe`, `treeman git add`.

### `treeman git branch-delete`

Delete local branches from a picker

Examples:

```
treeman git branch-delete
```

See also: `treeman git push`, `treeman go`.

### `treeman git sync-branch`

Update the branch from its base

Examples:

```
treeman git sync-branch
treeman git sync-branch --rebase
```

See also: `treeman git pull`, `treeman git push`.

| Flag | Usage |
|---|---|
| `-b`, `--base` | base branch (default: repo default branch) |
| `--rebase` | rebase onto the base instead of merging |

### `treeman git fixup`

Fold staged changes into a picked commit

Examples:

```
treeman git fixup
treeman git fixup --no-rebase
```

See also: `treeman git commit`, `treeman git amend`.

| Flag | Usage |
|---|---|
| `--no-rebase` | create the fixup! commit but skip the autosquash rebase |

### `treeman mcp`

Run the MCP server for agents (stdio or HTTP)

```
Serves every treeman tool over the Model Context Protocol.
The default transport is stdio (one server per client); pass --http to
serve one shared HTTP daemon at a loopback address, or --http=<addr>
to choose the bind address.
```

Examples:

```
treeman mcp
treeman mcp --http
```

### `treeman notify`

Send and test desktop notifications

### `treeman notify test`

Send a sample desktop notification

```
Fires a single test banner through the configured (or
auto-detected) notification backend, so you can confirm notify-send
(Linux) / osascript (macOS) actually shows a notification before
enabling notifications: in your config.

Works regardless of notifications.enabled — it tests the transport, not
the opt-in. Use --backend to probe a specific sender.
```

Examples:

```
treeman notify test
treeman notify test --backend notify-send
```

`--json`: see [treeman notify test](cli-json.md#treeman-notify-test).

| Flag | Usage |
|---|---|
| `-b`, `--backend` | auto \| notify-send \| osascript \| none (default: notifications.backend, else auto) |


## Shell integration

### Completions

urfave/cli ships a `completion` generator; treeman keeps it visible and
every `[worktree]` argument completes the repo's worktree branches, then
their slugs:

    source <(treeman completion zsh)     # zsh
    source <(treeman completion bash)    # bash
    treeman completion fish | source     # fish
    treeman completion pwsh | Out-String | Invoke-Expression   # pwsh

### tm

`treeman go` prints the directory to `cd` into on stdout and nothing else.
The `tm` shell function is treeman under a short name that also does the
`cd`: a treeman command runs as treeman, with the same completion, and
anything else goes to `treeman go`. Load it from the binary so it can
never be older than the binary:

    eval "$(treeman shell-init zsh)"    # zsh
    eval "$(treeman shell-init bash)"   # bash
    treeman shell-init fish | source    # fish

The same shims live in `contrib/tm.zsh`, `contrib/tm.bash` and
`contrib/tm.fish`, regenerated by `just sync-docs` from the source
`treeman shell-init` embeds.

All three expose the same `tm` usage matrix:

    tm                                pick a worktree or branch to cd to (ctrl+c creates one from the query)
    tm [-b <base>] <worktree|branch>  cd to the worktree (creating it from <base> if needed)
    tm go [...]                       the same as without go, for a worktree named like a treeman command
    tm -                              cd to the previously visited worktree
    tm main                           cd to the main worktree (with arguments it runs treeman main)
    tm rm [--force]                   delete the current worktree (flags go to worktree delete), then cd to the main worktree; refused in the main worktree
    tm ls                             list worktrees (treeman worktree list)
    tm <command> [...]                run treeman <command> [...], completed as treeman completes it

`--name <fn>` (`-n`) defines the function, and its completion, under
another name, so a wrapper of your own is never needed:

    eval "$(treeman shell-init zsh --name gwt)"   # gwt feature/x, gwt -, gwt main, gwt rm, gwt ls, gwt status

## Exit codes

A script can branch on the exit status alone:

| Exit | Code | Meaning |
|---|---|---|
| 0 | | done — including informational results such as `daemon status` reporting the daemon down |
| 1 | `ambiguous` | a name matches several worktrees equally well; the message lists them |
| 1 | `failed` | the operation ran and failed: a hook exited non-zero, an engine refused |
| 2 | `usage` | the command cannot run as given: an unknown flag (a removed spelling such as `--foreground` names its replacement), an extra or missing argument, `--timeout` without `--wait`, or a picker or confirmation without a terminal. Pickers name the argument to pass instead; confirmations name `--yes` and what needed confirming. Commands that are interactive by nature (`tui`, `git add`, `git log`, `git fixup`, `git discard`, `git branch-delete`) say they need a terminal |
| 3 | `daemon_unavailable` | the command needs treemand and it is not reachable: `daemon status --fail-if-down`, `--require-daemon`, or a command that only talks to the daemon (`daemon status --verbose`, `daemon reload`, `worktree sync`) |
| 4 | `not_found` | a name matches nothing: no such worktree (the message lists up to five close names), repo, generation or log |
| 5 | `timeout` | a wait (`--wait --timeout`, `worktree wait --timeout`) gave up; the work may still be running |
| 6 | `conflict` | a safety check refused, one that `--force` or `--yes` would pass: a declined confirmation, deleting the worktree you are in, a file `init` would overwrite, a repo with active worktrees |
| 130 | `interrupted` | SIGINT or SIGTERM stopped the command; a second signal stops it at once |

