# JSON output reference

Auto-generated from the `pkg/cli_out` types the commands declare.
Run `just sync-docs` after changing a result to refresh. The
conventions are in [the output contract](cli.md#output-contract).

## Commands

### treeman go

[Destination](#destination).

### treeman worktree create

[Worktree](#worktree).

### treeman worktree delete

[Deletion](#deletion).

With `--dry-run`: array of [StorePlan](#storeplan).

### treeman worktree list

Array of [Worktree](#worktree).

### treeman worktree show

[Worktree](#worktree).

### treeman worktree get

Array of [WorktreeField](#worktreefield).

### treeman worktree env

Object of string.

### treeman worktree wait

[Worktree](#worktree).

### treeman worktree setup

[Worktree](#worktree).

### treeman worktree sync

[Sync](#sync).

With `--status`: array of [SyncRepo](#syncrepo).

### treeman worktree gc

[Reclaim](#reclaim).

### treeman worktree branches

Array of [Branch](#branch).

### treeman service ls

Array of [ServiceStatus](#servicestatus).

### treeman service up

Array of [ServiceStatus](#servicestatus).

### treeman service down

Array of [ServiceStatus](#servicestatus).

### treeman service restart

Array of [ServiceStatus](#servicestatus).

### treeman service open

[ServiceURL](#serviceurl).

### treeman hook run

[HookTriggerRun](#hooktriggerrun).

### treeman db prepare

[Preparation](#preparation).

With `--dry-run`: [PreparePlan](#prepareplan).

### treeman db reset

[Preparation](#preparation).

With `--dry-run`: [StorePlan](#storeplan).

### treeman db save

[BranchSaves](#branchsaves).

### treeman db status

Array of [StoreStatus](#storestatus).

### treeman snapshots list

[Snapshots](#snapshots).

### treeman snapshots prune

[SnapshotsPrune](#snapshotsprune).

### treeman snapshots purge

[SnapshotsPurge](#snapshotspurge).

### treeman logs

Array of [Event](#event).

With `--follow`: JSON Lines, one [Event](#event) per line.

### treeman logs tail

Array of [Event](#event).

With `--follow`: JSON Lines, one [Event](#event) per line.

### treeman logs grep

Array of [Event](#event).

### treeman logs hooks

Array of [HookRun](#hookrun).

With `--show`: array of [HookLogChunk](#hooklogchunk).

### treeman logs purge

[LogsPurge](#logspurge).

### treeman status

[Status](#status).

### treeman doctor

[Doctor](#doctor).

### treeman init

[Scaffold](#scaffold).

### treeman config show

[ConfigDocument](#configdocument).

### treeman config validate

[ConfigValidation](#configvalidation).

### treeman config set

[ConfigChange](#configchange).

### treeman config unset

[ConfigChange](#configchange).

### treeman config history

[ConfigHistory](#confighistory).

### treeman config restore

[ConfigRestore](#configrestore).

### treeman config schema

Object of any JSON value.

With `--install`: [SchemaInstall](#schemainstall).

### treeman config migrate

[ConfigMigration](#configmigration).

### treeman daemon start

[DaemonStatus](#daemonstatus).

### treeman daemon status

[DaemonStatus](#daemonstatus).

With `--verbose`: [DaemonState](#daemonstate).

### treeman registry list

Array of [Repo](#repo).

### treeman registry repair

[RegistryRepair](#registryrepair).

### treeman registry remove

[RegistryRemoval](#registryremoval).

### treeman registry register

[Worktree](#worktree).

### treeman registry unregister

[Unregistration](#unregistration).

### treeman main enable

[MainWorktree](#mainworktree).

### treeman main disable

[MainWorktree](#mainworktree).

### treeman notify test

[Notification](#notification).

## Errors

With `--json` a failed command writes one [Error](#error) line to stderr.

## Types

A field marked *or null* is `null` when the value is absent. `time` is an
RFC 3339 string in UTC with millisecond precision.

### Branch

| Field | Type | Meaning |
|---|---|---|
| `branch` | string | branch name |
| `local` | boolean | whether a local ref exists |
| `remote` | boolean | whether origin has it |
| `worktree` | string *or null* | path of the live worktree it is checked out in |

### BranchSave

| Field | Type | Meaning |
|---|---|---|
| `store` | string | id of the store in the config |
| `engine` | string | engine of the store |
| `active` | string | active namespace that was captured |
| `branch` | string *or null* | branch whose durable copy was refreshed |
| `durable` | string *or null* | durable copy written |
| `skipped` | string *or null* | why nothing was captured |

### BranchSaves

| Field | Type | Meaning |
|---|---|---|
| `saved` | array of [BranchSave](#branchsave) | one entry per store with per: branch |

### ConfigChange

| Field | Type | Meaning |
|---|---|---|
| `file` | string | config file written |
| `scope` | string | repo or global |
| `key` | string | dotted path that changed |
| `previous` | any JSON value | value before; null for a new key |
| `value` | any JSON value | value after; null when unset |

### ConfigDocument

| Field | Type | Meaning |
|---|---|---|
| `repo` | string | path of the repo |
| `config` | any JSON value | merged config, shaped as schemas/treeman.schema.json |
| `resolved` | array of [ResolvedConnection](#resolvedconnection) | connection each engine resolves to; null without --resolved |

### ConfigGeneration

| Field | Type | Meaning |
|---|---|---|
| `generation` | integer | id to pass to config restore |
| `created_at` | time | when it was replaced |
| `bytes` | integer | size of the stored content |

### ConfigHistory

| Field | Type | Meaning |
|---|---|---|
| `file` | string | config file the generations belong to |
| `scope` | string | repo or global |
| `generations` | array of [ConfigGeneration](#configgeneration) | stored generations, newest first |

### ConfigMigrateFile

| Field | Type | Meaning |
|---|---|---|
| `file` | string | config file path |
| `changed` | boolean | whether the file would change or did change |
| `diff` | string | unified diff from the old to the new content; empty when unchanged |
| `warnings` | array of string | conversion warnings to review by hand |

### ConfigMigration

| Field | Type | Meaning |
|---|---|---|
| `files` | array of [ConfigMigrateFile](#configmigratefile) | one entry per config file considered |
| `changed` | boolean | whether any file would change or did change |
| `written` | boolean | whether --write replaced any file |

### ConfigRestore

| Field | Type | Meaning |
|---|---|---|
| `file` | string | config file written |
| `scope` | string | repo or global |
| `generation` | integer | generation that was restored |
| `bytes` | integer | size written |

### ConfigValidation

| Field | Type | Meaning |
|---|---|---|
| `repo` | string | path of the repo |
| `stores` | integer | stores configured |

### DaemonState

| Field | Type | Meaning |
|---|---|---|
| `watchers` | array of [RepoWatcher](#repowatcher) | one entry per watched repo |
| `worktree_watchers` | array of string | worktrees with a file watcher |
| `lifecycle_watchers` | array of string | repos with a lifecycle watcher |
| `in_flight_finalizes` | array of [InFlightSetup](#inflightsetup) | setups running now |
| `in_flight_teardowns` | array of string | worktrees being torn down now |
| `sync_backoffs` | array of [SyncBackoff](#syncbackoff) | repos whose auto-fetch is backing off |
| `sync_last_skips` | object of string | why each repo's last auto-fetch was skipped |
| `services` | object of integer | running services per worktree path |

### DaemonStatus

| Field | Type | Meaning |
|---|---|---|
| `status` | string | running, not-running or protocol-mismatch |
| `version` | string *or null* | treemand version; null unless running |
| `pid` | integer *or null* | treemand process id; null unless running |
| `watchers` | integer *or null* | number of repo watchers; null unless running |
| `error` | string *or null* | why the daemon could not be queried |

### Deletion

| Field | Type | Meaning |
|---|---|---|
| `deleted` | array of string | paths whose teardown ran or was queued on the daemon |
| `skipped` | array of [SkippedTarget](#skippedtarget) | targets left in place, with why |

### Destination

| Field | Type | Meaning |
|---|---|---|
| `path` | string | directory to cd into |

### Doctor

| Field | Type | Meaning |
|---|---|---|
| `checks` | array of [DoctorCheck](#doctorcheck) | every probe and its outcome |
| `framework` | [Frameworks](#frameworks) *or null* | detected migration and test frameworks; null outside a repo or when the config does not load |
| `slug` | [Slug](#slug) *or null* | slug of the current worktree |

### DoctorCheck

| Field | Type | Meaning |
|---|---|---|
| `name` | string | what was checked |
| `status` | string | ok, warn, fail or skip |
| `detail` | string | what was found |
| `hint` | string *or null* | how to fix it |

### Error

| Field | Type | Meaning |
|---|---|---|
| `error` | [ErrorBody](#errorbody) |  |

### ErrorBody

| Field | Type | Meaning |
|---|---|---|
| `code` | string | stable class of the failure, one of the error codes |
| `message` | string | what failed, for a person |

### Event

| Field | Type | Meaning |
|---|---|---|
| `id` | integer | event id, increasing |
| `at` | time | when the event was written |
| `level` | string | debug, info, warn or error |
| `event_type` | string | what happened, e.g. worktree:create:end |
| `phase` | string *or null* | pipeline phase the event belongs to |
| `message` | string *or null* | human summary |
| `payload` | any JSON value | structured facts of the event, as written |
| `duration_ms` | integer *or null* | how long the step took |
| `repo_id` | integer *or null* | registry id of the repo |
| `worktree_id` | integer *or null* | registry id of the worktree |
| `worktree_slug` | string *or null* | slug of the worktree |
| `worktree_branch` | string *or null* | branch of the worktree |
| `worktree_path` | string *or null* | path of the worktree |

### Frameworks

| Field | Type | Meaning |
|---|---|---|
| `repo` | string | path of the repo |
| `migration` | array of [MigrationFramework](#migrationframework) | detected migration frameworks |
| `test` | array of [TestFramework](#testframework) | detected test frameworks |
| `auto_clone_target` | integer | test clones built per store by default |

### HookGroup

| Field | Type | Meaning |
|---|---|---|
| `command` | string | rendered shell command |
| `exit_code` | integer | exit status |
| `cancelled` | boolean | whether the group was cancelled |
| `stdout_tail` | string *or null* | last lines of stdout |
| `stderr_tail` | string *or null* | last lines of stderr |

### HookLogChunk

| Field | Type | Meaning |
|---|---|---|
| `id` | integer | chunk id, in output order |
| `hook_run_id` | integer | hook run the chunk belongs to |
| `at` | time | when the chunk was captured |
| `stream` | string | stdout, stderr or merged |
| `body` | string | captured bytes, verbatim |

### HookRun

| Field | Type | Meaning |
|---|---|---|
| `id` | integer | hook run id; logs hooks --show <id> prints its output |
| `worktree_id` | integer | registry id of the worktree |
| `worktree_slug` | string *or null* | slug of the worktree |
| `phase` | string | hook trigger that ran |
| `group` | integer | index of the action group within the trigger |
| `command` | string *or null* | rendered shell command |
| `started_at` | time | when the run started |
| `finished_at` | time *or null* | when the run ended; null while running |
| `duration_ms` | integer *or null* | how long the run took; null while running |
| `exit_code` | integer *or null* | exit status; null while running |
| `stdout_tail` | string *or null* | last lines of stdout |
| `stderr_tail` | string *or null* | last lines of stderr |

### HookTriggerRun

| Field | Type | Meaning |
|---|---|---|
| `phase` | string | hook trigger that ran |
| `groups` | array of [HookGroup](#hookgroup) | one entry per action group |

### InFlightSetup

| Field | Type | Meaning |
|---|---|---|
| `worktree` | string | path of the worktree |
| `started_at` | time *or null* | when the setup started |

### LogsPurge

| Field | Type | Meaning |
|---|---|---|
| `rows_removed` | integer | event rows deleted |

### MainWorktree

| Field | Type | Meaning |
|---|---|---|
| `repo` | string | path of the repo |
| `enabled` | boolean | main_worktree.enabled in the config |
| `current_branch` | string *or null* | branch checked out at the repo root |
| `worktree_id` | integer *or null* | registry id of the enrolled main row |
| `slug` | string *or null* | slug of the enrolled main row |
| `branch` | string *or null* | branch the enrolled main row was set up for |

### MigrationFramework

| Field | Type | Meaning |
|---|---|---|
| `name` | string | framework name |
| `on_modify` | string | what a changed migration triggers |
| `migration_dirs` | array of string | directories its migrations live in |
| `migrate` | string | command that migrates |

### MysqlTemplate

| Field | Type | Meaning |
|---|---|---|
| `fingerprint` | string | inputs fingerprint it was built at |
| `created_at` | time *or null* | when it was built |
| `last_used_at` | time *or null* | when a worktree was last restored from it |
| `bytes` | integer | size on disk |

### Notification

| Field | Type | Meaning |
|---|---|---|
| `backend` | string | backend the notification went through |

### PlannedStore

| Field | Type | Meaning |
|---|---|---|
| `store` | string | id of the store in the config |
| `engine` | string | engine of the store |
| `kind` | string | template, branch_scoped or prefix |
| `names` | array of string | database names or key prefixes, test clones included |

### Preparation

| Field | Type | Meaning |
|---|---|---|
| `outcomes` | array of [PrepareOutcome](#prepareoutcome) | one entry per store |
| `set_up` | boolean | the worktree was dormant, so its full setup ran instead and outcomes is empty |

### PrepareOutcome

| Field | Type | Meaning |
|---|---|---|
| `engine` | string | engine of the store |
| `source_db` | string | database the worktree's copy is built from |
| `template` | string *or null* | cached template the copy was cloned from |
| `fingerprint` | string *or null* | inputs fingerprint the template was built at |
| `cache_hit` | boolean | whether the template came from the cache instead of a cold build |
| `incremental_base` | string *or null* | fingerprint of the ancestor template an incremental build started from |
| `clones` | array of string | test clones built from the template |
| `decision` | string *or null* | how a store with per: branch was filled, e.g. swap:resume |
| `skipped` | string *or null* | why the store was skipped; null when it was prepared |
| `private_template` | string *or null* | template datadir the store's private server boots from; nothing was built on the shared server |

### PreparePlan

| Field | Type | Meaning |
|---|---|---|
| `worktree` | string | path of the worktree |
| `repo` | string | path of the repo |
| `slug` | string | slug the store names derive from |
| `stores` | array of any JSON value | per-store plan: name, dumps, migrate and seed commands, test clones and fingerprint inputs, as the MCP prepare_dry_run tool returns it |

### Reclaim

| Field | Type | Meaning |
|---|---|---|
| `dry_run` | boolean | whether nothing was touched |
| `candidates` | array of [ReclaimedSpace](#reclaimedspace) | worktrees reclaimed (or, in a dry run, that would be) |
| `skipped` | integer | worktrees considered and left alone |
| `bytes` | integer | total bytes reclaimed (or reclaimable) |

### ReclaimedSpace

| Field | Type | Meaning |
|---|---|---|
| `action` | string | delete (full teardown) or caches (regenerable directories only) |
| `path` | string | path of the worktree |
| `branch` | string *or null* | branch of the worktree |
| `reason` | string | why it was selected |
| `bytes` | integer | bytes reclaimed (or reclaimable) |
| `last_active_at` | time *or null* | newest recorded activity |

### RegistryRemoval

| Field | Type | Meaning |
|---|---|---|
| `repo` | string | path of the repo removed from the registry |

### RegistryRepair

| Field | Type | Meaning |
|---|---|---|
| `registered` | array of string | git worktrees that were registered |
| `unregistered` | array of string | registrations whose worktree is gone |
| `moved` | array of [WorktreeMove](#worktreemove) | registrations moved with their worktree |
| `errors` | array of string | what could not be reconciled |

### Repo

| Field | Type | Meaning |
|---|---|---|
| `id` | integer | registry id |
| `name` | string | repo directory name |
| `path` | string | path of the main checkout |
| `worktrees` | integer | active worktrees |
| `main_enrolled` | boolean | whether the main checkout runs the worktree lifecycle |
| `snapshots` | integer | cached templates |
| `registered_at` | time *or null* | when treeman first touched the repo |
| `last_event_at` | time *or null* | newest event of the repo |

### RepoWatcher

| Field | Type | Meaning |
|---|---|---|
| `repo` | string | path of the repo |
| `worktrees` | integer | worktrees watched |

### ResolvedConnection

| Field | Type | Meaning |
|---|---|---|
| `engine` | string | engine family |
| `source` | string *or null* | where it came from: yaml, env:<VAR>, file:<path> or default; null when the engine resolves to none |
| `connection` | any JSON value | the connection block, shaped as connections.<engine> in the config |

### Scaffold

| Field | Type | Meaning |
|---|---|---|
| `path` | string | config file written |
| `scope` | string | repo or global |
| `created` | boolean | whether the file is new rather than overwritten |
| `bytes` | integer | size written |
| `detected` | array of string | migration frameworks the scaffold was tailored to |
| `engines` | array of string | engines activated with --engine or the picker |
| `schema` | string *or null* | schema installed next to a global config |

### SchemaInstall

| Field | Type | Meaning |
|---|---|---|
| `schema` | string | path or URL of the installed schema |
| `modeline_file` | string *or null* | config file whose schema modeline was updated; null when it already pointed there |

### ServiceStatus

| Field | Type | Meaning |
|---|---|---|
| `worktree` | string | path of the worktree |
| `slug` | string | slug of the worktree |
| `name` | string | service id from the config |
| `state` | string | stopped, starting, running, stopping, blocked or failed |
| `port` | integer *or null* | public port the daemon listens on; null when the service has no port |
| `internal_port` | integer *or null* | loopback port the process listens on; null when not running |
| `pid` | integer *or null* | process group id of the service; null when stopped |
| `conns` | integer | open connections relayed to the service |
| `started_at` | time *or null* | when the current process started; null when stopped |
| `idle_at` | time *or null* | when the service will stop for idleness; null when not counting down |
| `with` | string *or null* | service this one runs alongside; null when independent |
| `error` | string *or null* | why the service is blocked or failed; null when none |
| `log_path` | string *or null* | path of the service log file; null when unset |

### ServiceURL

| Field | Type | Meaning |
|---|---|---|
| `worktree` | string | path of the worktree |
| `service` | string | service id from the config |
| `url` | string | URL of the service's public port |

### SkippedTarget

| Field | Type | Meaning |
|---|---|---|
| `worktree` | string | path of the worktree |
| `reason` | string | why it was left in place |

### Slug

| Field | Type | Meaning |
|---|---|---|
| `slug` | string | slug of the path |
| `path` | string | path the slug was derived for |
| `branch` | string *or null* | branch checked out there |
| `redis_queue_index` | integer | redis database index of the queue connection |
| `redis_cache_index` | integer | redis database index of the cache connection |

### Snapshot

| Field | Type | Meaning |
|---|---|---|
| `engine` | string | engine of the template |
| `template` | string | template database |
| `source_db` | string | database it is a template of |
| `fingerprint` | string | inputs fingerprint it was built at |
| `connection` | string *or null* | named connection of the server it lives on |
| `spares` | integer *or null* | pre-warmed spare copies; null when the engine could not be asked |

### Snapshots

| Field | Type | Meaning |
|---|---|---|
| `repo` | string | path of the repo |
| `snapshots` | array of [Snapshot](#snapshot) | cached templates |
| `mysql_templates` | array of [MysqlTemplate](#mysqltemplate) | cached MySQL template datadirs |

### SnapshotsPrune

| Field | Type | Meaning |
|---|---|---|
| `repo` | string | path of the repo |
| `pruned` | array of string | orphaned snapshot rows removed |
| `errors` | array of string | rows that could not be checked |

### SnapshotsPurge

| Field | Type | Meaning |
|---|---|---|
| `repo` | string | path of the repo |
| `dropped` | integer | templates dropped |
| `errors` | array of string | templates that could not be dropped |

### Status

| Field | Type | Meaning |
|---|---|---|
| `total` | integer | active worktrees |
| `stable` | integer | worktrees at rest |
| `up` | integer | worktrees queued or being set up |
| `down` | integer | worktrees queued or being torn down |
| `failed` | integer | worktrees whose last operation failed |
| `class` | string *or null* | most severe condition: failed or active; null when everything is at rest |
| `repos` | array of [StatusRepo](#statusrepo) | one entry per repo |

### StatusRepo

| Field | Type | Meaning |
|---|---|---|
| `repo` | string | repo directory name |
| `total` | integer | active worktrees of the repo |
| `worktrees` | array of [StatusWorktree](#statusworktree) | one entry per worktree |

### StatusWorktree

| Field | Type | Meaning |
|---|---|---|
| `branch` | string *or null* | branch of the worktree |
| `slug` | string | slug of the worktree |
| `state` | string | lifecycle state |
| `bucket` | string | stable, up, down or failed |
| `is_main` | boolean | whether this is the main checkout |
| `path` | string | path of the worktree |
| `state_changed_at` | time *or null* | when the worktree entered its state |

### Store

| Field | Type | Meaning |
|---|---|---|
| `id` | string | id of the store in the config |
| `engine` | string | engine of the store |
| `name` | string | the store's rendered name in this worktree |
| `scope` | string | what one copy belongs to: worktree or branch |
| `server` | string | where the store is served: shared or private |
| `host` | string *or null* | host of the server holding the store; null when the engine has no address |
| `port` | integer *or null* | port of the server holding the store; null when the engine has no address |

### StorePlan

| Field | Type | Meaning |
|---|---|---|
| `worktree` | string | path of the worktree |
| `branch` | string *or null* | branch the namespaces are derived from |
| `stores` | array of [PlannedStore](#plannedstore) | one entry per configured store |

### StoreStatus

| Field | Type | Meaning |
|---|---|---|
| `store` | string | id of the store in the config |
| `engine` | string | engine of the store |
| `name` | string | the store's rendered name in this worktree |
| `scope` | string | what one copy belongs to: worktree or branch |
| `server` | string | where the store is served: shared or private |
| `host` | string *or null* | host of the server holding the store; null when the engine has no address |
| `port` | integer *or null* | port of the server holding the store; null when the engine has no address |
| `fingerprint` | string *or null* | inputs fingerprint the store was last built at |
| `how` | string *or null* | how it was last built: cold_build, cache_hit, incremental or a per: branch decision |
| `built_at` | time *or null* | when the store was last built |
| `duration_ms` | integer *or null* | how long the last build took |

### Sync

| Field | Type | Meaning |
|---|---|---|
| `repos` | array of [SyncRepo](#syncrepo) | state of every synced repo |
| `errors` | array of string | repos that could not be synced, with why |

### SyncBackoff

| Field | Type | Meaning |
|---|---|---|
| `repo` | string | path of the repo |
| `consec_failures` | integer | fetches failed in a row |
| `next_retry_at` | time *or null* | when the fetch is retried; null when eligible now |

### SyncRepo

| Field | Type | Meaning |
|---|---|---|
| `repo` | string | path of the repo |
| `mode` | string | auto-fetch mode |
| `last_fetch_at` | time *or null* | when the repo was last fetched |
| `consec_failures` | integer | fetches failed in a row |
| `next_retry_at` | time *or null* | when a backed-off fetch is retried |
| `worktrees` | array of [SyncWorktree](#syncworktree) | one entry per worktree |

### SyncWorktree

| Field | Type | Meaning |
|---|---|---|
| `path` | string | path of the worktree |
| `branch` | string *or null* | branch of the worktree |
| `ahead` | integer | commits ahead of upstream |
| `behind` | integer | commits behind upstream |
| `dirty` | boolean | whether it has uncommitted changes |
| `last_skip_reason` | string *or null* | why the last advance was skipped |

### TestFramework

| Field | Type | Meaning |
|---|---|---|
| `name` | string | framework name |
| `language` | string | language |
| `strategy` | string | how parallel workers get a database |
| `worker_index` | string | how a worker learns its index |
| `worker_env` | string | environment variable carrying the index |

### Unregistration

| Field | Type | Meaning |
|---|---|---|
| `worktree_id` | integer | registry id the row had |
| `path` | string | path that is no longer tracked |

### Worktree

| Field | Type | Meaning |
|---|---|---|
| `id` | integer | registry id; #<id> names the worktree on the command line |
| `slug` | string | stable identifier the worktree's databases are named after |
| `branch` | string *or null* | checked-out branch; null when detached |
| `path` | string | absolute path of the checkout |
| `repo` | string | absolute path of the repo's main checkout |
| `is_main` | boolean | whether this is the repo's main checkout |
| `state` | string | lifecycle state, e.g. ready, dormant or error |
| `state_detail` | string *or null* | what the state is waiting on or why it failed |
| `created_at` | time *or null* | when treeman registered the worktree |
| `setup_at` | time *or null* | when the worktree was first set up; null while dormant |
| `visited_at` | time *or null* | when a navigation command last landed in it |
| `ports` | object of integer | allocated port per configured slot |
| `stores` | array of [Store](#store) | one entry per configured store |
| `services` | array of [ServiceStatus](#servicestatus) | supervised services of the worktree; present when services were loaded |

### WorktreeField

| Field | Type | Meaning |
|---|---|---|
| `name` | string | field name as given on the command line |
| `value` | string | the field's value |

### WorktreeMove

| Field | Type | Meaning |
|---|---|---|
| `worktree_id` | integer | registry id |
| `from` | string | old path |
| `to` | string | new path |
| `slug` | string | slug kept, and with it the databases |

