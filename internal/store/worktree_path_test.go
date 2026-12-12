package store

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestWorktreePathByIDFailsForAnUnknownOrInvalidID(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	repoID, err := s.EnsureRepo(ctx, "/r", "r")
	if err != nil {
		t.Fatal(err)
	}
	const path = "/r/.worktrees/feature/x"
	id, err := s.EnsureWorktree(ctx, repoID, path, "x", "feature/x")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.WorktreePathByID(ctx, id); err != nil || got != path {
		t.Fatalf("WorktreePathByID(%d) = %q, %v; want %q", id, got, err, path)
	}
	for _, tc := range []struct {
		id   int64
		want string
	}{
		{id + 1000, "no worktree with id " + strconv.FormatInt(id+1000, 10)},
		{0, "invalid worktree id 0"},
		{-3, "invalid worktree id -3"},
	} {
		got, err := s.WorktreePathByID(ctx, tc.id)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("WorktreePathByID(%d) = %q, %v; want an error containing %q", tc.id, got, err, tc.want)
		}
	}
}
