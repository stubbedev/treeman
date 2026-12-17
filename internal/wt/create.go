package wt

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bmatcuk/doublestar/v4"

	"github.com/stubbedev/treeman/internal/config"
	"github.com/stubbedev/treeman/internal/gitcmd"
	"github.com/stubbedev/treeman/internal/gitenv"
	"github.com/stubbedev/treeman/internal/patcher"
	"github.com/stubbedev/treeman/internal/ports"
	"github.com/stubbedev/treeman/internal/prepare"
	"github.com/stubbedev/treeman/internal/resolve"
	"github.com/stubbedev/treeman/internal/slug"
	"github.com/stubbedev/treeman/internal/store"
	"github.com/stubbedev/treeman/internal/template"
)

// CreateRequest is the input to Create. RepoRoot must be absolute
// (the caller already resolved --repo / cwd discovery).
type CreateRequest struct {
	RepoRoot    string
	Branch      string
	From        string // base branch override; empty = origin/HEAD
	Path        string // explicit worktree path; empty = derive
	NoFetch     bool
	SkipHooks   bool
	SkipPrepare bool
	Env         map[string]string
}

// CreateStatus categorizes the terminal state of a Create call.
type CreateStatus string

const (
	// CreatedQueued — git add + register succeeded and the daemon
	// accepted the finalize dispatch. Status lines for the heavy
	// tail will appear in the daemon log.
	CreatedQueued CreateStatus = "queued"
	// CreatedNoop — destination already existed and matches an
	// active registry row on the requested branch. No work done.
	CreatedNoop CreateStatus = "noop"
	// CreatedNoFinalize — SkipHooks set, or no hooks/databases
	// configured. Worktree exists, no tail dispatched.
	CreatedNoFinalize CreateStatus = "no_finalize"
	// CreatedReady — the hooks+prepare tail completed before the
	// create returned: the caller asked to wait, or no daemon was
	// reachable to run it detached.
	CreatedReady CreateStatus = "ready"
	// CreatedDormant — the checkout tail completed before the create
	// returned and left the worktree dormant: its setup runs on first
	// use.
	CreatedDormant CreateStatus = "dormant"
)

const (
	// SetupOnFirstUse says when a dormant worktree's setup runs.
	SetupOnFirstUse = "setup runs on first use"
	// DormantMessage is the message of a finalize that left the
	// worktree dormant.
	DormantMessage = "checkout ready; " + SetupOnFirstUse
)

// CreateResult is the structured outcome of a Create call. Status
// is always set; LogPath is retained for the MCP surface but is unused
// now that the daemon is the sole finalize worker.
//
// JSON tags are snake_case to match the rest of the MCP tool surface
// (callers parse this directly off MCP's structuredContent).
type CreateResult struct {
	WtPath     string            `json:"wt_path"`
	Slug       string            `json:"slug"`
	RepoID     int64             `json:"repo_id"`
	WorktreeID int64             `json:"worktree_id"`
	Status     CreateStatus      `json:"status"`
	LogPath    string            `json:"log_path,omitempty"`
	Ports      map[string]uint16 `json:"ports,omitempty"`
}

// Create runs the full worktree-create lifecycle: git worktree add,
// patch application, sqlite registration, and dispatch of the
// hooks+prepare tail to the daemon (hard-fails if the daemon is
// unreachable — there is no shell-spawn fallback).
//
// Output (status lines) is routed through sink so the CLI can color
// + redirect them while MCP receives only the structured result.
//
// The caller is responsible for resolving req.RepoRoot to an
// absolute path before calling.
func Create(ctx context.Context, req CreateRequest, sink Sink) (CreateResult, error) {
	if sink == nil {
		sink = NoopSink{}
	}
	if err := req.validate(); err != nil {
		return CreateResult{}, err
	}
	st, err := openSharedDefaultStore(ctx)
	if err != nil {
		return CreateResult{}, err
	}

	res, tail, err := CreateInStore(ctx, req, st, sink)
	if err != nil {
		return res, err
	}
	if tail.Refresh != nil {
		if err := tail.Refresh.Apply(ctx, req.RepoRoot, res.WtPath); err != nil {
			sink.Warn("%v", err)
		}
	}
	if !tail.Finalize {
		return res, nil
	}
	return finishCreate(ctx, req, res, sink)
}

