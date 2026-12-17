//go:build unix

package hooks

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/procgroup"
	"github.com/stubbedev/treeman/internal/template"
)

func TestRunHooksStopsStartedGroupsWhenALaterSpawnFails(t *testing.T) {
	wt := t.TempDir()
	if err := os.MkdirAll(CreateBeforeEngines.LogPath(WorktreeLogDir(wt), 1), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := RunHooks(context.Background(), CreateBeforeEngines, []config.Action{
		{Run: []string{"sleep 300"}},
		{Run: []string{"true"}},
	}, linked(wt), emptyEnv(), true)
	if err == nil {
		t.Fatal("a group whose log cannot be opened must fail the phase")
	}
	if len(out.Groups) != 1 || !out.Groups[0].Cancelled {
		t.Fatalf("groups = %+v, want the started group stopped", out.Groups)
	}
	if procgroup.Alive(out.Groups[0].PID) {
		t.Fatalf("the started group %d survived the failed spawn", out.Groups[0].PID)
	}
}

func TestRunOrphanTriggerFailsOnAFailingHook(t *testing.T) {
	root := t.TempDir()
	_, _, err := RunOrphanTrigger(context.Background(), nil, 0, 0, DeleteAfterEngines,
		[]config.Action{{Run: []string{"exit 3"}}},
		Worktree{RepoRoot: root, Path: filepath.Join(root, "gone"), Context: template.Context{Slug: "slug"}}, t.TempDir(), emptyEnv())
	if err == nil || !strings.Contains(err.Error(), "hook exited 3") {
		t.Fatalf("err = %v, want the failing orphan hook", err)
	}
}

func TestRenderActionChainsStepsLikeConfig(t *testing.T) {
	got, err := renderAction(context.Background(), config.Action{Run: []string{"a", "b"}, Cwd: "/x"}, "/wt")
	if err != nil {
		t.Fatal(err)
	}
	if want := config.ChainCommands([]string{"cd '/x' && a", "cd '/x' && b"}); got != want {
		t.Fatalf("renderAction = %q, want %q", got, want)
	}
}
