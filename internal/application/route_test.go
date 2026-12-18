package application

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gazon1/quota-router/internal/budget"
	"github.com/gazon1/quota-router/internal/config"
	"github.com/gazon1/quota-router/internal/routing"
	"github.com/gazon1/quota-router/internal/settings"
	"github.com/gazon1/quota-router/internal/store"
)

type fakeState struct {
	snaps       []store.QuotaSnapshot
	health      []store.HealthRecord
	lastAttempt map[string]time.Time
	// cycleIDs names the poll_cycle_id of the rows a provider holds. The
	// SQLite contract surfaces a provider only when its snapshot, its health
	// observation and its poll-state anchor carry the same id, so rows of
	// different cycles must not be combined into one.
	cycleIDs map[string]fakeCycleIDs
	pollErr  error
}

// fakeCycleIDs are the poll_cycle_ids of one provider's rows. A zero id means
// the row belongs to the default cycle.
type fakeCycleIDs struct {
	snapshot int64
	health   int64
	anchor   int64
}

// defaultCycleID is the poll_cycle_id of a row the fake does not assign one
// to.
const defaultCycleID = 1

// PollCycles maps the fake store's snapshot, health and last-attempt rows onto
// the batch cycle read the route use case performs. It mirrors the SQLite
// contract: a provider is present only when its snapshot, its health
// observation and its poll-state anchor all exist and carry the same
// poll_cycle_id. A half-written or mismatched cycle is absent from the map, so
// a reader treats it as stale instead of acting on rows that were never
// committed together. The fake holds one cycle per provider, so a newer
// incomplete cycle hiding an older complete one is not modelled.
func (f *fakeState) PollCycles(context.Context) (map[string]store.PollCycle, error) {
	if f.pollErr != nil {
		return nil, f.pollErr
	}
	out := map[string]store.PollCycle{}
	for _, sn := range f.snaps {
		ids := f.rowCycles(sn.Provider)
		health, ok := f.healthOf(sn.Provider)
		if !ok {
			continue
		}
		attemptAt, ok := f.lastAttempt[sn.Provider]
		if !ok {
			continue
		}
		if ids.snapshot != ids.health || ids.snapshot != ids.anchor {
			continue
		}
		out[sn.Provider] = store.PollCycle{
			Provider:  sn.Provider,
			CycleID:   ids.snapshot,
			Snapshot:  sn,
			Health:    health,
			AttemptAt: attemptAt,
		}
	}
	return out, nil
}

// rowCycles are the poll_cycle_ids of a provider's rows, with the default
// cycle filled in for the rows the fake does not assign one to.
func (f *fakeState) rowCycles(provider string) fakeCycleIDs {
	ids := f.cycleIDs[provider]
	if ids.snapshot == 0 {
		ids.snapshot = defaultCycleID
	}
	if ids.health == 0 {
		ids.health = defaultCycleID
	}
	if ids.anchor == 0 {
		ids.anchor = defaultCycleID
	}
	return ids
}

// healthOf is the newest health observation of a provider.
func (f *fakeState) healthOf(provider string) (store.HealthRecord, bool) {
	var out store.HealthRecord
	found := false
	for _, h := range f.health {
		if h.Provider == provider {
			out, found = h, true
		}
	}
	return out, found
}

// The SQLite contract surfaces a provider only when its snapshot, its health
// observation and its poll-state anchor were committed as one cycle. A health
// row without a matching snapshot is not a cycle, so the provider must be
// absent from the batch read instead of appearing with an empty snapshot.
func TestPollCyclesOmitsHealthWithoutSnapshot(t *testing.T) {
	state := &fakeState{
		health:      []store.HealthRecord{healthRec("commandcode", store.Healthy)},
		lastAttempt: map[string]time.Time{"commandcode": time.Now().UTC()},
	}

	cycles, err := state.PollCycles(context.Background())
	require.NoError(t, err)
	assert.NotContains(t, cycles, "commandcode", "a health row without a snapshot was read as a cycle")
}

// Rows of different cycles are not combined: a snapshot of one cycle and a
// health observation of another do not make a cycle, so the provider is
// absent. A provider whose three rows share a cycle is still read.
func TestPollCyclesDoesNotCombineDifferentCycleIDs(t *testing.T) {
	state := &fakeState{
		snaps:  []store.QuotaSnapshot{quotaSnap("commandcode", store.QuotaAvailable, 80), quotaSnap("minimax", store.QuotaAvailable, 80)},
		health: []store.HealthRecord{healthRec("commandcode", store.Healthy), healthRec("minimax", store.Healthy)},
		lastAttempt: map[string]time.Time{
			"commandcode": time.Now().UTC(),
			"minimax":     time.Now().UTC(),
		},
		cycleIDs: map[string]fakeCycleIDs{"commandcode": {snapshot: 1, health: 2, anchor: 1}},
	}

	cycles, err := state.PollCycles(context.Background())
	require.NoError(t, err)
	assert.NotContains(t, cycles, "commandcode", "rows of different cycles were combined into a cycle")
	require.Contains(t, cycles, "minimax", "a provider with one committed cycle is missing")
}

