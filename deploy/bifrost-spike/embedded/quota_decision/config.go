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
	// outboxShutdownTimeout bounds how long Cleanup waits for an in-flight
	// usage delivery. The compose stop grace period is larger.
	outboxShutdownTimeout = 20 * time.Second
	// defaultOutboxMaxEvents and defaultOutboxMaxBytes bound the durable
	// spool of the usage events. The spool holds the events of a gateway that
	// cannot reach the Controller, so it is bounded: a gateway that stays
	// disconnected for a long time must not fill the disk of its host.
	defaultOutboxMaxEvents = 1000
	defaultOutboxMaxBytes  = 8 << 20
	// defaultOutboxFlushInterval is the interval of the background retry of
	// the spooled events.
	defaultOutboxFlushInterval = 15 * time.Second
)

// Config is the configuration of the plugin. It is the same document the
// gateway reads for every plugin, so the fields carry their json names.
type Config struct {
	ControllerURL   string `json:"controller_url"`
	ControllerToken string `json:"controller_token"`
	// ProviderInstances are the provider instances the deployment manages,
	// one name per instance: the instance names the deployment identity
	// of the account, so the check of the decision is an exact one and not
	// a guess on the name of the provider.
	ProviderInstances []string `json:"provider_instances"`
	DecisionHeader    string   `json:"decision_header"`
	SessionHeader     string   `json:"session_header"`
	TimeoutSeconds    float64  `json:"timeout_seconds"`
	// UsageDeliveryTimeoutSeconds is the budget of the whole delivery of one
	// usage event, the retries included. The attempts share this budget, so
	// the wait of the callback does not grow with the number of the attempts.
	UsageDeliveryTimeoutSeconds    float64 `json:"usage_delivery_timeout_seconds"`
	UsageURL                       string  `json:"usage_url"`
	UsageToken                     string  `json:"usage_token"`
	AllowUnauthenticatedController bool    `json:"allow_unauthenticated_controller"`
	AllowUnauthenticatedUsage      bool    `json:"allow_unauthenticated_usage"`
	// UsageOutboxPath is the directory of the durable spool of the usage
	// events. Empty keeps the delivery in the memory of the gateway: an event
	// that the Controller does not accept is lost, and the loss is visible in
	// the log. A path makes the delivery durable: the event is written to the
	// spool before it is delivered and is retried until the Controller
	// accepts it, so the event survives a restart of the gateway and of the
	// Controller.
	UsageOutboxPath string `json:"usage_outbox_path"`
	// UsageOutboxMaxEvents bounds the number of the events the spool may
	// hold. An event that does not fit is refused and the refusal is
	// reported, so a full spool is an alert and not a silent loss.
	UsageOutboxMaxEvents int `json:"usage_outbox_max_events"`
	// UsageOutboxMaxBytes bounds the total size of the spool, for the same
	// reason.
	UsageOutboxMaxBytes int64 `json:"usage_outbox_max_bytes"`
	// UsageOutboxFlushSeconds is the interval of the background retry of the
	// spooled events.
	UsageOutboxFlushSeconds float64 `json:"usage_outbox_flush_seconds"`
}

// Init builds the plugin from the configuration of the gateway. A
// configuration that cannot be understood is refused: a plugin that runs with
// a half-read configuration is worse than a gateway that does not start.
func Init(raw any) (schemas.BasePlugin, error) {
	cfg := Config{
		ControllerURL:           "http://127.0.0.1:8080",
		DecisionHeader:          defaultDecisionHeader,
		SessionHeader:           defaultSessionHeader,
		TimeoutSeconds:          defaultTimeout.Seconds(),
		UsageOutboxMaxEvents:    defaultOutboxMaxEvents,
		UsageOutboxMaxBytes:     defaultOutboxMaxBytes,
		UsageOutboxFlushSeconds: defaultOutboxFlushInterval.Seconds(),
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
	instances := make([]string, 0, len(cfg.ProviderInstances))
	for _, name := range cfg.ProviderInstances {
		if name = strings.TrimSpace(name); name != "" {
			instances = append(instances, name)
		}
	}
	cfg.ProviderInstances = instances
	cfg.UsageOutboxPath = strings.TrimSpace(cfg.UsageOutboxPath)
	cfg.DecisionHeader = strings.ToLower(strings.TrimSpace(cfg.DecisionHeader))
	cfg.SessionHeader = strings.ToLower(strings.TrimSpace(cfg.SessionHeader))
	if cfg.ControllerURL == "" {
		return nil, fmt.Errorf("controller_url is required")
	}
	// An empty list of instances is a deployment that manages no provider:
	// every decision is refused, and the gateway serves nothing. It is not
	// a configuration error, because a gateway that serves nothing is a
	// state an operator can reach on purpose.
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
	if cfg.UsageDeliveryTimeoutSeconds > maxUsageDelivery.Seconds() {
		return nil, fmt.Errorf("usage_delivery_timeout_seconds must not exceed %v", maxUsageDelivery)
	}
	// The bounds of the spool are mandatory. An omitted field keeps the
	// documented default; an explicit zero or a negative value is refused
	// because zero would otherwise mean an unbounded durable spool.
	if cfg.UsageOutboxMaxEvents <= 0 {
		return nil, fmt.Errorf("usage_outbox_max_events must be positive")
	}
	if cfg.UsageOutboxMaxBytes <= 0 {
		return nil, fmt.Errorf("usage_outbox_max_bytes must be positive")
	}
	if math.IsNaN(cfg.UsageOutboxFlushSeconds) || math.IsInf(cfg.UsageOutboxFlushSeconds, 0) {
		return nil, fmt.Errorf("usage_outbox_flush_seconds is not a finite number")
	}
	if cfg.UsageOutboxFlushSeconds <= 0 {
		cfg.UsageOutboxFlushSeconds = defaultOutboxFlushInterval.Seconds()
	}
	if cfg.UsageOutboxPath == "" {
		return nil, fmt.Errorf("usage_outbox_path is required: usage events cannot use memory-only delivery")
	}
	if strings.TrimSpace(cfg.UsageURL) == "" {
		return nil, fmt.Errorf("usage_url is required: usage events need a delivery endpoint")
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
	p := &Plugin{
		cfg: cfg,
		client: &http.Client{
			Timeout: timeout,
			// A redirect is not the Controller: the lookup stays on the
			// configured host instead of following a Location header.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	// The durable spool is opened before the gateway serves anything: a
	// gateway that cannot open its spool must not start and then lose the
	// events of the requests it serves.
	outbox, err := openUsageOutbox(cfg.UsageOutboxPath, cfg.UsageOutboxMaxEvents, cfg.UsageOutboxMaxBytes)
	if err != nil {
		return nil, fmt.Errorf("usage outbox: %w", err)
	}
	// The state of the spool is written before the gateway serves anything.
	// Without a confirmed initial status there is no readiness contract.
	if err := outbox.writeStatus(); err != nil {
		return nil, fmt.Errorf("usage outbox initial status: %w", err)
	}
	p.outbox = outbox
	p.startOutboxFlusher()
	return p, nil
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