func (r CreateRequest) validate() error {
	if r.Branch == "" {
		return errors.New("branch is required")
	}
	if r.RepoRoot == "" {
		return errors.New("repo_root is required")
	}
	return nil
}

// CreateTail is the work CreateInStore leaves for its caller to run off
// the create's latency path: the base refresh, then the hooks+prepare
// finalize.
type CreateTail struct {
	Finalize bool
	Refresh  *BaseRefresh
}

// BaseRefresh describes a new branch seeded from the local, possibly
// stale, origin/<Remote> at commit Seed without fetching first, so the
// create never waits on the network.
type BaseRefresh struct {
	Remote string
	Seed   string
}

// Apply fetches origin/<Remote> and fast-forwards the worktree onto it
// while its branch still sits at the seed commit, so the branch starts
// from the current upstream tip. A branch the user has already moved is
// left alone.
func (r BaseRefresh) Apply(ctx context.Context, repoRoot, wtPath string) error {
	if _, err := gitcmd.OutputRW(ctx, repoRoot, false, "fetch", "--quiet", "origin", r.Remote); err != nil {
		return fmt.Errorf("refresh the base of %s: %w", wtPath, err)
	}
	head, err := gitcmd.String(ctx, wtPath, "rev-parse", "HEAD")
	if err != nil {
		return fmt.Errorf("refresh the base of %s: %w", wtPath, err)
	}
	if head != r.Seed {
		return nil
	}
	if _, err := gitcmd.OutputRW(ctx, wtPath, false, "merge", "--ff-only", "--quiet", "origin/"+r.Remote); err != nil {
		return fmt.Errorf("fast-forward %s onto origin/%s: %w", wtPath, r.Remote, err)
	}
	return nil
}

// CreateInStore is the store-injected core of worktree creation: git
// worktree add + SQLite registration + port allocation, against the
// supplied store (which it does NOT close — the caller owns it). It
// neither fetches the base nor dispatches the hooks+prepare tail; it
// returns both as the CreateTail for the caller to run. This is the
// entry point the daemon's worktree_create task uses with its warm
// store, so the registration write lands on the single daemon writer.
//
// Terminal-status cases (noop, no_finalize) set res.Status and leave
// tail.Finalize false; the "caller should finalize" case leaves
// res.Status empty and sets tail.Finalize.
func CreateInStore(ctx context.Context, req CreateRequest, st *store.Store, sink Sink) (CreateResult, CreateTail, error) {
	if sink == nil {
		sink = NoopSink{}
	}
	if err := req.validate(); err != nil {
		return CreateResult{}, CreateTail{}, err
	}

	cfg, err := resolve.LoadResolved(req.RepoRoot)
	if err != nil {
		return CreateResult{}, CreateTail{}, err
	}

	wtPath := req.Path
	if wtPath == "" {
		wtPath = filepath.Join(WorktreesRoot(cfg, req.RepoRoot), req.Branch)
	} else if !filepath.IsAbs(wtPath) {
		wtPath = filepath.Join(req.RepoRoot, wtPath)
	}

	// Idempotency: if the dest exists and matches what we'd create
	// (linked worktree on the requested branch, registered in
	// SQLite), treat the call as a no-op so scripts can retry safely.
	if _, err := os.Stat(wtPath); err == nil {
		existing, err := IsMatchingExistingWorktree(ctx, req.RepoRoot, wtPath, req.Branch)
		if err != nil {
			return CreateResult{}, CreateTail{}, err
		}
		if existing {
			sink.Info("worktree already exists at %s on %s — no-op", wtPath, req.Branch)
			return CreateResult{WtPath: wtPath, Status: CreatedNoop}, CreateTail{}, nil
		}
		if gitenv.IsGitWorktree(wtPath) {
			return CreateResult{}, CreateTail{}, fmt.Errorf("destination path already exists: %s", wtPath)
		}
		moved, err := moveAsideDirOnlyLeftover(WorktreesRoot(cfg, req.RepoRoot), wtPath, sink)
		if err != nil {
			return CreateResult{}, CreateTail{}, err
		}
		if !moved {
			return CreateResult{}, CreateTail{}, fmt.Errorf(
				"destination %s exists but is not a git worktree (leftover from an earlier teardown?) "+
					"— move it aside or remove it, then re-run", wtPath)
		}
	}
	if err := os.MkdirAll(filepath.Dir(wtPath), 0o755); err != nil {
		return CreateResult{}, CreateTail{}, err
	}

	refresh, err := addGitWorktree(ctx, req, &wtPath)
	if err != nil {
		return CreateResult{}, CreateTail{}, err
	}

	sl := slug.For(wtPath, req.Branch)

	// Register the worktree row + allocate ports up front. File bring-in
	// (worktrees.links / .copies) and patch render run in the daemon
	// finalize tail so the CLI never blocks on a recursive copy; the row
	// + ports must exist first because the daemon keys its work off them.
	reg, err := registerAndAllocate(ctx, req, &cfg, wtPath, sl, st)
	if err != nil {
		return CreateResult{}, CreateTail{}, err
	}
	tplCtx, err := prepare.WithDatabases(ctx, &cfg, template.FromSlug(sl, cfg.RedisDBRange()).WithPorts(reg.portMap), wtPath, st, reg.wtID)
	if err != nil {
		return CreateResult{}, CreateTail{}, err
	}

	sink.OK("created worktree #%d slug=%s path=%s", reg.wtID, sl.Value, wtPath)
	if summary := ports.FormatSummary(reg.allocs); summary != "" {
		sink.Info("%s", summary)
	}

	result := CreateResult{
		WtPath:     wtPath,
		Slug:       sl.Value,
		RepoID:     reg.repoID,
		WorktreeID: reg.wtID,
		Ports:      reg.portMap,
	}

	result, finalize, err := resolveCreateTail(ctx, &cfg, req, wtPath, tplCtx, result, sink)
	return result, CreateTail{Finalize: finalize, Refresh: refresh}, err
}

