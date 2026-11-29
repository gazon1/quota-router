// Package performance aggregates the canonical request/outcome events (#23)
// into bounded, descriptive performance summaries (issue #24).
//
// The package is pure: it reads observations and returns summaries. It knows
// nothing about SQL, about the routing policy and about how the observations
// were stored, so the routing domain can consume a summary without depending
// on the database.
//
// Three rules govern everything here, and they are the same rules the report
// prints:
//
//   - A logical request is counted once. A retry is a second attempt of one
//     request, not a second request: the outcome and the latency of a request
//     are the ones of its last attempt, and the attempt count keeps the retry
//     visible.
//   - A missing measurement is missing. It is excluded from the denominator of
//     the statistic it belongs to and counted as missing; it is never zero.
//   - Below the configured sample count, or older than the freshness bound, a
//     statistic is not reported at all. The group says why instead of showing
//     a number nobody should trust.
package performance

import (
	"math"
	"sort"
	"time"
)

// Metric names the measurement a summary describes. Time to first token and
// total latency are different measurements of different things and are never
// compared with each other.
type Metric string

const (
	// MetricTotalLatency is the duration of the whole attempt.
	MetricTotalLatency Metric = "total_latency"
	// MetricTTFT is the time until the first token arrived.
	MetricTTFT Metric = "ttft"
)

// Valid reports whether the metric is one of the documented measurements.
func (m Metric) Valid() bool { return m == MetricTotalLatency || m == MetricTTFT }

// OutcomeClass is how an attempt ended, grouped into the classes a report can
// count. The classes are mutually exclusive and none of them is a success by
// default: an attempt that was not decided is counted as unknown, not as a
// completed request.
type OutcomeClass string

const (
	// OutcomeCompleted means the response was delivered in full.
	OutcomeCompleted OutcomeClass = "completed"
	// OutcomeFailed means the attempt produced no output and failed.
	OutcomeFailed OutcomeClass = "failed"
	// OutcomePartial means part of the response was delivered and then stopped.
	OutcomePartial OutcomeClass = "partial"
	// OutcomeCancelled means the caller abandoned the attempt.
	OutcomeCancelled OutcomeClass = "cancelled"
	// OutcomeAmbiguous means the attempt may or may not have been served.
	OutcomeAmbiguous OutcomeClass = "ambiguous"
	// OutcomeUnknown means nobody said how the attempt ended.
	OutcomeUnknown OutcomeClass = "unknown"
)

// ClassOf maps a canonical event outcome (#23) onto its outcome class. An
// outcome the vocabulary does not know is unknown, never a failure.
func ClassOf(outcome string) OutcomeClass {
	switch outcome {
	case "SUCCESS":
		return OutcomeCompleted
	case "FAILED_BEFORE_FIRST_TOKEN":
		return OutcomeFailed
	case "PARTIAL_STREAM":
		return OutcomePartial
	case "CANCELLED":
		return OutcomeCancelled
	case "AMBIGUOUS":
		return OutcomeAmbiguous
	default:
		return OutcomeUnknown
	}
}

// Observation is one attempt of one request, as the canonical event (#23)
// reports it. It is the analysis input: the stored event is mapped onto this
// shape at the boundary, so the aggregation never reads a database row.
//
// A nil measurement is a measurement nobody took. It is never zero.
type Observation struct {
	// Provider and Model are the configured provider and model/alias the
	// attempt was served by. They are the grouping dimensions.
	Provider string
	Model    string
	// TaskClass is the bounded class of work, when the request named one.
	TaskClass string
	// RequestID identifies the logical request. Attempts of one request share
	// it. Empty means the reporter supplied none, so the attempt cannot be
	// grouped with its siblings and counts as its own request.
	RequestID string
	// Attempt numbers the attempt within the request, starting at 1.
	Attempt int
	// Outcome is the class the attempt ended in.
	Outcome OutcomeClass
	// ErrorClass is the normalized failure reason, empty for an attempt that
	// did not fail.
	ErrorClass string
	// LatencyMS is the measured total duration, nil when it was not measured.
	LatencyMS *int64
	// TTFTMS is the measured time to first token, nil when it was not measured.
	TTFTMS *int64
	// ObservedAt is when the source observed the attempt, in UTC.
	ObservedAt time.Time
}

