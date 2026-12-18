// The read-only performance report of issue #24.
//
// It reads the stored request/outcome events, aggregates them and prints what
// the numbers mean: how many requests, how many samples, which percentile
// algorithm, and why a number is missing. It never writes to the database, it
// never changes a route, and it never claims to predict anything.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"

	"github.com/gazon1/quota-router/internal/application"
	"github.com/gazon1/quota-router/internal/config"
	"github.com/gazon1/quota-router/internal/performance"
	"github.com/gazon1/quota-router/internal/settings"
	"github.com/gazon1/quota-router/internal/store"
)

// performanceUsage is printed for `performance -h`. It states the defaults, so
// an operator does not have to read the source to know what a bare run means.
const performanceUsage = `usage: quota-controller performance [flags]

Read-only report over the stored request/outcome events.

It reports what was observed: request and outcome counts, latency and TTFT
percentiles, the error rate with its numerator and denominator, a time-bucket
trend, and how fresh the newest observation is. It is descriptive only: it does
not predict future performance, it does not infer provider quota, and it never
changes a route.

The database is the one the controller writes to; it comes from the
configuration, and --db overrides it.

flags:
  --db PATH           database to read (default: the configured one)
  --window DURATION   observation window, for example 24h (default 24h)
  --bucket SIZE       trend buckets: hour, day or none (default hour)
  --provider NAME     only this provider
  --model NAME        only this configured alias
  --task-class NAME   only this task class
  --timezone NAME     timezone the timestamps are presented in (default UTC);
                      the buckets themselves are always cut in UTC
  --min-samples N     minimum samples per statistic (default 20)
  --max-age DURATION  how old the newest observation may be (default 2h)
`

// performanceFlags are the report's parameters. Every one of them is explicit:
// a report that silently used a different window than the reader expected
// would be a report nobody could trust.
type performanceFlags struct {
	db         string
	window     time.Duration
	bucket     string
	provider   string
	model      string
	taskClass  string
	timezone   string
	minSamples int
	maxAge     time.Duration
}

// performanceReport runs the report and returns the process exit code.
func performanceReport(args []string, stdout, stderr io.Writer, now time.Time) int {
	fs := flag.NewFlagSet("performance", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var f performanceFlags
	fs.StringVar(&f.db, "db", "", "database to read")
	fs.DurationVar(&f.window, "window", 24*time.Hour, "observation window")
	fs.StringVar(&f.bucket, "bucket", string(performance.BucketHour), "trend buckets: hour, day or none")
	fs.StringVar(&f.provider, "provider", "", "only this provider")
	fs.StringVar(&f.model, "model", "", "only this configured alias")
	fs.StringVar(&f.taskClass, "task-class", "", "only this task class")
	fs.StringVar(&f.timezone, "timezone", "UTC", "presentation timezone")
	fs.IntVar(&f.minSamples, "min-samples", 20, "minimum samples per statistic")
	fs.DurationVar(&f.maxAge, "max-age", 2*time.Hour, "how old the newest observation may be")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			fmt.Fprint(stdout, performanceUsage)
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "performance: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	bucket, err := parseBucket(f.bucket)
	if err != nil {
		fmt.Fprintf(stderr, "performance: %v\n", err)
		return 2
	}
	loc, err := time.LoadLocation(f.timezone)
	if err != nil {
		fmt.Fprintf(stderr, "performance: unknown timezone %q\n", f.timezone)
		return 2
	}
	if f.window <= 0 {
		fmt.Fprintln(stderr, "performance: --window must be positive")
		return 2
	}
	if f.maxAge <= 0 {
		fmt.Fprintln(stderr, "performance: --max-age must be positive")
		return 2
	}
	if f.minSamples < 0 {
		fmt.Fprintln(stderr, "performance: --min-samples must not be negative")
		return 2
	}

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(stderr, "performance: %v\n", err)
		return 1
	}
	path := f.db
	if path == "" {
		path = cfg.SQLite.Path
	}
	if _, err := os.Stat(path); err != nil {
		fmt.Fprintf(stderr, "performance: no database at %s: the controller has not stored anything yet\n", path)
		return 1
	}

	log := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	st, err := store.Open(store.Config{Path: path, BusyTimeout: cfg.SQLite.BusyTimeout}, log)
	if err != nil {
		fmt.Fprintf(stderr, "performance: %v\n", err)
		return 1
	}
	defer st.Close()

	ctx := context.Background()
	limit := store.MaxUsageAnalysisLimit
	recs, err := st.QueryUsageForAnalysis(ctx, store.UsageAnalysisQuery{
		Since:     now.Add(-f.window),
		Until:     now,
		Provider:  f.provider,
		TaskClass: f.taskClass,
		Limit:     limit,
	})
	if err != nil {
		fmt.Fprintf(stderr, "performance: %v\n", err)
		return 1
	}
	truncated := len(recs) >= limit

	catalogue := cfg.RuntimeCatalogue()
	report := performance.Analyze(application.PerformanceObservations(recs, catalogue), performance.Options{
		Now:        now,
		Window:     f.window,
		Bucket:     bucket,
		MinSamples: f.minSamples,
		MaxAge:     f.maxAge,
		Provider:   f.provider,
		Model:      f.model,
		TaskClass:  f.taskClass,
	})
	report.Truncated = truncated

	if err := renderPerformanceReport(stdout, report, catalogue, loc, f); err != nil {
		fmt.Fprintf(stderr, "performance: %v\n", err)
		return 1
	}
	return 0
}

