package poll

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gazon1/quota-router/internal/quota"
	"github.com/gazon1/quota-router/internal/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// recorder is a Sink that records what a poll persisted, so a test asserts on
// what would have reached the database without one. It implements the single
// SavePollResult operation the Sink interface owns: a rejected write rolls the
// whole cycle back, so nothing is recorded and the poll state is untouched.
type recorder struct {
	mu       sync.Mutex
	snaps    []store.QuotaSnapshot
	health   []store.HealthRecord
	attempts map[string]time.Time
	success  map[string]time.Time
	// persistedAt is when each cycle reached the sink, in the order the cycles
	// were persisted. A test that measures the cadence between polls reads it:
	// the count of cycles depends on when the poller is cancelled, but the
	// spacing between them does not.
	persistedAt []time.Time
	// fail rejects sink writes, and failOp names one ("snapshot", "health" or
	// "poll") or leaves it unset to reject all of them.
	fail   bool
	failOp string
}

const (
	failSnapshot = "snapshot"
	failHealth   = "health"
	failPoll     = "poll"
)

func newRecorder() *recorder {
	return &recorder{attempts: map[string]time.Time{}, success: map[string]time.Time{}}
}

// SavePollResult persists one cycle atomically in the fake: any rejected write
// rolls the cycle back, so nothing is recorded and the poll state is untouched.
func (r *recorder) SavePollResult(_ context.Context, result store.PollResult) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.fail {
		r.snaps = append(r.snaps, result.Snapshot)
		r.health = append(r.health, result.Health)
		r.attempts[result.Provider] = result.AttemptedAt
		r.persistedAt = append(r.persistedAt, time.Now())
		if result.SuccessAt != nil {
			r.success[result.Provider] = *result.SuccessAt
		}
		return nil
	}
	switch r.failOp {
	case "", failSnapshot:
		return errors.New("simulated sink write failure: quota snapshot")
	case failHealth:
		return errors.New("simulated sink write failure: provider health")
	case failPoll:
		return errors.New("simulated sink write failure: poll state")
	}
	return errors.New("simulated sink write failure")
}

func (r *recorder) snapshots() []store.QuotaSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]store.QuotaSnapshot(nil), r.snaps...)
}

// persistedTimes returns when each cycle reached the sink, in order.
func (r *recorder) persistedTimes() []time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]time.Time(nil), r.persistedAt...)
}

func (r *recorder) successAt(provider string) time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.success[provider]
}

// scripted is a Source whose answers are chosen by the test, one per call.
type scripted struct {
	mu      sync.Mutex
	calls   int
	answers []answer
}

type answer struct {
	snap  quota.Snapshot
	state quota.ProviderState
}

func (s *scripted) Fetch(context.Context) (quota.Snapshot, quota.ProviderState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.calls
	s.calls++
	if len(s.answers) == 0 {
		return good(), healthy()
	}
	if i >= len(s.answers) {
		return s.answers[len(s.answers)-1].snap, s.answers[len(s.answers)-1].state
	}
	return s.answers[i].snap, s.answers[i].state
}

func (s *scripted) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func windows(remaining float64) []quota.Window {
	limit := 100.0
	r := remaining
	used := limit - remaining
	return []quota.Window{{
		Name: "5h", Limit: &limit, Used: &used, Remaining: &r,
		ResetsAt: time.Now().Add(time.Hour).UTC(),
	}}
}

func good() quota.Snapshot {
	return quota.Observed("minimax", "test", time.Now().UTC(), windows(80), 0.1)
}

func healthy() quota.ProviderState {
	return quota.NewProviderState("minimax", quota.Healthy, quota.ReasonNone, time.Now().UTC())
}

func transient() answer {
	return answer{
		snap:  quota.Failed("minimax", "test", time.Now().UTC(), quota.TransientFetchFailure),
		state: quota.NewProviderState("minimax", quota.Unavailable, quota.ReasonTimeout, time.Now().UTC()),
	}
}

// newTestPoller builds a poller with instant waits, so no test sleeps.
func newTestPoller(rec *recorder, targets ...Target) *Poller {
	p := New(time.Hour, 3*time.Hour, testLog(), rec, targets...)
	p.wait = func(ctx context.Context, _ time.Duration) bool { return ctx.Err() == nil }
	p.jitter = func(d time.Duration) time.Duration { return d }
	return p
}

