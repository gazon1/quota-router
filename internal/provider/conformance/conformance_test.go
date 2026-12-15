// Package conformance checks the built-in provider definitions against the
// documented contracts of the providers (issue #225).
//
// The checks are deterministic: they use doubles instead of live credentials,
// so the CI proves that a definition names the documented endpoint, speaks the
// documented protocol and is authenticated the documented way. A definition
// that parses is not evidence, so every assertion here is about the contract
// and not about the shape of the file.
package conformance

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gazon1/quota-router/internal/config"
	"github.com/gazon1/quota-router/internal/discovery"
)

// builtin is the documented contract of one built-in provider.
type builtin struct {
	// provider is the name of the provider in the canonical configuration.
	provider string
	// inferenceBaseURL is the documented inference endpoint.
	inferenceBaseURL string
	// listingPath is the documented path of the model listing, relative to
	// the inference endpoint.
	listingPath string
	// listingURL is the documented listing endpoint in full.
	listingURL string
	// quotaURL is the documented quota endpoint in full. It is empty for a
	// provider that documents no quota API.
	quotaURL string
	// responsesStream reports whether the provider serves the native
	// Responses stream. Command Code does not: its stream corrupts the tool
	// echo of a real Codex CLI request.
	responsesStream bool
	// responses reports whether the provider serves the native Responses
	// surface. MiniMax does not: the support of the Responses surface of
	// MiniMax is unverified, so the request is translated into the chat
	// completion the provider documents instead.
	responses bool
}

// builtins are the providers the repository ships a definition for, with the
// contracts that were measured for them.
var builtins = []builtin{
	{
		provider:         "commandcode",
		inferenceBaseURL: "https://api.commandcode.ai/provider",
		listingPath:      "/v1/models",
		listingURL:       "https://api.commandcode.ai/provider/v1/models",
		// Command Code documents no subscription quota API, so there is no
		// quota surface to name: the quota of the provider stays unobserved.
		quotaURL:        "",
		responses:       true,
		responsesStream: false,
	},
	{
		provider:         "minimax",
		inferenceBaseURL: "https://api.minimax.io",
		listingPath:      "/v1/models",
		listingURL:       "https://api.minimax.io/v1/models",
		// The Token Plan quota lives on another host than the inference, which
		// is why the definition names both.
		quotaURL:        "https://www.minimax.io/v1/token_plan/remains",
		responses:       false,
		responsesStream: false,
	},
}

// canonicalConfig loads the canonical configuration of the deployment.
func canonicalConfig(t *testing.T) config.Config {
	t.Helper()
	t.Setenv(config.ConfigFileEnv, filepath.Join("..", "..", "..", "deploy", "bifrost-config.source.yaml"))
	cfg, err := config.Load()
	require.NoError(t, err)
	return cfg
}

// The definition of a built-in provider names the documented endpoints: the
// inference endpoint the clients use, the model listing the discovery reads
// and, where the provider documents one, the quota surface.
func TestTheDefinitionsNameTheDocumentedEndpoints(t *testing.T) {
	cfg := canonicalConfig(t)
	for _, want := range builtins {
		provider, known := cfg.Providers[want.provider]
		require.True(t, known, "the canonical source has no provider %q", want.provider)
		assert.Equal(t, want.inferenceBaseURL, provider.InferenceBaseURL, "provider %q names another inference endpoint", want.provider)
		assert.Equal(t, want.listingPath, provider.Discovery.Path, "provider %q names another listing path", want.provider)
		assert.Equal(t, want.listingURL, provider.InferenceBaseURL+provider.Discovery.Path, "provider %q does not name the documented listing", want.provider)
		assert.Equal(t, "bearer", provider.Discovery.Auth, "provider %q names another authentication shape", want.provider)
		if want.quotaURL == "" {
			assert.Empty(t, provider.BaseURL, "provider %q names a quota surface it does not document", want.provider)
			continue
		}
		assert.Equal(t, want.quotaURL, provider.BaseURL+"/token_plan/remains", "provider %q does not name the documented quota endpoint", want.provider)
	}
}

