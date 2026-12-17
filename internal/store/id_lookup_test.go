package store

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestRepoPathFailsForAnUnknownOrInvalidID(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	const path = "/r"
	id, err := s.EnsureRepo(ctx, path, "r")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.RepoPath(ctx, id); err != nil || got != path {
		t.Fatalf("RepoPath(%d) = %q, %v; want %q", id, got, err, path)
	}
	for _, tc := range []struct {
		id   int64
		want string
	}{
		{id + 1000, "no repo with id " + strconv.FormatInt(id+1000, 10)},
		{0, "invalid repo id 0"},
		{-3, "invalid repo id -3"},
	} {
		got, err := s.RepoPath(ctx, tc.id)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("RepoPath(%d) = %q, %v; want an error containing %q", tc.id, got, err, tc.want)
		}
	}
}

func TestWorktreeBranchFailsForAnUnknownOrInvalidID(t *testing.T) {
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
	id, err := s.EnsureWorktree(ctx, repoID, "/r/.worktrees/feature/x", "x", "feature/x")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.WorktreeBranch(ctx, id); err != nil || got != "feature/x" {
		t.Fatalf("WorktreeBranch(%d) = %q, %v; want %q", id, got, err, "feature/x")
	}
	detached, err := s.EnsureWorktree(ctx, repoID, "/r/.worktrees/detached", "detached", "")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.WorktreeBranch(ctx, detached); err != nil || got != "" {
		t.Fatalf("WorktreeBranch(%d) = %q, %v; want the empty branch of a detached worktree", detached, got, err)
	}
	for _, tc := range []struct {
		id   int64
		want string
	}{
		{id + 1000, "no worktree with id " + strconv.FormatInt(id+1000, 10)},
		{0, "invalid worktree id 0"},
		{-3, "invalid worktree id -3"},
	} {
		got, err := s.WorktreeBranch(ctx, tc.id)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("WorktreeBranch(%d) = %q, %v; want an error containing %q", tc.id, got, err, tc.want)
		}
	}
}

func TestWorktreeIsMainReadsDeletedRowsAndFailsForAnUnknownID(t *testing.T) {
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
	mainID, err := s.EnsureMainWorktree(ctx, repoID, "/r", "main_main", "main")
	if err != nil {
		t.Fatal(err)
	}
	linkedID, err := s.EnsureWorktree(ctx, repoID, "/r/.worktrees/x", "x", "x")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.MarkWorktreeDeleted(ctx, linkedID); err != nil {
		t.Fatal(err)
	}
	if isMain, err := s.WorktreeIsMain(ctx, mainID); err != nil || !isMain {
		t.Fatalf("WorktreeIsMain(main) = %v, %v; want true", isMain, err)
	}
	if isMain, err := s.WorktreeIsMain(ctx, linkedID); err != nil || isMain {
		t.Fatalf("WorktreeIsMain(deleted linked) = %v, %v; want false", isMain, err)
	}
	if _, err := s.WorktreeIsMain(ctx, linkedID+100); err == nil || !strings.Contains(err.Error(), "no worktree with id") {
		t.Fatalf("WorktreeIsMain(unknown) err = %v; want a no-worktree error", err)
	}
}
