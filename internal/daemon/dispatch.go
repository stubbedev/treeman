package daemon

import (
	"bytes"
	"context"
	cryptorand "crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/hooks"
	"github.com/stubbedev/treeman/internal/patcher"
	"github.com/stubbedev/treeman/internal/resolve"
	"github.com/stubbedev/treeman/internal/run_id"
	"github.com/stubbedev/treeman/internal/services"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/template"
	"github.com/stubbedev/treeman/internal/version"
	"github.com/stubbedev/treeman/internal/watcher"
	"github.com/stubbedev/treeman/internal/worktree"
	"github.com/stubbedev/treeman/pkg/rpc"
)

// Dispatch executes one RPC request against the live state, returning
// the response to send back over the socket. Every response is stamped
// with the daemon's protocol + version (stampIdentity) so the CLI can
// flag a stale daemon instead of failing on a decode/unknown-method
// error it can't act on.
//
// The shutdown channel is closed when a `Shutdown` request fires,
// signalling the main loop to bail.
func Dispatch(ctx context.Context, st *State, shutdown chan<- struct{}, req rpc.Request) (resp rpc.Response) {
	defer func() { stampIdentity(&resp) }()
	switch req.Method {
	case rpc.MethodPing:
		return rpc.Response{Kind: rpc.KindPong}

	case rpc.MethodStatus:
		return rpc.Response{
			Kind:            rpc.KindStatus,
			ProtocolVersion: rpc.ProtocolVersion,
			DaemonVersion:   version.Version,
			Pid:             st.PID,
			StartedAtUnix:   st.StartedAtUnix,
			WatcherCount:    st.WatcherCount(),
		}

	case rpc.MethodShutdown:
		select {
		case shutdown <- struct{}{}:
		default:
		}
		return rpc.Response{Kind: rpc.KindOk}

	case rpc.MethodRepoRegister:
		return handleRepoRegister(ctx, st, req)

	case rpc.MethodWatcherList:
		return handleWatcherList(st)

	case rpc.MethodWatcherStart:
		return handleWatcherStart(ctx, st, req)

	case rpc.MethodConfigReload:
		return handleConfigReload(st, req)

	case rpc.MethodRepoRemove:
		return handleRepoRemove(ctx, st, req)

	case rpc.MethodWorktreeList:
		return handleWorktreeList(ctx, st, req)

	case rpc.MethodSyncNow:
		return handleSyncNow(ctx, st, req)

	case rpc.MethodSyncStatus:
		return handleSyncStatus(ctx, st, req)

	case rpc.MethodDaemonState:
		return handleDaemonState(st)

	case rpc.MethodServiceList:
		return handleServiceList(ctx, st, req)

	case rpc.MethodServiceUp, rpc.MethodServiceDown, rpc.MethodServiceRestart:
		return handleServiceAction(ctx, st, req)

	case rpc.MethodRunPlan:
		return handleRunPlan(ctx, st, req)

	default:
		return rpc.ErrorResponse(fmt.Errorf("unknown method: %s", req.Method))
	}
}

// stampIdentity fills the compatibility fields the CLI's protocol
// gate checks on every response. Applied after Dispatch so even an
// unknown-method error response announces the daemon's protocol —
// that's the exact situation where the user needs the restart hint
// instead of a bare error.
func stampIdentity(resp *rpc.Response) {
	resp.ProtocolVersion = rpc.ProtocolVersion
	resp.DaemonVersion = version.Version
}

// handleRepoRegister ensures the repo row exists and returns its ID.
func handleRepoRegister(ctx context.Context, st *State, req rpc.Request) rpc.Response {
	if req.RepoRegister == nil {
		return rpc.ErrorResponse(errors.New("repo_register: missing args"))
	}
	id, err := st.Store.EnsureRepo(ctx, req.RepoRegister.Path, req.RepoRegister.Name)
	if err != nil {
		return rpc.ErrorResponse(err)
	}
	return rpc.Response{Kind: rpc.KindRepoRegistered, RepoID: id}
}

// handleWatcherList snapshots the running watcher set into the RPC
// summary shape.
func handleWatcherList(st *State) rpc.Response {
	s := st.ListWatchers()
	out := make([]rpc.WatcherSummary, len(s))
	for i, e := range s {
		out[i] = rpc.WatcherSummary{Repo: e.Repo, WorktreeCount: e.WorktreeCount}
	}
	return rpc.Response{Kind: rpc.KindWatcherList, Repos: out}
}

// handleWatcherStart starts the watchers of one worktree.
func handleWatcherStart(ctx context.Context, st *State, req rpc.Request) rpc.Response {
	args := req.WatcherStart
	if args == nil {
		return rpc.ErrorResponse(errors.New("watcher_start: missing args"))
	}
	if args.RepoPath == "" {
		return rpc.ErrorResponse(errors.New("watcher_start: empty repo_path"))
	}
	if err := StartWorktreeWatcher(ctx, st, args.RepoPath, args.WorktreePath); err != nil {
		return rpc.ErrorResponse(fmt.Errorf("watcher_start of %s: %w", args.WorktreePath, err))
	}
	return rpc.Response{Kind: rpc.KindOk}
}

// handleConfigReload triggers a global or per-repo config reload.
func handleConfigReload(st *State, req rpc.Request) rpc.Response {
	repoPath := ""
	if req.ConfigReload != nil {
		repoPath = req.ConfigReload.RepoPath
	}
	if st.ConfigReloader == nil {
		return rpc.ErrorResponse(errors.New("config_reload: reloader not initialised"))
	}
	var err error
	if repoPath == "" {
		err = st.ConfigReloader.ReloadAll(st.BgCtx)
	} else {
		err = st.ConfigReloader.ReloadRepo(st.BgCtx, repoPath)
	}
	if err != nil {
		return rpc.ErrorResponse(err)
	}
	return rpc.Response{Kind: rpc.KindOk}
}

