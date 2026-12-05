package daemon

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestPrepareCallSitesHoldWorktreeLock is a source invariant: every
// engine-prepare entry point in this package must run under the
// per-worktree prepare lock. Issue #28 was four independent callers
// (finalize pipeline, watcher re-prepare, `prepare` task, `db reset`)
// building the same source databases concurrently — one dump-loading
// while another created tables in the same DB and then migrated against
// a schema whose framework ledger was not written yet.
//
// A source scan rather than a behavioural test because reproducing the
// collision needs a live engine; what regresses in practice is a NEW
// call site added without the lock, which this catches at compile-test
// time.
func TestPrepareCallSitesHoldWorktreeLock(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		body, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		// Split on top-level func declarations so each chunk is one
		// function body (plus its doc comment).
		for fn := range strings.SplitSeq(string(body), "\nfunc ") {
			if !mentionsPrepare(fn) {
				continue
			}
			// Skip comment-only mentions: a chunk that names prepare.Run
			// but never calls it outside a comment line.
			if !callsPrepare(fn) {
				continue
			}
			found++
			if !strings.Contains(fn, "withWorktreePrepare") {
				name, _, _ := strings.Cut(fn, "(")
				t.Errorf("%s: func %s calls a prepare entry point without withWorktreePrepare — "+
					"concurrent builds would collide on the same source databases (issue #28)", f, name)
			}
		}
	}
	if found == 0 {
		t.Fatal("no prepare.Run call sites found — scan is broken, not clean")
	}
}

// prepareEntryPoints are the prepare calls that build or drop a
// worktree's databases.
var prepareEntryPoints = []string{
	"prepare.Run(",
	"prepare.RunFiltered(",
	"prepare.ResetAndReseed(",
	"prepare.ResetBranchScoped(",
	"prepare.SaveBranchScoped(",
}

func mentionsPrepare(s string) bool {
	return slices.ContainsFunc(prepareEntryPoints, func(call string) bool { return strings.Contains(s, call) })
}

// callsPrepare reports whether any non-comment line in the chunk calls a
// prepare entry point.
func callsPrepare(chunk string) bool {
	for line := range strings.SplitSeq(chunk, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "//") {
			continue
		}
		if mentionsPrepare(trimmed) {
			return true
		}
	}
	return false
}

// TestWorktreePrepareLockScope — the lock is per worktree: the same path
// serialises, two different paths don't.
func TestWorktreePrepareLockScope(t *testing.T) {
	st, cleanup := setup(t)
	defer cleanup()
	if got := st.worktreePrepareLock("/wt/a"); got != st.worktreePrepareLock("/wt/a") {
		t.Error("same worktree path returned two different mutexes")
	}
	if st.worktreePrepareLock("/wt/a") == st.worktreePrepareLock("/wt/b") {
		t.Error("different worktree paths share a mutex — parallel builds would serialise")
	}

	mu := st.worktreePrepareLock("/wt/a")
	mu.Lock()
	released := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		second := st.worktreePrepareLock("/wt/a")
		second.Lock()
		defer second.Unlock()
		close(released)
	})
	select {
	case <-released:
		t.Fatal("second Lock() on the same path succeeded while the first was held")
	case <-time.After(50 * time.Millisecond):
	}
	mu.Unlock()
	wg.Wait()
}

// A panic inside the critical section used to leave the mutex locked
// (the unlock was a plain statement after the call), blocking every
// later prepare of the worktree forever.
func TestWithWorktreePrepareReleasesOnPanic(t *testing.T) {
	st, cleanup := setup(t)
	defer cleanup()
	func() {
		defer func() { _ = recover() }()
		st.withWorktreePrepare("/wt/a", func() { panic("boom") })
	}()
	if !st.worktreePrepareLock("/wt/a").TryLock() {
		t.Fatal("prepare lock still held after a panic")
	}
	func() {
		defer func() { _ = recover() }()
		st.withRepoTeardown("/repo", func() { panic("boom") })
	}()
	if !st.repoTeardownLock("/repo").TryLock() {
		t.Fatal("teardown lock still held after a panic")
	}
}
