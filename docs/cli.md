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
  (`prepare`, `db reset`, `db save`, `hook run`, `snapshots prune|purge`)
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

| Flag | Usage |
|---|---|
| `-C` | run as if treeman was started in this directory instead of the current one (as git -C) |
| `--config` | user-global config file (overrides TREEMAN_CONFIG) |
| `--color` | when to colorize output: auto \| always \| never (NO_COLOR beats always) |
| `-y`, `--yes` | answer yes to every confirmation, saying on stderr what was assumed; without it a confirmation needs a terminal |
| `--json` | print the result as one JSON document (JSON Lines for a stream) and a failure as one JSON line on stderr |
| `--plain` | print the result as plain text: tab-separated columns, no header, no colour, no truncation (the default when stdout is not a terminal) |
| `-q`, `--quiet` | print no progress, status lines or hints on stderr; errors still print |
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
with their paths. A name is never read as a path. `prepare`, `db`,
`hook run`, `worktree finalize` and `worktree delete` also accept a
directory (or `main`) whose checkout is not registered yet.

Run a command for another repo, or from outside one, with the global
`-C <dir>`, as with git. `--repo` remains only where it filters a
command that spans every registered repo (`status`, `worktree list`,
`worktree gc`, `logs purge`, `daemon reload`).

## Commands

### `treeman worktree`

Aliases: `wt`

worktree lifecycle

### `treeman worktree create`

create a worktree end-to-end

Usage: `treeman worktree create <branch>`

```
Creates a linked worktree, patches the env files, registers it
in SQLite, then hands the rest to the daemon: links, copies and ports.
The worktree stays dormant (no setup hooks, no databases) until it is
first used: `treeman worktree go` into it, `treeman prepare`,
`treeman db reset` or `treeman worktree finalize` sets it up.
--setup sets it up right away instead. Default is dispatch-and-return;
--wait subscribes to the run's events and blocks until finalize
completes (its live progress lines are plain text on stderr,
machine-parseable when piped).

Prints the new worktree's path (with --json, the worktree object); its
progress goes to stderr.

Examples:
  treeman worktree create PROJ-1234
  treeman worktree create feature/x --from origin/develop
  treeman worktree create feature/x --setup --wait   # block until its databases exist
  cd "$(treeman worktree create feat)"
```

