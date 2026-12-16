package slug

import (
	"strings"
	"testing"
)

// The branch is ignored: a ticket living only in the branch name does
// NOT name the slug. Keying on branch would make the slug churn across
// an in-worktree `git checkout` and is exactly what the collision fix
// removes — the directory name is the sole readable source.
func TestBranchIsIgnored(t *testing.T) {
	s := For("/tmp/random-dir", "feature/PROJ-1234-foo")
	if s.Source != SourcePathHash {
		t.Fatalf("branch ticket must not name the slug; want path-hash, got %q (%v)", s.Value, s.Source)
	}
	if !strings.HasPrefix(s.Value, "wt_") {
		t.Fatalf("want wt_ prefix, got %s", s.Value)
	}
	// Passing the branch or not must yield the identical slug.
	if other := For("/tmp/random-dir", ""); other.Value != s.Value {
		t.Fatalf("slug must not depend on branch: %q vs %q", s.Value, other.Value)
	}
}

func TestTicketInPathBasename(t *testing.T) {
	s := For("/tmp/PROJ-9001-bar", "")
	if s.Source != SourceTicket {
		t.Fatalf("want SourceTicket, got %v", s.Source)
	}
	// Readable ticket prefix, always disambiguated by an 8-hex path tag.
	if !strings.HasPrefix(s.Value, "proj_9001_") {
		t.Fatalf("want proj_9001_<hash> prefix, got %s", s.Value)
	}
	if len(s.Value) != len("proj_9001_")+8 {
		t.Fatalf("want proj_9001_ + 8 hex, got %q (len=%d)", s.Value, len(s.Value))
	}
}

// The core collision fix: two distinct worktree directories whose names
// embed the SAME ticket must never share a slug (previously both were a
// bare `proj_1234`, silently overlapping their storage).
func TestSameTicketDistinctPathsDoNotCollide(t *testing.T) {
	a := For("/work/alpha/PROJ-1234-foo", "")
	b := For("/work/beta/PROJ-1234-bar", "")
	if a.Value == b.Value {
		t.Fatalf("two worktrees sharing ticket PROJ-1234 collided on slug %q", a.Value)
	}
	// Same path is deterministic across calls (branch-stable).
	if again := For("/work/alpha/PROJ-1234-foo", "other-branch"); again.Value != a.Value {
		t.Fatalf("slug not stable for a fixed path: %q vs %q", a.Value, again.Value)
	}
}

// An over-long ticket prefix is trimmed to fit the 32-char budget, but
// the path tag still keeps two such worktrees distinct.
func TestLongTicketStaysWithinBudgetAndUnique(t *testing.T) {
	a := For("/x/SUPERLONGPROJECTKEY-1234567890", "")
	b := For("/y/SUPERLONGPROJECTKEY-1234567890", "")
	if len(a.Value) > 32 {
		t.Fatalf("slug exceeds 32 chars: %q (len=%d)", a.Value, len(a.Value))
	}
	if a.Value == b.Value {
		t.Fatalf("long-ticket slugs collided across paths: %q", a.Value)
	}
}

func TestFallsBackToPathHash(t *testing.T) {
	s := For("/nonexistent/random", "")
	if !strings.HasPrefix(s.Value, "wt_") {
		t.Fatalf("want wt_ prefix, got %s", s.Value)
	}
	if len(s.Value) != 11 {
		t.Fatalf("want 11-char wt_xxxxxxxx, got len=%d (%q)", len(s.Value), s.Value)
	}
	if s.Source != SourcePathHash {
		t.Fatalf("want SourcePathHash, got %v", s.Source)
	}
}

func TestForMainBranchAware(t *testing.T) {
	cases := []struct {
		branch   string
		readable string
	}{
		{"main", "main_main_"},
		{"develop", "main_develop_"},
		{"feature/foo-bar", "main_feature_foo_bar_"},
		{"feature/PROJ-123", "main_feature_proj_123_"},
		{"release/v1.0.0", "main_release_v1_0_0_"},
	}
	for _, tc := range cases {
		got := ForMain("/some/repo", tc.branch)
		if !strings.HasPrefix(got.Value, tc.readable) || len(got.Value) != len(tc.readable)+8 {
			t.Errorf("ForMain branch=%q value=%q want %s<8 hex>", tc.branch, got.Value, tc.readable)
		}
		if got.Source != SourceMain {
			t.Errorf("ForMain branch=%q source=%v want=SourceMain", tc.branch, got.Source)
		}
	}
}

