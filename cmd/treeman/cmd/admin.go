package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/urfave/cli/v3"
	"go.yaml.in/yaml/v4"

	"github.com/stubbedev/treeman/internal/atomicfile"
	"github.com/stubbedev/treeman/internal/clierr"
	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/daemon"
	"github.com/stubbedev/treeman/internal/gitcmd"
	"github.com/stubbedev/treeman/internal/resolve"
	"github.com/stubbedev/treeman/internal/shellenv"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/snapshot"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/ui"
	"github.com/stubbedev/treeman/internal/wtreg"
	"github.com/stubbedev/treeman/internal/yamlpatch"
	"github.com/stubbedev/treeman/pkg/cliout"
	"github.com/stubbedev/treeman/pkg/rpc"
)

// RegistryCmd — `treeman registry {list,repair,remove,register,unregister}`
// exposes the SQLite worktree registry.
func RegistryCmd() *cli.Command {
	return &cli.Command{
		Name:  "registry",
		Usage: "SQLite worktree-registry maintenance",
		Commands: []*cli.Command{
			RegistryListCmd(),
			withResult[cliout.RegistryRepair](&cli.Command{
				Name:  "repair",
				Usage: "reconcile the SQLite registry with `git worktree list` (register drift / mark missing)",
				Action: func(ctx context.Context, c *cli.Command) error {
					repoRoot, err := resolveRepo()
					if err != nil {
						return err
					}
					if err := gitcmd.Run(ctx, repoRoot, "worktree", "prune"); err != nil {
						return fmt.Errorf("prune stale git worktree entries of %s: %w", repoRoot, err)
					}
					var res wtreg.RepairResult
					if err := taskResult(ctx, rpc.Task{Type: rpc.TaskRegistryRepair, RepoPath: repoRoot}, &res); err != nil {
						return err
					}
					out := ui.OutputFrom(ctx)
					for _, m := range res.Moved {
						out.Success("moved %s -> %s (slug %s and its databases kept)", m.From, m.To, m.Slug)
					}
					for _, p := range res.Registered {
						out.Success("registered %s", p)
					}
					for _, p := range res.Unregistered {
						out.Success("unregistered %s", p)
					}
					for _, e := range res.Errors {
						out.Warn("%s", e)
					}
					if len(res.Registered)+len(res.Unregistered)+len(res.Moved) == 0 && len(res.Errors) == 0 {
						out.Info("registry already in sync with git")
					}
					return out.Result(res.JSON(), noText)
				},
			}),
			registryRemove(),
			registryRegister(),
			registryUnregister(),
		},
	}
}

// registryRegister returns `treeman registry register [path]`.
func registryRegister() *cli.Command {
	return withResult[cliout.Worktree](&cli.Command{
		Name:      "register",
		Usage:     "register a worktree path (metadata only)",
		ArgsUsage: "[path]",
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "branch", Aliases: []string{"b"}},
			&cli.StringFlag{
				Name:  "slug",
				Usage: "adopt this slug (and so the databases named after it), e.g. the old slug of a worktree registered anew after a move",
			},
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			path := "."
			if c.NArg() >= 1 {
				path = c.Args().First()
			}
			path, err := absPath(path)
			if err != nil {
				return err
			}
			repoRoot, err := resolveRepo()
			if err != nil {
				repoRoot, err = DiscoverRepoRoot(path)
				if err != nil {
					return err
				}
			}
			params := map[string]string{rpc.ParamBranch: c.String("branch")}
			if v := c.String("slug"); v != "" {
				sl, err := slug.Parse(v)
				if err != nil {
					return err
				}
				params[rpc.ParamSlug] = sl.Value
			}
			task := rpc.Task{
				Type: rpc.TaskWorktreeRegister, RepoPath: repoRoot, WorktreePath: path,
				Params: params,
			}
			var r wtreg.RegisterResult
			if err := taskResult(ctx, task, &r); err != nil {
				return err
			}
			if r.MovedFrom != "" {
				ui.OutputFrom(ctx).Success("moved the registration of %s to %s (slug and databases kept)", r.MovedFrom, path)
			}
			return printWorktree(ctx, path)
		},
	})
}