type fakeAffinity struct {
	mu      sync.Mutex
	m       map[string]store.SessionAffinity
	readErr error
	saveErr error
	delErr  error
}

func (f *fakeAffinity) SessionAffinity(_ context.Context, sessionID string) (store.SessionAffinity, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.readErr != nil {
		return store.SessionAffinity{}, false, f.readErr
	}
	a, ok := f.m[sessionID]
	return a, ok, nil
}

func (f *fakeAffinity) SaveSessionAffinity(_ context.Context, a store.SessionAffinity) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.saveErr != nil {
		return f.saveErr
	}
	if f.m == nil {
		f.m = map[string]store.SessionAffinity{}
	}
	if existing, ok := f.m[a.SessionID]; ok {
		a.CreatedAt = existing.CreatedAt
	}
	f.m[a.SessionID] = a
	return nil
}

func (f *fakeAffinity) DeleteSessionAffinity(_ context.Context, sessionID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.delErr != nil {
		return f.delErr
	}
	delete(f.m, sessionID)
	return nil
}

type fakeDecisions struct {
	mu      sync.Mutex
	records []store.RoutingDecisionRecord
	err     error
}

func (f *fakeDecisions) SaveRoutingDecision(_ context.Context, r store.RoutingDecisionRecord) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.records = append(f.records, r)
	return nil
}

func (f *fakeDecisions) LatestRoutingDecisions(_ context.Context, limit int) ([]store.RoutingDecisionRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if limit <= 0 || limit > len(f.records) {
		limit = len(f.records)
	}
	out := make([]store.RoutingDecisionRecord, 0, limit)
	for i := len(f.records) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, f.records[i])
	}
	return out, nil
}

func testConfig() config.Config {
	cfg := config.Default()
	on := true
	cfg.Catalogue.Aliases = map[string]config.Model{
		"cc-coding": {Model: "commandcode/glyph:free", Deployment: "openai/glyph:free", Enabled: &on, Capabilities: config.Capabilities{Streaming: config.CapabilitySupported, ToolCalling: config.CapabilitySupported}, Tasks: []string{"coding"}},
		"mm-fast":   {Model: "minimax/MiniMax-M2.7", Deployment: "openai/MiniMax-M2.7", Enabled: &on, Capabilities: config.Capabilities{Streaming: config.CapabilitySupported}},
	}
	cfg.Routing.Providers = map[string]config.ProviderRouting{
		"commandcode": {Priority: 1, Models: map[string]int{"cc-coding": 1}},
		"minimax":     {Priority: 2, Models: map[string]int{"mm-fast": 1}},
	}
	// The safe default is manual, where the policy selects nothing. These
	// tests exercise the policy itself, so they ask for it explicitly.
	cfg.Routing.Mode = settings.RoutingModeActive
	return cfg
}

func quotaSnap(provider string, state store.QuotaState, rem float64) store.QuotaSnapshot {
	limit := 100.0
	used := limit - rem
	reset := time.Now().Add(time.Hour).UTC()
	return store.QuotaSnapshot{Provider: provider, State: state, Source: "test", Confidence: store.Reported, ObservedAt: time.Now().UTC(), Windows: []store.QuotaWindow{{Window: "5h", Limit: &limit, Used: &used, Remaining: &rem, ResetAt: &reset}}}
}

func healthRec(provider string, state store.HealthState) store.HealthRecord {
	return store.HealthRecord{Provider: provider, State: state, ObservedAt: time.Now().UTC()}
}

func routeReq(sessionID string) routing.RouteRequest {
	return routing.RouteRequest{Version: 1, SessionID: sessionID, Capabilities: &routing.RequiredCapabilities{}}
}

func newTestService() (*RouteService, *fakeState, *fakeAffinity, *fakeDecisions) {
	cfg := testConfig()
	state := &fakeState{
		snaps: []store.QuotaSnapshot{quotaSnap("commandcode", store.QuotaAvailable, 80), quotaSnap("minimax", store.QuotaAvailable, 80)},
		health: []store.HealthRecord{
			healthRec("commandcode", store.Healthy),
			healthRec("minimax", store.Healthy),
		},
		lastAttempt: map[string]time.Time{
			"commandcode": time.Now().UTC(),
			"minimax":     time.Now().UTC(),
		},
	}
	aff := &fakeAffinity{m: map[string]store.SessionAffinity{}}
	dec := &fakeDecisions{}
	svc := NewRouteService(cfg, routing.Selector{Catalogue: cfg.RuntimeCatalogue()}, state, aff, dec)
	return svc, state, aff, dec
}

