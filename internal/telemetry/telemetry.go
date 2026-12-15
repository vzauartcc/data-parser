package telemetry

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

const DefaultServiceName = "zau-data-parser"

const (
	batchTimeout         = 5 * time.Second
	exportTimeout        = 10 * time.Second
	retryInitialInterval = time.Second
	retryMaxInterval     = 5 * time.Second
	retryMaxElapsedTime  = exportTimeout
	maxQueueSize         = 2048
	maxExportBatchSize   = 512
	shutdownTimeout      = 5 * time.Second
	defaultOTLPProtocol  = "http/protobuf"
)

type Options struct {
	ServiceName           string
	SDKDisabled           bool
	DeploymentEnvironment string
	ResourceAttributes    map[string]string
	AppVersion            string
}

type ExportStatus struct {
	Traces bool
	Logs   bool
}

var (
	shutdownMu       sync.Mutex
	previousShutdown func(context.Context) error
)

var (
	traceExporterFactory = newTraceExporter
	logExporterFactory   = newLogExporter
)

func Init(ctx context.Context, opts Options) (func(context.Context) error, slog.Handler, ExportStatus) {
	noopShutdown := func(context.Context) error { return nil }

	serviceName := serviceName(opts)
	tracerName.Store(serviceName)
	tracerVersion.Store(strings.TrimSpace(opts.AppVersion))

	retirePreviousShutdown(ctx)

	if opts.SDKDisabled {
		return noopShutdown, nil, ExportStatus{}
	}

	if !otlpEndpointConfigured() {
		slog.Warn("No OTLP endpoint configured; the SDK will target its localhost defaults")
	}

	res, resourceErr := resource.New(ctx,
		resource.WithTelemetrySDK(),
		resource.WithAttributes(standardResourceAttributes(opts)...),
	)
	if resourceErr != nil {
		slog.Warn("Failed to build telemetry resource; using config attributes only", "error", resourceErr)

		res = resource.NewSchemaless(standardResourceAttributes(opts)...)
	}

	traceExporter := traceExporterFactory(ctx)
	logExporter := logExporterFactory(ctx)

	status := ExportStatus{Traces: traceExporter != nil, Logs: logExporter != nil}

	tracerProviderOpts := []sdktrace.TracerProviderOption{
		sdktrace.WithResource(res),
	}

	if traceExporter != nil {
		tracerProviderOpts = append(tracerProviderOpts,
			sdktrace.WithBatcher(traceExporter, batchSpanOptions()...),
		)
	}

	tracerProvider := sdktrace.NewTracerProvider(tracerProviderOpts...)

	loggerProviderOpts := []sdklog.LoggerProviderOption{
		sdklog.WithResource(res),
	}

	if logExporter != nil {
		loggerProviderOpts = append(loggerProviderOpts,
			sdklog.WithProcessor(sdklog.NewBatchProcessor(logExporter, batchLogOptions()...)),
		)
	}

	loggerProvider := sdklog.NewLoggerProvider(loggerProviderOpts...)

	// Export diagnostics go straight to stdout: routing them through the global
	// slog handler would enqueue another OTel log on every failed export.
	diagnostics := slog.New(slog.NewTextHandler(os.Stdout, nil))

	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		diagnostics.Error("telemetry export error", "error", err)
	}))

	otel.SetTracerProvider(tracerProvider)
	otel.SetLoggerProvider(loggerProvider)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))

	var otelHandler slog.Handler

	if logExporter != nil {
		otelHandler = otelslog.NewHandler(serviceName, otelslog.WithLoggerProvider(loggerProvider))
	}

	shutdown := func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, shutdownTimeout)
		defer cancel()

		// Flush concurrently so one stalled export cannot consume the other's
		// budget. Errors are ignored: telemetry must not delay shutdown.
		var waitGroup sync.WaitGroup

		waitGroup.Add(2)

		go func() {
			defer waitGroup.Done()

			_ = tracerProvider.Shutdown(ctx)
		}()

		go func() {
			defer waitGroup.Done()

			_ = loggerProvider.Shutdown(ctx)
		}()

		waitGroup.Wait()

		return nil
	}

	rememberShutdown(shutdown)

	return shutdown, otelHandler, status
}

func retirePreviousShutdown(ctx context.Context) {
	shutdownMu.Lock()
	previous := previousShutdown
	previousShutdown = nil
	shutdownMu.Unlock()

	if previous == nil {
		return
	}

	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)

	// Retire asynchronously so a slow collector cannot block re-init.
	go func() {
		defer cancel()

		_ = previous(shutdownCtx)
	}()
}

