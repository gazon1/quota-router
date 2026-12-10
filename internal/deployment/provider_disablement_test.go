package deployment

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gazon1/quota-router/internal/quota"
	"github.com/gazon1/quota-router/internal/routing"
	"github.com/gazon1/quota-router/internal/settings"
)

func disabledCatalogue() settings.Catalogue {
	cat := baseCatalogue()
	cat.Providers = map[string]bool{"minimax": false, "commandcode": true, "other": true}
	return cat
}

func TestEligibleRejectsDeploymentOfDisabledProviderWithFreshState(t *testing.T) {
	cat := disabledCatalogue()
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	st := routing.SelectState{
		Now:          now,
		QuotaMaxAge:  time.Hour,
		HealthMaxAge: time.Hour,
		Quota: map[string]quota.Snapshot{
			"minimax": quota.Observed("minimax", "test", now, []quota.Window{window("5h", 100, 80)}, 0.1),
		},
		Health: map[string]quota.ProviderState{"minimax": healthy("minimax", now)},
	}
	req := routing.RouteRequest{
		Version:      routing.RouteRequestVersionV1,
		SessionID:    "s",
		Capabilities: &routing.RequiredCapabilities{},
		TaskClass:    routing.TaskRoutine,
	}
	dep := Deployment{Identity: identityM2x7, Alias: aliasM2x7}

	result, err := Eligible(cat, st, dep, req)
	require.NoError(t, err)
	assert.False(t, result.Eligible)
	assert.Equal(t, routing.ReasonProviderDisabled, result.Code)

	eligible, rejected, err := Filter(cat, st, []Deployment{dep}, req)
	require.NoError(t, err)
	assert.Empty(t, eligible)
	assert.Equal(t, routing.ReasonProviderDisabled, rejected[identityM2x7])
}

func TestPublishNeverMarksDisabledProviderDeploymentAvailable(t *testing.T) {
	cat := disabledCatalogue()
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	st := routing.SelectState{Now: now, QuotaMaxAge: time.Hour, HealthMaxAge: time.Hour}
	snap, err := Publish(cat, st, []Deployment{
		{Identity: identityM2x7, Alias: aliasM2x7},
		{Identity: identityGlyph, Alias: aliasGlyph},
	}, "epoch", 1, now)
	require.NoError(t, err)
	require.Len(t, snap.Deployments, 1)
	assert.Equal(t, "commandcode", snap.Deployments[0].Provider)
}
