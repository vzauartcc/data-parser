package processors

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/vzauartcc/data-parser/config"
	"github.com/vzauartcc/data-parser/internal/cache"
	"github.com/vzauartcc/data-parser/internal/database"
	"github.com/vzauartcc/data-parser/internal/datafeed"
	"github.com/vzauartcc/data-parser/internal/telemetry"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.opentelemetry.io/otel/attribute"
)

func PilotFeed(
	ctx context.Context,
	pilots []datafeed.VatsimPilot,
	mongoDB database.MongoDatabase,
	redisClient cache.RedisClient,
) error {
	ctx, span := telemetry.Tracer().Start(ctx, "data-parser.pilot_feed")
	defer span.End()

	span.SetAttributes(attribute.Int("pilot.count", len(pilots)))

	redisData, err := redisClient.Get(ctx, "pilots").Result()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			redisData = ""
		} else {
			return err
		}
	}

	var (
		dataPilotsSlice = make([]string, 0)
		dataPilotsMap   = make(map[string]struct{})
		redisPipe       = redisClient.Pipeline()
		coll            = mongoDB.Collection("pilotsOnline")
		upsertModels    = make([]mongo.WriteModel, 0)
	)

	redisPilots := []string{}
	if redisData != "" {
		redisPilots = strings.Split(redisData, "|")
	}

	for _, pilot := range pilots {
		if pilot.FlightPlan == nil ||
			strings.TrimSpace(pilot.FlightPlan.AircraftFAA) == "" ||
			strings.TrimSpace(pilot.FlightPlan.RequestedAltitude) == "" {
			continue
		}

		if config.Airports[pilot.FlightPlan.Departure] ||
			config.Airports[pilot.FlightPlan.Arrival] ||
			config.IsPointInAirspace(pilot.Latitude, pilot.Longitude) {
			plannedCruise := formatCruiseAltitude(pilot.FlightPlan.RequestedAltitude)

			toSave := bson.M{mongoSet: bson.M{
				fieldCID:        pilot.CID,
				"name":          pilot.Name,
				fieldCallsign:   pilot.Callsign,
				"aircraft":      pilot.FlightPlan.AircraftFAA,
				"dep":           pilot.FlightPlan.Departure,
				"dest":          pilot.FlightPlan.Arrival,
				"code":          pilot.Transponder,
				"lat":           pilot.Latitude,
				"lng":           pilot.Longitude,
				"altitude":      pilot.Altitude,
				"heading":       pilot.Heading,
				"speed":         pilot.Groundspeed,
				"plannedCruise": plannedCruise,
				"route":         pilot.FlightPlan.Route,
				"remarks":       pilot.FlightPlan.Remarks,
			}}

			upsertModels = append(
				upsertModels,
				mongo.NewUpdateOneModel().SetFilter(bson.M{fieldCallsign: pilot.Callsign}).SetUpdate(toSave).SetUpsert(true),
			)

			dataPilotsMap[pilot.Callsign] = struct{}{}
			dataPilotsSlice = append(dataPilotsSlice, pilot.Callsign)

			key := "PILOT:" + pilot.Callsign

			redisPipe.HSet(ctx, key,
				fieldCallsign, pilot.Callsign,
				"lat", pilot.Latitude,
				"lng", pilot.Longitude,
				"speed", pilot.Groundspeed,
				"heading", pilot.Heading,
				"altitude", pilot.Altitude,
				"cruise", plannedCruise,
				"destination", pilot.FlightPlan.Arrival)

			redisPipe.Expire(ctx, key, 5*time.Minute)
			redisPipe.Publish(ctx, "PILOT:UPDATE", pilot.Callsign)
		}
	}

	_, err = redisPipe.Exec(ctx)
	if err != nil {
		telemetry.RecordError(ctx, err, "pilot pipeline failed")
		slog.ErrorContext(ctx, "Error executing pilots pipeline", "error", err)
	}

	if len(upsertModels) > 0 {
		_, err = coll.BulkWrite(ctx, upsertModels, options.BulkWrite().SetOrdered(false))
		if err != nil {
			telemetry.RecordError(ctx, err, "save pilots failed")
			slog.ErrorContext(ctx, "Error saving pilots to MongoDB", "error", err)
		}
	}

	span.SetAttributes(attribute.Int("pilot.upserted", len(upsertModels)))

	deletePipeline := redisClient.Pipeline()
	toDelete := []string{}

	for _, pilot := range redisPilots {
		_, ok := dataPilotsMap[pilot]
		if pilot != "" && !ok {
			toDelete = append(toDelete, pilot)
			deletePipeline.Publish(ctx, "PILOT:DELETE", pilot)
			deletePipeline.Del(ctx, "PILOT:"+pilot)
		}
	}

	if len(toDelete) > 0 {
		_, err = coll.DeleteMany(ctx, bson.M{fieldCallsign: bson.M{mongoIn: toDelete}})
		if err != nil {
			telemetry.RecordError(ctx, err, "delete offline pilots failed")
			slog.ErrorContext(ctx, "Error deleting offline pilots", "error", err)
		}
	}

	span.SetAttributes(attribute.Int("pilot.removed", len(toDelete)))

	deletePipeline.Set(ctx, "pilots", strings.Join(dataPilotsSlice, "|"), 65*time.Second)

	_, err = deletePipeline.Exec(ctx)
	if err != nil {
		telemetry.RecordError(ctx, err, "publish pilot changes failed")
		slog.ErrorContext(ctx, "Error publish pilot changes", "error", err)
	}

	return nil
}

func formatCruiseAltitude(alt string) string {
	if strings.Contains(alt, "FL") {
		return strings.ReplaceAll(alt, "FL", "") + "00"
	}

	return alt
}
