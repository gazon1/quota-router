package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/go-playground/validator/v10"

	"github.com/gazon1/quota-router/internal/settings"
)

// Validate applies the typed configuration validation rules to c. It is the
// public entry point for callers that construct or edit a Config without the
// loader, such as the management API's validate and apply operations.
func (c Config) Validate() error {
	return c.validate()
}

// validate reports every broken constraint at once. Messages name the setting
// and never leak secrets or URL credentials.
func (c Config) validate() error {
	errs := make([]error, 0, 8)
	collectFieldErrors(getValidator().Struct(c), &errs)
	errs = append(errs, validateRoutingCatalogue(c)...)
	errs = append(errs, validateDeploymentIdentity(c)...)
	errs = append(errs, validateUnknownQuotaOptIn(c)...)
	errs = append(errs, validateProviderMetadata(c)...)
	errs = append(errs, validateStoragePathSeparation(c)...)
	errs = append(errs, validateBudgets(c)...)
	sort.SliceStable(errs, func(i, j int) bool { return errs[i].Error() < errs[j].Error() })
	if len(errs) > 0 {
		return fmt.Errorf("invalid configuration: %w", errors.Join(errs...))
	}
	return nil
}

// validateProviderMetadata refuses a provider definition that contradicts
// itself. The catalogue is the one place a provider is described, so a
// definition that names a gateway shape without an inference endpoint, or a
// discovery listing without the endpoint it is appended to, would produce a
// deployment that looks configured and cannot work.
func validateProviderMetadata(c Config) []error {
	var errs []error
	for _, name := range sortedProviders(c.Providers) {
		p := c.Providers[name]
		if len(p.Gateway.AllowedRequests) > 0 && p.InferenceBaseURL == "" {
			errs = append(errs, fmt.Errorf("providers.%s.inference_base_url is required when gateway.allowed_requests names the requests the provider serves", name))
		}
		if p.Discovery.Enabled {
			if p.InferenceBaseURL == "" {
				errs = append(errs, fmt.Errorf("providers.%s.inference_base_url is required when discovery is enabled: the listing is appended to it", name))
			}
			if p.Discovery.Path == "" {
				errs = append(errs, fmt.Errorf("providers.%s.discovery.path is required when discovery is enabled", name))
			}
			if p.Discovery.Auth == "" {
				errs = append(errs, fmt.Errorf("providers.%s.discovery.auth is required when discovery is enabled", name))
			}
		}
		if !p.Discovery.Enabled && (p.Discovery.Path != "" || p.Discovery.Auth != "") {
			errs = append(errs, fmt.Errorf("providers.%s.discovery describes a listing but discovery is disabled", name))
		}
		// The declared capabilities are descriptive metadata: they describe
		// what the provider documents, and not what the operator configured.
		// A capability that contradicts the configuration of the operator is
		// refused, and a capability that only describes what the provider
		// could do is not: a provider may document a model listing the
		// operator never asks for, and a provider may document a quota API
		// the operator never reads. The enablement of the operator is his own
		// decision and it is never derived from a capability.
		if p.DeclaredModelDiscovery() == CapabilityUnsupported && p.Discovery.Enabled {
			errs = append(errs, fmt.Errorf("providers.%s.capabilities.model_discovery is unsupported but discovery is enabled: the provider documents no model listing", name))
		}
	}
	return errs
}

