package settings

import "strings"

// Identity is the canonical identity of a routed request: the provider that
// serves it and the upstream model it resolves to. It is derived from the
// catalogue, never from a caller-supplied string, so two aliases that reach
// the same upstream model share one identity — and therefore one budget
// counter.
//
// The identity is not a display name and not a client alias: "fast" is an
// alias, "minimax/MiniMax-M2.7" is the canonical model id and
// "minimax-account-a/MiniMax-M2.7" is a deployment identity. The provider and the
// upstream model are the two stable ids the controller counts against.
type Identity struct {
	// Provider is the canonical provider id: the prefix of the model name.
	Provider string
	// Model is the canonical upstream model id: the rest of the model name.
	Model string
}

// Key returns the canonical key of the identity, "<provider>/<model>". It is
// the canonical model id the catalogue entry already carries, so a
// configuration names a model with the id it knows.
func (i Identity) Key() string {
	if i.Model == "" {
		return i.Provider
	}
	return i.Provider + "/" + i.Model
}

// ProviderScope returns the provider-wide identity: the same provider with no
// model. It is the scope a provider-wide limit is counted against.
func (i Identity) ProviderScope() Identity {
	return Identity{Provider: i.Provider}
}

// Identity returns the canonical identity of the catalogue entry: the
// provider is the prefix of the model name and the upstream model is the
// rest. An entry whose model name has no provider prefix has no identity;
// the loader rejects such a model name before this is called.
func (m Model) Identity() Identity {
	id, _ := ParseIdentity(m.Model)
	return id
}

// ParseIdentity splits a canonical model name into the provider and the
// upstream model it names. It reports false when the name has no provider
// prefix, which the loader rejects before anything reads an identity.
func ParseIdentity(modelName string) (Identity, bool) {
	provider, model, found := strings.Cut(modelName, "/")
	if !found || provider == "" || model == "" {
		return Identity{}, false
	}
	return Identity{Provider: provider, Model: model}, true
}
