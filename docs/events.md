# Event reference

Auto-generated from `internal/store/eventtypes.go` (the `store.Evt*`
constants — the single source of truth for every `event_type` written
to the SQLite log). Run `just sync-docs` after adding an event to refresh.

Filter the log on these with `treeman logs tail --event-type <value>` or
the `logs_query` MCP tool. Naming scheme: `domain:object:stage` — the
`domain` is the config option the event relates to or the subsystem
that emits it.

## files: copy and link bring-in passes

| Event | Constant |
|-------|----------|
| `copies:start` | `store.EvtCopiesStart` |
| `copies:path` | `store.EvtCopiesPath` |
| `copies:end` | `store.EvtCopiesEnd` |
| `links:start` | `store.EvtLinksStart` |
| `links:path` | `store.EvtLinksPath` |
| `links:end` | `store.EvtLinksEnd` |

## ports

| Event | Constant |
|-------|----------|
| `ports:allocate` | `store.EvtPortsAllocate` |
| `ports:error` | `store.EvtPortsError` |

## files: set patches

| Event | Constant |
|-------|----------|
| `patches:apply` | `store.EvtPatchesApply` |

## hooks

| Event | Constant |
|-------|----------|
| `hooks:start` | `store.EvtHooksStart` |
| `hooks:end` | `store.EvtHooksEnd` |

## setup: seed step outputs from a sibling worktree

| Event | Constant |
|-------|----------|
| `setup:seed` | `store.EvtSetupSeed` |

## services: on-demand service supervision

| Event | Constant |
|-------|----------|
| `service:start` | `store.EvtServiceStart` |
| `service:ready` | `store.EvtServiceReady` |
| `service:stop` | `store.EvtServiceStop` |
| `service:exit` | `store.EvtServiceExit` |
| `service:error` | `store.EvtServiceError` |
| `service:wake:error` | `store.EvtServiceWakeError` |

## stores — prepare pipeline

| Event | Constant |
|-------|----------|
| `prepare:start` | `store.EvtPrepareStart` |
| `prepare:phase` | `store.EvtPreparePhase` |
| `prepare:end` | `store.EvtPrepareEnd` |
| `prepare:error` | `store.EvtPrepareError` |
| `prepare:skip` | `store.EvtPrepareSkip` |
| `prepare:incremental:start` | `store.EvtPrepareIncrementalStart` |
| `prepare:incremental:fallback` | `store.EvtPrepareIncrementalFallback` |
| `prepare:incremental:target` | `store.EvtPrepareIncrementalTarget` |
| `prepare:dumponly:start` | `store.EvtPrepareDumpOnlyStart` |
| `prepare:dumponly:fallback` | `store.EvtPrepareDumpOnlyFallback` |
| `prepare:rollback:start` | `store.EvtPrepareRollbackStart` |
| `prepare:rollback:fallback` | `store.EvtPrepareRollbackFallback` |
| `prepare:unsupported` | `store.EvtPrepareUnsupported` |
| `prepare:wait` | `store.EvtPrepareWait` |

## stores — db operations

| Event | Constant |
|-------|----------|
| `db:drop` | `store.EvtDBDrop` |
| `db:reset` | `store.EvtDBReset` |
| `db:save` | `store.EvtDBSave` |
| `db:teardown:queued` | `store.EvtDBTeardownQueued` |
| `db:teardown:skip` | `store.EvtDBTeardownSkip` |
| `db:teardown:error` | `store.EvtDBTeardownError` |
| `db:teardown:progress` | `store.EvtDBTeardownProgress` |
| `db:teardown:retry` | `store.EvtDBTeardownRetry` |

## stores.<id>.migrate

| Event | Constant |
|-------|----------|
| `migrate:skip` | `store.EvtMigrateSkip` |

## stores.<id>.workers — fanout + per-clone restore

| Event | Constant |
|-------|----------|
| `clones:start` | `store.EvtClonesStart` |
| `clones:end` | `store.EvtClonesEnd` |
| `clones:restore:end` | `store.EvtClonesRestoreEnd` |
| `clones:restore:error` | `store.EvtClonesRestoreError` |

## stores.<id>.server: private — private mysqld lifecycle

| Event | Constant |
|-------|----------|
| `ephemeral:template:start` | `store.EvtEphemeralTemplateStart` |
| `ephemeral:template:end` | `store.EvtEphemeralTemplateEnd` |
| `ephemeral:serve` | `store.EvtEphemeralServe` |
| `ephemeral:retire` | `store.EvtEphemeralRetire` |
| `ephemeral:stale` | `store.EvtEphemeralStale` |
| `ephemeral:error` | `store.EvtEphemeralError` |

## snapshots

| Event | Constant |
|-------|----------|
| `snapshots:cache:hit` | `store.EvtSnapshotsCacheHit` |
| `snapshots:cache:miss` | `store.EvtSnapshotsCacheMiss` |
| `snapshots:cache:fallback` | `store.EvtSnapshotsCacheFallback` |
| `snapshots:strategy` | `store.EvtSnapshotsStrategy` |
| `snapshots:ledger:unknown` | `store.EvtSnapshotsLedgerUnknown` |
| `snapshots:evict:cap` | `store.EvtSnapshotsEvictCap` |
| `snapshots:evict:source` | `store.EvtSnapshotsEvictSource` |
| `snapshots:evict:age` | `store.EvtSnapshotsEvictAge` |
| `snapshots:evict:size` | `store.EvtSnapshotsEvictSize` |
| `snapshots:prune:orphan` | `store.EvtSnapshotsPruneOrphan` |
| `snapshots:purge` | `store.EvtSnapshotsPurge` |
| `snapshots:purge:end` | `store.EvtSnapshotsPurgeEnd` |
| `snapshots:prewarm` | `store.EvtSnapshotsPrewarm` |
| `snapshots:prewarm:claim` | `store.EvtSnapshotsPrewarmClaim` |

