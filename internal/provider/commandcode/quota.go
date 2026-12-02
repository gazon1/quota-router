// Package commandcode reports Command Code subscription quota as UNKNOWN and
// observes the provider's health on its own.
//
// Issue #4, the P0 compatibility gate, verified that Command Code documents
// inference endpoints only: /chat/completions, /responses, /messages and /models
// on https://api.commandcode.ai/provider/v1. It established no documented
// subscription-quota endpoint, so issue #11 requires UNKNOWN with
// UnsupportedNoQuotaAPI instead of a speculative client.
//
// The /alpha routes recorded in docs/litellm-provider-compatibility.md answered
// 200 when probed, but they are undocumented and were not confirmed as permitted
// for automated polling. No quota client aims at them.
//
// Health is a different question from quota, and it has its own documented
// answer: the model listing GET /provider/v1/models needs no inference, no
// completion and no balance, so a provider that answers it is reachable and
// accepts the credential. Health therefore never borrows the quota verdict, and
// the absence of a quota API never turns into the absence of a health check:
// issue #125's unknown-quota opt-in carries a provider that was observed, not
// one nobody looked at.
package commandcode

import (
	"context"
	"net/http"
	"time"

	"github.com/gazon1/quota-router/internal/config"
	"github.com/gazon1/quota-router/internal/quota"
)

const (
	// Provider is the name these observations are reported under.
	Provider = "commandcode"
	// Source records that no quota source exists. It is never an inference
	// endpoint: a successful completion says nothing about subscription quota.
	Source = "none: no documented Command Code subscription quota source"
)

// Adapter observes Command Code: subscription quota as UNKNOWN, and provider
// health from the documented model listing.
//
// The zero value is usable and probes nothing: there is no base URL and no
// credential, so the provider's health stays unknown rather than being claimed
// either way.
type Adapter struct {
	// Client performs the probe; nil means http.DefaultClient.
	Client *http.Client
	// Timeout bounds one probe; zero uses polling.request_timeout (see New).
	Timeout time.Duration
	// BaseURL is the provider's base URL, for example
	// https://api.commandcode.ai/provider/v1. Empty means no probe is
	// configured at all, and the health of the provider stays unknown.
	BaseURL string
	// Key is the provider's API key. It is used for the health probe only:
	// there is no quota endpoint to ask. config.Secret keeps it out of logs
	// and formatted output.
	Key config.Secret
}

// New builds the adapter from the configured provider.
//
// A provider without a credential is not probed: there is nothing to ask, so
// the health stays unknown and the provider is excluded from routing, exactly
// as it was before a probe existed. A provider with a credential is probed at
// the documented base URL unless the configuration names another one.
//
// The base URL is checked against the documented host here, at startup, rather
// than at the first request: a base URL that would carry the provider key to
// another origin must fail the way the MiniMax adapter's does, not send the
// credential somewhere and report the result.
func New(p config.Provider, timeout time.Duration) (*Adapter, error) {
	if p.APIKey == "" {
		return &Adapter{Timeout: timeout}, nil
	}
	base := trimBase(p.BaseURL)
	if base == "" {
		base = DefaultBaseURL
	}
	if err := checkOrigin(base); err != nil {
		return nil, err
	}
	return &Adapter{BaseURL: base, Key: p.APIKey, Timeout: timeout}, nil
}

// Fetch reports what one observation of the provider established.
//
// Subscription quota stays UNKNOWN/UnsupportedNoQuotaAPI: there is no
// documented quota source, and no observation of health changes that.
//
// Health comes from the documented model listing and from nothing else. A
// provider that answers it is healthy; one that does not is unavailable with
// the reason that says why. UNKNOWN health is only ever the state of a
// provider that was not probed at all - it never becomes healthy by itself.
func (a *Adapter) Fetch(ctx context.Context) (quota.Snapshot, quota.ProviderState) {
	at := time.Now().UTC()
	snap := quota.Failed(Provider, Source, at, quota.UnsupportedNoQuotaAPI)
	if a.BaseURL == "" {
		// Nothing was probed: the provider may be perfectly reachable, so the
		// health is unknown rather than unavailable.
		return snap, quota.NewProviderState(Provider, quota.HealthUnknown, quota.ReasonNotProbed, at)
	}
	health, reason := a.probe(ctx)
	return snap, quota.NewProviderState(Provider, health, reason, at)
}
