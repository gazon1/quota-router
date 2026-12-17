package discovery

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/gazon1/quota-router/internal/settings"
	"github.com/gazon1/quota-router/internal/store"
)

// observedStore is the store of the controller on disk: the observed
// catalogue is read back from it, so the test sees what a restart would
// publish.
func observedStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(store.Config{Path: filepath.Join(t.TempDir(), "controller.db")}, slog.Default())
	if err != nil {
		t.Fatalf("open the store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate the store: %v", err)
	}
	return st
}

// operatorCatalogue is the catalogue of an operator: one enabled model, one
// disabled model and one model the operator never mentioned.
func operatorCatalogue() settings.Catalogue {
	disabled := false
	return settings.Catalogue{
		ModelAliases: map[string]settings.Model{
			"fast":      {Model: "p/fast"},
			"retired":   {Model: "p/retired", Enabled: &disabled},
			"elsewhere": {Model: "q/fast"},
		},
	}
}

// listingOf serves one listing of the models it is given. The listing is
// mutable: a test changes it between refreshes.
func listingOf(t *testing.T, models *[]string) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		items := make([]map[string]any, 0, len(*models))
		for _, id := range *models {
			items = append(items, map[string]any{"id": id})
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": items})
	}))
	t.Cleanup(server.Close)
	return server
}

// observedOf returns the observed entry of one model of the published
// snapshot.
func observedOf(t *testing.T, snapshot Snapshot, provider, model string) ObservedModel {
	t.Helper()
	for _, status := range snapshot.Providers {
		if status.Provider != provider {
			continue
		}
		for _, entry := range status.Observed {
			if entry.ModelID == model {
				return entry
			}
		}
	}
	t.Fatalf("no observed entry of %s/%s in %+v", provider, model, snapshot)
	return ObservedModel{}
}

// providerOf returns the status of one provider of the published snapshot.
func providerOf(t *testing.T, snapshot Snapshot, provider string) ProviderStatus {
	t.Helper()
	for _, status := range snapshot.Providers {
		if status.Provider == provider {
			return status
		}
	}
	t.Fatalf("no status of %s in %+v", provider, snapshot)
	return ProviderStatus{}
}

// A refresh writes the observation and nothing else: the operator's policy
// is read, never written, and the entitlement of the account is reported
// beside the observation.
func TestARefreshWritesTheObservationAndNothingElse(t *testing.T) {
	st := observedStore(t)
	listing := []string{"fast", "retired", "unknown-to-the-operator"}
	server := listingOf(t, &listing)
	service := NewService(st, nil, operatorCatalogue(), Options{}, []Target{
		{Provider: "p", Fetcher: fetcher(server)},
	})

	if err := service.Refresh(context.Background(), Target{Provider: "p", Fetcher: fetcher(server)}); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	snapshot := service.Status()

	enabled := observedOf(t, snapshot, "p", "fast")
	if !enabled.OperatorEnabled {
		t.Errorf("the operator enabled the model: operator_enabled = false")
	}
	if enabled.Entitlement != settings.EntitlementUnknown {
		t.Errorf("a listing establishes nothing about the entitlement: entitlement = %q", enabled.Entitlement)
	}

	disabled := observedOf(t, snapshot, "p", "retired")
	if disabled.OperatorEnabled {
		t.Errorf("the operator disabled the model: operator_enabled = true")
	}
	if disabled.CatalogueEligible {
		t.Errorf("a disabled model is not eligible: eligible = true")
	}

	discovered := observedOf(t, snapshot, "p", "unknown-to-the-operator")
	if discovered.OperatorEnabled {
		t.Errorf("a model the operator never mentioned is not enabled: operator_enabled = true")
	}
	if discovered.CatalogueEligible {
		t.Errorf("a discovered model is not a routing candidate: eligible = true")
	}
	if discovered.Reason == "" {
		t.Errorf("a model that is not eligible says why")
	}
}

