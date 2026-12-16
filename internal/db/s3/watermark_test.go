package s3

import "testing"

func listingWatermark(objs ...objRef) string {
	var s listingSum
	s.addAll(objs)
	return s.String()
}

func TestListingWatermarkTracksEveryWrite(t *testing.T) {
	a := objRef{key: "a.txt", etag: `"e1"`, size: 3}
	b := objRef{key: "dir/b.txt", etag: `"e2"`, size: 5}
	base := listingWatermark(a, b)

	if got := listingWatermark(b, a); got != base {
		t.Fatalf("listing order changed the watermark: %s vs %s", got, base)
	}
	if got := listingWatermark(a, b); got != base {
		t.Fatalf("an unchanged listing changed the watermark: %s vs %s", got, base)
	}
	put := objRef{key: "c.txt", etag: `"e3"`, size: 1}
	if got := listingWatermark(a, b, put); got == base {
		t.Fatal("a put left the watermark unchanged")
	}
	overwrite := a
	overwrite.etag = `"e1-new"`
	if got := listingWatermark(overwrite, b); got == base {
		t.Fatal("an overwrite left the watermark unchanged")
	}
	resized := a
	resized.size = 4
	if got := listingWatermark(resized, b); got == base {
		t.Fatal("a size change left the watermark unchanged")
	}
	if got := listingWatermark(b); got == base {
		t.Fatal("a delete left the watermark unchanged")
	}
	if listingWatermark() == "" {
		t.Fatal("an empty bucket must still yield a usable watermark")
	}
}

func TestListingWatermarkSeparatesFieldBoundaries(t *testing.T) {
	left := listingWatermark(objRef{key: "ab", etag: "c", size: 1})
	right := listingWatermark(objRef{key: "a", etag: "bc", size: 1})
	if left == right {
		t.Fatal("moving bytes between key and etag must change the watermark")
	}
}

func TestListingWatermarkMergesPagesLikeOneListing(t *testing.T) {
	a := objRef{key: "a", etag: "1", size: 1}
	b := objRef{key: "b", etag: "2", size: 2}
	var first, second listingSum
	first.addAll([]objRef{a})
	second.addAll([]objRef{b})
	first.merge(second)
	if first.String() != listingWatermark(a, b) {
		t.Fatal("merging per-page sums must equal the sum of one listing")
	}
}
