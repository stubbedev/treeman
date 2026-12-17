package mongo

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"golang.org/x/sync/errgroup"
)

const (
	collectionProbeLimit = 6
	idField              = "_id"
	collectionType       = "collection"
	viewType             = "view"
)

var errUnwatermarkable = errors.New("mongo: database holds a collection whose writes a document count cannot see")

type collectionMark struct {
	name     string
	count    int64
	newestID bson.RawValue
}

func (d *Driver) WriteWatermark(ctx context.Context, database string) (string, error) {
	db := d.Client.Database(database)
	specs, err := db.ListCollectionSpecifications(ctx, bson.D{}, options.ListCollections().SetNameOnly(true))
	if err != nil {
		return "", fmt.Errorf("mongo: list the collections of %q for its write watermark: %w", database, err)
	}
	names, err := watermarkedCollections(specs)
	if err != nil {
		return "", fmt.Errorf("mongo: write watermark of %q: %w", database, err)
	}
	marks := make([]collectionMark, len(names))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(collectionProbeLimit)
	for i, name := range names {
		g.Go(func() error {
			mark, err := markCollection(gctx, db.Collection(name))
			marks[i] = mark
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return "", fmt.Errorf("mongo: write watermark of %q: %w", database, err)
	}
	return watermarkOf(marks), nil
}

func watermarkedCollections(specs []mongo.CollectionSpecification) ([]string, error) {
	names := make([]string, 0, len(specs))
	for _, spec := range specs {
		switch spec.Type {
		case collectionType:
			names = append(names, spec.Name)
		case viewType:
		default:
			return nil, fmt.Errorf("%w: %q is a %s", errUnwatermarkable, spec.Name, spec.Type)
		}
	}
	return names, nil
}

func markCollection(ctx context.Context, coll *mongo.Collection) (collectionMark, error) {
	count, err := coll.EstimatedDocumentCount(ctx)
	if err != nil {
		return collectionMark{}, fmt.Errorf("count the documents of %q: %w", coll.Name(), err)
	}
	newest, err := coll.FindOne(ctx, bson.D{}, options.FindOne().
		SetSort(bson.D{{Key: idField, Value: -1}}).
		SetProjection(bson.D{{Key: idField, Value: 1}})).Raw()
	if errors.Is(err, mongo.ErrNoDocuments) {
		return collectionMark{name: coll.Name(), count: count}, nil
	}
	if err != nil {
		return collectionMark{}, fmt.Errorf("find the newest %s of %q: %w", idField, coll.Name(), err)
	}
	id, err := newest.LookupErr(idField)
	if err != nil {
		return collectionMark{}, fmt.Errorf("read the newest %s of %q: %w", idField, coll.Name(), err)
	}
	return collectionMark{name: coll.Name(), count: count, newestID: id}, nil
}

func watermarkOf(marks []collectionMark) string {
	sorted := slices.SortedFunc(slices.Values(marks), func(a, b collectionMark) int {
		return strings.Compare(a.name, b.name)
	})
	h := sha256.New()
	buf := make([]byte, 0, 256)
	for _, m := range sorted {
		buf = appendCollectionMark(buf[:0], m)
		_, _ = h.Write(buf)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func appendCollectionMark(buf []byte, m collectionMark) []byte {
	buf = binary.AppendUvarint(buf, uint64(len(m.name)))
	buf = append(buf, m.name...)
	buf = binary.AppendVarint(buf, m.count)
	buf = append(buf, byte(m.newestID.Type))
	buf = binary.AppendUvarint(buf, uint64(len(m.newestID.Value)))
	return append(buf, m.newestID.Value...)
}