// An unknown entitlement is never a confirmation of the permission of the
// account: it is the honest state of a fact nobody established (issue
// #262). The model keeps its place in the policy of the operator, because an
// unknown permission is not a prohibition, and the report says in its own
// field that the permission was not confirmed.
func TestAnUnknownEntitlementIsNotConfirmed(t *testing.T) {
	st := observedStore(t)
	listing := []string{"fast"}
	server := listingOf(t, &listing)
	service := NewService(st, nil, operatorCatalogue(), Options{}, []Target{
		{Provider: "p", Fetcher: fetcher(server)},
	})
	target := Target{Provider: "p", Fetcher: fetcher(server)}
	if err := service.Refresh(context.Background(), target); err != nil {
		t.Fatalf("refresh: %v", err)
	}

	entry := observedOf(t, service.Status(), "p", "fast")
	if !entry.OperatorEnabled {
		t.Fatalf("the operator enabled the model: operator_enabled = false")
	}
	if entry.Entitlement != settings.EntitlementUnknown {
		t.Fatalf("entitlement = %q, want unknown", entry.Entitlement)
	}
	if entry.EntitlementConfirmed {
		t.Errorf("an unknown entitlement confirms nothing: entitlement_confirmed = true")
	}
	if !entry.CatalogueEligible {
		t.Errorf("an unknown permission does not forbid the model: catalogue_eligible = false")
	}
	if entry.Reason == "" {
		t.Errorf("a model whose permission was not confirmed says why")
	}
}

// A granted entitlement and an enabled model make the model eligible: the
// two sources that decide it are the operator's policy and the permission of
// the account.
func TestAGrantedEntitlementMakesAnEnabledModelEligible(t *testing.T) {
	st := observedStore(t)
	cat := operatorCatalogue()
	cat.Entitlements = map[string]map[string]settings.Entitlement{
		"p": {"fast": settings.EntitlementGranted},
	}
	listing := []string{"fast"}
	server := listingOf(t, &listing)
	service := NewService(st, nil, cat, Options{}, []Target{
		{Provider: "p", Fetcher: fetcher(server)},
	})
	target := Target{Provider: "p", Fetcher: fetcher(server)}
	if err := service.Refresh(context.Background(), target); err != nil {
		t.Fatalf("refresh: %v", err)
	}

	entry := observedOf(t, service.Status(), "p", "fast")
	if !entry.CatalogueEligible {
		t.Errorf("an enabled model with a granted entitlement is eligible: eligible = false, reason = %q", entry.Reason)
	}
	if !entry.EntitlementConfirmed {
		t.Errorf("a granted entitlement confirms the permission of the account: entitlement_confirmed = false")
	}
	if entry.Reason != "" {
		t.Errorf("an eligible model says nothing against it: reason = %q", entry.Reason)
	}
}

// A model the provider lists and the operator never put in the catalogue is
// a candidate for the operator and nothing else: it is not eligible in the
// catalogue, and the catalogue of the operator is the policy that decides
// whether it is ever routed to.
func TestAModelTheOperatorNeverDeclaredIsOnlyACandidateForTheOperator(t *testing.T) {
	st := observedStore(t)
	cat := operatorCatalogue()
	cat.Entitlements = map[string]map[string]settings.Entitlement{
		"p": {"fast": settings.EntitlementGranted},
	}
	listing := []string{"fast", "brand-new"}
	server := listingOf(t, &listing)
	service := NewService(st, nil, cat, Options{}, []Target{
		{Provider: "p", Fetcher: fetcher(server)},
	})
	target := Target{Provider: "p", Fetcher: fetcher(server)}
	if err := service.Refresh(context.Background(), target); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	snapshot := service.Status()

	entry := observedOf(t, snapshot, "p", "brand-new")
	if entry.OperatorEnabled {
		t.Errorf("the operator never declared the model: operator_enabled = true")
	}
	if entry.CatalogueEligible {
		t.Errorf("a model the operator never declared is not eligible: catalogue_eligible = true")
	}
	if entry.Reason != "not in the operator's catalogue" {
		t.Errorf("reason = %q, want the reason of a model the operator never declared", entry.Reason)
	}
	// The model is a candidate for the operator: an operator may put it in
	// the catalogue, and the routing asks the operator's catalogue and not
	// this report.
	status := providerOf(t, snapshot, "p")
	found := false
	for _, candidate := range status.Candidates {
		if candidate == "brand-new" {
			found = true
		}
	}
	if !found {
		t.Errorf("the discovered model is not among the candidates of the operator: %v", status.Candidates)
	}
}

