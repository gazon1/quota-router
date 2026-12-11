package routing

import (
	"testing"
	"time"

	"github.com/gazon1/quota-router/internal/budget"
	"github.com/gazon1/quota-router/internal/quota"
	"github.com/gazon1/quota-router/internal/settings"
	"github.com/stretchr/testify/assert"
)

func budgetCatalogue() settings.Catalogue {
	enabled := true
	return settings.Catalogue{
		ModelAliases: map[string]settings.Model{
			"fast":   {Model: "provA/modelX", Enabled: &enabled},
			"slow":   {Model: "provA/modelX", Enabled: &enabled},
			"other":  {Model: "provA/modelY", Enabled: &enabled},
			"provB":  {Model: "provB/modelZ", Enabled: &enabled},
		},
	}
}

func TestSelectRequestBudget(t *testing.T) {
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	period := budget.PeriodAt(now, time.UTC)
	sel := Selector{Catalogue: budgetCatalogue(), Mode: settings.RoutingModeActive}
	req := RouteRequest{Version: 1, SessionID: "s1", Capabilities: &RequiredCapabilities{}}

	t.Run("nil budget", func(t *testing.T) {
		st := SelectState{Now: now, Quota: quotaSnapshots(), Health: healthSnapshots(), QuotaMaxAge: time.Hour, HealthMaxAge: time.Hour}
		d := sel.Select(req, st)
		assert.Equal(t, "fast", d.SelectedAlias)
	})

	t.Run("empty policy", func(t *testing.T) {
		st := SelectState{Now: now, Quota: quotaSnapshots(), Health: healthSnapshots(), QuotaMaxAge: time.Hour, HealthMaxAge: time.Hour, RequestBudget: &RequestBudgetSnapshot{Policy: budget.Policy{}, Period: period, Counts: RequestBudgetCounts{Providers: map[string]int64{}, Models: map[string]int64{}}}}
		d := sel.Select(req, st)
		assert.Equal(t, "fast", d.SelectedAlias)
	})

	t.Run("provider exhausted", func(t *testing.T) {
		pol := budget.Policy{Timezone: "UTC", Providers: map[string]int{ "provA": 1}, Models: map[string]int{}}
		st := SelectState{Now: now, Quota: quotaSnapshots(), Health: healthSnapshots(), QuotaMaxAge: time.Hour, HealthMaxAge: time.Hour, RequestBudget: &RequestBudgetSnapshot{Policy: pol, Period: period, Counts: RequestBudgetCounts{Providers: map[string]int64{"provA": 1}, Models: map[string]int64{}}}}
		d := sel.Select(req, st)
		assert.Equal(t, "provB", d.SelectedAlias)
	})

	t.Run("model exhausted", func(t *testing.T) {
		pol := budget.Policy{Timezone: "UTC", Models: map[string]int{"provA/modelX": 1}}
		st := SelectState{Now: now, Quota: quotaSnapshots(), Health: healthSnapshots(), QuotaMaxAge: time.Hour, HealthMaxAge: time.Hour, RequestBudget: &RequestBudgetSnapshot{Policy: pol, Period: period, Counts: RequestBudgetCounts{Providers: map[string]int64{}, Models: map[string]int64{"provA/modelX": 1}}}}
		d := sel.Select(req, st)
		assert.Equal(t, "other", d.SelectedAlias)
	})

	t.Run("alias shared counter", func(t *testing.T) {
		pol := budget.Policy{Timezone: "UTC", Models: map[string]int{"provA/modelX": 1}}
		st := SelectState{Now: now, Quota: quotaSnapshots(), Health: healthSnapshots(), QuotaMaxAge: time.Hour, HealthMaxAge: time.Hour, RequestBudget: &RequestBudgetSnapshot{Policy: pol, Period: period, Counts: RequestBudgetCounts{Providers: map[string]int64{}, Models: map[string]int64{"provA/modelX": 1}}}}
		d := sel.Select(req, st)
		assert.NotContains(t, []string{"fast", "slow"}, d.SelectedAlias)
	})

	t.Run("zero limit", func(t *testing.T) {
		pol := budget.Policy{Timezone: "UTC", Models: map[string]int{"provA/modelX": 0}}
		st := SelectState{Now: now, Quota: quotaSnapshots(), Health: healthSnapshots(), QuotaMaxAge: time.Hour, HealthMaxAge: time.Hour, RequestBudget: &RequestBudgetSnapshot{Policy: pol, Period: period, Counts: RequestBudgetCounts{Providers: map[string]int64{}, Models: map[string]int64{}}}}
		d := sel.Select(req, st)
		assert.NotContains(t, []string{"fast", "slow"}, d.SelectedAlias)
	})

	t.Run("read error", func(t *testing.T) {
		pol := budget.Policy{Timezone: "UTC", Models: map[string]int{"provA/modelX": 10}}
		st := SelectState{Now: now, Quota: quotaSnapshots(), Health: healthSnapshots(), QuotaMaxAge: time.Hour, HealthMaxAge: time.Hour, RequestBudget: &RequestBudgetSnapshot{Policy: pol, Period: period, Counts: RequestBudgetCounts{Providers: map[string]int64{}, Models: map[string]int64{}}, ReadError: assert.AnError}}
		d := sel.Select(req, st)
		assert.NotContains(t, []string{"fast", "slow"}, d.SelectedAlias)
		for _, r := range d.Rejected {
			if r.Alias == "fast" || r.Alias == "slow" {
				assert.Equal(t, "request_budget", r.Stage)
				assert.Equal(t, ReasonRequestBudgetUnverifiable, r.Code)
			}
		}
	})

	t.Run("nil maps", func(t *testing.T) {
		pol := budget.Policy{Timezone: "UTC", Models: map[string]int{"provA/modelX": 10}}
		st := SelectState{Now: now, Quota: quotaSnapshots(), Health: healthSnapshots(), QuotaMaxAge: time.Hour, HealthMaxAge: time.Hour, RequestBudget: &RequestBudgetSnapshot{Policy: pol, Period: period, Counts: RequestBudgetCounts{Providers: nil, Models: nil}}}
		d := sel.Select(req, st)
		assert.NotContains(t, []string{"fast", "slow"}, d.SelectedAlias)
		for _, r := range d.Rejected {
			if r.Alias == "fast" || r.Alias == "slow" {
				assert.Equal(t, "request_budget", r.Stage)
				assert.Equal(t, ReasonRequestBudgetUnverifiable, r.Code)
			}
		}
	})

	t.Run("invalid period", func(t *testing.T) {
		pol := budget.Policy{Timezone: "UTC", Models: map[string]int{"provA/modelX": 10}}
		st := SelectState{Now: now, Quota: quotaSnapshots(), Health: healthSnapshots(), QuotaMaxAge: time.Hour, HealthMaxAge: time.Hour, RequestBudget: &RequestBudgetSnapshot{Policy: pol, Period: budget.Period{}, Counts: RequestBudgetCounts{Providers: map[string]int64{}, Models: map[string]int64{}}}}
		d := sel.Select(req, st)
		assert.NotContains(t, []string{"fast", "slow"}, d.SelectedAlias)
		for _, r := range d.Rejected {
			if r.Alias == "fast" || r.Alias == "slow" {
				assert.Equal(t, "request_budget", r.Stage)
				assert.Equal(t, ReasonRequestBudgetUnverifiable, r.Code)
			}
		}
	})

	t.Run("all exhausted no route", func(t *testing.T) {
		pol := budget.Policy{Timezone: "UTC", Providers: map[string]int{"provA": 0, "provB": 0}}
		st := SelectState{Now: now, Quota: quotaSnapshots(), Health: healthSnapshots(), QuotaMaxAge: time.Hour, HealthMaxAge: time.Hour, RequestBudget: &RequestBudgetSnapshot{Policy: pol, Period: period, Counts: RequestBudgetCounts{Providers: map[string]int64{}, Models: map[string]int64{}}}}
		d := sel.Select(req, st)
		assert.Empty(t, d.SelectedAlias)
		assert.Equal(t, ReasonNoEligibleCandidate, d.NoRouteReasonCode)
	})

	t.Run("affinity cannot hold exhausted", func(t *testing.T) {
		pol := budget.Policy{Timezone: "UTC", Models: map[string]int{"provA/modelX": 1}}
		st := SelectState{Now: now, Quota: quotaSnapshots(), Health: healthSnapshots(), QuotaMaxAge: time.Hour, HealthMaxAge: time.Hour, Affinity: &Affinity{SessionID: "s1", Alias: "fast", ExpiresAt: now.Add(time.Hour)}, RequestBudget: &RequestBudgetSnapshot{Policy: pol, Period: period, Counts: RequestBudgetCounts{Providers: map[string]int64{}, Models: map[string]int64{"provA/modelX": 1}}}}
		d := sel.Select(req, st)
		assert.NotContains(t, []string{"fast", "slow"}, d.SelectedAlias)
	})

	t.Run("manual override cannot bypass", func(t *testing.T) {
		pol := budget.Policy{Timezone: "UTC", Models: map[string]int{"provA/modelX": 1}}
		overrideReq := RouteRequest{Version: 1, SessionID: "s1", Capabilities: &RequiredCapabilities{}, Override: &ManualOverride{ModelAlias: "fast"}}
		st := SelectState{Now: now, Quota: quotaSnapshots(), Health: healthSnapshots(), QuotaMaxAge: time.Hour, HealthMaxAge: time.Hour, RequestBudget: &RequestBudgetSnapshot{Policy: pol, Period: period, Counts: RequestBudgetCounts{Providers: map[string]int64{}, Models: map[string]int64{"provA/modelX": 1}}}}
		d := sel.Select(overrideReq, st)
		assert.False(t, d.OverrideApplied)
	})
}

func quotaSnapshots() map[string]quota.Snapshot {
	limit := 100.0
	rem := 100.0
	snap := quota.Snapshot{ObservedAt: time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC), Windows: []quota.Window{{Remaining: &rem, Limit: &limit}}}
	return map[string]quota.Snapshot{"provA": snap, "provB": snap}
}

func healthSnapshots() map[string]quota.ProviderState {
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	return map[string]quota.ProviderState{
		"provA": {Provider: "provA", Health: quota.Healthy, ObservedAt: now},
		"provB": {Provider: "provB", Health: quota.Healthy, ObservedAt: now},
	}
}