// registryUnregister returns `treeman registry unregister [path]`.
func registryUnregister() *cli.Command {
	return withResult[cliout.Unregistration](&cli.Command{
		Name:      "unregister",
		Usage:     "mark a worktree deleted in SQLite without touching git",
		ArgsUsage: "[path]",
		Action: func(ctx context.Context, c *cli.Command) error {
			path := "."
			if c.NArg() >= 1 {
				path = c.Args().First()
			}
			path, err := absPath(path)
			if err != nil {
				return err
			}
			task := rpc.Task{Type: rpc.TaskWorktreeUnregister, WorktreePath: path}
			var r cliout.Unregistration
			if err := taskResult(ctx, task, &r); err != nil {
				return err
			}
			out := ui.OutputFrom(ctx)
			out.Success("unregistered %s (git worktree untouched)", r.Path)
			return out.Result(r, func(w io.Writer) { printLines(w, []string{r.Path}) })
		},
	})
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
	return withResult[cliout.RegistryRemoval](&cli.Command{
		Name:  "remove",
		Usage: "drop a repo from the SQLite registry (stops watchers, removes tracking rows; leaves external state alone)",
		Description: `Refuses by default when any worktree row under the repo is still
active (deleted_at IS NULL) — that almost always means running
services, on-disk checkouts, or per-worktree databases. Pass --force
to remove anyway; this only deletes registry rows and never destroys
external resources.

Examples:
  treeman -C /abs/path registry remove
  treeman -C /abs/path registry remove --force
  treeman -C /abs/path registry remove --yes`,
		Flags: []cli.Flag{
			&cli.BoolFlag{Name: "force", Usage: "remove even when active worktrees exist"},
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			repoRoot, err := resolveRepo()
			if err != nil {
				return err
			}
			force := c.Bool("force")
			if err := ui.RequireConfirmation(fmt.Sprintf("remove %s from the treeman registry?", repoRoot), ui.AnswerNo); err != nil {
				return err
			}

			// Daemon path first — preferred so live watchers stop in
			// the same process. Falls back to direct SQLite when the
			// daemon socket isn't there.
			done, err := registryRemoveViaDaemon(ctx, repoRoot, force)
			if err != nil {
				return err
			}
			if done {
				return printRegistryRemoval(ctx, repoRoot, "via daemon")
			}

			st, err := openDefaultStore(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = st.Close() }()
			repoID, err := daemon.RemovableRepo(ctx, st, repoRoot, force)
			if err != nil {
				return err
			}
			if err := st.RemoveRepo(ctx, repoID); err != nil {
				return err
			}
			return printRegistryRemoval(ctx, repoRoot, "direct SQLite")
		},
	})
}

func printRegistryRemoval(ctx context.Context, repoRoot, via string) error {
	out := ui.OutputFrom(ctx)
	out.Success("removed %s from registry (%s)", repoRoot, via)
	return out.Result(cliout.RegistryRemoval{Repo: repoRoot}, noText)
}

func registryRemoveViaDaemon(ctx context.Context, repoRoot string, force bool) (bool, error) {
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
		ui.OutputFrom(ctx).Warn("daemon RPC failed (%v) — falling back to direct SQLite", err)
		return false, nil
	}
	if err := resp.Failure(); err != nil {
		return false, fmt.Errorf("daemon: %w", err)
	}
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
			withResult[cliout.Snapshots](&cli.Command{
				Name:   "list",
				Usage:  "list cached snapshots (template DBs) for this repo",
				Action: snapshotsListAction,
			}),
			snapshotsPruneCmd(),
			withResult[cliout.SnapshotsPurge](&cli.Command{
				Name:  "purge",
				Usage: "drop every cached snapshot for this repo and force the next prepare to rebuild",
				Flags: waitFlags(),
				Action: func(ctx context.Context, c *cli.Command) error {
					wait, err := waitFrom(c)
					if err != nil {
						return err
					}
					repoRoot, err := resolveRepo()
					if err != nil {
						return err
					}
					task := rpc.Task{
						Type: rpc.TaskSnapshotsPurge, RepoPath: repoRoot,
						InheritedEnv: shellenv.Inherited(),
					}
					return runResultTask[cliout.SnapshotsPurge](ctx, task, wait, "snapshots purge")
				},
			}),
		},
	}
}