// A provider whose poll never returns must not delay the other provider's polls
// or its state updates.
func TestProviderIsolation(t *testing.T) {
	rec := newRecorder()
	release := make(chan struct{})
	stuck := func(context.Context) (quota.Snapshot, quota.ProviderState) {
		<-release
		return good(), healthy()
	}
	p := newTestPoller(rec,
		Target{Name: "stuck", Source: SourceFunc(stuck)},
		Target{Name: "fast", Source: SourceFunc(func(context.Context) (quota.Snapshot, quota.ProviderState) {
			return good(), healthy()
		})},
	)
	p.Interval = time.Millisecond // a real tick, so the isolation is observable

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); p.Run(ctx) }()

	// Polls of the healthy provider keep landing while the other is still in its
	// first attempt.
	var offending string
	deadline := time.Now().Add(2 * time.Second)
	for {
		polls := rec.snapshots()
		if len(polls) >= 3 {
			for _, s := range polls {
				if s.Provider != "fast" {
					offending = s.Provider
					break
				}
			}
			break
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	polls := len(rec.snapshots())

	close(release)
	cancel()
	<-done

	assert.Empty(t, offending, "persisted %q while that provider was stuck", offending)
	assert.True(t, polls >= 3, "healthy provider persisted %d polls while another was stuck, want 3+", polls)
}

// Retry counters belong to one provider loop, so concurrently polled providers
// keep independent failure history instead of racing on or sharing one counter.
func TestRetryCountersStayPerProvider(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	rec := newRecorder()
	p := New(time.Hour, 3*time.Hour, log, rec,
		Target{Name: "alpha", Source: SourceFunc(func(context.Context) (quota.Snapshot, quota.ProviderState) {
			a := transient()
			return a.snap, a.state
		})},
		Target{Name: "beta", Source: SourceFunc(func(context.Context) (quota.Snapshot, quota.ProviderState) {
			return good(), healthy()
		})},
	)
	p.wait = func(ctx context.Context, _ time.Duration) bool { return ctx.Err() == nil }
	p.jitter = func(d time.Duration) time.Duration { return d }
	p.Attempts = 1 // one attempt per poll, so each counter settles deterministically

	ctx := context.Background()
	var alphaSt, betaSt loopState
	p.poll(ctx, p.Targets[0], &alphaSt) // alpha: transient failure
	p.poll(ctx, p.Targets[1], &betaSt)  // beta: success
	p.poll(ctx, p.Targets[0], &alphaSt) // alpha: second transient failure

	alphaLine, betaLine := "", ""
	for _, line := range strings.Split(buf.String(), "\n") {
		switch {
		case strings.Contains(line, "provider=alpha"):
			alphaLine = line
		case strings.Contains(line, "provider=beta"):
			betaLine = line
		}
	}
	if !strings.Contains(alphaLine, "consecutive_failures=2") {
		t.Fatalf("alpha log %q: its own second transient failure must count as 2", alphaLine)
	}
	if !strings.Contains(alphaLine, "process_last_success_at=0001-01-01T00:00:00Z") {
		t.Fatalf("alpha log %q: a provider that never succeeded must keep last success unset", alphaLine)
	}
	if !strings.Contains(betaLine, "consecutive_failures=0") {
		t.Fatalf("beta log %q: want its own success to reset its counter", betaLine)
	}
}

// A cancelled context stops the poller without leaking a goroutine that would
// later write to a closed store.
func TestStopsOnCancellation(t *testing.T) {
	rec := newRecorder()
	started := make(chan struct{}, 1)
	// The attempt blocks past cancellation, so shutdown must not wait for it
	// forever and must not persist a half-finished attempt either.
	blocking := func(ctx context.Context) (quota.Snapshot, quota.ProviderState) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return quota.Failed("minimax", "test", time.Now().UTC(), quota.TransientFetchFailure),
			quota.NewProviderState("minimax", quota.Unavailable, quota.ReasonTimeout, time.Now().UTC())
	}
	p := newTestPoller(rec, Target{Name: "minimax", Source: SourceFunc(blocking)})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); p.Run(ctx) }()

	<-started
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		require.Fail(t, "Run did not return after cancellation: goroutine leaked")
	}
	assert.Empty(t, rec.snapshots(), "persisted %d snapshots for a cancelled attempt, want 0", len(rec.snapshots()))
}