func TestRouteWithoutHTTPOrSQLite(t *testing.T) {
	svc, _, _, dec := newTestService()
	got, err := svc.Route(context.Background(), routeReq("s1"))
	require.NoError(t, err)
	assert.Equal(t, "cc-coding", got.SelectedAlias)
	assert.NotEmpty(t, got.DecisionID, "decision metadata missing: %+v", got)
	assert.Equal(t, routing.PolicyVersion, got.PolicyVersion, "decision metadata missing: %+v", got)
	require.Len(t, dec.records, 1, "decision not persisted")
	assert.Equal(t, got.DecisionID, dec.records[0].DecisionID)
}

// The routing decision is the route side of the event contract: it records
// what was asked for and whether the route was an explicit override, so the
// history can be read without parsing the payload.
func TestRouteDecisionRecordsTaskClassAndExplicitRoute(t *testing.T) {
	svc, _, _, dec := newTestService()

	req := routeReq("s1")
	req.TaskClass = routing.TaskCoding
	if _, err := svc.Route(context.Background(), req); err != nil {
		t.Fatalf("Route: %v", err)
	}
	req = routeReq("s2")
	req.TaskClass = routing.TaskCoding
	req.Override = &routing.ManualOverride{ModelAlias: "cc-coding"}
	if _, err := svc.Route(context.Background(), req); err != nil {
		t.Fatalf("Route with override: %v", err)
	}

	dec.mu.Lock()
	defer dec.mu.Unlock()
	if len(dec.records) != 2 {
		t.Fatalf("decisions = %d, want 2", len(dec.records))
	}
	if dec.records[0].TaskClass != string(routing.TaskCoding) {
		t.Fatalf("task class = %q, want %q", dec.records[0].TaskClass, routing.TaskCoding)
	}
	if dec.records[0].Explicit {
		t.Fatal("a normal selection was recorded as an explicit override")
	}
	if !dec.records[1].Explicit {
		t.Fatal("the manual override was not recorded as explicit")
	}
	if dec.records[1].TaskClass != string(routing.TaskCoding) {
		t.Fatalf("task class = %q, want %q", dec.records[1].TaskClass, routing.TaskCoding)
	}
}

func TestRoutePersistsDecisionBeforeAffinity(t *testing.T) {
	cfg := testConfig()
	state := &fakeState{
		snaps: []store.QuotaSnapshot{quotaSnap("commandcode", store.QuotaAvailable, 80), quotaSnap("minimax", store.QuotaAvailable, 80)},
		health: []store.HealthRecord{
			healthRec("commandcode", store.Healthy),
			healthRec("minimax", store.Healthy),
		},
		lastAttempt: map[string]time.Time{
			"commandcode": time.Now().UTC(),
			"minimax":     time.Now().UTC(),
		},
	}
	order := &orderStore{fakeAffinity: &fakeAffinity{m: map[string]store.SessionAffinity{}}, fakeDecisions: &fakeDecisions{}}
	svc := NewRouteService(cfg, routing.Selector{Catalogue: cfg.RuntimeCatalogue()}, state, order, order)

	_, err := svc.Route(context.Background(), routeReq("s1"))
	require.NoError(t, err)
	order.mu.Lock()
	defer order.mu.Unlock()
	require.Len(t, order.events, 2, "order=%v, want [decision affinity]", order.events)
	assert.Equal(t, "decision", order.events[0], "order=%v, want [decision affinity]", order.events)
	assert.Equal(t, "affinity", order.events[1], "order=%v, want [decision affinity]", order.events)
}

type orderStore struct {
	*fakeAffinity
	*fakeDecisions
	mu     sync.Mutex
	events []string
}

func (o *orderStore) SaveRoutingDecision(ctx context.Context, r store.RoutingDecisionRecord) error {
	err := o.fakeDecisions.SaveRoutingDecision(ctx, r)
	o.mu.Lock()
	o.events = append(o.events, "decision")
	o.mu.Unlock()
	return err
}

func (o *orderStore) SaveSessionAffinity(ctx context.Context, a store.SessionAffinity) error {
	err := o.fakeAffinity.SaveSessionAffinity(ctx, a)
	o.mu.Lock()
	o.events = append(o.events, "affinity")
	o.mu.Unlock()
	return err
}

func TestRouteDecisionPersistenceFailureReturnsError(t *testing.T) {
	svc, _, aff, dec := newTestService()
	dec.err = errors.New("boom")
	_, err := svc.Route(context.Background(), routeReq("s1"))
	require.Error(t, err)
	assert.Empty(t, aff.m, "affinity written despite decision failure")
}