// The definition names the requests the provider may serve. A request that is
// not named is refused before it reaches the provider.
func TestTheDefinitionsNameTheSupportedRequests(t *testing.T) {
	cfg := canonicalConfig(t)
	for _, want := range builtins {
		provider := cfg.Providers[want.provider]
		assert.Equal(t, "openai", provider.Gateway.BaseProviderType, "provider %q speaks another protocol", want.provider)
		assert.True(t, provider.Gateway.AllowedRequests["chat_completion"], "provider %q may not serve a chat completion", want.provider)
		assert.True(t, provider.Gateway.AllowedRequests["chat_completion_stream"], "provider %q may not serve a streaming chat completion", want.provider)
		assert.Equal(t, want.responses, provider.Gateway.AllowedRequests["responses"], "provider %q serves another set of responses", want.provider)
		assert.True(t, provider.Gateway.AllowedRequests["list_models"], "provider %q may not serve a model listing", want.provider)
		assert.Equal(t, want.responsesStream, provider.Gateway.AllowedRequests["responses_stream"], "provider %q serves another set of requests", want.provider)
	}
}

// The listing is read the documented way: the provider key is presented as a
// bearer token, the listing sits at the documented path and the answer is the
// OpenAI-style listing the protocol speaks.
func TestTheListingIsReadWithTheDocumentedAuthentication(t *testing.T) {
	for _, want := range builtins {
		t.Run(want.provider, func(t *testing.T) {
			var (
				seenPath  string
				seenAuth  string
				seenCount int
			)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seenPath = r.URL.Path
				seenAuth = r.Header.Get("Authorization")
				seenCount++
				if seenAuth != "Bearer provider-key" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(map[string]any{
					"object": "list",
					"data":   []map[string]any{{"id": "model-a"}, {"id": "model-b"}},
				})
			}))
			defer server.Close()

			fetcher := &discovery.Fetcher{
				URL:     server.URL + want.listingPath,
				Key:     "provider-key",
				Timeout: 5 * time.Second,
			}
			models, err := fetcher.Fetch(context.Background())
			require.NoError(t, err)
			assert.Equal(t, []string{"model-a", "model-b"}, models)
			assert.Equal(t, want.listingPath, seenPath, "the listing was read at another path")
			assert.Equal(t, "Bearer provider-key", seenAuth, "the listing was read with another authentication shape")
			assert.Equal(t, 1, seenCount)
		})
	}
}

// The errors of the provider are named, so an operator knows what happened
// without the provider body and without a credential in the log.
func TestTheErrorsOfTheListingAreNamed(t *testing.T) {
	for _, want := range builtins {
		t.Run(want.provider, func(t *testing.T) {
			cases := []struct {
				status int
				body   string
				want   error
			}{
				{status: http.StatusUnauthorized, want: discovery.ErrAuth},
				{status: http.StatusForbidden, want: discovery.ErrAuth},
				{status: http.StatusTooManyRequests, want: discovery.ErrRateLimited},
				{status: http.StatusInternalServerError, want: discovery.ErrUnavailable},
				{status: http.StatusOK, body: `{"object":"error","message":"nope"}`, want: discovery.ErrMalformed},
				{status: http.StatusOK, body: `not json`, want: discovery.ErrMalformed},
			}
			for _, tc := range cases {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(tc.status)
					w.Write([]byte(tc.body))
				}))
				fetcher := &discovery.Fetcher{URL: server.URL + want.listingPath, Key: "provider-key", Timeout: 5 * time.Second}
				_, err := fetcher.Fetch(context.Background())
				server.Close()
				assert.True(t, errors.Is(err, tc.want), "status %d: error = %v, want %v", tc.status, err, tc.want)
			}
		})
	}
}

// A provider that lists the same model twice names one model, and a listing
// that comes in pages is read to the end: the pagination of the listing is
// part of the contract.
func TestTheListingIsReadToTheEnd(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		after := r.URL.Query().Get("after")
		if after != "" && after != "cursor-1" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		body := map[string]any{
			"object": "list",
			"data":   []map[string]any{{"id": "model-a"}},
		}
		if after == "" {
			body["next_cursor"] = "cursor-1"
		} else {
			body["data"] = []map[string]any{{"id": "model-a"}, {"id": "model-b"}}
		}
		json.NewEncoder(w).Encode(body)
	}))
	defer server.Close()

	fetcher := &discovery.Fetcher{URL: server.URL + "/v1/models", Key: "provider-key", Timeout: 5 * time.Second}
	models, err := fetcher.Fetch(context.Background())
	require.NoError(t, err)
	assert.Equal(t, []string{"model-a", "model-b"}, models)
}
