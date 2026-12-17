//go:build e2e

package mongo_e2e

import (
	"context"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/stubbedev/treeman/e2e/harness"
	"github.com/stubbedev/treeman/internal/config"
	dbmongo "github.com/stubbedev/treeman/internal/db/mongo"
)

func TestWriteWatermarkTracksInsertsAndDeletes(t *testing.T) {
	harness.SkipIfNoDocker(t)
	t.Cleanup(harness.ComposeUp(t, harness.MustAbs(".")))
	waitForMongo(t)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	client, err := mongo.Connect(options.Client().ApplyURI(wireURI))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Disconnect(context.Background()) }()
	db := client.Database("treeman_watermark")
	t.Cleanup(func() { _ = db.Drop(context.Background()) })

	drv, err := dbmongo.Connect(ctx, config.MongoConn{URI: wireURI})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = drv.Close(context.Background()) }()
	watermark := func() string {
		t.Helper()
		w, err := drv.WriteWatermark(ctx, db.Name())
		if err != nil || w == "" {
			t.Fatalf("watermark of %s = %q, err %v", db.Name(), w, err)
		}
		return w
	}

	items := db.Collection("items")
	if _, err := items.InsertMany(ctx, []any{bson.D{{Key: "v", Value: 1}}, bson.D{{Key: "v", Value: 2}}}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateView(ctx, "items_view", items.Name(), mongo.Pipeline{}); err != nil {
		t.Fatal(err)
	}
	start := watermark()
	if again := watermark(); again != start {
		t.Fatalf("an untouched database moved the watermark from %q to %q", start, again)
	}

	if _, err := items.UpdateOne(
		ctx,
		bson.D{{Key: "v", Value: 1}},
		bson.D{{Key: "$set", Value: bson.D{{Key: "v", Value: 9}}}},
	); err != nil {
		t.Fatal(err)
	}
	if w := watermark(); w != start {
		t.Fatalf("an in-place update moved the watermark from %q to %q; append-only relies on it not to", start, w)
	}

	if _, err := items.InsertOne(ctx, bson.D{{Key: "v", Value: 3}}); err != nil {
		t.Fatal(err)
	}
	afterInsert := watermark()
	if afterInsert == start {
		t.Fatalf("an insert left the watermark at %q", start)
	}

	if _, err := items.DeleteOne(ctx, bson.D{{Key: "v", Value: 2}}); err != nil {
		t.Fatal(err)
	}
	if w := watermark(); w == afterInsert {
		t.Fatalf("a delete left the watermark at %q", afterInsert)
	}

	if err := db.CreateCollection(ctx, "metrics", options.CreateCollection().
		SetTimeSeriesOptions(options.TimeSeries().SetTimeField("at"))); err != nil {
		t.Fatal(err)
	}
	if w, err := drv.WriteWatermark(ctx, db.Name()); err == nil || w != "" {
		t.Fatalf("a database with a timeseries collection: watermark %q, err %v; want no watermark", w, err)
	}
}
