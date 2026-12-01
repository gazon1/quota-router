package routing

import (
	"testing"
	"time"

	"github.com/gazon1/quota-router/internal/quota"
	"github.com/gazon1/quota-router/internal/settings"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// unknownQuotaState is a provider whose subscription quota cannot be
// established: the Command Code case, where no documented quota API exists.
func unknownQuotaState(now time.Time) quota.Snapshot {
	return quota.Failed("commandcode", "test", now, quota.UnsupportedNoQuotaAPI)
}

// optInCatalogue is the shipped catalogue with the Command Code quota unknown
// and MiniMax quota available.
func optInCatalogue() settings.Catalogue {
	cfg := testConfig()
	cfg.ModelAliases = map[string]settings.Model{
		"cc-coding": {
			Model:   "commandcode/stealth/glyph-cluster:free",
			Enabled: boolPtr(true),
			Capabilities: settings.Capabilities{
				Streaming:   settings.CapabilitySupported,
				ToolCalling: settings.CapabilitySupported,
			},
			Tasks: []string{"coding"},
		},
		"cc-other": {
			Model:   "commandcode/recursive/flint-v1.0:free",
			Enabled: boolPtr(true),
			Capabilities: settings.Capabilities{
				Streaming:   settings.CapabilitySupported,
				ToolCalling: settings.CapabilitySupported,
			},
			Tasks: []string{"coding"},
		},
		"mm-general": {
			Model:   "minimax/MiniMax-M2.7",
			Enabled: boolPtr(true),
			Capabilities: settings.Capabilities{
				Streaming:   settings.CapabilitySupported,
				ToolCalling: settings.CapabilitySupported,
			},
			Tasks: []string{"coding"},
		},
	}
	cfg.Routing.Providers = map[string]settings.ProviderRouting{
		"commandcode": {Priority: 1, Models: map[string]int{"cc-coding": 1, "cc-other": 2}},
		"minimax":     {Priority: 2, Models: map[string]int{"mm-general": 1}},
	}
	return cfg
}

// unknownQuotaState is the runtime state of that catalogue: Command Code quota
// unknown, MiniMax quota available, both providers healthy.
func optInState(now time.Time) SelectState {
	return SelectState{
		Now:          now,
		QuotaMaxAge:  time.Hour,
		HealthMaxAge: time.Hour,
		Quota: map[string]quota.Snapshot{
			"commandcode": unknownQuotaState(now),
			"minimax":     availableQuota(now, "minimax")["minimax"],
		},
		Health: healthyProviders(now, "commandcode", "minimax"),
	}
}

func TestUnknownQuotaIsIneligibleByDefault(t *testing.T) {
	cfg := optInCatalogue()
	s := Selector{Catalogue: cfg, Mode: settings.RoutingModeActive}

	d := s.Select(baseRequest(), optInState(selNow))

	require.Empty(t, d.UnknownQuotaOptInCode)
	for _, r := range d.Rejected {
		if r.Alias == "cc-coding" {
			assert.Equal(t, ReasonQuotaUnknown, r.Code)
		}
	}
	assert.NotEqual(t, "cc-coding", d.SelectedAlias)
}

func TestUnknownQuotaOptInMakesTheProviderEligible(t *testing.T) {
	cfg := optInCatalogue()
	cfg.Routing.UnknownQuotaOptIn = []string{"commandcode"}
	s := Selector{Catalogue: cfg, Mode: settings.RoutingModeActive}

	d := s.Select(baseRequest(), optInState(selNow))

	require.Equal(t, "cc-coding", d.SelectedAlias)
	assert.Equal(t, ReasonQuotaUnknownOptIn, d.UnknownQuotaOptInCode)
	assert.Contains(t, d.UnknownQuotaOptInReason, "commandcode/stealth/glyph-cluster:free")
	assert.Contains(t, d.Reasons, d.UnknownQuotaOptInReason)

	// The quota state stays UNKNOWN: the opt-in does not invent a quota.
	for _, c := range d.Candidates {
		if c.Alias == "cc-coding" {
			assert.Equal(t, string(quota.QuotaUnknown), c.QuotaState)
			assert.Equal(t, string(quota.UnsupportedNoQuotaAPI), c.QuotaUnknownReason)
		}
	}
}

func TestUnknownQuotaOptInCanNameOneModel(t *testing.T) {
	cfg := optInCatalogue()
	cfg.Routing.UnknownQuotaOptIn = []string{"commandcode/stealth/glyph-cluster:free"}
	s := Selector{Catalogue: cfg, Mode: settings.RoutingModeActive}

	d := s.Select(baseRequest(), optInState(selNow))

	require.Equal(t, "cc-coding", d.SelectedAlias)
	assert.Equal(t, ReasonQuotaUnknownOptIn, d.UnknownQuotaOptInCode)
	// The other model of the same provider is not covered by the opt-in.
	for _, r := range d.Rejected {
		if r.Alias == "cc-other" {
			assert.Equal(t, ReasonQuotaUnknown, r.Code)
		}
	}
}

func TestUnknownQuotaOptInDoesNotOverrideOtherHardConstraints(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*settings.Catalogue, *SelectState)
		req    RouteRequest
		alias  string
		code   ReasonCode
	}{
		{
			name: "disabled model",
			mutate: func(cfg *settings.Catalogue, _ *SelectState) {
				cfg.ModelAliases["cc-coding"] = settings.Model{
					Model:   "commandcode/stealth/glyph-cluster:free",
					Enabled: boolPtr(false),
				}
			},
			alias: "cc-coding",
			code:  ReasonModelDisabled,
		},
		{
			name: "missing capability",
			req: RouteRequest{Version: RouteRequestVersionV1, SessionID: "s1",
				Capabilities: &RequiredCapabilities{ToolCalling: true}},
			mutate: func(cfg *settings.Catalogue, _ *SelectState) {
				m := cfg.ModelAliases["cc-coding"]
				m.Capabilities.ToolCalling = settings.CapabilityUnsupported
				cfg.ModelAliases["cc-coding"] = m
			},
			alias: "cc-coding",
			code:  ReasonCapabilityMismatch,
		},
		{
			name: "unhealthy provider",
			mutate: func(_ *settings.Catalogue, st *SelectState) {
				st.Health["commandcode"] = quota.NewProviderState("commandcode", quota.Unavailable, quota.ReasonServerError, selNow)
			},
			alias: "cc-coding",
			code:  ReasonProviderUnavailable,
		},
		{
			name: "provider cooldown",
			mutate: func(_ *settings.Catalogue, st *SelectState) {
				h := st.Health["commandcode"]
				h.CooldownUntil = selNow.Add(time.Hour)
				st.Health["commandcode"] = h
			},
			alias: "cc-coding",
			code:  ReasonProviderCooldown,
		},
		{
			name: "unavailable window",
			mutate: func(cfg *settings.Catalogue, _ *SelectState) {
				m := cfg.ModelAliases["cc-coding"]
				m.Unavailable = &settings.Unavailable{
					Timezone: "UTC",
					Windows:  []settings.UnavailableWindow{{Days: []string{"friday"}, Start: "00:00", End: "23:59"}},
				}
				cfg.ModelAliases["cc-coding"] = m
			},
			alias: "cc-coding",
			code:  ReasonModelUnavailableWindow,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := optInCatalogue()
			cfg.Routing.UnknownQuotaOptIn = []string{"commandcode"}
			state := optInState(selNow)
			tc.mutate(&cfg, &state)
			s := Selector{Catalogue: cfg, Mode: settings.RoutingModeActive}

			req := tc.req
			if req.SessionID == "" {
				req = baseRequest()
			}
			d := s.Select(req, state)

			// The opt-in does not rescue the candidate: it is rejected by the
			// constraint it violates, whatever else the decision selected.
			assert.NotEqual(t, tc.alias, d.SelectedAlias)
			for _, r := range d.Rejected {
				if r.Alias == tc.alias {
					assert.Equal(t, tc.code, r.Code)
				}
			}
		})
	}
}

