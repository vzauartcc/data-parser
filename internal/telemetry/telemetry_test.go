package telemetry

import (
	"context"

	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
)

type otlpRequest struct {
	path          string
	authorization string
	contentType   string
}

func TestInit_Disabled(t *testing.T) {
	shutdown, handler, status := Init(context.Background(), Options{SDKDisabled: true})

	if shutdown == nil {
		t.Fatal("shutdown func is nil")
	}

	if handler != nil {
		t.Fatal("expected nil OTLP handler when telemetry is disabled")
	}

	if status.Traces || status.Logs {
		t.Errorf("status = %+v, want no exporters when disabled", status)
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()

	shutdownErr := shutdown(shutdownCtx)
	if shutdownErr != nil {
		t.Errorf("shutdown returned error: %v", shutdownErr)
	}
}

func TestInit_HonorsSamplerEnv(t *testing.T) {
	t.Setenv("OTEL_TRACES_SAMPLER", "always_off")
	t.Setenv("OTEL_TRACES_SAMPLER_ARG", "")

	shutdown, _, _ := Init(context.Background(), Options{ServiceName: "sampler-test"})

	t.Cleanup(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()

		_ = shutdown(shutdownCtx)
	})

	_, span := Tracer().Start(context.Background(), "sampler-test")
	defer span.End()

	if span.SpanContext().IsSampled() {
		t.Fatal("OTEL_TRACES_SAMPLER=always_off produced a sampled span")
	}
}

func TestOTLPProtocolFromEnv(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", "")
	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_PROTOCOL", "")

	if got := otlpProtocol("traces"); got != defaultOTLPProtocol {
		t.Fatalf("default protocol = %q, want %q", got, defaultOTLPProtocol)
	}

	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", " GRPC ")

	if got := otlpProtocol("traces"); got != "grpc" {
		t.Fatalf("generic protocol = %q, want grpc", got)
	}

	if supportedOTLPProtocol("traces") {
		t.Fatal("grpc protocol reported as supported")
	}

	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", "HTTP/PROTOBUF")

	if got := otlpProtocol("traces"); got != defaultOTLPProtocol {
		t.Fatalf("signal protocol = %q, want %q", got, defaultOTLPProtocol)
	}

	if !supportedOTLPProtocol("traces") {
		t.Fatal("http/protobuf trace protocol reported as unsupported")
	}

	if supportedOTLPProtocol("logs") {
		t.Fatal("logs inherited unsupported grpc protocol")
	}

	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_PROTOCOL", "http/protobuf")

	if !supportedOTLPProtocol("logs") {
		t.Fatal("http/protobuf log protocol reported as unsupported")
	}
}

