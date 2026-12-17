package mcp

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/internal/fs_path"
)

func gitInitRepo(t *testing.T, dir string) {
	t.Helper()
	if out, err := exec.Command("git", "init", "-q", "-b", "main", dir).CombinedOutput(); err != nil {
		t.Fatalf("git init %s: %v\n%s", dir, err, out)
	}
}

func TestResolveWorktreeOverHTTPWithoutARootFailsInsteadOfUsingTheServerCwd(t *testing.T) {
	ctx := withResolver(context.Background(), &reqResolver{httpMode: true})
	for _, arg := range []string{"", "feature-x"} {
		if wt, _, err := resolveWorktree(ctx, arg); err == nil {
			t.Errorf("resolveWorktree(%q) over HTTP with no workspace root = %q, nil; want an error", arg, wt)
		}
	}
}

func TestResolveWorktreeResolvesAPathAgainstTheWorkspaceRoot(t *testing.T) {
	root := fs_path.Canonical(t.TempDir())
	sub := filepath.Join(root, "sub")
	gitInitRepo(t, sub)
	ctx := withResolver(context.Background(), &reqResolver{httpMode: true, headerRoots: []string{root}})
	wt, _, err := resolveWorktree(ctx, "./sub")
	if err != nil {
		t.Fatal(err)
	}
	if wt != sub {
		t.Fatalf("resolveWorktree(\"./sub\") = %q, want %q under the request's root, not the server cwd", wt, sub)
	}
}

func TestResolveWorktreeNeverReadsAnUnknownNameAsAPath(t *testing.T) {
	root := t.TempDir()
	gitInitRepo(t, root)
	ctx := withResolver(context.Background(), &reqResolver{httpMode: true, headerRoots: []string{root}})
	if wt, _, err := resolveWorktree(ctx, "not-created-yet"); cli_err.ExitCode(err) != cli_err.KindNotFound.ExitCode() {
		t.Fatalf("resolveWorktree(unknown name) = %q, %v; want a not-found error", wt, err)
	}
}

func TestSlugComputeTakesAPathThatNeedNotExist(t *testing.T) {
	root := t.TempDir()
	ctx := withResolver(context.Background(), &reqResolver{httpMode: true, headerRoots: []string{root}})
	_, out, err := slugComputeTool(ctx, nil, slugComputeIn{Path: "not-created-yet"})
	if err != nil || out.Slug == "" {
		t.Fatalf("slug_compute for an unregistered path = %+v, %v; want a computed slug", out, err)
	}
	if want := filepath.Join(fs_path.Canonical(root), "not-created-yet"); out.Path != want {
		t.Errorf("slug_compute path = %q, want %q", out.Path, want)
	}
	httpNoRoot := withResolver(context.Background(), &reqResolver{httpMode: true})
	if _, out, err := slugComputeTool(httpNoRoot, nil, slugComputeIn{}); err == nil {
		t.Fatalf("slug_compute with no workspace root = %+v, nil; want the resolve error", out)
	}
}
