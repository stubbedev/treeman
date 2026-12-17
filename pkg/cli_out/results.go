package cli_out

// Deletion is what `worktree delete` did with each target.
type Deletion struct {
	Deleted []string        `json:"deleted" jsonschema:"paths whose teardown ran or was queued on the daemon"`
	Skipped []SkippedTarget `json:"skipped" jsonschema:"targets left in place, with why"`
}

// SkippedTarget is a worktree a batch command left alone.
type SkippedTarget struct {
	Worktree string `json:"worktree" jsonschema:"path of the worktree"`
	Reason   string `json:"reason"   jsonschema:"why it was left in place"`
}

// StorePlan is what a dry run would drop: per store, the namespaces it
// would touch.
type StorePlan struct {
	Worktree string         `json:"worktree" jsonschema:"path of the worktree"`
	Branch   *string        `json:"branch"   jsonschema:"branch the namespaces are derived from"`
	Stores   []PlannedStore `json:"stores"   jsonschema:"one entry per configured store"`
}

// PlannedStore is one store of a StorePlan.
type PlannedStore struct {
	Store  string   `json:"store"  jsonschema:"id of the store in the config"`
	Engine string   `json:"engine" jsonschema:"engine of the store"`
	Kind   string   `json:"kind"   jsonschema:"template, branch_scoped or prefix"`
	Names  []string `json:"names"  jsonschema:"database names or key prefixes, test clones included"`
}

// PreparePlan is what `prepare --dry-run` would run.
type PreparePlan struct {
	Worktree string `json:"worktree" jsonschema:"path of the worktree"`
	Repo     string `json:"repo"     jsonschema:"path of the repo"`
	Slug     string `json:"slug"     jsonschema:"slug the store names derive from"`
	Stores   []any  `json:"stores"   jsonschema:"per-store plan: name, dumps, migrate and seed commands, test clones and fingerprint inputs, as the MCP prepare_dry_run tool returns it"`
}

// Preparation is the result of a prepare or `db reset`.
type Preparation struct {
	Outcomes []PrepareOutcome `json:"outcomes" jsonschema:"one entry per store"`
	SetUp    bool             `json:"set_up"   jsonschema:"the worktree was dormant, so its full setup ran instead and outcomes is empty"`
}

// BranchSave is what `db save` did for one store with per: branch.
type BranchSave struct {
	Store   string  `json:"store"   jsonschema:"id of the store in the config"`
	Engine  string  `json:"engine"  jsonschema:"engine of the store"`
	Active  string  `json:"active"  jsonschema:"active namespace that was captured"`
	Branch  *string `json:"branch"  jsonschema:"branch whose durable copy was refreshed"`
	Durable *string `json:"durable" jsonschema:"durable copy written"`
	Skipped *string `json:"skipped" jsonschema:"why nothing was captured"`
}

// HookTriggerRun is the result of `hook run`.
type HookTriggerRun struct {
	Phase  string      `json:"phase"  jsonschema:"hook trigger that ran"`
	Groups []HookGroup `json:"groups" jsonschema:"one entry per action group"`
}

// HookGroup is one action group of a hook trigger run.
type HookGroup struct {
	Command    string  `json:"command"     jsonschema:"rendered shell command"`
	ExitCode   int     `json:"exit_code"   jsonschema:"exit status"`
	Cancelled  bool    `json:"cancelled"   jsonschema:"whether the group was cancelled"`
	StdoutTail *string `json:"stdout_tail" jsonschema:"last lines of stdout"`
	StderrTail *string `json:"stderr_tail" jsonschema:"last lines of stderr"`
}

// Destination is where a navigation command lands.
type Destination struct {
	Path string `json:"path" jsonschema:"directory to cd into"`
}

// ServiceURL is the URL `service open` prints for one service.
type ServiceURL struct {
	Worktree string `json:"worktree" jsonschema:"path of the worktree"`
	Service  string `json:"service"  jsonschema:"service id from the config"`
	URL      string `json:"url"      jsonschema:"URL of the service's public port"`
}

