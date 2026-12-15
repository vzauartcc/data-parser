package telemetry

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/propagation"
	collectorlog "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	collectortrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	"google.golang.org/protobuf/proto"
)

var errExportFailed = errors.New("export failed")

func TestUnreachableEndpointDoesNotBlockStartupOrShutdown(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	endpoint := server.URL

	server.Close()

	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", endpoint+"/v1/traces")
	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", endpoint+"/v1/logs")

	shutdown, handler, _ := Init(context.Background(), Options{ServiceName: testServiceName})
	if handler == nil {
		t.Fatal("expected an OTLP slog handler")
	}

	ctx, span := Tracer().Start(context.Background(), "test-span")
	slog.New(handler).InfoContext(ctx, "still running")
	span.End()

	start := time.Now()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	shutdownErr := shutdown(shutdownCtx)
	if shutdownErr != nil {
		t.Errorf("shutdown returned error: %v", shutdownErr)
	}

	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("shutdown took %s, want <= 3s", elapsed)
	}
}

func TestShutdownIsBoundedWhenCollectorHangs(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		select {
		case <-release:
		case <-req.Context().Done():
		}
	}))

	defer func() {
		close(release)
		server.Close()
	}()

	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", server.URL+"/v1/traces")
	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", server.URL+"/v1/logs")

	shutdown, handler, _ := Init(context.Background(), Options{ServiceName: testServiceName})
	if handler == nil {
		t.Fatal("expected an OTLP slog handler")
	}

	ctx, span := Tracer().Start(context.Background(), "test-span")
	slog.New(handler).InfoContext(ctx, "still running")
	span.End()

	start := time.Now()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	shutdownErr := shutdown(shutdownCtx)
	if shutdownErr != nil {
		t.Errorf("shutdown returned error: %v", shutdownErr)
	}

	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("shutdown took %s, want <= 3s", elapsed)
	}
}

func TestExportErrorHandlerDoesNotFanOut(t *testing.T) {
	readPipe, writePipe, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe() error = %v", err)
	}

	previousStdout := os.Stdout

	os.Stdout = writePipe

	t.Cleanup(func() {
		os.Stdout = previousStdout
	})

	shutdown, _, _ := Init(context.Background(), Options{ServiceName: testServiceName})

	t.Cleanup(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()

		_ = shutdown(shutdownCtx)
	})

	var captured bytes.Buffer

	previous := slog.Default()

	slog.SetDefault(slog.New(slog.NewTextHandler(&captured, nil)))

	t.Cleanup(func() {
		slog.SetDefault(previous)
	})

	otel.GetErrorHandler().Handle(errExportFailed)

	os.Stdout = previousStdout

	closeErr := writePipe.Close()
	if closeErr != nil {
		t.Fatalf("closing stdout pipe: %v", closeErr)
	}

	diagnostics, readErr := io.ReadAll(readPipe)
	if readErr != nil {
		t.Fatalf("reading diagnostics: %v", readErr)
	}

	_ = readPipe.Close()

	if captured.Len() != 0 {
		t.Errorf("export error reached the global slog handler: %q", captured.String())
	}

	if !strings.Contains(string(diagnostics), "telemetry export error") {
		t.Errorf("stdout diagnostics %q missing export error", diagnostics)
	}
}

func TestPropagatorCarriesTraceContextAndBaggage(t *testing.T) {
	if _, handler, _ := Init(context.Background(), Options{ServiceName: testServiceName}); handler == nil {
		t.Fatal("expected an OTLP slog handler")
	}

	ctx, span := Tracer().Start(context.Background(), "test-span")
	defer span.End()

	member, err := baggage.NewMember("tenant", testNamespaceValue)
	if err != nil {
		t.Fatalf("baggage.NewMember() error = %v", err)
	}

	bag, err := baggage.New(member)
	if err != nil {
		t.Fatalf("baggage.New() error = %v", err)
	}

	carrier := propagation.MapCarrier{}

	otel.GetTextMapPropagator().Inject(baggage.ContextWithBaggage(ctx, bag), carrier)

	if carrier.Get("traceparent") == "" {
		t.Error("propagated carrier is missing traceparent")
	}

	if carrier.Get("baggage") != "tenant=zau" {
		t.Errorf("propagated baggage = %q, want %q", carrier.Get("baggage"), "tenant=zau")
	}
}

func TestTracerUsesConfiguredServiceName(t *testing.T) {
	previous := currentTracerName()

	t.Cleanup(func() {
		tracerName.Store(previous)
	})

	const customServiceName = "custom-service"

	if _, handler, _ := Init(context.Background(), Options{ServiceName: customServiceName}); handler == nil {
		t.Fatal("expected an OTLP slog handler")
	}

	if got := currentTracerName(); got != customServiceName {
		t.Errorf("currentTracerName() = %q, want %q", got, customServiceName)
	}
}