func TestRouteAffinityFailureReturnsError(t *testing.T) {
	svc, _, aff, dec := newTestService()
	aff.saveErr = errors.New("boom")
	_, err := svc.Route(context.Background(), routeReq("s1"))
	require.Error(t, err)
	assert.Len(t, dec.records, 1, "decision records=%d, want 1 (audited before affinity failure surfaced)", len(dec.records))
}

func TestRouteSameSessionSerialized(t *testing.T) {
	cfg := testConfig()
	state := &gateState{
		fakeState: &fakeState{
			snaps: []store.QuotaSnapshot{quotaSnap("commandcode", store.QuotaAvailable, 80), quotaSnap("minimax", store.QuotaAvailable, 80)},
			health: []store.HealthRecord{
				healthRec("commandcode", store.Healthy),
				healthRec("minimax", store.Healthy),
			},
			lastAttempt: map[string]time.Time{
				"commandcode": time.Now().UTC(),
				"minimax":     time.Now().UTC(),
			},
		},
		read1: make(chan struct{}),
		gate1: make(chan struct{}),
		read2: make(chan struct{}),
	}
	aff := &fakeAffinity{m: map[string]store.SessionAffinity{}}
	dec := &fakeDecisions{}
	svc := NewRouteService(cfg, routing.Selector{Catalogue: cfg.RuntimeCatalogue()}, state, aff, dec)

	done1 := make(chan error, 1)
	go func() { _, err := svc.Route(context.Background(), routeReq("s1")); done1 <- err }()
	<-state.read1 // route1 holds session lock and is blocked in state read

	done2 := make(chan error, 1)
	go func() { _, err := svc.Route(context.Background(), routeReq("s1")); done2 <- err }()

	// route2 has reached lock() when it increments the session entry refs to 2;
	// lock() increments refs before blocking on the per-session mutex.
	deadline := time.Now().Add(2 * time.Second)
	for {
		svc.sessions.mu.Lock()
		e := svc.sessions.m["s1"]
		refs := 0
		if e != nil {
			refs = e.refs
		}
		svc.sessions.mu.Unlock()
		if refs >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("second same-session route did not reach session lock")
		}
		time.Sleep(time.Millisecond)
	}

	// While route2 is blocked on the session lock, it cannot enter loadSelectState.
	select {
	case <-state.read2:
		t.Fatal("second same-session route entered critical section before first released lock")
	default:
	}

	close(state.gate1)
	select {
	case <-state.read2:
	case <-time.After(2 * time.Second):
		t.Fatal("second same-session route did not enter critical section after lock release")
	}
	require.NoError(t, <-done1, "route1")
	require.NoError(t, <-done2, "route2")
}

type gateState struct {
	*fakeState
	read1 chan struct{}
	gate1 chan struct{}
	read2 chan struct{}
	n     atomic.Int32
}

func (g *gateState) PollCycles(ctx context.Context) (map[string]store.PollCycle, error) {
	switch g.n.Add(1) {
	case 1:
		close(g.read1)
		<-g.gate1
	case 2:
		close(g.read2)
	}
	return g.fakeState.PollCycles(ctx)
}

func TestRouteDifferentSessionsConcurrent(t *testing.T) {
	cfg := testConfig()
	state := &gateState{
		fakeState: &fakeState{
			snaps: []store.QuotaSnapshot{quotaSnap("commandcode", store.QuotaAvailable, 80), quotaSnap("minimax", store.QuotaAvailable, 80)},
			health: []store.HealthRecord{
				healthRec("commandcode", store.Healthy),
				healthRec("minimax", store.Healthy),
			},
			lastAttempt: map[string]time.Time{
				"commandcode": time.Now().UTC(),
				"minimax":     time.Now().UTC(),
			},
		},
		read1: make(chan struct{}),
		gate1: make(chan struct{}),
		read2: make(chan struct{}),
	}
	aff := &fakeAffinity{m: map[string]store.SessionAffinity{}}
	dec := &fakeDecisions{}
	svc := NewRouteService(cfg, routing.Selector{Catalogue: cfg.RuntimeCatalogue()}, state, aff, dec)

	done1 := make(chan error, 1)
	go func() { _, err := svc.Route(context.Background(), routeReq("s1")); done1 <- err }()
	<-state.read1 // route1 holds s1 lock while blocked

	done2 := make(chan error, 1)
	go func() { _, err := svc.Route(context.Background(), routeReq("s2")); done2 <- err }()
	select {
	case <-state.read2:
	case <-time.After(2 * time.Second):
		t.Fatal("different session blocked on unrelated session lock")
	}
	close(state.gate1)
	require.NoError(t, <-done1, "route1")
	require.NoError(t, <-done2, "route2")
}

