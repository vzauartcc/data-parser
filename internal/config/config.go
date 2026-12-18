package config

import (
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/caarlos0/env/v11"
)

type Config struct {
	AppVersion string `env:"APP_VERSION" envDefault:"dev"`

	MongoURI string `env:"MONGO_URI,required"`
	RedisURI string `env:"REDIS_URI,required"`

	LocalDevEnvironment bool `env:"LOCAL_DEV_ENVIRONMENT" envDefault:"false"`

	OTELSDKDisabled        bool   `env:"OTEL_SDK_DISABLED"        envDefault:"false"`
	OTELServiceName        string `env:"OTEL_SERVICE_NAME"`
	OTELResourceAttributes EnvMap `env:"OTEL_RESOURCE_ATTRIBUTES" envDefault:""`
}

const nodeNameEnvKey = "K8S_NODE_NAME"

type EnvMap map[string]string

func (e *EnvMap) UnmarshalText(text []byte) error {
	trimmed := strings.TrimSpace(string(text))
	if trimmed == "" {
		*e = make(map[string]string)

		return nil
	}

	result := make(map[string]string)

	for pair := range strings.SplitSeq(trimmed, ",") {
		pairParts := strings.SplitN(strings.TrimSpace(pair), "=", 2)
		if len(pairParts) != 2 {
			continue
		}

		key := strings.TrimSpace(pairParts[0])
		value := strings.TrimSpace(pairParts[1])

		if key == "" || value == "" {
			continue
		}

		result[key] = value
	}

	*e = result

	return nil
}

func ParseConfig() (*Config, error) {
	cfg := &Config{}

	err := env.Parse(cfg)
	if err != nil {
		return nil, err
	}

	cfg.stampNodeName()

	return cfg, nil
}

func (c *Config) IsDev() bool {
	return c.LocalDevEnvironment
}

func IsDevEnvironment() bool {
	enabled, err := strconv.ParseBool(strings.TrimSpace(os.Getenv("LOCAL_DEV_ENVIRONMENT")))

	return err == nil && enabled
}

func (c *Config) OTELDeploymentEnvironment() string {
	deploymentEnv := ""

	for _, key := range []string{"deployment.environment", "deployment.environment.name"} {
		resourceKey := strings.TrimSpace(c.OTELResourceAttributes[key])
		if resourceKey == "" {
			continue
		}

		deploymentEnv = resourceKey

		decoded, err := url.PathUnescape(resourceKey)
		if err == nil && decoded != "" {
			deploymentEnv = decoded
		}

		break
	}

	if c.IsDev() {
		return "development"
	}

	if deploymentEnv != "" {
		return deploymentEnv
	}

	return "production"
}

func (c *Config) stampNodeName() {
	if _, exists := c.OTELResourceAttributes["k8s.node.name"]; exists {
		return
	}

	node := strings.TrimSpace(os.Getenv(nodeNameEnvKey))
	if node == "" {
		return
	}

	if c.OTELResourceAttributes == nil {
		c.OTELResourceAttributes = EnvMap{}
	}

	c.OTELResourceAttributes["k8s.node.name"] = node
}
