package suggest

import (
	"slices"
	"testing"
)

func TestNearest(t *testing.T) {
	candidates := []string{"worktree", "status", "logs", "feature/checkout", "feature/check", "WORKTREES"}
	cases := []struct {
		typed string
		maxN  int
		want  []string
	}{
		{"worktre", 3, []string{"worktree", "WORKTREES"}},
		{"feature/chekout", 1, []string{"feature/checkout"}},
		{"feature/chec", 5, []string{"feature/check", "feature/checkout"}},
		{"zzzzzzzz", 5, []string{}},
	}
	for _, tc := range cases {
		if got := Nearest(tc.typed, candidates, tc.maxN); !slices.Equal(got, tc.want) {
			t.Errorf("Nearest(%q, %d) = %q, want %q", tc.typed, tc.maxN, got, tc.want)
		}
	}
}

func TestLevenshteinFoldsCase(t *testing.T) {
	if d := levenshtein("WT", "wt"); d != 0 {
		t.Errorf("levenshtein(WT, wt) = %d, want 0", d)
	}
	if d := levenshtein("kitten", "sitting"); d != 3 {
		t.Errorf("levenshtein(kitten, sitting) = %d, want 3", d)
	}
}