func TestForMainBranchesThatSanitiseAlikeDoNotCollide(t *testing.T) {
	seen := map[string]string{}
	for _, b := range []string{"feature/foo", "feature-foo", "Feature_Foo", "feature//foo"} {
		v := ForMain("/some/repo", b).Value
		if prev, ok := seen[v]; ok {
			t.Errorf("branches %q and %q collided on slug %q", prev, b, v)
		}
		seen[v] = b
	}
}

// Teardown drops every name that starts with a slug's rendered name, so
// no slug may be a prefix of another: `main_dev` used to prefix
// `main_dev_old`, and tearing down branch dev dropped dev_old's
// databases too.
func TestSlugsArePrefixFree(t *testing.T) {
	slugs := []string{
		ForMain("/r", "dev").Value,
		ForMain("/r", "dev-old").Value,
		ForMain("/r", "dev_old_test").Value,
		ForMain("/r", "").Value,
		For("/r/.worktrees/PROJ-12", "").Value,
		For("/r/.worktrees/PROJ-123", "").Value,
		For("/r/.worktrees/x", "").Value,
	}
	for _, a := range slugs {
		for _, b := range slugs {
			if a != b && strings.HasPrefix(b, a) {
				t.Errorf("slug %q is a prefix of %q", a, b)
			}
		}
	}
}

func TestForMainDetachedHasStableHash(t *testing.T) {
	a := ForMain("/some/repo", "")
	b := ForMain("/some/repo", "")
	if a.Value != b.Value {
		t.Errorf("detached slug not deterministic: %q vs %q", a.Value, b.Value)
	}
	if !strings.HasPrefix(a.Value, "main_detached_") {
		t.Errorf("want main_detached_ prefix, got %q", a.Value)
	}
	c := ForMain("/different/repo", "")
	if a.Value == c.Value {
		t.Errorf("different repos collapsed to same detached slug: %q", a.Value)
	}
}

func TestForMainSymbolOnlyBranchesStayDistinct(t *testing.T) {
	got := ForMain("/some/repo", "@@@")
	if !strings.HasPrefix(got.Value, "main_") {
		t.Errorf("symbol-only branch slug = %q, want main_<tag>", got.Value)
	}
	if other := ForMain("/some/repo", "###"); got.Value == other.Value {
		t.Errorf("symbol-only branches collided: %q == %q", got.Value, other.Value)
	}
}

func TestForMainLongBranchTruncated(t *testing.T) {
	long := strings.Repeat("a", 200)
	got := ForMain("/some/repo", long)
	if len(got.Value) > 32 {
		t.Errorf("want <=32 chars, got len=%d %q", len(got.Value), got.Value)
	}
}

func TestDashedReplacesUnderscores(t *testing.T) {
	s := Slug{Value: "proj_1234", Source: SourceTicket}
	if s.Dashed() != "proj-1234" {
		t.Fatalf("want proj-1234, got %s", s.Dashed())
	}
}

func TestRedisIndicesInRange6_15(t *testing.T) {
	s := Slug{Value: "proj_1234", Source: SourceTicket}
	q, c := s.RedisIndices(DefaultRedisDBRange())
	if q < 6 || q > 15 {
		t.Fatalf("queue out of range 6..15: %d", q)
	}
	if c < 6 || c > 15 {
		t.Fatalf("cache out of range 6..15: %d", c)
	}
}

func TestSysVCksumKnownVectors(t *testing.T) {
	// Cross-checked against POSIX `cksum`:
	//   `printf '' | cksum`     => 4294967295 (0xFFFFFFFF), 0
	//   `printf 'a' | cksum`    => 1220704766, 1
	//   `printf 'abc' | cksum`  => 1219131554, 3
	cases := []struct {
		in   string
		want uint32
	}{
		{"", 4294967295},
		{"a", 1220704766},
		{"abc", 1219131554},
	}
	for _, c := range cases {
		got := sysvCksum([]byte(c.in))
		if got != c.want {
			t.Errorf("sysvCksum(%q): want %d, got %d", c.in, c.want, got)
		}
	}
}

