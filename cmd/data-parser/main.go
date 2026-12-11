package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/robfig/cron/v3"
	"github.com/vzauartcc/data-parser/internal/cache"
	"github.com/vzauartcc/data-parser/internal/config"
	"github.com/vzauartcc/data-parser/internal/database"
	"github.com/vzauartcc/data-parser/internal/datafeed"
	"github.com/vzauartcc/data-parser/internal/processors"
	"github.com/vzauartcc/data-parser/internal/telemetry"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/connstring"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
)

const (
	httpTimeout        = 60 * time.Second
	cronDrainGrace     = 15 * time.Second
	telemetryFlushTime = 5 * time.Second
)

type App struct {
	ctx        context.Context
	mongoDB    *database.MongoRepo
	redisDB    cache.RedisClient
	httpClient *http.Client
}

func main() {
	err := run()
	if err != nil {
		slog.Error("Fatal error", "error", err)

		os.Exit(1)
	}
}

func run() error {
	// Keep early startup logs on stdout until the OTLP handler is installed.
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	})))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := config.ParseConfig()
	if err != nil {
		return fmt.Errorf("parse config: %w", err)
	}

	shutdown, otelHandler, exportStatus := telemetry.Init(ctx, telemetry.Options{
		ServiceName:           cfg.OTELServiceName,
		SDKDisabled:           cfg.OTELSDKDisabled,
		DeploymentEnvironment: cfg.OTELDeploymentEnvironment(),
		ResourceAttributes:    cfg.OTELResourceAttributes,
		AppVersion:            cfg.AppVersion,
	})

	var flushOnce sync.Once

	flush := func() {
		flushOnce.Do(func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), telemetryFlushTime)
			defer cancel()

			_ = shutdown(shutdownCtx)
		})
	}

	defer flush()

	slog.SetDefault(slog.New(telemetry.NewOTelMultiHandler(otelHandler)))

	logTelemetryStatus(exportStatus, cfg)

	slog.InfoContext(ctx, "data-parser starting. . . .")

	mongoURI, err := connstring.ParseAndValidate(cfg.MongoURI)
	if err != nil {
		return fmt.Errorf("invalid MongoDB URI: %w", err)
	}

	mongoClient, err := database.NewMongoClient(cfg.MongoURI)
	if err != nil {
		return fmt.Errorf("error connecting to MongoDB: %w", err)
	}

	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		_ = mongoClient.Disconnect(shutCtx)
	}()

	err = mongoClient.Ping(ctx, nil)
	if err != nil {
		panic(err)
	}

	mongoRepo := &database.MongoRepo{Db: mongoClient.Database(mongoURI.Database)}

	redisClient := cache.NewRedisClient(cfg.RedisURI)

	defer func() {
		_ = redisClient.Close()
	}()

	err = redisClient.Ping(ctx).Err()
	if err != nil {
		panic(err)
	}

	app := &App{
		ctx:     ctx,
		mongoDB: mongoRepo,
		redisDB: redisClient,
		httpClient: &http.Client{
			Timeout: httpTimeout,
			Transport: otelhttp.NewTransport(&http.Transport{
				MaxIdleConns:        100,
				IdleConnTimeout:     90 * time.Second,
				MaxIdleConnsPerHost: 20,
			}),
		},
	}

	runner := cron.New(cron.WithSeconds())

	_, err = runner.AddFunc("0 * * * * *", app.doVatsimFeed)
	if err != nil {
		slog.Error("Failed to add cron job for VATSIM data")

		panic(err)
	}

	_, err = runner.AddFunc("0 */5 * * * *", app.doMetarFeed)
	if err != nil {
		slog.Error("Failed to add cron job for METAR data")

		panic(err)
	}

	_, err = runner.AddFunc("*/15 * * * * *", app.doVnasFeed)
	if err != nil {
		slog.Error("Failed to add cron job for vNAS data")

		panic(err)
	}

	_, err = runner.AddFunc("0 */5 * * * *", app.doPirepFeed)
	if err != nil {
		slog.Error("Failed to add cron job for PIREPs")

		panic(err)
	}

	_, err = runner.AddFunc("5 9 5 * * *", app.doCleanup)
	if err != nil {
		slog.Error("Failed to add cron job for cleanup")

		panic(err)
	}

	runner.Start()

	slog.InfoContext(ctx, "data-parser running. . . .")

	app.doMetarFeed()
	app.doPirepFeed()

	<-ctx.Done()

	slog.Info("data-parser shutting down. . . .")

	stopCtx := runner.Stop()

	select {
	case <-stopCtx.Done():
	case <-time.After(cronDrainGrace):
		slog.Warn("Cron job drain timed out", "grace", cronDrainGrace)
	}

	slog.Info("Bye!")

	return nil
}

