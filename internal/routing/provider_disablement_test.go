package routing

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gazon1/quota-router/internal/settings"
)

func disabledProviderCatalogue() settings.Catalogue {
	cat := testConfig()
	cat.Providers = map[string]bool{"commandcode": false, "minimax": true}
	return cat
}

func freshState(now time.Time) SelectState {
	return SelectState{
		Now:          now,
		QuotaMaxAge:  time.Hour,
		HealthMaxAge: time.Hour,
		Quota:        availableQuota(now, "commandcode", "minimax"),
		Health:       healthyProviders(now, "commandcode", "minimax"),
	}
}

func TestInitialCandidatesRejectsModelsOfDisabledProvider(t *testing.T) {
	cat := settings.Catalogue{
		ModelAliases: map[string]settings.Model{
			"off": {Model: "p/off"},
			"on":  {Model: "q/on"},
		},
		Providers: map[string]bool{"p": false, "q": true},
	}
	sel := Selector{Catalogue: cat}
	candidates, eliminated := sel.initialCandidates()
	require.Len(t, candidates, 1)
	assert.Equal(t, "on", candidates[0].Alias)
	require.Len(t, eliminated, 1)
	assert.Equal(t, ReasonProviderDisabled, eliminated[0].Code)
	assert.Equal(t, "off", eliminated[0].Alias)
}

func TestDisabledProviderIsIneligibleEvenWithFreshQuotaAndHealth(t *testing.T) {
	cat := disabledProviderCatalogue()
	sel := Selector{Catalogue: cat, Mode: settings.RoutingModeActive}
	d := sel.Select(baseRequest(), freshState(selNow))

	assert.Equal(t, "mm-general", d.SelectedAlias)
	assert.Equal(t, "minimax", d.SelectedProvider)

	for _, r := range d.Rejected {
		if r.Provider == "commandcode" {
			assert.Equal(t, ReasonProviderDisabled, r.Code, "alias %s", r.Alias)
		}
	}
	for _, c := range d.Candidates {
		if c.Provider == "commandcode" {
			assert.Equal(t, ReasonProviderDisabled, c.ReasonCode, "alias %s", c.Alias)
			assert.False(t, c.Eligible)
		}
	}
}

func TestDisabledProviderCannotWinThroughUnknownQuotaOptIn(t *testing.T) {
	cat := optInCatalogue()
	cat.Providers = map[string]bool{"commandcode": false, "minimax": true}
	cat.Routing.UnknownQuotaOptIn = []string{"commandcode"}
	sel := Selector{Catalogue: cat, Mode: settings.RoutingModeActive}

	d := sel.Select(baseRequest(), optInState(selNow))
	require.Equal(t, "mm-general", d.SelectedAlias)
	for _, r := range d.Rejected {
		if r.Provider == "commandcode" {
			assert.Equal(t, ReasonProviderDisabled, r.Code)
			assert.NotEqual(t, ReasonQuotaUnknownOptIn, r.Code)
		}
	}
}

func TestPinnedSessionMovesOffDisabledProvider(t *testing.T) {
	cat := disabledProviderCatalogue()
	sel := Selector{Catalogue: cat, Mode: settings.RoutingModeActive}
	state := freshState(selNow)
	state.Affinity = &Affinity{
		SessionID: "s1",
		Alias:     "cc-coding",
		ExpiresAt: selNow.Add(time.Hour),
	}

	d := sel.Select(baseRequest(), state)
	require.Equal(t, "mm-general", d.SelectedAlias)
	assert.False(t, d.AffinityInfluenced)
}

func TestManualOverrideForDisabledProviderUsesProviderDisabledReason(t *testing.T) {
	cat := disabledProviderCatalogue()
	sel := Selector{Catalogue: cat, Mode: settings.RoutingModeActive}
	req := baseRequest()
	req.Override = &ManualOverride{ModelAlias: "cc-coding", Provider: "commandcode"}

	d := sel.Select(req, freshState(selNow))
	assert.True(t, d.OverrideRejected)
	assert.Equal(t, ReasonProviderDisabled, d.OverrideReasonCode)
	assert.False(t, d.ContradictsResult())
	assert.Empty(t, d.SelectedAlias)
}

func TestDisablingOneModelDoesNotDisableSiblingOrProvider(t *testing.T) {
	cat := testConfig()
	disabled := false
	m := cat.ModelAliases["cc-fast"]
	m.Enabled = &disabled
	cat.ModelAliases["cc-fast"] = m

	sel := Selector{Catalogue: cat, Mode: settings.RoutingModeActive}
	d := sel.Select(baseRequest(), freshState(selNow))
	assert.Contains(t, []string{"cc-coding", "mm-general"}, d.SelectedAlias)
	for _, r := range d.Rejected {
		if r.Alias == "cc-fast" {
			assert.Equal(t, ReasonModelDisabled, r.Code)
		}
	}
}

func TestUnknownProviderStateMeansEnabled(t *testing.T) {
	cat := testConfig()
	cat.Providers = nil
	sel := Selector{Catalogue: cat, Mode: settings.RoutingModeActive}
	d := sel.Select(baseRequest(), freshState(selNow))
	assert.NotEmpty(t, d.SelectedAlias)
}

func TestReEnablingProviderReusesStillFreshObservations(t *testing.T) {
	state := freshState(selNow)

	disabled := disabledProviderCatalogue()
	d := (Selector{Catalogue: disabled, Mode: settings.RoutingModeActive}).Select(baseRequest(), state)
	require.Equal(t, "mm-general", d.SelectedAlias)

	enabled := disabledProviderCatalogue()
	enabled.Providers["commandcode"] = true
	d = (Selector{Catalogue: enabled, Mode: settings.RoutingModeActive}).Select(baseRequest(), state)
	require.Equal(t, "cc-coding", d.SelectedAlias, "fresh observations remain usable after re-enable")
}
