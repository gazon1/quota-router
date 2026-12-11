package quota_decision

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

const (
	defaultTimeout = 5 * time.Second
	// maxTimeout bounds every timeout of the plugin. A configured timeout is
	// the bound of a network call the gateway makes on behalf of a request, so
	// it stays a small number of seconds: a larger one would hold the request
	// open without a reason.
	maxTimeout = 5 * time.Minute
	// maxUsageDelivery is the bound of the whole delivery of one usage event,
	// retries included. It is a constant, so the wait of the callback does not
	// grow with the number of the attempts or with the configured timeout.
	maxUsageDelivery = 30 * time.Second
)

// Config is the configuration of the plugin. It is the same document the
// gateway reads for every plugin, so the fields carry their json names.
type Config struct {
	ControllerURL   string  `json:"controller_url"`
	ControllerToken string  `json:"controller_token"`
	ProviderPrefix  string  `json:"provider_prefix"`
	DecisionHeader  string  `json:"decision_header"`
	SessionHeader   string  `json:"session_header"`
	TimeoutSeconds  float64 `json:"timeout_seconds"`
	// UsageDeliveryTimeoutSeconds is the budget of the whole delivery of one
	// usage event, the retries included. The attempts share this budget, so
	// the wait of the callback does not grow with the number of the attempts.
	UsageDeliveryTimeoutSeconds    float64 `json:"usage_delivery_timeout_seconds"`
	UsageURL                       string  `json:"usage_url"`
	UsageToken                     string  `json:"usage_token"`
	AllowUnauthenticatedController bool    `json:"allow_unauthenticated_controller"`
	AllowUnauthenticatedUsage      bool    `json:"allow_unauthenticated_usage"`
}

// Init builds the plugin from the configuration of the gateway. A
// configuration that cannot be understood is refused: a plugin that runs with
// a half-read configuration is worse than a gateway that does not start.
func Init(raw any) (schemas.BasePlugin, error) {
	cfg := Config{
		ControllerURL:  "http://127.0.0.1:8080",
		ProviderPrefix: "commandcode-account-",
		DecisionHeader: defaultDecisionHeader,
		SessionHeader:  defaultSessionHeader,
		TimeoutSeconds: defaultTimeout.Seconds(),
	}
	if raw != nil {
		b, err := json.Marshal(raw)
		if err != nil {
			return nil, fmt.Errorf("marshal quota-decision config: %w", err)
		}
		if err := json.Unmarshal(b, &cfg); err != nil {
			return nil, fmt.Errorf("parse quota-decision config: %w", err)
		}
	}
	cfg.ControllerURL = strings.TrimRight(strings.TrimSpace(cfg.ControllerURL), "/")
	cfg.ProviderPrefix = strings.TrimSpace(cfg.ProviderPrefix)
	cfg.DecisionHeader = strings.ToLower(strings.TrimSpace(cfg.DecisionHeader))
	cfg.SessionHeader = strings.ToLower(strings.TrimSpace(cfg.SessionHeader))
	if cfg.ControllerURL == "" {
		return nil, fmt.Errorf("controller_url is required")
	}
	if cfg.ProviderPrefix == "" {
		return nil, fmt.Errorf("provider_prefix is required")
	}
	if cfg.DecisionHeader == "" {
		cfg.DecisionHeader = defaultDecisionHeader
	}
	if cfg.SessionHeader == "" {
		cfg.SessionHeader = defaultSessionHeader
	}
	// A timeout that is not a finite number, or one that is larger than the
	// bound, is a configuration error: it is not silently repaired, because a
	// repaired timeout is not the timeout the operator asked for.
	if math.IsNaN(cfg.TimeoutSeconds) || math.IsInf(cfg.TimeoutSeconds, 0) {
		return nil, fmt.Errorf("timeout_seconds is not a finite number")
	}
	if cfg.TimeoutSeconds <= 0 {
		cfg.TimeoutSeconds = defaultTimeout.Seconds()
	}
	if cfg.TimeoutSeconds > maxTimeout.Seconds() {
		return nil, fmt.Errorf("timeout_seconds must not exceed %v", maxTimeout)
	}
	// The budget of a usage delivery is the bound of the whole delivery of one
	// event, the retries included. It is bounded like the timeout of a call,
	// because it holds the callback of the request.
	if math.IsNaN(cfg.UsageDeliveryTimeoutSeconds) || math.IsInf(cfg.UsageDeliveryTimeoutSeconds, 0) {
		return nil, fmt.Errorf("usage_delivery_timeout_seconds is not a finite number")
	}
	if cfg.UsageDeliveryTimeoutSeconds <= 0 {
		cfg.UsageDeliveryTimeoutSeconds = maxUsageDelivery.Seconds()
	}
	if cfg.UsageDeliveryTimeoutSeconds > maxTimeout.Seconds() {
		return nil, fmt.Errorf("usage_delivery_timeout_seconds must not exceed %v", maxTimeout)
	}
	// The timeout becomes a duration, and a duration of zero is no timeout at
	// all: a client without a timeout waits for the peer forever. A value that
	// rounds down to zero is therefore refused instead of disabling the bound.
	timeout := time.Duration(cfg.TimeoutSeconds * float64(time.Second))
	if timeout <= 0 {
		return nil, fmt.Errorf("timeout_seconds is below the resolution of a duration")
	}
	var err error
	if cfg.ControllerToken, err = resolveSecret("controller_token", cfg.ControllerToken); err != nil {
		return nil, err
	}
	if cfg.UsageToken, err = resolveSecret("usage_token", cfg.UsageToken); err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.ControllerToken) == "" && !cfg.AllowUnauthenticatedController {
		return nil, fmt.Errorf("controller_token is required unless allow_unauthenticated_controller is true")
	}
	if cfg.UsageURL != "" && strings.TrimSpace(cfg.UsageToken) == "" && !cfg.AllowUnauthenticatedUsage {
		return nil, fmt.Errorf("usage_token is required unless allow_unauthenticated_usage is true")
	}
	return &Plugin{
		cfg: cfg,
		client: &http.Client{
			Timeout: timeout,
			// A redirect is not the Controller: the lookup stays on the
			// configured host instead of following a Location header.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// resolveSecret reads a secret that the configuration points at. A secret of
// the form env.NAME names an environment variable: a name that points at
// nothing is a configuration error, not an empty secret.
func resolveSecret(name, value string) (string, error) {
	value = strings.TrimSpace(value)
	if !strings.HasPrefix(value, "env.") {
		return value, nil
	}
	envName := strings.TrimPrefix(value, "env.")
	resolved := strings.TrimSpace(os.Getenv(envName))
	if resolved == "" {
		return "", fmt.Errorf("%s references empty or missing environment variable %s", name, envName)
	}
	return resolved, nil
}