// A transient failure is retried within the poll; the attempt count is capped.
func TestTransientFailureIsRetriedAndCapped(t *testing.T) {
	rec := newRecorder()
	src := &scripted{}
	src.answers = []answer{transient()} // every attempt fails the same way

	p := newTestPoller(rec, Target{Name: "minimax", Source: src})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.poll(ctx, p.Targets[0], &loopState{})

	assert.Equal(t, defaultAttempts, src.callCount(), "attempts, want the cap")
	// Each attempt is persisted, so last-attempt tracks the retries.
	assert.Len(t, rec.snapshots(), defaultAttempts, "one persisted snapshot per attempt")
	// No attempt succeeded, so no success time was recorded at all.
	assert.True(t, rec.successAt("minimax").IsZero(), "no success time after only failures")
}

// A permanent failure is not retried: a rejected credential answers the same way.
func TestPermanentFailureIsNotRetried(t *testing.T) {
	for _, tc := range []struct {
		name  string
		snap  quota.Snapshot
		state quota.ProviderState
	}{
		{"auth", quota.Failed("minimax", "test", time.Now().UTC(), quota.AuthFailure),
			quota.NewProviderState("minimax", quota.Unavailable, quota.ReasonAuthFailed, time.Now().UTC())},
		{"malformed", quota.Failed("minimax", "test", time.Now().UTC(), quota.MalformedResponse),
			quota.NewProviderState("minimax", quota.Degraded, quota.ReasonServerError, time.Now().UTC())},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := newRecorder()
			src := &scripted{}
			src.answers = []answer{{snap: tc.snap, state: tc.state}}
			p := newTestPoller(rec, Target{Name: "minimax", Source: src})

			p.poll(context.Background(), p.Targets[0], &loopState{})
			assert.Equal(t, 1, src.callCount(), "a permanent failure is not retried")
		})
	}
}

// A later success records its own local timestamp, and a later failure keeps it.
func TestAttemptAndSuccessTimestampsAreIndependent(t *testing.T) {
	rec := newRecorder()
	src := &scripted{}
	// The provider's clock runs a minute behind ours: the observation it
	// reports is not the moment this system received it.
	observedAt := time.Now().UTC().Add(-time.Minute)
	src.answers = []answer{
		{snap: quota.Observed("minimax", "test", observedAt, windows(80), 0.1), state: healthy()},
		transient(),
	}
	p := newTestPoller(rec, Target{Name: "minimax", Source: src})
	p.Attempts = 1 // one attempt per poll, so the sequence is exactly the script

	src.mu.Lock()
	src.answers[1].state = quota.NewProviderState("minimax", quota.Unavailable, quota.ReasonTimeout, time.Now().UTC())
	src.mu.Unlock()

	p.poll(context.Background(), p.Targets[0], &loopState{})
	succeededAt := rec.successAt("minimax")
	assert.WithinDuration(t, time.Now().UTC(), succeededAt, 5*time.Second,
		"last success is the local time of the attempt, not the provider's observation time")
	assert.True(t, succeededAt.After(observedAt), "the provider's clock does not set the local success time")

	p.poll(context.Background(), p.Targets[0], &loopState{}) // fails
	assert.Equal(t, succeededAt, rec.successAt("minimax"), "a failure overwrote last success")
	assert.True(t, rec.attempts["minimax"].After(succeededAt), "last attempt is the failure's own later time")
}

// A successful poll writes the state the provider reported, never AVAILABLE by
// default: an exhausted provider stays exhausted.
func TestSuccessDoesNotImplyAvailable(t *testing.T) {
	rec := newRecorder()
	src := &scripted{}
	src.answers = []answer{{
		snap:  quota.Observed("minimax", "test", time.Now().UTC(), windows(0), 0.1),
		state: healthy(),
	}}
	p := newTestPoller(rec, Target{Name: "minimax", Source: src})
	p.poll(context.Background(), p.Targets[0], &loopState{})

	snaps := rec.snapshots()
	require.Len(t, snaps, 1)
	assert.Equal(t, store.QuotaExhausted, snaps[0].State, "from the reported window")

	// A healthy provider whose body established no quota is UNKNOWN, not AVAILABLE.
	rec = newRecorder()
	src = &scripted{}
	src.answers = []answer{{snap: quota.Failed("minimax", "test", time.Now().UTC(), quota.MalformedResponse), state: healthy()}}
	p = newTestPoller(rec, Target{Name: "minimax", Source: src})
	p.Attempts = 1
	p.poll(context.Background(), p.Targets[0], &loopState{})
	snaps = rec.snapshots()
	require.Len(t, snaps, 1)
	assert.Equal(t, store.QuotaUnknown, snaps[0].State, "for a body with no usable quota")
	require.NotNil(t, snaps[0].UnknownReason)
	assert.Equal(t, store.ReasonMalformed, *snaps[0].UnknownReason)
}

