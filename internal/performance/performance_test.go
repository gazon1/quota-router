package performance

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func ms(v int64) *int64 { return &v }

func obs(o Observation) Observation {
	if o.ObservedAt.IsZero() {
		o.ObservedAt = time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	}
	return o
}

func TestPercentileNearestRank(t *testing.T) {
	samples := []int64{10, 20, 30, 40, 100}
	assert.Equal(t, int64(30), *percentile(samples, 50), "p50 of 5 samples is the third")
	assert.Equal(t, int64(100), *percentile(samples, 95), "p95 of 5 samples is the fifth")
	assert.Equal(t, int64(10), *percentile([]int64{10, 20}, 50), "p50 of 2 samples is the first of the two")
	assert.Equal(t, int64(20), *percentile([]int64{10, 20}, 95), "p95 of 2 samples is the second")
	assert.Equal(t, int64(7), *percentile([]int64{7}, 95), "one sample is its own percentile")
	assert.Nil(t, percentile(nil, 50), "no samples is no percentile")
	// The result is always an observed value: nothing is interpolated.
	assert.NotNil(t, percentile([]int64{1, 2, 3}, 50))
}

func TestAnalyzeCountsLogicalRequestsNotAttempts(t *testing.T) {
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	report := Analyze([]Observation{
		obs(Observation{Provider: "minimax", Model: "m2", RequestID: "r1", Attempt: 1, Outcome: OutcomeFailed, ErrorClass: "timeout", ObservedAt: now.Add(-10 * time.Minute)}),
		obs(Observation{Provider: "minimax", Model: "m2", RequestID: "r1", Attempt: 2, Outcome: OutcomeCompleted, LatencyMS: ms(120), ObservedAt: now.Add(-9 * time.Minute)}),
	}, Options{Now: now, MinSamples: 1})

	require.Len(t, report.Groups, 1)
	g := report.Groups[0]
	assert.Equal(t, 1, g.Requests, "two attempts are one logical request")
	assert.Equal(t, 2, g.Attempts, "the attempts stay visible")
	assert.Equal(t, 1, g.Retried, "the retry stays visible")
	assert.Equal(t, 1, g.Completed, "the last attempt decides the outcome")
	assert.Equal(t, 0, g.Failed, "the retried failure is not a failed request")
	assert.Equal(t, int64(120), *g.LatencyP50)
}

func TestAnalyzeObservationWithoutRequestIDCountsAsItsOwnRequest(t *testing.T) {
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	report := Analyze([]Observation{
		obs(Observation{Provider: "p", Model: "m", Attempt: 1, Outcome: OutcomeCompleted, ObservedAt: now}),
		obs(Observation{Provider: "p", Model: "m", Attempt: 2, Outcome: OutcomeCompleted, ObservedAt: now}),
	}, Options{Now: now, MinSamples: 1})
	require.Len(t, report.Groups, 1)
	assert.Equal(t, 2, report.Groups[0].Requests, "without a request id the attempts cannot be grouped")
	assert.Equal(t, 0, report.Groups[0].Retried)
}

func TestAnalyzeOutcomeClasses(t *testing.T) {
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	var o []Observation
	classes := []OutcomeClass{OutcomeCompleted, OutcomeFailed, OutcomePartial, OutcomeCancelled, OutcomeAmbiguous, OutcomeUnknown}
	for i, c := range classes {
		o = append(o, obs(Observation{
			Provider: "p", Model: "m", RequestID: string(rune('a' + i)), Attempt: 1,
			Outcome: c, ObservedAt: now,
		}))
	}
	report := Analyze(o, Options{Now: now, MinSamples: 1})
	g := report.Groups[0]
	assert.Equal(t, 1, g.Completed)
	assert.Equal(t, 1, g.Failed)
	assert.Equal(t, 1, g.Partial)
	assert.Equal(t, 1, g.Cancelled)
	assert.Equal(t, 1, g.Ambiguous)
	assert.Equal(t, 1, g.Unknown)
	assert.Equal(t, 6, g.Requests)
	// Only the decided requests are in the error-rate denominator.
	assert.Equal(t, 2, g.ErrorDenominator)
	assert.Equal(t, 1, g.ErrorNumerator)
	require.NotNil(t, g.ErrorRate)
	assert.InDelta(t, 0.5, *g.ErrorRate, 1e-9)
}