// The reasons of an ineligible model are told apart: the operator disabled
// it, the operator never mentioned it, the permission of the account is
// unknown, or the permission of the account is denied.
func TestTheReasonsOfAnIneligibleModelAreToldApart(t *testing.T) {
	st := observedStore(t)
	cat := operatorCatalogue()
	cat.Entitlements = map[string]map[string]settings.Entitlement{
		"p": {
			"fast":    settings.EntitlementDenied,
			"retired": settings.EntitlementGranted,
		},
	}
	listing := []string{"fast", "retired", "unknown-to-the-operator"}
	server := listingOf(t, &listing)
	service := NewService(st, nil, cat, Options{}, []Target{
		{Provider: "p", Fetcher: fetcher(server)},
	})
	target := Target{Provider: "p", Fetcher: fetcher(server)}
	if err := service.Refresh(context.Background(), target); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	snapshot := service.Status()

	denied := observedOf(t, snapshot, "p", "fast")
	if denied.CatalogueEligible {
		t.Errorf("a denied entitlement keeps the model out: eligible = true")
	}
	if denied.Reason == "" {
		t.Errorf("a denied model says why")
	}

	disabled := observedOf(t, snapshot, "p", "retired")
	if disabled.CatalogueEligible {
		t.Errorf("a disabled model is not eligible: eligible = true")
	}
	if disabled.Reason == "" {
		t.Errorf("a disabled model says why")
	}
	if disabled.Reason == denied.Reason {
		t.Errorf("a disabled model and a denied model share the reason %q", disabled.Reason)
	}

	unknown := observedOf(t, snapshot, "p", "unknown-to-the-operator")
	if unknown.CatalogueEligible {
		t.Errorf("a model the operator never mentioned is not eligible: eligible = true")
	}
	if unknown.Reason == "" {
		t.Errorf("a model the operator never mentioned says why")
	}
	if unknown.Reason == denied.Reason || unknown.Reason == disabled.Reason {
		t.Errorf("the reasons of the three cases are not told apart: %q", unknown.Reason)
	}
}

// A model the operator disabled stays ineligible even when the account may
// use it: the operator's policy and the permission of the account are two
// different things, and both of them are needed.
func TestADisabledModelIsNotEligibleEvenWithAGrantedEntitlement(t *testing.T) {
	st := observedStore(t)
	cat := operatorCatalogue()
	cat.Entitlements = map[string]map[string]settings.Entitlement{
		"p": {"retired": settings.EntitlementGranted},
	}
	listing := []string{"retired"}
	server := listingOf(t, &listing)
	service := NewService(st, nil, cat, Options{}, []Target{
		{Provider: "p", Fetcher: fetcher(server)},
	})
	target := Target{Provider: "p", Fetcher: fetcher(server)}
	if err := service.Refresh(context.Background(), target); err != nil {
		t.Fatalf("refresh: %v", err)
	}

	entry := observedOf(t, service.Status(), "p", "retired")
	if entry.CatalogueEligible {
		t.Errorf("the operator disabled the model: eligible = true")
	}
	if entry.OperatorEnabled {
		t.Errorf("the operator disabled the model: operator_enabled = true")
	}
}

