// Package bifrostspike contains the deterministic Go-catalogue projection rule
// used by the Bifrost spike.
package bifrostspike

import (
	"fmt"
	"strings"
)

// ProjectDeployment maps a canonical Go catalogue model id to the
// instance-qualified Bifrost deployment identity. One provider instance is one
// account and one key, so the account suffix is part of the consumer identity.
func ProjectDeployment(canonicalModel, account string) (string, error) {
	provider, model, ok := strings.Cut(strings.TrimSpace(canonicalModel), "/")
	if !ok || strings.TrimSpace(provider) == "" || strings.TrimSpace(model) == "" {
		return "", fmt.Errorf("canonical model %q must be <provider>/<model>", canonicalModel)
	}
	if strings.TrimSpace(account) == "" {
		return "", fmt.Errorf("account must not be empty")
	}
	return provider + "-account-" + account + "/" + model, nil
}
