//go:build unix

package proc_group

import (
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

const testTimeout = 10 * time.Second

func start(t *testing.T, shell string) *Group {
	t.Helper()
	g, err := Start(Spec{Shell: shell, Dir: t.TempDir(), Env: os.Environ()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
		defer cancel()
		_ = g.Stop(ctx, 0)
	})
	return g
}

func stop(t *testing.T, g *Group, grace time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	if err := g.Stop(ctx, grace); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func waitForFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	for {
		if b, err := os.ReadFile(path); err == nil && len(b) > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never appeared", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestStopEndsEveryProcessInTheGroup(t *testing.T) {
	dir := t.TempDir()
	ready := dir + "/ready"
	g := start(t, "sleep 300 & sleep 300 & echo up > "+ready+"; wait")
	waitForFile(t, ready)
	if !Alive(g.PID()) {
		t.Fatal("group not alive after start")
	}
	stop(t, g, 5*time.Second)
	if Alive(g.PID()) {
		t.Fatal("a process of the group survived Stop")
	}
}

func TestStopKillsAGroupThatIgnoresTerm(t *testing.T) {
	dir := t.TempDir()
	ready := dir + "/ready"
	g := start(t, "trap '' TERM; sleep 300 & echo up > "+ready+"; wait; sleep 300")
	waitForFile(t, ready)
	began := time.Now()
	const grace = 200 * time.Millisecond
	stop(t, g, grace)
	if time.Since(began) < grace {
		t.Fatal("Stop returned before the grace period although the group ignores SIGTERM")
	}
	if Alive(g.PID()) {
		t.Fatal("a SIGTERM-ignoring group survived Stop")
	}
	if code, err := g.Wait(); code != -1 || err == nil {
		t.Fatalf("Wait after SIGKILL = %d, %v; want -1 and an error", code, err)
	}
}

func TestStopOnAnExitedGroupReturnsNil(t *testing.T) {
	g := start(t, "true")
	if _, err := g.Wait(); err != nil {
		t.Fatal(err)
	}
	stop(t, g, time.Second)
	stop(t, g, time.Second)
}

func TestWaitReturnsTheShellExitCode(t *testing.T) {
	g := start(t, "exit 7")
	code, err := g.Wait()
	if code != 7 || err != nil {
		t.Fatalf("Wait = %d, %v; want 7, nil", code, err)
	}
	again, _ := g.Wait()
	if again != 7 {
		t.Fatalf("second Wait = %d, want 7", again)
	}
}

func TestWaitReportsASignalledExit(t *testing.T) {
	g := start(t, "kill -KILL $$")
	code, err := g.Wait()
	if code != -1 || err == nil || !strings.Contains(err.Error(), strconv.Itoa(g.PID())) {
		t.Fatalf("Wait = %d, %v; want -1 and an error naming pid %d", code, err, g.PID())
	}
}

func TestDoneClosesOnExit(t *testing.T) {
	g := start(t, "true")
	select {
	case <-g.Done():
	case <-time.After(testTimeout):
		t.Fatal("Done never closed")
	}
}
