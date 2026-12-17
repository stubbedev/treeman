# CLI reference

Auto-generated from the `treeman` binary's command tree.
Run `just sync-docs` after touching any subcommand to refresh.

## Global flags

Valid on every command, before or after the subcommand.

| Flag | Usage |
|---|---|
| `-C` | run as if treeman was started in this directory instead of the current one (as git -C) |
| `--config` | user-global config file (overrides TREEMAN_CONFIG) |
| `--color` | when to colorize output: auto \| always \| never (NO_COLOR beats always) |
| `-y`, `--yes` | answer yes to every confirmation, saying on stderr what was assumed; without it a confirmation needs a terminal |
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
--foreground subscribes to the run's events and blocks until finalize
completes (its live progress lines are plain text on stderr,
machine-parseable when piped).

Examples:
  treeman worktree create PROJ-1234
  treeman worktree create feature/x --from origin/develop
  treeman worktree create feature/x --setup --foreground   # block until its databases exist
  cd "$(treeman worktree create feat --print-path)"
```

| Flag | Usage |
|---|---|
| `--from` | base branch |
| `--path` | explicit worktree path |
| `--setup` | run setup now instead of on first use |
| `--skip-hooks` | checkout only: no create hooks, no databases (links/copies/patches still applied inline) |
| `--skip-prepare` | run hooks/links/copies/patches but provision no databases |
| `--no-fetch` | skip the pre-create `git fetch origin <base>` (defaults on so new branches pick up upstream commits) |
| `--print-path` | print only the new worktree path on stdout; status lines redirect to stderr (enables `cd "$(treeman worktree create …)"`) |
| `-f`, `--wait`, `--foreground` | stream the daemon's live progress and block until done, exiting non-zero on failure (default: dispatch and return) |

### `treeman worktree delete`

delete a worktree end-to-end

Usage: `treeman worktree delete [worktree...]`

The worktree is named as in [Naming a worktree](#naming-a-worktree).

```
Runs teardown hooks + DB teardown + git worktree remove, then
removes the registry row. The teardown is dispatched to the daemon
over the RPC socket — the CLI returns immediately. --foreground
instead blocks until the teardown's worktree:delete:end event lands
(live spinner on a TTY). If the daemon can't be reached (even after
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
no worktree fails the whole command.

Examples:
  treeman worktree delete PROJ-1234
  treeman worktree delete PROJ-1234 --foreground   # block until dropped
  treeman worktree delete PROJ-1234 PROJ-5678       # several at once
  treeman worktree delete '#12'                     # by registry id
  treeman worktree delete /path/to/wt --force      # remove stale registry entry
