// Package config loads and validates the quota controller configuration.
//
// Precedence, applied in this order: built-in defaults, then the optional YAML
// file, then environment variables. Values are unmarshaled into typed structs
// and validated once at startup; the rest of the program consumes Config and
// never sees koanf.
package config

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/go-viper/mapstructure/v2"
	"github.com/knadh/koanf/parsers/yaml"
	env "github.com/knadh/koanf/providers/env/v2"
	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/v2"

	"github.com/gazon1/quota-router/internal/performance"
	"github.com/gazon1/quota-router/internal/settings"
)

// EnvPrefix prefixes every environment variable the loader reads. EnvDelim
// separates YAML nesting levels in a variable name, so a single underscore stays
// available inside field names: QUOTA_ROUTER_PROVIDERS__MINIMAX__API_KEY ->
// providers.minimax.api_key.
const (
	EnvPrefix     = "QUOTA_ROUTER_"
	EnvDelim      = "__"
	ConfigFileEnv = EnvPrefix + "CONFIG_FILE"
	// envHyphenEscape encodes a literal hyphen inside one environment variable
	// name segment: FREE_H_CODING addresses the alias free-coding. Only
	// environment names use it; file keys are literal. A segment that is
	// exactly "h" is left alone, so a provider named h keeps its name.
	envHyphenEscape = "_h_"
)

// Config is the whole runtime configuration.
type Config struct {
	Server Server `koanf:"server"`
	// Catalogue is the model catalogue of the deployment: the routing aliases
	// and the entries they resolve to. It is the only registry of models, and
	// the gateway configuration is a projection of it.
	Catalogue Catalogue `koanf:"catalogue"`
	// An empty provider entry is not refused here: a provider that documents
	// no quota API has nothing to configure. A provider that does need a URL
	// or a credential is refused at startup, by its own adapter.
	// The id of a provider is a name of a single word that the environment
	// can address: the id is a segment of the name of the variable that holds
	// its credential, and the encoding of that segment refuses everything
	// but lowercase letters, digits and a hyphen. An id that the environment
	// cannot address is refused here, before the services start.
	Providers map[string]Provider `koanf:"providers" validate:"dive,keys,provider_id"`
	Budgets   Budgets             `koanf:"budgets"`
	Polling   Polling             `koanf:"polling"`
	// ModelDiscovery configures the refresh of the model catalogue from the
	// providers that document a model listing.
	ModelDiscovery ModelDiscovery `koanf:"model_discovery"`
	Routing        Routing        `koanf:"routing"`
	Performance    Performance    `koanf:"performance"`
	Shadow         Shadow         `koanf:"shadow"`
	SQLite         SQLite         `koanf:"sqlite"`
	Auth           Auth           `koanf:"auth"`
	Observability  Observability  `koanf:"observability"`
	Admin          Admin          `koanf:"admin"`
}

// Budgets configures the local daily request caps: how many requests this
// installation may route to a provider and to a canonical model per local
// day. They are local caps, not provider subscription quotas, and nothing
// subtracts from a provider's quota because of them.
//
// The keys are canonical identities, never client aliases: a provider id and
// the canonical model key "<provider>/<upstream model>". Two aliases that
// reach the same upstream model therefore share one counter.
type Budgets struct {
	// Timezone is the IANA zone whose local calendar day is the budget period.
	// The default is UTC. A day in that zone is 23 or 25 hours on a DST
	// transition, and the cap resets at local midnight, not 24 hours after the
	// first request.
	Timezone string `koanf:"timezone" validate:"omitempty,iana_timezone"`
	// Providers caps every request for one canonical provider.
	Providers map[string]Budget `koanf:"providers" validate:"dive,keys,provider_id,endkeys"`
	// Models caps every request for one canonical provider and model.
	Models map[string]Budget `koanf:"models" validate:"dive,keys,model_id,endkeys"`
}

// Budget is one local daily request cap.
type Budget struct {
	// DailyRequests is the hard maximum of admitted attempts per local day.
	// Absent means unlimited, 0 denies every request, and a positive value is
	// the maximum.
	DailyRequests *int `koanf:"daily_requests" validate:"omitempty,gte=0"`
}

