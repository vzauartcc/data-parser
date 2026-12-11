package telemetry

import (
	"os"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
)

const (
	testServiceName       = "test-service"
	testVersion           = "v1.2.3"
	testEnvironment       = "production"
	testDeploymentEnv     = "test"
	serviceNameKey        = "service.name"
	serviceVersionKey     = "service.version"
	serviceNamespaceKey   = "service.namespace"
	testNamespaceValue    = "zau"
	ignoredAttributeValue = "ignored"
)

func hostname(t *testing.T) string {
	t.Helper()

	name, err := os.Hostname()
	if err != nil {
		t.Fatalf("os.Hostname() error = %v", err)
	}

	return name
}

func TestStandardResourceAttributes(t *testing.T) {
	attributes := standardResourceAttributes(Options{
		ServiceName:           testServiceName,
		AppVersion:            testVersion,
		DeploymentEnvironment: testEnvironment,
	})

	want := map[attribute.Key]string{
		semconv.ServiceNameKey:                        testServiceName,
		semconv.ServiceVersionKey:                     testVersion,
		semconv.ServiceInstanceIDKey:                  hostname(t),
		semconv.DeploymentEnvironmentNameKey:          testEnvironment,
		attribute.Key(legacyDeploymentEnvironmentKey): testEnvironment,
	}

	assertAttributes(t, attributes, want)
}

func TestStandardResourceAttributesExtraValues(t *testing.T) {
	attributes := standardResourceAttributes(Options{
		ServiceName:           testServiceName,
		AppVersion:            testVersion,
		DeploymentEnvironment: testEnvironment,
		ResourceAttributes: map[string]string{
			serviceNameKey:                 ignoredAttributeValue,
			serviceVersionKey:              ignoredAttributeValue,
			legacyDeploymentEnvironmentKey: ignoredAttributeValue,
			"deployment.environment.name":  ignoredAttributeValue,
			"service.instance.id":          "custom-instance",
			"custom.attribute":             "prod%2Fus",
			serviceNamespaceKey:            testNamespaceValue,
		},
	})

	want := map[attribute.Key]string{
		semconv.ServiceNameKey:                        testServiceName,
		semconv.ServiceVersionKey:                     testVersion,
		semconv.ServiceInstanceIDKey:                  "custom-instance",
		semconv.DeploymentEnvironmentNameKey:          testEnvironment,
		attribute.Key(legacyDeploymentEnvironmentKey): testEnvironment,
		"custom.attribute":                            "prod/us",
		serviceNamespaceKey:                           testNamespaceValue,
	}

	assertAttributes(t, attributes, want)
}

func TestStandardResourceAttributesEmptyEnvironment(t *testing.T) {
	attributes := standardResourceAttributes(Options{ServiceName: testServiceName})

	for _, attr := range attributes {
		if attr.Key == semconv.DeploymentEnvironmentNameKey || attr.Key == legacyDeploymentEnvironmentKey {
			t.Errorf("unexpected empty environment attribute %q", attr.Key)
		}
	}
}

func TestStandardResourceAttributesFromResourceEnv(t *testing.T) {
	attributes := standardResourceAttributes(Options{
		ResourceAttributes: map[string]string{
			serviceNameKey:        "env-service",
			serviceVersionKey:     "v1.4.0",
			"service.instance.id": "env-instance",
		},
	})

	want := map[attribute.Key]string{
		semconv.ServiceNameKey:       "env-service",
		semconv.ServiceVersionKey:    "v1.4.0",
		semconv.ServiceInstanceIDKey: "env-instance",
	}

	assertAttributes(t, attributes, want)
}

func TestServiceVersionUsesAppVersion(t *testing.T) {
	got := serviceVersion(testVersion)
	if got != testVersion {
		t.Errorf("serviceVersion(%q) = %q, want %q", testVersion, got, testVersion)
	}
}

func TestServiceVersionFallsBack(t *testing.T) {
	if got := serviceVersion(""); got == "" {
		t.Error("serviceVersion(\"\") is empty, want a build or runtime fallback")
	}
}

func TestServiceInstanceIDUsesHostname(t *testing.T) {
	if got := serviceInstanceID(); got != hostname(t) {
		t.Errorf("serviceInstanceID() = %q, want %q", got, hostname(t))
	}
}

func assertAttributes(t *testing.T, attributes []attribute.KeyValue, want map[attribute.Key]string) {
	t.Helper()

	if len(attributes) != len(want) {
		t.Fatalf("got %d attributes, want %d", len(attributes), len(want))
	}

	for _, attr := range attributes {
		expected, found := want[attr.Key]
		if !found {
			t.Fatalf("unexpected attribute %q", attr.Key)
		}

		if got := attr.Value.AsString(); got != expected {
			t.Errorf("attribute %q = %q, want %q", attr.Key, got, expected)
		}
	}
}
