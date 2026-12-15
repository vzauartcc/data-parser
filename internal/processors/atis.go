package processors

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/vzauartcc/data-parser/config"
	"github.com/vzauartcc/data-parser/internal/cache"
	"github.com/vzauartcc/data-parser/internal/datafeed"
	"github.com/vzauartcc/data-parser/internal/telemetry"
	"go.opentelemetry.io/otel/attribute"
)

func AtisFeed(ctx context.Context, atiss []datafeed.VatsimATIS, redisClient cache.RedisClient) error {
	ctx, span := telemetry.Tracer().Start(ctx, "data-parser.atis_feed")
	defer span.End()

	span.SetAttributes(attribute.Int("atis.count", len(atiss)))

	const mainKey = "atis"

	const tempKey = "atis:temp"

	const expiration = 70 * time.Second

	activeAirports := make([]any, 0)
	pipe := redisClient.Pipeline()

	for _, atis := range atiss {
		airport, _, _ := strings.Cut(atis.Callsign, "_")
		if airport == "" || strings.TrimSpace(atis.ATISCode) == "" || !config.Airports[airport] {
			continue
		}

		activeAirports = append(activeAirports, airport)

		pipe.Expire(ctx, "ATIS:"+airport, 65*time.Second)
		pipe.Publish(ctx, "ATIS:"+airport, atis.ATISCode)
	}

	var expiredAirports []string

	if len(activeAirports) > 0 {
		redisClient.SAdd(ctx, tempKey, activeAirports...)
		redisClient.Expire(ctx, tempKey, expiration)

		var err error

		expiredAirports, err = redisClient.SDiff(ctx, mainKey, tempKey).Result()
		if err != nil {
			telemetry.RecordError(ctx, err, "compute expired atis airports failed")
			slog.ErrorContext(ctx, "Error computing expired ATIS airports", "error", err)

			expiredAirports = nil
		}

		err = redisClient.Rename(ctx, tempKey, mainKey).Err()
		if err != nil {
			telemetry.RecordError(ctx, err, "rename atis key failed")
			slog.ErrorContext(ctx, "Error renaming atis key", "error", err)
		} else {
			redisClient.Expire(ctx, mainKey, expiration)
		}
	} else {
		var err error

		expiredAirports, err = redisClient.SMembers(ctx, mainKey).Result()
		if err != nil {
			telemetry.RecordError(ctx, err, "get atis airports failed")
			slog.ErrorContext(ctx, "Error getting ATIS airports", "error", err)

			expiredAirports = nil
		}

		err = redisClient.Del(ctx, mainKey).Err()
		if err != nil {
			telemetry.RecordError(ctx, err, "delete atis key failed")
			slog.ErrorContext(ctx, "Error deleting atis key", "error", err)
		}
	}

	_, err := pipe.Exec(ctx)
	if err != nil {
		telemetry.RecordError(ctx, err, "atis pipeline failed")
		slog.ErrorContext(ctx, "Error executing ATIS pipeline", "error", err)
	}

	span.SetAttributes(attribute.Int("atis.expired", len(expiredAirports)))

	if len(expiredAirports) > 0 {
		deletePipe := redisClient.Pipeline()

		for _, airport := range expiredAirports {
			deletePipe.Publish(ctx, "ATIS:DELETE", airport)
			deletePipe.Del(ctx, "ATIS:"+airport)
		}

		_, err = deletePipe.Exec(ctx)
		if err != nil {
			telemetry.RecordError(ctx, err, "clean up atis failed")
			slog.ErrorContext(ctx, "Error cleaning up ATIS", "error", err)
		}
	}

	return nil
}