func TestRouteRenewsAffinityTTL(t *testing.T) {
	svc, _, aff, _ := newTestService()
	first, err := svc.Route(context.Background(), routeReq("s1"))
	require.NoError(t, err, "first Route")
	pin1 := aff.m["s1"]
	time.Sleep(10 * time.Millisecond)
	second, err := svc.Route(context.Background(), routeReq("s1"))
	require.NoError(t, err, "second Route")
	assert.Equal(t, first.SelectedAlias, second.SelectedAlias)
	pin2 := aff.m["s1"]
	assert.True(t, pin2.UpdatedAt.After(pin1.UpdatedAt), "updated_at not renewed: %v <= %v", pin2.UpdatedAt, pin1.UpdatedAt)
	assert.True(t, pin2.ExpiresAt.After(pin1.ExpiresAt), "expires_at not renewed: %v <= %v", pin2.ExpiresAt, pin1.ExpiresAt)
	assert.True(t, pin2.CreatedAt.Equal(pin1.CreatedAt), "created_at changed: %v != %v", pin2.CreatedAt, pin1.CreatedAt)
}

// A future freshness anchor cannot prove freshness: clock skew or a bad write
// must not turn into actionable quota.
func TestRouteServiceQuotaAtFutureAnchorIsStale(t *testing.T) {
	svc, _, _, _ := newTestService()
	now := time.Now().UTC()
	limit := 100.0
	used := 20.0
	remaining := 80.0
	reset := now.Add(time.Hour)
	q := QuotaAt(store.QuotaSnapshot{
		Provider: "minimax", State: store.QuotaAvailable, Source: "test", Confidence: store.Reported, ObservedAt: now,
		Windows: []store.QuotaWindow{{Window: "5h", Limit: &limit, Used: &used, Remaining: &remaining, ResetAt: &reset}},
	}, now.Add(time.Minute), now, time.Hour, svc.cfg.Routing.LowQuotaThreshold)
	if !q.Stale {
		t.Fatalf("quotaAt stale = %t, want true for a future anchor", q.Stale)
	}
}

func TestSessionLockIsPerSession(t *testing.T) {
	var l sessionLocks
	unlockA := l.lock("a")
	taken := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		unlockB := l.lock("b")
		close(taken)
		<-release
		unlockB()
	}()
	select {
	case <-taken:
	case <-time.After(time.Second):
		t.Fatal("lock on session b blocked on session a: the lock is not per session")
	}
	close(release)
	<-done
	unlockA()

	l.mu.Lock()
	entries := len(l.m)
	l.mu.Unlock()
	assert.Equal(t, 0, entries, "lock table holds %d entries after every holder left, want 0", entries)
}

func TestRouteMissingDependenciesReturnErrors(t *testing.T) {
	cfg := testConfig()
	state := &fakeState{
		snaps:  []store.QuotaSnapshot{quotaSnap("commandcode", store.QuotaAvailable, 80)},
		health: []store.HealthRecord{healthRec("commandcode", store.Healthy)},
		lastAttempt: map[string]time.Time{
			"commandcode": time.Now().UTC(),
		},
	}
	aff := &fakeAffinity{m: map[string]store.SessionAffinity{}}
	dec := &fakeDecisions{}

	cases := []struct {
		name string
		svc  *RouteService
		call func(*RouteService) error
		want string
	}{
		{
			name: "route missing state",
			svc:  NewRouteService(cfg, routing.Selector{Catalogue: cfg.RuntimeCatalogue()}, nil, aff, dec),
			call: func(s *RouteService) error { _, err := s.Route(context.Background(), routeReq("s1")); return err },
			want: "routing state unavailable",
		},
		{
			name: "route missing affinity",
			svc:  NewRouteService(cfg, routing.Selector{Catalogue: cfg.RuntimeCatalogue()}, state, nil, dec),
			call: func(s *RouteService) error { _, err := s.Route(context.Background(), routeReq("s1")); return err },
			want: "routing state unavailable",
		},
		{
			name: "route missing decisions",
			svc:  NewRouteService(cfg, routing.Selector{Catalogue: cfg.RuntimeCatalogue()}, state, aff, nil),
			call: func(s *RouteService) error { _, err := s.Route(context.Background(), routeReq("s1")); return err },
			want: "routing decision audit persistence failed",
		},
		{
			name: "release missing affinity",
			svc:  NewRouteService(cfg, routing.Selector{Catalogue: cfg.RuntimeCatalogue()}, state, nil, dec),
			call: func(s *RouteService) error { _, _, err := s.Release(context.Background(), "s1"); return err },
			want: "session affinity store unavailable",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.call(tc.svc)
			require.Error(t, err)
			assert.Equal(t, tc.want, err.Error())
		})
	}
}