func rememberShutdown(shutdown func(context.Context) error) {
	shutdownMu.Lock()
	defer shutdownMu.Unlock()

	previousShutdown = shutdown
}

func Tracer() trace.Tracer {
	return otel.GetTracerProvider().Tracer(
		currentTracerName(),
		trace.WithInstrumentationVersion(currentTracerVersion()),
	)
}

func currentTracerVersion() string {
	version, _ := tracerVersion.Load().(string)
	if version == "" {
		return "dev"
	}

	return version
}

func currentTracerName() string {
	name, _ := tracerName.Load().(string)
	if name == "" {
		return DefaultServiceName
	}

	return name
}

var (
	tracerName    atomic.Value
	tracerVersion atomic.Value
)

func RecordError(ctx context.Context, err error, message string) {
	span := trace.SpanFromContext(ctx)

	span.RecordError(err)
	span.SetStatus(codes.Error, message)
}

func serviceName(opts Options) string {
	if name := strings.TrimSpace(opts.ServiceName); name != "" {
		return name
	}

	if name := resourceAttribute(opts, "service.name"); name != "" {
		return name
	}

	return DefaultServiceName
}

func otlpEndpointConfigured() bool {
	for _, key := range []string{
		"OTEL_EXPORTER_OTLP_ENDPOINT",
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT",
		"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT",
	} {
		if strings.TrimSpace(os.Getenv(key)) != "" {
			return true
		}
	}

	return false
}

func newTraceExporter(ctx context.Context) *otlptrace.Exporter {
	if !supportedOTLPProtocol("traces") {
		return nil
	}

	exporter, err := otlptracehttp.New(ctx,
		otlptracehttp.WithTimeout(exportTimeout),
		otlptracehttp.WithRetry(otlptracehttp.RetryConfig{
			Enabled:         true,
			InitialInterval: retryInitialInterval,
			MaxInterval:     retryMaxInterval,
			MaxElapsedTime:  retryMaxElapsedTime,
		}),
	)
	if err != nil {
		slog.Warn("Failed to create OTLP trace exporter; tracing disabled", "error", err)

		return nil
	}

	return exporter
}

func newLogExporter(ctx context.Context) *otlploghttp.Exporter {
	if !supportedOTLPProtocol("logs") {
		return nil
	}

	exporter, err := otlploghttp.New(ctx,
		otlploghttp.WithTimeout(exportTimeout),
		otlploghttp.WithRetry(otlploghttp.RetryConfig{
			Enabled:         true,
			InitialInterval: retryInitialInterval,
			MaxInterval:     retryMaxInterval,
			MaxElapsedTime:  retryMaxElapsedTime,
		}),
	)
	if err != nil {
		slog.Warn("Failed to create OTLP log exporter; OTLP logging disabled", "error", err)

		return nil
	}

	return exporter
}

func otlpProtocol(signal string) string {
	signalEnv := "OTEL_EXPORTER_OTLP_" + strings.ToUpper(signal) + "_PROTOCOL"

	if protocol := strings.ToLower(strings.TrimSpace(os.Getenv(signalEnv))); protocol != "" {
		return protocol
	}

	if protocol := strings.ToLower(strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_PROTOCOL"))); protocol != "" {
		return protocol
	}

	return defaultOTLPProtocol
}

func supportedOTLPProtocol(signal string) bool {
	protocol := otlpProtocol(signal)
	if protocol == defaultOTLPProtocol {
		return true
	}

	slog.Warn("Unsupported OTLP protocol; disabling exporter",
		"signal", signal,
		"protocol", protocol,
		"supported", defaultOTLPProtocol,
	)

	return false
}

func batchSpanOptions() []sdktrace.BatchSpanProcessorOption {
	return []sdktrace.BatchSpanProcessorOption{
		sdktrace.WithMaxQueueSize(maxQueueSize),
		sdktrace.WithMaxExportBatchSize(maxExportBatchSize),
		sdktrace.WithBatchTimeout(batchTimeout),
		sdktrace.WithExportTimeout(exportTimeout),
	}
}

func batchLogOptions() []sdklog.BatchProcessorOption {
	return []sdklog.BatchProcessorOption{
		sdklog.WithMaxQueueSize(maxQueueSize),
		sdklog.WithExportMaxBatchSize(maxExportBatchSize),
		sdklog.WithExportInterval(batchTimeout),
		sdklog.WithExportTimeout(exportTimeout),
	}
}
