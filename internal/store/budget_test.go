package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gazon1/quota-router/internal/budget"
	"github.com/gazon1/quota-router/internal/settings"
)

// period is the budget period the tests charge attempts to.
func testPeriod() budget.Period {
	return budget.PeriodAt(time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC), time.UTC)
}

func admission(attemptID string, id settings.Identity) budget.Admission {
	period := testPeriod()
	return budget.Admission{
		AttemptID: attemptID,
		Identity:  id,
		At:        period.Start.Add(time.Hour),
		Period:    period,
	}
}

// An admitted attempt is recorded once, and the provider scope aggregates
// every model under the provider while the model scope counts only that
// model.
func TestAdmitRecordsAndCountsTheScopes(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)

	first := settings.Identity{Provider: "minimax", Model: "MiniMax-M2.7"}
	second := settings.Identity{Provider: "minimax", Model: "MiniMax-M3"}

	res, err := s.Admit(ctx, admission("attempt-1", first))
	require.NoError(t, err)
	assert.True(t, res.Admitted)

	res, err = s.Admit(ctx, admission("attempt-2", second))
	require.NoError(t, err)
	assert.True(t, res.Admitted)

	providerCount, modelCount, err := s.Counts(ctx, "minimax", "MiniMax-M2.7", testPeriod())
	require.NoError(t, err)
	assert.EqualValues(t, 2, providerCount, "the provider scope must aggregate every model under it")
	assert.EqualValues(t, 1, modelCount, "the model scope counts only its own model")
}

// Two aliases that reach the same upstream model share one counter: the
// budget key is the canonical identity, not the alias.
func TestAdmitChargesBothAliasesOfOneModelToOneCounter(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)

	id := settings.Identity{Provider: "minimax", Model: "MiniMax-M2.7"}
	limit := 1
	first := admission("alias-fast-attempt", id)
	first.ModelLimit = &limit
	res, err := s.Admit(ctx, first)
	require.NoError(t, err)
	assert.True(t, res.Admitted)

	// The second alias reaches the same upstream model, so the cap is spent.
	second := admission("alias-slow-attempt", id)
	second.ModelLimit = &limit
	res, err = s.Admit(ctx, second)
	require.NoError(t, err)
	assert.False(t, res.Admitted)
	assert.Equal(t, budget.ReasonModelLimit, res.Reason)

	providerCount, modelCount, err := s.Counts(ctx, "minimax", "MiniMax-M2.7", testPeriod())
	require.NoError(t, err)
	assert.EqualValues(t, 1, providerCount)
	assert.EqualValues(t, 1, modelCount)
}

// An attempt outside the period does not count towards it.
func TestAdmitCountsOnlyTheCurrentPeriod(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)

	id := settings.Identity{Provider: "minimax", Model: "MiniMax-M2.7"}
	limit := 1

	// Yesterday's attempt: charged to yesterday's period.
	yesterday := budget.PeriodAt(time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC), time.UTC)
	old := budget.Admission{
		AttemptID:  "yesterday",
		Identity:   id,
		At:         yesterday.Start.Add(time.Hour),
		Period:     yesterday,
		ModelLimit: &limit,
	}
	res, err := s.Admit(ctx, old)
	require.NoError(t, err)
	assert.True(t, res.Admitted)

	today := admission("today", id)
	today.ModelLimit = &limit
	res, err = s.Admit(ctx, today)
	require.NoError(t, err)
	assert.True(t, res.Admitted, "yesterday's attempt must not spend today's cap")

	providerCount, _, err := s.Counts(ctx, "minimax", "MiniMax-M2.7", testPeriod())
	require.NoError(t, err)
	assert.EqualValues(t, 1, providerCount)
}

// A cap of zero denies every request, and an absent cap is unlimited.
func TestAdmitHonoursZeroAndUnsetLimits(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	id := settings.Identity{Provider: "minimax", Model: "MiniMax-M2.7"}

	zero := admission("denied", id)
	zero.ModelLimit = intPtr(0)
	res, err := s.Admit(ctx, zero)
	require.NoError(t, err)
	assert.False(t, res.Admitted)
	assert.Equal(t, budget.ReasonModelLimit, res.Reason)

	unlimited := admission("allowed", id)
	res, err = s.Admit(ctx, unlimited)
	require.NoError(t, err)
	assert.True(t, res.Admitted)

	// The refused attempt is not recorded: the ledger holds admitted attempts.
	providerCount, _, err := s.Counts(ctx, "minimax", "MiniMax-M2.7", testPeriod())
	require.NoError(t, err)
	assert.EqualValues(t, 1, providerCount)
}

