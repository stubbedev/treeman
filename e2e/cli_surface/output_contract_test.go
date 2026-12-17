//go:build e2e

package cli_surface_e2e

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/urfave/cli/v3"

	"github.com/stubbedev/treeman/cmd/treeman/cmd"
	"github.com/stubbedev/treeman/internal/cli_err"
	"github.com/stubbedev/treeman/internal/treeman_app"
	"github.com/stubbedev/treeman/pkg/cli_out"
)

// contractCase is a command that runs without side effects against the
// contract fixture.
type contractCase struct {
	args []string
	// verbatim marks output that is a hook's captured bytes, printed
	// as they were written, colour included.
	verbatim bool
	// verdict marks a check command: it prints its result and exits
	// non-zero when a check failed, as one of the fixture's does.
	verdict bool
}

// sideEffectCommands declare a result but change state, need a running
// daemon or a terminal, or are covered by a dedicated test, so the
// side-effect-free table leaves them out; `worktree create` is covered on
// its own below.
var sideEffectCommands = []string{
	"treeman worktree create", "treeman worktree delete", "treeman registry register",
	"treeman registry unregister", "treeman worktree setup",
	"treeman worktree wait", "treeman main enable", "treeman main disable",
	"treeman db prepare", "treeman db save", "treeman worktree sync", "treeman hook run", "treeman logs purge",
	"treeman config set", "treeman config unset", "treeman config restore",
	"treeman config schema", "treeman daemon start", "treeman daemon status",
	"treeman init", "treeman registry repair", "treeman registry remove",
	"treeman snapshots prune", "treeman snapshots purge", "treeman notify test",
	"treeman service ls", "treeman service up", "treeman service down",
	"treeman service restart", "treeman service open",
}

