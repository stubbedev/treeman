package worktree

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/hooks"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/worktree_lock"
)

type recordSink struct {
	mu    sync.Mutex
	infos []string
}

func (s *recordSink) OK(string, ...any)   {}
func (s *recordSink) Warn(string, ...any) {}
func (s *recordSink) Info(f string, a ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.infos = append(s.infos, fmt.Sprintf(f, a...))
}

func (s *recordSink) saw(sub string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, l := range s.infos {
		if strings.Contains(l, sub) {
			return true
		}
	}
	return false
}

type finalizeFixture struct {
	st     *store.Store
	wt     string
	repoID int64
	wtID   int64
}

func newFinalizeFixture(t *testing.T) finalizeFixture {
	t.Helper()
	withoutDaemon(t)
	ctx := context.Background()
	t.Setenv("TREEMAN_DB_PATH", filepath.Join(t.TempDir(), "treeman.db"))
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "tm.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	wt := t.TempDir()
	if err := os.MkdirAll(filepath.Join(wt, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	repoID, err := st.EnsureRepo(ctx, wt, "repo")
	if err != nil {
		t.Fatal(err)
	}
	wtID, err := st.EnsureWorktree(ctx, repoID, wt, "wtslug", "develop")
	if err != nil {
		t.Fatal(err)
	}
	return finalizeFixture{st: st, wt: wt, repoID: repoID, wtID: wtID}
}

func (f finalizeFixture) run(ctx context.Context, cfg *config.Config, sink Sink) error {
	return f.finalize(ctx, cfg, false, sink)
}

func (f finalizeFixture) runSkippingPrepare(ctx context.Context, cfg *config.Config) error {
	return f.finalize(ctx, cfg, true, nil)
}

func (f finalizeFixture) finalize(ctx context.Context, cfg *config.Config, skipPrepare bool, sink Sink) error {
	return RunLocalFinalize(ctx, cfg, f.wt, f.wt, slug.Slug{Value: "wtslug", Source: slug.SourceTicket},
		true, f.st, f.repoID, f.wtID, nil, skipPrepare, sink)
}

// TestRunLocalFinalizeFailsOnPrepareError: a database that fails to
// prepare must fail `finalize --local` (non-zero exit) and skip the
// ready hooks, instead of reporting success over a stale
// database (#123).
func TestRunLocalFinalizeFailsOnPrepareError(t *testing.T) {
	f := newFinalizeFixture(t)
	after := filepath.Join(f.wt, "after.ran")
	cfg := &config.Config{
		Stores: map[string]config.StoreConfig{
			"sqlite": {Engine: "sqlite", Name: "data/fail_{slug}.db", Migrate: &config.Step{Run: "exit 1"}},
		},
		Hooks: config.HooksConfig{OnReady: []config.Action{{Run: []string{"touch " + after}}}},
	}
	err := f.run(context.Background(), cfg, nil)
	if err == nil || !strings.HasPrefix(err.Error(), "prepare: ") {
		t.Fatalf("err = %v, want the prepare failure", err)
	}
	if _, serr := os.Stat(after); serr == nil {
		t.Fatal("ready ran after a failed prepare")
	}
}

func (f finalizeFixture) latestStateEvent(t *testing.T) store.Event {
	t.Helper()
	evs, err := f.st.QueryEvents(context.Background(), store.EventFilter{
		WorktreeID: f.wtID, EventTypes: store.WorktreeStateEventTypes, Limit: 1,
	})
	if err != nil || len(evs) != 1 {
		t.Fatalf("latest state event: %v %v", evs, err)
	}
	return evs[0]
}

func TestRunLocalFinalizeSuccessClearsEarlierError(t *testing.T) {
	f := newFinalizeFixture(t)
	ctx := context.Background()
	if err := f.st.WriteEvent(ctx, store.LevelError, store.EvtWorktreeCreateError,
		"prepare: restore _tm_x: Unknown database", f.repoID, f.wtID, "", 0, nil); err != nil {
		t.Fatal(err)
	}
	if err := f.run(ctx, &config.Config{}, nil); err != nil {
		t.Fatal(err)
	}
	last := f.latestStateEvent(t)
	if state, _ := store.DeriveWorktreeState(last); state != store.StateReady || last.EventType != store.EvtWorktreeCreateEnd {
		t.Fatalf("a successful finalize --local must clear the error state, got %s %+v", state, last)
	}
}

func TestRunLocalFinalizeFailureRecordsErrorState(t *testing.T) {
	f := newFinalizeFixture(t)
	cfg := &config.Config{Stores: map[string]config.StoreConfig{
		"sqlite": {Engine: "sqlite", Name: "data/fail_{slug}.db", Migrate: &config.Step{Run: "exit 1"}},
	}}
	if err := f.run(context.Background(), cfg, nil); err == nil {
		t.Fatal("want the prepare failure")
	}
	if state, _ := store.DeriveWorktreeState(f.latestStateEvent(t)); state != store.StateError {
		t.Fatalf("a failed finalize --local must leave the error state, got %s", state)
	}
}

func TestRunLocalFinalizeAllocatesPortsBeforePatching(t *testing.T) {
	f := newFinalizeFixture(t)
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr, ok := l.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("listener addr %T is not TCP", l.Addr())
	}
	port := uint16(addr.Port) //nolint:gosec // a live listener port is always 0-65535
	_ = l.Close()
	if err := os.WriteFile(filepath.Join(f.wt, ".env"), []byte("WEBPACK_DEV_SERVER_PORT=0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Ports: map[string]config.PortSpec{"webpack": {Range: config.PortRange{Min: port, Max: port}}},
		Files: map[string]config.FileRule{
			".env": {Mode: config.FilePatch, Set: map[string]string{"WEBPACK_DEV_SERVER_PORT": "{port.webpack}"}},
		},
	}

	err = RunLocalFinalize(context.Background(), cfg, t.TempDir(), f.wt,
		slug.Slug{Value: "wtslug", Source: slug.SourceTicket}, false, f.st, f.repoID, f.wtID, nil, false, nil)
	if err != nil {
		t.Fatalf("finalize --local on an unallocated worktree: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(f.wt, ".env"))
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("WEBPACK_DEV_SERVER_PORT=%d", port); !strings.Contains(string(got), want) {
		t.Errorf(".env = %q, want %q", got, want)
	}
}

// TestRunLocalFinalizeWaitsForRunningFinalize: `finalize --local` issued
// while another process (the daemon's create tail) is finalizing the
// same worktree must queue behind it, not rebuild the databases
// alongside it (#123).
func TestRunLocalFinalizeWaitsForRunningFinalize(t *testing.T) {
	f := newFinalizeFixture(t)
	migrated := filepath.Join(f.wt, "migrated")
	dbFile := filepath.Join(f.wt, "data", "ok_wtslug.db")
	cfg := &config.Config{Stores: map[string]config.StoreConfig{
		"sqlite": {Engine: "sqlite", Name: "data/ok_{slug}.db", Migrate: &config.Step{Run: "touch " + dbFile + " " + migrated}},
	}}

	release, err := worktree_lock.Acquire(context.Background(), worktree_lock.Finalize, f.wt, nil)
	if err != nil {
		t.Fatal(err)
	}
	sink := &recordSink{}
	done := make(chan error, 1)
	go func() { done <- f.run(context.Background(), cfg, sink) }()

	deadline := time.Now().Add(5 * time.Second)
	for !sink.saw("still running; waiting") {
		if time.Now().After(deadline) {
			release()
			t.Fatal("finalize did not report waiting on the running finalize")
		}
		time.Sleep(20 * time.Millisecond)
	}
	select {
	case err := <-done:
		release()
		t.Fatalf("finalize finished while another finalize held the worktree: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if _, serr := os.Stat(migrated); serr == nil {
		t.Fatal("prepare ran while another finalize held the worktree")
	}

	release()
	if err := <-done; err != nil {
		t.Fatalf("finalize after the other run finished: %v", err)
	}
	if _, serr := os.Stat(migrated); serr != nil {
		t.Fatalf("prepare did not run once the lock was free: %v", serr)
	}
}

func TestRunLocalFinalizeFailsOnSetupStep(t *testing.T) {
	f := newFinalizeFixture(t)
	migrated := filepath.Join(f.wt, "migrated")
	dbFile := filepath.Join(f.wt, "data", "ok_wtslug.db")
	cfg := &config.Config{
		Stores: map[string]config.StoreConfig{
			"sqlite": {Engine: "sqlite", Name: "data/ok_{slug}.db", Migrate: &config.Step{Run: "touch " + dbFile + " " + migrated}},
		},
		Setup: map[string]config.SetupStep{
			"deps": {Action: config.Action{Run: []string{"exit 3"}}},
		},
	}
	err := f.run(context.Background(), cfg, nil)
	if err == nil || !strings.Contains(err.Error(), hooks.Setup.String()) {
		t.Fatalf("err = %v, want the setup hook failure", err)
	}
	if _, serr := os.Stat(migrated); serr == nil {
		t.Fatal("prepare ran after a failed setup hook")
	}
	last := f.latestStateEvent(t)
	if last.EventType != store.EvtWorktreeCreateError || last.Phase != store.PhaseSetup {
		t.Fatalf("latest state event = %+v, want %s in phase %s", last, store.EvtWorktreeCreateError, store.PhaseSetup)
	}
}

func TestRunLocalFinalizeRecordsAfterEnginesFailureWithoutPrepare(t *testing.T) {
	failing := config.HooksConfig{OnReady: []config.Action{{Run: []string{"exit 4"}}}}
	cases := []struct {
		name string
		run  func(finalizeFixture, *config.Config) error
		cfg  *config.Config
	}{
		{
			name: "no stores",
			run:  func(f finalizeFixture, cfg *config.Config) error { return f.run(context.Background(), cfg, nil) },
			cfg:  &config.Config{Hooks: failing},
		},
		{
			name: "skip prepare",
			run: func(f finalizeFixture, cfg *config.Config) error {
				return f.runSkippingPrepare(context.Background(), cfg)
			},
			cfg: &config.Config{
				Stores: map[string]config.StoreConfig{"sqlite": {Engine: "sqlite", Name: "data/ok_{slug}.db"}},
				Hooks:  failing,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFinalizeFixture(t)
			err := tc.run(f, tc.cfg)
			if err == nil || !strings.Contains(err.Error(), hooks.Ready.String()) {
				t.Fatalf("err = %v, want the ready hook failure", err)
			}
			last := f.latestStateEvent(t)
			if last.EventType != store.EvtWorktreeCreateError || last.Phase != store.FinalizeEngines.EventPhase() {
				t.Fatalf(
					"latest state event = %+v, want %s in phase %q",
					last,
					store.EvtWorktreeCreateError,
					store.FinalizeEngines.EventPhase(),
				)
			}
			if _, failed, err := f.st.SetupFailure(context.Background(), f.wtID); err != nil || failed {
				t.Fatalf("SetupFailure = (%v, %v), want no setup failure once the setup hooks finished", failed, err)
			}
		})
	}
}

func TestRunLocalFinalizeWarnsOnContinueOnErrorHook(t *testing.T) {
	f := newFinalizeFixture(t)
	const failing = "echo optional-step-broke >&2; exit 5"
	cfg := &config.Config{
		Hooks: config.HooksConfig{OnReady: []config.Action{{Run: []string{failing}, ContinueOnError: true}}},
	}
	if err := f.run(context.Background(), cfg, nil); err != nil {
		t.Fatalf("a continue_on_error hook failure must not fail the run: %v", err)
	}
	last := f.latestStateEvent(t)
	if last.EventType != store.EvtWorktreeCreateEnd || last.Level != store.LevelWarn {
		t.Fatalf("latest state event = %+v, want a warn-level %s", last, store.EvtWorktreeCreateEnd)
	}
	if !strings.Contains(last.Message, "non-fatal hook failure") || !strings.Contains(last.Message, failing) {
		t.Fatalf("end event does not name the failed hook: %q", last.Message)
	}
}

func TestRunLocalFinalizeRecordsMainWorktreePorts(t *testing.T) {
	withoutDaemon(t)
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "tm.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	repo := t.TempDir()
	repoID, err := st.EnsureRepo(ctx, repo, "repo")
	if err != nil {
		t.Fatal(err)
	}
	mainID, err := st.EnsureMainWorktree(ctx, repoID, repo, "main_repo", "main")
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Ports: map[string]config.PortSpec{
		"web": {Range: config.PortRange{Min: 8001, Max: 8100}, Main: 18000},
	}}
	if err := RunLocalFinalize(ctx, cfg, repo, repo, slug.Slug{Value: "main_repo"},
		true, st, repoID, mainID, nil, true, nil); err != nil {
		t.Fatal(err)
	}
	rows, err := st.LoadWorktreePorts(ctx, mainID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows["web"] != 18000 {
		t.Fatalf("main port rows = %v, want web=18000", rows)
	}
}

func TestForceSetUpLocalFinalizeRunsEveryStepAgain(t *testing.T) {
	f := newFinalizeFixture(t)
	ctx := context.Background()
	if err := os.WriteFile(filepath.Join(f.wt, "composer.lock"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Setup: map[string]config.SetupStep{
			"composer": {
				Action:  config.Action{Run: []string{"mkdir -p vendor && echo run >> runs.txt"}},
				Inputs:  []string{"composer.lock"},
				Outputs: []string{"vendor"},
			},
		},
	}
	run := func(force bool) error {
		fn := RunLocalFinalize
		if force {
			fn = ForceSetUpLocalFinalize
		}
		return fn(ctx, cfg, f.wt, f.wt, slug.Slug{Value: "wtslug", Source: slug.SourceTicket},
			true, f.st, f.repoID, f.wtID, nil, false, nil)
	}
	if err := run(false); err != nil {
		t.Fatal(err)
	}
	if err := run(false); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(f.wt, "runs.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if got := len(strings.Fields(string(body))); got != 1 {
		t.Fatalf("unchanged local finalize runs = %d, want 1", got)
	}
	if err := run(true); err != nil {
		t.Fatal(err)
	}
	body, err = os.ReadFile(filepath.Join(f.wt, "runs.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if got := len(strings.Fields(string(body))); got != 2 {
		t.Fatalf("forced local finalize runs = %d, want 2", got)
	}
}