```

| Flag | Usage |
|---|---|
| `-f`, `--force` |  |
| `--foreground` | block until the daemon's teardown completes (worktree:delete:end); -f stays force, as in git |
| `--dry-run` | resolve the target + print the git state and the per-engine drop plan; change nothing, connect nowhere |
| `--detached` |  |

### `treeman worktree register`

register a worktree path (metadata only)

Usage: `treeman worktree register [path]`

| Flag | Usage |
|---|---|
| `-b`, `--branch` |  |
| `--slug` | adopt this slug (and so the databases named after it), e.g. the old slug of a worktree registered anew after a move |
| `--json` |  |

### `treeman worktree unregister`

mark a worktree deleted in SQLite without touching git

Usage: `treeman worktree unregister [path]`

| Flag | Usage |
|---|---|
| `--json` |  |

### `treeman worktree list`

list active worktrees

| Flag | Usage |
|---|---|
| `--json` |  |
| `--tsv` | machine output: one <path>\t<branch> line per active worktree (for shell consumption) |
| `--with-state` | include a STATE column derived from the most recent finalize event |
| `--with-status` | include a STATUS column (clean/dirty/unpushed; forks git status + rev-list per row) |
| `--with-size` | include a SIZE column (on-disk bytes; runs du per row concurrently) |
| `--sort` | id \| mtime (HEAD commit ts) \| visited (last_visited_at) |
| `--repo` | only the worktrees of the repo at this path (default: every registered repo) |

### `treeman worktree show`

show details, recent events, and hook runs for a worktree (defaults to the worktree containing the current directory)

Usage: `treeman worktree show [worktree]`

The worktree is named as in [Naming a worktree](#naming-a-worktree).

| Flag | Usage |
|---|---|
| `--events` | number of recent events to show |
| `--hooks` | number of recent hook runs to show |
| `--no-pager` | disable the pager even when stdout is a TTY |
| `--json` |  |

### `treeman worktree logs`

tail events scoped to a worktree (shorthand for `logs tail --worktree`)

Usage: `treeman worktree logs [worktree]`

The worktree is named as in [Naming a worktree](#naming-a-worktree).

| Flag | Usage |
|---|---|
| `-n` | max events to return |
| `-f`, `--follow` | stream new events as they arrive |
| `-A`, `--all` | show events from every worktree (defeats the cwd auto-filter) |
| `-l`, `--level` | filter by level (debug\|info\|warn\|error); repeatable |
| `-t`, `--event-type` | filter by exact event_type; repeatable |
| `-p`, `--phase` | filter by phase (precreate\|postcreate\|...); repeatable |
| `--since` | only events newer than this (e.g. 10m, 2h, 2026-05-21T00:00) |
| `--json` | emit one JSON object per line instead of the formatted columns |
| `--payload` | substring match against payload_json |
| `--hooks` | show recent hook_runs rows instead of events |
| `--no-pager` | disable the pager even when stdout is a TTY |

### `treeman worktree wait`

block until the daemon's finalize for a worktree completes

Usage: `treeman worktree wait [worktree]`

The worktree is named as in [Naming a worktree](#naming-a-worktree).

```
Returns when the worktree's newest finalize ends. The finalize that
follows a plain create leaves the worktree dormant (no setup hooks, no
databases), so the wait ends there. To block until its databases exist,
run `treeman worktree create <branch> --setup --foreground` or
`treeman worktree finalize <worktree> --foreground` instead.
```

| Flag | Usage |
|---|---|
| `--timeout` | give up after this duration |
| `-q`, `--quiet` | suppress progress output (still exits non-zero on failure) |

### `treeman worktree finalize`

set a worktree up now: setup hooks + prepare, also for a dormant one (default via daemon; --local runs inline)

Usage: `treeman worktree finalize [worktree]`

The worktree is named as in [Naming a worktree](#naming-a-worktree).

| Flag | Usage |
|---|---|
| `--local` | run setup + prepare in this process instead of dispatching to the daemon |
| `-f`, `--wait`, `--foreground` | stream the daemon's live progress and block until done, exiting non-zero on failure (default: dispatch and return) |

### `treeman worktree back`

print main repo path (with --remove, drop current worktree if clean)

| Flag | Usage |
|---|---|
| `--remove` | delete current worktree if clean, fully pushed and not in use by another process |
| `--force` | with --remove: pass --force to delete |

### `treeman worktree prev`

print previously-visited worktree (registry-tracked; cross-shell)

### `treeman worktree go`

resolve/create/checkout a worktree by name or branch (use as cd "$(treeman worktree go …)")

Usage: `treeman worktree go <name-or-branch>`

```
The navigation primitive: pure path resolution by default, --create to
spawn the worktree, --checkout for full branch routing (the `git switch` policy,
which may check out in the main repo). To always land in a worktree, use
`worktree switch`.
```

| Flag | Usage |
|---|---|
| `--create` | create the worktree if nothing matches |
| `--checkout` | git checkout the branch (auto-routes main vs new worktree) instead of pure path resolution |
| `--from` | base branch (with --create/--checkout) |
| `--no-fetch` | skip the pre-checkout `git fetch origin <base>` |
| `-f`, `--wait`, `--foreground` | stream the daemon's live progress and block until done, exiting non-zero on failure (default: dispatch and return) |

### `treeman worktree switch`

switch to or create a branch's worktree — never checks out in the main repo (prints dest path for cd)

Usage: `treeman worktree switch [branch]`

| Flag | Usage |
|---|---|
| `--from` | base branch when creating |
| `--no-fetch` | skip the pre-checkout fetch |
| `--wait`, `--foreground` | stream the daemon's live progress and block until done, exiting non-zero on failure (default: dispatch and return) |

### `treeman worktree prune`

prune worktrees whose directory is gone (git worktree prune + registry reconcile)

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

| Flag | Usage |
|---|---|
| `--repo` | only the worktrees of the repo at this path (default: every registered repo) |
| `--merged` | delete worktrees whose branch is merged into the default branch (or =<ref>) |
| `--stale` | duration without activity after which caches are reclaimed (e.g. 30d; '' disables) |
| `--dry-run` | print the plan + reclaimable bytes; change nothing |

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

| Flag | Usage |
|---|---|
| `--from` | base branch when creating |
| `--no-fetch` | skip the pre-checkout fetch |
| `--wait`, `--foreground` | stream the daemon's live progress and block until done, exiting non-zero on failure (default: dispatch and return) |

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

| Flag | Usage |
|---|---|
| `--json` |  |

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
  json    the raw aggregated shape (counts + per-repo worktrees)
  <name>  a custom single-line {key} format from status.formats

Icons, labels, separators, the hover header/row templates, and custom
formats are all configured under the global config's status: block.
```

