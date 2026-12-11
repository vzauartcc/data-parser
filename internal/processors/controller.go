package processors

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/vzauartcc/data-parser/internal/cache"
	"github.com/vzauartcc/data-parser/internal/database"
	"github.com/vzauartcc/data-parser/internal/datafeed"
	"github.com/vzauartcc/data-parser/internal/models"
	"github.com/vzauartcc/data-parser/internal/telemetry"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.opentelemetry.io/otel/attribute"
)

var neighbors = []string{
	"ZOB",
	"ZID",
	"ZKC",
	"ZMP",
}

const (
	expiration = 65 * time.Second
	mainKey    = "controllers"
	tempKey    = "controllers:temp"

	fieldCID       = "cid"
	fieldCallsign  = "callsign"
	fieldTimeStart = "timeStart"
	mongoIn        = "$in"
	mongoSet       = "$set"
)

func ControllerFeed(
	ctx context.Context,
	controllers []datafeed.VnasUser,
	mongoDB database.MongoDatabase,
	redisClient cache.RedisClient,
) error {
	ctx, span := telemetry.Tracer().Start(ctx, "data-parser.controller_feed")
	defer span.End()

	span.SetAttributes(attribute.Int("controller.count", len(controllers)))

	var (
		redisPipe         = redisClient.Pipeline()
		coll              = mongoDB.Collection("atcOnline")
		upsertModels      = make([]mongo.WriteModel, 0)
		sessionModels     = make([]mongo.WriteModel, 0)
		activeControllers = make([]any, 0)
		dataNeighbors     = make(map[string]struct{})
	)

	cids := make([]int, len(controllers))
	for i, c := range controllers {
		cids[i] = c.CID
	}

	userMap := make(map[int]models.User)

	cursor, _ := mongoDB.Collection("users").Find(ctx, bson.M{fieldCID: bson.M{mongoIn: cids}})
	if cursor != nil {
		var users []models.User

		_ = cursor.All(ctx, &users)
		for _, u := range users {
			userMap[u.CID] = u
		}

		cursor.Close(ctx)
	}

	for _, controller := range controllers {
		if controller.ArtccID == "ZAU" {
			user := userMap[controller.CID]

			controllerName := controller.VatsimData.RealName
			if user.FirstName != "" {
				controllerName = user.FirstName + " " + user.LastName
			}

			if controller.IsActive {
				toSave := bson.M{mongoSet: bson.M{
					fieldCID:       controller.CID,
					"name":         controllerName,
					"rating":       datafeed.GetRating(controller.VatsimData.RequestedRating),
					"pos":          controller.VatsimData.Callsign,
					fieldTimeStart: controller.LoginTime,
					"atis":         controller.VatsimData.ControllerInfo,
					"frequency":    controller.VatsimData.PrimaryFrequency,
				}}

				model := mongo.NewUpdateOneModel().
					SetFilter(bson.M{fieldCallsign: controller.VatsimData.Callsign}).
					SetUpdate(toSave).
					SetUpsert(true)

				upsertModels = append(upsertModels, model)
				activeControllers = append(activeControllers, controller.VatsimData.Callsign)
			}

			sessionDoc := logSession(ctx, controller, mongoDB)
			if sessionDoc != nil {
				sessionModels = append(sessionModels, sessionDoc)
			}

			key := "CONTROLLER:" + controller.VatsimData.Callsign

			redisPipe.Expire(ctx, key, 5*time.Minute)
			redisPipe.Publish(ctx, "CONTROLLER:UPDATE", controller.VatsimData.Callsign)
		} else if controller.IsActive && slices.Contains(neighbors, controller.ArtccID) {
			dataNeighbors[controller.ArtccID] = struct{}{}
		}
	}

	if len(sessionModels) > 0 {
		_, err := mongoDB.Collection("controllerHours").BulkWrite(ctx, sessionModels, options.BulkWrite().SetOrdered(false))
		if err != nil {
			telemetry.RecordError(ctx, err, "save sessions failed")
			slog.ErrorContext(ctx, "Error saving sessions", "error", err)
		}
	}

	span.SetAttributes(attribute.Int("controller.sessions", len(sessionModels)))

	var expiredControllers []string

	if len(activeControllers) > 0 {
		redisClient.SAdd(ctx, tempKey, activeControllers...)
		redisClient.Expire(ctx, tempKey, expiration)

		expiredControllers, _ = redisClient.SDiff(ctx, mainKey, tempKey).Result()

		err := redisClient.Rename(ctx, tempKey, mainKey).Err()
		if err != nil {
			telemetry.RecordError(ctx, err, "rename controllers key failed")
			slog.ErrorContext(ctx, "Error renaming controllers key", "error", err)
		}

		redisClient.Expire(ctx, mainKey, expiration)
	} else {
		expiredControllers, _ = redisClient.SMembers(ctx, mainKey).Result()

		_, err := redisClient.Del(ctx, mainKey).Result()
		if err != nil {
			telemetry.RecordError(ctx, err, "delete controllers key failed")
			slog.ErrorContext(ctx, "Error deleting controllers key", "error", err)
		}
	}

	_, err := redisPipe.Exec(ctx)
	if err != nil {
		telemetry.RecordError(ctx, err, "controller pipeline failed")
		slog.ErrorContext(ctx, "Error executing controller pipe", "error", err)
	}

	if len(expiredControllers) > 0 {
		deletePipe := redisClient.Pipeline()

		for _, controller := range expiredControllers {
			deletePipe.Publish(ctx, "CONTROLLER:DELETE", controller)
			deletePipe.Del(ctx, "CONTROLLER:"+controller)
		}

		_, _ = deletePipe.Exec(ctx)

		_, err := coll.DeleteMany(ctx, bson.M{fieldCallsign: bson.M{mongoIn: expiredControllers}})
		if err != nil {
			telemetry.RecordError(ctx, err, "delete offline controllers failed")
			slog.ErrorContext(ctx, "Error deleting offline controllers", "error", err)
		}
	}

	if len(upsertModels) > 0 {
		_, err := coll.BulkWrite(ctx, upsertModels, options.BulkWrite().SetOrdered(false))
		if err != nil {
			telemetry.RecordError(ctx, err, "save controllers failed")
			slog.ErrorContext(ctx, "Error saving controllers to MongoDB", "error", err)
		}
	}

	neighs := make([]string, 0, len(dataNeighbors))
	for key := range dataNeighbors {
		neighs = append(neighs, key)
	}

	if len(neighs) == 0 {
		_, err = redisClient.Del(ctx, "neighbors").Result()
		if err != nil {
			telemetry.RecordError(ctx, err, "clear neighbors failed")
			slog.ErrorContext(ctx, "Error clearing neighbors", "error", err)
		}
	} else {
		_, err = redisClient.Set(ctx, "neighbors", strings.Join(neighs, "|"), 0*time.Second).Result()
		if err != nil {
			telemetry.RecordError(ctx, err, "publish neighbors failed")
			slog.ErrorContext(ctx, "Error publishing neighbors changes", "error", err)
		}
	}

	return nil
}