// handleRepoRemove validates args and removes a repo from the registry.
func handleRepoRemove(ctx context.Context, st *State, req rpc.Request) rpc.Response {
	if req.RepoRemove == nil || req.RepoRemove.RepoPath == "" {
		return rpc.ErrorResponse(errors.New("repo_remove: missing repo_path"))
	}
	if err := removeRepoFromRegistry(ctx, st, req.RepoRemove.RepoPath, req.RepoRemove.Force); err != nil {
		return rpc.ErrorResponse(err)
	}
	return rpc.Response{Kind: rpc.KindOk}
}

// handleWorktreeList validates args and lists the repo's active worktrees.
func handleWorktreeList(ctx context.Context, st *State, req rpc.Request) rpc.Response {
	if req.WorktreeList == nil {
		return rpc.ErrorResponse(errors.New("worktree_list: missing args"))
	}
	paths, err := listWorktreePaths(ctx, st, req.WorktreeList.RepoPath)
	if err != nil {
		return rpc.ErrorResponse(err)
	}
	return rpc.Response{
		Kind:      rpc.KindWorktreeList,
		RepoPath:  req.WorktreeList.RepoPath,
		Worktrees: paths,
	}
}

// handleSyncNow runs an on-demand fetch/merge sweep for the target.
func handleSyncNow(ctx context.Context, st *State, req rpc.Request) rpc.Response {
	target := ""
	if req.SyncNow != nil {
		target = req.SyncNow.Path
	}
	statuses, errs := SyncNow(ctx, st, target)
	return rpc.Response{
		Kind:        rpc.KindSyncResult,
		SyncedRepos: statuses,
		SyncErrors:  errs,
	}
}

// IsStreamingMethod reports whether req.Method is a one-request →
// many-response streaming subscription. The socket accept loop checks
// this before dispatching so streaming methods skip the one-shot
// Dispatch path and route through DispatchStreaming instead.
func IsStreamingMethod(method string) bool {
	return method == rpc.MethodEventSubscribe
}

// DispatchStreaming handles a streaming RPC method. Writes Response
// envelopes to conn as events arrive until ctx cancels, the client
// closes (next write fails), or the underlying subscription ends.
// Returns when the connection should be torn down. Errors are logged
// + swallowed; the connection close terminates the stream.
func DispatchStreaming(ctx context.Context, st *State, conn net.Conn, req rpc.Request) {
	switch req.Method {
	case rpc.MethodEventSubscribe:
		streamEvents(ctx, st, conn, req)
	default:
		// Best-effort error envelope; a failed write means the client
		// has likely already closed.
		if err := json.NewEncoder(conn).
			Encode(new(rpc.ErrorResponse(fmt.Errorf("not a streaming method: %s", req.Method)))); err != nil {
			slog.Debug("streaming error envelope dropped", "method", req.Method, "err", err)
		}
	}
}

// streamEvents registers a hook on st.Store that filters events
// against args, acknowledges the live subscription with one
// KindSubscribed frame, and writes matching events to conn as KindEvent
// responses.
// Blocks until ctx cancels, the client closes, or a write fails.
// Filter semantics: every non-empty field is AND-combined; empty
// fields match everything (matches logs_query exactly).
//
// Writes are batched: whenever an event arrives, every envelope
// already queued behind it is coalesced into a single conn.Write, so
// a burst of events costs one syscall instead of one per event. The
// wire bytes are identical to one-Encode-per-event — newline-
// delimited JSON frames.
func streamEvents(ctx context.Context, st *State, conn net.Conn, req rpc.Request) {
	// The client never writes after its subscribe request, so a read
	// returning means it hung up. Without this, a subscription whose
	// filter stops matching (a foreground command's run ended) never
	// writes again, never sees the closed socket, and leaks its
	// goroutine and event hook for the daemon's lifetime.
	ctx, hangup := context.WithCancel(ctx)
	defer hangup()
	safeGo(lblSubscribeHangup, "", func() {
		_, _ = io.Copy(io.Discard, conn)
		hangup()
	})

	args := rpc.EventSubscribeArgs{}
	if req.EventSubscribe != nil {
		args = *req.EventSubscribe
	}
	repoID, worktreeID, err := resolveSubscribeIDs(ctx, st, args)
	if err != nil {
		refusal := rpc.ErrorResponse(err)
		stampIdentity(&refusal)
		if werr := json.NewEncoder(conn).Encode(&refusal); werr != nil {
			slog.Warn("event subscribe: send refusal", "err", werr, "refusal", err)
		}
		return
	}

	// Buffered channel keeps the hook fast even when the socket peer
	// is slow. On overflow the oldest queued event is dropped, so the
	// newest — a run's terminal plan:end, which `worktree wait` blocks
	// on — always gets through (the agent sees the gap, not a stall).
	const bufSize = 256
	ch := make(chan rpc.EventEnvelope, bufSize)
	// Hook id combines a channel-pointer fingerprint (already unique
	// per allocation) with random bytes so two subscriptions whose
	// channel addresses happen to alias after GC can't share or
	// clobber registrations. crypto/rand is overkill but cheap once.
	var salt [4]byte
	_, _ = cryptorand.Read(salt[:])
	hookID := fmt.Sprintf("sub:%p:%x", ch, salt[:])
	filter := buildSubscribeFilter(args, repoID, worktreeID)

	st.Store.RegisterEventHook(hookID, func(ev store.Event) {
		if !filter(ev) {
			return
		}
		offerNewest(ch, toEnvelope(ev))
	})
	defer st.Store.UnregisterEventHook(hookID)

	// Handshake: the hook is live, so tell the client. SubscribeEvents
	// blocks on this frame — a caller that dispatches work right after
	// subscribing can never race the registration above and miss the
	// run's terminal event.
	ack := rpc.Response{Kind: rpc.KindSubscribed}
	stampIdentity(&ack)
	if err := json.NewEncoder(conn).Encode(&ack); err != nil {
		return
	}

	// One reusable frame buffer per subscription: batches encode into
	// it and land on the conn in a single write. json.Encoder reuses
	// its internal scratch across Encode calls, so steady-state per-
	// event encoding allocates nothing.
	buf := new(bytes.Buffer)
	enc := json.NewEncoder(buf)

	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-ch:
			buf.Reset()
			encodeEventBatch(enc, ev, ch)
			if _, err := conn.Write(buf.Bytes()); err != nil {
				return
			}
		}
	}
}