## auto_fetch — fetch + branch maintenance

| Event | Constant |
|-------|----------|
| `fetch:pull` | `store.EvtFetchPull` |
| `fetch:skip` | `store.EvtFetchSkip` |
| `fetch:error` | `store.EvtFetchError` |
| `fetch:rebase:error` | `store.EvtFetchRebaseError` |
| `branch:prune` | `store.EvtBranchPrune` |
| `branch:reap` | `store.EvtBranchReap` |
| `branch:capture:skip` | `store.EvtBranchCaptureSkip` |
| `branch:capture:error` | `store.EvtBranchCaptureError` |

## branch:verify:warn flags a durable/parent copy whose row-count

| Event | Constant |
|-------|----------|
| `branch:verify:warn` | `store.EvtBranchVerifyWarn` |

## stores.<id>.inputs + HEAD — watcher

| Event | Constant |
|-------|----------|
| `watch:start` | `store.EvtWatchStart` |
| `watch:input` | `store.EvtWatchInput` |
| `watch:head` | `store.EvtWatchHead` |
| `watch:skip` | `store.EvtWatchSkip` |

## main_worktree

| Event | Constant |
|-------|----------|
| `main:enroll` | `store.EvtMainEnroll` |
| `main:disable` | `store.EvtMainDisable` |
| `main:purge` | `store.EvtMainPurge` |

## worktree lifecycle (no config key)

| Event | Constant |
|-------|----------|
| `worktree:create:queued` | `store.EvtWorktreeCreateQueued` |
| `worktree:create:start` | `store.EvtWorktreeCreateStart` |
| `worktree:create:checkout` | `store.EvtWorktreeCreateCheckout` |
| `worktree:create:end` | `store.EvtWorktreeCreateEnd` |
| `worktree:create:error` | `store.EvtWorktreeCreateError` |
| `worktree:create:cancel` | `store.EvtWorktreeCreateCancel` |
| `worktree:create:deferred` | `store.EvtWorktreeCreateDeferred` |
| `worktree:create:dormant` | `store.EvtWorktreeCreateDormant` |
| `worktree:delete:queued` | `store.EvtWorktreeDeleteQueued` |
| `worktree:delete:start` | `store.EvtWorktreeDeleteStart` |
| `worktree:delete:end` | `store.EvtWorktreeDeleteEnd` |
| `worktree:delete:error` | `store.EvtWorktreeDeleteError` |
| `worktree:reap:queued` | `store.EvtWorktreeReapQueued` |
| `worktree:reap:start` | `store.EvtWorktreeReapStart` |
| `worktree:reap:end` | `store.EvtWorktreeReapEnd` |
| `worktree:reap:error` | `store.EvtWorktreeReapError` |
| `worktree:prepare:start` | `store.EvtWorktreePrepareStart` |
| `worktree:prepare:end` | `store.EvtWorktreePrepareEnd` |
| `worktree:prepare:error` | `store.EvtWorktreePrepareError` |
| `worktree:reset:start` | `store.EvtWorktreeResetStart` |
| `worktree:reset:end` | `store.EvtWorktreeResetEnd` |
| `worktree:reset:error` | `store.EvtWorktreeResetError` |
| `worktree:recover:drop` | `store.EvtWorktreeRecoverDrop` |
| `worktree:recover:error` | `store.EvtWorktreeRecoverError` |

## daemon / global

| Event | Constant |
|-------|----------|
| `daemon:start` | `store.EvtDaemonStart` |
| `daemon:stop` | `store.EvtDaemonStop` |
| `config:reload` | `store.EvtConfigReload` |
| `registry:remove` | `store.EvtRegistryRemove` |
| `plan:start` | `store.EvtPlanStart` |
| `plan:end` | `store.EvtPlanEnd` |
| `plan:error` | `store.EvtPlanError` |

## MCP audit events — one per mutating MCP tool. Explicit constants

| Event | Constant |
|-------|----------|
| `mcp:config:set` | `store.EvtMCPConfigSet` |
| `mcp:config:unset` | `store.EvtMCPConfigUnset` |
| `mcp:config:delete` | `store.EvtMCPConfigDelete` |
| `mcp:config:restore` | `store.EvtMCPConfigRestore` |
| `mcp:config:write` | `store.EvtMCPConfigWrite` |
| `mcp:registry:register` | `store.EvtMCPRegistryRegister` |
| `mcp:registry:remove` | `store.EvtMCPRegistryRemove` |
| `mcp:registry:repair` | `store.EvtMCPRegistryRepair` |
| `mcp:registry:unregister` | `store.EvtMCPRegistryUnregister` |
| `mcp:worktree:finalize` | `store.EvtMCPWorktreeFinalize` |
| `mcp:worktree:repair` | `store.EvtMCPWorktreeRepair` |
| `mcp:snapshots:purge` | `store.EvtMCPSnapshotsPurge` |
| `mcp:logs:purge` | `store.EvtMCPLogsPurge` |
| `mcp:es:request` | `store.EvtMCPEsRequest` |
| `mcp:schema:install` | `store.EvtMCPSchemaInstall` |
| `mcp:init:repo` | `store.EvtMCPInitRepo` |
| `mcp:main:worktree` | `store.EvtMCPMainWorktree` |