// sortedProviders returns the provider names in a stable order, so a report
// about several providers always reads the same way.
func sortedProviders(providers map[string]Provider) []string {
	names := make([]string, 0, len(providers))
	for name := range providers {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// validateStoragePathSeparation refuses a revision file that resolves to the
// SQLite database or one of its sidecars. The admin store renames each new
// revision over its configured path, so a collision would replace live SQLite
// data with JSON. The check runs during configuration loading, before the
// admin store or SQLite is opened.
func validateStoragePathSeparation(c Config) []error {
	if c.Admin.ConfigPath == "" || c.SQLite.Path == "" {
		return nil
	}
	adminPath, err := canonicalPath(c.Admin.ConfigPath)
	if err != nil {
		return []error{fmt.Errorf("admin.config_path cannot be resolved: %w", err)}
	}
	sqlitePath, err := canonicalPath(c.SQLite.Path)
	if err != nil {
		return []error{fmt.Errorf("sqlite.path cannot be resolved: %w", err)}
	}
	for _, sidecar := range []string{"", "-wal", "-shm"} {
		collision := sqlitePath + sidecar
		if adminPath == collision {
			return []error{fmt.Errorf("admin.config_path %q must not resolve to the SQLite path or sidecar %q: revision persistence would overwrite SQLite data", c.Admin.ConfigPath, collision)}
		}
	}
	return nil
}

// canonicalPath returns an absolute, cleaned path with symlinks resolved as far
// as the filesystem allows. Missing trailing components are preserved, so two
// not-yet-created paths are still compared through their existing parent
// symlinks.
func canonicalPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	current := filepath.Clean(abs)
	var missing []string
	for {
		resolved, err := filepath.EvalSymlinks(current)
		if err == nil {
			for i := len(missing) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, missing[i])
			}
			return filepath.Clean(resolved), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(current)
		if parent == current {
			return filepath.Clean(abs), nil
		}
		missing = append(missing, filepath.Base(current))
		current = parent
	}
}

func collectFieldErrors(err error, errs *[]error) {
	if err == nil {
		return
	}
	var ve validator.ValidationErrors
	if !errors.As(err, &ve) {
		*errs = append(*errs, err)
		return
	}
	for _, fe := range ve {
		*errs = append(*errs, formatValidationError(fe))
	}
}