// offerNewest queues env without ever blocking the event writer: on a
// full buffer it drops the oldest queued envelope and retries, so the
// newest event always lands.
func offerNewest(ch chan rpc.EventEnvelope, env rpc.EventEnvelope) {
	for {
		select {
		case ch <- env:
			return
		default:
		}
		select {
		case <-ch:
		default:
		}
	}
}

// encodeEventBatch frames `first` plus every envelope already queued
// on ch into enc (bound to the caller's reusable buffer) as newline-
// delimited KindEvent responses. Non-blocking drains only — an idle
// stream returns after one frame. The caller resets the buffer between
// batches, so per-event cost is a buffered encode with no fresh
// output allocation.
func encodeEventBatch(enc *json.Encoder, first rpc.EventEnvelope, ch <-chan rpc.EventEnvelope) {
	ev := first
	for {
		resp := rpc.Response{Kind: rpc.KindEvent, Event: &ev}
		if err := enc.Encode(&resp); err != nil {
			// json.Encoder into a bytes.Buffer cannot fail on this
			// concrete type; stop rather than desync the frame stream.
			return
		}
		if len(ch) == 0 {
			return
		}
		select {
		case ev = <-ch:
		default:
			return
		}
	}
}

// resolveSubscribeIDs resolves the repo/worktree path filters to ids
// once before the hot path, so every WriteEvent doesn't re-look-up.
func resolveSubscribeIDs(ctx context.Context, st *State, args rpc.EventSubscribeArgs) (repoID, worktreeID int64, err error) {
	if args.RepoPath != "" {
		repoID, err = st.Store.LookupRepoID(ctx, args.RepoPath)
		if err != nil {
			return 0, 0, fmt.Errorf("resolve the subscription's repo %s: %w", args.RepoPath, err)
		}
		if repoID == 0 {
			return 0, 0, fmt.Errorf("subscribe to repo %s: not registered", args.RepoPath)
		}
	}
	if args.WorktreePath != "" {
		row, err := st.Store.LookupActiveWorktreeByPath(ctx, args.WorktreePath)
		if err != nil {
			return 0, 0, fmt.Errorf("resolve the subscription's worktree %s: %w", args.WorktreePath, err)
		}
		if row.ID == 0 {
			return 0, 0, fmt.Errorf("subscribe to worktree %s: not registered", args.WorktreePath)
		}
		worktreeID = row.ID
	}
	return repoID, worktreeID, nil
}

// buildSubscribeFilter closes over the resolved args + ids and returns
// the per-event predicate. Extracted from streamEvents to keep the
// outer function under the cyclomatic-complexity budget.
func buildSubscribeFilter(args rpc.EventSubscribeArgs, repoID, worktreeID int64) func(store.Event) bool {
	// Match SQLite LIKE semantics for PayloadLike: wrap a bare needle in
	// `%…%` so callers can pass either an LIKE-style pattern (`%key%`)
	// or a plain substring. Mirrors store.EventFilter.PayloadLike's
	// behaviour so push and poll mode produce identical results.
	payloadNeedle := args.PayloadLike
	if payloadNeedle != "" && !strings.ContainsAny(payloadNeedle, "%_") {
		payloadNeedle = "%" + payloadNeedle + "%"
	}
	return func(ev store.Event) bool {
		if repoID != 0 && (!ev.RepoID.Valid || ev.RepoID.Int64 != repoID) {
			return false
		}
		if worktreeID != 0 && (!ev.WorktreeID.Valid || ev.WorktreeID.Int64 != worktreeID) {
			return false
		}
		if len(args.Levels) > 0 && !containsCI(args.Levels, ev.Level) {
			return false
		}
		if len(args.EventTypes) > 0 && !containsCI(args.EventTypes, ev.EventType) {
			return false
		}
		if len(args.Phases) > 0 && !containsCI(args.Phases, ev.Phase) {
			return false
		}
		if payloadNeedle != "" && !payloadLikeMatch(ev.PayloadJSON, payloadNeedle) {
			return false
		}
		if args.RunID != "" && !payloadHasRunID(ev.PayloadJSON, args.RunID) {
			return false
		}
		return true
	}
}

// payloadLikeMatch implements the subset of SQL LIKE semantics that
// store.EventFilter.PayloadLike uses: `%` matches any run, `_` matches
// one char. Sufficient for matching against payload_json substrings;
// the daemon never sees user-controlled LIKE patterns outside this
// path so a hand-rolled matcher beats spinning up a regex.
func payloadLikeMatch(payload, pattern string) bool {
	return likeMatch(payload, pattern)
}