func TestRouteDependencyFailuresReturnErrors(t *testing.T) {
	cfg := testConfig()
	baseState := func() *fakeState {
		return &fakeState{
			snaps:  []store.QuotaSnapshot{quotaSnap("commandcode", store.QuotaAvailable, 80)},
			health: []store.HealthRecord{healthRec("commandcode", store.Healthy)},
			lastAttempt: map[string]time.Time{
				"commandcode": time.Now().UTC(),
			},
		}
	}

	t.Run("affinity read failure", func(t *testing.T) {
		aff := &fakeAffinity{m: map[string]store.SessionAffinity{}, readErr: errors.New("boom")}
		svc := NewRouteService(cfg, routing.Selector{Catalogue: cfg.RuntimeCatalogue()}, baseState(), aff, &fakeDecisions{})
		_, err := svc.Route(context.Background(), routeReq("s1"))
		require.Error(t, err)
		assert.Equal(t, "routing state unavailable", err.Error())
	})
	t.Run("affinity delete failure", func(t *testing.T) {
		aff := &fakeAffinity{m: map[string]store.SessionAffinity{"s1": {SessionID: "s1", Alias: "cc-coding", CreatedAt: time.Now(), UpdatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}}, delErr: errors.New("boom")}
		svc := NewRouteService(cfg, routing.Selector{Catalogue: cfg.RuntimeCatalogue()}, baseState(), aff, &fakeDecisions{})
		_, _, err := svc.Release(context.Background(), "s1")
		require.Error(t, err)
	})
	t.Run("decision persistence failure", func(t *testing.T) {
		svc := NewRouteService(cfg, routing.Selector{Catalogue: cfg.RuntimeCatalogue()}, baseState(), &fakeAffinity{m: map[string]store.SessionAffinity{}}, &fakeDecisions{err: errors.New("boom")})
		_, err := svc.Route(context.Background(), routeReq("s1"))
		require.Error(t, err)
		assert.Equal(t, "routing decision audit persistence failed", err.Error())
	})
}

// The persisted decision carries the evaluated candidate set and the stable
// reason code of the route that was chosen, so the history can explain a
// decision without the selector being run again.
func TestRoutePersistsCandidatesAndReasonCode(t *testing.T) {
	svc, _, _, dec := newTestService()
	got, err := svc.Route(context.Background(), routeReq("s1"))
	require.NoError(t, err)
	require.Len(t, dec.records, 1)

	rec := dec.records[0]
	assert.Equal(t, "selected_by_preference", rec.SelectedReasonCode)
	assert.Equal(t, got.SelectedAlias, rec.SelectedAlias)
	require.Len(t, rec.Candidates, 2, "every evaluated candidate must be persisted")
	assert.Equal(t, "cc-coding", rec.Candidates[0].Alias)
	assert.True(t, rec.Candidates[0].Selected)
	assert.Equal(t, "selected_by_preference", rec.Candidates[0].ReasonCode)
	assert.Equal(t, "mm-fast", rec.Candidates[1].Alias)
	assert.False(t, rec.Candidates[1].Selected)
	assert.Equal(t, "eligible_not_selected", rec.Candidates[1].ReasonCode)
}

// The decision records what the request asked for: the alias the override
// named and the provider the preference named. An operator reading the history
// sees the request, not only the outcome of it.
func TestRouteRecordsRequestedMetadata(t *testing.T) {
	svc, _, _, dec := newTestService()

	req := routeReq("s1")
	req.Override = &routing.ManualOverride{ModelAlias: "cc-coding"}
	// The preference names a provider only: it does not contradict the
	// override, and it is the only place a provider was asked for.
	req.Preference = &routing.RoutePreference{Provider: "commandcode"}
	_, err := svc.Route(context.Background(), req)
	require.NoError(t, err)
	require.Len(t, dec.records, 1)

	rec := dec.records[0]
	assert.Equal(t, "cc-coding", rec.RequestedAlias, "the requested alias is not recorded")
	assert.Equal(t, "commandcode", rec.RequestedProvider, "the requested provider is not recorded")
	assert.True(t, rec.Explicit, "the override is not recorded as explicit")

	// A request that names nothing records nothing: an absent request is not
	// an empty preference.
	_, err = svc.Route(context.Background(), routeReq("s2"))
	require.NoError(t, err)
	require.Len(t, dec.records, 2)
	assert.Empty(t, dec.records[1].RequestedAlias)
	assert.Empty(t, dec.records[1].RequestedProvider)

	// A provider named by the override is a provider the request asked for:
	// the record says so even when the request carried no preference at all.
	req = routeReq("s3")
	req.Override = &routing.ManualOverride{Provider: "commandcode", ModelAlias: "cc-coding"}
	_, err = svc.Route(context.Background(), req)
	require.NoError(t, err)
	require.Len(t, dec.records, 3)
	assert.Equal(t, "commandcode", dec.records[2].RequestedProvider, "the provider the override named is not recorded")
	assert.Equal(t, "cc-coding", dec.records[2].RequestedAlias)
}