// Server configures the controller's own HTTP server.
type Server struct {
	Addr              string        `koanf:"addr" validate:"required"`
	ShutdownTimeout   time.Duration `koanf:"shutdown_timeout" validate:"gt=0"`
	ReadHeaderTimeout time.Duration `koanf:"read_header_timeout" validate:"gt=0"`
	ReadTimeout       time.Duration `koanf:"read_timeout" validate:"gt=0"`
	WriteTimeout      time.Duration `koanf:"write_timeout" validate:"gt=0"`
	IdleTimeout       time.Duration `koanf:"idle_timeout" validate:"gt=0"`
}

// Catalogue is the model catalogue of the deployment: a routing alias to the
// entry it resolves to. It is the neutral namespace the controller and the
// gateway projection read; the proxy it replaced had a namespace of its own,
// and nothing of that belongs here any more.
type Catalogue struct {
	// Aliases maps a routing alias to the entry the alias resolves to.
	Aliases map[string]Model `koanf:"aliases" validate:"dive,keys,alias_name,endkeys,required"`
}

// Provider is one quota provider the controller polls directly.
type Provider struct {
	// BaseURL is the provider's quota surface. It is required only for a
	// provider whose quota adapter calls the provider: a provider that
	// documents no quota API has no surface to point at, and the adapter that
	// records that fact needs neither a URL nor a credential.
	BaseURL string `koanf:"base_url" validate:"omitempty,http_url"`
	APIKey  Secret `koanf:"api_key"`
	// InferenceBaseURL is the base URL of the provider's inference API. It is
	// not the quota surface: BaseURL is where the quota is read, this is where
	// the requests of the clients go. A gateway projection (the Bifrost
	// configuration) reads it from here, so the gateway does not carry a
	// second, editable copy of the provider.
	InferenceBaseURL string `koanf:"inference_base_url" validate:"omitempty,http_url"`
	// Gateway describes how a gateway reaches the provider. It is the shape
	// of the provider for the Bifrost projection: the base provider type and
	// the requests the provider is allowed to serve.
	Gateway Gateway `koanf:"gateway"`
	// Discovery describes the model listing of the provider. It is empty when
	// the provider documents no listing: such a provider keeps its explicit
	// local model definitions and is never asked for a list.
	Discovery ProviderDiscovery `koanf:"discovery"`
	// Capabilities describes what the provider itself documents: whether it
	// has a model listing and whether it has a subscription quota API. The two
	// are independent, and neither of them is a property of the models the
	// provider serves: streaming and tool calling stay on the models.
	Capabilities ProviderCapabilities `koanf:"capabilities"`
	// Entitlement declares the permission of the account of the provider for
	// the models of the provider, keyed by the upstream model id.
	//
	// It is an operator-owned override of a fact about the account: a
	// model that is not named keeps the unknown entitlement, and an unknown
	// entitlement never grants anything. The discovery never writes it: a
	// model listing establishes that a model was seen, not that the account
	// may use it.
	Entitlement map[string]Entitlement `koanf:"entitlement" validate:"dive,keys,model_name,endkeys,oneof=unknown granted denied"`
	// Enabled reports whether the provider is polled and exposed. Absent
	// means enabled, for backward compatibility.
	Enabled *bool `koanf:"enabled"`
}

// ProviderDiscovery is the model-discovery contract of one provider: where its
// listing is and how the listing is authenticated. It is part of the provider
// definition, so the listing of a provider is described next to the endpoints
// of the same provider and not in a second registry.
type ProviderDiscovery struct {
	// Enabled reports whether the controller asks this provider for its model
	// listing. Absent means disabled: a provider that documents no listing
	// keeps its explicit local model entries.
	Enabled bool `koanf:"enabled"`
	// Path is the path of the listing, appended to the inference base URL of
	// the provider. It is written out because the two documented listings sit
	// at different paths and guessing one of them would ask the wrong URL.
	Path string `koanf:"path" validate:"omitempty,startswith=/"`
	// Auth is the authentication shape of the listing. Only the bearer shape
	// is supported: it is the shape both built-in providers document.
	Auth string `koanf:"auth" validate:"omitempty,oneof=bearer"`
}

