package settings

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCatalogueCandidatesConservative(t *testing.T) {
	c := Catalogue{ModelAliases: map[string]Model{
		"ok":  {Model: "p/m", Capabilities: Capabilities{Streaming: CapabilitySupported}, Tasks: []string{"coding"}},
		"no":  {Model: "p/n", Capabilities: Capabilities{Streaming: CapabilityUnsupported}},
		"unk": {Model: "p/u"},
		"off": {Model: "p/o", Enabled: boolPtr(false), Capabilities: Capabilities{Streaming: CapabilitySupported}},
	}}
	got := c.Candidates(Requirements{Streaming: true, Tasks: []string{"coding"}})
	assert.Len(t, got, 1)
	assert.Equal(t, "ok", got[0])
}

func TestCatalogueCandidatesSkipsDisabledProvider(t *testing.T) {
	c := Catalogue{
		ModelAliases: map[string]Model{
			"off": {Model: "p/m"},
			"on":  {Model: "q/m"},
		},
		Providers: map[string]bool{"p": false, "q": true},
	}
	assert.Equal(t, []string{"on"}, c.Candidates(Requirements{}))
}

// The entitlement of an account is one fact with three states, and the
// routing policy of the catalogue reads them the same way: a granted
// entitlement lets the model into the routing, a denied one keeps it out,
// and an explicitly unknown one keeps it out as well, because an unknown
// entitlement is the absence of a confirmation and not a permission.
//
// A model whose entitlement nobody declared is a model of a catalogue that
// predates the entitlement: the absence of the new field must not take it out
// of the routing either. That is the migration contract of the entitlement,
// and it is the only difference between the two kinds of unknown.
func TestTheEntitlementDecidesTheRoutingCandidates(t *testing.T) {
	c := Catalogue{
		ModelAliases: map[string]Model{
			"granted": {Model: "p/granted"},
			"denied":  {Model: "p/denied"},
			"unknown": {Model: "p/unknown"},
			"absent":  {Model: "p/absent"},
		},
		Entitlements: map[string]map[string]Entitlement{
			"p": {
				"granted": EntitlementGranted,
				"denied":  EntitlementDenied,
				"unknown": EntitlementUnknown,
			},
		},
	}
	assert.Equal(t, []string{"absent", "granted"}, c.Candidates(Requirements{}),
		"a declared entitlement is read as it was written: an unknown one is not a permission and keeps the model out of the routing, and a model without a declaration keeps the behaviour of the older catalogues")

	// The verdict carries the state and the declaration apart, because they
	// are two different facts.
	granted := c.EntitlementVerdict("p", "granted")
	assert.True(t, granted.Declared)
	assert.True(t, granted.Authorizes())
	assert.False(t, granted.Forbids())
	assert.True(t, granted.Allows())

	denied := c.EntitlementVerdict("p", "denied")
	assert.True(t, denied.Forbids())
	assert.False(t, denied.Authorizes())
	assert.False(t, denied.Allows())

	unknown := c.EntitlementVerdict("p", "unknown")
	assert.False(t, unknown.Authorizes(), "an unknown entitlement authorizes nothing")
	assert.False(t, unknown.Forbids(), "an unknown entitlement forbids nothing on its own")
	assert.False(t, unknown.Allows(), "a declared unknown entitlement is not a permission, so it does not let the model into the routing")

	absent := c.EntitlementVerdict("p", "absent")
	assert.False(t, absent.Declared)
	assert.Equal(t, EntitlementUnknown, absent.State)
	assert.False(t, absent.Authorizes(), "an entitlement nobody declared authorizes nothing")
	assert.True(t, absent.Allows(), "a model whose entitlement nobody declared keeps its place in the routing")
}