// An observation past its freshness bound is persisted as UNKNOWN, with its
// windows kept for diagnostics.
func TestStaleTransitionIsPersistedAsUnknown(t *testing.T) {
	rec := newRecorder()
	src := &scripted{}
	src.answers = []answer{{
		snap:  quota.Observed("minimax", "test", time.Now().Add(-2*time.Hour).UTC(), windows(80), 0.1),
		state: healthy(),
	}}
	p := newTestPoller(rec, Target{Name: "minimax", Source: src})
	p.StaleAfter = time.Hour
	p.poll(context.Background(), p.Targets[0], &loopState{})

	snaps := rec.snapshots()
	require.Len(t, snaps, 1)
	assert.Equal(t, store.QuotaUnknown, snaps[0].State, "for an observation past its freshness bound")
	require.NotNil(t, snaps[0].UnknownReason)
	assert.Equal(t, store.ReasonStale, *snaps[0].UnknownReason)
	assert.Len(t, snaps[0].Windows, 1, "the stale values are kept for diagnostics")
}

// A provider whose clock runs ahead of ours returns an observation dated in the
// future. That must not turn a valid poll into a failed cycle: the observation
// is stored, and the write is not rejected because of the timestamp.
func TestFutureObservationStillCommitsTheCycle(t *testing.T) {
	rec := newRecorder()
	src := &scripted{}
	src.answers = []answer{{
		snap:  quota.Observed("minimax", "test", time.Now().Add(30*time.Second).UTC(), windows(80), 0.1),
		state: healthy(),
	}}
	p := newTestPoller(rec, Target{Name: "minimax", Source: src})
	p.poll(context.Background(), p.Targets[0], &loopState{})

	snaps := rec.snapshots()
	require.Len(t, snaps, 1, "the cycle must be committed: a clock skew is not a failed poll")
	assert.Equal(t, store.QuotaAvailable, snaps[0].State)
}

// A stale observation — past the freshness bound or retained after a failed
// refresh — is persisted as UNKNOWN and is not a success: it cannot become the
// provider's last success or reset the failure history, because it proves nothing
// about current quota.
func TestStaleObservationIsNotASuccess(t *testing.T) {
	rec := newRecorder()
	src := &scripted{}
	src.answers = []answer{{
		snap:  quota.Observed("minimax", "test", time.Now().Add(-2*time.Hour).UTC(), windows(80), 0.1),
		state: healthy(),
	}}
	p := newTestPoller(rec, Target{Name: "minimax", Source: src})
	p.StaleAfter = time.Hour
	p.poll(context.Background(), p.Targets[0], &loopState{})

	snaps := rec.snapshots()
	if len(snaps) != 1 {
		t.Fatalf("persisted %d snapshots, want 1", len(snaps))
	}
	if snaps[0].State != store.QuotaUnknown {
		t.Fatalf("state = %s, want UNKNOWN for a stale observation", snaps[0].State)
	}
	if got := rec.successAt("minimax"); !got.IsZero() {
		t.Fatalf("last success = %s, want none: a stale observation must not establish quota", got)
	}
}

// A poll slower than the interval must not overlap the next one: one poll at a
// time per provider, with the next one starting only after the previous returns.
func TestNoOverlappingPolls(t *testing.T) {
	rec := newRecorder()
	var mu sync.Mutex
	inFlight, peak := 0, 0
	slow := func(context.Context) (quota.Snapshot, quota.ProviderState) {
		mu.Lock()
		inFlight++
		if inFlight > peak {
			peak = inFlight
		}
		mu.Unlock()
		time.Sleep(5 * time.Millisecond) // longer than the interval below
		mu.Lock()
		inFlight--
		mu.Unlock()
		return good(), healthy()
	}

	p := newTestPoller(rec, Target{Name: "minimax", Source: SourceFunc(slow)})
	p.Interval = time.Millisecond
	p.wait = sleep // the real wait, so overlap would show up in the counter

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	p.Run(ctx)

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 1, peak, "polls for one provider overlapped")
	assert.True(t, len(rec.snapshots()) >= 2, "persisted %d polls, want several to make the assertion meaningful", len(rec.snapshots()))
}