func TestUnknownQuotaOptInDoesNotRescueExhaustedQuota(t *testing.T) {
	cfg := optInCatalogue()
	cfg.Routing.UnknownQuotaOptIn = []string{"commandcode"}
	state := optInState(selNow)
	limit, rem, used := 100.0, 0.0, 100.0
	state.Quota["commandcode"] = quota.Observed("commandcode", "test", selNow,
		[]quota.Window{{Name: "5h", Limit: &limit, Remaining: &rem, Used: &used, ResetsAt: selNow.Add(time.Hour)}}, 0.1)
	s := Selector{Catalogue: cfg, Mode: settings.RoutingModeActive}

	d := s.Select(baseRequest(), state)

	assert.NotEqual(t, "cc-coding", d.SelectedAlias)
	for _, r := range d.Rejected {
		if r.Alias == "cc-coding" {
			assert.Equal(t, ReasonQuotaExhausted, r.Code)
		}
	}
}

func TestUnknownQuotaOverrideNeedsTheSameOptIn(t *testing.T) {
	cfg := optInCatalogue()
	s := Selector{Catalogue: cfg, Mode: settings.RoutingModeManual}

	// Without the opt-in the override is refused by the quota stage: there is
	// no hidden bypass for an explicit route.
	req := baseRequest()
	req.Override = &ManualOverride{ModelAlias: "cc-coding"}
	d := s.Select(req, optInState(selNow))

	require.Empty(t, d.SelectedAlias)
	assert.True(t, d.OverrideRejected)
	assert.Equal(t, ReasonQuotaUnknown, d.OverrideReasonCode)

	// With the opt-in the same explicit route is honoured.
	cfg.Routing.UnknownQuotaOptIn = []string{"commandcode"}
	s = Selector{Catalogue: cfg, Mode: settings.RoutingModeManual}
	d = s.Select(req, optInState(selNow))

	require.Equal(t, "cc-coding", d.SelectedAlias)
	assert.True(t, d.OverrideApplied)
	assert.Equal(t, ReasonQuotaUnknownOptIn, d.UnknownQuotaOptInCode)
}