func formatValidationError(fe validator.FieldError) error {
	path := fieldPath(fe)
	switch fe.Tag() {
	case "required":
		if path == "litellm.model_aliases" {
			return fmt.Errorf("litellm.model_aliases must not contain an empty alias")
		}
		if strings.HasSuffix(path, ".days") {
			return fmt.Errorf("%s must name at least one weekday (monday..sunday)", path)
		}
		if strings.HasSuffix(path, ".timezone") {
			return fmt.Errorf("%s must name an IANA time zone when windows are configured", path)
		}
		if strings.Contains(path, ".tasks.") {
			base := path[:strings.LastIndex(path, ".tasks.")+len(".tasks")]
			return fmt.Errorf("%s must not contain an empty task class", base)
		}
		return fmt.Errorf("%s must not be empty", path)
	case "gt":
		if fe.Kind() == reflect.Int || fe.Kind() == reflect.Int64 {
			if strings.HasSuffix(path, ".priority") || strings.Contains(path, ".models.") {
				return fmt.Errorf("%s must be a positive integer (lower means higher preference), got %v", path, fe.Value())
			}
			return fmt.Errorf("%s must be > 0, got %v", path, fe.Value())
		}
		return fmt.Errorf("%s must be > 0, got %v", path, fe.Value())
	case "gte":
		if fe.Field() == "context_limit" {
			return fmt.Errorf("%s must be >= 0 (0 means unverified), got %v", path, fe.Value())
		}
		if fe.Field() == "daily_requests" {
			return fmt.Errorf("%s must be >= 0 (0 denies every request), got %v", path, fe.Value())
		}
		if strings.HasPrefix(path, "sqlite.retention.") {
			return fmt.Errorf("%s must be >= 0 (0 keeps everything), got %v", path, fe.Value())
		}
		if path == "routing.reserve_fraction" {
			return fmt.Errorf("%s must be in [0, 1], got %v", path, fe.Value())
		}
		return fmt.Errorf("%s must be >= %s, got %v", path, fe.Param(), fe.Value())
	case "lte":
		if path == "routing.low_quota_threshold" || path == "routing.reserve_fraction" {
			if path == "routing.low_quota_threshold" {
				return fmt.Errorf("%s must be in (0, 1], got %v", path, fe.Value())
			}
			return fmt.Errorf("%s must be in [0, 1], got %v", path, fe.Value())
		}
		if path == "performance.min_improvement_ratio" {
			return fmt.Errorf("%s must be in [0, 1], got %v", path, fe.Value())
		}
		return fmt.Errorf("%s must be <= %s, got %v", path, fe.Param(), fe.Value())
	case "oneof":
		if path == "routing.mode" {
			return fmt.Errorf("routing.mode must be manual, shadow or active, got %q", fe.Value())
		}
		if strings.HasPrefix(path, "observability.level") {
			return fmt.Errorf("%s must be debug, info, warn or error, got %q", path, fe.Value())
		}
		if strings.Contains(path, ".capabilities.") {
			return fmt.Errorf("%s must be %q, %q or absent, got %q", path, CapabilitySupported, CapabilityUnsupported, fe.Value())
		}
		if strings.Contains(path, ".entitlement.") {
			return fmt.Errorf("%s must be %q, %q or %q, got %q", path, "unknown", "granted", "denied", fe.Value())
		}
		return fmt.Errorf("%s must be one of [%s], got %v", path, fe.Param(), fe.Value())
	case "http_url":
		return httpURLValidationError(path, fmt.Sprint(fe.Value()))
	case "sqlite_path":
		p := fmt.Sprint(fe.Value())
		lower := strings.ToLower(p)
		if strings.HasPrefix(p, ":") {
			return fmt.Errorf("%s must be a file path, not a SQLite special name like %q (it would not persist)", path, p)
		}
		if strings.HasPrefix(lower, "file:") {
			return fmt.Errorf("%s must be a file path, not a SQLite URI like %q", path, p)
		}
		return fmt.Errorf("%s must be a file path", path)
	case "model_id":
		return fmt.Errorf("%s must be <provider>/<model>, got %q", path, fe.Value())
	case "provider_id":
		// Budget keys share the id rule but are not env vars: name the budget field and the rename, not the credential variable.
		if strings.HasPrefix(path, "budgets.providers.") {
			return fmt.Errorf("%s must be a provider id of lowercase letters, digits and hyphens (a-z, 0-9, -), got %q: a budgets.providers key is a canonical provider id, the same identity as a key of providers; rename the key to the canonical id of the provider. A spelling with uppercase letters, an underscore, a slash or whitespace was accepted before the provider id contract was tightened and is now refused at startup", path, fe.Value())
		}
		return fmt.Errorf("%s must be a provider id of lowercase letters, digits and hyphens (a-z, 0-9, -), got %q: the id is a segment of the name of the variable that holds the credential, so it must be addressable from the environment", path, fe.Value())
	case "alias_name":
		if strings.TrimSpace(fmt.Sprint(fe.Value())) == "" {
			if strings.HasPrefix(path, "litellm.model_aliases") {
				return fmt.Errorf("litellm.model_aliases must not contain an empty alias")
			}
			return fmt.Errorf("%s must not be empty", path)
		}
		return fmt.Errorf("%s must not contain a slash or whitespace", path)
	case "iana_timezone":
		if strings.TrimSpace(fmt.Sprint(fe.Value())) == "" {
			return fmt.Errorf("%s must name an IANA time zone when windows are configured", path)
		}
		return fmt.Errorf("%s must name an IANA time zone", path)
	case "weekday":
		// Report on the days field, not the individual element, to preserve
		// the existing config validation message shape.
		if idx := strings.LastIndex(path, ".days."); idx >= 0 {
			path = path[:idx+len(".days")]
		}
		return fmt.Errorf("%s must name weekdays (monday..sunday)", path)
	case "clock_hhmm":
		if strings.HasSuffix(path, ".start") {
			return fmt.Errorf("%s must be a 24-hour HH:MM time", path)
		}
		if strings.HasSuffix(path, ".end") {
			return fmt.Errorf("%s must be a 24-hour HH:MM time", path)
		}
		return fmt.Errorf("%s must be a 24-hour HH:MM time", path)
	case "nonempty_task":
		return fmt.Errorf("%s must not contain an empty task class", path)
	case "unique_provider_priority":
		return fmt.Errorf("%s duplicates routing.providers.%s.priority: %v", path, fe.Param(), fe.Value())
	case "unique_model_priority":
		providerPath := strings.Split(path, ".models.")[0]
		return fmt.Errorf("%s duplicates %s.models.%s: %v", path, providerPath, fe.Param(), fe.Value())
	case "window_bounds_differ":
		base := path
		if idx := strings.LastIndex(base, "."); idx >= 0 {
			base = base[:idx]
		}
		return fmt.Errorf("%s.start and end must differ", base)
	case "poll_timeout_lte_interval":
		// param carries interval, value is timeout
		return fmt.Errorf("polling.request_timeout (%v) must not exceed polling.interval (%s), or polls overlap", fe.Value(), fe.Param())
	case "metrics_addr":
		return fmt.Errorf("%s must be a host:port address, got %q", path, fe.Value())
	case "reserve_gte_low_quota":
		return fmt.Errorf("routing.reserve_fraction (%v) must be 0 or >= routing.low_quota_threshold (%s)", fe.Value(), fe.Param())
	case "performance_min_samples":
		return fmt.Errorf("%s must be a positive number of samples, got %v", path, fe.Value())
	case "performance_improvement_required":
		return fmt.Errorf("performance.min_improvement_ms (%v) and performance.min_improvement_ratio (%s) must not both be zero: at least one improvement threshold is required", fe.Value(), fe.Param())
	case "performance_sustained_window_lte_window":
		return fmt.Errorf("%s (%v) must not exceed performance.window (%s): the summaries could never evidence it", path, fe.Value(), fe.Param())
	default:
		return fmt.Errorf("%s is invalid", path)
	}
}