| Flag | Usage |
|---|---|
| `-f`, `--format` | table \| icon \| hover \| waybar \| json \| <name from status.formats> (default: table on a TTY, else icon) |
| `--repo` | only the worktrees of the repo at this path (default: every registered repo) |
| `--watch` | re-render in place on an interval until Ctrl-C (terminal formats only; see --watch-interval) |
| `--watch-interval` | refresh interval for --watch (e.g. 2s, 500ms) |

### `treeman main`

manage main-worktree enrollment (per-branch DBs at repo root)

### `treeman main enable`

opt the repo root into the watcher lifecycle

### `treeman main disable`

remove the repo root from the watcher lifecycle

| Flag | Usage |
|---|---|
| `--purge` | after disabling, drop every per-branch DB the main_<branch> slug owns (current branch + every local branch). Engine resources only — the worktrees row stays soft-deleted for resurrection. |

### `treeman main status`

show main-worktree enrollment state

| Flag | Usage |
|---|---|
| `--json` |  |

### `treeman branches`

list local + remote-only branches with worktree occupancy

| Flag | Usage |
|---|---|
| `--json` |  |
| `--local-only` | only branches with a local ref |
| `--remote-only` | only branches that exist on origin but not locally |
| `--available` | only branches not currently occupying a live worktree |

### `treeman prepare`

ensure → dump → migrate → snapshot → replicate

Usage: `treeman prepare [worktree]`