// After an outage the loop resumes with one poll per tick, not a burst of
// catch-up polls for the ticks that passed.
func TestRecoveryDoesNotBurst(t *testing.T) {
	rec := newRecorder()
	release := make(chan struct{})
	p := newTestPoller(rec, Target{Name: "minimax", Source: SourceFunc(func(context.Context) (quota.Snapshot, quota.ProviderState) {
		<-release // the outage: the attempt outlasts the interval before answering
		return transient().snap, transient().state
	})})
	p.Attempts = 1 // a failed attempt is not retried within the poll
	p.Interval = 5 * time.Millisecond
	p.wait = sleep // the real wait, so the cadence is observable

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); p.Run(ctx) }()
	defer cancel()

	// The outage lasts past the interval, then ends in the failed attempt above.
	time.Sleep(10 * time.Millisecond)
	failedAt := time.Now().UTC()
	close(release)

	// The failed attempt is persisted, then the loop waits the interval before
	// the single recovery poll.
	timedOut := false
	deadline := time.Now().Add(2 * time.Second)
	for len(rec.snapshots()) == 0 {
		if time.Now().After(deadline) {
			timedOut = true
			break
		}
		time.Sleep(time.Millisecond)
	}
	require.False(t, timedOut, "outage attempt was not persisted")

	// Recovery starts one poll after the full interval: no burst of catch-up
	// polls for the ticks the outage used up.
	timedOut = false
	deadline = time.Now().Add(2 * time.Second)
	for len(rec.snapshots()) < 2 {
		if time.Now().After(deadline) {
			timedOut = true
			break
		}
		time.Sleep(time.Millisecond)
	}
	require.False(t, timedOut, "recovery did not resume with a single poll after the interval")
	elapsed := time.Now().UTC().Sub(failedAt)
	assert.True(t, elapsed >= p.Interval, "recovery started %s after the failed attempt, want >= the interval of %s", elapsed, p.Interval)

	// The normal cadence continues after the recovery.
	timedOut = false
	deadline = time.Now().Add(2 * time.Second)
	for len(rec.snapshots()) < 3 {
		if time.Now().After(deadline) {
			timedOut = true
			break
		}
		time.Sleep(time.Millisecond)
	}
	require.False(t, timedOut, "polling did not resume its normal cadence after the recovery")

	cancel()
	<-done

	// The outage attempt, the recovery poll and the next normal cadence poll
	// were persisted.
	persisted := rec.persistedTimes()
	require.GreaterOrEqual(t, len(persisted), 3, "the outage, the recovery poll and the next cadence poll were persisted")

	// One poll per cadence: no two consecutive observations are closer than
	// one interval, so the ticks the outage used up were not replayed as a
	// burst.
	//
	// The number of polls is not asserted. A poll that was already in flight
	// when the cancel landed is persisted too, so the count depends on the
	// scheduling between the last observation and the cancellation; the
	// spacing does not.
	for i := 1; i < len(persisted); i++ {
		gap := persisted[i].Sub(persisted[i-1])
		assert.GreaterOrEqual(t, gap, p.Interval,
			"the polls %d and %d are %s apart, want at least the interval of %s: the missed ticks were replayed", i-1, i, gap, p.Interval)
	}
}

// The retry delay is exponential, capped, and jittered within the upper half.
func TestBackoffIsBoundedAndJittered(t *testing.T) {
	p := New(time.Minute, time.Hour, testLog(), newRecorder())
	p.BaseDelay, p.MaxDelay = 100*time.Millisecond, 400*time.Millisecond
	p.jitter = spread

	for _, tc := range []struct {
		n    int
		want time.Duration
	}{{1, 100 * time.Millisecond}, {2, 200 * time.Millisecond}, {3, 400 * time.Millisecond}, {4, 400 * time.Millisecond}, {9, 400 * time.Millisecond}} {
		assert.Equal(t, tc.want, p.delay(tc.n), "delay(%d)", tc.n)
	}

	// Jitter never exceeds the delay and stays in the documented range.
	for i := 0; i < 200; i++ {
		got := spread(400 * time.Millisecond)
		assert.True(t, got >= 200*time.Millisecond && got <= 400*time.Millisecond,
			"spread(400ms) = %s, want [200ms, 400ms]", got)
	}
}