// WorktreeField is one field value `worktree get` printed.
type WorktreeField struct {
	Name  string `json:"name"  jsonschema:"field name as given on the command line"`
	Value string `json:"value" jsonschema:"the field's value"`
}

// StoreStatus is one row of `db status`: a configured store and its last build.
type StoreStatus struct {
	Store       string  `json:"store"       jsonschema:"id of the store in the config"`
	Engine      string  `json:"engine"      jsonschema:"engine of the store"`
	Name        string  `json:"name"        jsonschema:"the store's rendered name in this worktree"`
	Scope       string  `json:"scope"       jsonschema:"what one copy belongs to: worktree or branch"`
	Server      string  `json:"server"      jsonschema:"where the store is served: shared or private"`
	Host        *string `json:"host"        jsonschema:"host of the server holding the store; null when the engine has no address"`
	Port        *int64  `json:"port"        jsonschema:"port of the server holding the store; null when the engine has no address"`
	Fingerprint *string `json:"fingerprint" jsonschema:"inputs fingerprint the store was last built at"`
	How         *string `json:"how"         jsonschema:"how it was last built: cold_build, cache_hit, incremental or a per: branch decision"`
	BuiltAt     *Time   `json:"built_at"    jsonschema:"when the store was last built"`
	DurationMs  *int64  `json:"duration_ms" jsonschema:"how long the last build took"`
}

// Unregistration is the result of `registry unregister`.
type Unregistration struct {
	WorktreeID int64  `json:"worktree_id" jsonschema:"registry id the row had"`
	Path       string `json:"path"        jsonschema:"path that is no longer tracked"`
}

// Reclaim is the plan, or the result, of `worktree gc`.
type Reclaim struct {
	DryRun     bool             `json:"dry_run"    jsonschema:"whether nothing was touched"`
	Candidates []ReclaimedSpace `json:"candidates" jsonschema:"worktrees reclaimed (or, in a dry run, that would be)"`
	Skipped    int              `json:"skipped"    jsonschema:"worktrees considered and left alone"`
	Bytes      int64            `json:"bytes"      jsonschema:"total bytes reclaimed (or reclaimable)"`
}

// ReclaimedSpace is one worktree of a Reclaim.
type ReclaimedSpace struct {
	Action       string  `json:"action"         jsonschema:"delete (full teardown) or caches (regenerable directories only)"`
	Path         string  `json:"path"           jsonschema:"path of the worktree"`
	Branch       *string `json:"branch"         jsonschema:"branch of the worktree"`
	Reason       string  `json:"reason"         jsonschema:"why it was selected"`
	Bytes        int64   `json:"bytes"          jsonschema:"bytes reclaimed (or reclaimable)"`
	LastActiveAt *Time   `json:"last_active_at" jsonschema:"newest recorded activity"`
}

// Repo is one repo enrolled in the registry.
type Repo struct {
	ID           int64  `json:"id"            jsonschema:"registry id"`
	Name         string `json:"name"          jsonschema:"repo directory name"`
	Path         string `json:"path"          jsonschema:"path of the main checkout"`
	Worktrees    int    `json:"worktrees"     jsonschema:"active worktrees"`
	MainEnrolled bool   `json:"main_enrolled" jsonschema:"whether the main checkout runs the worktree lifecycle"`
	Snapshots    int    `json:"snapshots"     jsonschema:"cached templates"`
	RegisteredAt *Time  `json:"registered_at" jsonschema:"when treeman first touched the repo"`
	LastEventAt  *Time  `json:"last_event_at" jsonschema:"newest event of the repo"`
}

// Branch is a local or remote branch with the worktree it is checked
// out in.
type Branch struct {
	Branch   string  `json:"branch"   jsonschema:"branch name"`
	Local    bool    `json:"local"    jsonschema:"whether a local ref exists"`
	Remote   bool    `json:"remote"   jsonschema:"whether origin has it"`
	Worktree *string `json:"worktree" jsonschema:"path of the live worktree it is checked out in"`
}