// A decision that selected nothing records nothing about a selection: the
// history must not claim a route that was never chosen.
func TestRouteWithoutEligibleCandidateRecordsNoSelection(t *testing.T) {
	cfg := testConfig()
	state := &fakeState{
		snaps:  []store.QuotaSnapshot{quotaSnap("commandcode", store.QuotaExhausted, 0), quotaSnap("minimax", store.QuotaExhausted, 0)},
		health: []store.HealthRecord{healthRec("commandcode", store.Healthy), healthRec("minimax", store.Healthy)},
		lastAttempt: map[string]time.Time{
			"commandcode": time.Now().UTC(),
			"minimax":     time.Now().UTC(),
		},
	}
	aff := &fakeAffinity{m: map[string]store.SessionAffinity{}}
	dec := &fakeDecisions{}
	svc := NewRouteService(cfg, routing.Selector{Catalogue: cfg.RuntimeCatalogue()}, state, aff, dec)

	got, err := svc.Route(context.Background(), routeReq("s1"))
	require.NoError(t, err)
	assert.Empty(t, got.SelectedAlias, "a route was selected although nothing was eligible")

	require.Len(t, dec.records, 1)
	rec := dec.records[0]
	assert.Empty(t, rec.SelectedAlias, "the decision record names a route that was not chosen")
	assert.Empty(t, rec.SelectedProvider)
	assert.Empty(t, rec.SelectedReasonCode, "the decision record explains a selection that did not happen")
	assert.Len(t, rec.Candidates, 2, "the candidates that were evaluated are still recorded")
	for _, c := range rec.Candidates {
		assert.False(t, c.Selected)
	}
}

// The decision payload carries the candidate set too, so a reader of the
// immutable snapshot sees the same set as the candidate rows.
func TestRoutePersistsCandidateSetInPayload(t *testing.T) {
	svc, _, _, dec := newTestService()
	_, err := svc.Route(context.Background(), routeReq("s1"))
	require.NoError(t, err)
	require.Len(t, dec.records, 1)

	var payload struct {
		Candidates []struct {
			Alias      string `json:"alias"`
			ReasonCode string `json:"reason_code"`
		} `json:"candidates"`
	}
	require.NoError(t, json.Unmarshal([]byte(dec.records[0].Payload), &payload), "payload")
	require.Len(t, payload.Candidates, 2)
	assert.Equal(t, "cc-coding", payload.Candidates[0].Alias)
	assert.Equal(t, "selected_by_preference", payload.Candidates[0].ReasonCode)
}

// A rejected manual override refuses the request: nothing is selected, so the
// stored selected_reason stays empty and the refusal lives in the decision
// payload. The history must not explain a route that was never used.
func TestRoutePersistsSelectedReasonOfTheChosenRoute(t *testing.T) {
	cfg := testConfig()
	on := true
	cfg.Catalogue.Aliases["mm-general"] = config.Model{Model: "minimax/MiniMax-M2.7", Deployment: "openai/MiniMax-M2.7", Enabled: &on}
	cfg.Routing.Providers["minimax"].Models["mm-general"] = 1

	// The override target is out of quota, so the override cannot be applied
	// and the request is refused.
	state := &fakeState{
		snaps:  []store.QuotaSnapshot{quotaSnap("commandcode", store.QuotaAvailable, 80), quotaSnap("minimax", store.QuotaExhausted, 0)},
		health: []store.HealthRecord{healthRec("commandcode", store.Healthy), healthRec("minimax", store.Healthy)},
		lastAttempt: map[string]time.Time{
			"commandcode": time.Now().UTC(),
			"minimax":     time.Now().UTC(),
		},
	}
	aff := &fakeAffinity{m: map[string]store.SessionAffinity{}}
	dec := &fakeDecisions{}
	svc := NewRouteService(cfg, routing.Selector{Catalogue: cfg.RuntimeCatalogue()}, state, aff, dec)

	req := routeReq("s1")
	req.Override = &routing.ManualOverride{ModelAlias: "mm-general"}
	got, err := svc.Route(context.Background(), req)
	require.NoError(t, err)
	require.Empty(t, got.SelectedAlias, "a refused override was answered with another route")
	require.Len(t, dec.records, 1)

	rec := dec.records[0]
	assert.Empty(t, rec.SelectedAlias, "the record claims a route that was never used")
	assert.Empty(t, rec.SelectedReasonCode, "the record explains a route that was never used")
	assert.Empty(t, rec.SelectedReason, "the record explains a route that was never used")

	// The general reason list is still the full explanation of the decision,
	// including why the override was rejected.
	var payload struct {
		Reasons []string `json:"reasons"`
	}
	require.NoError(t, json.Unmarshal([]byte(rec.Payload), &payload), "payload")
	assert.Contains(t, payload.Reasons[0], "manual override rejected", "the decision lost the reason of the rejected request")

	// The refusal is machine-readable too: the stable codes name the cause,
	// so a consumer does not have to read the prose to know why.
	codes := overrideCodesOf(t, rec.Payload)
	assert.True(t, codes.OverrideRequested, "the decision lost the fact that an override was requested")
	assert.False(t, codes.OverrideApplied, "the decision claims the refused override was applied")
	assert.True(t, codes.OverrideRejected, "the decision did not flag the refused override")
	assert.Equal(t, string(routing.ReasonQuotaExhausted), codes.OverrideReasonCode, "the refusal names the wrong cause")
	assert.Equal(t, string(routing.ReasonQuotaExhausted), codes.NoRouteReasonCode, "the no-route code does not match the override refusal")
}