// BucketSize is the width of one time bucket of the trend.
type BucketSize string

const (
	// BucketHour groups observations into UTC hours.
	BucketHour BucketSize = "hour"
	// BucketDay groups observations into UTC days.
	BucketDay BucketSize = "day"
)

// Valid reports whether the bucket size is one of the documented widths.
func (b BucketSize) Valid() bool { return b == BucketHour || b == BucketDay }

// State says how much a summary can be trusted. It is independent of the
// sample count: a large but old sample set is stale, and a fresh but tiny one
// is insufficient.
type State string

const (
	// StateOK means the group may be compared: at least one of its statistics
	// reached the configured minimum.
	StateOK State = "ok"
	// StateInsufficientSamples means none of the group's statistics reached the
	// configured minimum, so none of them is reported.
	StateInsufficientSamples State = "insufficient_samples"
	// StateStale means the newest observation is older than the freshness
	// bound, so no statistic is reported as current.
	StateStale State = "stale"
	// StateNoData means the group has no observation at all.
	StateNoData State = "no_data"
)

// Rules are the counting rules a report was produced with. They are printed
// with the report, because a number without its rule cannot be read.
type Rules struct {
	// Percentile names the percentile algorithm: nearest rank on the sorted
	// sample, no interpolation.
	Percentile string
	// Outlier names the outlier policy: every eligible sample is included,
	// nothing is trimmed or winsorized.
	Outlier string
	// Counting names the request counting rule: one logical request is counted
	// once, by its last attempt.
	Counting string
}

// DefaultRules are the rules Analyze applies. They are the only rules there
// are: the report states them instead of leaving them to the reader's
// assumption.
var DefaultRules = Rules{
	Percentile: "nearest-rank, no interpolation",
	Outlier:    "none: every eligible sample is included, nothing is trimmed",
	Counting:   "one logical request per (request_id), counted by its last attempt",
}

// Options are the parameters of one analysis. Every bound is explicit, and
// the zero value of a bound means "no limit of that kind" only where that is
// documented below.
type Options struct {
	// Now is the evaluation time. Zero means time.Now().UTC().
	Now time.Time
	// Window bounds the observation window. Zero means every supplied
	// observation counts.
	Window time.Duration
	// Bucket is the width of the trend buckets. Empty means no trend.
	Bucket BucketSize
	// MinSamples is the minimum number of samples a statistic needs before it
	// is reported. It applies to each statistic separately: the latency
	// percentiles, the TTFT percentiles and the error rate each need their own
	// minimum, and one statistic's samples never stand in for another's.
	MinSamples int
	// MaxAge bounds how old the newest observation of a group may be. Zero
	// means no freshness bound.
	MaxAge time.Duration
	// Provider, Model and TaskClass narrow the analysis. Empty matches any.
	Provider, Model, TaskClass string
	// MaxGroups bounds how many groups the report holds. Zero uses the
	// default.
	MaxGroups int
	// MaxBuckets bounds how many trend buckets one group holds. Zero keeps
	// every bucket of the group.
	MaxBuckets int
}

const (
	// DefaultMaxGroups bounds the report size.
	DefaultMaxGroups = 200
)

