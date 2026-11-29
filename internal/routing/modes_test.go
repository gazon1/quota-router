package routing

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gazon1/quota-router/internal/settings"
)

// The routing mode is the one thing that decides whether the policy may route
// at all. These tests are the mode contract: manual routes nothing on its own,
// shadow and active route the same way, and every decision says which mode it
// was made under.

func modeSelector(mode settings.RoutingMode) Selector {
	cfg := testConfig()
	return Selector{Mode: mode, Catalogue: settings.Catalogue{ModelAliases: cfg.ModelAliases, Routing: cfg.Routing}}
}

// Manual mode makes no automatic selection: a request without an explicit
// route is answered with the no-route result, not with a policy decision.
func TestManualModeSelectsNothingWithoutAnOverride(t *testing.T) {
	d := modeSelector(settings.RoutingModeManual).Select(baseRequest(), selectState(selNow))

	assert.Empty(t, d.SelectedAlias, "manual mode selected a route on its own")
	assert.Empty(t, d.SelectedProvider)
	assert.Equal(t, ReasonManualModeNoRoute, d.NoRouteReasonCode)
	assert.Contains(t, d.NoRouteReason, "explicit route is required")
	assert.False(t, d.OverrideRequested)
	assert.Empty(t, d.Candidates, "manual mode evaluated candidates it may not use")
}

// An unset mode is manual: a selector that was never told how to route must
// not route automatically.
func TestUnsetModeIsManual(t *testing.T) {
	d := modeSelector("").Select(baseRequest(), selectState(selNow))

	assert.Empty(t, d.SelectedAlias, "an unset mode selected a route")
	assert.Equal(t, ReasonManualModeNoRoute, d.NoRouteReasonCode)
	assert.Equal(t, string(settings.RoutingModeManual), d.RoutingMode)
}

// Manual mode routes the explicit route the request names, under the same hard
// constraints as any other candidate.
func TestManualModeRoutesTheExplicitOverride(t *testing.T) {
	req := baseRequest()
	req.Override = &ManualOverride{Provider: "minimax", ModelAlias: "mm-general"}

	d := modeSelector(settings.RoutingModeManual).Select(req, selectState(selNow))

	assert.Equal(t, "mm-general", d.SelectedAlias)
	assert.Equal(t, "minimax", d.SelectedProvider)
	assert.True(t, d.OverrideApplied)
	assert.Equal(t, ReasonSelectedByOverride, d.SelectedReasonCode)
}

// Shadow and active mode make the same policy decision: shadow adds the
// evaluation branch, not a second selector.
func TestShadowAndActiveModeSelectTheSameRoute(t *testing.T) {
	shadow := modeSelector(settings.RoutingModeShadow).Select(baseRequest(), selectState(selNow))
	active := modeSelector(settings.RoutingModeActive).Select(baseRequest(), selectState(selNow))

	assert.Equal(t, active.SelectedAlias, shadow.SelectedAlias)
	assert.Equal(t, active.SelectedProvider, shadow.SelectedProvider)
	assert.Equal(t, active.SelectedReasonCode, shadow.SelectedReasonCode)
	assert.Equal(t, string(settings.RoutingModeShadow), shadow.RoutingMode)
	assert.Equal(t, string(settings.RoutingModeActive), active.RoutingMode)
}

// Every decision says which mode it was made under, so an audit record cannot
// be read without its mode.
func TestDecisionRecordsTheMode(t *testing.T) {
	for _, mode := range []settings.RoutingMode{settings.RoutingModeManual, settings.RoutingModeShadow, settings.RoutingModeActive} {
		req := baseRequest()
		req.Override = &ManualOverride{ModelAlias: "cc-coding"}
		d := modeSelector(mode).Select(req, selectState(selNow))
		assert.Equal(t, string(mode), d.RoutingMode, "mode %q is not in the decision", mode)
		assert.NotEmpty(t, d.DecisionID)
	}
}

// Two modes are two decisions: the same request under two modes does not share
// a decision id, so an audit trail cannot mix them up.
func TestDecisionIDDependsOnTheMode(t *testing.T) {
	req := baseRequest()
	req.Override = &ManualOverride{ModelAlias: "cc-coding"}
	shadow := modeSelector(settings.RoutingModeShadow).Select(req, selectState(selNow))
	active := modeSelector(settings.RoutingModeActive).Select(req, selectState(selNow))

	assert.NotEqual(t, shadow.DecisionID, active.DecisionID)
}

// An override that names an unknown alias is refused with the stable code, not
// answered with another route.
func TestOverrideWithUnknownTargetIsRefused(t *testing.T) {
	req := baseRequest()
	req.Override = &ManualOverride{ModelAlias: "not-a-model"}

	d := modeSelector(settings.RoutingModeActive).Select(req, selectState(selNow))

	require.True(t, d.OverrideRejected)
	assert.Equal(t, ReasonOverrideTargetUnknown, d.OverrideReasonCode)
	assert.Empty(t, d.SelectedAlias)
}

// An override that names the wrong provider for the alias is refused: the pair
// is what the caller asked for.
func TestOverrideWithMismatchedProviderIsRefused(t *testing.T) {
	req := baseRequest()
	req.Override = &ManualOverride{Provider: "commandcode", ModelAlias: "mm-general"}

	d := modeSelector(settings.RoutingModeActive).Select(req, selectState(selNow))

	require.True(t, d.OverrideRejected)
	assert.Equal(t, ReasonOverrideProviderMismatch, d.OverrideReasonCode)
	assert.Empty(t, d.SelectedAlias)
}

// An override that names the right pair is accepted.
func TestOverrideWithMatchingProviderIsApplied(t *testing.T) {
	req := baseRequest()
	req.Override = &ManualOverride{Provider: "minimax", ModelAlias: "mm-general"}

	d := modeSelector(settings.RoutingModeActive).Select(req, selectState(selNow))

	assert.Equal(t, "mm-general", d.SelectedAlias)
	assert.True(t, d.OverrideApplied)
}

// A disabled model is not a route: the override is refused with the code of
// the stage that eliminated it.
func TestOverrideOfADisabledModelIsRefused(t *testing.T) {
	cfg := testConfig()
	disabled := false
	m := cfg.ModelAliases["cc-fast"]
	m.Enabled = &disabled
	cfg.ModelAliases["cc-fast"] = m
	sel := Selector{Mode: settings.RoutingModeActive, Catalogue: settings.Catalogue{ModelAliases: cfg.ModelAliases, Routing: cfg.Routing}}

	req := baseRequest()
	req.Override = &ManualOverride{ModelAlias: "cc-fast"}
	d := sel.Select(req, selectState(selNow))

	require.True(t, d.OverrideRejected)
	assert.Equal(t, ReasonModelDisabled, d.OverrideReasonCode)
	assert.Empty(t, d.SelectedAlias)
}
