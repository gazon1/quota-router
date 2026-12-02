package commandcode

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gazon1/quota-router/internal/config"
	"github.com/gazon1/quota-router/internal/quota"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// probeServer is a server that answers the health probe with one status and
// records what it was asked.
type probeServer struct {
	*httptest.Server
	paths    []string
	authSeen []string
}

// The documented listing: an object with a list of models.
const listingBody = `{"object":"list","data":[{"id":"stealth/glyph-cluster:free","object":"model"}]}`

// newProbeServer starts a server that answers every request with status.
func newProbeServer(t *testing.T, status int) *probeServer {
	t.Helper()
	return newProbeServerWithBody(t, status, listingBody)
}

// newProbeServerWithBody starts a server that answers with status and body.
// The body is what tells a listing from a page of an intermediary, so most of
// the tests need to choose it.
func newProbeServerWithBody(t *testing.T, status int, body string) *probeServer {
	t.Helper()
	probe := &probeServer{}
	probe.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probe.paths = append(probe.paths, r.URL.Path)
		probe.authSeen = append(probe.authSeen, r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(probe.Close)
	return probe
}

// adapterFor builds an adapter that probes the given base URL.
func adapterFor(t *testing.T, base string, timeout time.Duration) *Adapter {
	t.Helper()
	a, err := New(config.Provider{BaseURL: base, APIKey: config.Secret("test-key")}, timeout)
	require.NoError(t, err)
	return a
}

// The health signal is independent of the quota verdict: a provider that
// answers the listing is healthy, and its subscription quota is still
// UNKNOWN/UnsupportedNoQuotaAPI. Neither signal is derived from the other.
func TestProbeAnswersHealthAndNeverQuota(t *testing.T) {
	probe := newProbeServer(t, http.StatusOK)
	a := adapterFor(t, probe.URL, 5*time.Second)

	snap, state := a.Fetch(context.Background())

	got, reason := snap.State()
	assert.Equal(t, quota.QuotaUnknown, got)
	assert.Equal(t, quota.UnsupportedNoQuotaAPI, reason)
	assert.Equal(t, quota.Healthy, state.Health)
	assert.Equal(t, quota.ReasonNone, state.Reason())
	assert.Equal(t, []string{modelsPath}, probe.paths, "the probe must ask the documented listing")
	assert.Equal(t, []string{"Bearer test-key"}, probe.authSeen)
}

// The probe asks the listing, never a quota route: a client that aimed at a
// balance or a usage endpoint would read a number this provider does not
// document.
func TestProbeNeverAsksAQuotaRoute(t *testing.T) {
	probe := newProbeServer(t, http.StatusOK)
	a := adapterFor(t, probe.URL, 5*time.Second)

	a.Fetch(context.Background())

	for _, path := range probe.paths {
		assert.NotContains(t, path, "quota")
		assert.NotContains(t, path, "balance")
		assert.NotContains(t, path, "usage")
	}
}

// Every failure of the probe excludes the provider: a provider that cannot
// answer the listing must not carry traffic, whatever the reason was.
func TestProbeFailuresExcludeTheProvider(t *testing.T) {
	cases := []struct {
		status int
		health quota.Health
		reason quota.HealthReason
	}{
		{http.StatusUnauthorized, quota.Unavailable, quota.ReasonAuthFailed},
		{http.StatusForbidden, quota.Unavailable, quota.ReasonAuthFailed},
		{http.StatusTooManyRequests, quota.Unavailable, quota.ReasonRateLimited},
		{http.StatusInternalServerError, quota.Unavailable, quota.ReasonServerError},
		{http.StatusBadGateway, quota.Unavailable, quota.ReasonServerError},
	}
	for _, c := range cases {
		t.Run(http.StatusText(c.status), func(t *testing.T) {
			probe := newProbeServer(t, c.status)
			a := adapterFor(t, probe.URL, 5*time.Second)

			snap, state := a.Fetch(context.Background())

			assert.Equal(t, c.health, state.Health)
			assert.Equal(t, c.reason, state.Reason())
			// The quota verdict does not move with the health one.
			got, reason := snap.State()
			assert.Equal(t, quota.QuotaUnknown, got)
			assert.Equal(t, quota.UnsupportedNoQuotaAPI, reason)
		})
	}
}

// A probe that times out and a probe that cannot reach the host both exclude
// the provider, and the reason tells the two apart.
func TestProbeTimeoutAndUnreachableExcludeTheProvider(t *testing.T) {
	t.Run("timeout", func(t *testing.T) {
		slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}))
		defer slow.Close()
		a := adapterFor(t, slow.URL, 100*time.Millisecond)

		_, state := a.Fetch(context.Background())

		assert.Equal(t, quota.Unavailable, state.Health)
		assert.Equal(t, quota.ReasonTimeout, state.Reason())
	})

	t.Run("unreachable", func(t *testing.T) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		address := listener.Addr().String()
		require.NoError(t, listener.Close())
		a := adapterFor(t, "http://"+address, 2*time.Second)

		_, state := a.Fetch(context.Background())

		assert.Equal(t, quota.Unavailable, state.Health)
		assert.Equal(t, quota.ReasonUnreachable, state.Reason())
	})
}