// Status is the health of every worktree across the registered repos.
type Status struct {
	Total  int          `json:"total"  jsonschema:"active worktrees"`
	Stable int          `json:"stable" jsonschema:"worktrees at rest"`
	Up     int          `json:"up"     jsonschema:"worktrees queued or being set up"`
	Down   int          `json:"down"   jsonschema:"worktrees queued or being torn down"`
	Failed int          `json:"failed" jsonschema:"worktrees whose last operation failed"`
	Class  *string      `json:"class"  jsonschema:"most severe condition: failed or active; null when everything is at rest"`
	Repos  []StatusRepo `json:"repos"  jsonschema:"one entry per repo"`
}

// StatusRepo is one repo of a Status.
type StatusRepo struct {
	Repo      string           `json:"repo"      jsonschema:"repo directory name"`
	Total     int              `json:"total"     jsonschema:"active worktrees of the repo"`
	Worktrees []StatusWorktree `json:"worktrees" jsonschema:"one entry per worktree"`
}

// StatusWorktree is one worktree of a StatusRepo.
type StatusWorktree struct {
	Branch         *string `json:"branch"           jsonschema:"branch of the worktree"`
	Slug           string  `json:"slug"             jsonschema:"slug of the worktree"`
	State          string  `json:"state"            jsonschema:"lifecycle state"`
	Bucket         string  `json:"bucket"           jsonschema:"stable, up, down or failed"`
	IsMain         bool    `json:"is_main"          jsonschema:"whether this is the main checkout"`
	Path           string  `json:"path"             jsonschema:"path of the worktree"`
	StateChangedAt *Time   `json:"state_changed_at" jsonschema:"when the worktree entered its state"`
}

// MainWorktree is the enrollment of a repo's main checkout.
type MainWorktree struct {
	Repo          string  `json:"repo"           jsonschema:"path of the repo"`
	Enabled       bool    `json:"enabled"        jsonschema:"main_worktree.enabled in the config"`
	CurrentBranch *string `json:"current_branch" jsonschema:"branch checked out at the repo root"`
	WorktreeID    *int64  `json:"worktree_id"    jsonschema:"registry id of the enrolled main row"`
	Slug          *string `json:"slug"           jsonschema:"slug of the enrolled main row"`
	Branch        *string `json:"branch"         jsonschema:"branch the enrolled main row was set up for"`
}

// SyncRepo is the auto-fetch state of one repo.
type SyncRepo struct {
	Repo           string         `json:"repo"            jsonschema:"path of the repo"`
	Mode           string         `json:"mode"            jsonschema:"auto-fetch mode"`
	LastFetchAt    *Time          `json:"last_fetch_at"   jsonschema:"when the repo was last fetched"`
	ConsecFailures int            `json:"consec_failures" jsonschema:"fetches failed in a row"`
	NextRetryAt    *Time          `json:"next_retry_at"   jsonschema:"when a backed-off fetch is retried"`
	Worktrees      []SyncWorktree `json:"worktrees"       jsonschema:"one entry per worktree"`
}

// SyncWorktree is one worktree of a SyncRepo.
type SyncWorktree struct {
	Path           string  `json:"path"             jsonschema:"path of the worktree"`
	Branch         *string `json:"branch"           jsonschema:"branch of the worktree"`
	Ahead          int     `json:"ahead"            jsonschema:"commits ahead of upstream"`
	Behind         int     `json:"behind"           jsonschema:"commits behind upstream"`
	Dirty          bool    `json:"dirty"            jsonschema:"whether it has uncommitted changes"`
	LastSkipReason *string `json:"last_skip_reason" jsonschema:"why the last advance was skipped"`
}

// Sync is the result of `sync`.
type Sync struct {
	Repos  []SyncRepo `json:"repos"  jsonschema:"state of every synced repo"`
	Errors []string   `json:"errors" jsonschema:"repos that could not be synced, with why"`
}

// Doctor is the result of `doctor`: the probes plus the diagnostics that
// used to be the separate `frameworks detect` and `slug` commands.
type Doctor struct {
	Checks    []DoctorCheck `json:"checks"    jsonschema:"every probe and its outcome"`
	Framework *Frameworks   `json:"framework" jsonschema:"detected migration and test frameworks; null outside a repo or when the config does not load"`
	Slug      *Slug         `json:"slug"      jsonschema:"slug of the current worktree"`
}

