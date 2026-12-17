//go:build unix

package daemon

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/services"
	"github.com/stubbedev/treeman/internal/store"
)

func dormantServiceYAML(port uint16, body, setup string) string {
	return serviceConfigYAMLWithSetup(port, body, "on-use", fmt.Sprintf(`setup:
  deps:
    run: %q
stores:
  app:
    engine: sqlite
    name: data/{slug}.db
    migrate:
      run: 'test -f setup-ran && mkdir -p data && touch "$TREEMAN_TARGET_DB"'
`, setup))
}

func dormantTwoServiceYAML(webPort, apiPort uint16, setup string) string {
	return fmt.Sprintf(`auto_fetch:
  enabled: false
worktrees:
  setup: on-use
ports:
  web:
    range: [%d, %d]
  api:
    range: [%d, %d]
services:
  web:
    run: '%s'
    port: web
    idle: 1h
    ready: 10s
    stop: 1s
    env:
      SERVICE_BODY: "one"
  api:
    run: '%s'
    port: api
    idle: 1h
    ready: 10s
    stop: 1s
    env:
      SERVICE_BODY: "two"
setup:
  deps:
    run: %q
stores:
  app:
    engine: sqlite
    name: data/{slug}.db
    migrate:
      run: 'test -f setup-ran && mkdir -p data && touch "$TREEMAN_TARGET_DB"'
`, webPort, webPort, apiPort, apiPort, daemonServiceRun, daemonServiceRun, setup)
}

func setupRunCount(t *testing.T, wtPath string) int {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(wtPath, "setup-runs"))
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return len(strings.Fields(string(raw)))
}

func serviceEvents(t *testing.T, st *State, wtID int64, eventType string) []store.Event {
	t.Helper()
	st.Store.FlushEvents(t.Context())
	events, err := st.Store.QueryEvents(t.Context(), store.EventFilter{
		WorktreeID: wtID,
		EventTypes: []string{eventType},
	})
	if err != nil {
		t.Fatal(err)
	}
	return events
}

func serviceExpectClosed(t *testing.T, port uint16) {
	t.Helper()
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port)))
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	_, err = c.Read(make([]byte, 1))
	_ = c.Close()
	if err == nil {
		t.Fatal("the connection stayed open; want the failed setup to close it")
	}
}

func TestTheFirstConnectionToADormantWorktreeRunsItsSetup(t *testing.T) {
	requireGitAutofetch(t)
	port := serviceFreePort(t)
	st, repo, wt := newUnregisteredWorktreeWithConfig(t,
		dormantServiceYAML(port, "ready", "echo setup >> setup-runs && touch setup-ran"))
	cleanupDaemonServices(t, st)
	if err := FinalizeWorktree(t.Context(), st, repo, wt, serviceTestEnv(t), false); err != nil {
		t.Fatal(err)
	}
	row, err := st.Store.LookupActiveWorktreeByPath(t.Context(), wt)
	if err != nil {
		t.Fatal(err)
	}
	if row.ID == 0 {
		t.Fatal("finalize did not register the worktree")
	}
	assertWorktreeState(t, st, row.ID, store.StateDormant)
	if count := setupRunCount(t, wt); count != 0 {
		t.Fatalf("setup ran %d times before the first connection", count)
	}
	if got := serviceGetBody(t, port); got != "ready" {
		t.Fatalf("service body = %q", got)
	}
	if count := setupRunCount(t, wt); count != 1 {
		t.Fatalf("setup ran %d times; want once", count)
	}
	if _, err := os.Stat(filepath.Join(wt, "setup-ran")); err != nil {
		t.Fatalf("the setup hook did not run: %v", err)
	}
	setUp, err := st.Store.WorktreeSetUp(t.Context(), row.ID)
	if err != nil || !setUp {
		t.Fatalf("WorktreeSetUp = %v, %v; want true", setUp, err)
	}
	assertWorktreeState(t, st, row.ID, store.StateReady)
	if ends := serviceEvents(t, st, row.ID, store.EvtWorktreeCreateEnd); len(ends) != 1 {
		t.Fatalf("finalize end events = %d; want exactly one", len(ends))
	}
	starts := serviceEvents(t, st, row.ID, store.EvtServiceStart)
	if len(starts) != 1 || !strings.Contains(starts[0].PayloadJSON, `"setup":true`) {
		t.Fatalf("service:start events = %+v; want one with setup true", starts)
	}
}

