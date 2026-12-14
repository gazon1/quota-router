package discovery

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/gazon1/quota-router/internal/settings"
	"github.com/gazon1/quota-router/internal/store"
)

// listing serves a model listing. The pages are served in order and the
// cursor names the next page.
func listing(t *testing.T, pages [][]string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer provider-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		page := 0
		if after := r.URL.Query().Get("after"); after != "" {
			page = 1
		}
		if page >= len(pages) {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		models := make([]map[string]any, 0, len(pages[page]))
		for _, id := range pages[page] {
			models = append(models, map[string]any{"id": id})
		}
		body := map[string]any{"object": "list", "data": models}
		if page+1 < len(pages) {
			body["next_cursor"] = "next"
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(server.Close)
	return server
}

// fetcher of one test server.
func fetcher(server *httptest.Server) *Fetcher {
	return &Fetcher{URL: server.URL + "/v1/models", Key: "provider-key", Timeout: 5 * time.Second}
}

// catalogue is the operator's catalogue of one provider.
func catalogue() settings.Catalogue {
	return settings.Catalogue{
		ModelAliases: map[string]settings.Model{
			"free-coding": {Model: "commandcode/stealth/glyph-cluster:free"},
			"retired":     {Model: "commandcode/retired-model:free"},
		},
	}
}

// recordingStore remembers the refreshes it was given.
type recordingStore struct {
	mu        sync.Mutex
	refreshes []store.DiscoveryRefresh
}

func (s *recordingStore) SaveDiscovery(ctx context.Context, refresh store.DiscoveryRefresh) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refreshes = append(s.refreshes, refresh)
	return nil
}

func (s *recordingStore) DiscoveryStates(ctx context.Context) (map[string]store.DiscoveryState, error) {
	return map[string]store.DiscoveryState{}, nil
}

func (s *recordingStore) DiscoveryEntries(ctx context.Context) (map[string][]store.DiscoveryEntry, error) {
	return map[string][]store.DiscoveryEntry{}, nil
}

// A listing is read page by page, and a model the provider lists twice is
// one model.
func TestFetchReadsEveryPageAndCountsADuplicateOnce(t *testing.T) {
	server := listing(t, [][]string{{"a", "b"}, {"b", "c"}})
	models, err := fetcher(server).Fetch(context.Background())
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if len(models) != 3 || models[0] != "a" || models[1] != "b" || models[2] != "c" {
		t.Fatalf("models = %v, want the three models of the two pages", models)
	}
}

// An answer that is not a listing says nothing about the provider, so it is
// refused instead of guessed at.
func TestFetchRefusesAnAnswerThatIsNotAListing(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"object":"error","message":"nope"}`))
	}))
	defer server.Close()
	_, err := fetcher(server).Fetch(context.Background())
	if !errors.Is(err, ErrMalformed) {
		t.Fatalf("error = %v, want a malformed answer", err)
	}
}

// A refused credential and a rate limit are named, so a reader knows what
// happened without reading a provider body.
func TestFetchNamesTheRefusal(t *testing.T) {
	cases := []struct {
		status int
		want   error
	}{
		{http.StatusUnauthorized, ErrAuth},
		{http.StatusForbidden, ErrAuth},
		{http.StatusTooManyRequests, ErrRateLimited},
		{http.StatusInternalServerError, ErrUnavailable},
	}
	for _, tc := range cases {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.status)
		}))
		_, err := fetcher(server).Fetch(context.Background())
		server.Close()
		if !errors.Is(err, tc.want) {
			t.Fatalf("status %d: error = %v, want %v", tc.status, err, tc.want)
		}
	}
}

// A provider that stops answering keeps the listing of its last good refresh:
// a transient failure must not empty the catalogue.
func TestARefreshKeepsTheLastKnownGoodListing(t *testing.T) {
	var fail bool
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		degraded := fail
		mu.Unlock()
		if degraded {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"object": "list",
			"data":   []map[string]any{{"id": "stealth/glyph-cluster:free"}},
		})
	}))
	defer server.Close()

	sink := &recordingStore{}
	service := NewService(sink, nil, catalogue(), Options{Interval: time.Hour, Attempts: 1, StaleAfter: time.Hour}, nil)
	target := Target{Provider: "commandcode", Fetcher: &Fetcher{URL: server.URL + "/v1/models", Key: "provider-key", Timeout: time.Second}}

	if err := service.Refresh(context.Background(), target); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	status := service.Status().Providers
	if len(status) != 1 || status[0].State != StateOK || len(status[0].Models) != 1 {
		t.Fatalf("status = %+v, want one provider with one model", status)
	}

	mu.Lock()
	fail = true
	mu.Unlock()
	if err := service.Refresh(context.Background(), target); err == nil {
		t.Fatal("the refresh reported success although the provider failed")
	}
	status = service.Status().Providers
	if status[0].State != StateDegraded || status[0].Error != "unavailable" {
		t.Fatalf("status = %+v, want a degraded provider with a closed reason", status[0])
	}
	if len(status[0].Models) != 1 {
		t.Fatalf("the last known good listing was lost: %+v", status[0])
	}
	// A failed refresh does not replace the models of the last good one.
	if len(sink.refreshes) != 2 || sink.refreshes[1].Established {
		t.Fatalf("refreshes = %+v, want the second one to keep the last good listing", sink.refreshes)
	}
}

// The catalogue is authoritative: a model the provider no longer lists is
// reported as missing and stays in the catalogue, and a model the provider
// lists and the catalogue does not name is a candidate that is not routable.
func TestTheCatalogueIsAuthoritative(t *testing.T) {
	server := listing(t, [][]string{{"stealth/glyph-cluster:free", "brand-new-model"}})
	sink := &recordingStore{}
	service := NewService(sink, nil, catalogue(), Options{Interval: time.Hour, Attempts: 1}, nil)
	target := Target{Provider: "commandcode", Fetcher: fetcher(server)}

	if err := service.Refresh(context.Background(), target); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	status := service.Status().Providers[0]
	if len(status.Confirmed) != 1 || status.Confirmed[0] != "stealth/glyph-cluster:free" {
		t.Fatalf("confirmed = %v, want the model both the catalogue and the provider name", status.Confirmed)
	}
	if len(status.Missing) != 1 || status.Missing[0] != "retired-model:free" {
		t.Fatalf("missing = %v, want the catalogue model the provider does not list", status.Missing)
	}
	if len(status.Candidates) != 1 || status.Candidates[0] != "brand-new-model" {
		t.Fatalf("candidates = %v, want the discovered model the catalogue does not name", status.Candidates)
	}
}

// The published snapshot is replaced as a whole: a reader sees either the
// previous complete snapshot or the next one.
func TestTheSnapshotIsPublishedAsAWhole(t *testing.T) {
	server := listing(t, [][]string{{"a"}, {"b"}})
	sink := &recordingStore{}
	service := NewService(sink, nil, settings.Catalogue{}, Options{Interval: time.Hour, Attempts: 1}, nil)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				service.Refresh(context.Background(), Target{Provider: "commandcode", Fetcher: fetcher(server)})
			}
		}()
	}
	wg.Wait()

	snapshot := service.Status()
	if len(snapshot.Providers) != 1 {
		t.Fatalf("providers = %v, want exactly one provider", snapshot.Providers)
	}
	if snapshot.Providers[0].State != StateOK {
		t.Fatalf("state = %q, want a published provider that answered", snapshot.Providers[0].State)
	}
}

// One refresh is bounded: a provider that never answers costs one attempt and
// not the availability of the controller.
func TestARefreshIsBounded(t *testing.T) {
	// The provider never answers on its own: it waits for the request to be
	// cancelled, so the test checks the bound of the request and not the
	// speed of the machine it runs on.
	cancelled := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
		close(cancelled)
	}))
	defer server.Close()

	service := NewService(&recordingStore{}, nil, settings.Catalogue{}, Options{Interval: time.Hour, Attempts: 1}, nil)
	target := Target{Provider: "commandcode", Fetcher: &Fetcher{URL: server.URL + "/v1/models", Timeout: 100 * time.Millisecond}}

	if err := service.Refresh(context.Background(), target); err == nil {
		t.Fatal("the refresh reported success although the provider never answered")
	}
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("the request was not ended by the timeout of the request")
	}
	if state := service.Status().Providers[0].State; state != StateDegraded {
		t.Fatalf("state = %q, want a degraded provider", state)
	}
}

// A refresh that fails on a malformed answer is not retried: the provider
// answered, and it answered with something that is not a listing.
func TestAMalformedAnswerIsNotRetried(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Write([]byte(`{"object":"error"}`))
	}))
	defer server.Close()

	service := NewService(&recordingStore{}, nil, settings.Catalogue{}, Options{Interval: time.Hour, Attempts: 3}, nil)
	service.wait = func(ctx context.Context, d time.Duration) bool { return true }
	if err := service.Refresh(context.Background(), Target{Provider: "commandcode", Fetcher: fetcher(server)}); err == nil {
		t.Fatal("the refresh reported success although the answer was not a listing")
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want a single attempt for a malformed answer", calls)
	}
}

// A listing that names no model is refused: a provider that lists models
// does not suddenly list none, and the working catalogue must survive it.
func TestAnEmptyListingKeepsTheLastKnownGoodListing(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": []map[string]any{}})
	}))
	defer server.Close()

	sink := &recordingStore{}
	service := NewService(sink, nil, settings.Catalogue{}, Options{Interval: time.Hour, Attempts: 1}, nil)
	target := Target{Provider: "commandcode", Fetcher: fetcher(server)}

	if err := service.Refresh(context.Background(), target); err == nil {
		t.Fatal("the refresh reported success although the listing was empty")
	}
	status := service.Status().Providers[0]
	if status.State != StateDegraded || status.Error != "empty_listing" {
		t.Fatalf("status = %+v, want a degraded provider with a closed reason", status)
	}
	if len(status.Models) != 0 {
		t.Fatalf("models = %v, want no model published for an empty listing", status.Models)
	}
}

// A rate limit is transient, so it is retried inside the budget of one
// refresh; the refresh then fails with the closed reason of the limit.
func TestARateLimitIsRetriedAndThenReported(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()

	service := NewService(&recordingStore{}, nil, settings.Catalogue{}, Options{Interval: time.Hour, Attempts: 3}, nil)
	service.wait = func(ctx context.Context, d time.Duration) bool { return true }
	if err := service.Refresh(context.Background(), Target{Provider: "commandcode", Fetcher: fetcher(server)}); err == nil {
		t.Fatal("the refresh reported success although the provider refused the request")
	}
	if calls != 3 {
		t.Fatalf("calls = %d, want the three attempts of the refresh", calls)
	}
	if status := service.Status().Providers[0]; status.Error != "rate_limited" {
		t.Fatalf("status = %+v, want the rate limit as the reason", status)
	}
}

// The service refreshes at startup and then on every interval, and it stops
// when the context ends: the refresh is a background job, not a startup step
// that blocks the controller.
func TestTheServiceRefreshesAtStartupAndThenPeriodically(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{
			"object": "list",
			"data":   []map[string]any{{"id": "a"}},
		})
	}))
	defer server.Close()

	service := NewService(&recordingStore{}, nil, settings.Catalogue{}, Options{Interval: time.Hour, Attempts: 1}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	waits := 0
	service.wait = func(ctx context.Context, d time.Duration) bool {
		mu.Lock()
		waits++
		mu.Unlock()
		if waits == 3 {
			// The third wait ends the loop, so the test does not sleep.
			cancel()
			return false
		}
		return true
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		service.loop(ctx, Target{Provider: "commandcode", Fetcher: fetcher(server)})
	}()
	<-done

	mu.Lock()
	defer mu.Unlock()
	if calls != 3 {
		t.Fatalf("calls = %d, want one refresh at startup and one per interval", calls)
	}
}

// A listing that is older than the freshness bound is stale: the status says
// so, and the listing itself stays in place.
func TestAnOldListingIsReportedAsStale(t *testing.T) {
	fail := true
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"object": "list",
			"data":   []map[string]any{{"id": "a"}},
		})
	}))
	defer server.Close()

	service := NewService(&recordingStore{}, nil, settings.Catalogue{}, Options{Interval: time.Hour, Attempts: 1, StaleAfter: time.Hour}, nil)
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	service.now = func() time.Time { return now }
	target := Target{Provider: "commandcode", Fetcher: fetcher(server)}

	fail = false
	if err := service.Refresh(context.Background(), target); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if status := service.Status().Providers[0]; status.Stale {
		t.Fatalf("status = %+v, want a fresh listing", status)
	}

	// Two hours later the provider is down: the listing is still the last
	// known good one, and it is older than the freshness bound.
	now = now.Add(2 * time.Hour)
	fail = true
	if err := service.Refresh(context.Background(), target); err == nil {
		t.Fatal("the refresh reported success although the provider failed")
	}
	status := service.Status().Providers[0]
	if !status.Stale {
		t.Fatalf("status = %+v, want a stale listing", status)
	}
	if len(status.Models) != 1 {
		t.Fatalf("models = %v, want the last known good listing", status.Models)
	}
}

// A restart does not start from nothing: the persisted listing of the last
// good refresh is published before the first refresh of the new run.
func TestThePersistedListingIsRestored(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	sink := &restoringStore{states: map[string]store.DiscoveryState{
		"commandcode": {Provider: "commandcode", State: "ok", LastSuccessAt: &now, LastAttemptAt: now},
	}, entries: map[string][]store.DiscoveryEntry{
		"commandcode": {{Provider: "commandcode", ModelID: "a", FirstSeenAt: now, LastSeenAt: now}},
	}}
	service := NewService(sink, nil, settings.Catalogue{}, Options{Interval: time.Hour, Attempts: 1, StaleAfter: 24 * time.Hour}, nil)
	service.now = func() time.Time { return now }

	if err := service.Restore(context.Background()); err != nil {
		t.Fatalf("restore: %v", err)
	}
	status := service.Status().Providers
	if len(status) != 1 {
		t.Fatalf("providers = %v, want the persisted provider", status)
	}
	if status[0].State != "ok" || len(status[0].Models) != 1 || status[0].Models[0] != "a" {
		t.Fatalf("status = %+v, want the persisted listing of the last good refresh", status[0])
	}
}

// restoringStore holds the persisted state of a previous run.
type restoringStore struct {
	recordingStore
	states  map[string]store.DiscoveryState
	entries map[string][]store.DiscoveryEntry
}

func (s *restoringStore) DiscoveryStates(ctx context.Context) (map[string]store.DiscoveryState, error) {
	return s.states, nil
}

func (s *restoringStore) DiscoveryEntries(ctx context.Context) (map[string][]store.DiscoveryEntry, error) {
	return s.entries, nil
}

// blockingStore is a store whose write blocks until the test releases it, so
// the test can see whether the service waits for the writes it started.
type blockingStore struct {
	recordingStore
	// started receives one value per write that reached the store.
	started chan struct{}
	// release unblocks the writes.
	release chan struct{}
	// err is the error the write fails with.
	err error
}

func (s *blockingStore) SaveDiscovery(ctx context.Context, refresh store.DiscoveryRefresh) error {
	s.started <- struct{}{}
	<-s.release
	return s.err
}

// Run owns the goroutines it starts: it returns only after every provider
// loop finished. A controller that closes its database while a refresh is
// still writing to it would lose the last known good listing.
func TestRunWaitsForEveryProviderLoop(t *testing.T) {
	sink := &blockingStore{started: make(chan struct{}, 4), release: make(chan struct{})}
	targets := []Target{
		{Provider: "commandcode", Fetcher: fetcher(listing(t, [][]string{{"a"}}))},
		{Provider: "minimax", Fetcher: fetcher(listing(t, [][]string{{"b"}}))},
	}
	service := NewService(sink, nil, settings.Catalogue{}, Options{Interval: time.Hour, Attempts: 1}, targets)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		service.Run(ctx)
	}()

	// Both providers reach the store.
	<-sink.started
	<-sink.started
	// The run must not be over while a refresh is still in flight.
	select {
	case <-done:
		t.Fatal("Run returned while the refreshes were still in flight")
	default:
	}
	cancel()
	close(sink.release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after the context was cancelled")
	}
}

// The context ends the request that is in flight: the provider does not have
// to answer for the refresh to stop.
func TestTheCancelledContextEndsTheRequest(t *testing.T) {
	cancelled := make(chan struct{})
	entered := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-r.Context().Done()
		close(cancelled)
	}))
	defer server.Close()

	service := NewService(&recordingStore{}, nil, settings.Catalogue{}, Options{Interval: time.Hour, Attempts: 3}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- service.Refresh(ctx, Target{Provider: "commandcode", Fetcher: &Fetcher{URL: server.URL, Timeout: 30 * time.Second}})
	}()

	// The request is in flight before the context ends, so the test checks
	// the cancellation and not a race with the start of the request.
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the request was never made")
	}
	cancel()
	select {
	case <-cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("the request was not ended by the cancelled context")
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("the refresh reported success although the request was cancelled")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the refresh did not end after the context was cancelled")
	}
}

// The backoff of a retry ends with the context: a cancelled refresh does not
// wait for the next attempt.
func TestTheCancelledContextEndsTheBackoff(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	service := NewService(&recordingStore{}, nil, settings.Catalogue{}, Options{Interval: time.Hour, Attempts: 3}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- service.Refresh(ctx, Target{Provider: "commandcode", Fetcher: &Fetcher{URL: server.URL, Timeout: time.Second}})
	}()

	// The first attempt fails and the refresh waits for the backoff. The
	// context ends while it waits.
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("the refresh reported success although the provider failed")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the refresh did not end after the context was cancelled")
	}
	if calls > 1 {
		t.Fatalf("calls = %d, want the cancelled refresh to stop after the first attempt", calls)
	}
}

// Two providers that refresh at the same time must both be in the snapshot:
// the update of one provider may not drop the result of the other.
func TestConcurrentRefreshesKeepEveryProvider(t *testing.T) {
	providers := []string{"commandcode", "minimax", "acme", "globex"}
	// The store holds every provider at its gate until all of them arrived,
	// so the publications that follow collide on purpose. Without the gate
	// the window between the load of the snapshot and the store of the next
	// one is a few instructions wide and the race rarely shows.
	//
	// Every round gets its own service: the snapshot of a round is read right
	// after its publications, so a lost update is visible and is not papered
	// over by the publications of a later round.
	for round := 0; round < 20; round++ {
		sink := &barrierStore{want: len(providers)}
		service := NewService(sink, nil, settings.Catalogue{}, Options{Interval: time.Hour, Attempts: 1}, nil)

		var wg sync.WaitGroup
		for _, name := range providers {
			wg.Add(1)
			go func(name string) {
				defer wg.Done()
				service.Refresh(context.Background(), Target{
					Provider: name,
					Fetcher:  fetcher(listing(t, [][]string{{name + "-model"}})),
				})
			}(name)
		}
		wg.Wait()

		snapshot := service.Status()
		if len(snapshot.Providers) != len(providers) {
			t.Fatalf("round %d: providers = %+v, want every refreshed provider in the snapshot", round, snapshot.Providers)
		}
		for _, status := range snapshot.Providers {
			if status.State != StateOK {
				t.Fatalf("round %d: status = %+v, want every provider to be published", round, status)
			}
		}
	}
}

// The publication of two providers at the same moment must not drop one of
// them. The two publications are released together and repeated, so the
// window between the load of the snapshot and the store of the next one is
// hit often enough to show a lost update.
func TestThePublicationOfTwoProvidersAtTheSameTimeKeepsBoth(t *testing.T) {
	for round := 0; round < 5000; round++ {
		service := NewService(nil, nil, settings.Catalogue{}, Options{Interval: time.Hour, Attempts: 1}, nil)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for _, name := range []string{"commandcode", "minimax"} {
			wg.Add(1)
			go func(name string) {
				defer wg.Done()
				<-start
				service.publish(ProviderStatus{Provider: name, State: StateOK})
			}(name)
		}
		close(start)
		wg.Wait()

		snapshot := service.Status()
		if len(snapshot.Providers) != 2 {
			t.Fatalf("round %d: providers = %+v, want both providers in the snapshot", round, snapshot.Providers)
		}
		for _, status := range snapshot.Providers {
			if status.State != StateOK {
				t.Fatalf("round %d: status = %+v, want both providers to be published", round, status)
			}
		}
	}
}

// barrierStore holds every write until the number of providers that have to
// meet at the gate arrived, and then lets them all through at once.
type barrierStore struct {
	recordingStore
	mu      sync.Mutex
	want    int
	arrived int
	gate    chan struct{}
}

func (s *barrierStore) SaveDiscovery(ctx context.Context, refresh store.DiscoveryRefresh) error {
	s.mu.Lock()
	if s.gate == nil {
		s.gate = make(chan struct{})
	}
	gate := s.gate
	s.arrived++
	if s.arrived >= s.want {
		// The last one at the gate opens it for everybody. The gate is a
		// channel and not a condition variable: the waiters are released at
		// the same moment, so the publications behind it really collide.
		s.arrived = 0
		s.gate = make(chan struct{})
		close(gate)
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()
	select {
	case <-gate:
	case <-ctx.Done():
	}
	return nil
}

// A listing that cannot be persisted is not published: the reader must not see
// a listing that a restart would lose.
func TestAPersistenceErrorKeepsThePreviousSnapshot(t *testing.T) {
	sink := &failingStore{err: errors.New("the database is gone")}
	service := NewService(sink, nil, settings.Catalogue{}, Options{Interval: time.Hour, Attempts: 1}, nil)
	target := Target{Provider: "commandcode", Fetcher: fetcher(listing(t, [][]string{{"a"}}))}

	if err := service.Refresh(context.Background(), target); err == nil {
		t.Fatal("the refresh reported success although the listing could not be persisted")
	}
	status := service.Status().Providers
	if len(status) != 1 {
		t.Fatalf("providers = %+v, want the provider of the failed refresh", status)
	}
	if status[0].State != StateDegraded {
		t.Fatalf("status = %+v, want a degraded provider: the listing was not persisted", status[0])
	}
	if len(status[0].Models) != 0 {
		t.Fatalf("models = %v, want no listing published: it was not persisted", status[0].Models)
	}
}

// A refresh that the shutdown cut short is not a failure of the provider:
// it writes nothing and publishes nothing, so the last known good listing
// stays as it is.
func TestACancelledRefreshChangesNothing(t *testing.T) {
	sink := &recordingStore{}
	service := NewService(sink, nil, settings.Catalogue{}, Options{Interval: time.Hour, Attempts: 3}, nil)
	target := Target{Provider: "commandcode", Fetcher: fetcher(listing(t, [][]string{{"a"}}))}

	if err := service.Refresh(context.Background(), target); err != nil {
		t.Fatalf("the first refresh failed: %v", err)
	}
	before := service.Status()
	writes := len(sink.refreshes)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := service.Refresh(ctx, target); err == nil {
		t.Fatal("the cancelled refresh reported success")
	}
	if len(sink.refreshes) != writes {
		t.Fatalf("the cancelled refresh wrote %d times, want no write at all", len(sink.refreshes)-writes)
	}
	after := service.Status()
	if len(after.Providers) != len(before.Providers) {
		t.Fatalf("providers = %+v, want the published snapshot unchanged", after.Providers)
	}
	for _, status := range after.Providers {
		if status.State != StateOK {
			t.Fatalf("status = %+v, want the provider to stay healthy", status)
		}
	}
}

// The listing of the last good refresh stays published when the next refresh
// cannot be persisted.
func TestAPersistenceErrorKeepsTheLastKnownGoodListing(t *testing.T) {
	sink := &failingStore{}
	service := NewService(sink, nil, settings.Catalogue{}, Options{Interval: time.Hour, Attempts: 1}, nil)
	target := Target{Provider: "commandcode", Fetcher: fetcher(listing(t, [][]string{{"a"}}))}

	if err := service.Refresh(context.Background(), target); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	sink.err = errors.New("the database is gone")
	if err := service.Refresh(context.Background(), target); err == nil {
		t.Fatal("the refresh reported success although the listing could not be persisted")
	}
	status := service.Status().Providers[0]
	if len(status.Models) != 1 || status.Models[0] != "a" {
		t.Fatalf("models = %v, want the listing of the last good refresh", status.Models)
	}
	if status.State != StateDegraded {
		t.Fatalf("status = %+v, want a degraded provider", status)
	}
}

// A store that recovers publishes the next listing again.
func TestARefreshAfterAPersistenceErrorPublishesAgain(t *testing.T) {
	sink := &failingStore{err: errors.New("the database is gone")}
	service := NewService(sink, nil, settings.Catalogue{}, Options{Interval: time.Hour, Attempts: 1}, nil)
	target := Target{Provider: "commandcode", Fetcher: fetcher(listing(t, [][]string{{"a"}}))}

	if err := service.Refresh(context.Background(), target); err == nil {
		t.Fatal("the refresh reported success although the listing could not be persisted")
	}
	sink.err = nil
	if err := service.Refresh(context.Background(), target); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	status := service.Status().Providers[0]
	if status.State != StateOK || len(status.Models) != 1 {
		t.Fatalf("status = %+v, want the persisted listing to be published", status)
	}
}

// failingStore is a store whose write fails on demand.
type failingStore struct {
	recordingStore
	mu  sync.Mutex
	err error
}

func (s *failingStore) SaveDiscovery(ctx context.Context, refresh store.DiscoveryRefresh) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// gatingStore holds every write but the first one at its gate, so a test can
// end the context while a write is in flight. The write that was held
// answers the way a store answers when the context it was given ends: it
// reports the cancellation instead of pretending that the listing was
// written.
type gatingStore struct {
	recordingStore
	// started receives one value per write that was held at the gate.
	started chan struct{}
	// release unblocks the held writes.
	release chan struct{}
}

func (s *gatingStore) SaveDiscovery(ctx context.Context, refresh store.DiscoveryRefresh) error {
	s.mu.Lock()
	s.refreshes = append(s.refreshes, refresh)
	held := len(s.refreshes) > 1
	s.mu.Unlock()
	if !held {
		return nil
	}
	s.started <- struct{}{}
	<-s.release
	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
}

// A refresh that the shutdown cut short while it was written changes
// nothing: the published snapshot stays as it is, and no failure state is
// written for a refresh that did not fail.
func TestACancelledWritePublishesNothing(t *testing.T) {
	sink := &gatingStore{started: make(chan struct{}, 1), release: make(chan struct{})}
	service := NewService(sink, nil, settings.Catalogue{}, Options{Interval: time.Hour, Attempts: 1}, nil)
	target := Target{Provider: "commandcode", Fetcher: fetcher(listing(t, [][]string{{"a"}}))}

	if err := service.Refresh(context.Background(), target); err != nil {
		t.Fatalf("the first refresh failed: %v", err)
	}
	before := service.Status()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- service.Refresh(ctx, target) }()

	// The write is in flight: the shutdown happens now.
	select {
	case <-sink.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the write never reached the store")
	}
	cancel()
	close(sink.release)

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("the cancelled refresh reported success")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the cancelled refresh did not return")
	}

	after := service.Status()
	if !reflect.DeepEqual(after, before) {
		t.Fatalf("the snapshot changed: %+v, want %+v", after, before)
	}
	for _, refresh := range sink.refreshes {
		if refresh.State.State == StateDegraded {
			t.Fatalf("the cancelled refresh wrote a failure state: %+v", refresh.State)
		}
	}
}

// cancelingTransport answers the request and then ends the context of the
// refresh, so the listing arrives and the context is already gone when the
// refresh looks at it.
type cancelingTransport struct {
	cancel context.CancelFunc
}

func (t *cancelingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	t.cancel()
	body := []byte(`{"object":"list","data":[{"id":"a"}]}`)
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(body)),
		Request:    r,
	}, nil
}

// A refresh whose context ended right after the listing arrived is not
// written and not published: the shutdown cut it short, and a refresh that
// was cut short is not a failure of the provider.
func TestACancelledRefreshAfterTheListingWritesNothing(t *testing.T) {
	sink := &recordingStore{}
	service := NewService(sink, nil, settings.Catalogue{}, Options{Interval: time.Hour, Attempts: 1}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	target := Target{Provider: "commandcode", Fetcher: &Fetcher{
		URL:     "http://provider.invalid/v1/models",
		Client:  &http.Client{Transport: &cancelingTransport{cancel: cancel}},
		Timeout: 5 * time.Second,
	}}

	err := service.Refresh(ctx, target)
	if len(sink.refreshes) != 0 {
		t.Fatalf("the cancelled refresh wrote %d times, want no write at all", len(sink.refreshes))
	}
	if status := service.Status().Providers; len(status) != 0 {
		t.Fatalf("providers = %+v, want the published snapshot to stay empty", status)
	}
	if err == nil {
		t.Fatal("the cancelled refresh reported success")
	}
}

// cancelingStore ends the context of the refresh inside the write and
// answers with the given error: the state is on the disk and the publication
// is still to come. An empty error is a write that succeeded.
type cancelingStore struct {
	recordingStore
	cancel context.CancelFunc
	err    error
}

func (s *cancelingStore) SaveDiscovery(ctx context.Context, refresh store.DiscoveryRefresh) error {
	s.mu.Lock()
	s.refreshes = append(s.refreshes, refresh)
	s.mu.Unlock()
	s.cancel()
	return s.err
}

// A refresh that is cancelled between the write and the publication still
// publishes the listing: the write is the end of the cancellable part of
// the operation, and a listing that is on the disk but not published would
// leave the readers with the previous listing until the next refresh.
func TestACancelledPublicationAfterTheWriteStillPublishes(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sink := &cancelingStore{cancel: cancel}
	service := NewService(sink, nil, settings.Catalogue{}, Options{Interval: time.Hour, Attempts: 1}, nil)
	target := Target{Provider: "commandcode", Fetcher: fetcher(listing(t, [][]string{{"a"}}))}

	err := service.Refresh(ctx, target)
	if len(sink.refreshes) != 1 {
		t.Fatalf("the refresh wrote %d times, want the one write of the listing", len(sink.refreshes))
	}
	status := service.Status().Providers
	if len(status) != 1 {
		t.Fatalf("providers = %+v, want the written listing to be published", status)
	}
	if status[0].State != StateOK || len(status[0].Models) != 1 {
		t.Fatalf("status = %+v, want the written listing to be published", status[0])
	}
	if err != nil {
		t.Fatalf("the refresh failed although the listing was written: %v", err)
	}
}

// failingCancellingStore answers a write with a real failure of the
// database and ends the context of the refresh in the same moment: the
// shutdown and the failure of the database happen together.
type failingCancellingStore struct {
	recordingStore
	cancel context.CancelFunc
	err    error
}

func (s *failingCancellingStore) SaveDiscovery(ctx context.Context, refresh store.DiscoveryRefresh) error {
	s.mu.Lock()
	s.refreshes = append(s.refreshes, refresh)
	s.mu.Unlock()
	s.cancel()
	return s.err
}

// A database that fails while the shutdown begins is a real failure and is
// reported as one: the state of the provider says that the listing could not
// be written, and the error of the refresh is the error of the database and
// not a cancellation.
func TestAPersistenceErrorBesideACancellationIsReported(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	databaseError := errors.New("the database is locked")
	sink := &failingCancellingStore{cancel: cancel, err: databaseError}
	service := NewService(sink, nil, settings.Catalogue{}, Options{Interval: time.Hour, Attempts: 1}, nil)
	target := Target{Provider: "commandcode", Fetcher: fetcher(listing(t, [][]string{{"a"}}))}

	err := service.Refresh(ctx, target)
	if err == nil {
		t.Fatal("the refresh reported success although the write failed")
	}
	if !errors.Is(err, databaseError) {
		t.Fatalf("the refresh reported %v, want the error of the database", err)
	}
	if errors.Is(err, context.Canceled) {
		t.Fatalf("the failure of the database was reported as a cancellation: %v", err)
	}
	status := service.Status().Providers
	if len(status) != 1 {
		t.Fatalf("providers = %+v, want the failure to be published", status)
	}
	if status[0].State != StateDegraded || status[0].Error != "persistence_failed" {
		t.Fatalf("status = %+v, want the provider to be reported as persistence_failed", status[0])
	}
}

// A write that was cut short by the shutdown is not a failure of the store:
// nothing is published and no failure state is written, so the last known
// good listing stays as it is.
func TestACancelledWriteWithoutAFailurePublishesNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sink := &cancelingStore{cancel: cancel, err: context.Canceled}
	service := NewService(sink, nil, settings.Catalogue{}, Options{Interval: time.Hour, Attempts: 1}, nil)
	target := Target{Provider: "commandcode", Fetcher: fetcher(listing(t, [][]string{{"a"}}))}

	err := service.Refresh(ctx, target)
	if err == nil {
		t.Fatal("the cancelled refresh reported success")
	}
	if status := service.Status().Providers; len(status) != 0 {
		t.Fatalf("providers = %+v, want the published snapshot to stay empty", status)
	}
	for _, refresh := range sink.refreshes {
		if refresh.State.State == StateDegraded {
			t.Fatalf("the cancelled refresh wrote a failure state: %+v", refresh.State)
		}
	}
}

// A failure state that the shutdown cut short is neither written nor
// published: a refresh that was cut short leaves no trace of itself, and
// the last known good listing stays as it is.
func TestACancelledFailureStateIsNotWritten(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sink := &cancelingStore{cancel: cancel, err: context.Canceled}
	service := NewService(sink, nil, settings.Catalogue{}, Options{Interval: time.Hour, Attempts: 1}, nil)
	target := Target{Provider: "commandcode", Fetcher: &Fetcher{URL: server.URL + "/v1/models", Timeout: 5 * time.Second}}

	if err := service.Refresh(ctx, target); err == nil {
		t.Fatal("the refresh reported success although the provider failed")
	}
	if status := service.Status().Providers; len(status) != 0 {
		t.Fatalf("providers = %+v, want the published snapshot to stay empty", status)
	}
}

// A database that refuses the failure state does not hide the failure of the
// provider: the provider is reported as degraded, so the operator sees that
// the last refresh did not establish a listing.
func TestAPersistenceErrorOfTheFailureStateIsPublished(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	sink := &failingStore{err: errors.New("the database is gone")}
	service := NewService(sink, nil, settings.Catalogue{}, Options{Interval: time.Hour, Attempts: 1}, nil)
	target := Target{Provider: "commandcode", Fetcher: &Fetcher{URL: server.URL + "/v1/models", Timeout: 5 * time.Second}}

	if err := service.Refresh(context.Background(), target); err == nil {
		t.Fatal("the refresh reported success although the provider failed")
	}
	status := service.Status().Providers
	if len(status) != 1 {
		t.Fatalf("providers = %+v, want the failure to be published", status)
	}
	if status[0].State != StateDegraded || status[0].Error != "unavailable" {
		t.Fatalf("status = %+v, want the provider to be reported as degraded", status[0])
	}
}

// A listing with more models than the limit is refused: a truncated listing
// would replace the models of the last good refresh and make the models that
// are missing from it look retired.
func TestAListingBeyondTheModelLimitIsRefused(t *testing.T) {
	models := make([]string, 0, maxModels+1)
	for i := 0; i <= maxModels; i++ {
		models = append(models, fmt.Sprintf("model-%d", i))
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"object": "list",
			"data":   modelsToData(models),
		})
	}))
	defer server.Close()

	fetcher := &Fetcher{URL: server.URL, Timeout: 5 * time.Second}
	if _, err := fetcher.Fetch(context.Background()); !errors.Is(err, ErrIncomplete) {
		t.Fatalf("error = %v, want the listing to be refused as incomplete", err)
	}
}

// A listing of exactly the allowed number of models is complete and is
// published.
func TestAListingOfExactlyTheModelLimitIsAccepted(t *testing.T) {
	models := make([]string, 0, maxModels)
	for i := 0; i < maxModels; i++ {
		models = append(models, fmt.Sprintf("model-%d", i))
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"object": "list",
			"data":   modelsToData(models),
		})
	}))
	defer server.Close()

	fetcher := &Fetcher{URL: server.URL, Timeout: 5 * time.Second}
	listed, err := fetcher.Fetch(context.Background())
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if len(listed) != maxModels {
		t.Fatalf("models = %d, want %d", len(listed), maxModels)
	}
}

// A provider that keeps naming a next page is refused after the last allowed
// page: the listing is incomplete and must not replace the last good one.
func TestAListingWithACursorAfterTheLastPageIsRefused(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		json.NewEncoder(w).Encode(map[string]any{
			"object":      "list",
			"data":        []map[string]any{{"id": fmt.Sprintf("model-%d", calls)}},
			"next_cursor": fmt.Sprintf("cursor-%d", calls),
		})
	}))
	defer server.Close()

	fetcher := &Fetcher{URL: server.URL, Timeout: 5 * time.Second}
	if _, err := fetcher.Fetch(context.Background()); !errors.Is(err, ErrIncomplete) {
		t.Fatalf("error = %v, want the listing to be refused as incomplete", err)
	}
	if calls != maxPages {
		t.Fatalf("calls = %d, want the %d allowed pages", calls, maxPages)
	}
}

// A provider that repeats a cursor does not make the refresh loop forever.
func TestARepeatedCursorStopsTheListing(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		json.NewEncoder(w).Encode(map[string]any{
			"object":      "list",
			"data":        []map[string]any{{"id": fmt.Sprintf("model-%d", calls)}},
			"next_cursor": "the-same-cursor",
		})
	}))
	defer server.Close()

	fetcher := &Fetcher{URL: server.URL, Timeout: 5 * time.Second}
	if _, err := fetcher.Fetch(context.Background()); !errors.Is(err, ErrIncomplete) {
		t.Fatalf("error = %v, want the listing to be refused as incomplete", err)
	}
	if calls > maxPages {
		t.Fatalf("calls = %d, want the listing to stop at the bound of %d pages", calls, maxPages)
	}
}

// A page that fails cancels the whole listing: the models of the pages that
// did answer are not published.
func TestAFailingPageCancelsTheWholeListing(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			json.NewEncoder(w).Encode(map[string]any{
				"object":      "list",
				"data":        []map[string]any{{"id": "a"}},
				"next_cursor": "next",
			})
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	sink := &recordingStore{}
	service := NewService(sink, nil, settings.Catalogue{}, Options{Interval: time.Hour, Attempts: 1}, nil)
	target := Target{Provider: "commandcode", Fetcher: &Fetcher{URL: server.URL, Timeout: 5 * time.Second}}

	if err := service.Refresh(context.Background(), target); err == nil {
		t.Fatal("the refresh reported success although a page failed")
	}
	status := service.Status().Providers[0]
	if len(status.Models) != 0 {
		t.Fatalf("models = %v, want no listing published: a page failed", status.Models)
	}
	if len(sink.refreshes) != 1 || sink.refreshes[0].Established {
		t.Fatalf("refreshes = %+v, want the failed listing not to be persisted", sink.refreshes)
	}
}

// modelsToData is the answer of a listing that names the given models.
func modelsToData(models []string) []map[string]any {
	data := make([]map[string]any, 0, len(models))
	for _, id := range models {
		data = append(data, map[string]any{"id": id})
	}
	return data
}
