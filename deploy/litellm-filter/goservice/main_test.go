package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gazon1/quota-router/internal/deployment"
	"github.com/gazon1/quota-router/internal/routing"
	"github.com/gazon1/quota-router/internal/settings"
)

// fixture builds a state with one group of two deployments: one on a provider
// with quota, one on a provider without an observation.
func fixtureState() fixture {
	return fixture{
		Mode:                "normal",
		ProducerEpoch:       "fixture-1",
		Version:             1,
		ReserveFraction:     0.1,
		LowQuotaThreshold:   0.1,
		QuotaMaxAgeSeconds:  900,
		HealthMaxAgeSeconds: 900,
		Aliases: map[string]aliasFixture{
			"minimax/MiniMax-M2.7": {
				Capabilities: capabilitySet{Streaming: "supported", ToolCalling: "supported"},
				Tasks:        []string{"routine", "coding"},
			},
			"commandcode/glyph": {
				Capabilities: capabilitySet{Streaming: "supported"},
				Tasks:        []string{"routine"},
			},
		},
		Deployments: []deployment.Deployment{
			{Identity: "openai/MiniMax-M2.7", Alias: "minimax/MiniMax-M2.7"},
			{Identity: "openai/glyph", Alias: "commandcode/glyph"},
		},
		Providers: map[string]providerFixture{
			"minimax": {
				Quota: quotaFixture{Status: "observed", Windows: []windowFixture{
					{Name: "5h", Limit: floatPtr(100), Remaining: floatPtr(42)},
				}},
				Health: healthFixture{Status: "healthy"},
			},
			"commandcode": {Health: healthFixture{Status: "healthy"}},
		},
	}
}

func floatPtr(v float64) *float64 { return &v }

// filterForTest asks the oracle the question the plugin answers.
func filterForTest(cat settings.Catalogue, state routing.SelectState, deployments []deployment.Deployment, taskClass string) ([]string, map[string]routing.ReasonCode, error) {
	return deployment.Filter(cat, state, deployments, routing.RouteRequest{
		Version:      routing.RouteRequestVersionV1,
		SessionID:    "test",
		Capabilities: &routing.RequiredCapabilities{},
		TaskClass:    routing.TaskClass(taskClass),
	})
}

func TestOracleKeepsOnlyTheDeploymentWithQuota(t *testing.T) {
	state := fixtureState()
	cat, selectState, deployments, err := state.build()
	if err != nil {
		t.Fatal(err)
	}
	selected := selectDeployments(cat, selectState, deployments, []string{"openai/MiniMax-M2.7", "openai/glyph"})
	eligible, rejected, err := filterForTest(cat, selectState, selected, "routine")
	if err != nil {
		t.Fatal(err)
	}
	if len(eligible) != 1 || eligible[0] != "openai/MiniMax-M2.7" {
		t.Fatalf("eligible %v, want only the deployment with quota", eligible)
	}
	if rejected["openai/glyph"] != "quota_not_observed" {
		t.Fatalf("rejected %v, want quota_not_observed for the deployment without an observation", rejected)
	}
}

func TestSetStateRejectsARollbackAndAnUnknownMode(t *testing.T) {
	s := &service{lastVersion: map[string]int{}}
	post := func(body string) int {
		rec := httptest.NewRecorder()
		s.handleSetState(rec, httptest.NewRequest(http.MethodPost, "/__state", strings.NewReader(body)))
		return rec.Code
	}
	body := `{"mode":"normal","producer_epoch":"fixture-1","version":5}`
	if code := post(body); code != http.StatusOK {
		t.Fatalf("first state status %d: %s", code, body)
	}
	if code := post(body); code != http.StatusConflict {
		t.Fatalf("rollback status %d, want 409", code)
	}
	if code := post(`{"mode":"broken","producer_epoch":"fixture-1","version":6}`); code != http.StatusBadRequest {
		t.Fatalf("unknown mode status %d, want 400", code)
	}
}

func TestStaleObservationIsNotEligible(t *testing.T) {
	state := fixtureState()
	old := time.Now().UTC().Add(-2 * time.Hour)
	provider := state.Providers["minimax"]
	provider.Quota.ObservedAt = &old
	state.Providers["minimax"] = provider
	cat, selectState, deployments, err := state.build()
	if err != nil {
		t.Fatal(err)
	}
	selected := selectDeployments(cat, selectState, deployments, []string{"openai/MiniMax-M2.7"})
	eligible, rejected, err := filterForTest(cat, selectState, selected, "routine")
	if err != nil {
		t.Fatal(err)
	}
	if len(eligible) != 0 || rejected["openai/MiniMax-M2.7"] != "quota_unknown" {
		t.Fatalf("a stale observation was served: eligible %v, rejected %v", eligible, rejected)
	}
}