// A denied entitlement keeps an enabled model out of the routing, and an
// unknown entitlement grants nothing.
func TestTheEntitlementOfTheAccountIsNotTheOperatorsEnablement(t *testing.T) {
	st := observedStore(t)
	cat := operatorCatalogue()
	cat.Entitlements = map[string]map[string]settings.Entitlement{
		"p": {"fast": settings.EntitlementDenied},
	}
	listing := []string{"fast"}
	server := listingOf(t, &listing)
	service := NewService(st, nil, cat, Options{}, []Target{
		{Provider: "p", Fetcher: fetcher(server)},
	})
	if err := service.Refresh(context.Background(), Target{Provider: "p", Fetcher: fetcher(server)}); err != nil {
		t.Fatalf("refresh: %v", err)
	}

	entry := observedOf(t, service.Status(), "p", "fast")
	if !entry.OperatorEnabled {
		t.Errorf("the operator enabled the model: operator_enabled = false")
	}
	if entry.CatalogueEligible {
		t.Errorf("a denied entitlement keeps the model out: eligible = true")
	}
	if entry.Entitlement != settings.EntitlementDenied {
		t.Errorf("entitlement = %q, want denied", entry.Entitlement)
	}
}

// The operator's policy survives a refresh, a failed refresh, the
// disappearance of a model and a restart of the controller: the discovery
// never writes it.
func TestTheOperatorPolicySurvivesEveryRefresh(t *testing.T) {
	st := observedStore(t)
	cat := operatorCatalogue()
	models := []string{"fast", "retired"}
	server := listingOf(t, &models)
	service := NewService(st, nil, cat, Options{MissingGrace: time.Hour}, []Target{
		{Provider: "p", Fetcher: fetcher(server)},
	})
	target := Target{Provider: "p", Fetcher: fetcher(server)}
	if err := service.Refresh(context.Background(), target); err != nil {
		t.Fatalf("refresh: %v", err)
	}

	// The model disappears from the listing. The observation marks it
	// absent, and the operator's entry stays where it is.
	models = []string{"fast"}
	if err := service.Refresh(context.Background(), target); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	absent := observedOf(t, service.Status(), "p", "retired")
	if !absent.Absent {
		t.Errorf("the model is absent from the listing: absent = false")
	}
	if absent.OperatorEnabled {
		t.Errorf("the operator disabled the model: operator_enabled = true")
	}

	// A restart publishes the same observation.
	restarted := NewService(st, nil, cat, Options{MissingGrace: time.Hour}, nil)
	if err := restarted.Restore(context.Background()); err != nil {
		t.Fatalf("restore: %v", err)
	}
	restored := observedOf(t, restarted.Status(), "p", "retired")
	if !restored.Absent {
		t.Errorf("the absence survives the restart: absent = false")
	}
	if restored.OperatorEnabled {
		t.Errorf("the operator's policy survives the restart: operator_enabled = true")
	}
}

