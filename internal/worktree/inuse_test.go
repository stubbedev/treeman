package worktree

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stubbedev/treeman/internal/proc_use"
	"github.com/stubbedev/treeman/internal/tmux"
)

func TestDeleteRefusesWorktreeInUse(t *testing.T) {
	withTempStore(t)
	repoRoot := t.TempDir()
	wtPath := filepath.Join(repoRoot, ".worktrees", "release")
	vendorBin := filepath.Join(wtPath, "vendor", "bin")
	if err := os.MkdirAll(vendorBin, 0o755); err != nil {
		t.Fatal(err)
	}
	deploy := exec.CommandContext(t.Context(), "sleep", "60")
	deploy.Dir = vendorBin
	if err := deploy.Start(); err != nil {
		t.Fatalf("start process inside worktree: %v", err)
	}
	t.Cleanup(func() {
		_ = deploy.Process.Kill()
		_ = deploy.Wait()
	})

	_, err := Delete(context.Background(), DeleteRequest{
		RepoRoot: repoRoot,
		WtPath:   wtPath,
		Force:    true,
		Detached: true,
		Panes:    noTmux{},
	}, NoopSink{})

	var inUse *InUseError
	if !errors.As(err, &inUse) {
		t.Fatalf("delete of a worktree a process is running in must be refused with InUseError, got %v", err)
	}
	if len(inUse.Holders) != 1 || inUse.Holders[0].PID != deploy.Process.Pid {
		t.Fatalf("holders = %v, want only pid %d", inUse.Holders, deploy.Process.Pid)
	}
	if _, statErr := os.Stat(vendorBin); statErr != nil {
		t.Fatalf("refused delete must leave the worktree on disk: %v", statErr)
	}
}

func TestDeleteStopsProcessesUsingTheWorktree(t *testing.T) {
	withTempStore(t)
	repoRoot := t.TempDir()
	wtPath := filepath.Join(repoRoot, ".worktrees", "develop")
	if err := os.MkdirAll(wtPath, 0o755); err != nil {
		t.Fatal(err)
	}
	exited := startInside(t, wtPath, "exec sleep 60")

	_, err := Delete(t.Context(), DeleteRequest{
		RepoRoot: repoRoot,
		WtPath:   wtPath,
		Force:    true,
		Detached: true,
		Panes:    noTmux{},
		Holders:  StopHolders,
	}, NoopSink{})

	if inUse := (*InUseError)(nil); errors.As(err, &inUse) {
		t.Fatalf("delete with StopHolders must stop the holder, not refuse: %v", err)
	}
	select {
	case <-exited:
	case <-time.After(time.Second):
		t.Fatal("the process using the worktree is still running")
	}
}