func TestTwoConnectionsToALinkedDormantWorktreeRunOneSetup(t *testing.T) {
	requireGitAutofetch(t)
	webPort := serviceFreePort(t)
	apiPort := serviceFreePort(t)
	st, repo, wt := newUnregisteredWorktreeWithConfig(t,
		dormantTwoServiceYAML(webPort, apiPort, "echo setup >> setup-runs && touch setup-ran"))
	cleanupDaemonServices(t, st)
	if err := FinalizeWorktree(t.Context(), st, repo, wt, serviceTestEnv(t), false); err != nil {
		t.Fatal(err)
	}
	row, err := st.Store.LookupActiveWorktreeByPath(t.Context(), wt)
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		body string
		err  error
	}
	results := make(chan result, 2)
	for _, port := range []uint16{webPort, apiPort} {
		go func() {
			body, err := serviceFetchBody(port)
			results <- result{body: body, err: err}
		}()
	}
	got := map[string]bool{}
	for range 2 {
		r := <-results
		if r.err != nil {
			t.Fatal(r.err)
		}
		got[r.body] = true
	}
	if !got["one"] || !got["two"] {
		t.Fatalf("bodies = %v; want one and two", got)
	}
	if count := setupRunCount(t, wt); count != 1 {
		t.Fatalf("setup ran %d times; want once", count)
	}
	if ends := serviceEvents(t, st, row.ID, store.EvtWorktreeCreateEnd); len(ends) != 1 {
		t.Fatalf("finalize end events = %d; want exactly one", len(ends))
	}
}

func TestAFailedSetupClosesTheConnectionAndIsNotRetriedUntilFinalize(t *testing.T) {
	requireGitAutofetch(t)
	port := serviceFreePort(t)
	st, repo, wt := newUnregisteredWorktreeWithConfig(t,
		dormantServiceYAML(port, "never", "echo setup >> setup-runs; exit 5"))
	cleanupDaemonServices(t, st)
	if err := FinalizeWorktree(t.Context(), st, repo, wt, serviceTestEnv(t), false); err != nil {
		t.Fatal(err)
	}
	row, err := st.Store.LookupActiveWorktreeByPath(t.Context(), wt)
	if err != nil {
		t.Fatal(err)
	}
	serviceExpectClosed(t, port)
	waitService(t, "the setup error event", func() bool {
		return len(serviceEvents(t, st, row.ID, store.EvtServiceError)) == 1
	})
	errs := serviceEvents(t, st, row.ID, store.EvtServiceError)
	if !strings.Contains(errs[0].Message, "set up") || !strings.Contains(errs[0].Message, "setup") {
		t.Fatalf("service:error = %q; want the setup error", errs[0].Message)
	}
	assertWorktreeState(t, st, row.ID, store.StateError)
	if count := setupRunCount(t, wt); count != 1 {
		t.Fatalf("setup ran %d times; want once", count)
	}
	startsBefore := len(serviceEvents(t, st, row.ID, store.EvtWorktreeCreateStart))
	serviceExpectClosed(t, port)
	waitService(t, "the second service error event", func() bool {
		return len(serviceEvents(t, st, row.ID, store.EvtServiceError)) == 2
	})
	if count := setupRunCount(t, wt); count != 1 {
		t.Fatalf("the second connection ran setup again (%d runs); want 1", count)
	}
	if startsAfter := len(serviceEvents(t, st, row.ID, store.EvtWorktreeCreateStart)); startsAfter != startsBefore {
		t.Fatalf("the second connection started a finalize: %d -> %d", startsBefore, startsAfter)
	}
	assertWorktreeState(t, st, row.ID, store.StateError)
	writeRepoConfig(t, repo, dormantServiceYAML(port, "never", "echo setup >> setup-runs && touch setup-ran"))
	if err := SetUpWorktree(t.Context(), st, repo, wt, serviceTestEnv(t), false); err != nil {
		t.Fatal(err)
	}
	if got := serviceGetBody(t, port); got != "never" {
		t.Fatalf("service body after a successful finalize = %q", got)
	}
	if count := setupRunCount(t, wt); count != 2 {
		t.Fatalf("setup runs = %d; want the failed run and the finalize's run", count)
	}
}

