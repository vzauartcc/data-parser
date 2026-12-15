package telemetry

import (
	"net/url"
	"os"
	"runtime"
	"runtime/debug"
	"sort"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
)

func standardResourceAttributes(opts Options) []attribute.KeyValue {
	environment := opts.DeploymentEnvironment

	version := strings.TrimSpace(opts.AppVersion)
	if version == "" {
		version = resourceAttribute(opts, "service.version")
	}

	instanceID := serviceInstanceID()
	if override := resourceAttribute(opts, "service.instance.id"); override != "" {
		instanceID = override
	}

	attributes := make([]attribute.KeyValue, 0, 5+len(opts.ResourceAttributes))
	attributes = append(attributes,
		semconv.ServiceName(serviceName(opts)),
		semconv.ServiceVersion(serviceVersion(version)),
		semconv.ServiceInstanceID(instanceID),
	)

	if environment != "" {
		attributes = append(attributes,
			attribute.String(string(semconv.DeploymentEnvironmentNameKey), environment),
			attribute.String(legacyDeploymentEnvironmentKey, environment),
		)
	}

	attributeKeys := make([]string, 0, len(opts.ResourceAttributes))
	for key := range opts.ResourceAttributes {
		attributeKeys = append(attributeKeys, key)
	}

	sort.Strings(attributeKeys)

	for _, key := range attributeKeys {
		switch key {
		case string(semconv.ServiceNameKey),
			string(semconv.ServiceVersionKey),
			string(semconv.ServiceInstanceIDKey),
			string(semconv.DeploymentEnvironmentNameKey),
			legacyDeploymentEnvironmentKey:
			continue
		}

		value := opts.ResourceAttributes[key]

		decoded, err := url.PathUnescape(value)
		if err == nil {
			value = decoded
		}

		attributes = append(attributes, attribute.String(key, value))
	}

	return attributes
}

func resourceAttribute(opts Options, key string) string {
	value := strings.TrimSpace(opts.ResourceAttributes[key])
	if value == "" {
		return ""
	}

	decoded, err := url.PathUnescape(value)
	if err == nil {
		return decoded
	}

	return value
}

func serviceVersion(version string) string {
	version = strings.TrimSpace(version)
	if version != "" {
		return version
	}

	info, ok := debug.ReadBuildInfo()
	if ok {
		buildVersion := readBuildVersion(info)

		if buildVersion.revision != "" {
			if buildVersion.modified {
				buildVersion.revision += "-dirty"
			}

			return buildVersion.revision
		}

		if info.Main.Version != "" && info.Main.Version != develBuildVersion {
			return info.Main.Version
		}
	}

	return runtime.Version()
}

type buildVersion struct {
	revision string
	modified bool
}

func readBuildVersion(info *debug.BuildInfo) buildVersion {
	var version buildVersion

	for _, setting := range info.Settings {
		switch setting.Key {
		case "vcs.revision":
			version.revision = setting.Value
		case "vcs.modified":
			version.modified = setting.Value == "true"
		}
	}

	return version
}

func serviceInstanceID() string {
	hostname, err := os.Hostname()
	if err != nil || hostname == "" {
		return unknownServiceInstanceIdentifier
	}

	return hostname
}

const (
	legacyDeploymentEnvironmentKey   = "deployment.environment"
	unknownServiceInstanceIdentifier = "unknown"
	develBuildVersion                = "(devel)"
)
