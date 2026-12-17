package prepare

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/template"
)

func TestMainWorktreeContextRendersDeclaredMainPorts(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "tm.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	repoID, err := st.EnsureRepo(ctx, "/repos/main", "main")
	if err != nil {
		t.Fatal(err)
	}
	mainID, err := st.EnsureMainWorktree(ctx, repoID, "/repos/main", "main_main", "main")
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Ports: map[string]config.PortSpec{
			"web":    {Range: config.PortRange{Min: 8001, Max: 8100}, Main: 18000},
			"assets": {Range: config.PortRange{Min: 3001, Max: 3100}},
		},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	render := func(c template.Context) {
		t.Helper()
		if got, err := template.Render("{port.web}", c); err != nil || got != "18000" {
			t.Fatalf("main {port.web} = %q, %v; want 18000", got, err)
		}
		if _, err := template.Render("{port.assets}", c); err == nil || !strings.Contains(err.Error(), "assets") {
			t.Fatalf("main {port.assets} error = %v, want one naming the slot", err)
		}
	}
	patchCtx, err := PatchContext(ctx, cfg, slug.Slug{Value: "main_main"}, "/repos/main", st, mainID)
	if err != nil {
		t.Fatal(err)
	}
	render(patchCtx)
	stepCtx, err := stepContext(ctx, cfg, slug.Slug{Value: "main_main"}, "/repos/main", st, mainID)
	if err != nil {
		t.Fatal(err)
	}
	render(stepCtx)
}

func TestLinkedWorktreeContextRendersItsAllocatedPorts(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "tm.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	repoID, err := st.EnsureRepo(ctx, "/repos/main", "main")
	if err != nil {
		t.Fatal(err)
	}
	wtID, err := st.EnsureWorktree(ctx, repoID, "/repos/main/.worktrees/feat", "feat", "feat")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AllocateWorktreePort(ctx, repoID, wtID, "web", 8123); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Ports: map[string]config.PortSpec{
			"web": {Range: config.PortRange{Min: 8001, Max: 8100}, Main: 18000},
		},
	}
	patchCtx, err := PatchContext(ctx, cfg, slug.Slug{Value: "feat"}, "/repos/main/.worktrees/feat", st, wtID)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := template.Render("{port.web}", patchCtx); err != nil || got != "8123" {
		t.Fatalf("linked {port.web} = %q, %v; want 8123", got, err)
	}
}
