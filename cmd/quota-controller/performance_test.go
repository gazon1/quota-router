package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gazon1/quota-router/internal/performance"
	"github.com/gazon1/quota-router/internal/settings"
	"github.com/gazon1/quota-router/internal/store"
)

// performanceDB writes a database with a few canonical events and returns its
// path. The events are spread over an hour so the report has a trend.
func performanceDB(t *testing.T, now time.Time) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "performance.db")
	st, err := store.Open(store.Config{Path: path}, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	require.NoError(t, err)
	defer st.Close()
	require.NoError(t, st.Migrate(context.Background()))

	for i := 0; i < 3; i++ {
		latency := int64(100 + i*10)
		require.NoError(t, st.SaveUsageRecord(context.Background(), store.UsageRecord{
			Source: "test", Provider: "commandcode", Model: "commandcode/glyph:free",
			TaskClass: "coding", RequestID: "r" + string(rune('a'+i)), Attempt: 1,
			Outcome: store.OutcomeSuccess, LatencyMS: &latency,
			ObservedAt: now.Add(-time.Duration(30-i*10) * time.Minute),
		}))
	}
	return path
}

// The report is descriptive and deterministic: the same data and parameters
// produce the same text, and a statistic below the sample minimum is reported
// as missing rather than as a zero.
func TestPerformanceReportRendersDeterministically(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	path := performanceDB(t, now)

	var out, errOut bytes.Buffer
	code := performanceReport([]string{"--db", path, "--window", "24h", "--min-samples", "3", "--max-age", "2h"}, &out, &errOut, now)
	require.Equal(t, 0, code, "the report failed: %s", errOut.String())

	text := out.String()
	assert.Contains(t, text, "performance report")
	assert.Contains(t, text, "provider=commandcode")
	assert.Contains(t, text, "latency: p50=110ms p95=120ms")
	assert.Contains(t, text, "errors:  rate=0.000 numerator=0 denominator=3")
	assert.Contains(t, text, "truncated:      no")
	assert.Contains(t, text, "groups:         complete")

	var out2 bytes.Buffer
	require.Equal(t, 0, performanceReport([]string{"--db", path, "--window", "24h", "--min-samples", "3", "--max-age", "2h"}, &out2, &errOut, now))
	assert.Equal(t, text, out2.String(), "the same input produced two different reports")
}

// A statistic that was not measured is missing, not a zero.
func TestPerformanceReportSaysNotReported(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	path := performanceDB(t, now)

	var out, errOut bytes.Buffer
	require.Equal(t, 0, performanceReport([]string{"--db", path, "--min-samples", "10"}, &out, &errOut, now))

	text := out.String()
	assert.Contains(t, text, "p50=not reported p95=not reported")
	assert.Contains(t, text, "state=insufficient_samples")
	assert.NotContains(t, text, "p50=0ms")
}

// The error rate has its own denominator and its own sample minimum, so a
// report says why it was not reported instead of printing a bare number.
func TestPerformanceReportExplainsTheMissingErrorRate(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	path := performanceDB(t, now)

	var out, errOut bytes.Buffer
	require.Equal(t, 0, performanceReport([]string{"--db", path, "--min-samples", "10"}, &out, &errOut, now))

	assert.Contains(t, out.String(), "errors:  rate=not reported numerator=0 denominator=3 (fewer decided requests than the configured minimum of 10)")
}

// The report reads the database it is given and refuses to work without one.
func TestPerformanceReportNeedsADatabase(t *testing.T) {
	var out, errOut bytes.Buffer
	code := performanceReport([]string{"--db", filepath.Join(t.TempDir(), "missing.db")}, &out, &errOut, time.Now().UTC())
	assert.Equal(t, 1, code)
	assert.Contains(t, errOut.String(), "no database at")
}

// The report never changes anything: it opens the database read-only and
// leaves the stored events as they are.
func TestPerformanceReportDoesNotWrite(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	path := performanceDB(t, now)

	before, err := os.ReadFile(path)
	require.NoError(t, err)

	var out, errOut bytes.Buffer
	require.Equal(t, 0, performanceReport([]string{"--db", path}, &out, &errOut, now))

	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, string(before), string(after), "the report wrote to the database")
}

// The parameters are explicit: an unknown bucket or timezone is a usage error,
// not a silently ignored flag.
func TestPerformanceReportRejectsBadParameters(t *testing.T) {
	for _, tt := range []struct{ name, arg, want string }{
		{"bucket", "--bucket", "unknown bucket"},
		{"timezone", "--timezone", "unknown timezone"},
		{"window", "--window", "--window must be positive"},
		{"max age", "--max-age", "--max-age must be positive"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			args := []string{tt.arg}
			switch tt.name {
			case "bucket":
				args = append(args, "week")
			case "timezone":
				args = append(args, "Middle/Earth")
			case "window":
				args = append(args, "0s")
			case "max age":
				args = append(args, "0s")
			}
			var out, errOut bytes.Buffer
			code := performanceReport(args, &out, &errOut, time.Now().UTC())
			assert.Equal(t, 2, code)
			assert.Contains(t, errOut.String(), tt.want)
		})
	}
}

// A report that hit the group limit says so: a report that hid the missing
// groups would read like a complete one.
func TestPerformanceReportSaysTheGroupsAreTruncated(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	report := performance.Report{
		GeneratedAt:     now,
		WindowStart:     now.Add(-time.Hour),
		WindowEnd:       now,
		Rules:           performance.DefaultRules,
		GroupsTruncated: true,
	}

	var out bytes.Buffer
	require.NoError(t, renderPerformanceReport(&out, report, settings.Catalogue{}, time.UTC, performanceFlags{
		window:     time.Hour,
		minSamples: 3,
		maxAge:     2 * time.Hour,
	}))
	assert.Contains(t, out.String(), "groups:         truncated at 200")
}

// The report names the rules it applied: a number without its rule cannot be
// read.
func TestPerformanceReportPrintsTheRules(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	path := performanceDB(t, now)

	var out, errOut bytes.Buffer
	require.Equal(t, 0, performanceReport([]string{"--db", path}, &out, &errOut, now))

	text := out.String()
	assert.Contains(t, text, "percentile:   nearest-rank")
	assert.Contains(t, text, "counting:     one logical request")
	assert.Contains(t, text, "dimensions:     provider, model, task class")
}
