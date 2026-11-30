package config

import "time"

// Shadow configures the thresholds of the shadow evaluation of the routing
// policy (issue #28).
//
// Shadow evaluation re-evaluates the policy on a separate branch and persists
// the hypothetical result next to the live decision. It never changes the
// alias the agent receives, never calls a provider, and never touches live
// state.
//
// Whether the evaluation runs is the routing mode (routing.mode): shadow mode
// runs it, manual and active mode do not. There is no second switch: a
// deployment that names manual or active behaves as if this section did not
// exist.
type Shadow struct {
	// MinObservationDuration is how long the observations must span before the
	// report may call the evidence sufficient. A shorter window is reported as
	// INSUFFICIENT_DATA, never as a pass.
	MinObservationDuration time.Duration `koanf:"min_observation_duration" validate:"gt=0"`
	// MinCorrelatedObservations is how many evaluations must be correlated to
	// an observed request before the report may call the evidence sufficient.
	// An uncorrelated or failed evaluation does not count towards it.
	MinCorrelatedObservations int `koanf:"min_correlated_observations" validate:"gt=0"`
}