// DoctorCheck is one probe of `doctor`.
type DoctorCheck struct {
	Name   string  `json:"name"   jsonschema:"what was checked"`
	Status string  `json:"status" jsonschema:"ok, warn, fail or skip"`
	Detail string  `json:"detail" jsonschema:"what was found"`
	Hint   *string `json:"hint"   jsonschema:"how to fix it"`
}

// ConfigValidation is the result of `config validate`.
type ConfigValidation struct {
	Repo   string `json:"repo"   jsonschema:"path of the repo"`
	Stores int    `json:"stores" jsonschema:"stores configured"`
}

// ConfigDocument is the result of `config show`.
type ConfigDocument struct {
	Repo     string               `json:"repo"     jsonschema:"path of the repo"`
	Config   any                  `json:"config"   jsonschema:"merged config, shaped as schemas/treeman.schema.json"`
	Resolved []ResolvedConnection `json:"resolved" jsonschema:"connection each engine resolves to; null without --resolved"`
}

// ResolvedConnection is the connection one engine resolves to.
type ResolvedConnection struct {
	Engine     string  `json:"engine"     jsonschema:"engine family"`
	Source     *string `json:"source"     jsonschema:"where it came from: yaml, env:<VAR>, file:<path> or default; null when the engine resolves to none"`
	Connection any     `json:"connection" jsonschema:"the connection block, shaped as connections.<engine> in the config"`
}

// ConfigChange is the result of `config set` and `config unset`.
type ConfigChange struct {
	File     string `json:"file"     jsonschema:"config file written"`
	Scope    string `json:"scope"    jsonschema:"repo or global"`
	Key      string `json:"key"      jsonschema:"dotted path that changed"`
	Previous any    `json:"previous" jsonschema:"value before; null for a new key"`
	Value    any    `json:"value"    jsonschema:"value after; null when unset"`
}

// ConfigHistory is the result of `config history`.
type ConfigHistory struct {
	File        string             `json:"file"        jsonschema:"config file the generations belong to"`
	Scope       string             `json:"scope"       jsonschema:"repo or global"`
	Generations []ConfigGeneration `json:"generations" jsonschema:"stored generations, newest first"`
}

// ConfigGeneration is one stored version of a config file.
type ConfigGeneration struct {
	Generation int64 `json:"generation" jsonschema:"id to pass to config restore"`
	CreatedAt  Time  `json:"created_at" jsonschema:"when it was replaced"`
	Bytes      int   `json:"bytes"      jsonschema:"size of the stored content"`
}

// ConfigRestore is the result of `config restore`.
type ConfigRestore struct {
	File       string `json:"file"       jsonschema:"config file written"`
	Scope      string `json:"scope"      jsonschema:"repo or global"`
	Generation int64  `json:"generation" jsonschema:"generation that was restored"`
	Bytes      int    `json:"bytes"      jsonschema:"size written"`
}

// ConfigMigration is the result of `config migrate`.
type ConfigMigration struct {
	Files   []ConfigMigrateFile `json:"files"   jsonschema:"one entry per config file considered"`
	Changed bool                `json:"changed" jsonschema:"whether any file would change or did change"`
	Written bool                `json:"written" jsonschema:"whether --write replaced any file"`
}

// ConfigMigrateFile is one config file considered by `config migrate`.
type ConfigMigrateFile struct {
	File     string   `json:"file"               jsonschema:"config file path"`
	Changed  bool     `json:"changed"            jsonschema:"whether the file would change or did change"`
	Diff     string   `json:"diff,omitempty"     jsonschema:"unified diff from the old to the new content; empty when unchanged"`
	Warnings []string `json:"warnings,omitempty" jsonschema:"conversion warnings to review by hand"`
}

// SchemaInstall is the result of `config schema --install`.
type SchemaInstall struct {
	Schema       string  `json:"schema"        jsonschema:"path or URL of the installed schema"`
	ModelineFile *string `json:"modeline_file" jsonschema:"config file whose schema modeline was updated; null when it already pointed there"`
}