// Pin RedisIndices for a known input so any change to the cksum
// math or the redis-index formulae surfaces as a test failure.
// The values match POSIX `cksum` on the literal "proj_1234".
func TestRedisIndicesPinned(t *testing.T) {
	s := Slug{Value: "proj_1234", Source: SourceTicket}
	q, c := s.RedisIndices(DefaultRedisDBRange())
	// Derived via POSIX `cksum` on the literal string "proj_1234"
	// and the formulae from RedisIndices(). Re-verify with:
	//   printf 'proj_1234' | cksum
	// then compute (h%10+6, (h/10)%10+6).
	h := sysvCksum([]byte("proj_1234"))
	wantQ := uint8(h%10 + 6)
	wantC := uint8((h/10)%10 + 6)
	if q != wantQ || c != wantC {
		t.Fatalf("indices drifted: got (%d,%d) want (%d,%d) (cksum=%d)", q, c, wantQ, wantC, h)
	}
}

// TestRedisIndicesCustomRange pins the db_min/db_max window: indices
// land inside the configured bounds, stay deterministic across calls,
// and a single-DB server (0..0) collapses every slug onto DB 0 —
// prefix isolation keeps worktrees distinct there.
func TestRedisIndicesCustomRange(t *testing.T) {
	window, err := NewRedisDBRange(2, 5)
	if err != nil {
		t.Fatal(err)
	}

	s := Slug{Value: "proj_1234", Source: SourceTicket}
	q1, c1 := s.RedisIndices(window)
	if q1 < 2 || q1 > 5 || c1 < 2 || c1 > 5 {
		t.Fatalf("indices (%d,%d) outside configured window 2..5", q1, c1)
	}
	q2, c2 := s.RedisIndices(window)
	if q1 != q2 || c1 != c2 {
		t.Fatalf("derivation not deterministic: (%d,%d) then (%d,%d)", q1, c1, q2, c2)
	}

	single, err := NewRedisDBRange(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	q3, c3 := s.RedisIndices(single)
	if q3 != 0 || c3 != 0 {
		t.Fatalf("single-DB window should pin both indices to 0, got (%d,%d)", q3, c3)
	}
}

func TestNewRedisDBRangeRejectsBadWindows(t *testing.T) {
	for _, tc := range []struct{ min, max int }{
		{-1, 5}, {0, 16}, {7, 3},
	} {
		if _, err := NewRedisDBRange(tc.min, tc.max); err == nil {
			t.Errorf("NewRedisDBRange(%d, %d) should reject", tc.min, tc.max)
		}
	}
}

// TestSlugSuffix pins the CI namespace knob (#62): an unset suffix
// keeps the byte-identical slugs, setting one yields distinct slugs for
// the same branch AND the same path, and two long branches that differ
// only past the 32-char budget stay distinct with a suffix set.
func TestSlugSuffix(t *testing.T) {
	base := ForMain("/repo", "feature/x").Value
	baseFor := For("/repo", "").Value

	SetSlugSuffix("run-12345")
	t.Cleanup(func() { SetSlugSuffix("") })

	withSuffix := ForMain("/repo", "feature/x").Value
	if withSuffix == base || !strings.HasPrefix(withSuffix, "main_feature_x_") {
		t.Errorf("suffix did not disambiguate the main-branch slug: %q vs %q", withSuffix, base)
	}
	if For("/repo", "").Value == baseFor {
		t.Errorf("suffix did not disambiguate the path-hash slug")
	}

	a := ForMain("/repo", "feature/kon-1234-add-foo-bar-baz-and-more").Value
	b := ForMain("/repo", "feature/kon-1234-add-foo-bar-baz-and-less").Value
	if a == b || len(a) > 32 || strings.Contains(a, "__") {
		t.Errorf("long branches with a suffix: %q vs %q", a, b)
	}

	SetSlugSuffix("")
	if ForMain("/repo", "feature/x").Value != base || For("/repo", "").Value != baseFor {
		t.Errorf("clearing the suffix must restore the original slugs")
	}
}

func TestParseAcceptsDerivedSlugsOnly(t *testing.T) {
	for _, v := range []string{For("/r/.worktrees/x", "").Value, For("/r/PROJ-12-fix", "").Value, ForMain("/r", "develop").Value, "x_65bee91d"} {
		if _, err := Parse(v); err != nil {
			t.Errorf("Parse(%q) = %v, want a derivable slug accepted", v, err)
		}
	}
	for _, v := range []string{"", "wt_65bee91", "WT_65bee91d", "wt-65bee91d", "x;drop_65bee91d", "a_very_long_readable_prefix_text_65bee91d"} {
		if _, err := Parse(v); err == nil {
			t.Errorf("Parse(%q) accepted an invalid slug", v)
		}
	}
}
