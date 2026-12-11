package budget

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gazon1/quota-router/internal/settings"
)

func yerevan(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Asia/Yerevan")
	require.NoError(t, err)
	return loc
}

func newYork(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	return loc
}

// The period is the local calendar day, not 24 hours: it starts at local
// midnight in the configured zone and ends at the next local midnight.
func TestPeriodAtUsesLocalMidnight(t *testing.T) {
	instant := time.Date(2026, 12, 11, 21, 30, 0, 0, time.UTC)

	utc := PeriodAt(instant, time.UTC)
	assert.Equal(t, time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC), utc.Start)
	assert.Equal(t, time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC), utc.End)

	// Yerevan is UTC+4 in December: local midnight is 20:00 UTC.
	local := PeriodAt(instant, yerevan(t))
	assert.Equal(t, time.Date(2026, 12, 11, 20, 0, 0, 0, time.UTC), local.Start)
	assert.Equal(t, time.Date(2026, 12, 12, 20, 0, 0, 0, time.UTC), local.End)
}

// A DST day is 23 or 25 hours long. The period follows the clock, so the cap
// resets at local midnight and not 24 hours after the first request.
func TestPeriodAtFollowsDST(t *testing.T) {
	loc := newYork(t)

	// Spring forward: local midnight on 2026-03-08 is 05:00 UTC and the next
	// one is 04:00 UTC the day after, so the day is 23 hours.
	spring := PeriodAt(time.Date(2026, 3, 8, 16, 0, 0, 0, time.UTC), loc)
	assert.Equal(t, time.Date(2026, 3, 8, 5, 0, 0, 0, time.UTC), spring.Start)
	assert.Equal(t, time.Date(2026, 3, 9, 4, 0, 0, 0, time.UTC), spring.End)
	assert.Equal(t, 23*time.Hour, spring.End.Sub(spring.Start))

	// Fall back: the day is 25 hours.
	fall := PeriodAt(time.Date(2026, 11, 1, 16, 0, 0, 0, time.UTC), loc)
	assert.Equal(t, time.Date(2026, 11, 1, 4, 0, 0, 0, time.UTC), fall.Start)
	assert.Equal(t, time.Date(2026, 11, 2, 5, 0, 0, 0, time.UTC), fall.End)
	assert.Equal(t, 25*time.Hour, fall.End.Sub(fall.Start))
}

// Where the clock jumps forward at midnight the local midnight does not
// exist: the day starts at the first instant that belongs to it, and the day
// before ends exactly there.
func TestPeriodAtFollowsAMidnightThatDoesNotExist(t *testing.T) {
	loc, err := time.LoadLocation("America/Santiago")
	require.NoError(t, err)

	// On 2026-09-06 the clock jumps from 23:00 to 01:00, so the local
	// midnight does not exist: the day starts at 01:00 local, which is 04:00
	// UTC, and it is 23 hours long.
	period := PeriodAt(time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC), loc)
	assert.Equal(t, time.Date(2026, 9, 6, 4, 0, 0, 0, time.UTC), period.Start)
	assert.Equal(t, time.Date(2026, 9, 7, 3, 0, 0, 0, time.UTC), period.End)
	assert.Equal(t, 23*time.Hour, period.End.Sub(period.Start))

	// The day before ends where this day starts: no instant belongs to two
	// periods and no instant belongs to none.
	previous := PeriodAt(time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC), loc)
	assert.Equal(t, time.Date(2026, 9, 6, 4, 0, 0, 0, time.UTC), previous.End)
	assert.Equal(t, period.Start, previous.End)

	// The hour that the clock skipped belongs to the day before, and the
	// period of that day holds it.
	beforeTheGap := PeriodAt(time.Date(2026, 9, 6, 3, 30, 0, 0, time.UTC), loc)
	assert.Equal(t, previous, beforeTheGap)
	assert.True(t, beforeTheGap.Start.Before(time.Date(2026, 9, 6, 3, 30, 0, 0, time.UTC)))
	assert.True(t, time.Date(2026, 9, 6, 3, 30, 0, 0, time.UTC).Before(beforeTheGap.End))
}