// ModelDiscovery configures the refresh of the model catalogue.
type ModelDiscovery struct {
	// Interval is the normal cadence between two refreshes of one provider.
	Interval time.Duration `koanf:"interval" validate:"gt=0"`
	// RequestTimeout bounds one request to a provider.
	RequestTimeout time.Duration `koanf:"request_timeout" validate:"gt=0"`
	// StaleAfter is how long a discovery result stays fresh. A result older
	// than this is reported as stale and is not acted on.
	StaleAfter time.Duration `koanf:"stale_after" validate:"gt=0"`
	// Attempts bounds one refresh, the first attempt included. A provider that
	// stays down is retried at the normal cadence instead of in a tight loop.
	Attempts int `koanf:"attempts" validate:"omitempty,gte=1"`
	// MissingGrace is how long a model the provider no longer lists stays in
	// the observed catalogue. The model is marked absent at once and leaves
	// the observed catalogue when the grace passes, so one listing that lost
	// a model does not delete its history. Zero removes it at the next
	// refresh.
	MissingGrace time.Duration `koanf:"missing_grace" validate:"gte=0"`
}

// Gateway is the shape of one provider for a gateway that fronts it.
//
// It lives in the provider entry of the canonical configuration, so the
// generated gateway configuration is a projection of the catalogue and not a
// second registry that an operator can edit next to it.
type Gateway struct {
	// BaseProviderType is the provider family the gateway speaks. Empty means
	// openai, the only family the measured providers use.
	BaseProviderType string `koanf:"base_provider_type" validate:"omitempty,oneof=openai anthropic"`
	// AllowedRequests names the requests the provider may serve. A request
	// that is not named is refused, so a provider that cannot carry a request
	// never receives it.
	AllowedRequests map[string]bool `koanf:"allowed_requests"`
}

// runtime converts the adapter shape to the runtime shape. It is the
// capability of the gateway adapter, and it is read apart from the
// capabilities of the upstream models: a route that translates a request
// does not make the upstream support it.
func (g Gateway) runtime() settings.GatewayCapabilities {
	return settings.GatewayCapabilities{AllowedRequests: g.AllowedRequests}
}

// IsEnabled reports whether the provider is enabled. Absent means enabled.
func (p Provider) IsEnabled() bool {
	return p.Enabled == nil || *p.Enabled
}

// Polling configures the quota polling loop.
type Polling struct {
	Interval       time.Duration `koanf:"interval" validate:"gt=0"`
	RequestTimeout time.Duration `koanf:"request_timeout" validate:"gt=0"`
}

// SQLite configures quota snapshot persistence.
type SQLite struct {
	Path        string        `koanf:"path" validate:"required,sqlite_path"`
	BusyTimeout time.Duration `koanf:"busy_timeout" validate:"gt=0"`
	// Retention bounds history. Zero keeps everything.
	Retention Retention `koanf:"retention"`
}

// Retention bounds how long persisted history is kept. The newest state per
// provider always survives, so cleanup never removes what routing reads.
type Retention struct {
	QuotaSnapshots   time.Duration `koanf:"quota_snapshots" validate:"gte=0"`
	ProviderHealth   time.Duration `koanf:"provider_health" validate:"gte=0"`
	UsageRecords     time.Duration `koanf:"usage_records" validate:"gte=0"`
	RoutingDecisions time.Duration `koanf:"routing_decisions" validate:"gte=0"`
	// BudgetAdmissions bounds the admission ledger of the local daily request
	// budgets. It is never shorter than two days, so a record that still
	// counts towards the running period is not pruned.
	BudgetAdmissions time.Duration `koanf:"budget_admissions" validate:"gte=0"`
}

// Auth holds the bearer token for the controller's own HTTP API.
type Auth struct {
	Token Secret `koanf:"token"`
}

// Admin configures the separate operator management surface.
type Admin struct {
	// Token is the bearer token for /v1/admin/*. It is distinct from Auth.Token.
	Token Secret `koanf:"token"`
	// ConfigPath is the versioned operator config file. Empty keeps revision 0
	// in memory only and makes mutations fail: a desired change that cannot
	// survive restart must not be accepted as durable operator configuration.
	ConfigPath string `koanf:"config_path"`
}

// Observability configures logging and the Prometheus endpoint.
type Observability struct {
	Level string `koanf:"level" validate:"required,oneof=debug info warn error"`
	// MetricsAddr is the address the Prometheus endpoint listens on. The
	// default binds the loopback interface only, so the endpoint is
	// reachable from the machine and not from the network. An empty address
	// disables the endpoint.
	MetricsAddr string `koanf:"metrics_addr"`
}

