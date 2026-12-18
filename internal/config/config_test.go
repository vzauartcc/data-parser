package config

import (
	"os"
	"testing"
)

const (
	legacyDeploymentEnvKey  = "deployment.environment"
	semconvDeploymentEnvKey = "deployment.environment.name"
	productionEnvironment   = "production"
	stagingEnvironment      = "staging"
)

func TestParseConfig_TelemetryEnv(t *testing.T) {
	t.Setenv("MONGO_URI", "mongodb://localhost:27017/zau")
	t.Setenv("REDIS_URI", "redis://localhost:6379")
	t.Setenv("APP_VERSION", "abc123")
	t.Setenv("OTEL_SDK_DISABLED", "true")
	t.Setenv("OTEL_SERVICE_NAME", "zau-data-parser-staging")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES",
		legacyDeploymentEnvKey+"="+stagingEnvironment+",service.namespace=zau")

	cfg, err := ParseConfig()
	if err != nil {
		t.Fatalf("ParseConfig() error: %v", err)
	}

	if cfg.AppVersion != "abc123" {
		t.Errorf("AppVersion = %q", cfg.AppVersion)
	}

	if cfg.MongoURI != "mongodb://localhost:27017/zau" {
		t.Errorf("MongoURI = %q", cfg.MongoURI)
	}

	if cfg.RedisURI != "redis://localhost:6379" {
		t.Errorf("RedisURI = %q", cfg.RedisURI)
	}

	if !cfg.OTELSDKDisabled {
		t.Error("expected OTEL_SDK_DISABLED to be parsed")
	}

	if cfg.OTELServiceName != "zau-data-parser-staging" {
		t.Errorf("OTELServiceName = %q", cfg.OTELServiceName)
	}

	if cfg.OTELDeploymentEnvironment() != stagingEnvironment {
		t.Errorf("OTELDeploymentEnvironment() = %q", cfg.OTELDeploymentEnvironment())
	}

	if cfg.OTELResourceAttributes["service.namespace"] != "zau" {
		t.Errorf("OTELResourceAttributes = %v", cfg.OTELResourceAttributes)
	}
}

func TestParseConfig_StampsNodeName(t *testing.T) {
	t.Setenv("MONGO_URI", "mongodb://localhost:27017/zau")
	t.Setenv("REDIS_URI", "redis://localhost:6379")
	t.Setenv("K8S_NODE_NAME", " node-a ")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "service.namespace=zau")

	cfg, err := ParseConfig()
	if err != nil {
		t.Fatalf("ParseConfig() error = %v", err)
	}

	if got := cfg.OTELResourceAttributes["k8s.node.name"]; got != "node-a" {
		t.Errorf("k8s.node.name = %q, want %q", got, "node-a")
	}
}

func TestParseConfig_StampsNodeNameOnEmptyAttributes(t *testing.T) {
	t.Setenv("MONGO_URI", "mongodb://localhost:27017/zau")
	t.Setenv("REDIS_URI", "redis://localhost:6379")
	t.Setenv("K8S_NODE_NAME", "node-a")

	cfg, err := ParseConfig()
	if err != nil {
		t.Fatalf("ParseConfig() error = %v", err)
	}

	if got := cfg.OTELResourceAttributes["k8s.node.name"]; got != "node-a" {
		t.Errorf("k8s.node.name = %q, want %q", got, "node-a")
	}
}

func TestParseConfig_KeepsExplicitNodeName(t *testing.T) {
	t.Setenv("MONGO_URI", "mongodb://localhost:27017/zau")
	t.Setenv("REDIS_URI", "redis://localhost:6379")
	t.Setenv("K8S_NODE_NAME", "node-a")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "k8s.node.name=pinned")

	cfg, err := ParseConfig()
	if err != nil {
		t.Fatalf("ParseConfig() error = %v", err)
	}

	if got := cfg.OTELResourceAttributes["k8s.node.name"]; got != "pinned" {
		t.Errorf("k8s.node.name = %q, want %q", got, "pinned")
	}
}