func httpURLValidationError(path, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("%s: must be an absolute http:// or https:// URL", path)
	}
	if u.User != nil {
		return fmt.Errorf("%s: must not embed credentials in the URL; use the api_key or token setting instead", path)
	}
	if u.RawQuery != "" || u.ForceQuery {
		return fmt.Errorf("%s: must not contain a query string", path)
	}
	if u.Fragment != "" || strings.HasSuffix(raw, "#") {
		return fmt.Errorf("%s: must not contain a fragment", path)
	}
	return fmt.Errorf("%s: must be an absolute http:// or https:// URL", path)
}

func fieldPath(fe validator.FieldError) string {
	ns := fe.Namespace()
	ns = strings.TrimPrefix(ns, "Config.")
	// map keys in validator namespaces are wrapped as [key]
	ns = strings.ReplaceAll(ns, "[", ".")
	ns = strings.ReplaceAll(ns, "]", "")
	ns = strings.ReplaceAll(ns, "..", ".")
	return strings.Trim(ns, ".")
}

func validateConfigStruct(sl validator.StructLevel) {
	c := sl.Current().Interface().(Config)
	if c.Polling.RequestTimeout > 0 && c.Polling.Interval > 0 && c.Polling.RequestTimeout > c.Polling.Interval {
		sl.ReportError(c.Polling.RequestTimeout, "request_timeout", "request_timeout", "poll_timeout_lte_interval", c.Polling.Interval.String())
	}
	if c.Routing.ReserveFraction > 0 && c.Routing.LowQuotaThreshold > 0 && c.Routing.ReserveFraction < c.Routing.LowQuotaThreshold {
		sl.ReportError(c.Routing.ReserveFraction, "reserve_fraction", "reserve_fraction", "reserve_gte_low_quota", fmt.Sprint(c.Routing.LowQuotaThreshold))
	}
	if c.Observability.MetricsAddr != "" {
		if _, _, err := net.SplitHostPort(c.Observability.MetricsAddr); err != nil {
			sl.ReportError(c.Observability.MetricsAddr, "observability.metrics_addr", "metrics_addr", "metrics_addr", "")
		}
	}
	// The performance rules only apply when performance is on: a deployment
	// that never enables it is not judged by thresholds it does not use.
	if !c.Performance.Enabled {
		return
	}
	if c.Performance.MinSamples <= 0 {
		sl.ReportError(c.Performance.MinSamples, "performance.min_samples", "min_samples", "performance_min_samples", "")
	}
	if c.Performance.MinImprovementMS <= 0 && c.Performance.MinImprovementRatio <= 0 {
		sl.ReportError(c.Performance.MinImprovementMS, "performance.min_improvement_ms", "min_improvement_ms", "performance_improvement_required", fmt.Sprint(c.Performance.MinImprovementRatio))
	}
	if c.Performance.SustainedWindow > c.Performance.Window {
		// The summaries cover the window, so a sustained window longer than it
		// could never be evidenced: the preference would be on and inert.
		sl.ReportError(c.Performance.SustainedWindow, "performance.sustained_window", "sustained_window", "performance_sustained_window_lte_window", c.Performance.Window.String())
	}
}

func validateRoutingStruct(sl validator.StructLevel) {
	r := sl.Current().Interface().(Routing)
	seenPriority := map[int]string{}
	for _, provider := range sortedProviderRouting(r.Providers) {
		rp := r.Providers[provider]
		if rp.Priority <= 0 {
			continue
		}
		if prev, ok := seenPriority[rp.Priority]; ok {
			sl.ReportError(rp.Priority, fmt.Sprintf("providers[%s].priority", provider), "priority", "unique_provider_priority", prev)
		} else {
			seenPriority[rp.Priority] = provider
		}
	}
}