func TestASetUpWorktreeStartsItsServiceWithoutAFinalize(t *testing.T) {
	requireGitAutofetch(t)
	port := serviceFreePort(t)
	st, repo, wt := newUnregisteredWorktreeWithConfig(t, serviceConfigYAML(port, "ready", ""))
	cleanupDaemonServices(t, st)
	if err := FinalizeWorktree(t.Context(), st, repo, wt, serviceTestEnv(t), false); err != nil {
		t.Fatal(err)
	}
	row, err := st.Store.LookupActiveWorktreeByPath(t.Context(), wt)
	if err != nil {
		t.Fatal(err)
	}
	startsBefore := len(serviceEvents(t, st, row.ID, store.EvtWorktreeCreateStart))
	endsBefore := len(serviceEvents(t, st, row.ID, store.EvtWorktreeCreateEnd))
	if got := serviceGetBody(t, port); got != "ready" {
		t.Fatalf("service body = %q", got)
	}
	if startsAfter := len(serviceEvents(t, st, row.ID, store.EvtWorktreeCreateStart)); startsAfter != startsBefore {
		t.Fatalf("starting the service ran a finalize: %d -> %d", startsBefore, startsAfter)
	}
	if endsAfter := len(serviceEvents(t, st, row.ID, store.EvtWorktreeCreateEnd)); endsAfter != endsBefore {
		t.Fatalf("starting the service completed a finalize: %d -> %d", endsBefore, endsAfter)
	}
	for _, ev := range serviceEvents(t, st, row.ID, store.EvtServiceStart) {
		if strings.Contains(ev.PayloadJSON, `"setup":true`) {
			t.Fatalf("service:start = %s; want no setup marker for a set-up worktree", ev.PayloadJSON)
		}
	}
}

func TestAServiceStartWaitsForAnInFlightFinalize(t *testing.T) {
	requireGitAutofetch(t)
	port := serviceFreePort(t)
	st, repo, wt := newUnregisteredWorktreeWithConfig(t,
		dormantServiceYAML(port, "ready", "echo setup >> setup-runs && touch setup-ran"))
	cleanupDaemonServices(t, st)
	if err := FinalizeWorktree(t.Context(), st, repo, wt, serviceTestEnv(t), false); err != nil {
		t.Fatal(err)
	}
	row, err := st.Store.LookupActiveWorktreeByPath(t.Context(), wt)
	if err != nil {
		t.Fatal(err)
	}
	if !st.MarkFinalizeInFlight(wt, nil) {
		t.Fatal("could not claim the finalize slot")
	}
	type result struct {
		body string
		err  error
	}
	finished := make(chan result, 1)
	go func() {
		body, err := serviceFetchBody(port)
		finished <- result{body: body, err: err}
	}()
	select {
	case r := <-finished:
		st.UnmarkFinalizeInFlight(wt)
		t.Fatalf("the connection returned while a finalize was in flight: body=%q err=%v", r.body, r.err)
	case <-time.After(200 * time.Millisecond):
	}
	if err := st.Store.MarkWorktreeSetUp(t.Context(), row.ID); err != nil {
		st.UnmarkFinalizeInFlight(wt)
		t.Fatal(err)
	}
	if err := st.Store.WriteEvent(t.Context(), store.LevelInfo, store.EvtWorktreeCreateEnd, "done",
		row.RepoID, row.ID, "", 0, nil); err != nil {
		st.UnmarkFinalizeInFlight(wt)
		t.Fatal(err)
	}
	st.UnmarkFinalizeInFlight(wt)
	r := <-finished
	if r.err != nil {
		t.Fatal(r.err)
	}
	if r.body != "ready" {
		t.Fatalf("service body = %q; want ready", r.body)
	}
	if count := setupRunCount(t, wt); count != 0 {
		t.Fatalf("the service ran setup itself (%d runs) instead of waiting for the finalize", count)
	}
}

func followerServiceYAML(port uint16) string {
	return fmt.Sprintf(`auto_fetch:
  enabled: false
ports:
  web:
    range: [%d, %d]
services:
  web:
    run: '%s'
    port: web
    idle: 1h
    ready: 10s
    stop: 1s
    env:
      SERVICE_BODY: "ready"
  worker:
    run: 'sleep 300'
    with: web
    stop: 1s
`, port, port, daemonServiceRun)
}

func TestASetupRestartsARunningPortlessFollowerWithoutWaitingForItself(t *testing.T) {
	requireGitAutofetch(t)
	port := serviceFreePort(t)
	st, repo, wt := newUnregisteredWorktreeWithConfig(t, followerServiceYAML(port))
	cleanupDaemonServices(t, st)
	if err := FinalizeWorktree(t.Context(), st, repo, wt, serviceTestEnv(t), false); err != nil {
		t.Fatal(err)
	}
	if got := serviceGetBody(t, port); got != "ready" {
		t.Fatalf("service body = %q", got)
	}
	waitService(t, "the follower to run with its anchor", func() bool {
		return serviceStatus(t, st, wt, "worker").State == services.StateRunning
	})
	before := serviceStatus(t, st, wt, "worker").PID
	finished := make(chan error, 1)
	go func() { finished <- SetUpWorktree(t.Context(), st, repo, wt, serviceTestEnv(t), false) }()
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the setup did not return: restarting its services waited for the setup itself to end")
	}
	waitService(t, "the follower to run again after the setup", func() bool {
		st := serviceStatus(t, st, wt, "worker")
		return st.State == services.StateRunning && st.PID != before
	})
}
