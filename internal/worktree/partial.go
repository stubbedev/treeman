package worktree

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

func MatchPartial(query string, names []string) []string {
	q := strings.ToLower(query)
	if q == "" {
		return nil
	}
	var out []string
	for _, name := range names {
		if containsSegments(strings.ToLower(name), q) {
			out = append(out, name)
		}
	}
	return out
}

func containsSegments(s, q string) bool {
	first, _ := utf8.DecodeRuneInString(q)
	last, _ := utf8.DecodeLastRuneInString(q)
	for from := 0; from <= len(s)-len(q); {
		at := strings.Index(s[from:], q)
		if at < 0 {
			return false
		}
		start := from + at
		end := start + len(q)
		before, _ := utf8.DecodeLastRuneInString(s[:start])
		after, _ := utf8.DecodeRuneInString(s[end:])
		if segmentEdge(first, before) && segmentEdge(last, after) {
			return true
		}
		_, size := utf8.DecodeRuneInString(s[start:])
		from = start + size
	}
	return false
}

func segmentEdge(edge, neighbour rune) bool {
	return !isWordRune(edge) || !isWordRune(neighbour)
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}
