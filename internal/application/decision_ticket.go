package application

import (
	"crypto/rand"
	"encoding/hex"
)

// newDecisionTicket issues an opaque, unguessable, bounded-lifetime handle for
// one routing decision. The LiteLLM plugin must present it to resolve the
// exact decision; there is no global "latest decision" fallback.
func newDecisionTicket() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		// Fall back to a zero-ish value only if the CSPRNG fails; callers still
		// fail closed on mismatch.
		return ""
	}
	return hex.EncodeToString(b)
}