// resolveCreateTail decides the terminal create outcome after the row +
// ports exist: SkipHooks runs the bring-in + patch inline (no daemon
// tail) and reports no_finalize; an otherwise-empty config reports
// no_finalize too; anything that needs hooks/copies/patches/prepare
// reports needsFinalize=true so the caller runs FinalizeWorktree.
func resolveCreateTail(
	ctx context.Context,
	cfg *config.Config,
	req CreateRequest,
	wtPath string,
	tplCtx template.Context,
	result CreateResult,
	sink Sink,
) (CreateResult, bool, error) {
	if req.SkipHooks {
		if err := bringInAndPatch(ctx, cfg, req.RepoRoot, wtPath, tplCtx, sink); err != nil {
			return result, false, err
		}
		result.Status = CreatedNoFinalize
		return result, false, nil
	}
	if !createNeedsWork(cfg, req) {
		result.Status = CreatedNoFinalize
		return result, false, nil
	}
	// Frontload the patch phase. The caller's shell gets control the
	// moment Create returns (`gwt` cd's straight into the worktree), so
	// leaving patches to the daemon tail means an interactive `git
	// status` can catch the file mid-flight: patched bytes on disk,
	// filter not yet wired, index stat cache not yet refreshed — i.e. a
	// dirty worktree the user did nothing to dirty. Doing it here means
	// the tree is already clean when they land in it.
	//
	// The daemon tail repeats this; both halves are idempotent and the
	// repeat is cheap (unchanged content is not rewritten, and
	// EnsureFilter no-ops on already-correct config/attributes).
	frontloadPatches(ctx, cfg, req.RepoRoot, wtPath, tplCtx, sink)
	return result, true, nil
}