// parseBucket maps the bucket flag onto the analysis' bucket size. "none" turns
// the trend off.
func parseBucket(name string) (performance.BucketSize, error) {
	switch name {
	case string(performance.BucketHour):
		return performance.BucketHour, nil
	case string(performance.BucketDay):
		return performance.BucketDay, nil
	case "none", "":
		return "", nil
	default:
		return "", fmt.Errorf("unknown bucket %q: use hour, day or none", name)
	}
}

// renderPerformanceReport prints the report.
//
// The order is fixed and the content is derived from the report only, so the
// same data and parameters always produce the same text.
func renderPerformanceReport(w io.Writer, report performance.Report, catalogue settings.Catalogue, loc *time.Location, f performanceFlags) error {
	groups := reportGroups(report, catalogue)
	fmt.Fprintln(w, "performance report")
	fmt.Fprintf(w, "  generated at:   %s\n", report.GeneratedAt.In(loc).Format(time.RFC3339))
	fmt.Fprintf(w, "  window:         %s .. %s (%s)\n",
		report.WindowStart.In(loc).Format(time.RFC3339),
		report.WindowEnd.In(loc).Format(time.RFC3339),
		f.window)
	fmt.Fprintf(w, "  bucket:         %s (cut in UTC)\n", bucketName(report.Bucket))
	fmt.Fprintf(w, "  timezone:       %s (presentation only)\n", loc)
	fmt.Fprintln(w, "  dimensions:     provider, model, task class")
	fmt.Fprintf(w, "  events:         %d observations, %d logical requests\n", report.Observations, report.Requests)
	if report.Truncated {
		fmt.Fprintln(w, "  truncated:      yes (the read hit its limit; the report covers the newest events of the window)")
	} else {
		fmt.Fprintln(w, "  truncated:      no")
	}
	if report.GroupsTruncated {
		fmt.Fprintf(w, "  groups:         truncated at %d (the groups that sort after the limit are not in the report)\n", performance.DefaultMaxGroups)
	} else {
		fmt.Fprintln(w, "  groups:         complete")
	}
	fmt.Fprintln(w, "  rules:")
	fmt.Fprintf(w, "    percentile:   %s\n", report.Rules.Percentile)
	fmt.Fprintf(w, "    outlier:      %s\n", report.Rules.Outlier)
	fmt.Fprintf(w, "    counting:     %s\n", report.Rules.Counting)
	fmt.Fprintf(w, "    samples:      a statistic is reported with at least %d samples and an observation no older than %s\n",
		f.minSamples, f.maxAge)
	if len(groups) == 0 {
		fmt.Fprintln(w, "  no groups: no observations in the window")
		return nil
	}
	for _, g := range groups {
		renderGroup(w, g, loc, f.minSamples)
	}
	return nil
}

