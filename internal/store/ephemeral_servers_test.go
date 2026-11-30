package store

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
)

func TestEphemeralServersRoundTrip(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "treeman.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	repoID, _ := st.EnsureRepo(ctx, "/tmp/repo", "repo")
	wtA, _ := st.EnsureWorktree(ctx, repoID, "/tmp/repo/a", "a", "a")
	wtB, _ := st.EnsureWorktree(ctx, repoID, "/tmp/repo/b", "b", "b")

	if got, err := st.EphemeralServersForWorktree(ctx, wtA); err != nil || len(got) != 0 {
		t.Fatalf("no rows: got %v err %v", got, err)
	}
	a := EphemeralServer{
		WorktreeID:  wtA,
		DBKey:       "app_a",
		ServedDB:    "app_eph",
		EngineBin:   "docker",
		Container:   "c1",
		Host:        "127.0.0.1",
		Port:        33061,
		Datadir:     "/d/a",
		Fingerprint: "fp1",
	}
	b := EphemeralServer{
		WorktreeID:  wtB,
		DBKey:       "app_b",
		ServedDB:    "app_eph",
		EngineBin:   "docker",
		Container:   "c2",
		Host:        "127.0.0.1",
		Port:        33062,
		Datadir:     "/d/b",
		Fingerprint: "fp1",
	}
	for _, srv := range []EphemeralServer{a, b} {
		if err := st.SetEphemeralServer(ctx, srv); err != nil {
			t.Fatal(err)
		}
	}
	a.Port, a.Container = 33063, "c3"
	if err := st.SetEphemeralServer(ctx, a); err != nil {
		t.Fatal(err)
	}
	if got, err := st.EphemeralServersForWorktree(ctx, wtA); err != nil || !reflect.DeepEqual(got, map[string]EphemeralServer{"app_a": a}) {
		t.Fatalf("after upsert: got %+v err %v, want only %+v", got, err, a)
	}
	if got, err := st.AllEphemeralServers(ctx); err != nil || !reflect.DeepEqual(got, []EphemeralServer{a, b}) {
		t.Fatalf("all: got %+v err %v", got, err)
	}
	stale := a
	stale.Container = "c1"
	if err := st.DeleteEphemeralServer(ctx, stale); err != nil {
		t.Fatal(err)
	}
	if got, err := st.AllEphemeralServers(ctx); err != nil || !reflect.DeepEqual(got, []EphemeralServer{a, b}) {
		t.Fatalf("a replaced server's delete removed its successor: got %+v err %v", got, err)
	}
	if got, err := st.EphemeralServerWorktrees(ctx); err != nil || !reflect.DeepEqual(got, []EphemeralWorktree{
		{ID: wtA, RepoPath: "/tmp/repo", WorktreePath: "/tmp/repo/a"},
		{ID: wtB, RepoPath: "/tmp/repo", WorktreePath: "/tmp/repo/b"},
	}) {
		t.Fatalf("worktrees: got %+v err %v", got, err)
	}
	if err := st.DeleteEphemeralServer(ctx, a); err != nil {
		t.Fatal(err)
	}
	if got, err := st.AllEphemeralServers(ctx); err != nil || !reflect.DeepEqual(got, []EphemeralServer{b}) {
		t.Fatalf("after delete: got %+v err %v", got, err)
	}
}
