// Package bifrostconfig projects the canonical Go catalogue into the
// configuration of the Bifrost gateway.
//
// The projection is the only way the Bifrost configuration comes into
// existence: there is no second registry of providers and models next to the
// catalogue. The generated document is committed and checked against the
// generator, so a hand edit of it fails the check instead of quietly
// becoming a second truth.
package bifrostconfig

import (
	"fmt"
	"sort"
	"strings"

	"github.com/gazon1/quota-router/internal/config"
	"github.com/gazon1/quota-router/internal/settings"
)

// accountMarker separates the canonical provider id from the account of a
// provider instance. One provider instance is one account and one key, so
// the account is part of the identity of the instance.
const accountMarker = "-account-"

// Options are the deployment specific settings of the projection. They are
// the addresses and the names of the deployment, not the catalogue.
type Options struct {
	// ProviderIDs names the providers whose instances the Bifrost path
	// serves. A catalogue entry of another provider belongs to another
	// gateway and is not projected. Empty serves every provider of the
	// catalogue.
	ProviderIDs []string
	// ControllerURL is the base URL of the Controller the gateway asks for a
	// decision.
	ControllerURL string
	// UsageURL is the endpoint of the Controller the usage events go to.
	UsageURL string
	// TokenEnv names the environment variable that holds the bearer token of
	// the Controller. The configuration references the variable instead of
	// the secret.
	TokenEnv string
	// VirtualKeyEnv names the environment variable that holds the virtual key
	// the inference endpoint is authenticated with.
	VirtualKeyEnv string
	// OutboxPath is the directory of the durable spool of the usage events.
	OutboxPath string
	// RequestTimeoutSeconds is the timeout of one request to a provider.
	RequestTimeoutSeconds int
}

// DefaultOptions returns the options of a deployment that keeps the
// Controller and the gateway on the compose network of the project.
func DefaultOptions() Options {
	return Options{
		ProviderIDs:           nil,
		ControllerURL:         "http://quota-controller:8080",
		UsageURL:              "http://quota-controller:8080/v1/usage",
		TokenEnv:              "QUOTA_ROUTER_TOKEN",
		VirtualKeyEnv:         "BIFROST_VIRTUAL_KEY",
		OutboxPath:            "/app/data/usage-outbox",
		RequestTimeoutSeconds: 120,
	}
}

// serves reports whether the projection serves the instances of a provider.
// An empty list serves every provider of the catalogue: the catalogue of a
// deployment is the deployment, and a filter is only needed when one
// catalogue serves several gateways.
func (o Options) serves(provider string) bool {
	if len(o.ProviderIDs) == 0 {
		return true
	}
	for _, id := range o.ProviderIDs {
		if id == provider {
			return true
		}
	}
	return false
}

// instance is one provider instance of the projection: one account, one key
// and the models it serves.
type instance struct {
	name     string
	provider string
	account  string
	baseURL  string
	gateway  config.Gateway
	models   map[string]bool
}