func TestAnalyzeErrorRateWithoutDecidedRequestsIsNil(t *testing.T) {
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	report := Analyze([]Observation{
		obs(Observation{Provider: "p", Model: "m", RequestID: "a", Attempt: 1, Outcome: OutcomeCancelled, ObservedAt: now}),
	}, Options{Now: now, MinSamples: 1})
	assert.Nil(t, report.Groups[0].ErrorRate, "an undecided request is not a zero-error request")
	assert.Equal(t, 0, report.Groups[0].ErrorDenominator)
}

func TestAnalyzeMissingMeasurementIsMissingNotZero(t *testing.T) {
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	report := Analyze([]Observation{
		obs(Observation{Provider: "p", Model: "m", RequestID: "a", Attempt: 1, Outcome: OutcomeCompleted, ObservedAt: now}),
		obs(Observation{Provider: "p", Model: "m", RequestID: "b", Attempt: 1, Outcome: OutcomeCompleted, LatencyMS: ms(-5), ObservedAt: now}),
	}, Options{Now: now, MinSamples: 1})
	g := report.Groups[0]
	assert.Equal(t, 0, g.LatencySamples, "a negative measurement is not a sample")
	assert.Equal(t, 2, g.MissingLatency)
	assert.Nil(t, g.LatencyP50)
}

func TestAnalyzeInsufficientSamplesReportNoPercentile(t *testing.T) {
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	report := Analyze([]Observation{
		obs(Observation{Provider: "p", Model: "m", RequestID: "a", Attempt: 1, Outcome: OutcomeCompleted, LatencyMS: ms(100), ObservedAt: now}),
	}, Options{Now: now, MinSamples: 5})
	g := report.Groups[0]
	assert.Equal(t, StateInsufficientSamples, g.State)
	assert.Nil(t, g.LatencyP50, "a percentile below the sample minimum is not reported")
	assert.Equal(t, 1, g.LatencySamples, "the sample count stays visible")
	assert.NotEmpty(t, g.Reason)
}

func TestAnalyzeStaleDataIsNotPresentedAsCurrent(t *testing.T) {
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	var o []Observation
	for i := 0; i < 5; i++ {
		o = append(o, obs(Observation{
			Provider: "p", Model: "m", RequestID: string(rune('a' + i)), Attempt: 1,
			Outcome: OutcomeCompleted, LatencyMS: ms(100), ObservedAt: now.Add(-2 * time.Hour),
		}))
	}
	report := Analyze(o, Options{Now: now, MinSamples: 5, MaxAge: time.Hour})
	g := report.Groups[0]
	assert.Equal(t, StateStale, g.State)
	assert.Nil(t, g.LatencyP50)
	assert.Equal(t, 5, g.LatencySamples, "a large but old sample set is still visible")
	assert.Equal(t, 2*time.Hour, g.Age)
}

func TestAnalyzeFreshnessAndAge(t *testing.T) {
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	report := Analyze([]Observation{
		obs(Observation{Provider: "p", Model: "m", RequestID: "a", Attempt: 1, Outcome: OutcomeCompleted, ObservedAt: now.Add(-30 * time.Minute)}),
		obs(Observation{Provider: "p", Model: "m", RequestID: "b", Attempt: 1, Outcome: OutcomeCompleted, ObservedAt: now.Add(-5 * time.Minute)}),
	}, Options{Now: now, MinSamples: 1})
	g := report.Groups[0]
	assert.Equal(t, now.Add(-5*time.Minute), g.NewestObservation)
	assert.Equal(t, 5*time.Minute, g.Age)
}

