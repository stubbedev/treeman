package hooks

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/template"
)

func setupStepFixture(t *testing.T) (*store.Store, int64, int64, string) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "tm.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	repoID, err := st.EnsureRepo(ctx, "/r", "r")
	if err != nil {
		t.Fatal(err)
	}
	wtRoot := t.TempDir()
	wtID, err := st.EnsureWorktree(ctx, repoID, wtRoot, "slug", "feature")
	if err != nil {
		t.Fatal(err)
	}
	return st, repoID, wtID, wtRoot
}

func setupStepWorktree(root string) Worktree {
	return Worktree{RepoRoot: root, Path: root, Context: template.Context{Slug: "slug"}}
}

func writeSetupFile(t *testing.T, root, rel, body string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func countLines(t *testing.T, path string) int {
	t.Helper()
	body, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return len(strings.Split(strings.TrimSpace(string(body)), "\n"))
}

func lastHooksStart(t *testing.T, st *store.Store, wtID int64) map[string]any {
	t.Helper()
	events, err := st.QueryEvents(context.Background(), store.EventFilter{
		WorktreeID: wtID,
		EventTypes: []string{store.EvtHooksStart},
		Limit:      1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("hooks:start events = %d, want 1", len(events))
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(events[0].PayloadJSON), &payload); err != nil {
		t.Fatal(err)
	}
	return payload
}

func TestSetupStepsSkipWhenUnchanged(t *testing.T) {
	ctx := context.Background()
	st, repoID, wtID, wtRoot := setupStepFixture(t)
	wt := setupStepWorktree(wtRoot)
	writeSetupFile(t, wtRoot, "composer.lock", "v1")
	steps := map[string]config.SetupStep{
		"composer": {
			Action:  config.Action{Run: []string{"mkdir -p vendor && echo run >> runs.txt"}},
			Inputs:  []string{"composer.lock"},
			Outputs: []string{"vendor"},
		},
	}
	out, runIDs, err := RunSetupTrigger(ctx, st, repoID, wtID, steps, wt, emptyEnv())
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Groups) != 1 || out.Groups[0].ExitCode != 0 || len(runIDs) != 1 {
		t.Fatalf("first run groups=%+v runIDs=%v", out.Groups, runIDs)
	}
	runs := filepath.Join(wtRoot, "runs.txt")
	if got := countLines(t, runs); got != 1 {
		t.Fatalf("runs = %d, want 1", got)
	}
	hash, err := st.SetupStepHash(ctx, wtID, "composer")
	if err != nil || hash == "" {
		t.Fatalf("recorded hash = %q, err=%v", hash, err)
	}
	hooksRuns, err := st.QueryHookRuns(ctx, wtID, 0)
	if err != nil || len(hooksRuns) != 1 {
		t.Fatalf("hook_runs = %d, err=%v; want 1", len(hooksRuns), err)
	}

	out, _, err = RunSetupTrigger(ctx, st, repoID, wtID, steps, wt, emptyEnv())
	if err != nil || len(out.Groups) != 0 {
		t.Fatalf("second run groups=%+v err=%v; want nothing run", out.Groups, err)
	}
	if got := countLines(t, runs); got != 1 {
		t.Fatalf("unchanged inputs re-ran the step: runs = %d", got)
	}
	hooksRuns, err = st.QueryHookRuns(ctx, wtID, 0)
	if err != nil || len(hooksRuns) != 1 {
		t.Fatalf("skipped run wrote hook_runs: %d, err=%v", len(hooksRuns), err)
	}
	payload := lastHooksStart(t, st, wtID)
	skipped, ok := payload["skipped"].([]any)
	if !ok || len(skipped) != 1 || skipped[0] != "composer" {
		t.Fatalf("hooks:start payload = %v, want skipped [composer]", payload)
	}
}

func TestSetupStepChangesMakeItDueAgain(t *testing.T) {
	ctx := context.Background()
	st, repoID, wtID, wtRoot := setupStepFixture(t)
	wt := setupStepWorktree(wtRoot)
	writeSetupFile(t, wtRoot, "composer.lock", "v1")
	steps := map[string]config.SetupStep{
		"composer": {
			Action:  config.Action{Run: []string{"mkdir -p vendor && echo run >> runs.txt"}},
			Inputs:  []string{"composer.lock"},
			Outputs: []string{"vendor"},
		},
	}
	if _, _, err := RunSetupTrigger(ctx, st, repoID, wtID, steps, wt, emptyEnv()); err != nil {
		t.Fatal(err)
	}
	runs := filepath.Join(wtRoot, "runs.txt")
	run := func() error {
		out, _, err := RunSetupTrigger(ctx, st, repoID, wtID, steps, wt, emptyEnv())
		if err != nil {
			return err
		}
		if len(out.Groups) != 1 {
			return fmt.Errorf("groups=%+v, want one run", out.Groups)
		}
		return nil
	}
	writeSetupFile(t, wtRoot, "composer.lock", "v2")
	if err := run(); err != nil {
		t.Fatalf("changed input: %v", err)
	}
	if got := countLines(t, runs); got != 2 {
		t.Fatalf("changed input runs = %d, want 2", got)
	}
	if err := os.RemoveAll(filepath.Join(wtRoot, "vendor")); err != nil {
		t.Fatal(err)
	}
	if err := run(); err != nil {
		t.Fatalf("missing output: %v", err)
	}
	if got := countLines(t, runs); got != 3 {
		t.Fatalf("missing output runs = %d, want 3", got)
	}
	step := steps["composer"]
	step.Run = []string{"mkdir -p vendor && echo edited >> runs.txt"}
	steps["composer"] = step
	if err := run(); err != nil {
		t.Fatalf("edited run: %v", err)
	}
	if got := countLines(t, runs); got != 4 {
		t.Fatalf("edited run count = %d, want 4", got)
	}
}

func TestSetupFailedStepRecordsNothingAndIsDueNextTime(t *testing.T) {
	ctx := context.Background()
	st, repoID, wtID, wtRoot := setupStepFixture(t)
	wt := setupStepWorktree(wtRoot)
	writeSetupFile(t, wtRoot, "composer.lock", "v1")
	steps := map[string]config.SetupStep{
		"composer": {
			Action:  config.Action{Run: []string{"mkdir -p vendor && test -f allow"}},
			Inputs:  []string{"composer.lock"},
			Outputs: []string{"vendor"},
		},
	}
	if _, _, err := RunSetupTrigger(ctx, st, repoID, wtID, steps, wt, emptyEnv()); err == nil {
		t.Fatal("a failing setup step must return an error")
	}
	if hash, err := st.SetupStepHash(ctx, wtID, "composer"); err != nil || hash != "" {
		t.Fatalf("failed step recorded hash %q, err=%v", hash, err)
	}
	writeSetupFile(t, wtRoot, "allow", "")
	out, _, err := RunSetupTrigger(ctx, st, repoID, wtID, steps, wt, emptyEnv())
	if err != nil || len(out.Groups) != 1 || out.Groups[0].ExitCode != 0 {
		t.Fatalf("retry groups=%+v err=%v; failed step must be due again", out.Groups, err)
	}
	if hash, err := st.SetupStepHash(ctx, wtID, "composer"); err != nil || hash == "" {
		t.Fatalf("successful retry hash=%q err=%v", hash, err)
	}
}

func TestSetupRecordsOnlySucceedingSteps(t *testing.T) {
	ctx := context.Background()
	st, repoID, wtID, wtRoot := setupStepFixture(t)
	wt := setupStepWorktree(wtRoot)
	writeSetupFile(t, wtRoot, "a.lock", "a")
	writeSetupFile(t, wtRoot, "b.lock", "b")
	steps := map[string]config.SetupStep{
		"good": {Action: config.Action{Run: []string{"mkdir -p good-out"}}, Inputs: []string{"a.lock"}, Outputs: []string{"good-out"}},
		"bad":  {Action: config.Action{Run: []string{"exit 4"}}, Inputs: []string{"b.lock"}, Outputs: []string{"bad-out"}},
	}
	if _, _, err := RunSetupTrigger(ctx, st, repoID, wtID, steps, wt, emptyEnv()); err == nil {
		t.Fatal("want the failing step to fail the trigger")
	}
	if hash, err := st.SetupStepHash(ctx, wtID, "good"); err != nil || hash == "" {
		t.Fatalf("succeeding step hash=%q err=%v; want recorded", hash, err)
	}
	if hash, err := st.SetupStepHash(ctx, wtID, "bad"); err != nil || hash != "" {
		t.Fatalf("failing step hash=%q err=%v; want nothing recorded", hash, err)
	}
	var goodBad config.SetupStep
	goodBad.Run = []string{"mkdir -p bad-out"}
	goodBad.Inputs = []string{"b.lock"}
	goodBad.Outputs = []string{"bad-out"}
	steps["bad"] = goodBad
	out, _, err := RunSetupTrigger(ctx, st, repoID, wtID, steps, wt, emptyEnv())
	if err != nil || len(out.Groups) != 1 {
		t.Fatalf("retry groups=%+v err=%v; want only the failed step due", out.Groups, err)
	}
	payload := lastHooksStart(t, st, wtID)
	skipped, _ := payload["skipped"].([]any)
	if len(skipped) != 1 || skipped[0] != "good" {
		t.Fatalf("hooks:start payload = %v, want skipped [good]", payload)
	}
}

func TestSetupStepWithoutInputsRunsEveryTime(t *testing.T) {
	ctx := context.Background()
	st, repoID, wtID, wtRoot := setupStepFixture(t)
	wt := setupStepWorktree(wtRoot)
	steps := map[string]config.SetupStep{
		"assets": {Action: config.Action{Run: []string{"echo run >> runs.txt"}}},
	}
	for i := 1; i <= 2; i++ {
		out, _, err := RunSetupTrigger(ctx, st, repoID, wtID, steps, wt, emptyEnv())
		if err != nil || len(out.Groups) != 1 {
			t.Fatalf("run %d groups=%+v err=%v; an inputless step must always run", i, out.Groups, err)
		}
		if got := countLines(t, filepath.Join(wtRoot, "runs.txt")); got != i {
			t.Fatalf("after run %d runs = %d", i, got)
		}
	}
}

func TestForcedSetupIgnoresRecordedHashes(t *testing.T) {
	ctx := context.Background()
	st, repoID, wtID, wtRoot := setupStepFixture(t)
	wt := setupStepWorktree(wtRoot)
	writeSetupFile(t, wtRoot, "composer.lock", "v1")
	steps := map[string]config.SetupStep{
		"composer": {
			Action:  config.Action{Run: []string{"mkdir -p vendor && echo run >> runs.txt"}},
			Inputs:  []string{"composer.lock"},
			Outputs: []string{"vendor"},
		},
	}
	if _, _, err := RunSetupTrigger(ctx, st, repoID, wtID, steps, wt, emptyEnv()); err != nil {
		t.Fatal(err)
	}
	out, _, err := RunSetupTrigger(ctx, st, repoID, wtID, steps, wt, emptyEnv())
	if err != nil || len(out.Groups) != 0 {
		t.Fatalf("normal rerun groups=%+v err=%v; want skipped", out.Groups, err)
	}
	out, _, err = RunSetupTriggerForced(ctx, st, repoID, wtID, steps, wt, emptyEnv())
	if err != nil || len(out.Groups) != 1 {
		t.Fatalf("forced rerun groups=%+v err=%v; want executed", out.Groups, err)
	}
	if got := countLines(t, filepath.Join(wtRoot, "runs.txt")); got != 2 {
		t.Fatalf("runs after forced setup = %d, want 2", got)
	}
}

func TestSummaryRecordsWhetherASetupRunExecutedAStep(t *testing.T) {
	var summary Summary
	summary.Record(Setup, RunOutcome{Groups: []GroupOutcome{{ExitCode: 0}}}, nil)
	if !summary.SetupRan {
		t.Fatal("a setup run with one group must set SetupRan")
	}
	var skipped Summary
	skipped.Record(Setup, RunOutcome{}, nil)
	if skipped.SetupRan {
		t.Fatal("a setup run with no executed step must not set SetupRan")
	}
	var readyOnly Summary
	readyOnly.Record(Ready, RunOutcome{Groups: []GroupOutcome{{ExitCode: 0}}}, nil)
	if readyOnly.SetupRan {
		t.Fatal("a ready run must not set SetupRan")
	}
}

func TestSeedCallbackRunsBeforeEachDueStep(t *testing.T) {
	ctx := context.Background()
	st, repoID, wtID, wtRoot := setupStepFixture(t)
	wt := setupStepWorktree(wtRoot)
	writeSetupFile(t, wtRoot, "composer.lock", "v1")
	steps := map[string]config.SetupStep{
		"composer": {
			Action:  config.Action{Run: []string{"echo run >> order.txt && mkdir -p vendor"}},
			Inputs:  []string{"composer.lock"},
			Outputs: []string{"vendor"},
		},
	}
	var seeded []string
	seed := func(ctx context.Context, step, hash string) {
		if hash == "" {
			t.Errorf("seed callback for %s got an empty hash", step)
		}
		seeded = append(seeded, step)
		writeSetupFile(t, wtRoot, "order.txt", readOrder(t, wtRoot)+"seed\n")
	}
	if _, _, err := RunSetupTriggerWithSeed(ctx, st, repoID, wtID, steps, wt, emptyEnv(), seed); err != nil {
		t.Fatal(err)
	}
	if len(seeded) != 1 || seeded[0] != "composer" {
		t.Fatalf("seeded steps = %v, want [composer]", seeded)
	}
	if got := readOrder(t, wtRoot); got != "seed\nrun\n" {
		t.Fatalf("order = %q, want seed before run", got)
	}
	seeded = nil
	if _, _, err := RunSetupTriggerWithSeed(ctx, st, repoID, wtID, steps, wt, emptyEnv(), seed); err != nil {
		t.Fatal(err)
	}
	if len(seeded) != 0 {
		t.Fatalf("seed callback ran for skipped steps: %v", seeded)
	}
}

func readOrder(t *testing.T, root string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(root, "order.txt"))
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}
