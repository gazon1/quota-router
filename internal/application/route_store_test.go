package application

import (
	"context"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gazon1/quota-router/internal/routing"
	"github.com/gazon1/quota-router/internal/store"
)

// openStore opens a migrated store on a temporary database.
func openStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(store.Config{Path: filepath.Join(t.TempDir(), "quota.db"), BusyTimeout: time.Second}, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	t.Cleanup(func() { st.Close() })
	require.NoError(t, st.Migrate(context.Background()))
	return st
}

// A provider without a committed poll cycle must not be routable. The route use
// case reads real cycles from SQLite here, so the cycle contract is exercised
// where it is enforced — in the store — instead of being re-implemented by a
// fake that could agree with a broken store.
func TestRouteOnRealStoreIgnoresProvidersWithoutACommittedCycle(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)

	now := time.Now().UTC()
	require.NoError(t, st.SavePollResult(ctx, store.PollResult{
		Provider:    "commandcode",
		Snapshot:    quotaSnap("commandcode", store.QuotaAvailable, 80),
		Health:      healthRec("commandcode", store.Healthy),
		AttemptedAt: now,
		SuccessAt:   &now,
	}))

	cfg := testConfig()
	aff := &fakeAffinity{m: map[string]store.SessionAffinity{}}
	dec := &fakeDecisions{}
	svc := NewRouteService(cfg, routing.Selector{Catalogue: cfg.RuntimeCatalogue()}, st, aff, dec)

	state, err := svc.loadSelectState(ctx, "s1", "")
	require.NoError(t, err)
	assert.Contains(t, state.Quota, "commandcode", "committed cycle is not visible to routing")
	assert.NotContains(t, state.Quota, "minimax", "provider without a committed cycle is routable")

	decision, err := svc.Route(ctx, routeReq("s1"))
	require.NoError(t, err)
	assert.Equal(t, "commandcode", decision.SelectedProvider, "routed to a provider without a committed cycle: %+v", decision)
}

// A cycle whose observation is in the future is stored, but it must not become
// actionable quota: the shared freshness policy treats a future anchor as stale.
func TestRouteOnRealStoreTreatsFutureCycleAsStale(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)

	future := time.Now().UTC().Add(time.Hour)
	require.NoError(t, st.SavePollResult(ctx, store.PollResult{
		Provider:    "commandcode",
		Snapshot:    quotaSnap("commandcode", store.QuotaAvailable, 80),
		Health:      healthRec("commandcode", store.Healthy),
		AttemptedAt: future,
		SuccessAt:   &future,
	}))

	cfg := testConfig()
	svc := NewRouteService(cfg, routing.Selector{Catalogue: cfg.RuntimeCatalogue()}, st,
		&fakeAffinity{m: map[string]store.SessionAffinity{}}, &fakeDecisions{})

	state, err := svc.loadSelectState(ctx, "s1", "")
	require.NoError(t, err)
	q, ok := state.Quota["commandcode"]
	require.True(t, ok, "committed cycle is not visible to routing")
	assert.True(t, q.Stale, "future cycle is actionable quota: %+v", q)
}

// A cycle whose provider dated its observation in the future is stored, but the
// quota it carries is not usable: an observation dated ahead of us cannot be
// believed, however fresh the attempt that fetched it.
func TestRouteOnRealStoreTreatsFutureObservationAsStale(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)

	now := time.Now().UTC()
	snap := quotaSnap("commandcode", store.QuotaAvailable, 80)
	snap.ObservedAt = now.Add(time.Hour)
	require.NoError(t, st.SavePollResult(ctx, store.PollResult{
		Provider:    "commandcode",
		Snapshot:    snap,
		Health:      healthRec("commandcode", store.Healthy),
		AttemptedAt: now,
		SuccessAt:   &now,
	}))

	// The cycle is committed: a provider's clock skew does not reject the write.
	cycles, err := st.PollCycles(ctx)
	require.NoError(t, err, "PollCycles")
	require.Contains(t, cycles, "commandcode", "the cycle was not committed")

	cfg := testConfig()
	svc := NewRouteService(cfg, routing.Selector{Catalogue: cfg.RuntimeCatalogue()}, st,
		&fakeAffinity{m: map[string]store.SessionAffinity{}}, &fakeDecisions{})

	state, err := svc.loadSelectState(ctx, "s1", "")
	require.NoError(t, err)
	q, ok := state.Quota["commandcode"]
	require.True(t, ok, "committed cycle is not visible to routing")
	assert.True(t, q.Stale, "future observation is actionable quota: %+v", q)
}
