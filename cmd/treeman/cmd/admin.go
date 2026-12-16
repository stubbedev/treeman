package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/urfave/cli/v3"
	"go.yaml.in/yaml/v4"

	"github.com/stubbedev/treeman/internal/atomicfile"
	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/resolve"
	"github.com/stubbedev/treeman/internal/snapshot"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/ui"
	"github.com/stubbedev/treeman/internal/wtreg"
	"github.com/stubbedev/treeman/internal/yamlpatch"
	"github.com/stubbedev/treeman/pkg/rpc"
)

// RegistryCmd — `treeman registry {repair, remove}` exposes the
// SQLite-side reconciliation primitives that doctor's `registry`
// check reports. (Per-worktree register/unregister already live
// under `treeman wt`.)
func RegistryCmd() *cli.Command {
	return &cli.Command{
		Name:  "registry",
		Usage: "SQLite worktree-registry maintenance",
		Commands: []*cli.Command{
			RegistryListCmd(),
			{
				Name:  "repair",
				Usage: "reconcile the SQLite registry with `git worktree list` (register drift / mark missing)",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "repo", Aliases: []string{"r"}},
					&cli.BoolFlag{Name: "json"},
				},
				Action: func(ctx context.Context, c *cli.Command) error {
					repoRoot, err := resolveRepo(c.String("repo"))
					if err != nil {
						return err
					}
					task := rpc.Task{Type: rpc.TaskRegistryRepair, RepoPath: repoRoot}
					if c.Bool("json") {
						return runResultJSON(ctx, task)
					}
					payload, err := resultPayload(ctx, task)
					if err != nil {
						return err
					}
					var res wtreg.RepairResult
					if err := json.Unmarshal(payload, &res); err != nil {
						return fmt.Errorf("decode the repair result of %s: %w", repoRoot, err)
					}
					for _, m := range res.Moved {
						PrintOK("moved %s -> %s (slug %s and its databases kept)", m.From, m.To, m.Slug)
					}
					for _, p := range res.Registered {
						PrintOK("registered %s", p)
					}
					for _, p := range res.Unregistered {
						PrintOK("unregistered %s", p)
					}
					for _, e := range res.Errors {
						PrintWarn("%s", e)
					}
					if len(res.Registered)+len(res.Unregistered)+len(res.Moved) == 0 && len(res.Errors) == 0 {
						PrintInfo("registry already in sync with git")
					}
					return nil
				},
			},
			registryRemove(),
		},
	}
}

// registryRemove implements `treeman registry remove --repo R` —
// drops the repo from the SQLite registry plus every child row
// (worktrees, events, snapshots, hook_runs). Does
// NOT touch databases, on-disk worktree directories, or dump caches.
//
// When the daemon is running, the work is delegated via RPC so live
// watchers are stopped in the same process; otherwise we fall back to
// direct SQLite manipulation and any stale watchers will be GC'd at
// the next daemon restart.
func registryRemove() *cli.Command {
	return &cli.Command{
		Name:  "remove",
		Usage: "drop a repo from the SQLite registry (stops watchers, removes tracking rows; leaves external state alone)",
		Description: `Refuses by default when any worktree row under the repo is still
active (deleted_at IS NULL) — that almost always means running
services, on-disk checkouts, or per-worktree databases. Pass --force
to remove anyway; this only deletes registry rows and never destroys
external resources.

Examples:
  treeman registry remove --repo /abs/path
  treeman registry remove --repo /abs/path --force
  treeman registry remove --repo /abs/path --yes`,
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "repo", Aliases: []string{"r"}, Usage: "repo path; defaults to current cwd's repo root"},
			&cli.BoolFlag{Name: "force", Aliases: []string{"f"}, Usage: "remove even when active worktrees exist"},
			&cli.BoolFlag{Name: "yes", Aliases: []string{"y"}, Usage: "skip the confirmation prompt"},
			&cli.BoolFlag{Name: "json"},
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			repoRoot, err := resolveRepo(c.String("repo"))
			if err != nil {
				return err
			}
			force := c.Bool("force")
			if !c.Bool("yes") && !c.Bool("json") {
				if !ui.Confirm(fmt.Sprintf("remove %s from the treeman registry?", repoRoot)) {
					return errors.New("aborted")
				}
			}

			// Daemon path first — preferred so live watchers stop in
			// the same process. Falls back to direct SQLite when the
			// daemon socket isn't there.
			if done, err := registryRemoveViaDaemon(ctx, repoRoot, force, c.Bool("json")); done || err != nil {
				return err
			}

			st, err := openDefaultStore(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = st.Close() }()
			repoID, err := st.LookupRepoID(ctx, repoRoot)
			if err != nil {
				return err
			}
			if repoID == 0 {
				return fmt.Errorf("repo not enrolled: %s", repoRoot)
			}
			if !force {
				n, err := st.CountActiveWorktreesForRepo(ctx, repoID)
				if err != nil {
					return err
				}
				if n > 0 {
					return fmt.Errorf("repo has %d active worktree(s); run `treeman worktree delete` first or re-run with --force", n)
				}
			}
			if err := st.RemoveRepo(ctx, repoID); err != nil {
				return err
			}
			if c.Bool("json") {
				return jsonStream(map[string]any{"repo": repoRoot, "removed": true, "via": "sqlite"})
			}
			PrintOK("removed %s from registry (direct SQLite)", repoRoot)
			return nil
		},
	}
}