// Summary is the aggregated result of one group of observations.
//
// Every count is a count of logical requests unless its name says attempts.
// A measurement that was not taken is counted as missing and never as zero.
type Summary struct {
	// Provider, Model and TaskClass are the dimensions of the group. TaskClass
	// is empty for the aggregate over all task classes.
	Provider, Model, TaskClass string
	// Requests is the number of logical requests in the group.
	Requests int
	// Attempts is the number of attempts those requests took.
	Attempts int
	// Retried is the number of logical requests that took more than one
	// attempt.
	Retried int
	// Completed, Failed, Partial, Cancelled, Ambiguous and Unknown count the
	// logical requests by the class they ended in.
	Completed, Failed, Partial, Cancelled, Ambiguous, Unknown int
	// LatencySamples is the number of requests with a valid total-latency
	// measurement; LatencyP50 and LatencyP95 are its percentiles in
	// milliseconds. The percentiles are reported when the latency samples
	// reach the configured minimum and the group is fresh — and only then: the
	// latency statistic is not gated by the error rate's denominator or by any
	// other statistic.
	LatencySamples int
	LatencyP50     *int64
	LatencyP95     *int64
	// MissingLatency counts the requests whose latency was not measured.
	MissingLatency int
	// TTFTSamples, TTFTP50, TTFTP95 and MissingTTFT are the same for the time
	// to first token.
	TTFTSamples int
	TTFTP50     *int64
	TTFTP95     *int64
	MissingTTFT int
	// ErrorNumerator is the number of failed requests, ErrorDenominator the
	// number of requests whose outcome was decided (completed or failed).
	// ErrorRate is the quotient and is nil when the denominator is zero: an
	// undecided request is not a zero-error request.
	ErrorNumerator   int
	ErrorDenominator int
	ErrorRate        *float64
	// NewestObservation is when the most recent contributing attempt was
	// observed, and Age how long ago that was.
	NewestObservation time.Time
	// OldestObservation is when the oldest contributing attempt was observed.
	// Together with NewestObservation it says how far the evidence is spread
	// over time: a burst of requests in one minute and a steady stream over an
	// hour are different evidence, even when they hold the same number of
	// samples.
	OldestObservation time.Time
	Age               time.Duration
	// State says whether the group may be compared, and Reason says why not.
	// It is the state of the group as a whole: a group is
	// insufficient_samples when none of its statistics reached the configured
	// minimum, and a statistic that did reach it is reported even when another
	// one did not.
	State  State
	Reason string
	// Buckets is the trend of the group, oldest bucket first.
	Buckets []Bucket
}

// Bucket is one time bucket of a group's trend.
type Bucket struct {
	// Start is the UTC start of the bucket.
	Start time.Time
	// Requests, Completed and Failed count the logical requests in it.
	Requests, Completed, Failed int
	// LatencyP50 and LatencyP95 are the latency percentiles of the bucket in
	// milliseconds, nil when the bucket has too few samples to report them.
	LatencyP50, LatencyP95 *int64
	// Samples is the number of latency samples in the bucket.
	Samples int
}

// Report is the whole analysis: the window it covers, the rules it applied
// and one summary per group.
type Report struct {
	// GeneratedAt is when the report was produced, in UTC.
	GeneratedAt time.Time
	// WindowStart and WindowEnd bound the observation window. WindowEnd is
	// the evaluation time.
	WindowStart, WindowEnd time.Time
	// Bucket is the trend bucket width, empty when the report has no trend.
	Bucket BucketSize
	// Timezone names the timezone the buckets are cut in. It is always UTC:
	// the observations are stored in UTC and a report may present them in
	// another zone, but the buckets themselves are cut in UTC.
	Timezone string
	// Rules are the counting, percentile and outlier rules that were applied.
	Rules Rules
	// Groups holds one summary per provider/model group, sorted by provider
	// and model.
	Groups []Summary
	// Observations is the number of observations the analysis read.
	Observations int
	// Requests is the number of logical requests those observations describe.
	Requests int
	// Truncated reports that the read hit its limit, so the report describes
	// the newest events of the window rather than all of them.
	Truncated bool
	// GroupsTruncated reports that the group limit cut groups off, so the
	// report holds the first groups of the window and not all of them. The
	// groups that sort after the limit are missing from the report, and a
	// report that hid that would read like a complete one.
	GroupsTruncated bool
}