// One attempt identity consumes at most one slot, and a retry carries a new
// identity.
func TestAdmitRefusesADuplicateAttemptIdentity(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	id := settings.Identity{Provider: "minimax", Model: "MiniMax-M2.7"}

	_, err := s.Admit(ctx, admission("attempt-1", id))
	require.NoError(t, err)

	_, err = s.Admit(ctx, admission("attempt-1", id))
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrAttemptAdmitted)

	providerCount, _, err := s.Counts(ctx, "minimax", "MiniMax-M2.7", testPeriod())
	require.NoError(t, err)
	assert.EqualValues(t, 1, providerCount, "a redelivered attempt must not charge a second slot")

	// A retry is a new attempt and consumes a new slot.
	_, err = s.Admit(ctx, admission("attempt-2", id))
	require.NoError(t, err)
	providerCount, _, err = s.Counts(ctx, "minimax", "MiniMax-M2.7", testPeriod())
	require.NoError(t, err)
	assert.EqualValues(t, 2, providerCount)
}

// A broken admission is refused with its own error and charges nothing: a
// count that cannot be attributed to a real attempt is not a count.
func TestAdmitRefusesAnInvalidAdmission(t *testing.T) {
	id := settings.Identity{Provider: "minimax", Model: "MiniMax-M2.7"}
	period := testPeriod()
	empty := ""
	negative := -1

	cases := []struct {
		name   string
		mutate func(a *budget.Admission)
	}{
		{"empty attempt id", func(a *budget.Admission) { a.AttemptID = empty }},
		{"empty provider", func(a *budget.Admission) { a.Identity.Provider = empty }},
		{"empty model", func(a *budget.Admission) { a.Identity.Model = empty }},
		{"empty period", func(a *budget.Admission) { a.Period = budget.Period{} }},
		{"period start after its end", func(a *budget.Admission) { a.Period = budget.Period{Start: period.End, End: period.Start} }},
		{"attempt before the period", func(a *budget.Admission) { a.At = period.Start.Add(-time.Nanosecond) }},
		{"attempt at the end of the period", func(a *budget.Admission) { a.At = period.End }},
		{"attempt after the period", func(a *budget.Admission) { a.At = period.End.Add(time.Hour) }},
		{"negative provider limit", func(a *budget.Admission) { a.ProviderLimit = &negative }},
		{"negative model limit", func(a *budget.Admission) { a.ModelLimit = &negative }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			s, _ := openMigrated(t)

			a := admission("attempt-1", id)
			tc.mutate(&a)

			res, err := s.Admit(ctx, a)
			require.Error(t, err)
			assert.ErrorIs(t, err, budget.ErrInvalidAdmission)
			assert.NotErrorIs(t, err, ErrAttemptAdmitted, "an invalid admission is not a redelivery")
			assert.False(t, res.Admitted)

			providerCount, modelCount, err := s.Counts(ctx, id.Provider, id.Model, period)
			require.NoError(t, err)
			assert.EqualValues(t, 0, providerCount, "an invalid admission must not be charged")
			assert.EqualValues(t, 0, modelCount)
		})
	}
}