func registryRemoveViaDaemon(ctx context.Context, repoRoot string, force, asJSON bool) (bool, error) {
	sock, err := rpc.SocketPath()
	if err != nil {
		return false, err
	}
	if _, statErr := os.Stat(sock); errors.Is(statErr, fs.ErrNotExist) {
		return false, nil
	} else if statErr != nil {
		return false, fmt.Errorf("check for the daemon socket %s: %w", sock, statErr)
	}
	resp, err := rpcCall(ctx, repoRoot, force)
	if err != nil {
		PrintWarn("daemon RPC failed (%v) — falling back to direct SQLite", err)
		return false, nil
	}
	if resp.Kind == rpc.KindError {
		return true, fmt.Errorf("daemon: %s", resp.Message)
	}
	if asJSON {
		return true, jsonStream(map[string]any{"repo": repoRoot, "removed": true, "via": "daemon"})
	}
	PrintOK("removed %s from registry (via daemon)", repoRoot)
	return true, nil
}

func rpcCall(ctx context.Context, repoPath string, force bool) (rpc.Response, error) {
	return rpc.Call(ctx, rpc.Request{
		Method:     rpc.MethodRepoRemove,
		RepoRemove: &rpc.RepoRemoveArgs{RepoPath: repoPath, Force: force},
	})
}

// SnapshotsCmd — `treeman snapshots {list,purge}` exposes the cache
// the daemon's GC normally manages so an operator can inspect or
// force-purge it on demand.
func SnapshotsCmd() *cli.Command {
	return &cli.Command{
		Name:  "snapshots",
		Usage: "snapshot cache visibility + purge",
		Commands: []*cli.Command{
			{
				Name:  "list",
				Usage: "list cached snapshots (template DBs) for this repo",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "repo", Aliases: []string{"r"}},
					&cli.BoolFlag{Name: "json"},
				},
				Action: func(ctx context.Context, c *cli.Command) error {
					repoRoot, err := resolveRepo(c.String("repo"))
					if err != nil {
						return err
					}
					st, err := openDefaultStore(ctx)
					if err != nil {
						return err
					}
					defer func() { _ = st.Close() }()
					repoID, err := st.LookupRepoID(ctx, repoRoot)
					if err != nil {
						return fmt.Errorf("look up repo %s: %w", repoRoot, err)
					}
					if repoID == 0 {
						if c.Bool("json") {
							return jsonStream(map[string]any{"repo": repoRoot, "snapshots": []any{}, "mysql_templates": []any{}})
						}
						PrintInfo("no snapshots recorded for %s", repoRoot)
						return nil
					}
					cands, err := st.ListSnapshotsForRepo(ctx, repoID)
					if err != nil {
						return err
					}
					// Pre-warmed spare pools are engine-side only (no
					// SQLite rows) — count them here so `prewarm` users
					// can see their pools without psql. Best-effort: an
					// unreachable engine just blanks the column.
					spares := map[string]int{}
					if cfg, lerr := resolve.LoadResolved(repoRoot); lerr == nil {
						if sc, serr := snapshot.SpareCounts(ctx, &cfg, cands); serr == nil {
							spares = sc
						}
					}
					templates, err := mysqlTemplateRows(ctx, st, repoID)
					if err != nil {
						return err
					}
					if c.Bool("json") {
						type snapRow struct {
							store.SnapshotEvictionCandidate
							Spares int `json:"spares"`
						}
						rows := make([]snapRow, 0, len(cands))
						for _, sc := range cands {
							rows = append(rows, snapRow{sc, spares[sc.TemplateName]})
						}
						return jsonStream(map[string]any{"repo": repoRoot, "snapshots": rows, "mysql_templates": templates})
					}
					if len(cands) == 0 && len(templates) == 0 {
						PrintInfo("no snapshots cached for %s", repoRoot)
						return nil
					}
					renderSnapshotTable(cands, spares)
					renderMysqlTemplateTable(templates)
					return nil
				},
			},
			snapshotsPruneCmd(),
			{
				Name:  "purge",
				Usage: "drop every cached snapshot for this repo and force the next prepare to rebuild",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "repo", Aliases: []string{"r"}},
					&cli.BoolFlag{Name: "json"},
					foregroundFlag(),
				},
				Action: func(ctx context.Context, c *cli.Command) error {
					repoRoot, err := resolveRepo(c.String("repo"))
					if err != nil {
						return err
					}
					task := rpc.Task{
						Type: rpc.TaskSnapshotsPurge, RepoPath: repoRoot,
						InheritedEnv: CaptureInheritedEnv(),
					}
					if c.Bool("json") {
						return runResultJSON(ctx, task)
					}
					return dispatchTask(ctx, task, c.Bool("foreground"), "snapshots purge")
				},
			},
		},
	}
}