// The reader of a snapshot sees either the previous complete snapshot or the
// next one: a refresh never publishes a half-written catalogue.
func TestTheObservedCatalogueIsPublishedAsAWhole(t *testing.T) {
	st := observedStore(t)
	listing := []string{"fast", "retired"}
	server := listingOf(t, &listing)
	service := NewService(st, nil, operatorCatalogue(), Options{}, []Target{
		{Provider: "p", Fetcher: fetcher(server)},
	})
	target := Target{Provider: "p", Fetcher: fetcher(server)}
	if err := service.Refresh(context.Background(), target); err != nil {
		t.Fatalf("refresh: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				snapshot := service.Status()
				for _, status := range snapshot.Providers {
					if status.Provider != "p" {
						continue
					}
					if len(status.Observed) == 0 {
						t.Errorf("the reader saw a snapshot without the observed catalogue")
						return
					}
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 5; j++ {
			if err := service.Refresh(context.Background(), target); err != nil {
				t.Errorf("refresh: %v", err)
				return
			}
		}
	}()
	wg.Wait()
}

// The absence of a model survives a restart of the controller.
//
// The record of an absent model stays in the observed catalogue, because it
// is the history of the observation. It is not part of the last listing of
// the provider, though: the provider stopped naming the model, and a restart
// that put it back into the listing would report a model the provider does
// not list any more. The restart therefore publishes the model as missing,
// not as confirmed.
func TestTheAbsenceOfAModelSurvivesARestart(t *testing.T) {
	st := observedStore(t)
	cat := operatorCatalogue()
	cat.Entitlements = map[string]map[string]settings.Entitlement{
		"p": {"fast": settings.EntitlementGranted},
	}
	models := []string{"fast"}
	server := listingOf(t, &models)
	service := NewService(st, nil, cat, Options{MissingGrace: time.Hour}, []Target{
		{Provider: "p", Fetcher: fetcher(server)},
	})
	target := Target{Provider: "p", Fetcher: fetcher(server)}
	if err := service.Refresh(context.Background(), target); err != nil {
		t.Fatalf("refresh: %v", err)
	}

	// The provider stops naming the model and names another one instead: an
	// empty listing is refused by the discovery, and a model that vanishes
	// from a listing of other models is the case the grace is about.
	models = []string{"other"}
	if err := service.Refresh(context.Background(), target); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	absent := observedOf(t, service.Status(), "p", "fast")
	if !absent.Absent {
		t.Fatalf("the provider no longer lists the model: absent = false")
	}
	if absent.Reason == "" {
		t.Errorf("a model the provider no longer lists says why")
	}

	// The controller restarts before the grace of the absence passes.
	restarted := NewService(st, nil, cat, Options{MissingGrace: time.Hour}, nil)
	if err := restarted.Restore(context.Background()); err != nil {
		t.Fatalf("restore: %v", err)
	}
	snapshot := restarted.Status()
	status := providerOf(t, snapshot, "p")
	if contains(status.Models, "fast") {
		t.Errorf("the restart put an absent model back into the listing of the provider: models = %v", status.Models)
	}
	if contains(status.Confirmed, "fast") {
		t.Errorf("the restart confirmed a model the provider no longer lists: confirmed = %v", status.Confirmed)
	}
	if !contains(status.Missing, "fast") {
		t.Errorf("the model the provider no longer lists is missing: missing = %v", status.Missing)
	}
	// The record of the observation is kept: the absence is a fact of the
	// persisted observation, not of the process.
	restored := observedOf(t, snapshot, "p", "fast")
	if !restored.Absent {
		t.Errorf("the absence survives the restart: absent = false")
	}
	if restored.AbsentSince == nil {
		t.Errorf("the absence keeps the moment it happened: absent_since = none")
	}
	if !restored.OperatorEnabled {
		t.Errorf("the operator's policy survives the restart: operator_enabled = false")
	}

	// The model comes back: the absence is over, and the model is part of
	// the listing of the provider again.
	models = []string{"fast", "other"}
	if err := restarted.Refresh(context.Background(), target); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	snapshot = restarted.Status()
	back := observedOf(t, snapshot, "p", "fast")
	if back.Absent {
		t.Errorf("the return of the model ends the absence: absent = true")
	}
	if !contains(providerOf(t, snapshot, "p").Models, "fast") {
		t.Errorf("the returned model is part of the listing again: models = %v", providerOf(t, snapshot, "p").Models)
	}
	if !contains(providerOf(t, snapshot, "p").Confirmed, "fast") {
		t.Errorf("the returned model is confirmed again: confirmed = %v", providerOf(t, snapshot, "p").Confirmed)
	}
}

// contains reports whether a list of names holds one of them.
func contains(names []string, name string) bool {
	for _, n := range names {
		if n == name {
			return true
		}
	}
	return false
}

// A stale observation says nothing about the model now, and the report says
// so: the observation is reported as stale and the reason names it. The
// policy of the operator is not touched by the freshness of an observation.
func TestAStaleObservationIsReportedAsStale(t *testing.T) {
	st := observedStore(t)
	cat := operatorCatalogue()
	cat.Entitlements = map[string]map[string]settings.Entitlement{
		"p": {"fast": settings.EntitlementGranted},
	}
	models := []string{"fast"}
	server := listingOf(t, &models)
	service := NewService(st, nil, cat, Options{StaleAfter: time.Hour}, nil)
	base := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	service.now = func() time.Time { return base }
	if err := service.Refresh(context.Background(), Target{Provider: "p", Fetcher: fetcher(server)}); err != nil {
		t.Fatalf("refresh: %v", err)
	}

	// The clock moves past the freshness bound and the controller reads the
	// catalogue again.
	service.now = func() time.Time { return base.Add(2 * time.Hour) }
	if err := service.Restore(context.Background()); err != nil {
		t.Fatalf("restore: %v", err)
	}
	entry := observedOf(t, service.Status(), "p", "fast")
	if !entry.Stale {
		t.Fatalf("the observation is older than the freshness bound: stale = false")
	}
	if entry.Reason == "" {
		t.Errorf("a model with a stale observation says why")
	}
}

// The payload of the discovery names the eligibility of the catalogue and
// not the routing eligibility: a field called "eligible" would be read as
// the answer of the routing, and the routing has its own answer (issue
// #232).
func TestThePayloadNamesTheEligibilityOfTheCatalogue(t *testing.T) {
	st := observedStore(t)
	cat := operatorCatalogue()
	cat.Entitlements = map[string]map[string]settings.Entitlement{
		"p": {"fast": settings.EntitlementGranted},
	}
	models := []string{"fast"}
	server := listingOf(t, &models)
	service := NewService(st, nil, cat, Options{}, []Target{
		{Provider: "p", Fetcher: fetcher(server)},
	})
	if err := service.Refresh(context.Background(), Target{Provider: "p", Fetcher: fetcher(server)}); err != nil {
		t.Fatalf("refresh: %v", err)
	}

	raw, err := json.Marshal(service.Status())
	if err != nil {
		t.Fatalf("marshal the snapshot: %v", err)
	}
	var decoded struct {
		Providers []struct {
			Observed []map[string]any `json:"observed"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode the snapshot: %v", err)
	}
	if len(decoded.Providers) != 1 || len(decoded.Providers[0].Observed) != 1 {
		t.Fatalf("the payload holds no observed model: %s", raw)
	}
	entry := decoded.Providers[0].Observed[0]
	if _, ok := entry["eligible"]; ok {
		t.Errorf("the payload names an eligibility the discovery does not decide: %s", raw)
	}
	value, ok := entry["catalogue_eligible"]
	if !ok {
		t.Fatalf("the payload names no catalogue_eligible: %s", raw)
	}
	if value != true {
		t.Errorf("an enabled model with a granted entitlement is eligible in the catalogue: catalogue_eligible = %v", value)
	}
	if _, ok := entry["entitlement"]; !ok {
		t.Errorf("the payload names no entitlement: %s", raw)
	}
	if _, ok := entry["operator_enabled"]; !ok {
		t.Errorf("the payload names no operator_enabled: %s", raw)
	}
	// The two answers of the two questions are always in the payload, even
	// when they are false: a field that is missing and a field that is false
	// are two different answers of a client (issue #262).
	if _, ok := entry["entitlement_confirmed"]; !ok {
		t.Errorf("the payload names no entitlement_confirmed: %s", raw)
	}
}

// The payload names the two answers of the two questions even when they are
// false: a field that is missing and a field that is false are two different
// answers of a client, and a client that cannot tell them apart guesses
// (issue #262).
func TestThePayloadNamesTheTwoAnswersEvenWhenTheyAreFalse(t *testing.T) {
	st := observedStore(t)
	// The catalogue of the operator does not name the model and the
	// entitlement of the account was never declared: both answers are
	// false.
	cat := settings.Catalogue{}
	models := []string{"fast"}
	server := listingOf(t, &models)
	service := NewService(st, nil, cat, Options{}, []Target{
		{Provider: "p", Fetcher: fetcher(server)},
	})
	if err := service.Refresh(context.Background(), Target{Provider: "p", Fetcher: fetcher(server)}); err != nil {
		t.Fatalf("refresh: %v", err)
	}

	raw, err := json.Marshal(service.Status())
	if err != nil {
		t.Fatalf("marshal the snapshot: %v", err)
	}
	var decoded struct {
		Providers []struct {
			Observed []map[string]any `json:"observed"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode the snapshot: %v", err)
	}
	if len(decoded.Providers) != 1 || len(decoded.Providers[0].Observed) != 1 {
		t.Fatalf("the payload holds no observed model: %s", raw)
	}
	entry := decoded.Providers[0].Observed[0]
	if value, ok := entry["catalogue_eligible"]; !ok || value != false {
		t.Errorf("the payload names no catalogue_eligible of false: %v", value)
	}
	if value, ok := entry["entitlement_confirmed"]; !ok || value != false {
		t.Errorf("the payload names no entitlement_confirmed of false: %v", value)
	}
}

// The payload of a model whose permission nobody established says so: the
// policy of the operator and the confirmation of the account are two
// answers of two questions (issue #262).
func TestThePayloadOfAnUnknownEntitlementIsNotConfirmed(t *testing.T) {
	st := observedStore(t)
	models := []string{"fast"}
	server := listingOf(t, &models)
	service := NewService(st, nil, operatorCatalogue(), Options{}, []Target{
		{Provider: "p", Fetcher: fetcher(server)},
	})
	if err := service.Refresh(context.Background(), Target{Provider: "p", Fetcher: fetcher(server)}); err != nil {
		t.Fatalf("refresh: %v", err)
	}

	raw, err := json.Marshal(service.Status())
	if err != nil {
		t.Fatalf("marshal the snapshot: %v", err)
	}
	var decoded struct {
		Providers []struct {
			Observed []map[string]any `json:"observed"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode the snapshot: %v", err)
	}
	entry := decoded.Providers[0].Observed[0]
	if value, ok := entry["catalogue_eligible"]; !ok || value != true {
		t.Errorf("an unknown permission does not forbid the model: catalogue_eligible = %v", value)
	}
	if value, ok := entry["entitlement_confirmed"]; !ok || value != false {
		t.Errorf("an unknown entitlement confirms nothing: entitlement_confirmed = %v", value)
	}
	if entry["entitlement"] != string(settings.EntitlementUnknown) {
		t.Errorf("entitlement = %v, want unknown", entry["entitlement"])
	}
}

// The matrix of the eligibility of the catalogue: the enablement of the
// operator, the entitlement of the account and the state of the observation
// are three different facts, and every row of the matrix says what the
// catalogue reports and what the routing may use.
//
// The rows are the whole contract of issue #232 and of issue #262: the
// catalogue reports the policy of the operator and the confirmation of the
// account in two fields, and neither of them is the answer of the routing.
//
//	operator	entitlement	observed		catalogue_eligible	entitlement_confirmed	routing candidate
//	enabled		granted		fresh		true				true			true
//	enabled		denied		fresh		false				false			false
//	enabled		explicit unknown	fresh	true				false			false
//	disabled	granted		fresh		false				true			false
//	enabled		granted		absent		true				true			true (the routing does not see the absence)
//	enabled		granted		stale		true				true			true (the routing does not see the staleness)
//	not configured	granted	fresh		false				true			false
//	enabled		undeclared	fresh		true				false			true
//
// The row of a model the operator never declared is the one of a discovered
// model: the discovery observes it, but the discovery never enables a model,
// so it never becomes a routing candidate by itself. The row of an
// undeclared entitlement is the one of a catalogue that predates the
// entitlement: the absence of the declaration is not a statement about the
// account, and the model keeps its place.
func TestTheMatrixOfTheEligibilityOfTheCatalogue(t *testing.T) {
	yes := true
	no := false
	granted := settings.EntitlementGranted
	denied := settings.EntitlementDenied
	unknown := settings.EntitlementUnknown

	cases := []struct {
		name            string
		configured      bool
		enabled         *bool
		entitlement     *settings.Entitlement
		vanish          bool
		stale           bool
		expectEligible  bool
		expectConfirmed bool
		expectCandidate bool
	}{
		{name: "an enabled model with a granted entitlement is eligible", configured: true, enabled: &yes, entitlement: &granted, expectEligible: true, expectConfirmed: true, expectCandidate: true},
		{name: "an enabled model with a denied entitlement is not eligible", configured: true, enabled: &yes, entitlement: &denied},
		{name: "an enabled model with an explicitly unknown entitlement is not confirmed", configured: true, enabled: &yes, entitlement: &unknown, expectEligible: true},
		{name: "a disabled model with a granted entitlement is not eligible", configured: true, enabled: &no, entitlement: &granted, expectConfirmed: true},
		{name: "an enabled model with a granted entitlement that disappeared keeps the policy of the operator", configured: true, enabled: &yes, entitlement: &granted, vanish: true, expectEligible: true, expectConfirmed: true, expectCandidate: true},
		{name: "an enabled model with a granted entitlement and a stale observation keeps the policy of the operator", configured: true, enabled: &yes, entitlement: &granted, stale: true, expectEligible: true, expectConfirmed: true, expectCandidate: true},
		{name: "a model the operator never declared is not a routing candidate", configured: false, entitlement: &granted, expectConfirmed: true},
		{name: "a model whose entitlement nobody declared keeps the behaviour of the old catalogues", configured: true, enabled: &yes, expectEligible: true, expectCandidate: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := observedStore(t)
			cat := settings.Catalogue{}
			if tc.configured {
				cat.ModelAliases = map[string]settings.Model{"fast": {Model: "p/fast", Enabled: tc.enabled}}
			}
			if tc.entitlement != nil {
				cat.Entitlements = map[string]map[string]settings.Entitlement{"p": {"fast": *tc.entitlement}}
			}
			before := cat

			models := []string{"fast"}
			server := listingOf(t, &models)
			service := NewService(st, nil, cat, Options{MissingGrace: time.Hour, StaleAfter: time.Hour}, nil)
			base := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
			service.now = func() time.Time { return base }
			target := Target{Provider: "p", Fetcher: fetcher(server)}
			if err := service.Refresh(context.Background(), target); err != nil {
				t.Fatalf("refresh: %v", err)
			}
			if tc.vanish {
				models = []string{"other"}
				if err := service.Refresh(context.Background(), target); err != nil {
					t.Fatalf("refresh: %v", err)
				}
			}
			if tc.stale {
				// The clock moves past the freshness bound and the
				// controller reads the catalogue again.
				service.now = func() time.Time { return base.Add(2 * time.Hour) }
				if err := service.Restore(context.Background()); err != nil {
					t.Fatalf("restore: %v", err)
				}
			}

			entry := observedOf(t, service.Status(), "p", "fast")
			if entry.CatalogueEligible != tc.expectEligible {
				t.Errorf("catalogue_eligible = %v, want %v (reason %q)", entry.CatalogueEligible, tc.expectEligible, entry.Reason)
			}
			if entry.EntitlementConfirmed != tc.expectConfirmed {
				t.Errorf("entitlement_confirmed = %v, want %v", entry.EntitlementConfirmed, tc.expectConfirmed)
			}
			candidates := cat.Candidates(settings.Requirements{})
			got := contains(candidates, "fast")
			if got != tc.expectCandidate {
				t.Errorf("the routing candidate = %v, want %v (candidates %v)", got, tc.expectCandidate, candidates)
			}

			// The discovery observes the model; it never writes the policy
			// of the operator, the entitlement of the account, the quota,
			// the budget or the routing.
			if !reflect.DeepEqual(before, cat) {
				t.Errorf("the discovery changed the catalogue of the operator: %+v", cat)
			}
		})
	}
}
