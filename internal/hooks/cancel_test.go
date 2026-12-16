//go:build unix

package hooks

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/procgroup"
)

func waitForPID(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if b, err := os.ReadFile(path); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
				return pid
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never held a pid", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func runCancelled(t *testing.T, script string, wantWithin time.Duration) (RunOutcome, int, error) {
	t.Helper()
	wt := t.TempDir()
	pidFile := filepath.Join(t.TempDir(), "pid")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type result struct {
		out RunOutcome
		err error
	}
	res := make(chan result, 1)
	go func() {
		out, err := RunHooks(ctx, CreateBeforeEngines,
			[]config.Action{{Run: []string{"echo $$ > " + pidFile + "; " + script}}},
			wt, wt, "slug", false, emptyEnv(), true)
		res <- result{out, err}
	}()
	pgid := waitForPID(t, pidFile)
	cancel()
	select {
	case r := <-res:
		return r.out, pgid, r.err
	case <-time.After(wantWithin):
		t.Fatalf("RunHooks did not return within %s of its context ending", wantWithin)
	}
	return RunOutcome{}, 0, nil
}

func assertStopped(t *testing.T, out RunOutcome, err error, pgid int) {
	t.Helper()
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), CreateBeforeEngines.String()) {
		t.Fatalf("err = %v, want the cancellation wrapped with the trigger", err)
	}
	if len(out.Groups) != 1 || !out.Groups[0].Cancelled || out.Groups[0].ExitCode == 0 {
		t.Fatalf("groups = %+v, want one cancelled group with a non-zero exit", out.Groups)
	}
	if procgroup.Alive(pgid) {
		t.Fatalf("hook process group %d survived the cancel", pgid)
	}
}

func TestRunHooksStopsGroupsWhenContextEnds(t *testing.T) {
	out, pgid, err := runCancelled(t, "sleep 300", 5*time.Second)
	assertStopped(t, out, err, pgid)
}

func TestRunHooksKillsAGroupThatIgnoresTerm(t *testing.T) {
	began := time.Now()
	out, pgid, err := runCancelled(t, "trap '' TERM; sleep 300", StopGrace+5*time.Second)
	if took := time.Since(began); took < StopGrace {
		t.Fatalf("a SIGTERM-ignoring hook ended after %s, before the %s grace", took, StopGrace)
	}
	assertStopped(t, out, err, pgid)
}

func TestRunHooksFinishingNormallyIsNotCancelled(t *testing.T) {
	wt := t.TempDir()
	out, err := RunHooks(context.Background(), CreateBeforeEngines,
		[]config.Action{{Run: []string{"true"}}, {Run: []string{"exit 4"}, ContinueOnError: true}},
		wt, wt, "slug", false, emptyEnv(), true)
	if err != nil {
		t.Fatal(err)
	}
	for i, g := range out.Groups {
		if g.Cancelled {
			t.Errorf("group %d finished by itself but is marked cancelled", i)
		}
	}
	if out.Groups[1].ExitCode != 4 || FirstFailureError(CreateBeforeEngines, out, nil) != nil {
		t.Fatalf("continue_on_error semantics changed: %+v", out.Groups)
	}
}