func validateProviderRoutingStruct(sl validator.StructLevel) {
	rp := sl.Current().Interface().(ProviderRouting)
	seen := map[int]string{}
	for _, alias := range sortedModelPriorities(rp.Models) {
		prio := rp.Models[alias]
		if prio <= 0 {
			continue
		}
		if prev, ok := seen[prio]; ok {
			sl.ReportError(prio, fmt.Sprintf("models[%s]", alias), alias, "unique_model_priority", prev)
		} else {
			seen[prio] = alias
		}
	}
}

func validateModelStruct(sl validator.StructLevel) {
	m := sl.Current().Interface().(Model)
	for i, task := range m.Tasks {
		if strings.TrimSpace(task) == "" {
			sl.ReportError(task, fmt.Sprintf("tasks[%d]", i), "tasks", "nonempty_task", "")
		}
	}
	// unavailable window sanity for equal boundaries is handled in window struct validation;
	// cross-field presence is handled by Unavailable struct validation.
	_ = m
}

func validateUnavailableStruct(sl validator.StructLevel) {
	u := sl.Current().Interface().(Unavailable)
	if len(u.Windows) == 0 {
		return
	}
	if strings.TrimSpace(u.Timezone) == "" {
		sl.ReportError(u.Timezone, "timezone", "timezone", "required", "")
		return
	}
	if u.Timezone == "Local" {
		sl.ReportError(u.Timezone, "timezone", "timezone", "iana_timezone", "")
		return
	}
	if _, err := time.LoadLocation(u.Timezone); err != nil {
		sl.ReportError(u.Timezone, "timezone", "timezone", "iana_timezone", "")
	}
}

func validateUnavailableWindowStruct(sl validator.StructLevel) {
	w := sl.Current().Interface().(UnavailableWindow)
	start, err1 := timeParseHHMM(w.Start)
	end, err2 := timeParseHHMM(w.End)
	if err1 == nil && err2 == nil && start == end {
		sl.ReportError(w.End, "end", "end", "window_bounds_differ", "")
	}
}

func timeParseHHMM(v string) (int, error) {
	t, err := time.Parse("15:04", v)
	if err != nil {
		return 0, err
	}
	return t.Hour()*60 + t.Minute(), nil
}

func validateRoutingCatalogue(c Config) []error {
	if len(c.Routing.Providers) == 0 {
		return nil
	}
	var errs []error
	cat := c.Catalogue()
	byProvider := map[string][]string{}
	for _, alias := range sortedAliases(c.LiteLLM.ModelAliases) {
		m := cat.ModelAliases[alias]
		if m.Enabled != nil && !*m.Enabled {
			continue
		}
		byProvider[m.Provider()] = append(byProvider[m.Provider()], alias)
	}

	for _, provider := range sortedProviderRouting(c.Routing.Providers) {
		rp := c.Routing.Providers[provider]
		where := "routing.providers." + provider
		if provider == "" {
			errs = append(errs, errors.New("routing.providers must not contain an empty provider name"))
			continue
		}
		aliases, ok := byProvider[provider]
		if !ok {
			errs = append(errs, fmt.Errorf("%s references provider %q, which has no enabled catalogue aliases", where, provider))
			continue
		}
		if len(rp.Models) == 0 {
			errs = append(errs, fmt.Errorf("%s.models must list every enabled catalogue alias for provider %q", where, provider))
			continue
		}

		for _, alias := range sortedModelPriorities(rp.Models) {
			mWhere := where + ".models." + alias
			m, exists := cat.ModelAliases[alias]
			if !exists {
				errs = append(errs, fmt.Errorf("%s references unknown catalogue alias %q", mWhere, alias))
				continue
			}
			if !m.IsEnabled() {
				errs = append(errs, fmt.Errorf("%s references disabled catalogue alias %q", mWhere, alias))
				continue
			}
			if m.Provider() != provider {
				errs = append(errs, fmt.Errorf("%s belongs to provider %q, not %q", mWhere, m.Provider(), provider))
				continue
			}
		}
		for _, alias := range aliases {
			if _, ok := rp.Models[alias]; !ok {
				errs = append(errs, fmt.Errorf("%s.models is missing enabled catalogue alias %q", where, alias))
			}
		}
	}

	for provider, aliases := range byProvider {
		if _, ok := c.Routing.Providers[provider]; ok {
			continue
		}
		errs = append(errs, fmt.Errorf("routing.providers is missing provider %q for enabled catalogue aliases %s", provider, strings.Join(aliases, ", ")))
	}
	return errs
}

