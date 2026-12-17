package git_cmd

import (
	"context"
	"strings"
)

// branchBaseKey is the per-branch git config key recording the local base
// branch a treeman-created branch was forked off ("develop"). Stored as
// `branch.<name>.treemanBase` so git drops it together with the rest of the
// branch's config section on `git branch -D`.
//
// Why not the upstream: treeman creates branches with --no-track. Tracking
// the base (`origin/develop`) as the upstream meant a branch pushed without
// `-u` never showed `[gone]` once its remote branch was merged and deleted,
// so the merged-branch prune — and the durable reap riding on it — skipped
// it forever.
const branchBaseKey = "treemanBase"

// RecordBranchBase stores `base` as the base branch of `branch`, with any
// leading "origin/" stripped. Best-effort: a failure only costs the base
// lookup its first tier.
func RecordBranchBase(ctx context.Context, dir, branch, base string) {
	base = strings.TrimPrefix(base, "origin/")
	if branch == "" || base == "" || base == branch {
		return
	}
	_ = RunOptional(ctx, dir, "config", "branch."+branch+"."+branchBaseKey, base)
}

// BranchBase returns the base branch recorded by RecordBranchBase, or ""
// when none was recorded.
func BranchBase(ctx context.Context, dir, branch string) string {
	if branch == "" {
		return ""
	}
	out, err := String(ctx, dir, "config", "--get", "branch."+branch+"."+branchBaseKey)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// ResolveBranchBase returns the local base branch `branch` was forked
// off (e.g. "develop"), or "" when neither source below names a branch
// other than `branch` itself.
//
//  1. The base treeman recorded in git config at create time
//     (RecordBranchBase). treeman creates branches with --no-track, so
//     this is the source for every branch it cut.
//  2. The tracked upstream, remote prefix stripped. Covers branches
//     cut before --no-track (git's `branch.autoSetupMerge=true` set
//     their upstream to `origin/<base>`) and branches cut outside
//     treeman from a remote-tracking start point. A pushed branch
//     tracks its OWN remote (`git push -u` sets `@{upstream}` to
//     `origin/<branch>`); that is not a base and resolves to "".
func ResolveBranchBase(ctx context.Context, dir, branch string) string {
	if branch == "" {
		return ""
	}
	if b := BranchBase(ctx, dir, branch); b != "" && b != branch {
		return b
	}
	out, err := String(ctx, dir, "rev-parse", "--abbrev-ref", branch+"@{upstream}")
	if err != nil || out == "" {
		return ""
	}
	if b := StripRemotePrefix(ctx, dir, out); b != branch {
		return b
	}
	return ""
}

// StripRemotePrefix removes a leading `<remote>/` from `ref` when the
// first path component names a configured git remote. `origin/develop`
// → `develop`; a local ref like `develop` is returned unchanged.
func StripRemotePrefix(ctx context.Context, dir, ref string) string {
	before, after, ok := strings.Cut(ref, "/")
	if !ok {
		return ref
	}
	remotes, err := Output(ctx, dir, "remote")
	if err != nil {
		return ref
	}
	for r := range strings.SplitSeq(strings.TrimSpace(string(remotes)), "\n") {
		if strings.TrimSpace(r) == before {
			return after
		}
	}
	return ref
}