The worktree is named as in [Naming a worktree](#naming-a-worktree).

| Flag | Usage |
|---|---|
| `--json` |  |
| `--no-daemon` | run synchronously in this process without connecting to or starting a daemon (for CI) |
| `--dry-run` | render the per-database pipeline plan (source dbs, dumps, migrate/seed commands, fanout) without executing anything |
| `--fresh` | restore every templated database and its test clones from the cached template even when they are already at the current fingerprint (discards state left by earlier test runs) |
| `-f`, `--wait`, `--foreground` | stream the daemon's live progress and block until done, exiting non-zero on failure (default: dispatch and return) |

### `treeman db`

per-worktree database operations

### `treeman db reset`

re-sync branch_scoped databases from the live base branch (defaults to the cwd's worktree)

Usage: `treeman db reset [worktree]`

The worktree is named as in [Naming a worktree](#naming-a-worktree).

| Flag | Usage |
|---|---|
| `--engine` | restrict the reset to one engine family (mysql, postgres, mongodb, redis, elasticsearch; aliases like mariadb/postgresql/valkey/dragonfly accepted) |
| `--json` |  |
| `--dry-run` | list the branch_scoped namespaces that would be dropped + re-seeded; change nothing, connect nowhere |
| `-f`, `--wait`, `--foreground` | stream the daemon's live progress and block until done, exiting non-zero on failure (default: dispatch and return) |

### `treeman db save`

capture branch_scoped databases into the current branch's durable copies without switching (defaults to the cwd's worktree)

Usage: `treeman db save [worktree]`

The worktree is named as in [Naming a worktree](#naming-a-worktree).

| Flag | Usage |
|---|---|
| `--engine` | restrict the save to one engine family (mysql, postgres, mongodb, redis, elasticsearch; aliases like mariadb/postgresql/valkey/dragonfly accepted) |
| `--json` |  |
| `-f`, `--wait`, `--foreground` | stream the daemon's live progress and block until done, exiting non-zero on failure (default: dispatch and return) |

### `treeman db status`

show branch_scoped state: active namespace, current branch, and resumable branches (defaults to the cwd's worktree)

Usage: `treeman db status [worktree]`

The worktree is named as in [Naming a worktree](#naming-a-worktree).

| Flag | Usage |
|---|---|
| `--json` |  |

### `treeman sync`

fetch + advance worktrees to upstream (manual override of auto-fetch)

Usage: `treeman sync [path]`

| Flag | Usage |
|---|---|
| `--all` | sync every registered repo |
| `--json` | emit one JSON object per repo |
| `--status` | print sync status only; do not fetch |

### `treeman hook`

run a hook phase

### `treeman hook run`

run a hook phase in a worktree using its repo's config

Usage: `treeman hook run <create-before-engines|create-after-engines|delete-before-engines|delete-after-engines|checkout|reset-after-engines> [worktree]`

The worktree is named as in [Naming a worktree](#naming-a-worktree).

| Flag | Usage |
|---|---|
| `--json` |  |
| `-f`, `--wait`, `--foreground` | stream the daemon's live progress and block until done, exiting non-zero on failure (default: dispatch and return) |

### `treeman logs`

query the SQLite event log

### `treeman logs tail`

print recent events, optionally streaming new ones with --follow

```
Examples:
  treeman logs tail
  treeman logs tail --follow
  treeman logs tail --worktree PROJ-1234 --level warn --level error
  treeman logs tail --since 5m --json | jq .
  treeman logs tail --event-type worktree:create:end --event-type worktree:create:start

When stdout is a terminal and --follow / --json are not used,
output is paged through $PAGER (default: less -FRX). Set
TREEMAN_NO_PAGER=1 to disable.
```

| Flag | Usage |
|---|---|
| `-n` | max events to return |
| `-f`, `--follow` | stream new events as they arrive |
| `-A`, `--all` | show events from every worktree (defeats the cwd auto-filter) |
| `-l`, `--level` | filter by level (debug\|info\|warn\|error); repeatable |
| `-t`, `--event-type` | filter by exact event_type; repeatable |
| `-p`, `--phase` | filter by phase (precreate\|postcreate\|...); repeatable |
| `--since` | only events newer than this (e.g. 10m, 2h, 2026-05-21T00:00) |
| `--json` | emit one JSON object per line instead of the formatted columns |
| `--payload` | substring match against payload_json |
| `-w`, `--worktree` | only the events of this worktree (named as a [worktree] argument is) |
| `--no-pager` | disable the pager even when stdout is a TTY |

### `treeman logs grep`

search events whose message (or --payload) matches a pattern

Usage: `treeman logs grep <pattern>`

```
Examples:
  treeman logs grep "snapshot cache"
  treeman logs grep "^prepare" --regex
  treeman logs grep checksum --search-payload --level info
```

| Flag | Usage |
|---|---|
| `-n` | max events to return |
| `-f`, `--follow` | stream new events as they arrive |
| `-A`, `--all` | show events from every worktree (defeats the cwd auto-filter) |
| `-l`, `--level` | filter by level (debug\|info\|warn\|error); repeatable |
| `-t`, `--event-type` | filter by exact event_type; repeatable |
| `-p`, `--phase` | filter by phase (precreate\|postcreate\|...); repeatable |
| `--since` | only events newer than this (e.g. 10m, 2h, 2026-05-21T00:00) |
| `--json` | emit one JSON object per line instead of the formatted columns |
| `--payload` | substring match against payload_json |
| `-w`, `--worktree` | only the events of this worktree (named as a [worktree] argument is) |
| `-e`, `--regex` | treat the pattern as a Go regexp instead of a substring |
| `--search-payload` | search the payload_json column instead of the message |
| `--no-pager` | disable the pager even when stdout is a TTY |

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

| Flag | Usage |
|---|---|
| `-n` | max rows |
| `-A`, `--all` | show hook runs from every worktree (skips cwd auto-resolve) |
| `--show` | render captured stdout+stderr for the given hook_run id |
| `--view` | with --show: interactive scroll/search viewer (/ jump, n/N repeat, q quit) instead of a verbatim dump |
| `--json` |  |
| `--no-pager` | disable the pager even when stdout is a TTY |

### `treeman logs purge`

delete event-log rows by filter (at least one filter required)

```
At least one filter must be supplied so an unfiltered call can
never wipe the whole table.

  treeman logs purge --older-than 30d
  treeman logs purge --worktree PROJ-1234
  treeman logs purge --level debug --older-than 7d
```

| Flag | Usage |
|---|---|
| `--repo` | only the events of the repo at this path (default: every registered repo) |
| `-w`, `--worktree` | only the events of this worktree (named as a [worktree] argument is) |
| `--older-than` | duration (24h, 7d) or RFC3339 cutoff |
| `-l`, `--level` |  |
| `-t`, `--event-type` |  |
| `--json` |  |

### `treeman config`

config helpers

### `treeman config validate`

validate the config loads without error

| Flag | Usage |
|---|---|
| `--json` |  |

### `treeman config show`

dump the resolved config

| Flag | Usage |
|---|---|
| `--resolved` |  |
| `--no-pager` | disable the pager even when stdout is a TTY |
| `--json` |  |

### `treeman config set`

patch a single field of .treeman.yaml by dotted path (preserves comments + key order)

Usage: `treeman config set <path> <value>`

```
<value> is parsed as JSON when possible (so 30, true, "x", ["a","b"] all
work) and falls back to a literal string otherwise.

Examples:
  treeman config set databases[0].engine mariadb
  treeman config set worktrees.links '["./.env", "./.envrc"]'
  treeman config set --global snapshots.gc_interval_minutes 30
```

| Flag | Usage |
|---|---|
| `--json` |  |
| `--global` | edit the user-global ~/.config/treeman/config.yaml instead of .treeman.yaml |

### `treeman config unset`

remove a key or sequence element from the config by dotted path (comments preserved, prior content lands in history)

Usage: `treeman config unset <path>`

```
Examples:
  treeman config unset worktrees.links
  treeman config unset patches[0]
  treeman config unset --global daemon.log_level
```

| Flag | Usage |
|---|---|
| `--json` |  |
| `--global` | edit the user-global ~/.config/treeman/config.yaml instead of .treeman.yaml |

### `treeman config history`

list stored .treeman.yaml generations for this repo

| Flag | Usage |
|---|---|
| `--json` |  |
| `--global` | list generations of the user-global config instead of .treeman.yaml |

### `treeman config restore`

write a stored generation back to .treeman.yaml

Usage: `treeman config restore <generation>`

| Flag | Usage |
|---|---|
| `--json` |  |
| `--global` | restore a generation of the user-global config instead of .treeman.yaml |

### `treeman schema`

JSON schema helpers

### `treeman schema dump`

| Flag | Usage |
|---|---|
| `--out` |  |
| `--scope` | full (default, every key) \| global (~/.config/treeman/config.yaml keys) \| repo (.treeman.yaml keys) |

### `treeman schema install`

| Flag | Usage |
|---|---|
| `--global` | write to the user-global path instead of <repo>/schemas/ |
| `--url` | skip the file write; point the modeline at the upstream URL |

### `treeman daemon`

daemon lifecycle

### `treeman daemon start`

start treemand in the background (no-op when already running)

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

| Flag | Usage |
|---|---|
| `--json` |  |
| `--fail-if-down` | exit 3 when the daemon is unreachable (or speaks the wrong protocol) instead of 0 |

### `treeman daemon state`

live runtime snapshot — watchers, in-flight finalizes/teardowns, auto-fetch backoffs (CLI twin of the MCP daemon_state tool)

| Flag | Usage |
|---|---|
| `--json` |  |

### `treeman daemon install`

install + enable the treemand auto-start unit (systemd user service on Linux, launchd on macOS)

### `treeman daemon uninstall`

remove the treemand auto-start unit

### `treeman frameworks`

framework detection

### `treeman frameworks detect`

| Flag | Usage |
|---|---|
| `--json` |  |

### `treeman slug`

print the slug treeman derives for a worktree

Usage: `treeman slug [path]`

| Flag | Usage |
|---|---|
| `--json` |  |

### `treeman init`

| Flag | Usage |
|---|---|
| `--force` |  |
| `--json` |  |
| `--global` | scaffold the user-global ~/.config/treeman/config.yaml (machine-wide defaults) instead of a per-repo .treeman.yaml |
| `--engine` | comma-separated engines to activate in databases: (e.g. mysql,postgres,redis) — emits minimal blocks when detection found no framework |
| `--interactive` | pick engines from a terminal picker instead of --engine (needs a terminal) |

### `treeman doctor`

health-check the local treeman setup

| Flag | Usage |
|---|---|
| `--json` | emit one JSON line per check |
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

| Flag | Usage |
|---|---|
| `--json` |  |

### `treeman registry repair`

reconcile the SQLite registry with `git worktree list` (register drift / mark missing)

| Flag | Usage |
|---|---|
| `--json` |  |

### `treeman registry remove`

drop a repo from the SQLite registry (stops watchers, removes tracking rows; leaves external state alone)

```
Refuses by default when any worktree row under the repo is still
active (deleted_at IS NULL) — that almost always means running
services, on-disk checkouts, or per-worktree databases. Pass --force
to remove anyway; this only deletes registry rows and never destroys
external resources.

Examples:
  treeman registry remove --repo /abs/path
  treeman registry remove --repo /abs/path --force
  treeman registry remove --repo /abs/path --yes
```

| Flag | Usage |
|---|---|
| `-f`, `--force` | remove even when active worktrees exist |
| `--json` |  |

### `treeman snapshots`

snapshot cache visibility + purge

### `treeman snapshots list`

list cached snapshots (template DBs) for this repo

| Flag | Usage |
|---|---|
| `--json` |  |

### `treeman snapshots prune`

delete snapshot rows whose engine-side template no longer exists (orphans); live templates untouched

| Flag | Usage |
|---|---|
| `--json` |  |
| `-f`, `--wait`, `--foreground` | stream the daemon's live progress and block until done, exiting non-zero on failure (default: dispatch and return) |

### `treeman snapshots purge`

drop every cached snapshot for this repo and force the next prepare to rebuild

| Flag | Usage |
|---|---|
| `--json` |  |
| `-f`, `--wait`, `--foreground` | stream the daemon's live progress and block until done, exiting non-zero on failure (default: dispatch and return) |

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

Scripts can rely on the following process exit codes:

| Code | Meaning |
|---|---|
| 0 | Command succeeded — including informational results like `daemon status` reporting the daemon down (a status, not a failure) |
| 1 | Command failed: unreachable engine, denied confirmation, a worktree name that matches several worktrees, any hard error |
| 2 | Usage: an unknown flag (a removed spelling such as `--repo` names its replacement), an extra argument, or a picker or confirmation was needed without a terminal. Pickers name the argument to pass instead; confirmations name `--yes` and what needed confirming. Commands that are interactive by nature (`tui`, `git add`, `git log`, `git fixup`, `git discard`, `git branch-delete`) say they need a terminal |
| 3 | Daemon unavailable — only from `treeman daemon status --fail-if-down` (or `--json` with the flag): a CI gate signal distinct from 1, so "daemon down" never reads as "command broken" |
| 4 | Not found: a `[worktree]` (or `-w`) that matches no registered worktree; the message lists up to five close names |

`--json` output shape is part of the same contract: a failing command's
JSON (when any) lands on stdout, human diagnostics on stderr. `daemon
status --json` always emits a JSON object with a `status` field of
`running`, `not-running`, or `protocol-mismatch`.