// contractFixture is a repo with two registered worktrees, a seeded
// event each and a hook run with captured output.
func contractFixture(t *testing.T, e *env) (repo string, hookRunID int64) {
	t.Helper()
	repo = newGitRepo(t)
	t.Cleanup(func() { stopDaemon(t, e) })
	writeConfig(t, repo, minimalConfig)
	ctx := context.Background()
	st := openStore(t, e)
	repoID, err := st.EnsureRepo(ctx, repo, "repo")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.EnsureMainWorktree(ctx, repoID, repo, "main_repo", "main"); err != nil {
		t.Fatalf("seed main worktree: %v", err)
	}
	var ids []int64
	for _, w := range []struct{ dir, slug, branch string }{
		{"feat_a", "feat_a", "feature/a"},
		{"feat_b", "feat_b", "feature/b"},
	} {
		path := filepath.Join(repo, ".worktrees", w.dir)
		mustGit(t, repo, "worktree", "add", "-q", "-b", w.branch, path)
		id, err := st.EnsureWorktree(ctx, repoID, path, w.slug, w.branch)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.DB.ExecContext(ctx,
			`INSERT INTO events(ts, level, repo_id, worktree_id, event_type, message, payload_json)
			 VALUES (?, 'info', ?, ?, 'fixture_event', ?, '{"engine":"mysql"}')`,
			time.Now().UnixMilli(), repoID, id, "seeded for "+w.slug); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	started := time.Now().Add(-time.Minute).UnixMilli()
	res, err := st.DB.ExecContext(ctx,
		`INSERT INTO hook_runs(worktree_id, phase, group_idx, command, started_at, finished_at, exit_code, stdout_tail, stderr_tail)
		 VALUES (?, 'setup', 0, 'echo hi', ?, ?, 0, 'hi', '')`,
		ids[0], started, started+120)
	if err != nil {
		t.Fatalf("seed hook_run: %v", err)
	}
	hookRunID, err = res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.ExecContext(ctx,
		`INSERT INTO hook_log_chunks(hook_run_id, ts, stream, body) VALUES (?, ?, 'merged', ?)`,
		hookRunID, started+10, []byte("\x1b[32mhi\x1b[0m\n")); err != nil {
		t.Fatalf("seed hook_log_chunk: %v", err)
	}
	return repo, hookRunID
}

func contractCases(hookRunID int64) []contractCase {
	return []contractCase{
		{args: []string{"worktree", "list"}},
		{args: []string{"worktree", "list", "--columns", "branch,state,ports,age,path,slug,id,repo,status,size,head,visited"}},
		{args: []string{"worktree", "show", "feat_a"}},
		{args: []string{"worktree", "show", "main"}},
		{args: []string{"worktree", "get", "path", "feat_a"}},
		{args: []string{"worktree", "env", "feat_a"}},
		{args: []string{"worktree", "delete", "feat_a", "feat_b", "--dry-run"}},
		{args: []string{"go", "feat_a"}},
		{args: []string{"worktree", "gc", "--dry-run"}},
		{args: []string{"worktree", "branches"}},
		{args: []string{"registry", "list"}},
		{args: []string{"status"}},
		{args: []string{"db", "prepare", "feat_a", "--dry-run"}},
		{args: []string{"db", "status", "feat_a"}},
		{args: []string{"db", "reset", "feat_a", "--dry-run"}},
		{args: []string{"logs", "-w", "feat_a"}},
		{args: []string{"logs", "tail", "--all"}},
		{args: []string{"logs", "grep", "seeded", "--all"}},
		{args: []string{"logs", "hooks", "feat_a"}},
		{args: []string{"logs", "hooks", "--all"}},
		{args: []string{"logs", "hooks", "--show", strconv.FormatInt(hookRunID, 10)}, verbatim: true},
		{args: []string{"config", "validate"}},
		{args: []string{"config", "migrate"}},
		{args: []string{"config", "show"}},
		{args: []string{"config", "show", "--resolved"}},
		{args: []string{"config", "history"}},
		{args: []string{"daemon", "status"}},
		{args: []string{"doctor"}, verdict: true},
		{args: []string{"snapshots", "list"}},
	}
}

// declaredResult finds the command args names in the real command tree
// and the JSON its flags make it print: the document type, and whether
// it streams JSON Lines.
func declaredResult(t *testing.T, args []string) (path string, document reflect.Type, stream bool) {
	t.Helper()
	c := treeman_app.New()
	path = "treeman"
	for _, a := range args {
		sub := findSubcommand(c, a)
		if sub == nil {
			break
		}
		c, path = sub, path+" "+sub.Name
	}
	spec, ok := cmd.DeclaredResult(c)
	if !ok {
		t.Fatalf("%s declares no --json result", path)
	}
	for _, v := range spec.Variants {
		if slices.Contains(args, "--"+v.Flag) {
			return path, v.Document, v.Stream
		}
	}
	return path, spec.Document, false
}

func findSubcommand(c *cli.Command, name string) *cli.Command {
	for _, sub := range c.Commands {
		if sub.Name == name || slices.Contains(sub.Aliases, name) {
			return sub
		}
	}
	return nil
}

// validateDocument checks that doc is valid JSON of the schema derived
// from t.
func validateDocument(t *testing.T, typ reflect.Type, doc []byte) {
	t.Helper()
	schema, err := jsonschema.ForType(typ, nil)
	if err != nil {
		t.Fatalf("derive the schema of %s: %v", typ, err)
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		t.Fatalf("resolve the schema of %s: %v", typ, err)
	}
	var instance any
	if err := json.Unmarshal(doc, &instance); err != nil {
		t.Fatalf("not one JSON document: %v\n%s", err, doc)
	}
	if err := resolved.Validate(instance); err != nil {
		t.Errorf("does not match %s: %v\n%s", typ, err, doc)
	}
}

// assertNoJSONOnStderr checks that no stderr line is a JSON object:
// with --json, stderr carries JSON only for a failure.
func assertNoJSONOnStderr(t *testing.T, stderr string) {
	t.Helper()
	for line := range strings.SplitSeq(stderr, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "{") {
			t.Errorf("stderr carries JSON on success: %q", line)
		}
	}
}

// TestJSONResultsMatchTheirSchema runs every side-effect-free command
// with --json: stdout is one document (JSON Lines where the command
// streams) valid against the schema of the pkg/cli_out type it declares,
// and stderr carries no JSON. Every command that declares a result is
// either in the table or named as having side effects, so a new one
// cannot be left out unnoticed.
func TestJSONResultsMatchTheirSchema(t *testing.T) {
	e := newEnv(t)
	repo, hookRunID := contractFixture(t, e)
	covered := map[string]bool{}
	for _, tc := range contractCases(hookRunID) {
		path, document, stream := declaredResult(t, tc.args)
		covered[path] = true
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			res := e.run(t, repo, append(tc.args, "--json")...)
			if res.err != nil && !tc.verdict {
				t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", exitCode(res.err), res.stdout, res.stderr)
			}
			if res.err == nil {
				assertNoJSONOnStderr(t, res.stderr)
			}
			if !stream {
				validateDocument(t, document, []byte(res.stdout))
				return
			}
			sc := bufio.NewScanner(strings.NewReader(res.stdout))
			for sc.Scan() {
				validateDocument(t, document, sc.Bytes())
			}
		})
	}
	for _, path := range sideEffectCommands {
		covered[path] = true
	}
	var walk func(c *cli.Command, path string)
	walk = func(c *cli.Command, path string) {
		if _, ok := cmd.DeclaredResult(c); ok && !covered[path] {
			t.Errorf("%s declares a --json result but is neither in the contract table nor listed with side effects", path)
		}
		for _, sub := range c.Commands {
			walk(sub, path+" "+sub.Name)
		}
	}
	walk(treeman_app.New(), "treeman")
}