// The opt-in accepts one situation only: a provider that documents no quota
// source at all. Every other unknown quota is a missing measurement, and a
// missing measurement is never an accepted one.
func TestUnknownQuotaOptInCoversOnlyTheUnsupportedQuota(t *testing.T) {
	cases := []struct {
		name    string
		snap    quota.Snapshot
		reason  quota.UnknownReason
		allowed bool
	}{
		{
			name:    "unsupported quota api",
			snap:    quota.Failed("commandcode", "test", selNow, quota.UnsupportedNoQuotaAPI),
			reason:  quota.UnsupportedNoQuotaAPI,
			allowed: true,
		},
		{
			name:   "stale observation",
			snap:   quota.Failed("commandcode", "test", selNow.Add(-3*time.Hour), quota.StaleObservation),
			reason: quota.StaleObservation,
		},
		{
			name:   "transient fetch failure",
			snap:   quota.Failed("commandcode", "test", selNow, quota.TransientFetchFailure),
			reason: quota.TransientFetchFailure,
		},
		{
			name:   "authentication failure",
			snap:   quota.Failed("commandcode", "test", selNow, quota.AuthFailure),
			reason: quota.AuthFailure,
		},
		{
			name:   "malformed response",
			snap:   quota.Failed("commandcode", "test", selNow, quota.MalformedResponse),
			reason: quota.MalformedResponse,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := optInCatalogue()
			cfg.Routing.UnknownQuotaOptIn = []string{"commandcode"}
			state := optInState(selNow)
			state.Quota["commandcode"] = tc.snap
			s := Selector{Catalogue: cfg, Mode: settings.RoutingModeActive}

			d := s.Select(baseRequest(), state)

			if tc.allowed {
				require.Equal(t, "cc-coding", d.SelectedAlias)
				assert.Equal(t, ReasonQuotaUnknownOptIn, d.UnknownQuotaOptInCode)
			} else {
				assert.NotEqual(t, "cc-coding", d.SelectedAlias)
				assert.Empty(t, d.UnknownQuotaOptInCode)
				for _, r := range d.Rejected {
					if r.Alias == "cc-coding" {
						assert.Equal(t, ReasonQuotaUnknown, r.Code)
					}
				}
			}
			// The quota state stays UNKNOWN either way: the opt-in never
			// invents a quota.
			for _, c := range d.Candidates {
				if c.Alias == "cc-coding" {
					assert.Equal(t, string(quota.QuotaUnknown), c.QuotaState)
					assert.Equal(t, string(tc.reason), c.QuotaUnknownReason)
				}
			}
		})
	}
}