// Generate projects the catalogue into the Bifrost configuration.
//
// Every enabled catalogue entry whose deployment identity names a provider
// instance of the managed prefix becomes one provider instance with exactly
// one key. An entry that names another gateway is not projected, and an entry
// that cannot be projected is an error: a configuration that is wrong in a
// way nobody notices is worse than one that is refused.
func Generate(cfg config.Config, opts Options) (map[string]any, error) {
	cat := cfg.RuntimeCatalogue()
	instances := map[string]*instance{}

	for _, alias := range settings.SortedAliases(cat.ModelAliases) {
		model := cat.ModelAliases[alias]
		if !model.IsEnabled() {
			continue
		}
		deployment := strings.TrimSpace(model.Deployment)
		if deployment == "" {
			continue
		}
		instanceName, gatewayModel, ok := strings.Cut(deployment, "/")
		if !ok || instanceName == "" || gatewayModel == "" {
			return nil, fmt.Errorf("alias %q: deployment identity %q must be <instance>/<model>", alias, deployment)
		}
		identity := model.Identity()
		if !opts.serves(identity.Provider) {
			// The entry belongs to another gateway. It is not projected and
			// it is not an error: the same catalogue serves several
			// gateways.
			continue
		}
		provider, account, ok := strings.Cut(instanceName, accountMarker)
		if !ok || provider == "" || account == "" {
			return nil, fmt.Errorf("alias %q: deployment identity %q does not name an account of a provider instance", alias, deployment)
		}
		if provider != identity.Provider {
			return nil, fmt.Errorf("alias %q: deployment identity %q names the provider %q, the catalogue names %q", alias, deployment, provider, identity.Provider)
		}
		if identity.Model != gatewayModel {
			return nil, fmt.Errorf("alias %q: deployment identity %q names the model %q, the catalogue names %q", alias, deployment, gatewayModel, identity.Model)
		}
		entry, known := cfg.Providers[identity.Provider]
		if !known {
			return nil, fmt.Errorf("alias %q: the catalogue has no provider %q", alias, identity.Provider)
		}
		if enabled, known := cat.Providers[identity.Provider]; known && !enabled {
			// A provider that is disabled is not exposed: the gateway never
			// dispatches to it, so its instances are not projected.
			continue
		}
		if entry.InferenceBaseURL == "" {
			return nil, fmt.Errorf("alias %q: provider %q has no inference_base_url", alias, identity.Provider)
		}
		if len(entry.Gateway.AllowedRequests) == 0 {
			return nil, fmt.Errorf("alias %q: provider %q has no gateway.allowed_requests", alias, identity.Provider)
		}

		inst, known := instances[instanceName]
		if !known {
			inst = &instance{
				name:     instanceName,
				provider: identity.Provider,
				account:  account,
				baseURL:  entry.InferenceBaseURL,
				gateway:  entry.Gateway,
				models:   map[string]bool{},
			}
			instances[instanceName] = inst
		}
		inst.models[gatewayModel] = true
	}

	if len(instances) == 0 {
		return nil, fmt.Errorf("the catalogue has no enabled entry for a provider instance of %v", opts.ProviderIDs)
	}

	// The scope of the virtual key is derived from the catalogue: one
	// provider_configs row per intended instance, with the instance name
	// and the models the catalogue declares for it. A provider instance
	// added to the catalogue later is not reachable by this key.
	providerConfigs := make([]any, 0, len(instances))
	instanceNames := make([]string, 0, len(instances))
	for name := range instances {
		instanceNames = append(instanceNames, name)
	}
	sort.Strings(instanceNames)
	for _, name := range instanceNames {
		inst := instances[name]
		models := make([]string, 0, len(inst.models))
		for model := range inst.models {
			models = append(models, model)
		}
		sort.Strings(models)
		providerConfigs = append(providerConfigs, map[string]any{
			"provider":       name,
			"allowed_models": models,
			// The provider config scopes the key to one instance and its
			// models. All keys of that instance are eligible; the instance
			// itself remains the outer boundary.
			"key_ids": []string{"*"},
		})
	}

	providers := map[string]any{}
	for name, inst := range instances {
		models := make([]string, 0, len(inst.models))
		for model := range inst.models {
			models = append(models, model)
		}
		sort.Strings(models)
		baseProviderType := inst.gateway.BaseProviderType
		if baseProviderType == "" {
			baseProviderType = "openai"
		}
		allowed := map[string]any{}
		for request, permitted := range inst.gateway.AllowedRequests {
			allowed[request] = permitted
		}
		providers[name] = map[string]any{
			// One instance is one account and one key. A shared key pool
			// would make two accounts indistinguishable to the gateway.
			"keys": []any{map[string]any{
				"name":   name,
				"value":  "env." + keyEnvName(inst.provider, inst.account),
				"models": models,
				"weight": 1.0,
			}},
			"network_config": map[string]any{
				"base_url":                           inst.baseURL,
				"default_request_timeout_in_seconds": opts.RequestTimeoutSeconds,
				// A managed request is dispatched once. A retry or a
				// fallback would spend a second attempt of an account that
				// the decision did not choose.
				"max_retries": 0,
			},
			"custom_provider_config": map[string]any{
				"base_provider_type": baseProviderType,
				"allowed_requests":   allowed,
			},
		}
	}

	return map[string]any{
		"client": map[string]any{
			// The gateway logs no content: the prompts and the answers of
			// the clients are not the gateway's business.
			"disable_content_logging": true,
			// The inference endpoint is authenticated. The gateway is only
			// reachable from the loopback and the internal network, and a
			// caller without the virtual key is refused.
			"enforce_auth_on_inference": true,
		},
		"governance": map[string]any{
			"virtual_keys": []any{map[string]any{
				"id":                  "codex-router",
				"name":                "Codex Router",
				"value":               "env." + opts.VirtualKeyEnv,
				"is_active":           true,
				"allow_all_providers": false,
				"provider_configs":    providerConfigs,
			}},
		},
		"plugins": []any{map[string]any{
			"name":    "quota-decision",
			"enabled": true,
			"config": map[string]any{
				"controller_url":   opts.ControllerURL,
				"controller_token": "env." + opts.TokenEnv,
				// The managed instances are named one by one: the gateway
				// dispatches to them and to nothing else, and the list is
				// the projection of the catalogue that produced them.
				"provider_instances":             instanceNames,
				"timeout_seconds":                5,
				"decision_header":                "x-qr-did",
				"session_header":                 "x-qr-sid",
				"usage_url":                      opts.UsageURL,
				"usage_token":                    "env." + opts.TokenEnv,
				"usage_delivery_timeout_seconds": 30,
				"usage_outbox_path":              opts.OutboxPath,
				"usage_outbox_max_events":        1000,
				"usage_outbox_max_bytes":         8388608,
				"usage_outbox_flush_seconds":     15,
			},
		}},
		"providers": providers,
	}, nil
}

// keyEnvName is the name of the environment variable that holds the key of
// one account of a provider. The name is derived from the identity of the
// instance, so the configuration and the deployment agree on it without a
// second list of accounts.
func keyEnvName(provider, account string) string {
	return strings.ToUpper(provider) + "_API_KEY_" + strings.ToUpper(account)
}
