package discovery

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gazon1/quota-router/internal/settings"
)

// A refresh the store refused is not published.
//
// The store is the one that decides which refresh of a provider is the
// state: two refreshes of one provider are ordered by the moment they asked
// for the listing, and the older one is refused when the newer one is
// already on the disk. The service has to believe the store: a listing that
// was refused is not published, or the snapshot and the database would
// describe two different states.
//
// The two refreshes are ordered with a gate and not with a sleep: the older
// refresh waits for the answer of the server, the newer one lands in the
// meantime, and the older one is answered afterwards.
func TestARefreshTheStoreRefusedIsNotPublished(t *testing.T) {
	st := observedStore(t)
	cat := operatorCatalogue()
	cat.Entitlements = map[string]map[string]settings.Entitlement{
		"p": {"fast": settings.EntitlementGranted},
	}

	// The clock of the test. The moment of an observation is read from it,
	// and the test moves it between the two refreshes.
	var clock atomic.Int64
	base := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	clock.Store(base.UnixNano())

	service := NewService(st, nil, cat, Options{}, nil)
	service.now = func() time.Time { return time.Unix(0, clock.Load()).UTC() }

	// The older refresh: the server holds its answer until the test lets it
	// go.
	older, entered, release := gatedListing(t, []string{"slow"})
	newerModels := []string{"fast"}
	newer := listingOf(t, &newerModels)

	olderDone := make(chan error, 1)
	go func() {
		olderDone <- service.Refresh(context.Background(), Target{Provider: "p", Fetcher: slowFetcher(older)})
	}()
	<-entered

	// The newer refresh lands while the older one is still waiting.
	clock.Store(base.Add(time.Minute).UnixNano())
	if err := service.Refresh(context.Background(), Target{Provider: "p", Fetcher: fetcher(newer)}); err != nil {
		t.Fatalf("the newer refresh: %v", err)
	}

	// The older refresh is answered now. Its observation is the older one,
	// so the store refuses it.
	release()
	if err := <-olderDone; err != nil {
		t.Fatalf("the older refresh: %v", err)
	}

	status := providerOf(t, service.Status(), "p")
	if contains(status.Models, "slow") {
		t.Errorf("the published snapshot holds the listing of the refresh the store refused: models = %v", status.Models)
	}
	if !contains(status.Models, "fast") {
		t.Errorf("the published snapshot lost the listing of the newer refresh: models = %v", status.Models)
	}

	// The database and the snapshot describe one state.
	entries, err := st.DiscoveryEntries(context.Background())
	if err != nil {
		t.Fatalf("read the observed entries: %v", err)
	}
	for _, entry := range entries["p"] {
		if entry.ModelID == "slow" {
			t.Errorf("the store holds the model of the refresh it refused: %+v", entries["p"])
		}
	}
}

// slowFetcher reads a listing that the test holds back, so the refresh is
// not answered before the test lets it go.
func slowFetcher(server *httptest.Server) *Fetcher {
	return &Fetcher{URL: server.URL + "/v1/models", Key: "provider-key", Timeout: 30 * time.Second}
}

// gatedListing serves one listing and holds the answer until the test lets
// it go.
//
// The returned channel is closed when the request arrives, so the test knows
// that the refresh asked for the listing, and the returned function lets the
// answer go.
func gatedListing(t *testing.T, models []string) (*httptest.Server, <-chan struct{}, func()) {
	t.Helper()
	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce sync.Once
	var releaseOnce sync.Once
	letGo := func() { releaseOnce.Do(func() { close(release) }) }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		enterOnce.Do(func() { close(entered) })
		<-release
		items := make([]map[string]any, 0, len(models))
		for _, id := range models {
			items = append(items, map[string]any{"id": id})
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": items})
	}))
	// The cleanups run in the reverse order: the answer is let go before the
	// server is closed, so a test that fails early does not hang.
	t.Cleanup(server.Close)
	t.Cleanup(letGo)
	return server, entered, letGo
}