`--json`: see [treeman worktree create](cli-json.md#treeman-worktree-create).

| Flag | Usage |
|---|---|
| `--from` | base branch |
| `--path` | explicit worktree path |
| `--setup` | run setup now instead of on first use |
| `--skip-hooks` | checkout only: no create hooks, no databases (links/copies/patches still applied inline) |
| `--skip-prepare` | run hooks/links/copies/patches but provision no databases |
| `--no-fetch` | skip the pre-create `git fetch origin <base>` (defaults on so new branches pick up upstream commits) |
| `--wait` | block until the work this command started has finished, exiting non-zero if it failed (default: dispatch and return) |
| `--timeout` | with --wait: give up after this long and exit 5; the work keeps running (default: no limit) |

### `treeman worktree delete`

delete a worktree end-to-end

Usage: `treeman worktree delete [worktree...]`

The worktree is named as in [Naming a worktree](#naming-a-worktree).

```
Runs teardown hooks + DB teardown + git worktree remove, then
removes the registry row. The teardown is dispatched to the daemon
over the RPC socket — the CLI returns immediately. --wait instead
blocks until the teardown is complete, its background engine cleanup
included (live spinner on a TTY). If the daemon can't be reached (even after
autostart), the teardown runs in-process instead (blocks until done).

A worktree that another process is still using (its working
directory, executable, or an open or mapped file is inside the
worktree) is refused, naming each process, even with --force: deleting
it would pull vendor/, node_modules/ and binaries out from under a
running deploy, server or editor. The invoking shell and treemand's
own processes don't count.

Several targets may be given, and the no-argument picker is a
Tab-toggle multi-select — both delete every named worktree in one
invocation.

Each target is resolved before anything is deleted; one that matches
no worktree fails the whole command. A target that fails, or whose
destroy confirmation is declined, is skipped: the others are still
deleted, the result lists the skipped ones with why, and the command
exits non-zero.

Examples:
  treeman worktree delete PROJ-1234
  treeman worktree delete PROJ-1234 --wait         # block until dropped
  treeman worktree delete PROJ-1234 PROJ-5678       # several at once
  treeman worktree delete '#12'                     # by registry id
  treeman worktree delete /path/to/wt --force      # remove stale registry entry
```

`--json`: see [treeman worktree delete](cli-json.md#treeman-worktree-delete).

| Flag | Usage |
|---|---|
| `--force` | delete although the directory is gone (a stale registry entry) or a teardown already looks in progress, and carry on past a failed git worktree remove |
| `-n`, `--dry-run` | resolve the target + print the git state and the per-engine drop plan; change nothing, connect nowhere |
| `--detached` |  |
| `--wait` | block until the work this command started has finished, exiting non-zero if it failed (default: dispatch and return) |
| `--timeout` | with --wait: give up after this long and exit 5; the work keeps running (default: no limit) |

### `treeman worktree register`

register a worktree path (metadata only)

Usage: `treeman worktree register [path]`

`--json`: see [treeman worktree register](cli-json.md#treeman-worktree-register).

| Flag | Usage |
|---|---|
| `-b`, `--branch` |  |
| `--slug` | adopt this slug (and so the databases named after it), e.g. the old slug of a worktree registered anew after a move |

### `treeman worktree unregister`

mark a worktree deleted in SQLite without touching git

Usage: `treeman worktree unregister [path]`

`--json`: see [treeman worktree unregister](cli-json.md#treeman-worktree-unregister).

### `treeman worktree list`

list active worktrees

`--json`: see [treeman worktree list](cli-json.md#treeman-worktree-list).

| Flag | Usage |
|---|---|
| `--columns` | comma-separated columns in display order: branch, state, ports, age, path, slug, id, repo, status, size, head, visited |
| `--state` | only worktrees in this lifecycle state; repeatable |
| `--sort` | branch \| age (newest first) \| visited (most recent first) \| id |
| `--repo` | only the worktrees of the repo at this path |
| `--all` | list every registered repo (default: the cwd's repo when inside one, every repo otherwise) |

### `treeman worktree show`

show a worktree's identity, ports and stores (defaults to the worktree containing the current directory)

Usage: `treeman worktree show [worktree]`

The worktree is named as in [Naming a worktree](#naming-a-worktree).

`--json`: see [treeman worktree show](cli-json.md#treeman-worktree-show).

### `treeman worktree get`

print one or more facts about a worktree

Usage: `treeman worktree get <field>... [worktree]`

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

`--json`: see [treeman worktree get](cli-json.md#treeman-worktree-get).

### `treeman worktree env`

print the TREEMAN_* environment variables hooks and services receive

Usage: `treeman worktree env [worktree]`

The worktree is named as in [Naming a worktree](#naming-a-worktree).

`--json`: see [treeman worktree env](cli-json.md#treeman-worktree-env).

| Flag | Usage |
|---|---|
| `--export` | prefix each line with `export ` for `eval "$(treeman worktree env --export)"` |

### `treeman worktree logs`

tail events scoped to a worktree (shorthand for `logs tail --worktree`)

Usage: `treeman worktree logs [worktree]`

The worktree is named as in [Naming a worktree](#naming-a-worktree).

`--json`: see [treeman worktree logs](cli-json.md#treeman-worktree-logs).

| Flag | Usage |
|---|---|
| `-n` | max events to return |
| `-f`, `--follow` | stream new events as they arrive (with --json: one JSON object per line) |
| `-A`, `--all` | show events from every worktree (defeats the cwd auto-filter) |
| `-l`, `--level` | filter by level (debug\|info\|warn\|error); repeatable |
| `-t`, `--event-type` | filter by exact event_type; repeatable |
| `-p`, `--phase` | filter by phase (precreate\|postcreate\|...); repeatable |
| `--since` | only events newer than this (e.g. 10m, 2h, 2026-05-21T00:00) |
| `--payload` | substring match against payload_json |
| `--pager` | page the output through $PAGER (less -FRX when unset) when stdout is a terminal |
| `--hooks` | show recent hook_runs rows instead of events |

### `treeman worktree wait`

block until the daemon's finalize for a worktree completes

Usage: `treeman worktree wait [worktree]`

The worktree is named as in [Naming a worktree](#naming-a-worktree).

```
Returns when the worktree's newest finalize ends, printing the
worktree (with --json, its object). The finalize that follows a plain
create leaves the worktree dormant (no setup hooks, no databases), so
the wait ends there. To block until its databases exist, run
`treeman worktree create <branch> --setup --wait` or
`treeman worktree finalize <worktree> --wait` instead.
```

`--json`: see [treeman worktree wait](cli-json.md#treeman-worktree-wait).

| Flag | Usage |
|---|---|
| `--timeout` | give up after this long and exit 5; the work keeps running (default: no limit) |

### `treeman worktree finalize`

set a worktree up now: setup hooks + prepare, also for a dormant one (default via daemon; --local runs inline)

Usage: `treeman worktree finalize [worktree]`

The worktree is named as in [Naming a worktree](#naming-a-worktree).

`--json`: see [treeman worktree finalize](cli-json.md#treeman-worktree-finalize).

| Flag | Usage |
|---|---|
| `--local` | run setup + prepare in this process instead of dispatching to the daemon |
| `--wait` | block until the work this command started has finished, exiting non-zero if it failed (default: dispatch and return) |
| `--timeout` | with --wait: give up after this long and exit 5; the work keeps running (default: no limit) |

### `treeman worktree back`

print main repo path (with --remove, drop current worktree if clean)

`--json`: see [treeman worktree back](cli-json.md#treeman-worktree-back).

| Flag | Usage |
|---|---|
| `--remove` | delete current worktree if clean, fully pushed and not in use by another process |
| `--force` | with --remove: pass --force to delete |

### `treeman worktree prev`

print previously-visited worktree (registry-tracked; cross-shell)

`--json`: see [treeman worktree prev](cli-json.md#treeman-worktree-prev).

### `treeman worktree go`

resolve/create/checkout a worktree by name or branch (use as cd "$(treeman worktree go …)")

Usage: `treeman worktree go <name-or-branch>`

```
The navigation primitive: pure path resolution by default, --create to
spawn the worktree, --checkout for full branch routing (the `git switch` policy,
which may check out in the main repo). To always land in a worktree, use
`worktree switch`.
```

`--json`: see [treeman worktree go](cli-json.md#treeman-worktree-go).

| Flag | Usage |
|---|---|
| `--create` | create the worktree if nothing matches |
| `--checkout` | git checkout the branch (auto-routes main vs new worktree) instead of pure path resolution |
| `--from` | base branch (with --create/--checkout) |
| `--no-fetch` | skip the pre-checkout `git fetch origin <base>` |
| `--wait` | block until the work this command started has finished, exiting non-zero if it failed (default: dispatch and return) |
| `--timeout` | with --wait: give up after this long and exit 5; the work keeps running (default: no limit) |

### `treeman worktree switch`

switch to or create a branch's worktree — never checks out in the main repo (prints dest path for cd)

Usage: `treeman worktree switch [branch]`

`--json`: see [treeman worktree switch](cli-json.md#treeman-worktree-switch).

| Flag | Usage |
|---|---|
| `--from` | base branch when creating |
| `--no-fetch` | skip the pre-checkout fetch |
| `--wait` | block until the work this command started has finished, exiting non-zero if it failed (default: dispatch and return) |
| `--timeout` | with --wait: give up after this long and exit 5; the work keeps running (default: no limit) |

### `treeman worktree prune`

prune worktrees whose directory is gone (git worktree prune + registry reconcile)

`--json`: see [treeman worktree prune](cli-json.md#treeman-worktree-prune).

| Flag | Usage |
|---|---|
| `--wait` | block until the work this command started has finished, exiting non-zero if it failed (default: dispatch and return) |
| `--timeout` | with --wait: give up after this long and exit 5; the work keeps running (default: no limit) |

### `treeman worktree gc`

reclaim disk from merged/stale worktrees (delete merged, drop caches of stale)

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

With no selector, --stale 30d applies (the safe default). --dry-run
prints the plan and reclaimable bytes without touching anything.
```

`--json`: see [treeman worktree gc](cli-json.md#treeman-worktree-gc).

| Flag | Usage |
|---|---|
| `--repo` | only the worktrees of the repo at this path (default: every registered repo) |
| `--merged` | delete worktrees whose branch is merged into the default branch (or =<ref>) |
| `--stale` | duration without activity after which caches are reclaimed (e.g. 30d; '' disables) |
| `-n`, `--dry-run` | print the plan + reclaimable bytes; change nothing |
| `--wait` | block until the work this command started has finished, exiting non-zero if it failed (default: dispatch and return) |
| `--timeout` | with --wait: give up after this long and exit 5; the work keeps running (default: no limit) |

### `treeman git`

git workflow helpers (commit, push, add, diff, log, stash, switch)

### `treeman git commit`

commit with auto ticket prefix (trailing \ opens editor)

Usage: `treeman git commit [initial message words...]`

### `treeman git push`

push -u origin <branch> (guards protected branches + divergence)

### `treeman git add`

interactively stage files (M→patch, D→removal, A→untracked)

Usage: `treeman git add [paths to pre-stage...]`

### `treeman git diff`

working-tree diff, or three-dot diff vs a branch (--pick, --patch)

Usage: `treeman git diff [branch]`

| Flag | Usage |
|---|---|
| `--pick` | pick the comparison branch interactively |
| `--patch` | write the diff to <cur>--<target>.diff instead of paging |

### `treeman git status`

short status

### `treeman git pull`

pull current branch (--all, --pick an origin branch, or --base for the branch it was forked off)

| Flag | Usage |
|---|---|
| `-a`, `--all` | pull all branches |
| `--pick` | pull a selected origin branch |
| `--base` | pull the origin branch the current branch was forked off |

### `treeman git fetch`

fetch (--all for all remotes)

| Flag | Usage |
|---|---|
| `-a`, `--all` |  |

### `treeman git stash`

stash all local changes

### `treeman git stash pop`

pop a selected stash

### `treeman git stash clear`

drop the entire stash stack (with confirmation)

### `treeman git wipe`

wipe local changes (stash + drop; --all also clears the stash stack)

| Flag | Usage |
|---|---|
| `-a`, `--all` |  |

### `treeman git log`

interactive log (Enter: show, Ctrl+X: cherry-pick, Ctrl+R: revert, Ctrl+Y: copy hash)

Usage: `treeman git log [filter words...]`

| Flag | Usage |
|---|---|
| `-n`, `--limit` | number of commits to load |

### `treeman git switch`

checkout or create a branch, worktree-aware (prints dest path for cd)

Usage: `treeman git switch [branch]`

`--json`: see [treeman git switch](cli-json.md#treeman-git-switch).

| Flag | Usage |
|---|---|
| `--from` | base branch when creating |
| `--no-fetch` | skip the pre-checkout fetch |
| `--wait` | block until the work this command started has finished, exiting non-zero if it failed (default: dispatch and return) |
| `--timeout` | with --wait: give up after this long and exit 5; the work keeps running (default: no limit) |

### `treeman git amend`

amend the last commit (--no-edit keeps its message)

| Flag | Usage |
|---|---|
| `--no-edit` | keep the existing message; just fold in staged changes |

### `treeman git undo`

uncommit the last commit, keeping its changes staged (reset --soft HEAD~1)

### `treeman git discard`

discard working-tree changes on selected files (irreversible)

### `treeman git branch-delete`

delete local branches (picker; merged branches marked)

### `treeman git sync-branch`

update the current branch from its base (fetch + merge/rebase base in)

| Flag | Usage |
|---|---|
| `--base` | base branch (default: repo default branch) |
| `--rebase` | rebase onto the base instead of merging |

### `treeman git fixup`

commit staged changes as a fixup! of a picked commit, then autosquash

| Flag | Usage |
|---|---|
| `--no-rebase` | create the fixup! commit but skip the autosquash rebase |

### `treeman repos`

list repos enrolled in treeman

```
Reads the SQLite registry directly (no daemon round-trip), so it
works while the daemon is down. A repo is enrolled the first time
treeman touches it (worktree create, prepare, or daemon watch); drop one
with `treeman registry remove`.
```

`--json`: see [treeman repos](cli-json.md#treeman-repos).

### `treeman status`

summarize worktree health across all repos (bar/waybar widget)

```
Aggregates every active worktree across all registered repos into
four buckets — stable (ready), up (queued or preparing), down (queued
or tearing down), failed (last finalize errored) — and renders them.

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

`--json`: see [treeman status](cli-json.md#treeman-status).

| Flag | Usage |
|---|---|
| `--format` | table \| icon \| hover \| waybar \| <name from status.formats> (default: table on a TTY, else icon) |
| `--repo` | only the worktrees of the repo at this path (default: every registered repo) |
| `--watch` | re-render in place on an interval until Ctrl-C (terminal formats only; see --watch-interval) |
| `--watch-interval` | refresh interval for --watch (e.g. 2s, 500ms) |

### `treeman main`

manage main-worktree enrollment (per-branch DBs at repo root)

### `treeman main enable`

opt the repo root into the watcher lifecycle

`--json`: see [treeman main enable](cli-json.md#treeman-main-enable).

| Flag | Usage |
|---|---|
| `--wait` | block until the work this command started has finished, exiting non-zero if it failed (default: dispatch and return) |
| `--timeout` | with --wait: give up after this long and exit 5; the work keeps running (default: no limit) |

### `treeman main disable`

remove the repo root from the watcher lifecycle

`--json`: see [treeman main disable](cli-json.md#treeman-main-disable).

| Flag | Usage |
|---|---|
| `--purge` | after disabling, drop every per-branch DB the main_<branch> slug owns (current branch + every local branch). Engine resources only — the worktrees row stays soft-deleted for resurrection. |

### `treeman main status`

show main-worktree enrollment state

`--json`: see [treeman main status](cli-json.md#treeman-main-status).

### `treeman branches`

list local + remote-only branches with worktree occupancy

`--json`: see [treeman branches](cli-json.md#treeman-branches).

| Flag | Usage |
|---|---|
| `--local-only` | only branches with a local ref |
| `--remote-only` | only branches that exist on origin but not locally |
| `--available` | only branches not currently occupying a live worktree |

### `treeman prepare`

ensure → dump → migrate → snapshot → replicate

Usage: `treeman prepare [worktree]`

The worktree is named as in [Naming a worktree](#naming-a-worktree).

```
Default is dispatch-and-return; --wait blocks until the
prepare finished. With --json it always runs to completion and prints
the per-database outcomes.
```

`--json`: see [treeman prepare](cli-json.md#treeman-prepare).

| Flag | Usage |
|---|---|
| `--no-daemon` | run synchronously in this process without connecting to or starting a daemon (for CI) |
| `-n`, `--dry-run` | render the per-database pipeline plan (source dbs, dumps, migrate/seed commands, fanout) without executing anything |
| `--fresh` | restore every templated database and its test clones from the cached template even when they are already at the current fingerprint (discards state left by earlier test runs) |
| `--wait` | block until the work this command started has finished, exiting non-zero if it failed (default: dispatch and return) |
| `--timeout` | with --wait: give up after this long and exit 5; the work keeps running (default: no limit) |

### `treeman db`

per-worktree database operations

### `treeman db reset`

re-sync branch_scoped databases from the live base branch (defaults to the cwd's worktree)

Usage: `treeman db reset [worktree]`

The worktree is named as in [Naming a worktree](#naming-a-worktree).

`--json`: see [treeman db reset](cli-json.md#treeman-db-reset).

| Flag | Usage |
|---|---|
| `--engine` | restrict the reset to one engine family (mysql, postgres, mongodb, redis, elasticsearch; aliases like mariadb/postgresql/valkey/dragonfly accepted) |
| `-n`, `--dry-run` | list the branch_scoped namespaces that would be dropped + re-seeded; change nothing, connect nowhere |
| `--wait` | block until the work this command started has finished, exiting non-zero if it failed (default: dispatch and return) |
| `--timeout` | with --wait: give up after this long and exit 5; the work keeps running (default: no limit) |

### `treeman db save`

capture branch_scoped databases into the current branch's durable copies without switching (defaults to the cwd's worktree)

Usage: `treeman db save [worktree]`

The worktree is named as in [Naming a worktree](#naming-a-worktree).

`--json`: see [treeman db save](cli-json.md#treeman-db-save).

| Flag | Usage |
|---|---|
| `--engine` | restrict the save to one engine family (mysql, postgres, mongodb, redis, elasticsearch; aliases like mariadb/postgresql/valkey/dragonfly accepted) |
| `--wait` | block until the work this command started has finished, exiting non-zero if it failed (default: dispatch and return) |
| `--timeout` | with --wait: give up after this long and exit 5; the work keeps running (default: no limit) |

### `treeman db status`

show each store's name, scope, server and last build (defaults to the cwd's worktree)

Usage: `treeman db status [worktree]`

The worktree is named as in [Naming a worktree](#naming-a-worktree).

`--json`: see [treeman db status](cli-json.md#treeman-db-status).

### `treeman sync`

fetch + advance worktrees to upstream (manual override of auto-fetch)

Usage: `treeman sync [path]`

`--json`: see [treeman sync](cli-json.md#treeman-sync).

| Flag | Usage |
|---|---|
| `--all` | sync every registered repo |
| `--status` | print sync status only; do not fetch |

### `treeman hook`

run a hook phase

### `treeman hook run`

run a hook phase in a worktree using its repo's config

Usage: `treeman hook run <create-before-engines|create-after-engines|delete-before-engines|delete-after-engines|checkout|reset-after-engines> [worktree]`

The worktree is named as in [Naming a worktree](#naming-a-worktree).

`--json`: see [treeman hook run](cli-json.md#treeman-hook-run).

| Flag | Usage |
|---|---|
| `--wait` | block until the work this command started has finished, exiting non-zero if it failed (default: dispatch and return) |
| `--timeout` | with --wait: give up after this long and exit 5; the work keeps running (default: no limit) |

### `treeman logs`

query the SQLite event log

### `treeman logs tail`

print recent events, optionally streaming new ones with --follow

```
Examples:
  treeman logs tail
  treeman logs tail --follow
  treeman logs tail -w PROJ-1234 --level warn --level error
  treeman logs tail --since 5m --json | jq .
  treeman logs tail --event-type worktree:create:end --event-type worktree:create:start

--json prints the events as one array; with --follow it prints one
event per line (JSON Lines) as they arrive. --pager pages the output
through $PAGER (default: less -FRX) when stdout is a terminal.
```

`--json`: see [treeman logs tail](cli-json.md#treeman-logs-tail).

| Flag | Usage |
|---|---|
| `-n` | max events to return |
| `-f`, `--follow` | stream new events as they arrive (with --json: one JSON object per line) |
| `-A`, `--all` | show events from every worktree (defeats the cwd auto-filter) |
| `-l`, `--level` | filter by level (debug\|info\|warn\|error); repeatable |
| `-t`, `--event-type` | filter by exact event_type; repeatable |
| `-p`, `--phase` | filter by phase (precreate\|postcreate\|...); repeatable |
| `--since` | only events newer than this (e.g. 10m, 2h, 2026-05-21T00:00) |
| `--payload` | substring match against payload_json |
| `--pager` | page the output through $PAGER (less -FRX when unset) when stdout is a terminal |
| `-w`, `--worktree` | only the events of this worktree (named as a [worktree] argument is) |

### `treeman logs grep`

search events whose message (or --payload) matches a pattern

Usage: `treeman logs grep <pattern>`

```
Examples:
  treeman logs grep "snapshot cache"
  treeman logs grep "^prepare" --regex
  treeman logs grep checksum --search-payload --level info
```

`--json`: see [treeman logs grep](cli-json.md#treeman-logs-grep).

| Flag | Usage |
|---|---|
| `-n` | max events to return |
| `-f`, `--follow` | stream new events as they arrive (with --json: one JSON object per line) |
| `-A`, `--all` | show events from every worktree (defeats the cwd auto-filter) |
| `-l`, `--level` | filter by level (debug\|info\|warn\|error); repeatable |
| `-t`, `--event-type` | filter by exact event_type; repeatable |
| `-p`, `--phase` | filter by phase (precreate\|postcreate\|...); repeatable |
| `--since` | only events newer than this (e.g. 10m, 2h, 2026-05-21T00:00) |
| `--payload` | substring match against payload_json |
| `--pager` | page the output through $PAGER (less -FRX when unset) when stdout is a terminal |
| `-w`, `--worktree` | only the events of this worktree (named as a [worktree] argument is) |
| `-e`, `--regex` | treat the pattern as a Go regexp instead of a substring |
| `--search-payload` | search the payload_json column instead of the message |

### `treeman logs hooks`

show recent hook_runs (precreate/postcreate/predelete/postdelete) for a worktree

Usage: `treeman logs hooks [worktree]`

The worktree is named as in [Naming a worktree](#naming-a-worktree).

```
Examples:
  treeman logs hooks                # cwd-resolved worktree
  treeman logs hooks PROJ-1234
  treeman logs hooks --all          # every worktree
  treeman logs hooks --show 42      # render captured stdout+stderr for run id 42
  treeman logs hooks --json | jq .

The worktree argument is optional — when omitted, the worktree
containing the current working directory is used. Pass --all to
span every worktree (e.g. when running from outside any repo).

--show takes a hook_run id (from the ID column) and writes the
captured merged stdout+stderr to stdout verbatim — ANSI escapes
included, so the original terminal colors round-trip.
```

`--json`: see [treeman logs hooks](cli-json.md#treeman-logs-hooks).

| Flag | Usage |
|---|---|
| `-n` | max rows |
| `-A`, `--all` | show hook runs from every worktree (skips cwd auto-resolve) |
| `--show` | render captured stdout+stderr for the given hook_run id |
| `--view` | with --show: interactive scroll/search viewer (/ jump, n/N repeat, q quit) instead of a verbatim dump |
| `--pager` | page the output through $PAGER (less -FRX when unset) when stdout is a terminal |

### `treeman logs purge`

delete event-log rows by filter (at least one filter required)

```
At least one filter must be supplied so an unfiltered call can
never wipe the whole table.

  treeman logs purge --older-than 30d
  treeman logs purge --worktree PROJ-1234
  treeman logs purge --level debug --older-than 7d
```

`--json`: see [treeman logs purge](cli-json.md#treeman-logs-purge).

| Flag | Usage |
|---|---|
| `--repo` | only the events of the repo at this path (default: every registered repo) |
| `-w`, `--worktree` | only the events of this worktree (named as a [worktree] argument is) |
| `--older-than` | duration (24h, 7d) or RFC3339 cutoff |
| `-l`, `--level` |  |
| `-t`, `--event-type` |  |

### `treeman config`

config helpers

### `treeman config validate`

validate the config loads without error

`--json`: see [treeman config validate](cli-json.md#treeman-config-validate).

### `treeman config show`

dump the resolved config

`--json`: see [treeman config show](cli-json.md#treeman-config-show).

| Flag | Usage |
|---|---|
| `--resolved` | also print the connection each engine resolves to |
| `--pager` | page the output through $PAGER (less -FRX when unset) when stdout is a terminal |

### `treeman config set`

patch a single field of .treeman.yaml by dotted path (preserves comments + key order)

Usage: `treeman config set <path> <value>`

```
<value> is parsed as JSON when possible (so 30, true, "x", ["a","b"] all
work) and falls back to a literal string otherwise.

Examples:
  treeman config set stores.app.engine mariadb
  treeman config set files.vendor link
  treeman config set --global snapshots.gc_interval_minutes 30
```

`--json`: see [treeman config set](cli-json.md#treeman-config-set).

| Flag | Usage |
|---|---|
| `--global` | edit the user-global ~/.config/treeman/config.yaml instead of .treeman.yaml |

### `treeman config unset`

remove a key or sequence element from the config by dotted path (comments preserved, prior content lands in history)

Usage: `treeman config unset <path>`

```
Examples:
  treeman config unset files.vendor
  treeman config unset files.node_modules
  treeman config unset --global daemon.log_level
```

`--json`: see [treeman config unset](cli-json.md#treeman-config-unset).

| Flag | Usage |
|---|---|
| `--global` | edit the user-global ~/.config/treeman/config.yaml instead of .treeman.yaml |

### `treeman config history`

list stored .treeman.yaml generations for this repo

`--json`: see [treeman config history](cli-json.md#treeman-config-history).

| Flag | Usage |
|---|---|
| `--global` | list generations of the user-global config instead of .treeman.yaml |

### `treeman config restore`

write a stored generation back to .treeman.yaml

Usage: `treeman config restore <generation>`

`--json`: see [treeman config restore](cli-json.md#treeman-config-restore).

| Flag | Usage |
|---|---|
| `--global` | restore a generation of the user-global config instead of .treeman.yaml |

### `treeman schema`

JSON schema helpers

### `treeman schema dump`

| Flag | Usage |
|---|---|
| `--out` |  |
| `--scope` | full (default, every key) \| global (~/.config/treeman/config.yaml keys) \| repo (.treeman.yaml keys) |

### `treeman schema install`

`--json`: see [treeman schema install](cli-json.md#treeman-schema-install).

| Flag | Usage |
|---|---|
| `--global` | write to the user-global path instead of <repo>/schemas/ |
| `--url` | skip the file write; point the modeline at the upstream URL |

### `treeman daemon`

daemon lifecycle

### `treeman daemon start`

start treemand in the background (no-op when already running)

`--json`: see [treeman daemon start](cli-json.md#treeman-daemon-start).

### `treeman daemon stop`

request a graceful treemand shutdown

### `treeman daemon reload`

ask the daemon to re-read config + restart watchers (no process restart)

| Flag | Usage |
|---|---|
| `--repo` | only the configs of the repo at this path (default: every registered repo) |

### `treeman daemon status`

show whether treemand is running (pid, version, watchers)

```
Exits 0 whether or not the daemon is up (a stopped daemon is a
status, not an error) — pass --fail-if-down for scripting gates, which
escalates a missing/mismatched daemon to exit code 3.
```

`--json`: see [treeman daemon status](cli-json.md#treeman-daemon-status).

| Flag | Usage |
|---|---|
| `--fail-if-down` | exit 3 when the daemon is unreachable (or speaks the wrong protocol) instead of 0 |

### `treeman daemon state`

live runtime snapshot — watchers, in-flight finalizes/teardowns, auto-fetch backoffs (CLI twin of the MCP daemon_state tool)

`--json`: see [treeman daemon state](cli-json.md#treeman-daemon-state).

### `treeman daemon install`

install + enable the treemand auto-start unit (systemd user service on Linux, launchd on macOS)

### `treeman daemon uninstall`

remove the treemand auto-start unit

### `treeman frameworks`

framework detection

### `treeman frameworks detect`

`--json`: see [treeman frameworks detect](cli-json.md#treeman-frameworks-detect).

### `treeman slug`

print the slug treeman derives for a worktree

Usage: `treeman slug [path]`

`--json`: see [treeman slug](cli-json.md#treeman-slug).

### `treeman init`

`--json`: see [treeman init](cli-json.md#treeman-init).

| Flag | Usage |
|---|---|
| `--force` | overwrite an existing config file |
| `--global` | scaffold the user-global ~/.config/treeman/config.yaml (machine-wide defaults) instead of a per-repo .treeman.yaml |
| `--engine` | comma-separated engines to activate in stores: (e.g. mysql,postgres,redis) — emits minimal blocks when detection found no framework |
| `--interactive` | pick engines from a terminal picker instead of --engine (needs a terminal) |

### `treeman doctor`

health-check the local treeman setup

```
Prints one line per check on stderr and a verdict; the checks are
the result (with --json, one array). Exits non-zero when a check
failed.
```

`--json`: see [treeman doctor](cli-json.md#treeman-doctor).

| Flag | Usage |
|---|---|
| `--fix` | auto-apply remediations: `daemon` (start via daemonctl), `config` (scaffold after confirm), `schema` (install), `registry` (repair), `snapshots` (drop orphans); re-runs the probe so the printed result reflects the post-fix state |
| `--legacy-sweep` | with --fix: also list every template, durable, mysql restore-stage and test-clone namespace on each engine once to drop the leftovers created before treeman recorded pending creates and record the test clones of existing worktrees (reads the whole server; never runs otherwise) |

### `treeman registry`

SQLite worktree-registry maintenance

### `treeman registry list`

Aliases: `ls`

list repos enrolled in the registry

```
Reads the SQLite registry directly (no daemon round-trip), so it
works while the daemon is down. A repo is enrolled the first time
treeman touches it (worktree create, prepare, or daemon watch); drop one
with `treeman registry remove`.
```

`--json`: see [treeman registry list](cli-json.md#treeman-registry-list).

### `treeman registry repair`

reconcile the SQLite registry with `git worktree list` (register drift / mark missing)

`--json`: see [treeman registry repair](cli-json.md#treeman-registry-repair).

### `treeman registry remove`

drop a repo from the SQLite registry (stops watchers, removes tracking rows; leaves external state alone)

```
Refuses by default when any worktree row under the repo is still
active (deleted_at IS NULL) — that almost always means running
services, on-disk checkouts, or per-worktree databases. Pass --force
to remove anyway; this only deletes registry rows and never destroys
external resources.

Examples:
  treeman -C /abs/path registry remove
  treeman -C /abs/path registry remove --force
  treeman -C /abs/path registry remove --yes
```

`--json`: see [treeman registry remove](cli-json.md#treeman-registry-remove).

| Flag | Usage |
|---|---|
| `--force` | remove even when active worktrees exist |

### `treeman snapshots`

snapshot cache visibility + purge

### `treeman snapshots list`

list cached snapshots (template DBs) for this repo

`--json`: see [treeman snapshots list](cli-json.md#treeman-snapshots-list).

### `treeman snapshots prune`

delete snapshot rows whose engine-side template no longer exists (orphans); live templates untouched

`--json`: see [treeman snapshots prune](cli-json.md#treeman-snapshots-prune).

| Flag | Usage |
|---|---|
| `--wait` | block until the work this command started has finished, exiting non-zero if it failed (default: dispatch and return) |
| `--timeout` | with --wait: give up after this long and exit 5; the work keeps running (default: no limit) |

### `treeman snapshots purge`

drop every cached snapshot for this repo and force the next prepare to rebuild

`--json`: see [treeman snapshots purge](cli-json.md#treeman-snapshots-purge).

| Flag | Usage |
|---|---|
| `--wait` | block until the work this command started has finished, exiting non-zero if it failed (default: dispatch and return) |
| `--timeout` | with --wait: give up after this long and exit 5; the work keeps running (default: no limit) |

### `treeman mcp`

run the Model Context Protocol server (stdio, or --http for a shared HTTP daemon)

### `treeman notify`

desktop notification helpers

### `treeman notify test`

send a sample desktop notification to verify the backend

```
Fires a single test banner through the configured (or
auto-detected) notification backend, so you can confirm notify-send
(Linux) / osascript (macOS) actually shows a notification before
enabling notifications: in your config.

Works regardless of notifications.enabled — it tests the transport, not
the opt-in. Use --backend to probe a specific sender.
```

`--json`: see [treeman notify test](cli-json.md#treeman-notify-test).

| Flag | Usage |
|---|---|
| `-b`, `--backend` | auto \| notify-send \| osascript \| none (default: notifications.backend, else auto) |

### `treeman tui`

full-screen dashboard: worktrees + live daemon events (needs a TTY)


## Shell integration

### Completions

urfave/cli ships a `completion` generator; treeman keeps it visible and
every `[worktree]` argument completes the repo's worktree branches, then
their slugs:

    source <(treeman completion zsh)     # zsh
    source <(treeman completion bash)    # bash
    treeman completion fish | source     # fish
    treeman completion pwsh | Out-String | Invoke-Expression   # pwsh

### cd helpers

`worktree go` and `worktree back` print resolved paths on stdout, so a
shell function can `cd` for you. Ready-made shims per shell:

| Shell | File | Install |
|---|---|---|
| zsh | `contrib/tm.zsh` | `source /path/to/treeman/contrib/tm.zsh` in `~/.zshrc` |
| bash | `contrib/tm.bash` | `source /path/to/treeman/contrib/tm.bash` in `~/.bashrc` |
| fish | `contrib/tm.fish` | `source /path/to/treeman/contrib/tm.fish` in `config.fish` |

All three expose the same `tm` usage matrix:

    tm proj-123          # cd into existing worktree (or report missing)
    tm proj-123 -c       # create + cd to new worktree
    tm new proj-123      # same as `tm proj-123 -c`
    tm -                 # cd back to main repo
    tm - --remove        # cd back + drop current worktree if clean
    tm list              # passthrough to `treeman worktree list`

## Exit codes

A script can branch on the exit status alone:

| Exit | Code | Meaning |
|---|---|---|
| 0 | | done — including informational results such as `daemon status` reporting the daemon down |
| 1 | `ambiguous` | a name matches several worktrees equally well; the message lists them |
| 1 | `failed` | the operation ran and failed: a hook exited non-zero, an engine refused |
| 2 | `usage` | the command cannot run as given: an unknown flag (a removed spelling such as `--foreground` names its replacement), an extra or missing argument, `--timeout` without `--wait`, or a picker or confirmation without a terminal. Pickers name the argument to pass instead; confirmations name `--yes` and what needed confirming. Commands that are interactive by nature (`tui`, `git add`, `git log`, `git fixup`, `git discard`, `git branch-delete`) say they need a terminal |
| 3 | `daemon_unavailable` | the command needs treemand and it is not reachable: `daemon status --fail-if-down`, `--require-daemon`, or a command that only talks to the daemon (`daemon state`, `daemon reload`, `sync`) |
| 4 | `not_found` | a name matches nothing: no such worktree (the message lists up to five close names), repo, generation or log |
| 5 | `timeout` | a wait (`--wait --timeout`, `worktree wait --timeout`) gave up; the work may still be running |
| 6 | `conflict` | a safety check refused, one that `--force` or `--yes` would pass: a declined confirmation, a worktree in use by another process or the one you are in, a file `init` would overwrite, a repo with active worktrees |
| 130 | `interrupted` | SIGINT or SIGTERM stopped the command; a second signal stops it at once |