func logSession(ctx context.Context, controller datafeed.VnasUser, mongoDB database.MongoDatabase) mongo.WriteModel {
	var session *models.ControllerHours

	err := mongoDB.Collection("controllerHours").
		FindOne(ctx, bson.M{
			fieldCID: controller.CID,
			fieldTimeStart: bson.M{
				"$gte": controller.LoginTime,
				"$lt":  time.Now(),
			},
		}, options.FindOne().SetSort(bson.M{fieldTimeStart: -1})).
		Decode(&session)
	if err != nil && !errors.Is(err, mongo.ErrNoDocuments) {
		telemetry.RecordError(ctx, err, "decode session failed")
		slog.ErrorContext(ctx, "Failed to decode session", "cid", controller.CID, "error", err)
	}

	if session == nil || session.WentInactive {
		if controller.IsActive || controller.IsObserver {
			slog.InfoContext(ctx, "Creating new session",
				"cid", controller.CID,
				"callsign", controller.VatsimData.Callsign,
			)

			startTime := controller.LoginTime
			if session != nil && session.WentInactive {
				startTime = time.Now().Add(-1 * time.Second)
			}

			return mongo.NewInsertOneModel().
				SetDocument(bson.M{
					fieldCID:       controller.CID,
					fieldTimeStart: startTime,
					"timeEnd":      time.Now(),
					"position":     controller.VatsimData.Callsign,
					"isStudent":    controller.Role == "Student",
					"isInstructor": controller.Role == "Instructor",
					"wentInactive": false,
				})
		}
	} else {
		session.TimeEnd = time.Now()

		if !controller.IsActive && !controller.IsObserver {
			slog.InfoContext(ctx, "Session went inactive, updating record", "cid", controller.CID)

			session.WentInactive = true
		}

		return mongo.NewUpdateOneModel().SetFilter(bson.M{"_id": session.ID}).SetUpdate(bson.M{mongoSet: bson.M{
			"timeEnd":      session.TimeEnd,
			fieldTimeStart: session.TimeStart,
			"wentInactive": session.WentInactive,
		}}).SetUpsert(true)
	}

	return nil
}
