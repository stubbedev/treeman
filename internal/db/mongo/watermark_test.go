package mongo

import (
	"errors"
	"slices"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

func idValue(t *testing.T, id any) bson.RawValue {
	t.Helper()
	typ, data, err := bson.MarshalValue(id)
	if err != nil {
		t.Fatal(err)
	}
	return bson.RawValue{Type: typ, Value: data}
}

func TestWatermarkOfTracksInsertsAndDeletes(t *testing.T) {
	users := collectionMark{name: "users", count: 2, newestID: idValue(t, int32(2))}
	orders := collectionMark{name: "orders", count: 5, newestID: idValue(t, "o5")}
	empty := collectionMark{name: "audit"}
	base := watermarkOf([]collectionMark{users, orders, empty})

	if got := watermarkOf([]collectionMark{empty, orders, users}); got != base {
		t.Fatalf("listing order changed the watermark: %s vs %s", got, base)
	}
	if got := watermarkOf([]collectionMark{users, orders, empty}); got != base {
		t.Fatalf("an unchanged database changed the watermark: %s vs %s", got, base)
	}

	inserted := users
	inserted.count = 3
	inserted.newestID = idValue(t, int32(3))
	if got := watermarkOf([]collectionMark{inserted, orders, empty}); got == base {
		t.Fatal("an insert left the watermark unchanged")
	}
	deletedOlder := users
	deletedOlder.count = 1
	if got := watermarkOf([]collectionMark{deletedOlder, orders, empty}); got == base {
		t.Fatal("deleting an older document left the watermark unchanged")
	}
	deletedNewest := users
	deletedNewest.count = 1
	deletedNewest.newestID = idValue(t, int32(1))
	if got := watermarkOf([]collectionMark{deletedNewest, orders, empty}); got == base {
		t.Fatal("deleting the newest document left the watermark unchanged")
	}
	retyped := users
	retyped.newestID = idValue(t, int64(2))
	if got := watermarkOf([]collectionMark{retyped, orders, empty}); got == base {
		t.Fatal("an _id of another BSON type left the watermark unchanged")
	}
	if got := watermarkOf([]collectionMark{users, orders}); got == base {
		t.Fatal("dropping an empty collection left the watermark unchanged")
	}
	if watermarkOf(nil) == "" {
		t.Fatal("an empty database must still yield a usable watermark")
	}
}

func TestWatermarkOfLeavesItsInputUnsorted(t *testing.T) {
	marks := []collectionMark{{name: "b"}, {name: "a"}}
	watermarkOf(marks)
	if !slices.Equal([]string{marks[0].name, marks[1].name}, []string{"b", "a"}) {
		t.Fatalf("watermarkOf reordered its input: %v", marks)
	}
}

func TestWatermarkedCollections(t *testing.T) {
	names, err := watermarkedCollections([]mongo.CollectionSpecification{
		{Name: "users", Type: collectionType},
		{Name: "active_users", Type: viewType},
		{Name: "orders", Type: collectionType},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(names, []string{"users", "orders"}) {
		t.Fatalf("watermarked collections = %v, want the two collections without the view", names)
	}

	_, err = watermarkedCollections([]mongo.CollectionSpecification{
		{Name: "users", Type: collectionType},
		{Name: "metrics", Type: "timeseries"},
	})
	if !errors.Is(err, errUnwatermarkable) {
		t.Fatalf("a timeseries collection: err = %v, want %v", err, errUnwatermarkable)
	}
}