func logTelemetryStatus(status telemetry.ExportStatus, cfg *config.Config) {
	if cfg.OTELSDKDisabled {
		return
	}

	switch {
	case !status.Traces && !status.Logs:
		slog.Warn("Telemetry exporters unavailable; stdout logging only",
			"service", cfg.OTELServiceName,
			"version", cfg.AppVersion,
		)
	case !status.Traces:
		slog.Warn("OTLP trace export unavailable; logs enabled",
			"service", cfg.OTELServiceName,
			"version", cfg.AppVersion,
		)
	case !status.Logs:
		slog.Warn("OTLP log export unavailable; stdout logging only",
			"service", cfg.OTELServiceName,
			"version", cfg.AppVersion,
		)
	default:
		slog.Info("Telemetry initialized",
			"service", cfg.OTELServiceName,
			"version", cfg.AppVersion,
		)
	}
}

func (app *App) doVatsimFeed() {
	ctx, span := telemetry.Tracer().Start(app.ctx, "data-parser.vatsim_cycle")
	defer span.End()

	span.SetAttributes(attribute.String("feed", "vatsim"))

	if app.redisDB == nil {
		slog.WarnContext(ctx, "Redis client is not set up.")

		return
	}

	if app.mongoDB == nil {
		slog.WarnContext(ctx, "MongoDB is not set up.")

		return
	}

	data, err := datafeed.FetchVatsimDatafeed(ctx, app.httpClient)
	if err != nil {
		telemetry.RecordError(ctx, err, "vatsim fetch failed")
		slog.ErrorContext(ctx, "Error during VATSIM fetch", "error", err)

		return
	}

	span.SetAttributes(
		attribute.Int("pilot.count", len(data.Pilots)),
		attribute.Int("atis.count", len(data.ATISs)),
	)

	err = processors.PilotFeed(ctx, data.Pilots, app.mongoDB, app.redisDB)
	if err != nil {
		telemetry.RecordError(ctx, err, "pilot feed failed")
		slog.ErrorContext(ctx, "Error processing pilots", "error", err)
	}

	err = processors.AtisFeed(ctx, data.ATISs, app.redisDB)
	if err != nil {
		telemetry.RecordError(ctx, err, "atis feed failed")
		slog.ErrorContext(ctx, "Error processing ATISs", "error", err)
	}
}

func (app *App) doVnasFeed() {
	ctx, span := telemetry.Tracer().Start(app.ctx, "data-parser.vnas_cycle")
	defer span.End()

	span.SetAttributes(attribute.String("feed", "vnas"))

	data, err := datafeed.FetchVnasFeed(ctx, app.httpClient)
	if err != nil {
		telemetry.RecordError(ctx, err, "vnas fetch failed")
		slog.ErrorContext(ctx, "Error during vNAS fetch", "error", err)

		return
	}

	span.SetAttributes(attribute.Int("controller.count", len(data.Controllers)))

	err = processors.ControllerFeed(ctx, data.Controllers, app.mongoDB, app.redisDB)
	if err != nil {
		telemetry.RecordError(ctx, err, "controller feed failed")
		slog.ErrorContext(ctx, "Error processing controllers", "error", err)
	}
}

func (app *App) doPirepFeed() {
	ctx, span := telemetry.Tracer().Start(app.ctx, "data-parser.pirep_cycle")
	defer span.End()

	span.SetAttributes(attribute.String("feed", "pirep"))

	data, err := datafeed.FetchPirepFeed(ctx, app.httpClient)
	if err != nil {
		telemetry.RecordError(ctx, err, "pirep fetch failed")
		slog.ErrorContext(ctx, "Error during PIREP fetch", "error", err)

		return
	}

	span.SetAttributes(attribute.Int("pirep.count", len(data)))

	err = processors.PirepFeed(ctx, data, app.mongoDB)
	if err != nil {
		telemetry.RecordError(ctx, err, "pirep feed failed")
		slog.ErrorContext(ctx, "Error processing PIREPs", "error", err)
	}
}

func (app *App) doMetarFeed() {
	ctx, span := telemetry.Tracer().Start(app.ctx, "data-parser.metar_cycle")
	defer span.End()

	span.SetAttributes(attribute.String("feed", "metar"))

	data, err := datafeed.FetchMetarFeed(ctx, app.httpClient, 30*time.Second)
	if err != nil {
		telemetry.RecordError(ctx, err, "metar fetch failed")
		slog.ErrorContext(ctx, "Error during METAR fetch", "error", err)

		err = processors.ExtendMetarTTL(ctx, app.redisDB)
		if err != nil {
			telemetry.RecordError(ctx, err, "metar ttl extend failed")
			slog.ErrorContext(ctx, "Error extending TTL", "error", err)
		}

		return
	}

	span.SetAttributes(attribute.Int("metar.count", len(data)))

	err = processors.MetarFeed(ctx, data, app.redisDB)
	if err != nil {
		telemetry.RecordError(ctx, err, "metar feed failed")
		slog.ErrorContext(ctx, "Error processing METARs", "error", err)
	}
}

func (app *App) doCleanup() {
	ctx, span := telemetry.Tracer().Start(app.ctx, "data-parser.cleanup_cycle")
	defer span.End()

	processors.Cleanup(ctx, app.mongoDB)
}