// DaemonState is the live runtime state of treemand.
type DaemonState struct {
	Watchers          []RepoWatcher     `json:"watchers"            jsonschema:"one entry per watched repo"`
	WorktreeWatchers  []string          `json:"worktree_watchers"   jsonschema:"worktrees with a file watcher"`
	LifecycleWatchers []string          `json:"lifecycle_watchers"  jsonschema:"repos with a lifecycle watcher"`
	InFlightFinalizes []InFlightSetup   `json:"in_flight_finalizes" jsonschema:"setups running now"`
	InFlightTeardowns []string          `json:"in_flight_teardowns" jsonschema:"worktrees being torn down now"`
	SyncBackoffs      []SyncBackoff     `json:"sync_backoffs"       jsonschema:"repos whose auto-fetch is backing off"`
	SyncLastSkips     map[string]string `json:"sync_last_skips"     jsonschema:"why each repo's last auto-fetch was skipped"`
	Services          map[string]int    `json:"services"            jsonschema:"running services per worktree path"`
}

// RepoWatcher is one watched repo of a DaemonState.
type RepoWatcher struct {
	Repo      string `json:"repo"      jsonschema:"path of the repo"`
	Worktrees int64  `json:"worktrees" jsonschema:"worktrees watched"`
}

// InFlightSetup is one running setup of a DaemonState.
type InFlightSetup struct {
	Worktree  string `json:"worktree"   jsonschema:"path of the worktree"`
	StartedAt *Time  `json:"started_at" jsonschema:"when the setup started"`
}

// SyncBackoff is one backed-off repo of a DaemonState.
type SyncBackoff struct {
	Repo           string `json:"repo"            jsonschema:"path of the repo"`
	ConsecFailures int    `json:"consec_failures" jsonschema:"fetches failed in a row"`
	NextRetryAt    *Time  `json:"next_retry_at"   jsonschema:"when the fetch is retried; null when eligible now"`
}

// Frameworks is the framework diagnostic reported by `doctor`.
type Frameworks struct {
	Repo            string               `json:"repo"              jsonschema:"path of the repo"`
	Migration       []MigrationFramework `json:"migration"         jsonschema:"detected migration frameworks"`
	Test            []TestFramework      `json:"test"              jsonschema:"detected test frameworks"`
	AutoCloneTarget uint32               `json:"auto_clone_target" jsonschema:"test clones built per store by default"`
}

// MigrationFramework is one detected migration framework.
type MigrationFramework struct {
	Name          string   `json:"name"           jsonschema:"framework name"`
	OnModify      string   `json:"on_modify"      jsonschema:"what a changed migration triggers"`
	MigrationDirs []string `json:"migration_dirs" jsonschema:"directories its migrations live in"`
	Migrate       string   `json:"migrate"        jsonschema:"command that migrates"`
}

// TestFramework is one detected test framework.
type TestFramework struct {
	Name        string `json:"name"         jsonschema:"framework name"`
	Language    string `json:"language"     jsonschema:"language"`
	Strategy    string `json:"strategy"     jsonschema:"how parallel workers get a database"`
	WorkerIndex string `json:"worker_index" jsonschema:"how a worker learns its index"`
	WorkerEnv   string `json:"worker_env"   jsonschema:"environment variable carrying the index"`
}

// Slug is the slug diagnostic reported by `doctor`.
type Slug struct {
	Slug            string  `json:"slug"              jsonschema:"slug of the path"`
	Path            string  `json:"path"              jsonschema:"path the slug was derived for"`
	Branch          *string `json:"branch"            jsonschema:"branch checked out there"`
	RedisQueueIndex uint8   `json:"redis_queue_index" jsonschema:"redis database index of the queue connection"`
	RedisCacheIndex uint8   `json:"redis_cache_index" jsonschema:"redis database index of the cache connection"`
}