// Analyze aggregates the observations into a report.
//
// The analysis is deterministic: the same observations and the same options
// always produce the same report, and the report says which rules produced it.
func Analyze(observations []Observation, opts Options) Report {
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	now = now.UTC()
	start := time.Time{}
	if opts.Window > 0 {
		start = now.Add(-opts.Window)
	}
	maxGroups := opts.MaxGroups
	if maxGroups <= 0 {
		maxGroups = DefaultMaxGroups
	}

	report := Report{
		GeneratedAt: now,
		WindowStart: start,
		WindowEnd:   now,
		Bucket:      opts.Bucket,
		Timezone:    "UTC",
		Rules:       DefaultRules,
	}

	kept := make([]Observation, 0, len(observations))
	for _, o := range observations {
		if opts.Provider != "" && o.Provider != opts.Provider {
			continue
		}
		if opts.Model != "" && o.Model != opts.Model {
			continue
		}
		if opts.TaskClass != "" && o.TaskClass != opts.TaskClass {
			continue
		}
		if !start.IsZero() && o.ObservedAt.Before(start) {
			continue
		}
		if o.ObservedAt.After(now) {
			// An observation dated in the future cannot be part of a window
			// that ends now: a skewed source clock must not extend it.
			continue
		}
		kept = append(kept, o)
	}
	report.Observations = len(kept)

	requests := logicalRequests(kept)
	report.Requests = len(requests)

	// A request belongs to the group of its last attempt: a request that
	// failed on one provider and succeeded on another is the success of the
	// provider that served it.
	groups := map[string][]*request{}
	for _, r := range requests {
		final := r.final()
		key := final.Provider + "\x00" + final.Model
		groups[key] = append(groups[key], r)
	}
	keys := make([]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if len(keys) > maxGroups {
		keys = keys[:maxGroups]
		// The groups that sort after the limit are not in the report, and a
		// consumer that cannot tell that apart from "no data" would read a
		// partial window as the whole one.
		report.GroupsTruncated = true
	}

	for _, key := range keys {
		reqs := groups[key]
		summary := summarize(reqs, opts, now, "")
		// The task class breakdown is only broken out when the class has
		// enough samples to say anything about it; below that the aggregate
		// over all classes covers it.
		byClass := map[string][]*request{}
		for _, r := range reqs {
			byClass[r.TaskClass] = append(byClass[r.TaskClass], r)
		}
		classKeys := make([]string, 0, len(byClass))
		for c := range byClass {
			classKeys = append(classKeys, c)
		}
		sort.Strings(classKeys)
		for _, c := range classKeys {
			if c == "" {
				continue
			}
			cell := byClass[c]
			// The task class is broken out only when it has enough samples to
			// say something about it. Without a configured minimum no class is
			// broken out, so the report holds the aggregates alone.
			if opts.MinSamples <= 0 || len(cell) < opts.MinSamples {
				continue
			}
			report.Groups = append(report.Groups, summarize(cell, opts, now, c))
		}
		report.Groups = append(report.Groups, summary)
	}
	sort.SliceStable(report.Groups, func(i, j int) bool {
		a, b := report.Groups[i], report.Groups[j]
		if a.Provider != b.Provider {
			return a.Provider < b.Provider
		}
		if a.Model != b.Model {
			return a.Model < b.Model
		}
		// The aggregate over all task classes comes after the breakdown of
		// the classes it covers.
		return a.TaskClass < b.TaskClass
	})
	return report
}

// request is one logical request: the attempts that share a request id.
type request struct {
	// RequestID is the identity the attempts share. Empty means the attempt
	// could not be grouped with a sibling.
	RequestID string
	Provider  string
	Model     string
	TaskClass string
	Attempts  []*Observation
}

// final returns the attempt the request's outcome and latency come from: the
// attempt with the highest number. The attempt numbering is the reporter's, so
// the highest one is the last attempt made.
func (r *request) final() *Observation {
	best := r.Attempts[0]
	for _, a := range r.Attempts {
		if a.Attempt > best.Attempt {
			best = a
		}
	}
	return best
}

// logicalRequests groups the observations into logical requests.
//
// An observation without a request id cannot be grouped with its siblings, so
// it becomes a request of its own. The grouping is stable: the observations
// are sorted by request id and observation time before they are grouped.
func logicalRequests(observations []Observation) []*request {
	sorted := make([]Observation, len(observations))
	copy(sorted, observations)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].RequestID != sorted[j].RequestID {
			return sorted[i].RequestID < sorted[j].RequestID
		}
		if sorted[i].Attempt != sorted[j].Attempt {
			return sorted[i].Attempt < sorted[j].Attempt
		}
		return sorted[i].ObservedAt.Before(sorted[j].ObservedAt)
	})

	var out []*request
	var current *request
	for i := range sorted {
		o := sorted[i]
		if o.RequestID != "" && current != nil && current.RequestID == o.RequestID {
			current.Attempts = append(current.Attempts, &sorted[i])
			continue
		}
		current = &request{
			RequestID: o.RequestID,
			Provider:  o.Provider,
			Model:     o.Model,
			TaskClass: o.TaskClass,
			Attempts:  []*Observation{&sorted[i]},
		}
		out = append(out, current)
	}
	return out
}

