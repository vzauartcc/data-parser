package processors

import (
	"context"
	"log/slog"

	"github.com/vzauartcc/data-parser/internal/database"
	"github.com/vzauartcc/data-parser/internal/telemetry"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func Cleanup(ctx context.Context, mongoDB database.MongoDatabase) {
	ctx, span := telemetry.Tracer().Start(ctx, "data-parser.cleanup")
	defer span.End()

	_, err := mongoDB.Collection("pilotsOnline").DeleteMany(ctx, bson.M{})
	if err != nil {
		telemetry.RecordError(ctx, err, "clean up pilotsOnline failed")
		slog.ErrorContext(ctx, "Error cleaning up pilotsOnline collection", "error", err)
	}

	_, err = mongoDB.Collection("atcOnline").DeleteMany(ctx, bson.M{})
	if err != nil {
		telemetry.RecordError(ctx, err, "clean up atcOnline failed")
		slog.ErrorContext(ctx, "Error cleaning up atcOnline collection", "error", err)
	}
}