// SlogLevel returns the configured level. Validate rejects other values, so the
// fallback only covers a zero Observability.
func (o Observability) SlogLevel() slog.Level {
	switch o.Level {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// Default returns the built-in defaults. Every setting has one: the service
// starts from this alone, with no config file and no environment variables.
func Default() Config {
	return Config{
		Server: Server{
			Addr:              ":8080",
			ShutdownTimeout:   10 * time.Second,
			ReadHeaderTimeout: 5 * time.Second,
			ReadTimeout:       5 * time.Second,
			WriteTimeout:      10 * time.Second,
			IdleTimeout:       60 * time.Second,
		},
		Catalogue: Catalogue{Aliases: map[string]Model{}},
		Providers: map[string]Provider{},
		// The budget period is a local calendar day in UTC until an operator
		// names another zone. No cap is configured, so nothing is limited.
		Budgets: Budgets{Timezone: "UTC", Providers: map[string]Budget{}, Models: map[string]Budget{}},
		Polling: Polling{Interval: 30 * time.Second, RequestTimeout: 10 * time.Second},
		// Discovery is off until a provider declares a listing, and then it
		// runs on its own slow cadence: a model list changes rarely, and a
		// refresh must never be in the path of a request.
		ModelDiscovery: ModelDiscovery{
			Interval:       6 * time.Hour,
			RequestTimeout: 15 * time.Second,
			StaleAfter:     24 * time.Hour,
			Attempts:       3,
			MissingGrace:   24 * time.Hour,
		},
		Routing: Routing{
			// Manual is the safe default: the controller makes no automatic
			// selection until an operator names a mode. A fresh installation and
			// an upgraded one stay non-active.
			Mode:              settings.RoutingModeManual,
			LowQuotaThreshold: 0.1,
			ReserveFraction:   0,
			Providers:         map[string]ProviderRouting{},
		},
		// Performance stays off until an operator asks for it. The thresholds
		// are conservative on purpose: a day of observations, twenty samples
		// and a real improvement are evidence, not a number tuned to make the
		// router move on every request.
		Performance: Performance{
			Enabled:             false,
			Metric:              string(performance.MetricTotalLatency),
			Window:              24 * time.Hour,
			MinSamples:          20,
			MaxAge:              2 * time.Hour,
			MinImprovementMS:    50,
			MinImprovementRatio: 0.1,
			SustainedWindow:     15 * time.Minute,
			Cooldown:            30 * time.Minute,
		},
		// The shadow thresholds stay conservative on purpose: a day of traffic
		// and a hundred correlated observations are evidence a reviewer can
		// read, not a number tuned to make a report pass. Whether the
		// evaluation runs at all is the routing mode, not a second switch.
		Shadow: Shadow{
			MinObservationDuration:    24 * time.Hour,
			MinCorrelatedObservations: 100,
		},
		SQLite: SQLite{
			Path:        "quota-router.db",
			BusyTimeout: 5 * time.Second,
			// A poll every 30s is ~2.9k snapshots a provider a day; a month of
			// history is a few MB. Set a field to 0 to keep that table forever.
			Retention: Retention{
				QuotaSnapshots:   30 * 24 * time.Hour,
				ProviderHealth:   30 * 24 * time.Hour,
				UsageRecords:     90 * 24 * time.Hour,
				RoutingDecisions: 30 * 24 * time.Hour,
				// The admission ledger is the authority for a daily cap, so it
				// is kept for a month: long enough to diagnose a cap that ran
				// out, and never shorter than the period it counts.
				BudgetAdmissions: 30 * 24 * time.Hour,
			},
		},
		Observability: Observability{Level: "info", MetricsAddr: "127.0.0.1:9100"},
	}
}

// UserConfigPath returns the user-level configuration path,
// ~/.config/quota-router/config.yaml on Linux (XDG_CONFIG_HOME honored,
// $HOME/Library/Application Support on Darwin). It is outside the install
// directory on purpose: a reinstall replaces the binary and leaves this file
// alone, so operator settings and secrets survive an upgrade.
//
// An error means no home directory could be resolved — for example in a
// container running without HOME — and the caller then has no default file to
// fall back to.
func UserConfigPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("user config directory: %w", err)
	}
	return filepath.Join(dir, "quota-router", "config.yaml"), nil
}

// ConfigPath returns the path the configuration is read from, applying the one
// documented rule both the daemon and `init-config` use: an explicit
// QUOTA_ROUTER_CONFIG_FILE wins — whether or not the file exists yet — and
// otherwise the user-level path is used when that file is present.
//
// It returns "" when nothing is configured and no default file exists: the
// service then starts on defaults, which is not an error.
//
// init-config writes here rather than to UserConfigPath so a file it creates is
// the file the daemon reads. Writing to the default path while the variable
// named another one would let an operator believe configuration was initialized
// while the daemon kept reading somewhere else.
func ConfigPath() string {
	return configPath(os.Environ())
}

