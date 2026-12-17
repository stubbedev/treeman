package git_cmd

import (
	"context"
	"fmt"
	"strings"
)

// LocalBranches returns the repo's local branch names as a set, or the
// git error (not a repo / git missing) so a caller can decline to act
// rather than treat "couldn't list" as "every branch is gone".
func LocalBranches(ctx context.Context, repoRoot string) (map[string]struct{}, error) {
	out, err := Output(ctx, repoRoot, "for-each-ref", "--format=%(refname:short)", "refs/heads/")
	if err != nil {
		return nil, fmt.Errorf("list the local branches of %s: %w", repoRoot, err)
	}
	set := map[string]struct{}{}
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		if b := strings.TrimSpace(line); b != "" {
			set[b] = struct{}{}
		}
	}
	return set, nil
}