// likeMatch is the iterative LIKE matcher. Greedy on `%`, falling
// back via a recorded-start index — the standard trick that gives
// O(n*m) worst case for the rare nested-wildcard pattern without
// recursion overhead.
func likeMatch(s, p string) bool {
	si, pi := 0, 0
	starPi, matchSi := -1, 0
	for si < len(s) {
		switch {
		case pi < len(p) && p[pi] == '%':
			starPi = pi
			matchSi = si
			pi++
		case pi < len(p) && (p[pi] == '_' || p[pi] == s[si]):
			si++
			pi++
		case starPi != -1:
			pi = starPi + 1
			matchSi++
			si = matchSi
		default:
			return false
		}
	}
	for pi < len(p) && p[pi] == '%' {
		pi++
	}
	return pi == len(p)
}

// containsCI reports whether needle is in haystack, case-insensitive.
// Cheap because the filter slices are typically 1-3 entries.
func containsCI(haystack []string, needle string) bool {
	for _, h := range haystack {
		if strings.EqualFold(h, needle) {
			return true
		}
	}
	return false
}

// payloadHasRunID reports whether the payload_json string carries
// `"run_id":"<id>"`. Substring check is good enough — run_ids are
// 8-char hex so collisions with other fields are vanishingly rare.
func payloadHasRunID(payload, runID string) bool {
	return strings.Contains(payload, `"run_id":"`+runID+`"`)
}

// toEnvelope flattens a store.Event onto the wire EventEnvelope shape.
func toEnvelope(ev store.Event) rpc.EventEnvelope {
	out := rpc.EventEnvelope{
		ID:          ev.ID,
		Ts:          ev.Ts,
		Level:       ev.Level,
		EventType:   ev.EventType,
		Phase:       ev.Phase,
		Message:     ev.Message,
		PayloadJSON: ev.PayloadJSON,
	}
	if ev.RepoID.Valid {
		out.RepoID = ev.RepoID.Int64
	}
	if ev.WorktreeID.Valid {
		out.WorktreeID = ev.WorktreeID.Int64
	}
	if ev.DurationMs.Valid {
		out.DurationMs = ev.DurationMs.Int64
	}
	return out
}

// handleDaemonState assembles a rich runtime view of the daemon's
// in-memory state — watcher set, in-flight finalize/teardown work,
// per-repo sync backoff timers. Used by MCP's daemon_state tool so an
// agent can reason about "is the daemon already busy with X?" without
// reading event logs.
func handleDaemonState(st *State) rpc.Response {
	now := time.Now()
	watchers := st.ListWatchers()
	repos := make([]rpc.WatcherSummary, len(watchers))
	for i, w := range watchers {
		repos[i] = rpc.WatcherSummary{Repo: w.Repo, WorktreeCount: w.WorktreeCount}
	}
	finalizes := st.SnapshotInFlightFinalizes()
	inFlightFinalizes := make([]rpc.InFlightWork, 0, len(finalizes))
	for p, startedAt := range finalizes {
		inFlightFinalizes = append(inFlightFinalizes, rpc.InFlightWork{
			WorktreePath:  p,
			StartedAtUnix: startedAt.Unix(),
			AgeSeconds:    int64(now.Sub(startedAt).Seconds()),
		})
	}
	backoffs := st.SnapshotSyncBackoffs()
	backoffList := make([]rpc.SyncBackoffEntry, 0, len(backoffs))
	for repo, e := range backoffs {
		backoffList = append(backoffList, rpc.SyncBackoffEntry{
			RepoPath:       repo,
			ConsecFailures: e.Failures,
			NextRetryUnix:  e.NextRetryUnix,
		})
	}
	return rpc.Response{
		Kind: rpc.KindDaemonState,
		State: &rpc.DaemonStateSnapshot{
			WatcherCount:      st.WatcherCount(),
			Watchers:          repos,
			WorktreeWatchers:  st.ListWtWatcherPaths(),
			LifecycleWatchers: st.ListLifecycleWatcherPaths(),
			InFlightFinalizes: inFlightFinalizes,
			InFlightTeardowns: st.SnapshotInFlightTeardowns(),
			SyncBackoffs:      backoffList,
			SyncLastSkips:     st.SnapshotSyncLastSkips(),
			Services:          st.services.runningCounts(),
		},
	}
}

func rpcServiceStatuses(statuses []services.Status) []rpc.ServiceStatus {
	out := make([]rpc.ServiceStatus, len(statuses))
	for i, s := range statuses {
		row := rpc.ServiceStatus{
			Worktree:     s.Worktree,
			Slug:         s.Slug,
			Name:         s.Name,
			State:        string(s.State),
			Port:         s.PublicPort,
			InternalPort: s.InternalPort,
			PID:          s.PID,
			Conns:        s.Conns,
			With:         s.Anchor,
			Error:        s.Error,
			LogPath:      s.LogPath,
		}
		if !s.StartedAt.IsZero() {
			row.StartedAtMs = s.StartedAt.UnixMilli()
		}
		if !s.IdleAt.IsZero() {
			row.IdleAtMs = s.IdleAt.UnixMilli()
		}
		out[i] = row
	}
	return out
}

func handleServiceList(ctx context.Context, st *State, req rpc.Request) rpc.Response {
	args := rpc.ServiceListArgs{}
	if req.ServiceList != nil {
		args = *req.ServiceList
	}
	statuses, err := st.services.list(ctx, args.RepoPath, args.WorktreePath)
	if err != nil {
		return rpc.ErrorResponse(fmt.Errorf("service_list: %w", err))
	}
	return rpc.Response{Kind: rpc.KindServices, Services: rpcServiceStatuses(statuses)}
}

