package wt

import (
	"context"
	"testing"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/slug"
)

func TestRunLocalFinalizeMarksTheWorktreeSetUp(t *testing.T) {
	ctx := context.Background()
	repo, wtPath := newIgnoredDumpRepo(t, false)
	st := withTempStore(t)
	repoID, err := st.EnsureRepo(ctx, repo, "repo")
	if err != nil {
		t.Fatal(err)
	}
	wtID, err := st.EnsureWorktree(ctx, repoID, wtPath, "feature", "feature")
	if err != nil {
		t.Fatal(err)
	}
	if err := RunLocalFinalize(ctx, &config.Config{}, repo, wtPath, slug.Slug{Value: "feature", Source: slug.SourceTicket},
		false, st, repoID, wtID, nil, true, nil); err != nil {
		t.Fatal(err)
	}
	setUp, err := st.WorktreeSetUp(ctx, wtID)
	if err != nil {
		t.Fatal(err)
	}
	if !setUp {
		t.Fatal("finalize --local is an explicit setup request and must leave the worktree set up")
	}
}