func TestAnalyzeWindowExcludesOlderObservations(t *testing.T) {
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	report := Analyze([]Observation{
		obs(Observation{Provider: "p", Model: "m", RequestID: "a", Attempt: 1, Outcome: OutcomeCompleted, ObservedAt: now.Add(-3 * time.Hour)}),
		obs(Observation{Provider: "p", Model: "m", RequestID: "b", Attempt: 1, Outcome: OutcomeCompleted, ObservedAt: now.Add(-30 * time.Minute)}),
	}, Options{Now: now, Window: time.Hour, MinSamples: 1})
	assert.Equal(t, 1, report.Requests)
	assert.Equal(t, 1, report.Groups[0].Requests)
}

func TestAnalyzeFutureObservationIsNotPartOfTheWindow(t *testing.T) {
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	report := Analyze([]Observation{
		obs(Observation{Provider: "p", Model: "m", RequestID: "a", Attempt: 1, Outcome: OutcomeCompleted, ObservedAt: now.Add(time.Hour)}),
	}, Options{Now: now, MinSamples: 1})
	assert.Equal(t, 0, report.Requests)
	assert.Empty(t, report.Groups)
}

func TestAnalyzeUTCBucketBoundaries(t *testing.T) {
	// 23:30 UTC on 2 January and 00:15 UTC on 3 January are two hours and two
	// days, even though they are minutes apart.
	now := time.Date(2026, 1, 3, 1, 0, 0, 0, time.UTC)
	report := Analyze([]Observation{
		obs(Observation{Provider: "p", Model: "m", RequestID: "a", Attempt: 1, Outcome: OutcomeCompleted, LatencyMS: ms(100), ObservedAt: time.Date(2026, 1, 2, 23, 30, 0, 0, time.UTC)}),
		obs(Observation{Provider: "p", Model: "m", RequestID: "b", Attempt: 1, Outcome: OutcomeCompleted, LatencyMS: ms(100), ObservedAt: time.Date(2026, 1, 3, 0, 15, 0, 0, time.UTC)}),
	}, Options{Now: now, MinSamples: 1, Bucket: BucketHour})
	require.Len(t, report.Groups, 1)
	require.Len(t, report.Groups[0].Buckets, 2)
	assert.Equal(t, time.Date(2026, 1, 2, 23, 0, 0, 0, time.UTC), report.Groups[0].Buckets[0].Start)
	assert.Equal(t, time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC), report.Groups[0].Buckets[1].Start)

	daily := Analyze([]Observation{
		obs(Observation{Provider: "p", Model: "m", RequestID: "a", Attempt: 1, Outcome: OutcomeCompleted, ObservedAt: time.Date(2026, 1, 2, 23, 30, 0, 0, time.UTC)}),
		obs(Observation{Provider: "p", Model: "m", RequestID: "b", Attempt: 1, Outcome: OutcomeCompleted, ObservedAt: time.Date(2026, 1, 3, 0, 15, 0, 0, time.UTC)}),
	}, Options{Now: now, MinSamples: 1, Bucket: BucketDay})
	require.Len(t, daily.Groups[0].Buckets, 2)
	assert.Equal(t, time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC), daily.Groups[0].Buckets[0].Start)
	assert.Equal(t, time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC), daily.Groups[0].Buckets[1].Start)
}

