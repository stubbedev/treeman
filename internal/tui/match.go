package tui

import (
	"cmp"
	"slices"
	"strings"
	"unicode"
)

type matchTier int

const (
	tierOrdered matchTier = iota
	tierUnordered
	tierTypo
)

type rankedMatch struct {
	fuzzyMatch
	tier  matchTier
	edits int
}

func compareRank(a, b rankedMatch) int {
	return cmp.Or(
		cmp.Compare(a.tier, b.tier),
		cmp.Compare(a.edits, b.edits),
		cmp.Compare(b.score, a.score),
	)
}

type query struct {
	caseSensitive bool
	terms         [][]rune
	joined        []rune
}

func parseQuery(s string) query {
	fields := strings.Fields(s)
	q := query{
		caseSensitive: strings.ContainsFunc(s, unicode.IsUpper),
		terms:         make([][]rune, 0, len(fields)),
	}
	for _, f := range fields {
		term := []rune(f)
		if !q.caseSensitive {
			term = lowerRunes(term)
		}
		q.terms = append(q.terms, term)
		q.joined = append(q.joined, term...)
	}
	return q
}

func (q query) empty() bool { return len(q.terms) == 0 }

func (q query) match(value []rune) (rankedMatch, bool) {
	if q.empty() {
		return rankedMatch{}, true
	}
	if fm, ok := fuzzyMatchV2(q.caseSensitive, value, q.joined); ok {
		return rankedMatch{fuzzyMatch: fm, tier: tierOrdered}, true
	}
	r := rankedMatch{tier: tierUnordered}
	for _, term := range q.terms {
		if fm, ok := fuzzyMatchV2(q.caseSensitive, value, term); ok {
			r.score += fm.score
			r.positions = append(r.positions, fm.positions...)
			continue
		}
		am, ok := approxMatch(q.caseSensitive, value, term, maxEdits(len(term)))
		if !ok {
			return rankedMatch{}, false
		}
		r.tier = tierTypo
		r.edits += am.edits
		r.score += am.score
		r.positions = append(r.positions, am.positions...)
	}
	slices.Sort(r.positions)
	r.positions = slices.Compact(r.positions)
	return r, true
}

func maxEdits(termLen int) int {
	switch {
	case termLen <= 3:
		return 0
	case termLen <= 7:
		return 1
	default:
		return 2
	}
}

type approx struct {
	fuzzyMatch
	edits int
}

type editMatrix struct {
	pattern, text []rune
	width         int
	d             []int
}

func approxMatch(caseSensitive bool, value, pattern []rune, limit int) (approx, bool) {
	if limit == 0 || len(pattern) == 0 || len(value)*len(pattern) > maxFuzzyMatrix {
		return approx{}, false
	}
	e := newEditMatrix(caseSensitive, value, pattern)
	end := e.bestEnd()
	edits := e.at(len(pattern), end)
	if edits > limit {
		return approx{}, false
	}
	positions := e.backtrace(end)
	return approx{
		score: len(positions) * scoreMatch, positions: positions,
		edits: edits,
	}, true
}

func newEditMatrix(caseSensitive bool, value, pattern []rune) *editMatrix {
	m, n := len(pattern), len(value)
	e := &editMatrix{pattern: pattern, text: make([]rune, n), width: n + 1, d: make([]int, (m+1)*(n+1))}
	for j, r := range value {
		e.text[j] = foldRune(r, caseSensitive)
	}
	for i := 1; i <= m; i++ {
		e.d[i*e.width] = i
		for j := 1; j <= n; j++ {
			best := min(e.at(i-1, j)+1, e.at(i, j-1)+1, e.at(i-1, j-1)+e.substitution(i, j))
			if e.transposed(i, j) {
				best = min(best, e.at(i-2, j-2)+1)
			}
			e.d[i*e.width+j] = best
		}
	}
	return e
}

func (e *editMatrix) at(i, j int) int { return e.d[i*e.width+j] }

func (e *editMatrix) substitution(i, j int) int {
	if e.pattern[i-1] == e.text[j-1] {
		return 0
	}
	return 1
}

func (e *editMatrix) transposed(i, j int) bool {
	p, t := e.pattern, e.text
	return i > 1 && j > 1 && p[i-1] == t[j-2] && p[i-2] == t[j-1] && p[i-1] != p[i-2]
}

func (e *editMatrix) bestEnd() int {
	m, end := len(e.pattern), 0
	for j := 1; j < e.width; j++ {
		if e.at(m, j) < e.at(m, end) {
			end = j
		}
	}
	return end
}

func (e *editMatrix) backtrace(end int) []int {
	positions := make([]int, 0, len(e.pattern))
	i, j := len(e.pattern), end
	for i > 0 {
		here := e.at(i, j)
		switch {
		case j > 0 && e.substitution(i, j) == 0 && here == e.at(i-1, j-1):
			positions = append(positions, j-1)
			i, j = i-1, j-1
		case e.transposed(i, j) && here == e.at(i-2, j-2)+1:
			positions = append(positions, j-1, j-2)
			i, j = i-2, j-2
		case j > 0 && here == e.at(i-1, j-1)+1:
			i, j = i-1, j-1
		case here == e.at(i-1, j)+1:
			i--
		default:
			j--
		}
	}
	slices.Reverse(positions)
	return positions
}

func lowerRunes(runes []rune) []rune {
	out := make([]rune, len(runes))
	for i, r := range runes {
		out[i] = unicode.ToLower(r)
	}
	return out
}
