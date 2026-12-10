package application

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
)

// newDecisionTicket issues an opaque, unguessable, bounded-lifetime handle for
// one routing decision. The LiteLLM plugin must present it to resolve the
// exact decision; there is no global "latest decision" fallback.
//
// A CSPRNG failure is returned to the caller instead of degrading to an empty
// or predictable ticket: routing must stop before it publishes a decision that
// cannot be correlated safely.
func newDecisionTicket() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate decision ticket: %w", err)
	}
	return hex.EncodeToString(b), nil
}