func TestInit_EnabledWithoutConfiguredEndpoint(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	shutdown, handler, status := Init(ctx, Options{ServiceName: testServiceName})
	if shutdown == nil {
		t.Fatal("shutdown func is nil")
	}

	if handler == nil {
		t.Fatal("expected an OTLP slog handler when SDK is enabled")
	}

	if !status.Traces || !status.Logs {
		t.Errorf("status = %+v, want both signals enabled with SDK defaults", status)
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()

	shutdownErr := shutdown(shutdownCtx)
	if shutdownErr != nil {
		t.Errorf("shutdown returned error: %v", shutdownErr)
	}
}

func TestInit_DegradedWhenExportersFail(t *testing.T) {
	originalTraceFactory := traceExporterFactory
	originalLogFactory := logExporterFactory

	t.Cleanup(func() {
		traceExporterFactory = originalTraceFactory
		logExporterFactory = originalLogFactory
	})

	traceExporterFactory = func(context.Context) *otlptrace.Exporter { return nil }
	logExporterFactory = func(context.Context) *otlploghttp.Exporter { return nil }

	shutdown, handler, status := Init(context.Background(), Options{ServiceName: "degraded-service"})
	if handler != nil {
		t.Errorf("handler = %v, want nil when log export is unavailable", handler)
	}

	if status.Traces || status.Logs {
		t.Errorf("status = %+v, want both signals disabled", status)
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	shutdownErr := shutdown(shutdownCtx)
	if shutdownErr != nil {
		t.Errorf("shutdown() error = %v", shutdownErr)
	}
}

func TestInit_ReplacesPreviousProvidersAndShutdownIsIdempotent(t *testing.T) {
	_, firstHandler, firstStatus := Init(context.Background(), Options{ServiceName: "first-service"})
	if firstHandler == nil || !firstStatus.Traces || !firstStatus.Logs {
		t.Fatalf("first Init() = handler %v, status %+v", firstHandler, firstStatus)
	}

	shutdown, secondHandler, secondStatus := Init(context.Background(), Options{ServiceName: "second-service"})
	if secondHandler == nil || !secondStatus.Traces || !secondStatus.Logs {
		t.Fatalf("second Init() = handler %v, status %+v", secondHandler, secondStatus)
	}

	if got := currentTracerName(); got != "second-service" {
		t.Errorf("currentTracerName() = %q, want second-service", got)
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	shutdownErr := shutdown(shutdownCtx)
	if shutdownErr != nil {
		t.Errorf("first shutdown() error = %v", shutdownErr)
	}

	shutdownErr = shutdown(shutdownCtx)
	if shutdownErr != nil {
		t.Errorf("second shutdown() error = %v", shutdownErr)
	}
}

func TestInit_ExportsToSDKConfiguredEndpoints(t *testing.T) {
	requests := make(chan otlpRequest, 10)

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = io.Copy(io.Discard, request.Body)

		requests <- otlpRequest{
			path:          request.URL.Path,
			authorization: request.Header.Get("Authorization"),
			contentType:   request.Header.Get("Content-Type"),
		}

		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", server.URL+"/v1/traces")
	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", server.URL+"/v1/logs")
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "Authorization=Basic test-token")

	shutdown, handler, _ := Init(context.Background(), Options{
		ServiceName:           testServiceName,
		DeploymentEnvironment: testDeploymentEnv,
		ResourceAttributes:    map[string]string{legacyDeploymentEnvironmentKey: testDeploymentEnv},
	})
	if handler == nil {
		t.Fatal("expected an OTLP slog handler")
	}

	ctx, span := Tracer().Start(context.Background(), "test-span")
	slog.New(handler).InfoContext(ctx, "test log")
	span.End()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	shutdownErr := shutdown(shutdownCtx)
	if shutdownErr != nil {
		t.Fatalf("shutdown returned error: %v", shutdownErr)
	}

	close(requests)

	seen := make(map[string]bool)

	for request := range requests {
		seen[request.path] = true

		if request.authorization != "Basic test-token" {
			t.Errorf("unexpected Authorization header on %s: %q", request.path, request.authorization)
		}

		if request.contentType != "application/x-protobuf" {
			t.Errorf("unexpected Content-Type on %s: %q", request.path, request.contentType)
		}
	}

	if !seen["/v1/traces"] {
		t.Error("expected an OTLP trace export")
	}

	if !seen["/v1/logs"] {
		t.Error("expected an OTLP log export")
	}
}

func TestInit_GenericEndpointFromEnv(t *testing.T) {
	paths := make(chan string, 10)

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = io.Copy(io.Discard, request.Body)

		paths <- request.URL.Path

		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", server.URL)

	shutdown, handler, _ := Init(context.Background(), Options{ServiceName: testServiceName})
	if handler == nil {
		t.Fatal("expected an OTLP slog handler")
	}

	ctx, span := Tracer().Start(context.Background(), "test-span")
	slog.New(handler).InfoContext(ctx, "test log")
	span.End()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	shutdownErr := shutdown(shutdownCtx)
	if shutdownErr != nil {
		t.Fatalf("shutdown returned error: %v", shutdownErr)
	}

	close(paths)

	seen := make(map[string]bool)
	for path := range paths {
		seen[path] = true
	}

	if !seen["/v1/traces"] {
		t.Error("expected an OTLP trace export at /v1/traces")
	}

	if !seen["/v1/logs"] {
		t.Error("expected an OTLP log export at /v1/logs")
	}
}