// overrideCodesOf reads the stable override codes out of a stored decision
// payload. The refusal has to be readable without parsing the prose.
type overrideCodes struct {
	OverrideRequested  bool   `json:"override_requested"`
	OverrideApplied    bool   `json:"override_applied"`
	OverrideRejected   bool   `json:"override_rejected"`
	OverrideReasonCode string `json:"override_reason_code"`
	NoRouteReasonCode  string `json:"no_route_reason_code"`
}

func overrideCodesOf(t *testing.T, payload string) overrideCodes {
	t.Helper()
	var codes overrideCodes
	require.NoError(t, json.Unmarshal([]byte(payload), &codes), "payload")
	return codes
}

// The same rule holds when the session holds a viable lease: the override is
// refused, so the affinity route is not used either.
func TestRoutePersistsSelectedReasonOfTheAffinityRoute(t *testing.T) {
	cfg := testConfig()
	on := true
	cfg.Catalogue.Aliases["mm-general"] = config.Model{Model: "minimax/MiniMax-M2.7", Deployment: "openai/MiniMax-M2.7", Enabled: &on}
	cfg.Routing.Providers["minimax"].Models["mm-general"] = 1

	// Both routes are viable here, so the refusal cannot be a hard
	// constraint: it is the lease. The session holds cc-coding and asks for
	// mm-general.
	state := &fakeState{
		snaps:  []store.QuotaSnapshot{quotaSnap("commandcode", store.QuotaAvailable, 80), quotaSnap("minimax", store.QuotaAvailable, 80)},
		health: []store.HealthRecord{healthRec("commandcode", store.Healthy), healthRec("minimax", store.Healthy)},
		lastAttempt: map[string]time.Time{
			"commandcode": time.Now().UTC(),
			"minimax":     time.Now().UTC(),
		},
	}
	now := time.Now().UTC()
	aff := &fakeAffinity{m: map[string]store.SessionAffinity{
		"s1": {SessionID: "s1", Alias: "cc-coding", CreatedAt: now, UpdatedAt: now, ExpiresAt: now.Add(time.Hour)},
	}}
	dec := &fakeDecisions{}
	svc := NewRouteService(cfg, routing.Selector{Catalogue: cfg.RuntimeCatalogue()}, state, aff, dec)

	req := routeReq("s1")
	req.Override = &routing.ManualOverride{ModelAlias: "mm-general"}
	got, err := svc.Route(context.Background(), req)
	require.NoError(t, err)
	require.Empty(t, got.SelectedAlias, "a refused override was answered with another route")
	require.Len(t, dec.records, 1)

	rec := dec.records[0]
	assert.Empty(t, rec.SelectedAlias, "the record claims a route that was never used")
	assert.Empty(t, rec.SelectedReasonCode, "the record explains a route that was never used")

	// The refusal is machine-readable too: the stable codes name the cause,
	// so a consumer does not have to read the prose to know why.
	codes := overrideCodesOf(t, rec.Payload)
	assert.True(t, codes.OverrideRequested, "the decision lost the fact that an override was requested")
	assert.False(t, codes.OverrideApplied, "the decision claims the refused override was applied")
	assert.True(t, codes.OverrideRejected, "the decision did not flag the refused override")
	assert.Equal(t, string(routing.ReasonOverrideAffinityConflict), codes.OverrideReasonCode, "the refusal names the wrong cause")
	assert.Equal(t, string(routing.ReasonOverrideAffinityConflict), codes.NoRouteReasonCode, "the no-route code does not match the override refusal")
}

func (f *fakeState) BudgetCounts(context.Context, budget.Period) (store.BudgetCounts, error) {
	return store.BudgetCounts{Providers: map[string]int64{}, Models: map[string]int64{}}, nil
}
