package settings

import "strings"

// Capability is a verified capability claim. CapabilityUnknown is the zero value
// and means nobody verified it, which is weaker than CapabilityUnsupported.
type Capability string

const (
	CapabilityUnknown     Capability = ""
	CapabilitySupported   Capability = "supported"
	CapabilityUnsupported Capability = "unsupported"
)

// CapabilityUnknownLiteral is the spelling of the unknown state an operator
// may write in a configuration file. It is the same state as
// CapabilityUnknown, and the loader maps it onto the runtime one so that a
// consumer never has to know both spellings.
const CapabilityUnknownLiteral Capability = "unknown"

// NormalizeCapability maps the configured spelling of a capability onto the
// runtime one: the literal "unknown" and the absent value are the same
// state, and nothing else is changed.
func NormalizeCapability(c Capability) Capability {
	if c == CapabilityUnknownLiteral {
		return CapabilityUnknown
	}
	return c
}

// Supported reports whether the capability is explicitly supported. Unknown
// is not supported: an unverified capability never satisfies a requirement.
func (c Capability) Supported() bool { return c == CapabilitySupported }

// Unsupported reports whether the capability is explicitly unsupported.
func (c Capability) Unsupported() bool { return c == CapabilityUnsupported }

// Capabilities are what the upstream model was verified to support. Each
// field is tri-state and defaults to CapabilityUnknown, so a model that never
// claimed a capability is not treated as supporting it.
//
// They are a property of one model, never of the provider that serves it: a
// model of a provider that supports streaming does not stream because the
// provider does. They are also a property of the upstream, not of the
// gateway: an adapter that emulates a transport does not make the upstream
// support it, so the gateway's own capabilities live in GatewayCapabilities
// and are read apart from these.
type Capabilities struct {
	Streaming        Capability
	ToolCalling      Capability
	StructuredOutput Capability
}

// Model is one catalogue entry: the model an alias resolves to and what was
// verified about it. Nothing in the entry is discovered at runtime — the model
// id comes from the configuration and from the reference measured in
// docs/litellm-provider-compatibility.md. Provider and alias are not duplicated
// here: the provider is the prefix of Model and the alias is the map key.
type Model struct {
	// Model is LiteLLM's model_name, exactly "<provider>/<model>" as the proxy
	// lists and resolves it.
	Model string
	// Deployment is the exact LiteLLM deployment identity that appears in
	// RoutingContext.candidate_models: the deployment's litellm_params.model.
	// It is distinct from Model when the proxy serves the same deployment under
	// a routing alias such as "fast" or "free-coding". The alias publisher
	// rejects an enabled entry whose Deployment is empty.
	Deployment string
	// Enabled reports whether routing may use this entry. Absent means enabled,
	// so listing a model is enough to use it.
	Enabled *bool
	// ContextLimit is the verified input context window in tokens. Zero means
	// unverified; a request constraint never relies on it then.
	ContextLimit int
	Capabilities Capabilities
	// Tasks are the task classes this model is suitable for, for example
	// "coding" or "reasoning".
	Tasks []string
	// Unavailable is an optional recurring weekly schedule during which routing
	// must not select this model, in the model's own local time. Absent or empty
	// means no time-based restriction.
	Unavailable *Unavailable
}

// IsEnabled reports whether routing may use this entry. Listing a model is
// enough to use it; the field only exists to switch one off.
func (m Model) IsEnabled() bool { return m.Enabled == nil || *m.Enabled }

// Provider returns the provider prefix of the model id. It is derived rather
// than stored, so the entry cannot name two different providers at once.
func (m Model) Provider() string {
	p, _, _ := strings.Cut(m.Model, "/")
	return p
}

// Requirements are the capabilities and task classes a request needs.
type Requirements struct {
	Streaming        bool
	ToolCalling      bool
	StructuredOutput bool
	// Tasks are task classes the model must be suitable for; all are required.
	Tasks []string
}

// SatisfiedBy reports whether a model explicitly meets every requirement.
func (r Requirements) SatisfiedBy(m Model) bool {
	for _, req := range []struct {
		want bool
		have Capability
	}{
		{r.Streaming, m.Capabilities.Streaming},
		{r.ToolCalling, m.Capabilities.ToolCalling},
		{r.StructuredOutput, m.Capabilities.StructuredOutput},
	} {
		if req.want && !req.have.Supported() {
			return false
		}
	}
	for _, want := range r.Tasks {
		found := false
		for _, have := range m.Tasks {
			if have == want {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}
