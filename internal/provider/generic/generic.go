// Package generic reports the quota of a provider this build has no adapter
// for.
//
// A provider without a documented quota API is not an error: the operator
// added a provider the catalogue knows nothing about, and the honest answer
// is that its subscription quota is unknown, not a number nobody measured.
// The health of such a provider is unknown too, because nothing observed it.
//
// The provider is still a provider: it can carry traffic when the operator
// opted it in, and its quota stays UNKNOWN in every snapshot and decision.
package generic

import (
	"context"
	"time"

	"github.com/gazon1/quota-router/internal/quota"
)

// Adapter reports one provider without a quota adapter.
type Adapter struct {
	// Provider is the name the observations are reported under.
	Provider string
}

// Fetch reports what one observation of the provider established: nothing.
// The quota is unknown because no quota source is documented, and the health
// is unknown because nobody observed the provider.
func (a Adapter) Fetch(ctx context.Context) (quota.Snapshot, quota.ProviderState) {
	at := time.Now().UTC()
	snap := quota.Failed(a.Provider, Source, at, quota.UnsupportedNoQuotaAPI)
	return snap, quota.NewProviderState(a.Provider, quota.HealthUnknown, quota.ReasonNotProbed, at)
}

// Source records that no quota source exists for this provider. It is never an
// inference endpoint: a successful completion says nothing about subscription
// quota.
const Source = "none: no documented subscription quota source for this provider"
