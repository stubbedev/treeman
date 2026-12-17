package cmd

import (
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/ui"
	"github.com/stubbedev/treeman/internal/worktree"
)

func queuedCreateResult() worktree.CreateResult {
	return worktree.CreateResult{
		WtPath: "/repo/.worktrees/feature/x", Slug: "feature_x", WorktreeID: 7,
		Status: worktree.CreatedQueued, Ports: map[string]uint16{"web": 3001},
	}
}

func TestCreateReportsOneLineByDefault(t *testing.T) {
	c := newCapturedOutput(t, ui.ModeHuman)
	printCreateResult(c.out, queuedCreateResult())
	got := c.stderr.String()
	if strings.Count(got, "\n") != 1 || !strings.Contains(got, "/repo/.worktrees/feature/x") {
		t.Fatalf("stderr = %q, want one line naming the path", got)
	}
	for _, detail := range []string{"slug", "ports", "worktree wait"} {
		if strings.Contains(got, detail) {
			t.Errorf("stderr = %q, want %q only under --verbose", got, detail)
		}
	}
}

func TestCreateReportsDetailUnderVerbose(t *testing.T) {
	c := newCapturedOutputAt(t, ui.ModeHuman, ui.VerbosityVerbose)
	printCreateResult(c.out, queuedCreateResult())
	got := c.stderr.String()
	for _, detail := range []string{"slug=feature_x", "web", "treeman worktree wait feature_x"} {
		if !strings.Contains(got, detail) {
			t.Errorf("stderr = %q, want %q under --verbose", got, detail)
		}
	}
}