func TestAnalyzeTaskClassBreakoutNeedsSamples(t *testing.T) {
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	var o []Observation
	for i := 0; i < 5; i++ {
		o = append(o, obs(Observation{Provider: "p", Model: "m", TaskClass: "coding", RequestID: "c" + string(rune('a'+i)), Attempt: 1, Outcome: OutcomeCompleted, LatencyMS: ms(100), ObservedAt: now}))
	}
	o = append(o, obs(Observation{Provider: "p", Model: "m", TaskClass: "routine", RequestID: "r1", Attempt: 1, Outcome: OutcomeCompleted, LatencyMS: ms(100), ObservedAt: now}))
	report := Analyze(o, Options{Now: now, MinSamples: 5})
	// The aggregate over all classes, plus the coding class that has enough
	// samples. The routine class has one sample and is not broken out.
	require.Len(t, report.Groups, 2)
	assert.Equal(t, "", report.Groups[0].TaskClass)
	assert.Equal(t, "coding", report.Groups[1].TaskClass)
	assert.Equal(t, 6, report.Groups[0].Requests)
	assert.Equal(t, 5, report.Groups[1].Requests)
}

func TestAnalyzeFilters(t *testing.T) {
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	o := []Observation{
		obs(Observation{Provider: "a", Model: "m1", TaskClass: "coding", RequestID: "1", Attempt: 1, Outcome: OutcomeCompleted, ObservedAt: now}),
		obs(Observation{Provider: "b", Model: "m2", TaskClass: "routine", RequestID: "2", Attempt: 1, Outcome: OutcomeCompleted, ObservedAt: now}),
	}
	assert.Len(t, Analyze(o, Options{Now: now, Provider: "a"}).Groups, 1)
	assert.Len(t, Analyze(o, Options{Now: now, Model: "m2"}).Groups, 1)
	assert.Len(t, Analyze(o, Options{Now: now, TaskClass: "coding"}).Groups, 1)
	assert.Len(t, Analyze(o, Options{Now: now}).Groups, 2)
}

func TestAnalyzeBoundsTheNumberOfGroups(t *testing.T) {
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	var o []Observation
	for i := 0; i < 10; i++ {
		o = append(o, obs(Observation{Provider: "p", Model: string(rune('a' + i)), RequestID: string(rune('a' + i)), Attempt: 1, Outcome: OutcomeCompleted, ObservedAt: now}))
	}
	report := Analyze(o, Options{Now: now, MaxGroups: 3})
	assert.Len(t, report.Groups, 3, "the report is bounded")
}

func TestAnalyzeIsDeterministic(t *testing.T) {
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	o := []Observation{
		obs(Observation{Provider: "b", Model: "m2", RequestID: "2", Attempt: 1, Outcome: OutcomeCompleted, LatencyMS: ms(20), ObservedAt: now}),
		obs(Observation{Provider: "a", Model: "m1", RequestID: "1", Attempt: 1, Outcome: OutcomeCompleted, LatencyMS: ms(10), ObservedAt: now}),
	}
	first := Analyze(o, Options{Now: now, MinSamples: 1})
	second := Analyze(o, Options{Now: now, MinSamples: 1})
	assert.Equal(t, first, second)
	assert.Equal(t, "a", first.Groups[0].Provider, "groups are sorted")
}

func TestClassOfMapsOutcomeVocabulary(t *testing.T) {
	assert.Equal(t, OutcomeCompleted, ClassOf("SUCCESS"))
	assert.Equal(t, OutcomeFailed, ClassOf("FAILED_BEFORE_FIRST_TOKEN"))
	assert.Equal(t, OutcomePartial, ClassOf("PARTIAL_STREAM"))
	assert.Equal(t, OutcomeCancelled, ClassOf("CANCELLED"))
	assert.Equal(t, OutcomeAmbiguous, ClassOf("AMBIGUOUS"))
	assert.Equal(t, OutcomeUnknown, ClassOf("UNKNOWN"))
	assert.Equal(t, OutcomeUnknown, ClassOf("something else"))
}

func TestMetricValueExposesTheContract(t *testing.T) {
	s := Summary{LatencySamples: 3, TTFTSamples: 2}
	v := int64(50)
	s.LatencyP50 = &v
	value, samples := s.MetricValue(MetricTotalLatency)
	require.NotNil(t, value)
	assert.Equal(t, 50.0, *value)
	assert.Equal(t, 3, samples)
	value, samples = s.MetricValue(MetricTTFT)
	assert.Nil(t, value)
	assert.Equal(t, 2, samples)
}