// reportGroups are the groups of the report plus the configured aliases that
// have no observations at all.
//
// An alias without observations is UNKNOWN, not a zero: it is listed with the
// state that says so, so a reader does not mistake an absence for a good
// result.
func reportGroups(report performance.Report, catalogue settings.Catalogue) []performance.Summary {
	out := make([]performance.Summary, 0, len(report.Groups))
	seen := map[string]bool{}
	for _, g := range report.Groups {
		if g.TaskClass != "" {
			// A task class breakdown belongs to its group; the group itself is
			// listed separately.
			continue
		}
		seen[g.Model] = true
		out = append(out, g)
	}
	for _, g := range report.Groups {
		if g.TaskClass == "" {
			continue
		}
		out = append(out, g)
	}
	for _, alias := range settings.SortedAliases(catalogue.ModelAliases) {
		if seen[alias] {
			continue
		}
		m := catalogue.ModelAliases[alias]
		out = append(out, performance.Summary{
			Provider:          m.Provider(),
			Model:             alias,
			State:             performance.StateNoData,
			Reason:            "no observations in the window",
			NewestObservation: time.Time{},
		})
	}
	return out
}

// renderGroup prints one group of the report.
func renderGroup(w io.Writer, g performance.Summary, loc *time.Location, minSamples int) {
	class := g.TaskClass
	if class == "" {
		class = "(all)"
	}
	fmt.Fprintf(w, "\nprovider=%s model=%s task_class=%s\n", g.Provider, g.Model, class)
	fmt.Fprintf(w, "  requests=%d attempts=%d retried=%d\n", g.Requests, g.Attempts, g.Retried)
	fmt.Fprintf(w, "  outcomes: completed=%d failed=%d partial=%d cancelled=%d ambiguous=%d unknown=%d\n",
		g.Completed, g.Failed, g.Partial, g.Cancelled, g.Ambiguous, g.Unknown)
	fmt.Fprintf(w, "  latency: %s samples=%d missing=%d\n", percentileText(g.LatencyP50, g.LatencyP95), g.LatencySamples, g.MissingLatency)
	fmt.Fprintf(w, "  ttft:    %s samples=%d missing=%d\n", percentileText(g.TTFTP50, g.TTFTP95), g.TTFTSamples, g.MissingTTFT)
	if g.ErrorRate == nil {
		fmt.Fprintf(w, "  errors:  rate=not reported numerator=%d denominator=%d (%s)\n",
			g.ErrorNumerator, g.ErrorDenominator, errorRateReason(g, minSamples))
	} else {
		fmt.Fprintf(w, "  errors:  rate=%.3f numerator=%d denominator=%d\n", *g.ErrorRate, g.ErrorNumerator, g.ErrorDenominator)
	}
	if g.NewestObservation.IsZero() {
		fmt.Fprintf(w, "  freshness: no observation state=%s reason=%s\n", g.State, g.Reason)
	} else {
		fmt.Fprintf(w, "  freshness: newest=%s age=%s state=%s reason=%s\n",
			g.NewestObservation.In(loc).Format(time.RFC3339), g.Age, g.State, g.Reason)
	}
	for _, b := range g.Buckets {
		fmt.Fprintf(w, "    %s requests=%d completed=%d failed=%d %s samples=%d\n",
			b.Start.In(loc).Format(time.RFC3339), b.Requests, b.Completed, b.Failed,
			percentileText(b.LatencyP50, b.LatencyP95), b.Samples)
	}
}

// errorRateReason says why the error rate was not reported. The error rate has
// its own denominator — the requests whose outcome was decided — and its own
// sample minimum, so a group can report a latency percentile and no error rate
// at the same time.
func errorRateReason(g performance.Summary, minSamples int) string {
	if g.ErrorDenominator == 0 {
		return "no request had a decided outcome"
	}
	return fmt.Sprintf("fewer decided requests than the configured minimum of %d", minSamples)
}

// percentileText renders a percentile pair. A percentile that was not reported
// says so: it is never rendered as a zero.
func percentileText(p50, p95 *int64) string {
	if p50 == nil || p95 == nil {
		return "p50=not reported p95=not reported"
	}
	return fmt.Sprintf("p50=%dms p95=%dms", *p50, *p95)
}

// bucketName names the bucket width of the report.
func bucketName(b performance.BucketSize) string {
	if b == "" {
		return "none"
	}
	return string(b)
}