func handleServiceAction(ctx context.Context, st *State, req rpc.Request) rpc.Response {
	var (
		args   *rpc.ServiceArgs
		label  string
		action func(context.Context, string, []string) ([]services.Status, error)
	)
	switch req.Method {
	case rpc.MethodServiceUp:
		args, label, action = req.ServiceUp, "service_up", st.services.up
	case rpc.MethodServiceDown:
		args, label, action = req.ServiceDown, "service_down", st.services.down
	case rpc.MethodServiceRestart:
		args, label, action = req.ServiceRestart, "service_restart", st.services.restart
	default:
		return rpc.ErrorResponse(fmt.Errorf("unsupported service action %q", req.Method))
	}
	if args == nil {
		return rpc.ErrorResponse(fmt.Errorf("%s: missing args", label))
	}
	if args.WorktreePath == "" {
		return rpc.ErrorResponse(fmt.Errorf("%s: empty worktree_path", label))
	}
	statuses, err := action(ctx, args.WorktreePath, args.Names)
	if err != nil {
		return rpc.ErrorResponse(fmt.Errorf("%s: %w", label, err))
	}
	return rpc.Response{Kind: rpc.KindServices, Services: rpcServiceStatuses(statuses)}
}

// handleSyncStatus returns a snapshot of per-repo sync state.
func handleSyncStatus(ctx context.Context, st *State, req rpc.Request) rpc.Response {
	filter := ""
	if req.SyncStatus != nil {
		filter = req.SyncStatus.RepoPath
	}
	statuses, err := SyncStatusSnapshot(ctx, st, filter)
	if err != nil {
		return rpc.ErrorResponse(err)
	}
	return rpc.Response{
		Kind:        rpc.KindSyncStatus,
		SyncedRepos: statuses,
	}
}

