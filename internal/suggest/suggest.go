// Package suggest ranks known names by how close they are to a word
// the user typed, for "did you mean" hints.
package suggest

import (
	"cmp"
	"slices"
)

// Nearest returns up to maxN of candidates closest to typed by
// case-folded edit distance, nearest first and in candidate order among
// equals. Only candidates within an edit budget of 3, or half the
// length of typed when that is larger, are returned: the goal is "did
// you mean", not a list of unrelated names.
func Nearest(typed string, candidates []string, maxN int) []string {
	type scored struct {
		name string
		d    int
	}
	budget := max(3, len(typed)/2)
	hits := make([]scored, 0, len(candidates))
	for _, name := range candidates {
		if d := levenshtein(typed, name); d <= budget {
			hits = append(hits, scored{name, d})
		}
	}
	slices.SortStableFunc(hits, func(a, b scored) int { return cmp.Compare(a.d, b.d) })
	if len(hits) > maxN {
		hits = hits[:maxN]
	}
	names := make([]string, len(hits))
	for i, h := range hits {
		names[i] = h.name
	}
	return names
}

func levenshtein(a, b string) int {
	la, lb := len(a), len(b)
	if la == 0 {
		return lb
	}
	if lb == 0 {
		return la
	}
	prev := make([]int, lb+1)
	curr := make([]int, lb+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= la; i++ {
		curr[0] = i
		for j := 1; j <= lb; j++ {
			cost := 1
			if asciiFold(a[i-1]) == asciiFold(b[j-1]) {
				cost = 0
			}
			curr[j] = min(prev[j-1]+cost, curr[j-1]+1, prev[j]+1)
		}
		prev, curr = curr, prev
	}
	return prev[lb]
}

func asciiFold(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + 'a' - 'A'
	}
	return b
}