// TestPipedOutputIsPlain runs the same table with stdout to a pipe and
// no flag: the output is plain — no colour, no table rules, nothing
// truncated — even with colour forced.
func TestPipedOutputIsPlain(t *testing.T) {
	e := newEnv(t)
	repo, hookRunID := contractFixture(t, e)
	for _, tc := range contractCases(hookRunID) {
		if tc.verbatim {
			continue
		}
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			res := e.runColor(t, repo, append([]string{"--color=always"}, tc.args...)...)
			if res.err != nil && !tc.verdict {
				t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", exitCode(res.err), res.stdout, res.stderr)
			}
			for _, banned := range []string{"\x1b[", "─", "…"} {
				if strings.Contains(res.stdout, banned) {
					t.Errorf("plain stdout contains %q:\n%s", banned, res.stdout)
				}
			}
		})
	}
}

// TestCreateJSONReturnsTheWorktree pins `worktree create --json`: the
// worktree object, whose path exists, and nothing else on stdout.
func TestCreateJSONReturnsTheWorktree(t *testing.T) {
	e := newEnv(t)
	repo := newGitRepo(t)
	t.Cleanup(func() { stopDaemon(t, e) })
	writeConfig(t, repo, "worktrees:\n  root: .worktrees\n")
	res := e.run(t, repo, "worktree", "create", "feature/json", "--skip-hooks", "--json")
	if res.err != nil {
		t.Fatalf("worktree create --json: exit %d\nstdout:\n%s\nstderr:\n%s", exitCode(res.err), res.stdout, res.stderr)
	}
	validateDocument(t, reflect.TypeFor[cli_out.Worktree](), []byte(res.stdout))
	var wt cli_out.Worktree
	if err := json.Unmarshal([]byte(res.stdout), &wt); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(wt.Path); err != nil {
		t.Errorf("the returned path %q does not exist: %v", wt.Path, err)
	}
	if wt.Branch == nil || *wt.Branch != "feature/json" {
		t.Errorf("branch = %v, want feature/json", wt.Branch)
	}
	assertNoJSONOnStderr(t, res.stderr)
}

// TestJSONErrorIsOneLineOnStderr pins the failure half of --json: an
// unknown worktree exits 4, prints nothing on stdout and one error
// object with the stable code on stderr.
func TestJSONErrorIsOneLineOnStderr(t *testing.T) {
	e := newEnv(t)
	repo, _, _ := makeWorktreeFixture(t, e)
	for _, args := range [][]string{
		{"worktree", "show", "no-such-worktree", "--json"},
		{"--json", "worktree", "show", "no-such-worktree"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			res := e.run(t, repo, args...)
			if code := exitCode(res.err); code != cli_err.KindNotFound.ExitCode() {
				t.Fatalf("exit = %d, want %d\nstderr:\n%s", code, cli_err.KindNotFound.ExitCode(), res.stderr)
			}
			if res.stdout != "" {
				t.Errorf("stdout must stay empty on failure, got:\n%s", res.stdout)
			}
			lines := strings.Split(strings.TrimSuffix(res.stderr, "\n"), "\n")
			if len(lines) != 1 {
				t.Fatalf("stderr must be one line, got %d:\n%s", len(lines), res.stderr)
			}
			validateDocument(t, reflect.TypeFor[cli_out.Error](), []byte(lines[0]))
			var got cli_out.Error
			if err := json.Unmarshal([]byte(lines[0]), &got); err != nil {
				t.Fatal(err)
			}
			if got.Error.Code != cli_out.CodeNotFound || !strings.Contains(got.Error.Message, "no-such-worktree") {
				t.Errorf("error = %+v, want code %q naming the selector", got.Error, cli_out.CodeNotFound)
			}
		})
	}
}

// TestUsageErrorIsJSONToo pins that a failure before any command runs
// (an unknown flag) is reported in the JSON form as well.
func TestUsageErrorIsJSONToo(t *testing.T) {
	e := newEnv(t)
	res := e.run(t, e.home, "--json", "worktree", "list", "--no-such-flag")
	if code := exitCode(res.err); code != cli_err.KindUsage.ExitCode() {
		t.Fatalf("exit = %d, want %d\nstderr:\n%s", code, cli_err.KindUsage.ExitCode(), res.stderr)
	}
	var got cli_out.Error
	if err := json.Unmarshal([]byte(strings.TrimSpace(res.stderr)), &got); err != nil {
		t.Fatalf("stderr is not one JSON error: %v\n%s", err, res.stderr)
	}
	if got.Error.Code != cli_out.CodeUsage {
		t.Errorf("code = %q, want %q", got.Error.Code, cli_out.CodeUsage)
	}
	if res.stdout != "" {
		t.Errorf("stdout must stay empty, got %q", res.stdout)
	}
}