func TestParseConfig_MissingRequired(t *testing.T) {
	// t.Setenv records the previous value for cleanup; unsetting afterwards
	// makes the required variables genuinely absent for ParseConfig.
	t.Setenv("MONGO_URI", "unset")
	t.Setenv("REDIS_URI", "unset")

	for _, key := range []string{"MONGO_URI", "REDIS_URI"} {
		t.Setenv(key, "unset")

		unsetErr := os.Unsetenv(key)
		if unsetErr != nil {
			t.Fatalf("Unsetenv(%q) error: %v", key, unsetErr)
		}
	}

	_, err := ParseConfig()
	if err == nil {
		t.Fatal("ParseConfig() error = nil, want an error for missing MONGO_URI/REDIS_URI")
	}
}

func TestEnvMapUnmarshalText(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  map[string]string
	}{
		{name: "empty", input: "", want: map[string]string{}},
		{name: "simple", input: "a=b,c=d", want: map[string]string{"a": "b", "c": "d"}},
		{name: "equals in value", input: "token=a=b", want: map[string]string{"token": "a=b"}},
		{name: "trims whitespace", input: " a = b ", want: map[string]string{"a": "b"}},
		{name: "duplicate keys last wins", input: "a=1,a=2", want: map[string]string{"a": "2"}},
		{name: "skips malformed", input: "broken,a=b,=b,c=", want: map[string]string{"a": "b"}},
		{name: "does not decode values", input: "a=%2Cb", want: map[string]string{"a": "%2Cb"}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var env EnvMap

			err := env.UnmarshalText([]byte(test.input))
			if err != nil {
				t.Fatalf("UnmarshalText() error = %v", err)
			}

			if len(env) != len(test.want) {
				t.Fatalf("UnmarshalText() = %v, want %v", env, test.want)
			}

			for key, want := range test.want {
				if got := env[key]; got != want {
					t.Errorf("env[%q] = %q, want %q", key, got, want)
				}
			}
		})
	}
}

func TestIsDevEnvironmentMatchesConfigBoolParsing(t *testing.T) {
	t.Setenv("LOCAL_DEV_ENVIRONMENT", "TRUE")

	if !IsDevEnvironment() {
		t.Error("IsDevEnvironment() = false, want true for TRUE")
	}

	t.Setenv("LOCAL_DEV_ENVIRONMENT", "not-a-bool")

	if IsDevEnvironment() {
		t.Error("IsDevEnvironment() = true for an invalid value")
	}
}

func TestOTELDeploymentEnvironment(t *testing.T) {
	tests := []struct {
		name       string
		attributes EnvMap
		localDev   bool
		want       string
	}{
		{
			name:       "legacy key",
			attributes: EnvMap{legacyDeploymentEnvKey: stagingEnvironment},
			want:       stagingEnvironment,
		},
		{
			name:       "semconv key",
			attributes: EnvMap{semconvDeploymentEnvKey: stagingEnvironment},
			want:       stagingEnvironment,
		},
		{
			name: "legacy key wins",
			attributes: EnvMap{
				legacyDeploymentEnvKey:  productionEnvironment,
				semconvDeploymentEnvKey: stagingEnvironment,
			},
			want: productionEnvironment,
		},
		{
			name:       "url encoded",
			attributes: EnvMap{legacyDeploymentEnvKey: "prod%2Fus"},
			want:       "prod/us",
		},
		{
			name: "defaults to production",
			want: productionEnvironment,
		},
		{
			name:       "local dev overrides attributes",
			attributes: EnvMap{legacyDeploymentEnvKey: productionEnvironment},
			localDev:   true,
			want:       "development",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := &Config{
				OTELResourceAttributes: test.attributes,
				LocalDevEnvironment:    test.localDev,
			}

			if got := cfg.OTELDeploymentEnvironment(); got != test.want {
				t.Errorf("OTELDeploymentEnvironment() = %q, want %q", got, test.want)
			}
		})
	}
}
