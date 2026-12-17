package doctor

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stubbedev/treeman/internal/sun_path"
	"github.com/stubbedev/treeman/internal/test_socket"
	"github.com/stubbedev/treeman/pkg/rpc"
)

var testCommands = Commands{
	Rerun:            "rerun-cmd",
	Fix:              "fix-cmd",
	DaemonStart:      "daemon-start-cmd",
	DaemonRestart:    "daemon-restart-cmd",
	Init:             "init-cmd",
	SchemaInstall:    "schema-install-cmd",
	FrameworksDetect: "frameworks-detect-cmd",
	Confirm:          "confirm-flag",
}

func isolate(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("TREEMAN_DB_PATH", filepath.Join(dir, "treeman.db"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
	t.Setenv(rpc.SocketEnv, test_socket.Path(t, "no-daemon.sock"))
	repo := filepath.Join(dir, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	return repo
}

func names(results []Result) []string {
	out := make([]string, 0, len(results))
	for _, r := range results {
		out = append(out, r.Name)
	}
	return out
}

func TestRunCoversEveryCheckInARepo(t *testing.T) {
	repo := isolate(t)
	got := names(Run(context.Background(), repo, nil, testCommands))
	want := []string{
		daemonCheck, configCheck, configKeysCheck, schemaCheck, frameworkCheck, hooksCheck,
		servicesCheck, registryCheck, teardownsCheck, snapshotsCheck, enginesCheck,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("doctor ran %v, want every check %v", got, want)
	}
}

func TestRunOutsideARepoSkipsNamingWhy(t *testing.T) {
	isolate(t)
	results := Run(context.Background(), "", errors.New("no git repo at /nowhere"), testCommands)
	if got := names(results); !slices.Equal(got, []string{daemonCheck, repoCheck}) {
		t.Fatalf("doctor ran %v outside a repo, want the daemon check and the repo skip", got)
	}
	if r := results[1]; r.Status != StatusSkip || !strings.Contains(r.Detail, "/nowhere") {
		t.Fatalf("repo skip = %+v; want it to carry why the repo was not found", r)
	}
}

func TestRemediationTextComesFromCommands(t *testing.T) {
	repo := isolate(t)
	results := Run(context.Background(), repo, nil, testCommands)
	hints := map[string]string{}
	for _, r := range results {
		hints[r.Name] = r.Hint
	}
	for check, cmd := range map[string]string{
		daemonCheck:    testCommands.DaemonStart,
		configCheck:    testCommands.Init,
		schemaCheck:    testCommands.SchemaInstall,
		frameworkCheck: testCommands.FrameworksDetect,
	} {
		if !strings.Contains(hints[check], cmd) {
			t.Errorf("%s hint = %q; want the front end's command %q", check, hints[check], cmd)
		}
	}
}

func TestDaemonCheckHintsAtShorteningAnOverLongSocketPath(t *testing.T) {
	isolate(t)
	sock := "/tmp/" + strings.Repeat("s", sun_path.Max)
	t.Setenv(rpc.SocketEnv, sock)
	r := checkDaemon(context.Background(), testCommands)
	if r.Status != StatusFail || !strings.Contains(r.Detail, sock) || !strings.Contains(r.Detail, "sun_path") {
		t.Errorf("daemon check = %+v; want a failure naming the over-long socket path and the sun_path limit", r)
	}
	if !strings.Contains(r.Hint, "set "+rpc.SocketEnv+" to a shorter path") || strings.Contains(r.Hint, testCommands.DaemonStart) {
		t.Errorf("daemon hint = %q; want how to shorten %s, not to start the daemon", r.Hint, rpc.SocketEnv)
	}
}

func TestFixDispatchesOnlyFixableChecks(t *testing.T) {
	repo := isolate(t)
	in := []Result{
		{Name: configCheck, Status: StatusWarn, Detail: "missing"},
		{Name: hooksCheck, Status: StatusWarn, Detail: "unguarded"},
		{Name: schemaCheck, Status: StatusOK, Detail: "fine"},
	}
	asked := ""
	out, err := Fix(context.Background(), repo, in, testCommands, FixOptions{Confirm: func(prompt string) (bool, error) {
		asked = prompt
		return false, nil
	}})
	if err != nil {
		t.Fatalf("Fix: %v", err)
	}
	if !strings.Contains(asked, filepath.Join(repo, ".treeman.yaml")) {
		t.Errorf("config fix asked %q; want consent naming the file it scaffolds", asked)
	}
	if !strings.HasPrefix(out[0].Hint, fixFailedPrefix) || !strings.Contains(out[0].Hint, testCommands.Confirm) {
		t.Errorf("declined config fix = %+v; want a fix-failed hint naming %q", out[0], testCommands.Confirm)
	}
	if _, err := os.Stat(filepath.Join(repo, ".treeman.yaml")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a declined config fix must not scaffold, stat err = %v", err)
	}
	if len(out) != len(in) || out[1] != in[1] || out[2] != in[2] {
		t.Errorf("Fix touched a check without a fixer or one that passed: %+v", out[1:])
	}
	if Fixable(hooksCheck) || !Fixable(snapshotsCheck) {
		t.Error("Fixable must report exactly the checks Fix dispatches")
	}
}

func TestFixStopsWhenNobodyCanConfirm(t *testing.T) {
	repo := isolate(t)
	unanswerable := errors.New("confirmation required")
	in := []Result{
		{Name: schemaCheck, Status: StatusWarn, Detail: "missing"},
		{Name: configCheck, Status: StatusWarn, Detail: "missing"},
	}
	before := repoEntries(t, repo)
	out, err := Fix(context.Background(), repo, in, testCommands, FixOptions{Confirm: func(string) (bool, error) {
		return false, unanswerable
	}})
	if !errors.Is(err, unanswerable) {
		t.Fatalf("Fix err = %v, want the confirmation error", err)
	}
	if out != nil {
		t.Errorf("Fix returned results %+v alongside the confirmation error", out)
	}
	if after := repoEntries(t, repo); !slices.Equal(before, after) {
		t.Errorf("Fix changed the repo before asking for consent: %v -> %v", before, after)
	}
}

func repoEntries(t *testing.T, dir string) []string {
	t.Helper()
	var names []string
	err := filepath.WalkDir(dir, func(path string, _ fs.DirEntry, err error) error {
		names = append(names, path)
		return err
	})
	if err != nil {
		t.Fatalf("list %s: %v", dir, err)
	}
	return names
}

func TestConfigKeysReportsEveryLayerAtOnce(t *testing.T) {
	repo := isolate(t)
	global := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "treeman", "config.yaml")
	files := map[string]string{
		global:                               "daemon:\n  log_levl: debug\n",
		filepath.Join(repo, ".treeman.yaml"): "databses: []\n",
		filepath.Join(repo, ".treeman.local.yaml"): "hooks:\n  on-create-before-engines: []\n",
	}
	for p, body := range files {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	r := checkConfigKeys(repo)
	if r.Status != StatusFail {
		t.Fatalf("status = %s, want fail: %+v", r.Status, r)
	}
	for _, want := range []string{
		global + `:2: unknown key "log_levl" in daemon`,
		filepath.Join(repo, ".treeman.yaml") + `:1: unknown key "databses" at top level`,
		filepath.Join(repo, ".treeman.local.yaml") + `:2: unknown key "on-create-before-engines" in hooks (replaced by setup: {<step>: ...}; run ` + "`treeman config migrate --write`" + ` to convert)`,
	} {
		if !strings.Contains(r.Detail, want) {
			t.Errorf("detail lacks %q:\n%s", want, r.Detail)
		}
	}
}

func TestServicesCheckWarnsWhenAPortHasNoMainPort(t *testing.T) {
	repo := isolate(t)
	body := `ports:
  web: [8000, 8099]
  ws: {range: [6001, 6099], main: 6000}
services:
  web:
    run: server --port=$PORT
    port: web
  ws:
    run: ws --port=$PORT
    port: ws
  queue:
    run: worker
    with: web
`
	if err := os.WriteFile(filepath.Join(repo, ".treeman.yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	r := checkServices(repo)
	if r.Status != StatusWarn {
		t.Fatalf("status = %s, want warn: %+v", r.Status, r)
	}
	for _, want := range []string{"web (ports.web)", "no main", "main: <port>"} {
		if !strings.Contains(r.Detail+r.Hint, want) {
			t.Errorf("check lacks %q: %+v", want, r)
		}
	}
	if strings.Contains(r.Detail, "ws") || strings.Contains(r.Detail, "queue") {
		t.Errorf("check should name only the unavailable port services: %+v", r)
	}
}

func TestServicesCheckPassesWhenEveryPortHasMain(t *testing.T) {
	repo := isolate(t)
	body := `ports:
  web: {range: [8001, 8099], main: 8000}
services:
  web:
    run: server --port=$PORT
    port: web
  queue:
    run: worker
    with: web
`
	if err := os.WriteFile(filepath.Join(repo, ".treeman.yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if r := checkServices(repo); r.Status != StatusOK {
		t.Fatalf("services check: %+v", r)
	}
}

func TestConfigKeysPassesCleanLayers(t *testing.T) {
	repo := isolate(t)
	if err := os.WriteFile(filepath.Join(repo, ".treeman.yaml"), []byte("debounce_ms: 300\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if r := checkConfigKeys(repo); r.Status != StatusOK {
		t.Fatalf("clean layers: %+v", r)
	}
}