func TestExportsResourceAttributesAndTraceCorrelation(t *testing.T) {
	var (
		payloadMutex sync.Mutex
		payloads     = make(map[string][]byte)
	)

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			http.Error(writer, err.Error(), http.StatusInternalServerError)

			return
		}

		payloadMutex.Lock()

		payloads[request.URL.Path] = append(payloads[request.URL.Path], body...)

		payloadMutex.Unlock()

		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", server.URL+"/v1/traces")
	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", server.URL+"/v1/logs")

	shutdown, handler, status := Init(context.Background(), Options{
		ServiceName:           "correlation-service",
		AppVersion:            "v9.9.9",
		DeploymentEnvironment: testDeploymentEnv,
		ResourceAttributes:    map[string]string{serviceNamespaceKey: testNamespaceValue},
	})
	if handler == nil || !status.Traces || !status.Logs {
		t.Fatalf("Init() = handler %v, status %+v", handler, status)
	}

	ctx, span := Tracer().Start(context.Background(), "correlation-span")
	slog.New(handler).InfoContext(ctx, "correlated log", "answer", 42)
	span.End()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	shutdownErr := shutdown(shutdownCtx)
	if shutdownErr != nil {
		t.Fatalf("shutdown() error = %v", shutdownErr)
	}

	payloadMutex.Lock()

	tracePayload := append([]byte(nil), payloads["/v1/traces"]...)
	logPayload := append([]byte(nil), payloads["/v1/logs"]...)

	payloadMutex.Unlock()

	var traceRequest collectortrace.ExportTraceServiceRequest

	unmarshalErr := proto.Unmarshal(tracePayload, &traceRequest)
	if unmarshalErr != nil {
		t.Fatalf("unmarshal traces: %v", unmarshalErr)
	}

	if len(traceRequest.GetResourceSpans()) == 0 {
		t.Fatal("no resource spans exported")
	}

	attributes := resourceAttributeMap(traceRequest.GetResourceSpans()[0].GetResource().GetAttributes())

	wantAttributes := map[string]string{
		serviceNameKey:                 "correlation-service",
		serviceVersionKey:              "v9.9.9",
		"deployment.environment.name":  testDeploymentEnv,
		legacyDeploymentEnvironmentKey: testDeploymentEnv,
		serviceNamespaceKey:            testNamespaceValue,
	}

	for key, want := range wantAttributes {
		if got := attributes[key]; got != want {
			t.Errorf("resource attribute %q = %q, want %q", key, got, want)
		}
	}

	var foundSpan bool

	for _, resourceSpans := range traceRequest.GetResourceSpans() {
		for _, scopeSpans := range resourceSpans.GetScopeSpans() {
			for _, exportedSpan := range scopeSpans.GetSpans() {
				if exportedSpan.GetName() == "correlation-span" {
					foundSpan = true
				}
			}
		}
	}

	if !foundSpan {
		t.Error("exported spans are missing correlation-span")
	}

	var logRequest collectorlog.ExportLogsServiceRequest

	unmarshalErr = proto.Unmarshal(logPayload, &logRequest)
	if unmarshalErr != nil {
		t.Fatalf("unmarshal logs: %v", unmarshalErr)
	}

	spanContext := span.SpanContext()
	traceID := spanContext.TraceID()
	spanID := spanContext.SpanID()

	var foundLog bool

	for _, resourceLogs := range logRequest.GetResourceLogs() {
		for _, scopeLogs := range resourceLogs.GetScopeLogs() {
			for _, record := range scopeLogs.GetLogRecords() {
				if record.GetBody().GetStringValue() != "correlated log" {
					continue
				}

				foundLog = true

				if !bytes.Equal(record.GetTraceId(), traceID[:]) {
					t.Errorf("log trace_id = %x, want %s", record.GetTraceId(), traceID)
				}

				if !bytes.Equal(record.GetSpanId(), spanID[:]) {
					t.Errorf("log span_id = %x, want %s", record.GetSpanId(), spanID)
				}
			}
		}
	}

	if !foundLog {
		t.Error("exported logs are missing correlated log")
	}
}

func resourceAttributeMap(attributes []*commonpb.KeyValue) map[string]string {
	result := make(map[string]string, len(attributes))

	for _, attr := range attributes {
		result[attr.GetKey()] = attr.GetValue().GetStringValue()
	}

	return result
}