// configPath resolves the configuration file path from an explicit
// environment: the same rule ConfigPath applies, with the environment as a
// parameter instead of a global.
func configPath(src []string) string {
	if path := envValue(src, ConfigFileEnv); path != "" {
		return path
	}
	path, err := UserConfigPath()
	if err != nil {
		return "" // no home: nothing to read, defaults only
	}
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	return path
}

// envValue returns the value of a named variable in the given environment, or
// "" when the variable is unset or empty.
func envValue(src []string, name string) string {
	for _, kv := range src {
		if n, v, ok := strings.Cut(kv, "="); ok && n == name {
			return v
		}
	}
	return ""
}

// Load resolves the configuration in documented precedence order and validates
// it. The YAML file is the one ConfigPath selects. An explicit path that is
// unreadable or unparsable, and a default file that is unreadable, are startup
// errors naming the file.
//
// The file is read as it is: its keys are literal. The environment is
// normalized before it is merged, so a variable that addresses a hyphenated
// alias reaches the same configuration path the file key does.
func Load() (Config, error) {
	src := os.Environ()
	return load(src, configPath(src))
}

// load resolves the configuration from an explicit environment and an explicit
// configuration file path ("" means no file). The environment is a parameter
// rather than a global, so a test states the variables it wants instead of
// mutating the process environment.
func load(src []string, path string) (Config, error) {
	cfg := Default()

	// A duplicated name is checked before anything is loaded, so a broken
	// environment never leaves half a configuration applied.
	if err := checkEnvDuplicates(src); err != nil {
		return Config{}, err
	}

	k := koanf.New(".")
	if path != "" {
		if err := k.Load(file.Provider(path), yaml.Parser()); err != nil {
			return Config{}, fmt.Errorf("config file %s: %w", path, err)
		}
		if err := rejectSecretsInFile(k, path); err != nil {
			return Config{}, err
		}
	}
	// Secret files are an alternative source for the same environment-level
	// values, so they load before them: an explicit QUOTA_ROUTER_..._API_KEY
	// still wins over ..._API_KEY_FILE, matching the documented precedence.
	if err := loadSecretFiles(k, src); err != nil {
		return Config{}, err
	}
	if err := loadEnv(k, src); err != nil {
		return Config{}, err
	}

	// shadow.enabled was replaced by the routing mode. A configuration that
	// still sets it is refused with the migration instruction instead of being
	// silently reinterpreted: two switches for one behaviour is exactly what the
	// mode replaced, and an upgraded deployment must not keep a switch nobody
	// reads any more.
	//
	// The instruction names all three modes, because the old switch had two
	// states and the mode has three: a deployment that ran with the shadow
	// evaluation on becomes "shadow", one that ran without it becomes "active",
	// and "manual" is the new safe default that makes no automatic selection.
	if k.Exists("shadow.enabled") {
		return Config{}, errors.New(`configuration: shadow.enabled was replaced by routing.mode; set routing.mode to "shadow" to keep the shadow evaluation, to "active" to keep the policy route without the evaluation, or to "manual" to make no automatic selection`)
	}

	// The litellm namespace belonged to the proxy that was removed with the
	// LiteLLM baseline. A configuration that still sets it is refused with the
	// migration instruction instead of being silently reinterpreted: the
	// catalogue moved to a neutral namespace, and the proxy settings it also
	// carried are gone.
	if k.Exists("litellm") {
		return Config{}, errors.New(`configuration: the litellm namespace was removed with the LiteLLM baseline; move litellm.model_aliases to catalogue.aliases, drop litellm.base_url, litellm.api_key and litellm.dashboard_url, and unset QUOTA_ROUTER_LITELLM__*`)
	}

	// Decoding into the defaults keeps every value the file and environment do
	// not set. ErrorUnused turns a misspelled setting into an error.
	var errs []error
	if err := k.UnmarshalWithConf("", &cfg, koanf.UnmarshalConf{DecoderConfig: &mapstructure.DecoderConfig{
		WeaklyTypedInput: true,
		ErrorUnused:      true,
		DecodeHook: mapstructure.ComposeDecodeHookFunc(
			mapstructure.StringToTimeDurationHookFunc(),
			mapstructure.TextUnmarshallerHookFunc(),
		),
	}}); err != nil {
		errs = append(errs, fmt.Errorf("decode configuration: %w", err))
	}
	// Tasks is the one list an operator sets from the environment, where a value
	// cannot be a YAML sequence: accept "coding,reasoning" as two classes.
	for alias, m := range cfg.Catalogue.Aliases {
		if len(m.Tasks) == 1 {
			m.Tasks = strings.Split(m.Tasks[0], ",")
		}
		for i := range m.Tasks {
			m.Tasks[i] = strings.TrimSpace(m.Tasks[i])
		}
		cfg.Catalogue.Aliases[alias] = m
	}
	// The unknown-quota opt-in is a list too: accept "commandcode,other/model"
	// as several entries, the way the task classes accept a comma-separated
	// value.
	if len(cfg.Routing.UnknownQuotaOptIn) == 1 {
		cfg.Routing.UnknownQuotaOptIn = strings.Split(cfg.Routing.UnknownQuotaOptIn[0], ",")
	}
	for i := range cfg.Routing.UnknownQuotaOptIn {
		cfg.Routing.UnknownQuotaOptIn[i] = strings.TrimSpace(cfg.Routing.UnknownQuotaOptIn[i])
	}
	if err := cfg.validate(); err != nil {
		errs = append(errs, err)
	}
	if len(errs) > 0 {
		return Config{}, errors.Join(errs...)
	}
	return cfg, nil
}