func renderSnapshotTable(cands []store.SnapshotEvictionCandidate, spares map[string]int) {
	if len(cands) == 0 {
		return
	}
	t := ui.NewTable("ENGINE", "TEMPLATE", "SOURCE_DB", "SPARES", "FINGERPRINT")
	for _, sc := range cands {
		spareCol := "-"
		if n, ok := spares[sc.TemplateName]; ok {
			spareCol = strconv.Itoa(n)
		}
		t.Row(ui.Cyan(sc.Engine), sc.TemplateName, sc.SourceDB, spareCol, ui.Dim(sc.Fingerprint))
	}
	t.SetWidth(ui.TermWidth()).Render(nil)
}

func renderMysqlTemplateTable(templates []mysqlTemplateRow) {
	if len(templates) == 0 {
		return
	}
	t := ui.NewTable("MYSQL TEMPLATE DATADIR", "AGE", "LAST_USED", "SIZE")
	for _, tpl := range templates {
		t.Row(tpl.Fingerprint, lastLabel(0, tpl.CreatedAt), lastLabel(0, tpl.LastUsedAt), humanBytes(tpl.SizeBytes))
	}
	t.SetWidth(ui.TermWidth()).Render(nil)
}

type mysqlTemplateRow struct {
	store.MysqlTemplate
	SizeBytes int64 `json:"size_bytes"`
}

func mysqlTemplateRows(ctx context.Context, st *store.Store, repoID int64) ([]mysqlTemplateRow, error) {
	templates, err := st.ListMysqlTemplatesOfRepo(ctx, repoID)
	if err != nil {
		return nil, err
	}
	rows := make([]mysqlTemplateRow, 0, len(templates))
	for _, tpl := range templates {
		size, err := snapshot.MysqlTemplateBytes(tpl.Fingerprint)
		if err != nil {
			return nil, err
		}
		rows = append(rows, mysqlTemplateRow{tpl, size})
	}
	return rows, nil
}

// snapshotsPruneCmd is registered as a subcommand of `treeman
// snapshots`. Extracted so SnapshotsCmd stays readable.
func snapshotsPruneCmd() *cli.Command {
	return &cli.Command{
		Name:  "prune",
		Usage: "delete snapshot rows whose engine-side template no longer exists (orphans); live templates untouched",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "repo", Aliases: []string{"r"}},
			&cli.BoolFlag{Name: "json"},
			foregroundFlag(),
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			repoRoot, err := resolveRepo(c.String("repo"))
			if err != nil {
				return err
			}
			task := rpc.Task{
				Type: rpc.TaskSnapshotsPrune, RepoPath: repoRoot,
				InheritedEnv: CaptureInheritedEnv(),
			}
			if c.Bool("json") {
				return runResultJSON(ctx, task)
			}
			return dispatchTask(ctx, task, c.Bool("foreground"), "snapshots prune")
		},
	}
}

