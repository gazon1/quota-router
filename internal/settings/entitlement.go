package settings

// Entitlement is the permission of an account to use a model.
//
// It is a fact about the account of a provider, not about the provider, not
// about the model and not about the operator's catalogue. It is therefore
// represented apart from the observed presence of a model and from the
// operator's enablement of it: a model the provider lists is not thereby
// usable by the account, and a model the operator enabled is not thereby
// permitted.
//
// The three states are the whole of the contract, and every consumer reads
// them the same way:
//
//   - granted: the permission of the account was explicitly established. It
//     is the only state that authorizes.
//   - denied: the prohibition of the account was explicitly established. It
//     is the only state that forbids.
//   - unknown: the permission of the account was not established. It is the
//     honest state of a fact nobody established, and it authorizes nothing.
//
// An unknown entitlement is therefore never a positive authorization. What
// an unknown entitlement means for a model is the decision of the consumer,
// and every consumer says which one it makes: the observed catalogue of the
// discovery asks for an explicit confirmation and therefore reports no
// confirmation for an unknown entitlement, and it reports the policy of the
// operator in a field of its own, while the routing policy of the catalogue
// lets a model with an explicitly unknown entitlement out of the routing as
// well (see EntitlementVerdict.Allows). The entitlement nobody declared at
// all is a different fact, and it keeps the models of the catalogues that
// predate the entitlement.
type Entitlement string

const (
	// EntitlementUnknown means the entitlement of the account for the model
	// could not be established.
	EntitlementUnknown Entitlement = "unknown"
	// EntitlementGranted means the account may use the model.
	EntitlementGranted Entitlement = "granted"
	// EntitlementDenied means the account may not use the model.
	EntitlementDenied Entitlement = "denied"
)

// Grants reports whether the entitlement is explicitly granted. An unknown
// entitlement never grants anything.
func (e Entitlement) Grants() bool { return e == EntitlementGranted }

// Denies reports whether the entitlement is explicitly denied.
func (e Entitlement) Denies() bool { return e == EntitlementDenied }

// Unknown reports whether the permission of the account was not
// established. The absent entitlement is unknown as well: nobody declared
// it, so nobody established it.
func (e Entitlement) Unknown() bool { return NormalizeEntitlement(e) == EntitlementUnknown }

// NormalizeEntitlement maps the absent entitlement onto the unknown one, so
// that every consumer reads one state.
func NormalizeEntitlement(e Entitlement) Entitlement {
	if e == "" {
		return EntitlementUnknown
	}
	return e
}

// EntitlementVerdict is what the catalogue knows about the entitlement of
// the account for one model.
//
// It carries the state of the entitlement and whether the operator declared
// it at all. The two are different facts and they are kept apart: an
// entitlement nobody declared is not the same as an entitlement the operator
// declared as unknown. The first is a model of a catalogue that predates
// the entitlement, the second is a statement of the operator that the
// permission of the account was looked at and not established.
type EntitlementVerdict struct {
	// State is the state of the entitlement: granted, denied or unknown.
	State Entitlement
	// Declared reports whether the operator declared an entitlement for the
	// model at all.
	Declared bool
}

// Authorizes reports whether the permission of the account was explicitly
// established: only a declared and granted entitlement authorizes. An
// unknown entitlement never authorizes, whether it was declared or not.
func (v EntitlementVerdict) Authorizes() bool {
	return v.Declared && v.State == EntitlementGranted
}

// Forbids reports whether the prohibition of the account was explicitly
// established: only a declared and denied entitlement forbids.
func (v EntitlementVerdict) Forbids() bool {
	return v.Declared && v.State == EntitlementDenied
}

// Allows reports whether the entitlement of the account lets the model into
// the routing.
//
// An entitlement the operator declared is read as it was written: a granted
// one lets the model into the routing, a denied one keeps it out, and an
// explicitly unknown one keeps it out as well. An unknown entitlement is the
// honest state of a fact nobody established, and it is not a permission: a
// model whose entitlement nobody established does not become a routing
// candidate by the absence of a confirmation. Only an explicit grant is a
// permission (see EntitlementVerdict.Authorizes).
//
// An entitlement nobody declared keeps the behaviour of the configurations
// that predate the entitlement: the absence of the new field must not take a
// model of the operator out of the routing. This is the migration contract of
// the entitlement, and it is the only difference between the two kinds of
// unknown: the one nobody declared and the one the operator declared as
// unknown are two different facts, and the verdict keeps them apart through
// the field Declared.
//
// Allows and Authorizes answer two different questions and they are not
// merged: Allows asks what the entitlement permits in the routing, and
// Authorizes asks what the entitlement confirms about the account. The
// observed catalogue of the discovery asks for an explicit confirmation and
// reports no confirmation for a model whose entitlement is unknown, declared
// or not, and it reports the policy of the operator in a field of its own.
func (v EntitlementVerdict) Allows() bool {
	if !v.Declared {
		// A catalogue that predates the entitlement keeps its models: the
		// absence of the new field is not a statement about the account.
		return true
	}
	return v.State == EntitlementGranted
}
