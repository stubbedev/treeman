// Package cli_out declares every JSON document the treeman CLI prints
// with --json, and the objects the MCP server shares with it. Keys are
// snake_case; a value that is absent is null, never 0 or ""; every time
// is a Time (key suffix _at) and every duration integer milliseconds
// (key suffix _ms). The jsonschema tag of a field is its documented
// meaning: docs/cli-json.md and the schema a result is validated
// against are both derived from these types.
package cli_out

import "time"

// Time is an instant as an RFC 3339 string in UTC with millisecond
// precision. Build one with At, UnixMilli or Unix.
type Time string

const timeLayout = "2006-01-02T15:04:05.000Z07:00"

// At renders t as a Time.
func At(t time.Time) Time {
	return Time(t.UTC().Format(timeLayout))
}

// UnixMilli is the Time of a unix timestamp in milliseconds, nil for
// 0, the zero the store uses for "never".
func UnixMilli(ms int64) *Time {
	if ms == 0 {
		return nil
	}
	t := At(time.UnixMilli(ms))
	return &t
}

// Unix is the Time of a unix timestamp in seconds, nil for 0.
func Unix(sec int64) *Time {
	if sec == 0 {
		return nil
	}
	t := At(time.Unix(sec, 0))
	return &t
}

// String is s, or nil when s is empty: the absent value of a text
// field.
func String(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// Strings is s, or an empty list for nil: a list is never null.
func Strings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// Int64 is n, or nil when n is 0: the absent value of a count or id
// the store records as 0.
func Int64(n int64) *int64 {
	if n == 0 {
		return nil
	}
	return &n
}

// ErrorCode is the stable, machine-readable class of a failed command.
type ErrorCode string

// The stable error codes. A script branches on these, never on the
// message.
const (
	CodeUsage             ErrorCode = "usage"
	CodeNotFound          ErrorCode = "not_found"
	CodeAmbiguous         ErrorCode = "ambiguous"
	CodeDaemonUnavailable ErrorCode = "daemon_unavailable"
	CodeTimeout           ErrorCode = "timeout"
	CodeConflict          ErrorCode = "conflict"
	CodeInterrupted       ErrorCode = "interrupted"
	CodeFailed            ErrorCode = "failed"
)

// ErrorCodes lists every ErrorCode, in documentation order.
var ErrorCodes = []ErrorCode{
	CodeUsage, CodeNotFound, CodeAmbiguous, CodeDaemonUnavailable, CodeTimeout, CodeConflict, CodeInterrupted, CodeFailed,
}

// Error is the one line a failed command writes to stderr with --json.
type Error struct {
	Error ErrorBody `json:"error"`
}

// ErrorBody is what failed.
type ErrorBody struct {
	Code    ErrorCode `json:"code"    jsonschema:"stable class of the failure, one of the error codes"`
	Message string    `json:"message" jsonschema:"what failed, for a person"`
}

// Store is one configured store as one worktree sees it.
type Store struct {
	ID     string  `json:"id"     jsonschema:"id of the store in the config"`
	Engine string  `json:"engine" jsonschema:"engine of the store"`
	Name   string  `json:"name"   jsonschema:"the store's rendered name in this worktree"`
	Scope  string  `json:"scope"  jsonschema:"what one copy belongs to: worktree or branch"`
	Server string  `json:"server" jsonschema:"where the store is served: shared or private"`
	Host   *string `json:"host"   jsonschema:"host of the server holding the store; null when the engine has no address"`
	Port   *int64  `json:"port"   jsonschema:"port of the server holding the store; null when the engine has no address"`
}

// Worktree is a worktree, the same object whichever command returns it.
type Worktree struct {
	ID          int64             `json:"id"                 jsonschema:"registry id; #<id> names the worktree on the command line"`
	Slug        string            `json:"slug"               jsonschema:"stable identifier the worktree's databases are named after"`
	Branch      *string           `json:"branch"             jsonschema:"checked-out branch; null when detached"`
	Path        string            `json:"path"               jsonschema:"absolute path of the checkout"`
	Repo        string            `json:"repo"               jsonschema:"absolute path of the repo's main checkout"`
	IsMain      bool              `json:"is_main"            jsonschema:"whether this is the repo's main checkout"`
	State       string            `json:"state"              jsonschema:"lifecycle state, e.g. ready, dormant or error"`
	StateDetail *string           `json:"state_detail"       jsonschema:"what the state is waiting on or why it failed"`
	CreatedAt   *Time             `json:"created_at"         jsonschema:"when treeman registered the worktree"`
	SetupAt     *Time             `json:"setup_at"           jsonschema:"when the worktree was first set up; null while dormant"`
	VisitedAt   *Time             `json:"visited_at"         jsonschema:"when a navigation command last landed in it"`
	Ports       map[string]uint16 `json:"ports"              jsonschema:"allocated port per configured slot"`
	Stores      []Store           `json:"stores"             jsonschema:"one entry per configured store"`
	Services    []ServiceStatus   `json:"services,omitempty" jsonschema:"supervised services of the worktree; present when services were loaded"`
}

// ServiceStatus is one supervised service of a worktree.
type ServiceStatus struct {
	Worktree     string  `json:"worktree"      jsonschema:"path of the worktree"`
	Slug         string  `json:"slug"          jsonschema:"slug of the worktree"`
	Name         string  `json:"name"          jsonschema:"service id from the config"`
	State        string  `json:"state"         jsonschema:"stopped, starting, running, stopping, blocked or failed"`
	Port         *int64  `json:"port"          jsonschema:"public port the daemon listens on; null when the service has no port"`
	InternalPort *int64  `json:"internal_port" jsonschema:"loopback port the process listens on; null when not running"`
	PID          *int64  `json:"pid"           jsonschema:"process group id of the service; null when stopped"`
	Conns        int     `json:"conns"         jsonschema:"open connections relayed to the service"`
	StartedAt    *Time   `json:"started_at"    jsonschema:"when the current process started; null when stopped"`
	IdleAt       *Time   `json:"idle_at"       jsonschema:"when the service will stop for idleness; null when not counting down"`
	With         *string `json:"with"          jsonschema:"service this one runs alongside; null when independent"`
	Error        *string `json:"error"         jsonschema:"why the service is blocked or failed; null when none"`
	LogPath      *string `json:"log_path"      jsonschema:"path of the service log file; null when unset"`
}

// Event is one row of the event log.
type Event struct {
	ID             int64   `json:"id"              jsonschema:"event id, increasing"`
	At             Time    `json:"at"              jsonschema:"when the event was written"`
	Level          string  `json:"level"           jsonschema:"debug, info, warn or error"`
	EventType      string  `json:"event_type"      jsonschema:"what happened, e.g. worktree:create:end"`
	Phase          *string `json:"phase"           jsonschema:"pipeline phase the event belongs to"`
	Message        *string `json:"message"         jsonschema:"human summary"`
	Payload        any     `json:"payload"         jsonschema:"structured facts of the event, as written"`
	DurationMs     *int64  `json:"duration_ms"     jsonschema:"how long the step took"`
	RepoID         *int64  `json:"repo_id"         jsonschema:"registry id of the repo"`
	WorktreeID     *int64  `json:"worktree_id"     jsonschema:"registry id of the worktree"`
	WorktreeSlug   *string `json:"worktree_slug"   jsonschema:"slug of the worktree"`
	WorktreeBranch *string `json:"worktree_branch" jsonschema:"branch of the worktree"`
	WorktreePath   *string `json:"worktree_path"   jsonschema:"path of the worktree"`
}

// HookRun is one recorded run of a hook action.
type HookRun struct {
	ID           int64   `json:"id"            jsonschema:"hook run id; logs hooks --show <id> prints its output"`
	WorktreeID   int64   `json:"worktree_id"   jsonschema:"registry id of the worktree"`
	WorktreeSlug *string `json:"worktree_slug" jsonschema:"slug of the worktree"`
	Phase        string  `json:"phase"         jsonschema:"hook trigger that ran"`
	Group        int64   `json:"group"         jsonschema:"index of the action group within the trigger"`
	Command      *string `json:"command"       jsonschema:"rendered shell command"`
	StartedAt    Time    `json:"started_at"    jsonschema:"when the run started"`
	FinishedAt   *Time   `json:"finished_at"   jsonschema:"when the run ended; null while running"`
	DurationMs   *int64  `json:"duration_ms"   jsonschema:"how long the run took; null while running"`
	ExitCode     *int64  `json:"exit_code"     jsonschema:"exit status; null while running"`
	StdoutTail   *string `json:"stdout_tail"   jsonschema:"last lines of stdout"`
	StderrTail   *string `json:"stderr_tail"   jsonschema:"last lines of stderr"`
}

// HookLogChunk is a piece of a hook run's captured output.
type HookLogChunk struct {
	ID        int64  `json:"id"          jsonschema:"chunk id, in output order"`
	HookRunID int64  `json:"hook_run_id" jsonschema:"hook run the chunk belongs to"`
	At        Time   `json:"at"          jsonschema:"when the chunk was captured"`
	Stream    string `json:"stream"      jsonschema:"stdout, stderr or merged"`
	Body      string `json:"body"        jsonschema:"captured bytes, verbatim"`
}

// DaemonStatus is whether treemand runs, and which one.
type DaemonStatus struct {
	Status   string  `json:"status"   jsonschema:"running, not-running or protocol-mismatch"`
	Version  *string `json:"version"  jsonschema:"treemand version; null unless running"`
	PID      *int64  `json:"pid"      jsonschema:"treemand process id; null unless running"`
	Watchers *int64  `json:"watchers" jsonschema:"number of repo watchers; null unless running"`
	Error    *string `json:"error"    jsonschema:"why the daemon could not be queried"`
}

// PrepareOutcome is what one prepare did for one store.
type PrepareOutcome struct {
	Engine          string   `json:"engine"           jsonschema:"engine of the store"`
	SourceDB        string   `json:"source_db"        jsonschema:"database the worktree's copy is built from"`
	Template        *string  `json:"template"         jsonschema:"cached template the copy was cloned from"`
	Fingerprint     *string  `json:"fingerprint"      jsonschema:"inputs fingerprint the template was built at"`
	CacheHit        bool     `json:"cache_hit"        jsonschema:"whether the template came from the cache instead of a cold build"`
	IncrementalBase *string  `json:"incremental_base" jsonschema:"fingerprint of the ancestor template an incremental build started from"`
	Clones          []string `json:"clones"           jsonschema:"test clones built from the template"`
	Decision        *string  `json:"decision"         jsonschema:"how a store with per: branch was filled, e.g. swap:resume"`
	Skipped         *string  `json:"skipped"          jsonschema:"why the store was skipped; null when it was prepared"`
	PrivateTemplate *string  `json:"private_template" jsonschema:"template datadir the store's private server boots from; nothing was built on the shared server"`
}