// legacyEnvKeys maps the flat variable names this service shipped before the
// nested model to their current paths, so an existing deployment keeps working.
// The new name wins when both are set. Documented as deprecated in README.md.
var legacyEnvKeys = map[string]string{
	"addr":                "server__addr",
	"shutdown_timeout":    "server__shutdown_timeout",
	"read_header_timeout": "server__read_header_timeout",
	"read_timeout":        "server__read_timeout",
	"write_timeout":       "server__write_timeout",
	"idle_timeout":        "server__idle_timeout",
}

// cataloguePath is where the model catalogue lives in the configuration.
const cataloguePath = "catalogue.aliases"

// envVar is one environment variable after the loader has normalized its name.
type envVar struct {
	name  string   // the variable name as it appears in the environment
	path  []string // the configuration path it addresses
	value string
}

// collectEnv turns every environment variable the loader understands into the
// configuration path it addresses. This is the syntax layer: the prefix, the
// deprecated flat names and the _H_ escape. No alias is resolved here, so the
// result does not depend on the catalogue.
func collectEnv(src []string) []envVar {
	var out []envVar
	for _, kv := range src {
		name, value, ok := strings.Cut(kv, "=")
		if !ok || !strings.HasPrefix(name, EnvPrefix) {
			continue
		}
		path, ok := envPath(name, value, src)
		if !ok {
			continue
		}
		out = append(out, envVar{name: name, path: path, value: value})
	}
	return out
}

// checkEnvDuplicates reports names that appear more than once in the
// environment. The operating system never hands out a name twice, but the
// environment the loader reads is an input like any other, and a duplicate
// would make the result depend on the order the entries arrive in. The loader
// must not pick a winner by order, so a duplicate is a startup error.
//
// A variable with an empty value is unset and carries no setting, so it is
// not a duplicate of anything.
//
// The message is deterministic: the names are sorted.
func checkEnvDuplicates(src []string) error {
	seen := map[string]bool{}
	dup := map[string]bool{}
	for _, kv := range src {
		name, value, ok := strings.Cut(kv, "=")
		if !ok || value == "" || !strings.HasPrefix(name, EnvPrefix) {
			continue
		}
		if seen[name] {
			dup[name] = true
			continue
		}
		seen[name] = true
	}
	if len(dup) == 0 {
		return nil
	}
	names := make([]string, 0, len(dup))
	for name := range dup {
		names = append(names, name)
	}
	sort.Strings(names)
	return fmt.Errorf("environment: duplicate variable: %s", strings.Join(names, ", "))
}