// summarize aggregates one group of logical requests.
//
// The outcome, the latency and the error class of a request are the ones of its
// last attempt: an earlier attempt that failed and was retried is not a failed
// request, it is a retried one.
func summarize(reqs []*request, opts Options, now time.Time, taskClass string) Summary {
	s := Summary{State: StateNoData, TaskClass: taskClass}
	if len(reqs) == 0 {
		s.Reason = "no observations"
		return s
	}
	latencies := make([]int64, 0, len(reqs))
	ttfts := make([]int64, 0, len(reqs))
	for _, r := range reqs {
		final := r.final()
		s.Provider = final.Provider
		s.Model = final.Model
		s.Requests++
		s.Attempts += len(r.Attempts)
		if len(r.Attempts) > 1 {
			s.Retried++
		}
		switch final.Outcome {
		case OutcomeCompleted:
			s.Completed++
		case OutcomeFailed:
			s.Failed++
		case OutcomePartial:
			s.Partial++
		case OutcomeCancelled:
			s.Cancelled++
		case OutcomeAmbiguous:
			s.Ambiguous++
		default:
			s.Unknown++
		}
		switch {
		case final.LatencyMS == nil:
			s.MissingLatency++
		case *final.LatencyMS < 0:
			// A negative measurement is not a measurement: it is excluded
			// from the statistics and counted as missing.
			s.MissingLatency++
		default:
			latencies = append(latencies, *final.LatencyMS)
		}
		switch {
		case final.TTFTMS == nil:
			s.MissingTTFT++
		case *final.TTFTMS < 0:
			s.MissingTTFT++
		default:
			ttfts = append(ttfts, *final.TTFTMS)
		}
		if final.ObservedAt.After(s.NewestObservation) {
			s.NewestObservation = final.ObservedAt
		}
		if s.OldestObservation.IsZero() || final.ObservedAt.Before(s.OldestObservation) {
			s.OldestObservation = final.ObservedAt
		}
	}
	s.LatencySamples = len(latencies)
	s.TTFTSamples = len(ttfts)
	s.Age = now.Sub(s.NewestObservation)

	// The error rate counts the requests whose outcome was decided. A request
	// that was cancelled, partial or ambiguous is neither a success nor a
	// failure, so it is not in the denominator.
	s.ErrorNumerator = s.Failed
	s.ErrorDenominator = s.Completed + s.Failed
	if s.ErrorDenominator > 0 && s.ErrorDenominator >= opts.MinSamples {
		rate := float64(s.ErrorNumerator) / float64(s.ErrorDenominator)
		s.ErrorRate = &rate
	}

	fresh := opts.MaxAge <= 0 || s.Age <= opts.MaxAge
	// Every statistic has its own sample threshold: the latency percentiles
	// rest on the latency samples, the TTFT percentiles on the TTFT samples
	// and the error rate on the requests whose outcome was decided. One of
	// them reaching the minimum says nothing about the others, so none of them
	// is gated by another.
	if s.LatencySamples >= opts.MinSamples && fresh {
		s.LatencyP50 = percentile(latencies, 50)
		s.LatencyP95 = percentile(latencies, 95)
	}
	if s.TTFTSamples >= opts.MinSamples && fresh {
		s.TTFTP50 = percentile(ttfts, 50)
		s.TTFTP95 = percentile(ttfts, 95)
	}
	switch {
	case !fresh:
		s.State = StateStale
		s.Reason = "newest observation is older than the freshness bound"
	case s.LatencySamples < opts.MinSamples && s.TTFTSamples < opts.MinSamples && s.ErrorDenominator < opts.MinSamples:
		// The group is too small for every one of its statistics, so it has
		// nothing to report.
		s.State = StateInsufficientSamples
		s.Reason = "no statistic reached the configured sample minimum"
	default:
		s.State = StateOK
	}
	s.Buckets = bucketize(reqs, opts, now)
	return s
}