// The regression of the contract of the entitlement: an entitlement the
// operator declared as unknown is a statement that the permission of the
// account was not established, and it is not a permission. It must not let a
// model into the routing: a model whose entitlement nobody established is
// not a model the account may use, and the discovery of a model says nothing
// about the permission of the account either.
//
// The strict question is the same one: only an explicitly granted
// entitlement confirms the permission of the account, and the confirmation
// is what the observed catalogue of the discovery reports.
func TestAnExplicitlyUnknownEntitlementTakesTheModelOutOfTheRouting(t *testing.T) {
	c := Catalogue{
		ModelAliases: map[string]Model{
			"known":   {Model: "p/known"},
			"unknown": {Model: "p/unknown"},
			"denied":  {Model: "p/denied"},
			"granted": {Model: "p/granted"},
			"absent":  {Model: "p/absent"},
		},
		Entitlements: map[string]map[string]Entitlement{
			"p": {
				"known":   EntitlementUnknown,
				"unknown": EntitlementUnknown,
				"denied":  EntitlementDenied,
				"granted": EntitlementGranted,
			},
		},
	}
	candidates := c.Candidates(Requirements{})
	assert.NotContains(t, candidates, "known", "an unknown entitlement is not a permission, so it does not let the model into the routing")
	assert.NotContains(t, candidates, "unknown", "an explicitly unknown entitlement is not a permission, so it does not let the model into the routing")
	assert.Contains(t, candidates, "absent", "an entitlement nobody declared does not take the model out of the routing")
	assert.Contains(t, candidates, "granted", "a granted entitlement does not take the model out of the routing")
	assert.NotContains(t, candidates, "denied", "a denied entitlement keeps the model out of the routing")

	// The strict question keeps its own answer: an unknown entitlement is
	// never a confirmation.
	assert.False(t, c.EntitlementVerdict("p", "unknown").Authorizes())
	assert.False(t, c.EntitlementVerdict("p", "absent").Authorizes())
	assert.True(t, c.EntitlementVerdict("p", "granted").Authorizes())
}

// The entitlement is a fact about the account of a provider and it is keyed
// by the upstream model, so the aliases of one canonical model share it: a
// model the operator publishes under two names is one model of the provider
// and it has one entitlement.
func TestTheAliasesOfOneCanonicalModelShareTheEntitlement(t *testing.T) {
	c := Catalogue{
		ModelAliases: map[string]Model{
			"fast":    {Model: "p/model", Deployment: "p/model"},
			"cheap":   {Model: "p/model", Deployment: "p/model"},
			"denied":  {Model: "p/other", Deployment: "p/other"},
			"unknown": {Model: "p/third", Deployment: "p/third"},
		},
		Entitlements: map[string]map[string]Entitlement{
			"p": {
				"model": EntitlementGranted,
				"other": EntitlementDenied,
				"third": EntitlementUnknown,
			},
		},
	}
	assert.Equal(t, []string{"cheap", "fast"}, c.Candidates(Requirements{}),
		"the aliases of a granted model are candidates, the aliases of a denied or an explicitly unknown model are not")
	granted := c.EntitlementVerdict("p", "model")
	assert.True(t, granted.Declared)
	assert.True(t, granted.Allows())
}

// A model the provider lists and the operator never put in the catalogue is
// not a routing candidate: the catalogue of the operator is the policy, and
// a discovered model is a candidate for the operator, not a routable model.
// A model the operator puts in the catalogue without declaring an entitlement
// is a model of a catalogue that predates the entitlement, and it keeps its
// place: the migration contract of the entitlement.
func TestAModelTheOperatorNeverDeclaredIsNoRoutingCandidate(t *testing.T) {
	c := Catalogue{
		ModelAliases: map[string]Model{
			"known": {Model: "p/known"},
			"added": {Model: "p/added"},
		},
		Entitlements: map[string]map[string]Entitlement{
			"p": {"known": EntitlementGranted},
		},
	}
	assert.Equal(t, []string{"added", "known"}, c.Candidates(Requirements{}),
		"a model the operator added without an entitlement keeps the behaviour of the catalogues that predate the entitlement")
	// The discovered model is not in the catalogue of the operator, so it is
	// not a candidate at all, whatever its entitlement says.
	assert.False(t, c.EntitlementVerdict("p", "discovered").Declared)
	assert.NotContains(t, c.Candidates(Requirements{}), "discovered")
}

func TestSatisfiedByIsConservative(t *testing.T) {
	unknown := Model{Model: "p/m"}
	for _, req := range []Requirements{
		{Streaming: true}, {ToolCalling: true}, {StructuredOutput: true}, {Tasks: []string{"coding"}},
	} {
		assert.False(t, req.SatisfiedBy(unknown), "%+v was satisfied by a model that never claimed it", req)
	}
	// Enabled is opt-out, so a model without the field is usable.
	assert.True(t, unknown.IsEnabled(), "a model without the enabled field must be enabled")
}

func boolPtr(v bool) *bool { return &v }
