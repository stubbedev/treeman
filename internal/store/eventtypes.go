package store

// Event types — the canonical `event_type` values written to the
// SQLite event log via WriteEvent. SINGLE SOURCE OF TRUTH: every
// emitter references these constants, never a string literal, so a
// rename is one edit here. logs_query / CLI filters and the
// notification classifier (internal/notify) match against these too.
//
// Scheme: `domain:object:stage`, colon = hierarchy. domain is the
// config option the event relates to (copies, ports, snapshots,
// auto_fetch→fetch, …) or a subsystem (worktree, daemon, mcp).
// Stage vocabulary is closed: start / end / error / skip / cancel for
// bracketed operations; a bare present-tense verb for one-shots.
const (
	// files: copy and link bring-in passes.
	EvtCopiesStart = "copies:start"
	EvtCopiesPath  = "copies:path"
	EvtCopiesEnd   = "copies:end"
	EvtLinksStart  = "links:start"
	EvtLinksPath   = "links:path"
	EvtLinksEnd    = "links:end"

	// ports
	EvtPortsAllocate = "ports:allocate"
	EvtPortsError    = "ports:error"

	// files: set patches
	EvtPatchesApply = "patches:apply"

	// hooks
	EvtHooksStart = "hooks:start"
	EvtHooksEnd   = "hooks:end"

	// setup: seed step outputs from a sibling worktree
	EvtSetupSeed = "setup:seed"

	// services: on-demand service supervision
	EvtServiceStart     = "service:start"
	EvtServiceReady     = "service:ready"
	EvtServiceStop      = "service:stop"
	EvtServiceExit      = "service:exit"
	EvtServiceError     = "service:error"
	EvtServiceWakeError = "service:wake:error"

	// stores — prepare pipeline
	EvtPrepareStart               = "prepare:start"
	EvtPreparePhase               = "prepare:phase"
	EvtPrepareEnd                 = "prepare:end"
	EvtPrepareError               = "prepare:error"
	EvtPrepareSkip                = "prepare:skip"
	EvtPrepareIncrementalStart    = "prepare:incremental:start"
	EvtPrepareIncrementalFallback = "prepare:incremental:fallback"
	EvtPrepareIncrementalTarget   = "prepare:incremental:target"
	EvtPrepareDumpOnlyStart       = "prepare:dumponly:start"
	EvtPrepareDumpOnlyFallback    = "prepare:dumponly:fallback"
	EvtPrepareRollbackStart       = "prepare:rollback:start"
	EvtPrepareRollbackFallback    = "prepare:rollback:fallback"
	EvtPrepareUnsupported         = "prepare:unsupported"
	EvtPrepareWait                = "prepare:wait"

	// stores — db operations
	EvtDBDrop             = "db:drop"
	EvtDBReset            = "db:reset"
	EvtDBSave             = "db:save"
	EvtDBTeardownQueued   = "db:teardown:queued"
	EvtDBTeardownSkip     = "db:teardown:skip"
	EvtDBTeardownError    = "db:teardown:error"
	EvtDBTeardownProgress = "db:teardown:progress"
	EvtDBTeardownRetry    = "db:teardown:retry"

	// stores.<id>.migrate
	EvtMigrateSkip = "migrate:skip"

	// stores.<id>.workers — fanout + per-clone restore
	EvtClonesStart        = "clones:start"
	EvtClonesEnd          = "clones:end"
	EvtClonesRestoreEnd   = "clones:restore:end"
	EvtClonesRestoreError = "clones:restore:error"

	// stores.<id>.server: private — private mysqld lifecycle
	EvtEphemeralTemplateStart = "ephemeral:template:start"
	EvtEphemeralTemplateEnd   = "ephemeral:template:end"
	EvtEphemeralServe         = "ephemeral:serve"
	EvtEphemeralRetire        = "ephemeral:retire"
	EvtEphemeralStale         = "ephemeral:stale"
	EvtEphemeralError         = "ephemeral:error"

	// snapshots
	EvtSnapshotsCacheHit      = "snapshots:cache:hit"
	EvtSnapshotsCacheMiss     = "snapshots:cache:miss"
	EvtSnapshotsCacheFallback = "snapshots:cache:fallback"
	EvtSnapshotsStrategy      = "snapshots:strategy"
	EvtSnapshotsLedgerUnknown = "snapshots:ledger:unknown"
	EvtSnapshotsEvictCap      = "snapshots:evict:cap"
	EvtSnapshotsEvictSource   = "snapshots:evict:source"
	EvtSnapshotsEvictAge      = "snapshots:evict:age"
	EvtSnapshotsEvictSize     = "snapshots:evict:size"
	EvtSnapshotsPruneOrphan   = "snapshots:prune:orphan"
	EvtSnapshotsPurge         = "snapshots:purge"
	EvtSnapshotsPurgeEnd      = "snapshots:purge:end"
	EvtSnapshotsPrewarm       = "snapshots:prewarm"
	EvtSnapshotsPrewarmClaim  = "snapshots:prewarm:claim"

	// auto_fetch — fetch + branch maintenance
	EvtFetchPull          = "fetch:pull"
	EvtFetchSkip          = "fetch:skip"
	EvtFetchError         = "fetch:error"
	EvtFetchRebaseError   = "fetch:rebase:error"
	EvtBranchPrune        = "branch:prune"
	EvtBranchReap         = "branch:reap"
	EvtBranchCaptureSkip  = "branch:capture:skip"
	EvtBranchCaptureError = "branch:capture:error"
	// branch:verify:warn flags a durable/parent copy whose row-count
	// sample came back empty while its source had rows — the schema-
	// only-capture corruption class from #41.
	EvtBranchVerifyWarn = "branch:verify:warn"

	// stores.<id>.inputs + HEAD — watcher
	EvtWatchStart = "watch:start"
	EvtWatchInput = "watch:input"
	EvtWatchHead  = "watch:head"
	EvtWatchSkip  = "watch:skip"

	// main_worktree
	EvtMainEnroll  = "main:enroll"
	EvtMainDisable = "main:disable"
	EvtMainPurge   = "main:purge"

	// worktree lifecycle (no config key)
	EvtWorktreeCreateQueued   = "worktree:create:queued"
	EvtWorktreeCreateStart    = "worktree:create:start"
	EvtWorktreeCreateCheckout = "worktree:create:checkout"
	EvtWorktreeCreateEnd      = "worktree:create:end"
	EvtWorktreeCreateError    = "worktree:create:error"
	EvtWorktreeCreateCancel   = "worktree:create:cancel"
	EvtWorktreeCreateDeferred = "worktree:create:deferred"
	EvtWorktreeCreateDormant  = "worktree:create:dormant"
	EvtWorktreeDeleteQueued   = "worktree:delete:queued"
	EvtWorktreeDeleteStart    = "worktree:delete:start"
	EvtWorktreeDeleteEnd      = "worktree:delete:end"
	EvtWorktreeDeleteError    = "worktree:delete:error"
	EvtWorktreeReapQueued     = "worktree:reap:queued"
	EvtWorktreeReapStart      = "worktree:reap:start"
	EvtWorktreeReapEnd        = "worktree:reap:end"
	EvtWorktreeReapError      = "worktree:reap:error"
	EvtWorktreePrepareStart   = "worktree:prepare:start"
	EvtWorktreePrepareEnd     = "worktree:prepare:end"
	EvtWorktreePrepareError   = "worktree:prepare:error"
	EvtWorktreeResetStart     = "worktree:reset:start"
	EvtWorktreeResetEnd       = "worktree:reset:end"
	EvtWorktreeResetError     = "worktree:reset:error"
	EvtWorktreeRecoverDrop    = "worktree:recover:drop"
	EvtWorktreeRecoverError   = "worktree:recover:error"

	// daemon / global
	EvtDaemonStart    = "daemon:start"
	EvtDaemonStop     = "daemon:stop"
	EvtConfigReload   = "config:reload"
	EvtRegistryRemove = "registry:remove"
	EvtPlanStart      = "plan:start"
	EvtPlanEnd        = "plan:end"
	EvtPlanError      = "plan:error"

	// MCP audit events — one per mutating MCP tool. Explicit constants
	// (not derived from the tool name) so the event type is greppable
	// and survives a tool rename independently.
	EvtMCPConfigSet          = "mcp:config:set"
	EvtMCPConfigUnset        = "mcp:config:unset"
	EvtMCPConfigDelete       = "mcp:config:delete"
	EvtMCPConfigRestore      = "mcp:config:restore"
	EvtMCPConfigWrite        = "mcp:config:write"
	EvtMCPRegistryRegister   = "mcp:registry:register"
	EvtMCPRegistryRemove     = "mcp:registry:remove"
	EvtMCPRegistryRepair     = "mcp:registry:repair"
	EvtMCPRegistryUnregister = "mcp:registry:unregister"
	EvtMCPWorktreeFinalize   = "mcp:worktree:finalize"
	EvtMCPWorktreeRepair     = "mcp:worktree:repair"
	EvtMCPSnapshotsPurge     = "mcp:snapshots:purge"
	EvtMCPLogsPurge          = "mcp:logs:purge"
	EvtMCPEsRequest          = "mcp:es:request"
	EvtMCPSchemaInstall      = "mcp:schema:install"
	EvtMCPInitRepo           = "mcp:init:repo"
	EvtMCPMainWorktree       = "mcp:main:worktree"
)