// frontloadPatches applies `patches:` + wires the clean/smudge filter
// inline, before the create call returns. Only the `copies:` entries a
// patch actually targets are brought in first (typically `.env`, which
// has to exist before it can be patched); the rest stay on the daemon so
// the CLI never blocks on a vendor/ or node_modules/ copy.
//
// Best-effort: every failure is a warning, never a create error. The
// daemon's finalize tail runs the same two steps right after and is the
// authority on reporting them.
func frontloadPatches(
	ctx context.Context,
	cfg *config.Config,
	repoRoot, wtPath string,
	tplCtx template.Context,
	sink Sink,
) {
	if len(cfg.Patches) == 0 {
		return
	}
	if need := copiesCoveringPatches(cfg); len(need) > 0 {
		if err := BringInFiles(ctx, repoRoot, wtPath, need, "copy", sink); err != nil {
			sink.Warn("copy patch targets: %v", err)
			return
		}
	}
	if err := applyPatches(ctx, cfg.Patches, wtPath, tplCtx, sink); err != nil {
		sink.Warn("apply patches: %v", err)
	}
}

// copiesCoveringPatches returns the `worktrees.copies` entries that
// supply at least one patch target — an exact match, a glob match, or a
// directory entry the target sits under. Anything else is left to the
// daemon's bring-in.
func copiesCoveringPatches(cfg *config.Config) []string {
	out := make([]string, 0, len(cfg.Patches))
	for _, entry := range cfg.Worktrees.Copies {
		for _, p := range cfg.Patches {
			file := filepath.ToSlash(p.File)
			match, _ := doublestar.Match(filepath.ToSlash(entry), file)
			if match || strings.HasPrefix(file, filepath.ToSlash(entry)+"/") {
				out = append(out, entry)
				break
			}
		}
	}
	return out
}

// createNeedsWork reports whether a finalize tail has anything to do.
func createNeedsWork(cfg *config.Config, req CreateRequest) bool {
	return len(cfg.Hooks.OnCreateBeforeEngines) > 0 ||
		len(cfg.Hooks.OnCreateAfterEngines) > 0 ||
		len(cfg.Worktrees.Links) > 0 ||
		len(cfg.Worktrees.Copies) > 0 ||
		len(cfg.Patches) > 0 ||
		(!req.SkipPrepare && len(cfg.Databases) > 0)
}

// bringInAndPatch materializes the per-worktree files `wt create` used to
// handle inline: symlink worktrees.links, copy worktrees.copies, then
// render patches against the allocated ports (tplCtx). Normally this work
// is offloaded to the daemon (FinalizeWorktree) so the CLI never blocks
// on a recursive copy; this inline variant backs the SkipHooks path,
// which dispatches no daemon tail.
func bringInAndPatch(
	ctx context.Context,
	cfg *config.Config,
	repoRoot, wtPath string,
	tplCtx template.Context,
	sink Sink,
) error {
	links, err := LinkPaths(ctx, cfg, repoRoot, wtPath)
	if err != nil {
		return err
	}
	if err := BringInFiles(ctx, repoRoot, wtPath, links, "link", sink); err != nil {
		return err
	}
	if err := BringInFiles(ctx, repoRoot, wtPath, cfg.Worktrees.Copies, "copy", sink); err != nil {
		return err
	}
	return applyPatches(ctx, cfg.Patches, wtPath, tplCtx, sink)
}