// Scaffold is the result of `init`.
type Scaffold struct {
	Path     string   `json:"path"     jsonschema:"config file written"`
	Scope    string   `json:"scope"    jsonschema:"repo or global"`
	Created  bool     `json:"created"  jsonschema:"whether the file is new rather than overwritten"`
	Bytes    int      `json:"bytes"    jsonschema:"size written"`
	Detected []string `json:"detected" jsonschema:"migration frameworks the scaffold was tailored to"`
	Engines  []string `json:"engines"  jsonschema:"engines activated with --engine or the picker"`
	Schema   *string  `json:"schema"   jsonschema:"schema installed next to a global config"`
}

// RegistryRepair is the result of `registry repair`.
type RegistryRepair struct {
	Registered   []string       `json:"registered"   jsonschema:"git worktrees that were registered"`
	Unregistered []string       `json:"unregistered" jsonschema:"registrations whose worktree is gone"`
	Moved        []WorktreeMove `json:"moved"        jsonschema:"registrations moved with their worktree"`
	Errors       []string       `json:"errors"       jsonschema:"what could not be reconciled"`
}

// WorktreeMove is a registration that followed its worktree to a new
// path.
type WorktreeMove struct {
	WorktreeID int64  `json:"worktree_id" jsonschema:"registry id"`
	From       string `json:"from"        jsonschema:"old path"`
	To         string `json:"to"          jsonschema:"new path"`
	Slug       string `json:"slug"        jsonschema:"slug kept, and with it the databases"`
}

// RegistryRemoval is the result of `registry remove`.
type RegistryRemoval struct {
	Repo string `json:"repo" jsonschema:"path of the repo removed from the registry"`
}

// Snapshots is the result of `snapshots list`.
type Snapshots struct {
	Repo           string          `json:"repo"            jsonschema:"path of the repo"`
	Snapshots      []Snapshot      `json:"snapshots"       jsonschema:"cached templates"`
	MysqlTemplates []MysqlTemplate `json:"mysql_templates" jsonschema:"cached MySQL template datadirs"`
}

// Snapshot is one cached template.
type Snapshot struct {
	Engine      string  `json:"engine"      jsonschema:"engine of the template"`
	Template    string  `json:"template"    jsonschema:"template database"`
	SourceDB    string  `json:"source_db"   jsonschema:"database it is a template of"`
	Fingerprint string  `json:"fingerprint" jsonschema:"inputs fingerprint it was built at"`
	Connection  *string `json:"connection"  jsonschema:"named connection of the server it lives on"`
	Spares      *int    `json:"spares"      jsonschema:"pre-warmed spare copies; null when the engine could not be asked"`
}

// MysqlTemplate is one cached MySQL template datadir.
type MysqlTemplate struct {
	Fingerprint string `json:"fingerprint"  jsonschema:"inputs fingerprint it was built at"`
	CreatedAt   *Time  `json:"created_at"   jsonschema:"when it was built"`
	LastUsedAt  *Time  `json:"last_used_at" jsonschema:"when a worktree was last restored from it"`
	Bytes       int64  `json:"bytes"        jsonschema:"size on disk"`
}

// SnapshotsPurge is the result of `snapshots purge`.
type SnapshotsPurge struct {
	Repo    string   `json:"repo"    jsonschema:"path of the repo"`
	Dropped int      `json:"dropped" jsonschema:"templates dropped"`
	Errors  []string `json:"errors"  jsonschema:"templates that could not be dropped"`
}

// SnapshotsPrune is the result of `snapshots prune`.
type SnapshotsPrune struct {
	Repo   string   `json:"repo"   jsonschema:"path of the repo"`
	Pruned []string `json:"pruned" jsonschema:"orphaned snapshot rows removed"`
	Errors []string `json:"errors" jsonschema:"rows that could not be checked"`
}

// LogsPurge is the result of `logs purge`.
type LogsPurge struct {
	RowsRemoved int64 `json:"rows_removed" jsonschema:"event rows deleted"`
}

// Notification is the result of `notify test`.
type Notification struct {
	Backend string `json:"backend" jsonschema:"backend the notification went through"`
}

// BranchSaves is the result of `db save`.
type BranchSaves struct {
	Saved []BranchSave `json:"saved" jsonschema:"one entry per store with per: branch"`
}
