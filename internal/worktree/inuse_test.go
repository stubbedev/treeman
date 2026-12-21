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
	}, NoopSink{})

	if inUse := (*InUseError)(nil); errors.As(err, &inUse) {
		t.Fatalf("delete must stop the processes using the worktree, not refuse: %v", err)
	}
	select {
	case <-exited:
	case <-time.After(time.Second):
		t.Fatal("the process using the worktree is still running")
	}
}

func TestStopUsersSparesTheCallingProcess(t *testing.T) {
	withoutDaemon(t)
	wtPath := t.TempDir()
	f, err := os.Create(filepath.Join(wtPath, "composer.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	sink := &recordingSink{}

	if err := StopUsers(t.Context(), wtPath, noTmux{}, sink); err != nil {
		t.Fatalf("StopUsers: %v", err)
	}
	if len(sink.lines) != 0 {
		t.Fatalf("the deleting process itself must not be stopped, got %q", sink.lines)
	}
}

func TestStopUsersFromDaemonSparesTheCallersLineage(t *testing.T) {
	wtPath := t.TempDir()
	holder := exec.CommandContext(t.Context(), "sleep", "60")
	holder.Dir = wtPath
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = holder.Process.Kill()
		_ = holder.Wait()
	})
	scanner := holderScanner{wtPath: wtPath, panes: noTmux{}, spared: []int{holder.Process.Pid}}
	holders, err := scanner.scan(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(holders) != 0 {
		t.Fatalf("the caller's own process would be stopped: %v", holders)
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

			if err := (holderScanner{wtPath: wtPath, panes: noTmux{}}).stop(t.Context(), sink, schedule); err != nil {
				t.Fatalf("stop: %v", err)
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

func TestInUseErrorNamesEachHolder(t *testing.T) {
	outer := tmux.Pane{PID: tmuxServerPID, Name: "outer:0.0"}
	for _, tc := range []struct {
		name    string
		panes   PaneLister
		holders []proc_use.Holder
		want    string
	}{
		{
			name:    "pane shell",
			panes:   fakePanes{kontainer},
			holders: []proc_use.Holder{{PID: paneShellPID, Command: "-zsh", Use: proc_use.UseCwd}},
			want:    `tmux pane kontainer:1.1 (pid 165801 "-zsh", working directory)`,
		},
		{
			name:    "nearest pane of a pane child",
			panes:   fakePanes{outer, kontainer},
			holders: []proc_use.Holder{{PID: paneChildPID, Command: "nvim", Use: proc_use.UseOpenFile}},
			want:    `tmux pane kontainer:1.1 (pid 165900 "nvim", open file)`,
		},
		{
			name:  "holder outside tmux",
			panes: fakePanes{kontainer},
			holders: []proc_use.Holder{
				{PID: paneShellPID, Command: "-zsh", Use: proc_use.UseCwd},
				{PID: outsidePID, Command: "php", Use: proc_use.UseCwd},
			},
			want: `tmux pane kontainer:1.1 (pid 165801 "-zsh", working directory), pid 4242 "php" (working directory)`,
		},
		{
			name:    "no tmux server",
			panes:   noTmux{},
			holders: []proc_use.Holder{{PID: paneShellPID, Command: "-zsh", Use: proc_use.UseCwd}},
			want:    `pid 165801 "-zsh" (working directory)`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			located := locateHolders(context.Background(), tc.holders, paneTree, tc.panes)
			got := (&InUseError{Path: "/wt", Holders: located}).Error()
			want := "worktree /wt is still in use after SIGKILL by " + tc.want
			if got != want {
				t.Errorf("got  %s\nwant %s", got, want)
			}
		})
	}
}
