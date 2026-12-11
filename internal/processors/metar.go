package processors

import (
	"context"
	"encoding/json"
	"log/slog"
	"regexp"
	"time"

	metartafparser "github.com/ryansavara/go-metar-taf-parser"
	"github.com/vzauartcc/data-parser/internal/cache"
	"github.com/vzauartcc/data-parser/internal/telemetry"
	"go.opentelemetry.io/otel/attribute"
)

var stationRegexp = regexp.MustCompile(`^[A-Za-z]{3,4}$`)

func MetarFeed(ctx context.Context, data []metartafparser.Metar, redis cache.RedisClient) error {
	ctx, span := telemetry.Tracer().Start(ctx, "data-parser.metar_feed")
	defer span.End()

	span.SetAttributes(attribute.Int("metar.count", len(data)))

	pipe := redis.Pipeline()

	skipped := 0

	for _, metar := range data {
		station := metar.Station

		var ok bool
		if station != "" {
			ok = stationRegexp.MatchString(station)
		}

		if !ok {
			skipped++

			slog.InfoContext(ctx, "Skipping invalid METAR",
				"station", station,
				"metar", metar.Message,
			)

			continue
		}

		jsonData, err := json.Marshal(metar)
		if err != nil {
			telemetry.RecordError(ctx, err, "marshal metar failed")
			slog.ErrorContext(ctx, "Failed to marshal METAR", "station", station, "error", err)

			continue
		}

		pipe.Set(ctx, "METAR:"+station, jsonData, 10*time.Minute)
	}

	span.SetAttributes(attribute.Int("metar.skipped", skipped))

	_, err := pipe.Exec(ctx)
	if err != nil {
		telemetry.RecordError(ctx, err, "metar pipeline failed")
	}

	return err
}

func ExtendMetarTTL(ctx context.Context, redis cache.RedisClient) error {
	ctx, span := telemetry.Tracer().Start(ctx, "data-parser.metar_extend_ttl")
	defer span.End()

	slog.InfoContext(ctx, "Extending METAR TTL")

	var (
		cursor  uint64
		keysSet int
	)

	for {
		keys, nextCursor, err := redis.Scan(ctx, cursor, "METAR:*", 100).Result()
		if err != nil {
			telemetry.RecordError(ctx, err, "scan metar keys failed")

			return err
		}

		if len(keys) > 0 {
			keysSet += len(keys)

			pipe := redis.Pipeline()
			for _, key := range keys {
				pipe.Expire(ctx, key, 10*time.Minute)
			}

			_, err := pipe.Exec(ctx)
			if err != nil {
				telemetry.RecordError(ctx, err, "extend metar ttl failed")

				return err
			}
		}

		cursor = nextCursor
		if cursor == 0 {
			break
		}
	}

	span.SetAttributes(attribute.Int("metar.keys", keysSet))

	return nil
}