func snapshotsListAction(ctx context.Context, _ *cli.Command) error {
	out := ui.OutputFrom(ctx)
	repoRoot, err := resolveRepo()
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
	doc := cliout.Snapshots{Repo: repoRoot, Snapshots: []cliout.Snapshot{}, MysqlTemplates: []cliout.MysqlTemplate{}}
	if repoID == 0 {
		out.Info("no snapshots recorded for %s", repoRoot)
		return out.Result(doc, noText)
	}
	cands, err := st.ListSnapshotsForRepo(ctx, repoID)
	if err != nil {
		return err
	}
	// Pre-warmed spare pools are engine-side only (no SQLite rows) —
	// count them here so `prewarm` users can see their pools without
	// psql. An unreachable engine leaves the count unknown, and says so.
	spares, err := snapshotSpares(ctx, repoRoot, cands)
	if err != nil {
		out.Warn("count the pre-warmed spares of %s: %v", repoRoot, err)
	}
	templates, err := mysqlTemplateRows(ctx, st, repoID)
	if err != nil {
		return err
	}
	for _, sc := range cands {
		snap := cliout.Snapshot{
			Engine: sc.Engine, Template: sc.TemplateName, SourceDB: sc.SourceDB,
			Fingerprint: sc.Fingerprint, Connection: cliout.String(sc.Connection),
		}
		if n, ok := spares[sc.TemplateName]; ok {
			snap.Spares = &n
		}
		doc.Snapshots = append(doc.Snapshots, snap)
	}
	for _, tpl := range templates {
		doc.MysqlTemplates = append(doc.MysqlTemplates, cliout.MysqlTemplate{
			Fingerprint: tpl.Fingerprint,
			CreatedAt:   cliout.UnixMilli(tpl.CreatedAt),
			LastUsedAt:  cliout.UnixMilli(tpl.LastUsedAt),
			Bytes:       tpl.SizeBytes,
		})
	}
	if len(cands) == 0 && len(templates) == 0 {
		out.Info("no snapshots cached for %s", repoRoot)
	}
	return out.Result(doc, func(io.Writer) {
		renderSnapshotTable(out, doc.Snapshots)
		renderMysqlTemplateTable(out, templates)
	})
}

// snapshotSpares counts the pre-warmed spare copies of each template.
func snapshotSpares(ctx context.Context, repoRoot string, cands []store.SnapshotEvictionCandidate) (map[string]int, error) {
	cfg, err := resolve.LoadResolved(repoRoot)
	if err != nil {
		return nil, err
	}
	return snapshot.SpareCounts(ctx, &cfg, cands)
}

func renderSnapshotTable(out *ui.Output, snaps []cliout.Snapshot) {
	if len(snaps) == 0 {
		return
	}
	t := ui.NewTable("ENGINE", "TEMPLATE", "SOURCE_DB", "SPARES", "FINGERPRINT")
	for _, sn := range snaps {
		spareCol := "-"
		if sn.Spares != nil {
			spareCol = strconv.Itoa(*sn.Spares)
		}
		t.Row(ui.Cyan(sn.Engine), sn.Template, sn.SourceDB, spareCol, ui.Dim(sn.Fingerprint))
	}
	out.Table(t)
}

func renderMysqlTemplateTable(out *ui.Output, templates []mysqlTemplateRow) {
	if len(templates) == 0 {
		return
	}
	t := ui.NewTable("MYSQL TEMPLATE DATADIR", "AGE", "LAST_USED", "SIZE")
	for _, tpl := range templates {
		t.Row(tpl.Fingerprint, lastLabel(0, tpl.CreatedAt), lastLabel(0, tpl.LastUsedAt), humanBytes(tpl.SizeBytes))
	}
	out.Table(t)
}

type mysqlTemplateRow struct {
	store.MysqlTemplate
	SizeBytes int64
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
	return withResult[cliout.SnapshotsPrune](&cli.Command{
		Name:  "prune",
		Usage: "delete snapshot rows whose engine-side template no longer exists (orphans); live templates untouched",
		Flags: waitFlags(),
		Action: func(ctx context.Context, c *cli.Command) error {
			wait, err := waitFrom(c)
			if err != nil {
				return err
			}
			repoRoot, err := resolveRepo()
			if err != nil {
				return err
			}
			task := rpc.Task{
				Type: rpc.TaskSnapshotsPrune, RepoPath: repoRoot,
				InheritedEnv: shellenv.Inherited(),
			}
			return runResultTask[cliout.SnapshotsPrune](ctx, task, wait, "snapshots prune")
		},
	})
}