func TestEnsureNotInUseIgnoresTheCallingProcess(t *testing.T) {
	withoutDaemon(t)
	wtPath := t.TempDir()
	f, err := os.Create(filepath.Join(wtPath, "composer.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()

	if err := EnsureNotInUse(context.Background(), wtPath, noTmux{}); err != nil {
		t.Fatalf("the deleting process itself must not count as a holder: %v", err)
	}
}

func startInside(t *testing.T, dir, script string) <-chan struct{} {
	t.Helper()
	holder := exec.CommandContext(t.Context(), "sh", "-c", script)
	holder.Dir = dir
	if err := holder.Start(); err != nil {
		t.Fatalf("start process inside worktree: %v", err)
	}
	exited := make(chan struct{})
	go func() {
		_ = holder.Wait()
		close(exited)
	}()
	t.Cleanup(func() { _ = holder.Process.Kill() })
	return exited
}

func TestStopUsersStopsProcessesInsideTheWorktree(t *testing.T) {
	for _, tc := range []struct {
		name   string
		script string
	}{
		{"exits on SIGTERM", "exec sleep 60"},
		{"ignores SIGTERM", `trap "" TERM; exec sleep 60`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withoutDaemon(t)
			wtPath := t.TempDir()
			exited := startInside(t, wtPath, tc.script)
			sink := &recordingSink{}
			schedule := stopSchedule{terminateGrace: 300 * time.Millisecond, killGrace: 2 * time.Second, poll: 20 * time.Millisecond}

			if err := stopUsers(t.Context(), wtPath, noTmux{}, sink, schedule); err != nil {
				t.Fatalf("stopUsers: %v", err)
			}
			select {
			case <-exited:
			case <-time.After(time.Second):
				t.Fatal("the process using the worktree is still running")
			}
			if len(sink.lines) != 1 || !strings.Contains(sink.lines[0], `INFO: stopping pid`) ||
				!strings.Contains(sink.lines[0], `"sleep 60"`) {
				t.Fatalf("stopped processes must be named, got %q", sink.lines)
			}
		})
	}
}

func TestStopUsersLeavesAnUnusedWorktreeAlone(t *testing.T) {
	withoutDaemon(t)
	sink := &recordingSink{}
	if err := StopUsers(t.Context(), t.TempDir(), noTmux{}, sink); err != nil {
		t.Fatalf("StopUsers: %v", err)
	}
	if len(sink.lines) != 0 {
		t.Fatalf("nothing to stop, got %q", sink.lines)
	}
}

type noTmux struct{}

func (noTmux) ListPanes(context.Context) ([]tmux.Pane, error) {
	return nil, errors.New("tmux: no server running")
}

type fakePanes []tmux.Pane

func (f fakePanes) ListPanes(context.Context) ([]tmux.Pane, error) {
	return f, nil
}

type fakeTree map[int]int

func (t fakeTree) Descends(pid, ancestor int) bool {
	for range len(t) + 1 {
		if pid == ancestor {
			return true
		}
		parent, ok := t[pid]
		if !ok {
			return false
		}
		pid = parent
	}
	return false
}

const (
	tmuxServerPID = 100
	paneShellPID  = 165801
	paneChildPID  = 165900
	outsidePID    = 4242
)

var (
	paneTree  = fakeTree{paneShellPID: tmuxServerPID, paneChildPID: paneShellPID, outsidePID: 1}
	kontainer = tmux.Pane{PID: paneShellPID, Name: "kontainer:1.1"}
)

func inUseMessage(lister PaneLister, holders ...proc_use.Holder) string {
	located := locateHolders(context.Background(), holders, paneTree, lister)
	return (&InUseError{Path: "/wt", Holders: located}).Error()
}

func TestInUseNamesTheTmuxPaneOfItsShell(t *testing.T) {
	got := inUseMessage(fakePanes{kontainer}, proc_use.Holder{PID: paneShellPID, Command: "-zsh", Use: proc_use.UseCwd})
	want := `worktree /wt is in use by tmux pane kontainer:1.1 (pid 165801 "-zsh", working directory); ` +
		"cd out of it in those panes, or close them, then retry"
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestInUseNamesTheTmuxPaneOfAPaneChild(t *testing.T) {
	got := inUseMessage(fakePanes{kontainer}, proc_use.Holder{PID: paneChildPID, Command: "nvim", Use: proc_use.UseOpenFile})
	want := `worktree /wt is in use by tmux pane kontainer:1.1 (pid 165900 "nvim", open file); ` +
		"stop those processes or move them out of it, then retry"
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestInUseHolderOutsideTmuxNamesOnlyThePID(t *testing.T) {
	got := inUseMessage(fakePanes{kontainer},
		proc_use.Holder{PID: paneShellPID, Command: "-zsh", Use: proc_use.UseCwd},
		proc_use.Holder{PID: outsidePID, Command: "php", Use: proc_use.UseCwd})
	want := `worktree /wt is in use by tmux pane kontainer:1.1 (pid 165801 "-zsh", working directory), ` +
		`pid 4242 "php" (working directory); stop those processes or move them out of it, then retry`
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestInUseWithoutTmuxNamesOnlyPIDs(t *testing.T) {
	got := inUseMessage(noTmux{}, proc_use.Holder{PID: paneShellPID, Command: "-zsh", Use: proc_use.UseCwd})
	want := `worktree /wt is in use by pid 165801 "-zsh" (working directory); ` +
		"stop those processes or move them out of it, then retry"
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestInUsePrefersTheNearestTmuxPane(t *testing.T) {
	outer := tmux.Pane{PID: tmuxServerPID, Name: "outer:0.0"}
	got := inUseMessage(fakePanes{outer, kontainer}, proc_use.Holder{PID: paneChildPID, Command: "nvim", Use: proc_use.UseOpenFile})
	if !strings.Contains(got, "tmux pane kontainer:1.1 ") {
		t.Errorf("holder must be named by its nearest pane: %s", got)
	}
}