// addGitWorktree decides the base ref, runs `git worktree add`, and
// resolves the worktree path to absolute. Mutates *wtPath in place. A
// new branch seeded from origin/<base> returns the BaseRefresh that
// brings it up to date off the latency path.
func addGitWorktree(ctx context.Context, req CreateRequest, wtPath *string) (*BaseRefresh, error) {
	// Clear stale worktree admin entries whose working dir was removed
	// out-of-band — e.g. a prior create whose finalize failed and got
	// reaped, leaving `.git/worktrees/<name>` behind. Without this,
	// `git worktree add` aborts with "fatal: '<branch>' is already
	// checked out at '<gone path>'" (exit 128) even though the dir no
	// longer exists. Best-effort: a prune failure must not block create.
	_ = gitcmd.RunPiped(ctx, req.RepoRoot, nil, nil, "worktree", "prune")

	baseName := req.From
	if baseName == "" {
		baseName = DetectDefaultBranch(ctx, req.RepoRoot)
	}
	base := baseName
	branchExists := gitcmd.Exists(ctx, req.RepoRoot, "refs/heads/"+req.Branch)
	if !branchExists {
		var err error
		if base, err = seedBase(ctx, req.RepoRoot, baseName, req.NoFetch); err != nil {
			return nil, err
		}
	}
	var gitArgs []string
	if branchExists {
		gitArgs = []string{"worktree", "add", *wtPath, req.Branch}
	} else {
		gitArgs = []string{"worktree", "add", "-b", req.Branch, *wtPath, base}
		// A branch forked off another base must not adopt `origin/<base>`
		// as its upstream, or it never reads `[gone]` after its own remote
		// branch is merged and deleted (see gitcmd.RecordBranchBase); the
		// base is recorded in git config instead, below. A remote-only
		// checkout (base == branch) keeps tracking its own origin ref.
		if baseName != req.Branch {
			gitArgs = []string{"worktree", "add", "--no-track", "-b", req.Branch, *wtPath, base}
		}
	}
	// Route git's output to stderr (not stdout) so the --print-path
	// shell idiom — `cd "$(treeman worktree create x --print-path)"` —
	// doesn't ingest "Preparing worktree …" / "HEAD is now at …"
	// lines that git emits on its stdout. Tee stderr through a buffer
	// too: RunPiped streams stderr to the writer and drops it from the
	// returned error, so without this MCP / non-TTY callers see only a
	// bare "exit status 128" instead of git's actual complaint (e.g.
	// "'<branch>' is already checked out at '<path>'").
	var errBuf bytes.Buffer
	if err := gitcmd.RunPiped(ctx, req.RepoRoot, os.Stderr, io.MultiWriter(os.Stderr, &errBuf), gitArgs...); err != nil {
		if tail := strings.TrimSpace(errBuf.String()); tail != "" {
			return nil, fmt.Errorf("git worktree add: %w: %s", err, tail)
		}
		return nil, fmt.Errorf("git worktree add: %w", err)
	}
	if abs, err := filepath.Abs(*wtPath); err == nil {
		*wtPath = abs
	}
	if branchExists {
		return nil, nil
	}
	gitcmd.RecordBranchBase(ctx, req.RepoRoot, req.Branch, baseName)
	if req.NoFetch || base != "origin/"+baseName {
		return nil, nil
	}
	seed, err := gitcmd.String(ctx, *wtPath, "rev-parse", "HEAD")
	if err != nil {
		return nil, fmt.Errorf("read the seed commit of %s: %w", *wtPath, err)
	}
	return &BaseRefresh{Remote: baseName, Seed: seed}, nil
}

// seedBase resolves the ref a new branch forks from without touching the
// network whenever it can: origin/<base> as last fetched, else <base>
// itself. Only a base known nowhere locally is fetched first, since
// there is nothing to seed from otherwise.
func seedBase(ctx context.Context, repoRoot, base string, noFetch bool) (string, error) {
	if RefExistsRemote(ctx, repoRoot, base) {
		return "origin/" + base, nil
	}
	if noFetch || gitcmd.Exists(ctx, repoRoot, base+"^{commit}") {
		return base, nil
	}
	if _, err := gitcmd.OutputRW(ctx, repoRoot, false, "fetch", "--quiet", "origin", base); err != nil {
		return "", fmt.Errorf("base %q is not known locally and fetching it from origin failed: %w", base, err)
	}
	if RefExistsRemote(ctx, repoRoot, base) {
		return "origin/" + base, nil
	}
	return base, nil
}

// registration bundles the derived ids/ports a Create call needs after
// the worktree row is registered.
type registration struct {
	repoID  int64
	wtID    int64
	allocs  []ports.Allocation
	portMap map[string]uint16
}

