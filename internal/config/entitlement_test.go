package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gazon1/quota-router/internal/settings"
)

// The entitlement of an account is a fact of its own: it is declared apart
// from the models and it never reaches the models of another provider.
func TestTheEntitlementOfAnAccountIsDeclared(t *testing.T) {
	cleanEnv(t)
	t.Setenv(ConfigFileEnv, writeConfig(t, `
litellm:
  base_url: http://127.0.0.1:4000
  model_aliases:
    fast:
      model: minimax/MiniMax-M2.7
      deployment: openai/MiniMax-M2.7
    free:
      model: minimax/MiniMax-M3
      deployment: openai/MiniMax-M3
providers:
  minimax:
    entitlement:
      MiniMax-M2.7: granted
      MiniMax-M3: denied
`))

	cfg, err := Load()
	require.NoError(t, err)
	cat := cfg.Catalogue()
	assert.Equal(t, settings.EntitlementGranted, cat.Entitlement("minimax", "MiniMax-M2.7"))
	assert.Equal(t, settings.EntitlementDenied, cat.Entitlement("minimax", "MiniMax-M3"))
	// A model nobody declared keeps the unknown entitlement.
	assert.Equal(t, settings.EntitlementUnknown, cat.Entitlement("minimax", "MiniMax-M4"))
	assert.Equal(t, settings.EntitlementUnknown, cat.Entitlement("other", "MiniMax-M2.7"))
}

// A denied entitlement keeps the model out of the routing, and a model whose
// entitlement nobody declared keeps its place.
func TestADeniedEntitlementKeepsTheModelOutOfTheRouting(t *testing.T) {
	cfg := Default()
	cfg.LiteLLM.ModelAliases = map[string]Model{
		"allowed": {Model: "p/allowed"},
		"denied":  {Model: "p/denied"},
	}
	cfg.Providers = map[string]Provider{
		"p": {Entitlement: map[string]Entitlement{
			"denied": "denied",
		}},
	}
	cat := cfg.Catalogue()
	assert.Equal(t, []string{"allowed"}, cat.Candidates(Requirements{}))
}

// The entitlement of an account is one fact with three states, and every
// representation of the catalogue reads them the same way: a granted
// entitlement authorizes the model, a denied one forbids it, and an explicitly
// unknown one keeps the model out of the routing, because an unknown
// entitlement is the absence of a confirmation and not a permission.
//
// The fourth fact is the absence of a declaration: a model whose entitlement
// nobody declared is a model of a configuration that predates the entitlement,
// and it keeps its place in the routing as well: the absence of the new field
// must not take the models of an operator out of the routing. That is the
// migration contract of the entitlement.
func TestTheStatesOfTheEntitlementDecideTheRoutingCandidates(t *testing.T) {
	cfg := Default()
	cfg.LiteLLM.ModelAliases = map[string]Model{
		"granted": {Model: "p/granted"},
		"denied":  {Model: "p/denied"},
		"unknown": {Model: "p/unknown"},
		"absent":  {Model: "p/absent"},
	}
	cfg.Providers = map[string]Provider{
		"p": {Entitlement: map[string]Entitlement{
			"granted": "granted",
			"denied":  "denied",
			"unknown": "unknown",
		}},
	}
	cat := cfg.Catalogue()

	assert.Equal(t, settings.EntitlementGranted, cat.Entitlement("p", "granted"))
	assert.Equal(t, settings.EntitlementDenied, cat.Entitlement("p", "denied"))
	assert.Equal(t, settings.EntitlementUnknown, cat.Entitlement("p", "unknown"))
	assert.Equal(t, settings.EntitlementUnknown, cat.Entitlement("p", "absent"))

	assert.Equal(t, []string{"absent", "granted"}, cat.Candidates(Requirements{}),
		"a declared entitlement is read as it was written: an unknown one is not a permission and keeps the model out of the routing, and a model without a declaration keeps its place")

	// The verdict carries the state and the declaration apart: they are two
	// different facts, and the routing policy and the observed catalogue read
	// them differently on purpose.
	assert.True(t, cat.EntitlementVerdict("p", "granted").Authorizes())
	assert.True(t, cat.EntitlementVerdict("p", "denied").Forbids())
	assert.False(t, cat.EntitlementVerdict("p", "unknown").Authorizes(),
		"an unknown entitlement is not a positive authorization")
	assert.False(t, cat.EntitlementVerdict("p", "absent").Declared,
		"a model nobody declared an entitlement for has no declaration")
}

// The regression of the contract of the entitlement in the configuration of a
// provider: an entitlement the operator declared as unknown is a statement
// that the permission of the account was not established, and it must not let
// a model into the routing.
func TestAnExplicitlyUnknownEntitlementKeepsTheModelOutOfTheRouting(t *testing.T) {
	cfg := Default()
	cfg.LiteLLM.ModelAliases = map[string]Model{
		"known":   {Model: "p/known"},
		"unknown": {Model: "p/unknown"},
		"denied":  {Model: "p/denied"},
	}
	cfg.Providers = map[string]Provider{
		"p": {Entitlement: map[string]Entitlement{
			"known":   "unknown",
			"unknown": "unknown",
			"denied":  "denied",
		}},
	}
	candidates := cfg.Catalogue().Candidates(Requirements{})
	assert.NotContains(t, candidates, "known", "an unknown entitlement is not a permission, so it does not let the model into the routing")
	assert.NotContains(t, candidates, "unknown", "an explicitly unknown entitlement is not a permission, so it does not let the model into the routing")
	assert.NotContains(t, candidates, "denied", "a denied entitlement keeps the model out of the routing")
}

// A model the provider lists and the operator never put in the catalogue is
// not a routing candidate: the catalogue of the operator is the policy of
// the routing, and a discovered model is a candidate for the operator, not a
// routable model.
func TestAModelTheOperatorNeverDeclaredIsNoRoutingCandidate(t *testing.T) {
	cfg := Default()
	cfg.LiteLLM.ModelAliases = map[string]Model{"known": {Model: "p/known"}}
	cfg.Providers = map[string]Provider{
		"p": {Entitlement: map[string]Entitlement{"known": "granted"}},
	}
	cat := cfg.Catalogue()

	assert.Equal(t, []string{"known"}, cat.Candidates(Requirements{}),
		"the models of the operator are the candidates")
	assert.NotContains(t, cat.Candidates(Requirements{}), "discovered",
		"a model the operator never declared is not a routing candidate")
}