// A non-positive backoff bound must not turn a retry into a spin.
func TestZeroBaseDelayDoesNotSpin(t *testing.T) {
	p := New(time.Minute, time.Hour, testLog(), newRecorder())
	p.BaseDelay, p.MaxDelay = 0, 0
	assert.Equal(t, time.Duration(0), p.delay(3))
	// wait(0) with a live context returns immediately, which the loop tolerates
	// because the attempt count is still capped.
	assert.True(t, sleep(context.Background(), 0), "sleep(0) with a live context returned false")
}

// Each rejected cycle write is logged, marks the cycle failed, rolls the whole
// cycle back, leaves the poll state unadvanced, and does not stop the next poll.
func TestPersistenceFailuresAreLoggedAndPollStateNotCommitted(t *testing.T) {
	for _, tc := range []struct {
		name      string
		op        string
		snapshots int
		healths   int
	}{
		{"snapshot", failSnapshot, 0, 0},
		{"health", failHealth, 0, 0},
		{"poll state", failPoll, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
			rec := newRecorder()
			rec.fail = true
			rec.failOp = tc.op
			p := New(time.Hour, 3*time.Hour, log, rec, Target{Name: "minimax", Source: &scripted{}})
			p.Attempts = 1

			p.poll(context.Background(), p.Targets[0], &loopState{})
			logged := buf.String()
			if !strings.Contains(logged, "persist poll result") {
				t.Fatalf("failure not logged: log = %q, want it to contain %q", logged, "persist poll result")
			}
			if !strings.Contains(logged, "persist_ok=false") {
				t.Fatalf("failed cycle not marked: log = %q, want persist_ok=false", logged)
			}
			if got := len(rec.snapshots()); got != tc.snapshots {
				t.Fatalf("persisted %d snapshots, want %d for a %s write failure", got, tc.snapshots, tc.op)
			}
			if got := len(rec.health); got != tc.healths {
				t.Fatalf("persisted %d health rows, want %d for a %s write failure", got, tc.healths, tc.op)
			}
			if _, ok := rec.attempts["minimax"]; ok {
				t.Fatalf("poll state was committed after a %s write failure", tc.op)
			}

			// The next poll runs: a logged write failure is not a stop condition.
			rec.fail = false
			rec.failOp = ""
			p.poll(context.Background(), p.Targets[0], &loopState{})
			if got := len(rec.snapshots()); got != tc.snapshots+1 {
				t.Fatalf("persisted %d snapshots after a failed write and a retry, want %d", got, tc.snapshots+1)
			}
		})
	}
}

// The per-attempt diagnostics ride the established slog mechanism: duration,
// retry count, the consecutive-failure counter and the last success.
func TestPollLogsDurationRetriesAndOutcome(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	rec := newRecorder()
	src := &scripted{}
	src.answers = []answer{transient()} // every attempt fails the same way
	p := New(time.Hour, 3*time.Hour, log, rec, Target{Name: "minimax", Source: src})
	p.Attempts = defaultAttempts
	p.BaseDelay, p.MaxDelay = time.Millisecond, 2*time.Millisecond

	p.poll(context.Background(), p.Targets[0], &loopState{})
	logged := buf.String()
	for _, want := range []string{"attempt_duration_ms", "retries", "consecutive_failures", "process_last_success_at", "last_attempt_at", "persist_ok"} {
		if !strings.Contains(logged, want) {
			t.Fatalf("poll log %q missing %q", logged, want)
		}
	}
}

// SourceFunc adapts a function to Source, so a test needs no adapter type.
type SourceFunc func(ctx context.Context) (quota.Snapshot, quota.ProviderState)

func (f SourceFunc) Fetch(ctx context.Context) (quota.Snapshot, quota.ProviderState) { return f(ctx) }