// envPath maps an environment variable name to the configuration path it
// addresses: QUOTA_ROUTER_SERVER__ADDR becomes server.addr, and the deprecated
// flat QUOTA_ROUTER_ADDR the same place. The double delimiter leaves single
// underscores free for field names such as base_url. A hyphen in a name
// segment (an alias such as free-coding) is written as _H_, so FREE_H_CODING
// addresses free-coding; file keys are literal.
//
// ok is false when the variable carries no configuration value: an empty value
// means unset, a _FILE variable is loaded from its file separately, and a
// deprecated flat name gives way to its current counterpart.
func envPath(name, value string, src []string) ([]string, bool) {
	if value == "" || name == ConfigFileEnv || strings.HasSuffix(name, "_FILE") {
		return nil, false
	}
	raw := strings.ToLower(strings.TrimPrefix(name, EnvPrefix))
	if current, ok := legacyEnvKeys[raw]; ok {
		if envSet(src, current) {
			return nil, false // the current name wins over its deprecated alias
		}
		return strings.Split(current, EnvDelim), true
	}
	return decodeEnvHyphens(raw), true
}

// decodeEnvHyphens replaces the _H_ escape with a hyphen in every segment of
// an environment variable name, so FREE_H_CODING addresses free-coding.
// Segments are decoded one by one, so a segment that is exactly "h" keeps its
// name and the __ nesting delimiter is never touched.
//
// The escape is reserved in environment names: it always decodes, so an alias
// whose name contains "_h_" can only be set from a configuration file.
func decodeEnvHyphens(name string) []string {
	segments := strings.Split(name, EnvDelim)
	for i, s := range segments {
		segments[i] = strings.ReplaceAll(s, envHyphenEscape, "-")
	}
	return segments
}

// EnvProviderAPIKeyName returns the name of the environment variable that
// carries the API key of the provider with the given id.
//
// The name is the one the loader reads: the id of the provider is a segment
// of the configuration path, and a hyphen inside a segment is written with
// the escape the loader decodes. A provider named foo-bar is therefore
// addressed by QUOTA_ROUTER_PROVIDERS__FOO_H_BAR__API_KEY, and a provider
// named commandcode by QUOTA_ROUTER_PROVIDERS__COMMANDCODE__API_KEY.
//
// The escape is reserved, the same way it is for the names the loader reads:
// an id that contains "_h_" is out of reach of the environment and can only
// be set in a configuration file.
func EnvProviderAPIKeyName(provider string) string {
	segment := strings.ToUpper(encodeEnvHyphens(provider))
	return EnvPrefix + "PROVIDERS" + EnvDelim + segment + EnvDelim + "API_KEY"
}

// CanonicalProviderKeyName returns the canonical name of the credential of
// one account of a provider: the name the operator writes into the secrets
// file of the deployment.
//
// One provider has one credential, so the name of the first account is the
// name of the provider (MINIMAX_API_KEY). Every further account of the same
// provider has its own name, and the account is part of it
// (MINIMAX_API_KEY_B).
func CanonicalProviderKeyName(provider, account string) string {
	// A hyphen inside the id of a provider becomes an underscore, so the
	// name is a name a shell can export.
	name := strings.ToUpper(strings.ReplaceAll(provider, "-", "_")) + "_API_KEY"
	if account != "" && !strings.EqualFold(account, "a") {
		name += "_" + strings.ToUpper(account)
	}
	return name
}

// ValidProviderID reports whether the id of a provider is one the
// environment can address.
//
// The id of a provider is a segment of the name of the variable that holds
// its credential. The loader folds every environment name to lower case and
// decodes the reserved escape in it, so an id may hold lowercase letters,
// digits and a hyphen and nothing else: an uppercase letter would be folded
// away, and the escape itself is reserved, because it always decodes into a
// hyphen. An id outside of this set can only be set in a configuration file,
// and a provider whose credential cannot be set from the environment is a
// deployment that cannot be bootstrapped.
func ValidProviderID(id string) bool {
	if id == "" {
		return false
	}
	if strings.Contains(id, envHyphenEscape) {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= '0' && r <= '9':
		case r == '-':
		default:
			return false
		}
	}
	return true
}

// encodeEnvHyphens replaces every hyphen of a name segment with the escape
// the loader decodes back into a hyphen. It is the counterpart of
// decodeEnvHyphens: both spell one segment the same way.
func encodeEnvHyphens(name string) string {
	return strings.ReplaceAll(name, "-", envHyphenEscape)
}