// TestStatisticsAreIndependent proves that every statistic has its own sample
// threshold. A group with enough latency samples but too few decided requests
// reports its latency percentiles and no error rate: the latency evidence is
// not gated by the error rate's denominator.
func TestStatisticsAreIndependent(t *testing.T) {
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	var o []Observation
	// 25 requests with a latency measurement, of which 5 completed and 20
	// ended as partial or cancelled.
	for i := 0; i < 25; i++ {
		outcome := OutcomePartial
		if i < 5 {
			outcome = OutcomeCompleted
		}
		o = append(o, obs(Observation{
			Provider: "p", Model: "m", RequestID: string(rune('a' + i)), Attempt: 1,
			Outcome: outcome, LatencyMS: ms(int64(100 + i)), ObservedAt: now,
		}))
	}
	report := Analyze(o, Options{Now: now, MinSamples: 20})
	require.Len(t, report.Groups, 1)
	g := report.Groups[0]

	assert.Equal(t, 25, g.LatencySamples)
	require.NotNil(t, g.LatencyP50, "the latency percentile was suppressed by the error rate's denominator")
	require.NotNil(t, g.LatencyP95)
	assert.Equal(t, int64(112), *g.LatencyP50, "the p50 of 25 samples is the 13th")
	assert.Equal(t, 5, g.ErrorDenominator, "the decided requests are the denominator")
	assert.Nil(t, g.ErrorRate, "the error rate has too few decided requests")
	assert.Equal(t, StateOK, g.State, "the group has a statistic to report")
}

// TestGroupStateNeedsEveryStatisticToBeMissing proves that the group state is
// the state of the group as a whole: a group whose latency reached the minimum
// is not "insufficient" because its error rate did not.
func TestGroupStateNeedsEveryStatisticToBeMissing(t *testing.T) {
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	report := Analyze([]Observation{
		obs(Observation{Provider: "p", Model: "m", RequestID: "a", Attempt: 1, Outcome: OutcomeCancelled, ObservedAt: now}),
	}, Options{Now: now, MinSamples: 5})
	g := report.Groups[0]
	assert.Equal(t, StateInsufficientSamples, g.State)
	assert.Nil(t, g.LatencyP50)
	assert.Nil(t, g.ErrorRate)
	assert.Contains(t, g.Reason, "no statistic reached")
}

// TestGroupLimitIsReported proves that the group limit is not silent: a report
// that cut groups off says so, and the groups that sort after the limit are
// missing from it. A report that hid that would read like a complete one.
func TestGroupLimitIsReported(t *testing.T) {
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	var o []Observation
	for i := 0; i < DefaultMaxGroups+1; i++ {
		o = append(o, obs(Observation{
			Provider: "p", Model: fmt.Sprintf("m%04d", i), RequestID: fmt.Sprintf("r%04d", i), Attempt: 1,
			Outcome: OutcomeCompleted, LatencyMS: ms(10), ObservedAt: now,
		}))
	}
	report := Analyze(o, Options{Now: now, MinSamples: 1})
	assert.True(t, report.GroupsTruncated, "the group limit was hit without saying so")
	assert.Len(t, report.Groups, DefaultMaxGroups, "the report holds more groups than the limit allows")

	// The last model sorts after the cutoff and is not in the report.
	for _, g := range report.Groups {
		assert.NotEqual(t, fmt.Sprintf("m%04d", DefaultMaxGroups), g.Model, "a group behind the cutoff is in the report")
	}

	// A report that fits keeps every group and says nothing about a limit.
	report = Analyze(o[:10], Options{Now: now, MinSamples: 1})
	assert.False(t, report.GroupsTruncated, "a report that fits was reported as truncated")
	assert.Len(t, report.Groups, 10)
}