// The period bounds are inclusive of the start and exclusive of the end, so
// an attempt at exactly the end belongs to the next day.
func TestPeriodBoundsAreHalfOpen(t *testing.T) {
	period := PeriodAt(time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC), time.UTC)
	assert.True(t, period.Start.Equal(time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)))
	assert.True(t, period.End.Equal(time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)))

	justBefore := period.End.Add(-time.Nanosecond)
	assert.True(t, justBefore.Before(period.End))
	assert.False(t, justBefore.Before(period.Start))
}

// The days follow one another: no instant belongs to two periods and no
// instant belongs to none.
func TestPeriodsFollowOneAnother(t *testing.T) {
	for _, zone := range []string{"UTC", "America/New_York", "America/Santiago", "Asia/Yerevan", "Australia/Lord_Howe"} {
		loc, err := time.LoadLocation(zone)
		require.NoError(t, err)

		previous := PeriodAt(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC), loc)
		for i := 0; i < 400; i++ {
			next := PeriodAt(previous.End.Add(time.Second), loc)
			assert.Equal(t, previous.End, next.Start, "%s: the days must follow one another", zone)
			assert.True(t, next.End.After(next.Start), "%s: the day must not be empty", zone)
			previous = next
		}
	}
}

func TestDecideAppliesEveryCap(t *testing.T) {
	limit := func(v int) *int { return &v }

	// No cap is unlimited.
	res := Decide(100, 100, nil, nil)
	assert.True(t, res.Admitted)
	assert.Empty(t, res.Reason)

	// A cap of zero denies everything.
	res = Decide(0, 0, limit(0), nil)
	assert.False(t, res.Admitted)
	assert.Equal(t, ReasonProviderLimit, res.Reason)

	// A cap is a maximum, not a threshold: the request that reaches it is
	// refused.
	res = Decide(9, 0, limit(10), nil)
	assert.True(t, res.Admitted)
	res = Decide(10, 0, limit(10), nil)
	assert.False(t, res.Admitted)
	assert.Equal(t, ReasonProviderLimit, res.Reason)

	// The caps are conjunctive: the model cap refuses even when the provider
	// has room left.
	res = Decide(1, 5, limit(10), limit(5))
	assert.False(t, res.Admitted)
	assert.Equal(t, ReasonModelLimit, res.Reason)
}

func TestRemainingNeverGoesNegative(t *testing.T) {
	limit := func(v int) *int { return &v }
	assert.Nil(t, Remaining(nil, 5))
	assert.Equal(t, 5, *Remaining(limit(10), 5))
	assert.Equal(t, 0, *Remaining(limit(10), 10))
	assert.Equal(t, 0, *Remaining(limit(10), 12))
}

// ledger is a fake ledger that records what the service asked for.
type ledger struct {
	admissions []Admission
	result     Result
	err        error
	counts     [2]int64
}

func (l *ledger) Admit(_ context.Context, a Admission) (Result, error) {
	l.admissions = append(l.admissions, a)
	if l.err != nil {
		return Result{}, l.err
	}
	return l.result, nil
}

func (l *ledger) Counts(_ context.Context, _, _ string, _ Period) (int64, int64, error) {
	if l.err != nil {
		return 0, 0, l.err
	}
	return l.counts[0], l.counts[1], nil
}

func TestServiceAdmitsWithoutAnyCapWithoutTouchingTheLedger(t *testing.T) {
	l := &ledger{}
	svc, err := NewService(Policy{Timezone: "UTC"}, l)
	require.NoError(t, err)

	res, err := svc.Admit(context.Background(), "attempt-1", settings.Identity{Provider: "minimax", Model: "MiniMax-M2.7"}, time.Now())
	require.NoError(t, err)
	assert.True(t, res.Admitted)
	assert.Empty(t, l.admissions, "an installation without budgets must not write admissions")
}