// A redirect is never followed: the provider key would travel to the place the
// redirect points at, and that place never passed the origin check. The
// redirect is an answer the probe cannot use, so the provider is excluded.
func TestARedirectIsNotFollowedAndNeverCarriesTheKey(t *testing.T) {
	var seen []string
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusOK)
	}))
	defer second.Close()

	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, second.URL+modelsPath, http.StatusTemporaryRedirect)
	}))
	defer first.Close()

	a := adapterFor(t, first.URL, 5*time.Second)
	_, state := a.Fetch(context.Background())

	assert.Equal(t, quota.Unavailable, state.Health)
	assert.Equal(t, quota.ReasonServerError, state.Reason())
	assert.Empty(t, seen, "the key reached the place the redirect pointed at")
}

// A provider without a credential is not probed at all: its health stays
// unknown, which excludes it from routing without claiming it is broken.
func TestAProviderWithoutACredentialIsNotProbed(t *testing.T) {
	probe := newProbeServer(t, http.StatusOK)
	a, err := New(config.Provider{BaseURL: probe.URL}, 5*time.Second)
	require.NoError(t, err)

	_, state := a.Fetch(context.Background())

	assert.Equal(t, quota.HealthUnknown, state.Health)
	assert.Equal(t, quota.ReasonNotProbed, state.Reason())
	assert.Empty(t, probe.paths, "the probe called the provider without a credential")
}

// The provider key may only travel to the documented host, or to loopback for
// tests and local interposition. A base URL of another origin fails at
// startup, so the key is never sent there.
func TestTheKeyMayOnlyTravelToTheDocumentedHost(t *testing.T) {
	for _, base := range []string{
		"https://example.com/provider/v1",
		"http://api.commandcode.ai/provider/v1",
		"https://api.commandcode.ai.evil.example/provider/v1",
		"https://user:pass@api.commandcode.ai/provider/v1",
	} {
		t.Run(base, func(t *testing.T) {
			_, err := New(config.Provider{BaseURL: base, APIKey: config.Secret("key")}, time.Second)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "providers."+Provider+".base_url")
			assert.NotContains(t, err.Error(), "key")
		})
	}
}

// The documented base URL is the default, so an operator who configures a key
// and nothing else still gets an observation.
func TestTheDocumentedBaseURLIsTheDefault(t *testing.T) {
	a, err := New(config.Provider{APIKey: config.Secret("key")}, time.Second)
	require.NoError(t, err)
	assert.Equal(t, DefaultBaseURL+modelsPath, a.url())
	assert.Equal(t, HealthSource, "GET "+a.url())
}

// A 2xx is only half of the answer: the body has to be the listing itself. An
// intermediary that answers 200 with a page of its own says nothing about the
// provider, so it must not let the provider into routing.
func TestAMalformedAnswerExcludesTheProvider(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"not json", "not a listing"},
		{"a page of html", "<html><body>proxy</body></html>"},
		{"a json object without models", `{"object":"list"}`},
		{"models that are not a list", `{"data":"stealth/glyph-cluster:free"}`},
		{"a model without an id", `{"object":"list","data":[{"object":"model"}]}`},
		{"a json array", `[{"id":"stealth/glyph-cluster:free"}]`},
		{"an object that calls itself an error", `{"object":"error","data":[{"id":"some-error-id"}]}`},
		{"an object without a kind", `{"data":[{"id":"stealth/glyph-cluster:free"}]}`},
		{"an object that calls itself something else", `{"object":"models","data":[{"id":"stealth/glyph-cluster:free"}]}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			probe := newProbeServerWithBody(t, http.StatusOK, c.body)
			a := adapterFor(t, probe.URL, 5*time.Second)

			_, state := a.Fetch(context.Background())

			assert.Equal(t, quota.Unavailable, state.Health)
			assert.Equal(t, quota.ReasonServerError, state.Reason())
		})
	}
}

// The listing itself is healthy: the provider answers and accepts the
// credential.
func TestTheListingIsHealthy(t *testing.T) {
	probe := newProbeServerWithBody(t, http.StatusOK, listingBody)
	a := adapterFor(t, probe.URL, 5*time.Second)

	_, state := a.Fetch(context.Background())

	assert.Equal(t, quota.Healthy, state.Health)
	assert.Equal(t, quota.ReasonNone, state.Reason())
}

// An empty listing is a listing: the provider answered and offers nothing.
func TestAnEmptyListingIsStillAListing(t *testing.T) {
	probe := newProbeServerWithBody(t, http.StatusOK, `{"object":"list","data":[]}`)
	a := adapterFor(t, probe.URL, 5*time.Second)

	_, state := a.Fetch(context.Background())

	assert.Equal(t, quota.Healthy, state.Health)
	assert.Equal(t, quota.ReasonNone, state.Reason())
}
