package git_cmd

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"
)

func TestLocalBranchesListsHeads(t *testing.T) {
	repo, run := newBranchBaseRepo(t)
	run("branch", "feature/x")
	got, err := LocalBranches(context.Background(), repo)
	if err != nil {
		t.Fatalf("LocalBranches: %v", err)
	}
	if want := []string{"feature/x", "main"}; !slices.Equal(slices.Sorted(maps.Keys(got)), want) {
		t.Errorf("LocalBranches = %v, want %v", slices.Sorted(maps.Keys(got)), want)
	}
}

func TestLocalBranchesReportsGitError(t *testing.T) {
	newBranchBaseRepo(t)
	dir := t.TempDir()
	got, err := LocalBranches(context.Background(), dir)
	if err == nil {
		t.Fatalf("LocalBranches outside a repo = %v, want an error", got)
	}
	if !strings.Contains(err.Error(), dir) {
		t.Errorf("error %q does not name the repo %s", err, dir)
	}
}