func TestServicePassesTheCanonicalLimitsAndPeriod(t *testing.T) {
	l := &ledger{result: Result{Admitted: true}}
	policy := Policy{
		Timezone:  "Asia/Yerevan",
		Providers: map[string]int{"minimax": 100},
		Models:    map[string]int{"minimax/MiniMax-M2.7": 10},
	}
	svc, err := NewService(policy, l)
	require.NoError(t, err)

	now := time.Date(2026, 12, 11, 21, 30, 0, 0, time.UTC)
	id := settings.Identity{Provider: "minimax", Model: "MiniMax-M2.7"}
	res, err := svc.Admit(context.Background(), "attempt-1", id, now)
	require.NoError(t, err)
	assert.True(t, res.Admitted)
	require.Len(t, l.admissions, 1)
	got := l.admissions[0]
	assert.Equal(t, "attempt-1", got.AttemptID)
	assert.Equal(t, id, got.Identity)
	require.NotNil(t, got.ProviderLimit)
	assert.Equal(t, 100, *got.ProviderLimit)
	require.NotNil(t, got.ModelLimit)
	assert.Equal(t, 10, *got.ModelLimit)
	assert.Equal(t, time.Date(2026, 12, 11, 20, 0, 0, 0, time.UTC), got.Period.Start)
	assert.Equal(t, time.Date(2026, 12, 12, 20, 0, 0, 0, time.UTC), got.Period.End)
}

// A ledger that cannot be read is not capacity: the attempt is refused
// instead of admitted.
func TestServiceFailsClosedWhenTheLedgerFails(t *testing.T) {
	l := &ledger{err: errors.New("database is locked")}
	svc, err := NewService(Policy{Timezone: "UTC", Providers: map[string]int{"minimax": 10}}, l)
	require.NoError(t, err)

	res, err := svc.Admit(context.Background(), "attempt-1", settings.Identity{Provider: "minimax"}, time.Now())
	require.Error(t, err)
	assert.False(t, res.Admitted)
}

func TestStatusReportsTheCapsAndWhatIsLeft(t *testing.T) {
	l := &ledger{counts: [2]int64{7, 3}}
	policy := Policy{
		Timezone:  "UTC",
		Providers: map[string]int{"minimax": 10},
		Models:    map[string]int{"minimax/MiniMax-M2.7": 5},
	}
	svc, err := NewService(policy, l)
	require.NoError(t, err)

	status, err := svc.Status(context.Background(), settings.Identity{Provider: "minimax", Model: "MiniMax-M2.7"}, time.Now())
	require.NoError(t, err)
	assert.Equal(t, "UTC", status.Timezone)
	require.NotNil(t, status.Provider.Limit)
	assert.Equal(t, 10, *status.Provider.Limit)
	assert.EqualValues(t, 7, status.Provider.Admitted)
	require.NotNil(t, status.Provider.Remaining)
	assert.Equal(t, 3, *status.Provider.Remaining)
	require.NotNil(t, status.Model.Limit)
	// The model scope counts only the requests of that model, so it is below
	// the provider-wide count.
	assert.EqualValues(t, 3, status.Model.Admitted)
	require.NotNil(t, status.Model.Remaining)
	assert.Equal(t, 2, *status.Model.Remaining)
	assert.True(t, status.Reset().After(time.Now()))
}

func TestNewServiceRefusesAnUnknownTimezone(t *testing.T) {
	_, err := NewService(Policy{Timezone: "Mars/Olympus"}, &ledger{})
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrUnknownTimezone)
}

// The ledger is the authority for every cap, so a service without one is
// refused at startup instead of panicking on the first admission.
func TestNewServiceRejectsNilLedger(t *testing.T) {
	_, err := NewService(Policy{Timezone: "UTC"}, nil)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrNoLedger)

	// A typed nil pointer is missing too: it would panic on the first call.
	var typedNil *ledger
	_, err = NewService(Policy{Timezone: "UTC"}, typedNil)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrNoLedger)
}