// Every outcome a poller can record must pass the store's own validation: a
// mapping that trips a constraint would only show up as a failed write in
// production, where it is logged and the observation is lost.
func TestOutcomesSurviveStoreValidation(t *testing.T) {
	st, err := store.Open(store.Config{Path: filepath.Join(t.TempDir(), "test.db"), BusyTimeout: 5 * time.Second}, testLog())
	require.NoError(t, err, "Open")
	defer st.Close()
	require.NoError(t, st.Migrate(context.Background()), "Migrate")

	cases := map[string]answer{
		"success":   {snap: quota.Observed("minimax", "test", time.Now().UTC(), windows(80), 0.1), state: healthy()},
		"exhausted": {snap: quota.Observed("minimax", "test", time.Now().UTC(), windows(0), 0.1), state: healthy()},
		"transient": transient(),
		"auth": {snap: quota.Failed("minimax", "test", time.Now().UTC(), quota.AuthFailure),
			state: quota.NewProviderState("minimax", quota.Unavailable, quota.ReasonAuthFailed, time.Now().UTC())},
		"malformed": {snap: quota.Failed("minimax", "test", time.Now().UTC(), quota.MalformedResponse),
			state: quota.NewProviderState("minimax", quota.Degraded, quota.ReasonServerError, time.Now().UTC())},
		"rate limited": {snap: quota.Failed("minimax", "test", time.Now().UTC(), quota.TransientFetchFailure),
			state: quota.NewProviderState("minimax", quota.Degraded, quota.ReasonRateLimited, time.Now().UTC())},
		"unreachable": {snap: quota.Failed("minimax", "test", time.Now().UTC(), quota.TransientFetchFailure),
			state: quota.NewProviderState("minimax", quota.Unavailable, quota.ReasonUnreachable, time.Now().UTC())},
		"stale copy": {snap: func() quota.Snapshot {
			s := quota.Observed("minimax", "test", time.Now().Add(-time.Hour).UTC(), windows(80), 0.1)
			s.Stale = true
			return s
		}(), state: healthy()},
	}

	for name, a := range cases {
		t.Run(name, func(t *testing.T) {
			src := &scripted{}
			src.answers = []answer{a}
			p := newTestPoller(newRecorder(), Target{Name: "minimax", Source: src})
			p.Attempts = 1
			p.StaleAfter = time.Minute

			snapshot := observation("minimax", a.snap, p.StaleAfter, time.Now())
			require.NoError(t, snapshot.Validate(), "quota snapshot does not validate")
			require.NoError(t, health("minimax", a.state).Validate(), "health record does not validate")
			// And the store accepts it, constraints included.
			attemptedAt := time.Now().UTC()
			successAt := attemptedAt
			require.NoError(t, st.SavePollResult(context.Background(), store.PollResult{
				Provider:    "minimax",
				Snapshot:    snapshot,
				Health:      health("minimax", a.state),
				AttemptedAt: attemptedAt,
				SuccessAt:   &successAt,
			}), "SavePollResult")
		})
	}
}

// The polling path persists its cycle through SavePollResult, and the
// committed cycle must be visible through the cycle read the routing and
// status paths use: the snapshot, the health observation and the freshness
// anchor belong to one cycle, so a reader never sees a half-written cycle.
func TestPolledCycleIsVisibleThroughPollCycles(t *testing.T) {
	st, err := store.Open(store.Config{Path: filepath.Join(t.TempDir(), "test.db"), BusyTimeout: 5 * time.Second}, testLog())
	require.NoError(t, err, "Open")
	defer st.Close()
	require.NoError(t, st.Migrate(context.Background()), "Migrate")

	p := New(time.Hour, 3*time.Hour, testLog(), st, Target{Name: "minimax", Source: SourceFunc(func(context.Context) (quota.Snapshot, quota.ProviderState) {
		return good(), healthy()
	})})
	p.Attempts = 1
	p.poll(context.Background(), p.Targets[0], &loopState{})

	cycles, err := st.PollCycles(context.Background())
	require.NoError(t, err, "PollCycles")
	cycle, ok := cycles["minimax"]
	require.True(t, ok, "the polled cycle is not visible through PollCycles: %+v", cycles)
	assert.Equal(t, store.QuotaAvailable, cycle.Snapshot.State)
	assert.Equal(t, store.Healthy, cycle.Health.State)
	assert.False(t, cycle.AttemptAt.IsZero(), "the committed cycle has no freshness anchor")
	assert.Positive(t, cycle.CycleID, "the committed cycle has no cycle id")
}