// validateDeploymentIdentity reports every enabled catalogue alias that cannot
// name the LiteLLM deployment it routes to. The request-scoped alias handoff
// compares chosen_deployment with litellm_params.model; a missing value would
// otherwise fail only at the first real routing request.
func validateDeploymentIdentity(c Config) []error {
	var errs []error
	for _, alias := range sortedAliases(c.LiteLLM.ModelAliases) {
		m := c.LiteLLM.ModelAliases[alias]
		if m.Enabled != nil && !*m.Enabled {
			continue
		}
		if strings.TrimSpace(m.Deployment) == "" {
			errs = append(errs, fmt.Errorf("litellm.model_aliases.%s.deployment must be set for an enabled alias to the LiteLLM deployment's litellm_params.model", alias))
		}
	}
	return errs
}

// validateUnknownQuotaOptIn reports every opt-in entry that names neither a
// configured provider nor a configured model. A misspelled entry would
// otherwise be accepted silently and the provider it was meant to cover would
// stay ineligible.
func validateUnknownQuotaOptIn(c Config) []error {
	if len(c.Routing.UnknownQuotaOptIn) == 0 {
		return nil
	}
	cat := c.Catalogue()
	providers := map[string]bool{}
	models := map[string]bool{}
	for _, m := range cat.ModelAliases {
		providers[m.Provider()] = true
		models[m.Model] = true
	}
	var errs []error
	for _, entry := range c.Routing.UnknownQuotaOptIn {
		if providers[entry] || models[entry] {
			continue
		}
		errs = append(errs, fmt.Errorf("routing.unknown_quota_opt_in names %q, which is neither a configured provider nor a configured model", entry))
	}
	return errs
}

// validateBudgets reports every cap that names an identity the installation
// does not have. A cap for an unknown provider or an unknown model would
// never match a request, so it would silently read as a configured limit that
// nothing enforces — the one outcome a budget must never have.
//
// A disabled provider or model is a known identity: the catalogue keeps the
// entry, so its cap stays configured and takes effect again when the entry is
// enabled. Disabling something never deletes its configuration.
func validateBudgets(c Config) []error {
	var errs []error
	// An empty timezone is not the default: the default is UTC, and an empty
	// zone names no period at all. It is refused here so a configuration that
	// passes validation is a configuration the budget service can use.
	if strings.TrimSpace(c.Budgets.Timezone) == "" {
		errs = append(errs, fmt.Errorf("budgets.timezone must name an IANA time zone, got %q", c.Budgets.Timezone))
	}
	if len(c.Budgets.Providers) == 0 && len(c.Budgets.Models) == 0 {
		return errs
	}
	cat := c.Catalogue()
	providers := map[string]bool{}
	models := map[string]bool{}
	for _, m := range cat.ModelAliases {
		id := m.Identity()
		providers[id.Provider] = true
		models[id.Key()] = true
	}
	// A provider the controller polls is known even when no catalogue entry
	// routes to it yet.
	for provider := range c.Providers {
		providers[provider] = true
	}

	for _, provider := range sortedKeys(c.Budgets.Providers) {
		if !providers[provider] {
			errs = append(errs, fmt.Errorf("budgets.providers.%s names a provider this installation does not have", provider))
		}
	}
	for _, key := range sortedKeys(c.Budgets.Models) {
		id, ok := settings.ParseIdentity(key)
		if !ok {
			// The key shape is checked by the field validation; this is the
			// reference check.
			continue
		}
		where := "budgets.models." + key
		if !providers[id.Provider] {
			errs = append(errs, fmt.Errorf("%s names a provider this installation does not have", where))
			continue
		}
		if !models[id.Key()] {
			errs = append(errs, fmt.Errorf("%s names a model the catalogue does not have", where))
		}
	}
	return errs
}

// sortedKeys returns the keys of a map in a stable order, so the validation
// errors are reported the same way every time.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func sortedProviderRouting(m map[string]ProviderRouting) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func sortedModelPriorities(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