// logsPurge is registered as a subcommand of `treeman logs`. Lives
// here so the read-only logs file stays focused on query paths.
func logsPurge() *cli.Command {
	return withResult[cliout.LogsPurge](&cli.Command{
		Name:  "purge",
		Usage: "delete event-log rows by filter (at least one filter required)",
		Description: `At least one filter must be supplied so an unfiltered call can
never wipe the whole table.

  treeman logs purge --older-than 30d
  treeman logs purge --worktree PROJ-1234
  treeman logs purge --level debug --older-than 7d`,
		Flags: []cli.Flag{
			repoFilterFlag("events"),
			worktreeFilterFlag(),
			&cli.StringFlag{Name: "older-than", Usage: "duration (24h, 7d) or RFC3339 cutoff"},
			&cli.StringSliceFlag{Name: "level", Aliases: []string{"l"}},
			&cli.StringSliceFlag{Name: "event-type", Aliases: []string{"t"}},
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
			if r := c.String(repoFilterFlagName); r != "" {
				repoAbs, err := absPath(r)
				if err != nil {
					return err
				}
				params[rpc.ParamRepo] = repoAbs
			}
			if w := c.String("worktree"); w != "" {
				st, err := openSharedStore(ctx)
				if err != nil {
					return err
				}
				row, err := targetWorktree(ctx, st, w)
				if err != nil {
					return err
				}
				params[rpc.ParamWorktreeID] = strconv.FormatInt(row.ID, 10)
			}
			var r cliout.LogsPurge
			if err := taskResult(ctx, rpc.Task{Type: rpc.TaskLogsPurge, Params: params}, &r); err != nil {
				return err
			}
			out := ui.OutputFrom(ctx)
			out.Success("removed %d event row(s)", r.RowsRemoved)
			return out.Result(r, noText)
		},
	})
}

// configSet returns the `treeman config set` subcommand. Wired into
// ConfigCmd by misc.go.
func configSet() *cli.Command {
	return withResult[cliout.ConfigChange](&cli.Command{
		Name:      "set",
		Usage:     "patch a single field of .treeman.yaml by dotted path (preserves comments + key order)",
		ArgsUsage: "<path> <value>",
		Description: `<value> is parsed as JSON when possible (so 30, true, "x", ["a","b"] all
work) and falls back to a literal string otherwise.

Examples:
  treeman config set stores.app.engine mariadb
  treeman config set files.vendor link
  treeman config set --global snapshots.gc_interval_minutes 30`,
		Flags: []cli.Flag{
			&cli.BoolFlag{Name: "global", Usage: "edit the user-global ~/.config/treeman/config.yaml instead of .treeman.yaml"},
		},
		Action: func(ctx context.Context, c *cli.Command) error {
			if c.NArg() < 2 {
				return clierr.Usagef("%s are required", c.ArgsUsage)
			}
			path := c.Args().Get(0)
			rawValue := c.Args().Get(1)
			p, histRoot, layer, err := resolveConfigScope(c.Bool("global"))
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
			previous, err := nodeValue(prev)
			if err != nil {
				return fmt.Errorf("decode the previous value of %s: %w", path, err)
			}
			change := cliout.ConfigChange{File: p, Scope: layer, Key: path, Previous: previous, Value: value}
			if err := reportConfigChange(ui.OutputFrom(ctx), change); err != nil {
				return err
			}
			return ui.OutputFrom(ctx).Result(change, noText)
		},
	})
}

// reportConfigChange says on stderr what a config set changed.
func reportConfigChange(out *ui.Output, change cliout.ConfigChange) error {
	value, err := json.Marshal(change.Value)
	if err != nil {
		return fmt.Errorf("encode the new value of %s: %w", change.Key, err)
	}
	if change.Previous == nil {
		out.Success("set %s = %s (new key)", change.Key, value)
		return nil
	}
	previous, err := json.Marshal(change.Previous)
	if err != nil {
		return fmt.Errorf("encode the previous value of %s: %w", change.Key, err)
	}
	out.Success("set %s: %s → %s", change.Key, previous, value)
	return nil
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
	if _, err := config.Parse(body, p); err != nil {
		return nil, nil, nil, fmt.Errorf("validation failed — patched file would not parse as config.Config: %w", err)
	}
	return body, prev, value, nil
}

// nodeValue decodes a patched-over node into the value it holds; nil
// for a new key.
func nodeValue(prev *yaml.Node) (any, error) {
	if prev == nil {
		return nil, nil
	}
	var v any
	if err := prev.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

// resolveConfigScope picks the config file a scoped write/read targets
// — the repo `.treeman.yaml` (default) or, with --global, the
// user-global config — mirroring the MCP tools' resolveConfigTarget so
// both surfaces agree on path rules and generation-history keying
// (the global config is keyed by its own parent dir).
func resolveConfigScope(global bool) (path, histRoot, layer string, err error) {
	if global {
		gp, ok := config.GlobalConfigPath()
		if !ok {
			return "", "", "", errors.New("cannot resolve global config path (no home dir)")
		}
		return gp, filepath.Dir(gp), "global", nil
	}
	repoRoot, err := resolveRepo()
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