// registerAndAllocate registers the repo + worktree rows and allocates
// the configured ports against the supplied store (which it does NOT
// own — no open/close here).
func registerAndAllocate(
	ctx context.Context,
	req CreateRequest,
	cfg *config.Config,
	wtPath string,
	sl slug.Slug,
	st *store.Store,
) (registration, error) {
	repoID, err := st.EnsureRepo(ctx, req.RepoRoot, filepath.Base(req.RepoRoot))
	if err != nil {
		return registration{}, err
	}
	wtID, err := st.EnsureWorktree(ctx, repoID, wtPath, sl.Value, req.Branch)
	if err != nil {
		return registration{}, err
	}
	allocs, err := ports.New().Allocate(ctx, st, cfg, repoID, wtID)
	if err != nil {
		return registration{}, fmt.Errorf("port allocation: %w", err)
	}
	portMap := map[string]uint16{}
	for _, a := range allocs {
		portMap[a.Name] = a.Port
	}
	return registration{repoID: repoID, wtID: wtID, allocs: allocs, portMap: portMap}, nil
}

// finishCreate dispatches the hooks+prepare tail for the in-process
// Create path (used by tests + any non-daemon caller): daemon RPC over
// the socket, and a hard error when the daemon is unreachable (no
// shell-spawn fallback). The daemon itself never reaches here — its
// worktree_create task runs FinalizeWorktree directly instead.
func finishCreate(ctx context.Context, req CreateRequest, result CreateResult, sink Sink) (CreateResult, error) {
	if queued := DispatchFinalize(ctx, req.RepoRoot, result.WtPath, req.Env, sink); queued {
		result.Status = CreatedQueued
		return result, nil
	}
	// The worktree + registry row exist, but the daemon — the async
	// finalize worker — could not be reached even after an autostart
	// attempt (see CallWithStart/EnsureDaemon). We do not fork a CLI
	// child to run the tail; report it so the user can start the daemon
	// and re-run finalize.
	return result, fmt.Errorf(
		"daemon unreachable — worktree %q created but setup + prepare did not run; "+
			"start the daemon and run `treeman worktree finalize %s`; %s",
		result.WtPath, result.WtPath, daemonDebugHint())
}

// applyPatches runs every configured top-level patch against the new
// worktree, then wires git's clean/smudge filter for the same files so
// `git pull` can overwrite them without tripping the merge guard.
// Extracted from Create as a mechanical lift of the patch phase.
func applyPatches(ctx context.Context, patches []config.Patch, wtPath string, tplCtx template.Context, sink Sink) error {
	for _, p := range patches {
		res, err := patcher.Apply(p, wtPath, tplCtx)
		if err != nil {
			return err
		}
		if res.Outcome == patcher.Updated {
			sink.Info("patched %s (%s)", filepath.Join(wtPath, res.File), res.Driver)
		}
	}
	if len(patches) > 0 {
		files := make([]string, 0, len(patches))
		for _, p := range patches {
			files = append(files, p.File)
		}
		if err := patcher.EnsureFilter(ctx, wtPath, files); err != nil {
			sink.Warn("install patch filter: %v", err)
		}
	}
	return nil
}

const staleLeftoverPrefix = ".treeman-stale-"

func moveAsideDirOnlyLeftover(worktreesRoot, wtPath string, sink Sink) (bool, error) {
	if !underRoot(wtPath, worktreesRoot) || !onlyDirectories(wtPath) {
		return false, nil
	}
	stale := filepath.Join(filepath.Dir(wtPath),
		fmt.Sprintf("%s%d-%s", staleLeftoverPrefix, time.Now().UnixNano(), filepath.Base(wtPath)))
	if err := os.Rename(wtPath, stale); err != nil {
		return false, fmt.Errorf("move dirs-only leftover %s aside to %s: %w", wtPath, stale, err)
	}
	if err := os.RemoveAll(stale); err != nil {
		sink.Warn("moved dirs-only leftover at %s aside to %s but could not delete it (%v); "+
			"a container bind mount likely recreated it as root — remove it with: sudo rm -rf %s",
			wtPath, stale, err, stale)
		return true, nil
	}
	sink.Info("removed dirs-only leftover at %s (likely recreated by a container bind mount)", wtPath)
	return true, nil
}

// onlyDirectories reports whether root is a directory whose whole tree
// contains no non-directory entries. An unreadable subtree counts as
// "no" so the caller errs on the side of not touching it.
func onlyDirectories(root string) bool {
	clean := true
	err := filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			clean = false
			return fs.SkipAll
		}
		return nil
	})
	return err == nil && clean
}
