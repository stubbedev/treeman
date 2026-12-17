package mcp

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/hooks"
	"github.com/stubbedev/treeman/internal/setup"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/worktree"
)

func TestHookToolRejectsTriggersThatCannotRunOnDemand(t *testing.T) {
	for _, phase := range []string{"create-befor-engines", hooks.Change.String(), ""} {
		_, _, err := hookTool(context.Background(), nil, hookIn{Phase: phase, Worktree: t.TempDir()})
		if err == nil || !strings.Contains(err.Error(), hooks.JoinTriggers(hooks.ManualTriggers())) {
			t.Errorf("phase %q: got %v, want an error listing the on-demand triggers", phase, err)
		}
	}
}

func TestHookToolSchemaListsTheOnDemandTriggers(t *testing.T) {
	field, ok := reflect.TypeFor[hookIn]().FieldByName("Phase")
	if !ok {
		t.Fatal("hookIn has no Phase field")
	}
	if got, want := field.Tag.Get("jsonschema"), hooks.JoinTriggers(hooks.ManualTriggers()); got != want {
		t.Errorf("hook_run phase schema %q, want %q", got, want)
	}
}

func TestMCPHookRunSetupIgnoresRecordedHashes(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "tm.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	repoID, err := st.EnsureRepo(ctx, root, "repo")
	if err != nil {
		t.Fatal(err)
	}
	wtID, err := st.EnsureWorktree(ctx, repoID, root, "slug", "feature")
	if err != nil {
		t.Fatal(err)
	}
	write := func(rel, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, rel), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("composer.lock", "v1")
	var step config.SetupStep
	step.Run = []string{"echo run >> runs.txt"}
	step.Inputs = []string{"composer.lock"}
	step.Outputs = []string{"vendor"}
	cfg := config.Config{Setup: map[string]config.SetupStep{"composer": step}}
	hash, err := setup.Hash(ctx, st, root, step)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RecordSetupStep(ctx, wtID, "composer", hash); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "vendor"), 0o755); err != nil {
		t.Fatal(err)
	}
	sc := &worktreeScope{
		wt: root, repoRoot: root, cfg: cfg, st: st, repoID: repoID,
		id: worktree.Identity{Slug: slug.Slug{Value: "slug"}, WtID: wtID},
	}
	for i := 1; i <= 2; i++ {
		env := map[string]string{"PATH": os.Getenv("PATH")}
		out, err := sc.runTrigger(ctx, hooks.Setup, env)
		if err != nil {
			t.Fatal(err)
		}
		if len(out.Groups) != 1 || out.Groups[0].ExitCode != 0 {
			t.Fatalf("MCP hook_run setup run %d groups = %+v, want the step executed", i, out.Groups)
		}
	}
}