// logsPurge is registered as a subcommand of `treeman logs`. Lives
// here so the read-only logs file stays focused on query paths.
func logsPurge() *cli.Command {
	return &cli.Command{
		Name:  "purge",
		Usage: "delete event-log rows by filter (at least one filter required)",
		Description: `At least one filter must be supplied so an unfiltered call can
never wipe the whole table.

  treeman logs purge --older-than 30d
  treeman logs purge --worktree PROJ-1234
  treeman logs purge --level debug --older-than 7d`,
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "repo", Aliases: []string{"r"}},
			&cli.StringFlag{Name: "worktree", Aliases: []string{"w"}},
			&cli.StringFlag{Name: "older-than", Usage: "duration (24h, 7d) or RFC3339 cutoff"},
			&cli.StringSliceFlag{Name: "level", Aliases: []string{"l"}},
			&cli.StringSliceFlag{Name: "event-type", Aliases: []string{"t"}},
			&cli.BoolFlag{Name: "json"},
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			// Build the purge filter as task params; the daemon owns the
			// DELETE (single SQLite writer). Scope paths are resolved to
			// absolute here — the daemon's cwd is not the user's.
			params := map[string]string{}
			levels, err := store.ParseLevels(c.StringSlice("level"))
			if err != nil {
				return err
			}
			if len(levels) > 0 {
				params["levels"] = strings.Join(levels, ",")
			}
			if et := c.StringSlice("event-type"); len(et) > 0 {
				params["event_types"] = strings.Join(et, ",")
			}
			if v := c.String("older-than"); v != "" {
				t, err := parseOlderThan(v)
				if err != nil {
					return err
				}
				params["until_ms"] = strconv.FormatInt(t.UnixMilli(), 10)
			}
			if r := c.String("repo"); r != "" {
				repoAbs, err := resolveRepo(r)
				if err != nil {
					return err
				}
				params["repo"] = repoAbs
			}
			if w := c.String("worktree"); w != "" {
				params["worktree"] = w
			}
			task := rpc.Task{Type: rpc.TaskLogsPurge, Params: params}
			if c.Bool("json") {
				return runResultJSON(ctx, task)
			}
			payload, err := resultPayload(ctx, task)
			if err != nil {
				return err
			}
			var r struct {
				RowsRemoved int64 `json:"rows_removed"`
			}
			_ = json.Unmarshal(payload, &r)
			PrintOK("removed %d event row(s)", r.RowsRemoved)
			return nil
		},
	}
}

// configSet returns the `treeman config set` subcommand. Wired into
// ConfigCmd by misc.go.
func configSet() *cli.Command {
	return &cli.Command{
		Name:      "set",
		Usage:     "patch a single field of .treeman.yaml by dotted path (preserves comments + key order)",
		ArgsUsage: "<path> <value>",
		Description: `<value> is parsed as JSON when possible (so 30, true, "x", ["a","b"] all
work) and falls back to a literal string otherwise.

Examples:
  treeman config set databases[0].engine mariadb
  treeman config set worktrees.links '["./.env", "./.envrc"]'
  treeman config set --global snapshots.gc_interval_minutes 30`,
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "repo", Aliases: []string{"r"}},
			&cli.BoolFlag{Name: "json"},
			&cli.BoolFlag{Name: "global", Usage: "edit the user-global ~/.config/treeman/config.yaml instead of .treeman.yaml"},
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			if c.NArg() < 2 {
				return errors.New("usage: treeman config set <path> <value>")
			}
			path := c.Args().Get(0)
			rawValue := c.Args().Get(1)
			p, histRoot, layer, err := resolveConfigScope(c.String("repo"), c.Bool("global"))
			if err != nil {
				return err
			}
			body, prev, value, err := applyConfigSet(p, layer, path, rawValue)
			if err != nil {
				return err
			}
			if err := persistConfigBody(ctx, histRoot, p, body, layer == "global"); err != nil {
				return err
			}
			prevJSON := decodePrevJSON(prev)
			newJSON, err := json.Marshal(value)
			if err != nil {
				return fmt.Errorf("encode the new value of %s: %w", path, err)
			}
			if c.Bool("json") {
				return jsonStream(map[string]any{
					"path":          path,
					"previous_json": prevJSON,
					"new_json":      string(newJSON),
					"bytes":         len(body),
				})
			}
			if prevJSON == "" {
				PrintOK("set %s = %s (new key)", path, string(newJSON))
			} else {
				PrintOK("set %s: %s → %s", path, prevJSON, string(newJSON))
			}
			return nil
		},
	}
}