// envSet reports whether the variable that addresses a configuration path is
// set to a non-empty value in the environment the loader reads.
//
// The names are compared after the case folding the loader applies to every
// environment name, so a mixed-case spelling of the current name
// (QUOTA_ROUTER_Server__Addr) is recognized as the current name and wins over
// the deprecated flat one, exactly like its lowercase spelling.
func envSet(src []string, path string) bool {
	for _, kv := range src {
		name, value, ok := strings.Cut(kv, "=")
		if !ok || value == "" || !strings.HasPrefix(name, EnvPrefix) {
			continue
		}
		if strings.ToLower(strings.TrimPrefix(name, EnvPrefix)) == path {
			return true
		}
	}
	return false
}

// catalogueAliases returns every alias name the catalogue holds: the aliases
// the file declares plus the aliases the environment declares.
func catalogueAliases(k *koanf.Koanf, vars []envVar) map[string]bool {
	known := map[string]bool{}
	if aliases, ok := k.Get(cataloguePath).(map[string]interface{}); ok {
		for alias := range aliases {
			known[alias] = true
		}
	}
	for _, v := range vars {
		if len(v.path) > 2 && v.path[0] == "catalogue" && v.path[1] == "aliases" {
			known[v.path[2]] = true
		}
	}
	return known
}

// resolveRoutingAliases rewrites the alias of every routing model path to the
// catalogue alias it addresses. Only environment paths are rewritten: file
// keys are literal.
func resolveRoutingAliases(vars []envVar, known map[string]bool) {
	for i := range vars {
		pos, ok := routingAlias(vars[i].path)
		if !ok {
			continue
		}
		vars[i].path[pos] = resolveAlias(vars[i].path[pos], known)
	}
}

// routingAlias returns the position of the alias in a routing model path,
// routing.providers.<provider>.models.<alias>.
func routingAlias(path []string) (int, bool) {
	if len(path) == 5 && path[0] == "routing" && path[1] == "providers" && path[3] == "models" {
		return 4, true
	}
	return 0, false
}

// resolveAlias maps a routing model key to the catalogue alias it addresses.
// The exact name wins. Otherwise the key matches an alias that differs only in
// the separator (free_coding for free-coding), which is what an environment
// variable without hyphens produces. A key that matches nothing is left as it
// is, and validation reports it as an unknown alias.
func resolveAlias(key string, known map[string]bool) string {
	if known[key] {
		return key
	}
	if hyphenated := strings.ReplaceAll(key, "_", "-"); known[hyphenated] {
		return hyphenated
	}
	return key
}

// checkEnvCollisions reports the variables that address one configuration
// path. Two spellings of one key are a startup error: the loader must not
// pick a winner by environment order, and that order is not the operator's.
//
// The message is deterministic: the paths are sorted, and so are the variable
// names inside one path, so the same conflict always reads the same way.
func checkEnvCollisions(vars []envVar) error {
	groups := map[string][]string{}
	for _, v := range vars {
		path := strings.Join(v.path, ".")
		groups[path] = append(groups[path], v.name)
	}
	paths := make([]string, 0, len(groups))
	for path, names := range groups {
		if len(names) > 1 {
			paths = append(paths, path)
		}
	}
	if len(paths) == 0 {
		return nil
	}
	sort.Strings(paths)
	conflicts := make([]string, 0, len(paths))
	for _, path := range paths {
		names := groups[path]
		sort.Strings(names)
		conflicts = append(conflicts, fmt.Sprintf("%s all set %s", strings.Join(names, ", "), path))
	}
	return fmt.Errorf("environment: conflicting variables: %s", strings.Join(conflicts, "; "))
}

// loadEnv normalizes the environment and loads it into koanf. Normalization
// happens before the merge, so a variable addresses exactly the configuration
// path a file key does and the environment wins over the file. Conflicting
// variables are reported before anything is loaded.
func loadEnv(k *koanf.Koanf, src []string) error {
	vars := collectEnv(src)
	resolveRoutingAliases(vars, catalogueAliases(k, vars))
	if err := checkEnvCollisions(vars); err != nil {
		return err
	}
	paths := make(map[string]envVar, len(vars))
	for _, v := range vars {
		paths[v.name] = v
	}
	err := k.Load(env.Provider(EnvDelim, env.Opt{
		Prefix:      EnvPrefix,
		EnvironFunc: func() []string { return src },
		TransformFunc: func(name, value string) (string, any) {
			v, ok := paths[name]
			if !ok {
				return "", nil
			}
			return strings.Join(v.path, EnvDelim), v.value
		},
	}), nil)
	if err != nil {
		return fmt.Errorf("environment: %w", err)
	}
	return nil
}