// bucketize cuts a group into time buckets for the trend.
func bucketize(reqs []*request, opts Options, now time.Time) []Bucket {
	if !opts.Bucket.Valid() {
		return nil
	}
	type key struct {
		start time.Time
	}
	buckets := map[key]*Bucket{}
	var order []key
	for _, r := range reqs {
		final := r.final()
		start := bucketStart(final.ObservedAt, opts.Bucket)
		k := key{start: start}
		b, ok := buckets[k]
		if !ok {
			b = &Bucket{Start: start}
			buckets[k] = b
			order = append(order, k)
		}
		b.Requests++
		switch final.Outcome {
		case OutcomeCompleted:
			b.Completed++
		case OutcomeFailed:
			b.Failed++
		}
		if final.LatencyMS != nil && *final.LatencyMS >= 0 {
			b.Samples++
		}
	}
	sort.Slice(order, func(i, j int) bool { return order[i].start.Before(order[j].start) })
	out := make([]Bucket, 0, len(order))
	for _, k := range order {
		b := buckets[k]
		out = append(out, *b)
	}
	// The percentiles of a bucket need the bucket's own samples, so they are
	// computed from the same requests.
	for i := range out {
		var samples []int64
		for _, r := range reqs {
			final := r.final()
			if !bucketStart(final.ObservedAt, opts.Bucket).Equal(out[i].Start) {
				continue
			}
			if final.LatencyMS != nil && *final.LatencyMS >= 0 {
				samples = append(samples, *final.LatencyMS)
			}
		}
		if len(samples) >= opts.MinSamples {
			out[i].LatencyP50 = percentile(samples, 50)
			out[i].LatencyP95 = percentile(samples, 95)
		}
	}
	if opts.MaxBuckets > 0 && len(out) > opts.MaxBuckets {
		out = out[len(out)-opts.MaxBuckets:]
	}
	return out
}

// bucketStart is the UTC start of the bucket an observation belongs to.
func bucketStart(t time.Time, size BucketSize) time.Time {
	t = t.UTC()
	switch size {
	case BucketDay:
		return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	case BucketHour:
		return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), 0, 0, 0, time.UTC)
	default:
		return t
	}
}

// percentile returns the p-th percentile of the samples in milliseconds.
//
// The algorithm is the nearest rank: the samples are sorted ascending and the
// value at index ceil(p/100 * n) (1-based) is returned. There is no
// interpolation, so the result is always a value that was actually observed.
func percentile(samples []int64, p float64) *int64 {
	if len(samples) == 0 {
		return nil
	}
	sorted := make([]int64, len(samples))
	copy(sorted, samples)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	rank := int(math.Ceil(p / 100 * float64(len(sorted))))
	if rank < 1 {
		rank = 1
	}
	if rank > len(sorted) {
		rank = len(sorted)
	}
	v := sorted[rank-1]
	return &v
}

// MetricValue returns the value and the sample count of one metric of the
// summary. The value is the p50 of the metric in milliseconds and is nil when
// the summary does not report it.
//
// This is the narrow contract a policy consumer reads: a measured value, the
// metric it is, the sample count it rests on and the state that says whether
// it may be used.
func (s Summary) MetricValue(metric Metric) (*float64, int) {
	switch metric {
	case MetricTotalLatency:
		if s.LatencyP50 == nil {
			return nil, s.LatencySamples
		}
		v := float64(*s.LatencyP50)
		return &v, s.LatencySamples
	case MetricTTFT:
		if s.TTFTP50 == nil {
			return nil, s.TTFTSamples
		}
		v := float64(*s.TTFTP50)
		return &v, s.TTFTSamples
	default:
		return nil, 0
	}
}

// Span is how far the group's observations are spread over time: the time
// between its oldest and its newest contributing attempt.
//
// It is the second half of the evidence a sustained decision needs. A summary
// with many samples that all arrived in one burst says something about a burst,
// not about a sustained period, and a consumer that needs a sustained window
// can require the span to cover it. A group with no observation has no span.
func (s Summary) Span() time.Duration {
	if s.OldestObservation.IsZero() || s.NewestObservation.IsZero() {
		return 0
	}
	return s.NewestObservation.Sub(s.OldestObservation)
}
