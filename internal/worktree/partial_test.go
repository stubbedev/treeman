package worktree

import (
	"slices"
	"testing"
)

func TestMatchPartial(t *testing.T) {
	names := []string{
		"feature/KON-14779-open-portal-cf-values-under-thumbnail",
		"feature/KON-147790-other",
		"bugfix/KON-1477",
		"feature/portal-löwe",
		"release/4.3.21",
	}
	for _, tc := range []struct {
		query string
		want  []string
	}{
		{"KON-14779", []string{names[0]}},
		{"kon-14779", []string{names[0]}},
		{"open-portal", []string{names[0]}},
		{"portal", []string{names[0], names[3]}},
		{"port", nil},
		{"KON-1477", []string{names[2]}},
		{"KON-", []string{names[0], names[1], names[2]}},
		{"löwe", []string{names[3]}},
		{"4.3", []string{names[4]}},
		{"", nil},
		{"nothing", nil},
	} {
		if got := MatchPartial(tc.query, names); !slices.Equal(got, tc.want) {
			t.Errorf("MatchPartial(%q) = %q, want %q", tc.query, got, tc.want)
		}
	}
}

func TestMatchPartialFindsALaterSegmentOccurrence(t *testing.T) {
	names := []string{"feature/KON-123/KON-12"}
	if got := MatchPartial("KON-12", names); !slices.Equal(got, names) {
		t.Errorf("MatchPartial = %q, want %q", got, names)
	}
}