// Only a repeated attempt identity is a redelivery. The other constraint
// violations are real faults and keep their own classification instead of
// hiding behind ErrAttemptAdmitted.
func TestOnlyARepeatedAttemptIdentityIsARedelivery(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)

	// A NOT NULL violation is a fault of the write, not a redelivery.
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO budget_admissions (attempt_id, provider, model, admitted_at) VALUES (?, NULL, ?, ?)`,
		"attempt-1", "MiniMax-M2.7", ts(testPeriod().Start))
	require.Error(t, err)
	assert.False(t, isUniqueViolation(err), "a NOT NULL violation is not a uniqueness violation")

	// The same attempt identity twice is a redelivery.
	id := settings.Identity{Provider: "minimax", Model: "MiniMax-M2.7"}
	_, err = s.Admit(ctx, admission("attempt-1", id))
	require.NoError(t, err)
	_, err = s.Admit(ctx, admission("attempt-1", id))
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrAttemptAdmitted)
}

// The provider and the model caps are checked together: the request is
// refused when either of them is spent.
func TestAdmitAppliesTheProviderAndTheModelCapTogether(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)

	other := settings.Identity{Provider: "minimax", Model: "MiniMax-M3"}
	providerLimit := 1
	first := admission("attempt-1", other)
	first.ProviderLimit = &providerLimit
	res, err := s.Admit(ctx, first)
	require.NoError(t, err)
	assert.True(t, res.Admitted)

	id := settings.Identity{Provider: "minimax", Model: "MiniMax-M2.7"}
	second := admission("attempt-2", id)
	second.ProviderLimit = &providerLimit
	second.ModelLimit = intPtr(10)
	res, err = s.Admit(ctx, second)
	require.NoError(t, err)
	assert.False(t, res.Admitted)
	assert.Equal(t, budget.ReasonProviderLimit, res.Reason)
}

// The cap holds under concurrency: many requests at the boundary never admit
// more than the configured limit.
func TestAdmitNeverExceedsTheLimitUnderConcurrency(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)

	const limit = 10
	const attempts = 60
	id := settings.Identity{Provider: "minimax", Model: "MiniMax-M2.7"}

	var wg sync.WaitGroup
	var mu sync.Mutex
	admitted := 0
	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			a := admission(fmt.Sprintf("attempt-%d", i), id)
			a.ProviderLimit = intPtr(limit)
			res, err := s.Admit(ctx, a)
			if err != nil {
				t.Errorf("Admit: %v", err)
				return
			}
			if res.Admitted {
				mu.Lock()
				admitted++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()

	assert.Equal(t, limit, admitted, "the limit must hold under concurrency")
	providerCount, _, err := s.Counts(ctx, "minimax", "MiniMax-M2.7", testPeriod())
	require.NoError(t, err)
	assert.EqualValues(t, limit, providerCount)
}

// The admission is durable: it survives a restart and a reopen of the
// database.
func TestAdmitSurvivesAReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")
	s, err := Open(Config{Path: path, BusyTimeout: 5 * time.Second}, testLog())
	require.NoError(t, err)
	require.NoError(t, s.Migrate(ctx))

	id := settings.Identity{Provider: "minimax", Model: "MiniMax-M2.7"}
	_, err = s.Admit(ctx, admission("attempt-1", id))
	require.NoError(t, err)
	require.NoError(t, s.Close())

	again, err := Open(Config{Path: path, BusyTimeout: 5 * time.Second}, testLog())
	require.NoError(t, err)
	defer again.Close()
	providerCount, _, err := again.Counts(ctx, "minimax", "MiniMax-M2.7", testPeriod())
	require.NoError(t, err)
	assert.EqualValues(t, 1, providerCount)
}

// A database that cannot be read is not capacity: the admission fails and
// nothing is charged.
func TestAdmitFailsClosedWhenTheDatabaseFails(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	id := settings.Identity{Provider: "minimax", Model: "MiniMax-M2.7"}

	require.NoError(t, s.Close())

	res, err := s.Admit(ctx, admission("attempt-1", id))
	require.Error(t, err)
	assert.False(t, res.Admitted)
}

// Two controller processes on the same database share the cap: the admission
// is serialized by the write lock, so the limit holds across processes.
func TestAdmitHoldsTheLimitAcrossProcesses(t *testing.T) {
	if os.Getenv("QUOTA_ROUTER_BUDGET_HELPER") == "1" {
		helperAdmit(t)
		return
	}

	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "shared.db")
	s, err := Open(Config{Path: path, BusyTimeout: 10 * time.Second}, testLog())
	require.NoError(t, err)
	require.NoError(t, s.Migrate(ctx))
	require.NoError(t, s.Close())

	const limit = 10
	const attempts = 20
	var wg sync.WaitGroup
	admitted := 0
	var mu sync.Mutex
	for worker := 0; worker < 2; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			cmd := exec.Command(os.Args[0], "-test.run=TestAdmitHoldsTheLimitAcrossProcesses")
			cmd.Env = append(os.Environ(),
				"QUOTA_ROUTER_BUDGET_HELPER=1",
				"QUOTA_ROUTER_BUDGET_DB="+path,
				fmt.Sprintf("QUOTA_ROUTER_BUDGET_WORKER=%d", worker),
				fmt.Sprintf("QUOTA_ROUTER_BUDGET_LIMIT=%d", limit),
				fmt.Sprintf("QUOTA_ROUTER_BUDGET_ATTEMPTS=%d", attempts),
			)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Errorf("helper process: %v: %s", err, out)
				return
			}
			var n int
			if _, err := fmt.Sscanf(string(out), "admitted=%d", &n); err != nil {
				t.Errorf("read the helper output %q: %v", out, err)
				return
			}
			mu.Lock()
			admitted += n
			mu.Unlock()
		}(worker)
	}
	wg.Wait()

	assert.Equal(t, limit, admitted, "the limit must hold across processes")
}

// helperAdmit is the child process of the cross-process test: it admits
// attempts against the shared database and reports how many got a slot.
func helperAdmit(t *testing.T) {
	path := os.Getenv("QUOTA_ROUTER_BUDGET_DB")
	worker := os.Getenv("QUOTA_ROUTER_BUDGET_WORKER")
	var limitValue, attemptCount int
	var err error
	_, err = fmt.Sscanf(os.Getenv("QUOTA_ROUTER_BUDGET_LIMIT"), "%d", &limitValue)
	require.NoError(t, err)
	_, err = fmt.Sscanf(os.Getenv("QUOTA_ROUTER_BUDGET_ATTEMPTS"), "%d", &attemptCount)
	require.NoError(t, err)

	s, err := Open(Config{Path: path, BusyTimeout: 10 * time.Second}, testLog())
	require.NoError(t, err)
	defer s.Close()

	id := settings.Identity{Provider: "minimax", Model: "MiniMax-M2.7"}
	admitted := 0
	for i := 0; i < attemptCount; i++ {
		a := admission(fmt.Sprintf("worker-%s-attempt-%d", worker, i), id)
		a.ProviderLimit = &limitValue
		res, err := s.Admit(context.Background(), a)
		if err != nil {
			t.Fatalf("Admit: %v", err)
		}
		if res.Admitted {
			admitted++
		}
	}
	fmt.Printf("admitted=%d\n", admitted)
}

// Retention must not delete a record that still counts towards the running
// period, and must delete the ones that no longer do.
func TestPruneKeepsTheAdmissionsOfTheRunningPeriod(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	id := settings.Identity{Provider: "minimax", Model: "MiniMax-M2.7"}

	now := time.Now().UTC()
	current := budget.Admission{
		AttemptID: "current",
		Identity:  id,
		At:        now,
		Period:    budget.PeriodAt(now, time.UTC),
	}
	_, err := s.Admit(ctx, current)
	require.NoError(t, err)

	old := budget.Admission{
		AttemptID: "old",
		Identity:  id,
		At:        now.Add(-30 * 24 * time.Hour),
		Period:    budget.PeriodAt(now.Add(-30*24*time.Hour), time.UTC),
	}
	_, err = s.Admit(ctx, old)
	require.NoError(t, err)

	// A retention below the floor is raised to it, so the running period is
	// never pruned.
	deleted, err := s.Prune(ctx, Retention{BudgetAdmissions: time.Hour}, now)
	require.NoError(t, err)
	assert.EqualValues(t, 1, deleted["budget_admissions"])

	providerCount, _, err := s.Counts(ctx, "minimax", "MiniMax-M2.7", budget.PeriodAt(now, time.UTC))
	require.NoError(t, err)
	assert.EqualValues(t, 1, providerCount, "the running period must keep its records")
}

// A failed transaction leaves nothing behind: the admission is not recorded
// when the write fails.
func TestAdmitRollsBackAFailedWrite(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	id := settings.Identity{Provider: "minimax", Model: "MiniMax-M2.7"}

	_, err := s.Admit(ctx, admission("attempt-1", id))
	require.NoError(t, err)

	// The second write fails on the unique attempt identity, so the whole
	// transaction is rolled back and no count is charged twice.
	_, err = s.Admit(ctx, admission("attempt-1", id))
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrAttemptAdmitted))

	providerCount, _, err := s.Counts(ctx, "minimax", "MiniMax-M2.7", testPeriod())
	require.NoError(t, err)
	assert.EqualValues(t, 1, providerCount)
}

// The period is computed from the stored timestamps, so a timezone change
// moves the day the admissions are counted in: the same record belongs to a
// different local day once the zone changes.
func TestCountsFollowTheConfiguredTimezone(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)

	// 19:00 UTC is 23:00 in Yerevan, so the record belongs to the UTC day and
	// not to the Yerevan day that starts an hour later.
	admittedAt := time.Date(2026, 12, 11, 19, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 11, 23, 0, 0, 0, time.UTC)
	utcPeriod := budget.PeriodAt(now, time.UTC)
	loc, err := time.LoadLocation("Asia/Yerevan")
	require.NoError(t, err)
	localPeriod := budget.PeriodAt(now, loc)

	id := settings.Identity{Provider: "minimax", Model: "MiniMax-M2.7"}
	_, err = s.Admit(ctx, budget.Admission{
		AttemptID: "attempt-1",
		Identity:  id,
		At:        admittedAt,
		Period:    utcPeriod,
	})
	require.NoError(t, err)

	utcCount, _, err := s.Counts(ctx, "minimax", "MiniMax-M2.7", utcPeriod)
	require.NoError(t, err)
	assert.EqualValues(t, 1, utcCount)

	// In the local zone the day started an hour later, so the record belongs to
	// the previous local day and is not counted any more.
	localCount, _, err := s.Counts(ctx, "minimax", "MiniMax-M2.7", localPeriod)
	require.NoError(t, err)
	assert.EqualValues(t, 0, localCount, "the record belongs to the previous local day")
}

// A ledger that cannot be read is not capacity: a missing table refuses the
// request instead of admitting it without a count.
func TestAdmitFailsClosedWhenTheLedgerIsMissing(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	id := settings.Identity{Provider: "minimax", Model: "MiniMax-M2.7"}

	_, err := s.db.ExecContext(ctx, "DROP TABLE budget_admissions")
	require.NoError(t, err)

	res, err := s.Admit(ctx, admission("attempt-1", id))
	require.Error(t, err)
	assert.False(t, res.Admitted)
}

func TestBudgetCountsAggregatesAndRespectsPeriod(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)

	p := testPeriod()
	id1 := settings.Identity{Provider: "minimax", Model: "MiniMax-M2.7"}
	id2 := settings.Identity{Provider: "minimax", Model: "MiniMax-M3"}
	id3 := settings.Identity{Provider: "openai", Model: "gpt-4o"}

	for _, a := range []budget.Admission{
		{AttemptID: "a1", Identity: id1, At: p.Start.Add(time.Hour), Period: p},
		{AttemptID: "a2", Identity: id1, At: p.Start.Add(2 * time.Hour), Period: p},
		{AttemptID: "a3", Identity: id2, At: p.Start.Add(3 * time.Hour), Period: p},
		{AttemptID: "a4", Identity: id3, At: p.Start.Add(4 * time.Hour), Period: p},
	} {
		res, err := s.Admit(ctx, a)
		require.NoError(t, err)
		require.True(t, res.Admitted)
	}
	// outside period
	outside := budget.Admission{AttemptID: "a5", Identity: id1, At: p.End.Add(time.Hour), Period: budget.PeriodAt(p.End.Add(time.Hour), time.UTC)}
	outsideRes, outsideErr := s.Admit(ctx, outside)
	require.NoError(t, outsideErr)
	require.True(t, outsideRes.Admitted)

	counts, err := s.BudgetCounts(ctx, p)
	require.NoError(t, err)
	require.NotNil(t, counts.Providers)
	require.NotNil(t, counts.Models)
	assert.EqualValues(t, 3, counts.Providers["minimax"])
	assert.EqualValues(t, 1, counts.Providers["openai"])
	assert.EqualValues(t, 2, counts.Models["minimax/MiniMax-M2.7"])
	assert.EqualValues(t, 1, counts.Models["minimax/MiniMax-M3"])
	assert.EqualValues(t, 1, counts.Models["openai/gpt-4o"])
}

func TestBudgetCountsEmptyResultHasNonNilMaps(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	counts, err := s.BudgetCounts(ctx, testPeriod())
	require.NoError(t, err)
	assert.NotNil(t, counts.Providers)
	assert.NotNil(t, counts.Models)
}