// applyConfigSet reads the config file at p, patches the dotted path
// with rawValue (parsed as JSON when possible, literal string
// otherwise), scope-checks the top-level key against layer, and
// validates the result still parses as config.Config. Returns the new
// body, the previous node at that path (nil for a new key), and the
// parsed value.
func applyConfigSet(p, layer, path, rawValue string) (body []byte, prev *yaml.Node, value any, err error) {
	raw, err := os.ReadFile(p)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil, fmt.Errorf("read %s: %w", p, err)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, nil, nil, fmt.Errorf("parse %s: %w", p, err)
	}
	// Missing file (first global set, fresh repo) starts from an empty
	// mapping — the write layer creates the file, same as the MCP tools.
	if doc.Kind == 0 {
		doc = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode}}}
	}
	segs, err := yamlpatch.ParsePath(path)
	if err != nil {
		return nil, nil, nil, err
	}
	if len(segs) > 0 && segs[0].Key != "" {
		if err := config.CheckKeyInLayer(segs[0].Key, layer); err != nil {
			return nil, nil, nil, err
		}
	}
	if err := json.Unmarshal([]byte(rawValue), &value); err != nil {
		value = rawValue
	}
	newNode, err := yamlpatch.ValueToNode(value)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("encode value: %w", err)
	}
	prev, err = yamlpatch.Set(&doc, segs, newNode)
	if err != nil {
		return nil, nil, nil, err
	}
	body, err = yamlpatch.Marshal(&doc)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("encode yaml: %w", err)
	}
	var validated config.Config
	if err := yaml.Unmarshal(body, &validated); err != nil {
		return nil, nil, nil, fmt.Errorf("validation failed — patched file would not parse as config.Config: %w", err)
	}
	return body, prev, value, nil
}

// decodePrevJSON renders a patched-over node as compact JSON for the
// "old → new" diff line. Returns "" for a new key or any decode failure.
func decodePrevJSON(prev *yaml.Node) string {
	if prev == nil {
		return ""
	}
	var v any
	if prev.Decode(&v) != nil {
		return ""
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

// resolveConfigScope picks the config file a scoped write/read targets
// — the repo `.treeman.yaml` (default) or, with --global, the
// user-global config — mirroring the MCP tools' resolveConfigTarget so
// both surfaces agree on path rules and generation-history keying
// (the global config is keyed by its own parent dir).
func resolveConfigScope(repoFlag string, global bool) (path, histRoot, layer string, err error) {
	if global {
		gp, ok := config.GlobalConfigPath()
		if !ok {
			return "", "", "", errors.New("cannot resolve global config path (no home dir)")
		}
		return gp, filepath.Dir(gp), "global", nil
	}
	repoRoot, err := resolveRepo(repoFlag)
	if err != nil {
		return "", "", "", err
	}
	return filepath.Join(repoRoot, ".treeman.yaml"), repoRoot, "repo", nil
}

// persistConfigBody writes a patched config body. The repo layer goes
// through the daemon (single writer + repo reload); the global layer
// has no repo to reload, so it snapshots the previous content and
// atomic-writes in-process — the same path the MCP scoped tools take.
func persistConfigBody(ctx context.Context, histRoot, path string, body []byte, global bool) error {
	if !global {
		return writeConfig(ctx, histRoot, path, body)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	prev, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return fmt.Errorf("read %s to snapshot it before the write: %w", path, err)
	default:
		if err := snapshotConfig(ctx, histRoot, path, prev); err != nil {
			return err
		}
	}
	return atomicfile.Write(path, body, 0o600)
}

func snapshotConfig(ctx context.Context, histRoot, path string, prev []byte) error {
	st, err := openDefaultStore(ctx)
	if err != nil {
		return fmt.Errorf("open the store to snapshot %s before the write: %w", path, err)
	}
	defer func() { _ = st.Close() }()
	if _, err := st.SnapshotConfig(ctx, histRoot, path, prev); err != nil {
		return fmt.Errorf("snapshot %s before the write: %w", path, err)
	}
	return nil
}

// openDefaultStore opens the default SQLite event store.
func openDefaultStore(ctx context.Context) (*store.Store, error) {
	p, err := store.DefaultDBPath()
	if err != nil {
		return nil, fmt.Errorf("resolve the treeman store path: %w", err)
	}
	st, err := store.Open(ctx, p)
	if err != nil {
		return nil, fmt.Errorf("open the treeman store %s: %w", p, err)
	}
	return st, nil
}

// parseOlderThan accepts "24h" / "7d" / RFC3339. For durations the
// cutoff is interpreted as "older than now-d".
func parseOlderThan(s string) (time.Time, error) {
	if len(s) > 1 && s[len(s)-1] == 'd' {
		if d, err := time.ParseDuration(s[:len(s)-1] + "h"); err == nil {
			return time.Now().Add(-d * 24), nil
		}
	}
	if d, err := time.ParseDuration(s); err == nil {
		return time.Now().Add(-d), nil
	}
	for _, f := range []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.Parse(f, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("unrecognised older-than %q", s)
}