// listWorktreePaths returns the active worktree paths for a repo,
// either filtered by repoPath (when supplied) or every active one.
// Reads directly from SQLite — the daemon's source of truth for the
// worktree registry.
func listWorktreePaths(ctx context.Context, st *State, repoPath string) ([]string, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if repoPath == "" {
		rows, err = st.Store.DB.QueryContext(ctx,
			`SELECT path FROM worktrees WHERE deleted_at IS NULL ORDER BY id`)
	} else {
		rows, err = st.Store.DB.QueryContext(ctx, `
			SELECT w.path FROM worktrees w
			JOIN repos r ON r.id = w.repo_id
			WHERE w.deleted_at IS NULL AND r.path = ? COLLATE NOCASE
			ORDER BY w.id`, repoPath)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ResumeRepoWatcher is the public boot-time entrypoint; daemon main
// loops over `ListRepoPaths` and calls this. Delegates to the same
// path config reload uses.
func ResumeRepoWatcher(ctx context.Context, st *State, repoPath string) error {
	return startRepoWatcher(ctx, st, repoPath)
}

// StartWorktreeWatcher starts the watchers of one live worktree: its
// HEAD watcher, and its inputs watcher when it is set up. No-op for
// the watchers already registered.
func StartWorktreeWatcher(ctx context.Context, st *State, repoPath, wtPath string) error {
	if err := startHeadWatcher(ctx, st, repoPath, wtPath); err != nil {
		return err
	}
	setUp, err := st.Store.WorktreeAtPathSetUp(ctx, repoPath, wtPath)
	if err != nil || !setUp {
		return err
	}
	return startInputsWatcher(ctx, st, repoPath, wtPath)
}

// StartWorktreeWatchers starts the watchers and private servers of
// every worktree in wts whose checkout exists, eight at a time since
// each inputs watcher walks its directories: the HEAD watcher and the
// private servers of each, then the inputs watcher of the set-up ones.
// Which ones are set up is read in one
// query once every HEAD watcher is registered, so a setup that lands
// meanwhile either is in that read or finds the HEAD watcher to attach
// its own inputs watcher to. A worktree whose watcher fails to start
// is logged and skipped; the error is the failed read of the setup
// state, which leaves every inputs watcher unstarted.
func StartWorktreeWatchers(ctx context.Context, st *State, wts []store.ActiveWorktree) error {
	live := make([]store.ActiveWorktree, 0, len(wts))
	for _, w := range wts {
		if _, err := os.Stat(w.WorktreePath); err != nil {
			slog.Warn("worktree watchers not started (checkout missing)", "wt", w.WorktreePath, "err", err)
			continue
		}
		live = append(live, w)
	}
	forEachWorktree(ctx, live, func(ctx context.Context, w store.ActiveWorktree) {
		if err := startHeadWatcher(ctx, st, w.RepoPath, w.WorktreePath); err != nil {
			slog.Warn("start HEAD watcher", "wt", w.WorktreePath, "err", err)
		}
		if err := st.reconcilePrivateServers(ctx, w); err != nil {
			slog.Warn("start private servers", "wt", w.WorktreePath, "err", err)
		}
	})
	ids := make([]int64, len(live))
	for i, w := range live {
		ids[i] = w.ID
	}
	dormant, err := st.Store.DormantWorktrees(ctx, ids)
	if err != nil {
		return fmt.Errorf("start the inputs watchers of %d worktrees: %w", len(live), err)
	}
	setUp := slices.DeleteFunc(live, func(w store.ActiveWorktree) bool {
		_, isDormant := dormant[w.ID]
		return isDormant
	})
	forEachWorktree(ctx, setUp, func(ctx context.Context, w store.ActiveWorktree) {
		if err := startInputsWatcher(ctx, st, w.RepoPath, w.WorktreePath); err != nil {
			slog.Warn("start inputs watcher", "wt", w.WorktreePath, "err", err)
		}
	})
	return nil
}

// reconcilePrivateServers makes the private servers of w match its
// config.
func (st *State) reconcilePrivateServers(ctx context.Context, w store.ActiveWorktree) error {
	cfg, err := resolve.LoadResolvedForWorktree(w.RepoPath, w.WorktreePath)
	if err != nil {
		return err
	}
	row, err := st.Store.ActiveWorktreeByID(ctx, w.ID)
	if err != nil {
		return err
	}
	if row.ID == 0 {
		return nil
	}
	st.privateServers.reconcile(ctx, privateWorktree{
		repoPath: w.RepoPath, wtPath: w.WorktreePath, repoID: row.RepoID, wtID: row.ID, isMain: row.IsMain,
	}, &cfg)
	return nil
}

func forEachWorktree(ctx context.Context, wts []store.ActiveWorktree, fn func(context.Context, store.ActiveWorktree)) {
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(8)
	for _, w := range wts {
		g.Go(func() error {
			fn(gctx, w)
			return nil
		})
	}
	_ = g.Wait()
}

// startRepoWatcher attaches the per-repo background services that
// don't live per-worktree: the config reloader subscription and the
// lifecycle watcher (which observes `git worktree add/remove` events
// fired outside the treeman CLI). Filesystem-event watching lives
// per-worktree in `startHeadWatcher` and `startInputsWatcher` because
// migrations and dumps follow each worktree's branch checkout.
//
// Runs until the WatcherEntry's cancel is invoked or the daemon
// shuts down. State tracking lets `watcher_list` / `status` report
// the running set.
func startRepoWatcher(ctx context.Context, st *State, repoPath string) error {
	if repoPath == "" {
		return errors.New("watcher_start: empty repo_path")
	}
	if _, err := resolve.LoadResolved(repoPath); err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	repoID, err := st.Store.EnsureRepo(ctx, repoPath, filepath.Base(repoPath))
	if err != nil {
		return fmt.Errorf("ensure repo: %w", err)
	}
	// Subscribe the config reloader to this repo's YAML files so a
	// live edit will trigger a watcher restart for this repo.
	st.ConfigReloader.AddRepo(repoPath)

	_, cancel := context.WithCancel(st.BgCtx)
	entry := &WatcherEntry{
		RepoPath:      repoPath,
		WorktreeCount: 0,
		Cancel:        cancel,
	}
	st.RegisterWatcher(repoPath, entry)

	// Lifecycle watcher: always on. Worktree add/remove events outside
	// of the treeman CLI need the daemon to react regardless of any
	// opt-in toggle.
	if err := EnsureLifecycleWatcher(ctx, st, repoID, repoPath); err != nil {
		slog.Warn("lifecycle watcher start failed", "repo", repoPath, "err", err)
	}

	slog.Info("repo watcher started", "repo", repoPath)
	return nil
}

// startHeadWatcher spawns the HEAD watcher every worktree has: it
// tails the worktree's git dir and re-runs finalize when the user
// switches branches inside it, so patches re-evaluate against the new
// branch's slug and a set-up worktree's prepare picks up new
// migrations or a new dump. It also runs the patched-index hook.
//
// Idempotent: a second call for the same wtPath is a no-op.
func startHeadWatcher(ctx context.Context, st *State, repoPath, wtPath string) error {
	if wtPath == "" {
		return errors.New("watcher_start: empty worktree_path")
	}
	if st.HasWtWatcher(wtPath) {
		return nil
	}
	// A teardown in flight will rm -rf this checkout shortly; starting
	// a watcher now just feeds REMOVE events that re-spawn
	// FinalizeWorktree against a dying tree.
	if st.IsTeardownInFlight(wtPath) {
		return nil
	}
	cfg, err := resolve.LoadResolvedForWorktree(repoPath, wtPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	repoID, err := st.Store.EnsureRepo(ctx, repoPath, filepath.Base(repoPath))
	if err != nil {
		return fmt.Errorf("ensure repo: %w", err)
	}

	// 100ms debounce is plenty: git rewrites HEAD atomically (tmp
	// file + rename = one fsnotify event), so we only need to coalesce
	// against the rare ref-pack race. A tight window means `git
	// checkout` → prefetch starts within ~100ms instead of ~500ms
	// perceived latency.
	hw, err := NewHeadWatcher(wtPath, 100*time.Millisecond, func(_ context.Context, newRef string) {
		rid := run_id.New()
		evCtx := run_id.With(st.BgCtx, rid)
		_ = st.Store.WriteEvent(evCtx, store.LevelInfo, store.EvtWatchHead,
			"HEAD → "+newRef,
			repoID, 0, "", 0, map[string]string{
				"wt":  wtPath,
				"ref": newRef,
			})
		env, ok := inheritedEnvOrSkip(evCtx, st, repoID, wtPath, "HEAD-triggered finalize")
		if !ok {
			return
		}
		safeGo(lblHeadFinalize, wtPath, func() {
			if err := FinalizeWorktreeForHead(run_id.With(st.BgCtx, rid), st, repoPath, wtPath, env); err != nil {
				slog.Warn("head-triggered finalize", "wt", wtPath, "err", err)
			}
		})
		// Sync the new branch against upstream — switching to a
		// stale branch otherwise leaves it stale until the next
		// auto-fetch tick (up to 15 min). Respects per-repo opt-out
		// the same way the periodic sweep does.
		safeGo(lblHeadSync, wtPath, func() {
			cfg, err := resolve.LoadResolved(repoPath)
			if err != nil || !cfg.AutoFetch.IsEnabled() {
				return
			}
			_ = SyncWorktree(run_id.With(st.BgCtx, rid), st, repoID, wtPath, cfg.AutoFetch.ResolvedMode())
		})
	}, patchedIndexHook(wtPath, repoPath, &cfg))
	if err != nil {
		return fmt.Errorf("head watcher init: %w", err)
	}
	wctx, cancel := context.WithCancel(st.BgCtx)
	st.RegisterWtWatcher(wtPath, &WatcherEntry{
		RepoPath: repoPath,
		Cancel: func() {
			// Cancel the context first so a running callback sees
			// ctx.Done() before the watcher closes its channels.
			cancel()
			hw.Stop()
		},
	})
	safeGo(lblWatcherHead, wtPath, func() {
		if err := hw.Start(wctx); err != nil {
			slog.Warn("head watcher exit", "wt", wtPath, "err", err)
		}
	})
	slog.Info("worktree HEAD watcher started", "repo", repoPath, "wt", wtPath)
	return nil
}

// startInputsWatcher adds the fsnotify watcher over every database's
// inputs to the registered HEAD watcher of wtPath. Only a set-up
// worktree runs it: its directories are what the daemon's inotify
// watches mostly go to, and a dormant worktree ignores input changes
// anyway. Without a HEAD watcher (a teardown is in flight) or without
// any declared input there is nothing to start.
//
// Idempotent: a second call for the same wtPath is a no-op.
func startInputsWatcher(ctx context.Context, st *State, repoPath, wtPath string) error {
	if !st.HasWtWatcher(wtPath) || st.HasInputsWatcher(wtPath) || st.IsTeardownInFlight(wtPath) {
		return nil
	}
	cfg, err := resolve.LoadResolvedForWorktree(repoPath, wtPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	paths := aggregateWatches(&cfg)
	if len(paths) == 0 {
		return nil
	}
	repoID, err := st.Store.EnsureRepo(ctx, repoPath, filepath.Base(repoPath))
	if err != nil {
		return fmt.Errorf("ensure repo: %w", err)
	}
	w, err := watcher.New(wtPath, paths, cfg.DebounceMs, makeWtFSDispatcher(st, repoPath, repoID, wtPath))
	if err != nil {
		return fmt.Errorf("fsnotify watcher init: %w", err)
	}
	wctx, cancel := context.WithCancel(st.BgCtx)
	stop := func() {
		cancel()
		w.Stop()
	}
	if !st.attachInputsWatcher(wtPath, stop) {
		stop()
		return nil
	}
	safeGo(lblWatcherFS, wtPath, func() {
		if err := w.Start(wctx); err != nil {
			slog.Warn("fsnotify watcher exit", "wt", wtPath, "err", err)
		}
	})
	slog.Info("worktree inputs watcher started", "repo", repoPath, "wt", wtPath)
	return nil
}

func patchedIndexHook(wtPath, repoPath string, cfg *config.Config) func(context.Context) {
	rules := cfg.PatchRules()
	if wtPath == repoPath || len(rules) == 0 {
		return nil
	}
	files := make([]string, 0, len(rules))
	for _, p := range rules {
		files = append(files, p.File)
	}
	return func(ctx context.Context) {
		if err := patcher.DetachIndexStat(ctx, wtPath, files); err != nil {
			slog.Warn("detach patched files from the index stat data", "wt", wtPath, "err", err)
		}
	}
}

// aggregateWatches walks every `stores.<id>.inputs[]` block, in
// StoreIDs order, and returns the flat list of paths the fsnotify
// driver subscribes to. Each entry is tagged with its store id so the
// dispatcher can route the event back to its owning store. The optional
// `label:` on each input passes through for filtered hook dispatch.
func aggregateWatches(cfg *config.Config) []config.WatcherPath {
	total := 0
	for _, s := range cfg.Stores {
		total += len(s.Inputs)
	}
	out := make([]config.WatcherPath, 0, total)
	for _, id := range cfg.StoreIDs() {
		for _, in := range cfg.Stores[id].Inputs {
			out = append(out, config.WatcherPath{
				Glob:  in.Glob,
				Label: in.Label,
				Store: id,
			})
		}
	}
	return out
}

// makeWtFSDispatcher builds a watcher.Dispatcher bound to a single
// worktree. Each event re-runs finalize once per store whose inputs
// matched, scoped to that store. File-change actions fire once per
// path, with the first matching store's context. The cache-hit /
// cold-build decision is derived purely from the input fingerprint —
// no force-rebuild override.
func makeWtFSDispatcher(st *State, repoPath string, repoID int64, wtPath string) watcher.Dispatcher {
	return func(ctx context.Context, ev watcher.Event) error {
		// Drop events while a teardown is in flight — finalising a
		// worktree the user just asked to delete is a feedback loop
		// (DB writes against a dying tree, watcher re-registration,
		// etc.).
		if st.IsTeardownInFlight(wtPath) {
			return nil
		}
		// One run_id covers the watch:input event + the actions and
		// finalize fan-out that descend from it. The two safeGos use
		// st.BgCtx (so they outlive the dispatcher), so we explicitly
		// re-attach the id there too.
		rid := run_id.New()
		evCtx := run_id.With(ctx, rid)
		ids := make([]string, len(ev.Matches))
		for i, m := range ev.Matches {
			ids[i] = m.Store
		}
		first := ev.Matches[0]
		_ = st.Store.WriteEvent(evCtx, store.LevelInfo, store.EvtWatchInput,
			fmt.Sprintf("%s (store=%s label=%s)", ev.Path, strings.Join(ids, ","), first.Label),
			repoID, 0, "", 0, map[string]string{
				"path":  ev.Path,
				"store": strings.Join(ids, ","),
				"label": first.Label,
				"wt":    wtPath,
			})
		env, ok := inheritedEnvOrSkip(evCtx, st, repoID, wtPath, "watch re-prepare")
		if !ok {
			return nil
		}
		// Fire the change actions in parallel with the
		// re-prep — both react to the same event independently.
		safeGo(lblWatchActions, wtPath, func() {
			fireOnFileChange(run_id.With(st.BgCtx, rid), st, repoPath, wtPath, first.Store, ev.Path, first.Label, env)
		})
		safeGo(lblWatchFinalize, wtPath, func() {
			for _, m := range ev.Matches {
				if err := FinalizeWorktreeForWatch(run_id.With(st.BgCtx, rid), st, repoPath, wtPath, m.Store, env); err != nil {
					slog.Warn("watcher-triggered finalize", "wt", wtPath, "store", m.Store, "err", err)
				}
			}
		})
		return nil
	}
}

// fireOnFileChange runs the global `hooks.change` actions,
// filtered by the watch event's label. Actions with an empty
// `match:` fire for any watch event (any engine, any label);
// actions with `match: <label>` only fire when the event's label
// matches.
//
// The subprocess receives watch context as env vars so user scripts
// can branch on the trigger details: TREEMAN_WATCH_PATH,
// TREEMAN_WATCH_LABEL, TREEMAN_WATCH_ENGINE, TREEMAN_WATCH_DB_NAME.
//
// Main-wt aware: worktree.ResolveIdentity must run BEFORE we read the
// owning store's name, otherwise the store's `main` name wouldn't be
// in cfg yet and TREEMAN_WATCH_DB_NAME would resolve to the linked-wt
// name's rendering. Same call also forces slug.ForMain + EnsureMainWorktree
// for the repo-root path so $TREEMAN_SLUG matches the finalize path
// and the main row's slug column isn't overwritten with a path hash.
func fireOnFileChange(
	ctx context.Context,
	st *State,
	repoPath, wtPath string,
	storeID string,
	eventPath, label string,
	inheritedEnv map[string]string,
) {
	cfg, err := resolve.LoadResolvedForWorktree(repoPath, wtPath)
	if err != nil {
		slog.Warn("change: load config", "wt", wtPath, "err", err)
		return
	}
	matched := cfg
	matched.Hooks.OnChange = make([]config.FilteredAction, 0, len(cfg.Hooks.OnChange))
	for _, fa := range cfg.Hooks.OnChange {
		if fa.Matches(label) {
			matched.Hooks.OnChange = append(matched.Hooks.OnChange, fa)
		}
	}
	if len(matched.Hooks.OnChange) == 0 {
		return
	}
	repoID, err := st.Store.EnsureRepo(ctx, repoPath, filepath.Base(repoPath))
	if err != nil {
		slog.Warn("change: ensure repo", "wt", wtPath, "repo", repoPath, "err", err)
		return
	}
	id, err := worktree.ResolveIdentity(ctx, st.Store, &cfg, repoPath, wtPath, detectBranch(wtPath), repoID)
	if err != nil {
		slog.Warn("change: resolve identity", "wt", wtPath, "err", err)
		return
	}
	sl := id.Slug
	// Resolve the owning store's engine + rendered name so the hook
	// can branch on engine without re-parsing config. worktree.ResolveIdentity
	// already applied Config.ForMain for the main worktree.
	d, ok := cfg.Stores[storeID]
	if !ok {
		slog.Warn("change: the reloaded config no longer declares the store", "wt", wtPath, "store", storeID)
		return
	}
	dbName, err := template.Render(d.Name, template.FromSlug(sl, cfg.RedisDBRange()))
	if err != nil {
		slog.Warn("change: render the store name for TREEMAN_WATCH_DB_NAME",
			"wt", wtPath, "store", storeID, "template", d.Name, "err", err)
		return
	}
	engine := d.Engine
	// Layer the watch-context env on top of the user's cached env.
	env := make(map[string]string, len(inheritedEnv)+4)
	maps.Copy(env, inheritedEnv)
	env["TREEMAN_WATCH_PATH"] = eventPath
	env["TREEMAN_WATCH_LABEL"] = label
	env["TREEMAN_WATCH_ENGINE"] = engine
	env["TREEMAN_WATCH_DB_NAME"] = dbName
	target := hookTarget{cfg: &matched, repoRoot: repoPath, wtRoot: wtPath, repoID: repoID, id: id}
	if err := runTriggerActions(ctx, st, hooks.Change, &matched, target, env); err != nil {
		slog.Warn("change: run actions", "wt", wtPath, "err", err)
	}
}

func inheritedEnvOrSkip(ctx context.Context, st *State, repoID int64, wtPath, run string) (map[string]string, bool) {
	env, err := st.Store.LoadInheritedEnvByPath(ctx, wtPath)
	if err == nil {
		return env, true
	}
	msg := fmt.Sprintf(
		"%s skipped for %s: load the environment captured at its last create/finalize: %v; run `treeman worktree setup` in it",
		run,
		wtPath,
		err,
	)
	slog.Error(msg)
	_ = st.Store.WriteEvent(ctx, store.LevelError, store.EvtWatchSkip, msg, repoID, 0, "", 0,
		map[string]string{"wt": wtPath, "error": err.Error()})
	return nil, false
}
