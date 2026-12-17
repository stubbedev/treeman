package worktree

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/template"
)

func makeLinkedWorktree(t *testing.T, files map[string]string) (repo, wtPath string) {
	t.Helper()
	repo = filepath.Join(t.TempDir(), "repo")
	gitRunT(t, "", "init", "-q", "-b", "main", repo)
	gitRunT(t, repo, "config", "user.email", "t@t")
	gitRunT(t, repo, "config", "user.name", "t")
	if body, ok := files[".gitignore"]; ok {
		if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range files {
		if name == ".gitignore" {
			continue
		}
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitRunT(t, repo, "add", "-A")
	gitRunT(t, repo, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "-m", "init")
	wtPath = filepath.Join(repo, ".worktrees", "feat")
	gitRunT(t, repo, "worktree", "add", "-q", "-b", "feat", wtPath)
	return repo, wtPath
}

func testTemplateContext() template.Context {
	return template.FromSlug(slug.Slug{Value: "feat_00000000", Source: slug.SourceTicket}, slug.DefaultRedisDBRange())
}

func TestFrontloadPatchesCopyThenPatchUntrackedInstallsNoFilter(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	repo, wtPath := makeLinkedWorktree(t, map[string]string{".gitignore": "/.env\n/vendor\n"})
	if err := os.WriteFile(filepath.Join(repo, ".env"), []byte("DB_DATABASE=main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "vendor"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "vendor", "lib"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Files: map[string]config.FileRule{
		".env": {
			Mode: config.FileCopy,
			Set:  map[string]string{"DB_DATABASE": "app_{slug}"},
		},
		"vendor": {Mode: config.FileCopy},
	}}
	sink := &recordSink{}
	frontloadPatches(context.Background(), cfg, repo, wtPath, testTemplateContext(), sink)

	body, err := os.ReadFile(filepath.Join(wtPath, ".env"))
	if err != nil {
		t.Fatalf("read copied .env: %v", err)
	}
	if !strings.Contains(string(body), "DB_DATABASE=app_feat_00000000") {
		t.Fatalf(".env = %q, want the patched copy", body)
	}
	if _, err := os.Stat(filepath.Join(wtPath, "vendor")); err == nil {
		t.Fatal("plain copy was brought in inline; only copy-then-patch belongs on the create path")
	}
	out, err := exec.Command("git", "-C", wtPath, "config", "--local", "--get", "filter.treeman-patch.clean").CombinedOutput()
	if err == nil {
		t.Fatalf("untracked file got a git filter installed: %s", out)
	}
	if body, err := os.ReadFile(filepath.Join(repo, ".git", "info", "attributes")); err == nil && strings.Contains(string(body), ".env") {
		t.Fatalf("untracked file listed in info/attributes:\n%s", body)
	}
}

func TestFrontloadPatchesTrackedFileGetsFilterAndStaysClean(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not available")
	}
	repo, wtPath := makeLinkedWorktree(t, map[string]string{".env": "DB_DATABASE=app\n"})
	fakeBin := t.TempDir()
	script := "#!/bin/sh\nif [ \"$2\" = \"clean\" ]; then\n  exec git show \"HEAD:$3\"\nfi\nexec cat\n"
	if err := os.WriteFile(filepath.Join(fakeBin, "treeman"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+filepath.Dir(gitPath))

	cfg := &config.Config{Files: map[string]config.FileRule{
		".env": {Mode: config.FilePatch, Set: map[string]string{"DB_DATABASE": "app_{slug}"}},
	}}
	sink := &recordSink{}
	frontloadPatches(context.Background(), cfg, repo, wtPath, testTemplateContext(), sink)

	body, err := os.ReadFile(filepath.Join(wtPath, ".env"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "DB_DATABASE=app_feat_00000000") {
		t.Fatalf(".env = %q, want the patched value", body)
	}
	out, err := exec.Command("git", "-C", wtPath, "config", "--local", "--get", "filter.treeman-patch.clean").CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "treeman patch-filter clean %f" {
		t.Fatalf("filter config = %q (err %v), want treeman patch-filter clean", out, err)
	}
	status, err := exec.Command("git", "-C", wtPath, "status", "--porcelain", "--", ".env").CombinedOutput()
	if err != nil {
		t.Fatalf("git status: %v\n%s", err, status)
	}
	if strings.TrimSpace(string(status)) != "" {
		t.Fatalf("patched tracked file is dirty in git status:\n%s", status)
	}
}
