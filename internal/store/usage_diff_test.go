package store

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// The comparison of a stored event with an incoming report is domain logic: it
// decides which fields the two disagree on and nothing else. These tests pin
// that decision without a database.
func TestUsageDiffsComparesTheFieldsOfTwoReports(t *testing.T) {
	observed := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	base := UsageRecord{
		RequestID: "req-1", Attempt: 1, SchemaVersion: EventSchemaVersion,
		Provider: "minimax", Model: "mm-fast", TaskClass: "coding", RouteSource: RouteController,
		InputTokens: intPtr(100), InputProvenance: TokenProxyReported,
		OutputTokens: intPtr(20), OutputProvenance: TokenProxyReported,
		Source: "agent", Outcome: OutcomeSuccess, ErrorClass: "", StreamState: StreamComplete,
		TTFTMS: int64Ptr(50), LatencyMS: int64Ptr(120), DecisionID: "dec-1",
		ObservedAt: observed, ObservedAtReported: true, ReceivedAt: observed.Add(time.Minute),
	}

	cases := []struct {
		name          string
		observedAtSet bool
		existing      func(*UsageRecord)
		incoming      func(*UsageRecord)
		want          []conflictDiff
	}{
		{
			name: "identical reports agree",
			want: nil,
		},
		{
			name:     "the arrival time is bookkeeping, not event content",
			incoming: func(u *UsageRecord) { u.ReceivedAt = observed.Add(72 * time.Hour) },
			want:     nil,
		},
		{
			name:          "an omitted observation timestamp is not a disagreement",
			observedAtSet: false,
			incoming: func(u *UsageRecord) {
				u.ObservedAt = observed.Add(time.Second)
				u.ObservedAtReported = false
			},
			want: nil,
		},
		{
			name:          "a reported observation timestamp that differs is a disagreement",
			observedAtSet: true,
			incoming:      func(u *UsageRecord) { u.ObservedAt = observed.Add(time.Second) },
			want: []conflictDiff{{
				field:         "observed_at",
				originalValue: ts(observed),
				incomingValue: ts(observed.Add(time.Second)),
			}},
		},
		{
			name:          "the origin of the observation timestamp is part of the event",
			observedAtSet: true,
			incoming:      func(u *UsageRecord) { u.ObservedAtReported = false },
			want: []conflictDiff{{
				field:         "observed_at_reported",
				originalValue: "reported",
				incomingValue: "server_stamped",
			}},
		},
		{
			name:          "a missing count is not a reported zero",
			observedAtSet: true,
			incoming:      func(u *UsageRecord) { u.InputTokens = intPtr(0) },
			want: []conflictDiff{{
				field:              "input_tokens",
				originalValue:      "100",
				originalProvenance: TokenProxyReported,
				incomingValue:      "0",
				incomingProvenance: TokenProxyReported,
			}},
		},
		{
			name:          "a reported zero is not a missing count",
			observedAtSet: true,
			existing: func(u *UsageRecord) {
				u.InputTokens = nil
				u.InputProvenance = ""
			},
			incoming: func(u *UsageRecord) { u.InputTokens = intPtr(0) },
			want: []conflictDiff{
				{
					field:              "input_tokens",
					originalValue:      "",
					incomingValue:      "0",
					incomingProvenance: TokenProxyReported,
				},
				{
					field:         "input_provenance",
					originalValue: "",
					incomingValue: string(TokenProxyReported),
				},
			},
		},
		{
			name:          "a different provenance is a disagreement of its own",
			observedAtSet: true,
			incoming:      func(u *UsageRecord) { u.InputProvenance = TokenAgentReported },
			want: []conflictDiff{{
				field:         "input_provenance",
				originalValue: string(TokenProxyReported),
				incomingValue: string(TokenAgentReported),
			}},
		},
		{
			name:          "a different provider is a disagreement",
			observedAtSet: true,
			incoming:      func(u *UsageRecord) { u.Provider = "anthropic" },
			want: []conflictDiff{{
				field:         "provider",
				originalValue: "minimax",
				incomingValue: "anthropic",
			}},
		},
		{
			name:          "a different schema version is a disagreement",
			observedAtSet: true,
			incoming:      func(u *UsageRecord) { u.SchemaVersion = EventSchemaVersion + 1 },
			want: []conflictDiff{{
				field:         "schema_version",
				originalValue: "1",
				incomingValue: "2",
			}},
		},
		{
			name:          "a different model is a disagreement",
			observedAtSet: true,
			incoming:      func(u *UsageRecord) { u.Model = "mm-slow" },
			want: []conflictDiff{{
				field:         "model",
				originalValue: "mm-fast",
				incomingValue: "mm-slow",
			}},
		},
		{
			name:          "a different task class is a disagreement",
			observedAtSet: true,
			incoming:      func(u *UsageRecord) { u.TaskClass = "routine" },
			want: []conflictDiff{{
				field:         "task_class",
				originalValue: "coding",
				incomingValue: "routine",
			}},
		},
		{
			name:          "a different route source is a disagreement",
			observedAtSet: true,
			incoming:      func(u *UsageRecord) { u.RouteSource = RouteManual },
			want: []conflictDiff{{
				field:         "route_source",
				originalValue: string(RouteController),
				incomingValue: string(RouteManual),
			}},
		},
		{
			name:          "a different output count is a disagreement",
			observedAtSet: true,
			incoming:      func(u *UsageRecord) { u.OutputTokens = intPtr(25) },
			want: []conflictDiff{{
				field:              "output_tokens",
				originalValue:      "20",
				originalProvenance: TokenProxyReported,
				incomingValue:      "25",
				incomingProvenance: TokenProxyReported,
			}},
		},
		{
			name:          "a different source is a disagreement",
			observedAtSet: true,
			incoming:      func(u *UsageRecord) { u.Source = "callback" },
			want: []conflictDiff{{
				field:         "source",
				originalValue: "agent",
				incomingValue: "callback",
			}},
		},
		{
			name:          "a different outcome is a disagreement",
			observedAtSet: true,
			incoming:      func(u *UsageRecord) { u.Outcome = OutcomeFailedBeforeFirstToken },
			want: []conflictDiff{{
				field:         "outcome",
				originalValue: string(OutcomeSuccess),
				incomingValue: string(OutcomeFailedBeforeFirstToken),
			}},
		},
		{
			name:          "a different error class is a disagreement",
			observedAtSet: true,
			incoming:      func(u *UsageRecord) { u.ErrorClass = ErrorTimeout },
			want: []conflictDiff{{
				field:         "error_class",
				originalValue: "",
				incomingValue: string(ErrorTimeout),
			}},
		},
		{
			name:          "a different stream state is a disagreement",
			observedAtSet: true,
			incoming:      func(u *UsageRecord) { u.StreamState = StreamInterrupted },
			want: []conflictDiff{{
				field:         "stream_state",
				originalValue: string(StreamComplete),
				incomingValue: string(StreamInterrupted),
			}},
		},
		{
			name:          "a different time to first token is a disagreement",
			observedAtSet: true,
			incoming:      func(u *UsageRecord) { u.TTFTMS = int64Ptr(80) },
			want: []conflictDiff{{
				field:         "ttft_ms",
				originalValue: "50",
				incomingValue: "80",
			}},
		},
		{
			name:          "a different latency is a disagreement",
			observedAtSet: true,
			incoming:      func(u *UsageRecord) { u.LatencyMS = int64Ptr(240) },
			want: []conflictDiff{{
				field:         "latency_ms",
				originalValue: "120",
				incomingValue: "240",
			}},
		},
		{
			name:          "a different decision is a disagreement",
			observedAtSet: true,
			incoming:      func(u *UsageRecord) { u.DecisionID = "dec-2" },
			want: []conflictDiff{{
				field:         "decision_id",
				originalValue: "dec-1",
				incomingValue: "dec-2",
			}},
		},
		{
			name:          "every differing field is reported, in a fixed order",
			observedAtSet: true,
			incoming: func(u *UsageRecord) {
				u.Provider = "anthropic"
				u.Model = "mm-slow"
				u.InputTokens = intPtr(0)
			},
			want: []conflictDiff{
				{
					field:         "provider",
					originalValue: "minimax",
					incomingValue: "anthropic",
				},
				{
					field:         "model",
					originalValue: "mm-fast",
					incomingValue: "mm-slow",
				},
				{
					field:              "input_tokens",
					originalValue:      "100",
					originalProvenance: TokenProxyReported,
					incomingValue:      "0",
					incomingProvenance: TokenProxyReported,
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			existing, incoming := base, base
			if tc.existing != nil {
				tc.existing(&existing)
			}
			if tc.incoming != nil {
				tc.incoming(&incoming)
			}
			assert.Equal(t, tc.want, usageDiffs(existing, incoming, tc.observedAtSet))
		})
	}
}