// A provider nobody observed is not a provider with an unsupported quota: the
// opt-in cannot carry a measurement that was never made.
func TestUnknownQuotaOptInDoesNotCoverAProviderNobodyObserved(t *testing.T) {
	cfg := optInCatalogue()
	cfg.Routing.UnknownQuotaOptIn = []string{"commandcode"}
	state := optInState(selNow)
	delete(state.Quota, "commandcode")
	s := Selector{Catalogue: cfg, Mode: settings.RoutingModeActive}

	d := s.Select(baseRequest(), state)

	assert.NotEqual(t, "cc-coding", d.SelectedAlias)
	assert.Empty(t, d.UnknownQuotaOptInCode)
	for _, r := range d.Rejected {
		if r.Alias == "cc-coding" {
			assert.Equal(t, ReasonQuotaNotObserved, r.Code)
		}
	}
}

// The explicit route follows the same rule: an override of a provider whose
// quota was merely not established is refused, not honoured.
func TestUnknownQuotaOverrideIsRefusedForATransientQuota(t *testing.T) {
	cfg := optInCatalogue()
	cfg.Routing.UnknownQuotaOptIn = []string{"commandcode"}
	state := optInState(selNow)
	state.Quota["commandcode"] = quota.Failed("commandcode", "test", selNow, quota.TransientFetchFailure)
	s := Selector{Catalogue: cfg, Mode: settings.RoutingModeManual}

	req := baseRequest()
	req.Override = &ManualOverride{ModelAlias: "cc-coding"}
	d := s.Select(req, state)

	require.Empty(t, d.SelectedAlias)
	assert.True(t, d.OverrideRejected)
	assert.Equal(t, ReasonQuotaUnknown, d.OverrideReasonCode)
	assert.Empty(t, d.UnknownQuotaOptInCode)
}

// The session affinity holds its route through a transient exclusion, but the
// opt-in is not what carries it: a quota that was merely not established is
// never accepted by the opt-in, in the affinity path either.
func TestUnknownQuotaOptInDoesNotCarryAnAffinityRoute(t *testing.T) {
	cfg := optInCatalogue()
	cfg.Routing.UnknownQuotaOptIn = []string{"commandcode"}
	state := optInState(selNow)
	state.Quota["commandcode"] = quota.Failed("commandcode", "test", selNow, quota.TransientFetchFailure)
	req := baseRequest()
	state.Affinity = &Affinity{SessionID: req.SessionID, Alias: "cc-coding", ExpiresAt: selNow.Add(time.Hour)}
	s := Selector{Catalogue: cfg, Mode: settings.RoutingModeActive}

	d := s.Select(req, state)

	assert.Empty(t, d.UnknownQuotaOptInCode)
	for _, c := range d.Candidates {
		if c.Alias == "cc-coding" {
			assert.Equal(t, string(quota.QuotaUnknown), c.QuotaState)
			assert.Equal(t, string(quota.TransientFetchFailure), c.QuotaUnknownReason)
		}
	}
}

// A provider-side 429 is a rate-limit signal, not a quota reading: the health
// state says so, and the opt-in does not turn it into a quota fact.
func TestUnknownQuotaOptInDoesNotHideARateLimit(t *testing.T) {
	cfg := optInCatalogue()
	cfg.Routing.UnknownQuotaOptIn = []string{"commandcode"}
	state := optInState(selNow)
	state.Quota["commandcode"] = quota.Failed("commandcode", "test", selNow, quota.TransientFetchFailure)
	state.Health["commandcode"] = quota.NewProviderState("commandcode", quota.Degraded, quota.ReasonRateLimited, selNow)
	s := Selector{Catalogue: cfg, Mode: settings.RoutingModeActive}

	d := s.Select(baseRequest(), state)

	for _, c := range d.Candidates {
		if c.Alias == "cc-coding" {
			assert.Equal(t, string(quota.Degraded), c.HealthState)
			assert.Equal(t, string(quota.ReasonRateLimited), c.HealthReason)
			assert.Equal(t, string(quota.QuotaUnknown), c.QuotaState)
		}
	}
}

func TestUnknownQuotaOptInChangesTheDecisionID(t *testing.T) {
	cfg := optInCatalogue()
	s := Selector{Catalogue: cfg, Mode: settings.RoutingModeActive}
	without := s.Select(baseRequest(), optInState(selNow))

	cfg.Routing.UnknownQuotaOptIn = []string{"commandcode"}
	s = Selector{Catalogue: cfg, Mode: settings.RoutingModeActive}
	with := s.Select(baseRequest(), optInState(selNow))

	assert.NotEqual(t, without.DecisionID, with.DecisionID)
}
