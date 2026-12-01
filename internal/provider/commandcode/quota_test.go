package commandcode

import (
	"context"
	"testing"
	"time"

	"github.com/gazon1/quota-router/internal/quota"
	"github.com/stretchr/testify/assert"
)

// TestFetchReportsUnsupportedNotZero is the acceptance criterion of #11: with no
// documented quota API the result is UNKNOWN with a clear reason and no values.
// Zero remaining, AVAILABLE and any invented window all fail here.
func TestFetchReportsUnsupportedNotZero(t *testing.T) {
	snap, state := (&Adapter{}).Fetch(context.Background())

	got, reason := snap.State()
	assert.Equal(t, quota.QuotaUnknown, got)
	assert.Equal(t, quota.UnsupportedNoQuotaAPI, reason)
	assert.Nil(t, snap.Windows)
	assert.Equal(t, quota.ConfidenceNone, snap.Confidence)
	assert.Equal(t, Provider, snap.Provider)
	assert.Equal(t, Source, snap.Source)
	// Health must not borrow the quota verdict: nothing was probed, so it is
	// Unknown/NotProbed, never Unavailable or Exhausted.
	assert.Equal(t, quota.HealthUnknown, state.Health)
	assert.Equal(t, quota.ReasonNotProbed, state.Reason())
	assert.False(t, state.CooldownActive(time.Now()), "want no routing exclusion")
	// A freshness bound must not turn the refusal into a different diagnosis.
	for _, maxAge := range []time.Duration{time.Hour, 0, -time.Second} {
		got, reason := snap.StateAt(time.Now(), maxAge)
		assert.Equal(t, quota.QuotaUnknown, got, "StateAt(%s)", maxAge)
		assert.Equal(t, quota.UnsupportedNoQuotaAPI, reason, "StateAt(%s)", maxAge)
	}
}

// The "do not ship a speculative /alpha client" criterion holds for the health
// probe as well: the adapter has exactly one endpoint, the documented model
// listing, and no quota source is ever named. health_test.go checks which route
// the adapter asks; this checks that the quota source stays empty.
func TestNoQuotaSourceIsEverNamed(t *testing.T) {
	snap, _ := (&Adapter{}).Fetch(context.Background())
	assert.Equal(t, Source, snap.Source)
	assert.NotContains(t, snap.Source, "http")
}
