// Package budget implements the local daily request budgets: the period an
// attempt is charged to, the caps that apply to it, and the admission
// decision.
//
// A budget is a local cap on the requests this installation routes. It is not
// a provider subscription quota: nothing here subtracts from a provider's
// quota, and no provider quota is inferred from a budget. An admission is the
// unit the cap counts: once the ledger admits an attempt, a later refusal of
// the local dispatch does not undo it. Provider usage telemetry is
// observational and is not the budget counter.
package budget

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/gazon1/quota-router/internal/settings"
)

// Period is the budget period: one local calendar day, expressed in UTC.
// Start is inclusive and End is exclusive, so an attempt at exactly End
// belongs to the next period.
type Period struct {
	Start time.Time
	End   time.Time
}

// PeriodAt returns the local calendar day that contains now. The day runs
// from local midnight to the next local midnight, so a DST day is 23 or 25
// hours long and never exactly 24.
//
// The local midnight is not an instant on every day: where the clock jumps
// forward at midnight the day starts an hour later, and the day still ends
// where the next local day starts.
func PeriodAt(now time.Time, loc *time.Location) Period {
	if loc == nil {
		loc = time.UTC
	}
	local := now.In(loc)
	y, m, d := local.Date()
	return Period{Start: startOfLocalDay(y, m, d, loc), End: startOfLocalDay(y, m, d+1, loc)}
}

// startOfLocalDay returns the first instant of the local calendar day of the
// date (y, m, d), in UTC.
//
// The local midnight does not exist where the clock jumps forward at
// midnight, and Go normalises the missing midnight into the previous day. The
// day therefore starts at the first instant that really belongs to it, so the
// period is the day the operator sees and not the one the offset table
// suggests. A date that does not exist at all (a country that skipped a day)
// starts at the first instant of the next day that does.
func startOfLocalDay(y int, m time.Month, d int, loc *time.Location) time.Time {
	// The wall-clock midnight of the date as a UTC instant, moved by the
	// offset of the zone: the day boundary is the local midnight in one of
	// the two offsets that surround the date.
	midnight := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	_, before := time.Date(y, m, d-1, 12, 0, 0, 0, loc).Zone()
	_, during := time.Date(y, m, d, 12, 0, 0, 0, loc).Zone()
	candidates := []time.Time{
		midnight.Add(-time.Duration(before) * time.Second),
		midnight.Add(-time.Duration(during) * time.Second),
	}

	// The boundary is the earliest candidate that already belongs to the day
	// or to a later one.
	var boundary time.Time
	for _, candidate := range candidates {
		if !atOrAfterLocalDate(candidate, y, m, d, loc) {
			continue
		}
		if boundary.IsZero() || candidate.Before(boundary) {
			boundary = candidate
		}
	}
	if !boundary.IsZero() {
		return boundary
	}

	// The clock moved back over the date, so neither candidate reaches it.
	// The day starts at the first instant that reaches it again.
	boundary = candidates[0]
	if candidates[1].After(boundary) {
		boundary = candidates[1]
	}
	for i := 0; i < 48*60; i++ {
		boundary = boundary.Add(time.Minute)
		if atOrAfterLocalDate(boundary, y, m, d, loc) {
			return boundary
		}
	}
	return boundary
}

// atOrAfterLocalDate reports whether the instant belongs to the local date
// (y, m, d) or to a later one.
func atOrAfterLocalDate(instant time.Time, y int, m time.Month, d int, loc *time.Location) bool {
	ly, lm, ld := instant.In(loc).Date()
	if ly != y {
		return ly > y
	}
	if lm != m {
		return lm > m
	}
	return ld >= d
}

// Policy is the operator-configured budget policy: the daily cap of each
// canonical provider and of each canonical provider and model.
//
// A cap that is not in the map is unlimited; a cap of zero denies every
// request. The map key is the canonical identity, never a client alias.
type Policy struct {
	// Timezone is the IANA zone whose local calendar day is the budget period.
	Timezone string
	// Providers holds the daily cap of each canonical provider id.
	Providers map[string]int
	// Models holds the daily cap of each canonical provider and model key.
	Models map[string]int
}

// ProviderLimit returns the daily cap of a provider and whether one is set.
func (p Policy) ProviderLimit(provider string) (int, bool) {
	v, ok := p.Providers[provider]
	return v, ok
}

// ModelLimit returns the daily cap of a canonical provider and model and
// whether one is set.
func (p Policy) ModelLimit(id settings.Identity) (int, bool) {
	v, ok := p.Models[id.Key()]
	return v, ok
}

// Limited reports whether the policy caps anything at all.
func (p Policy) Limited() bool { return len(p.Providers) > 0 || len(p.Models) > 0 }

// The reason codes explain a refusal. They name the cap that ran out, never
// a provider message or a payload.
const (
	ReasonProviderLimit = "provider_daily_limit"
	ReasonModelLimit    = "model_daily_limit"
)

// Result is the outcome of an admission.
type Result struct {
	// Admitted reports whether the attempt got a slot.
	Admitted bool
	// Reason names the cap that refused the attempt; empty when it was
	// admitted.
	Reason string
	// ProviderCount and ModelCount are the counts the decision was made on.
	ProviderCount int64
	ModelCount    int64
	// Period is the period the admission was charged to.
	Period Period
}

// Decide applies the caps to the counts of the current period. The caps are
// conjunctive: an attempt is admitted only when every applicable cap has
// capacity left.
func Decide(providerCount, modelCount int64, providerLimit, modelLimit *int) Result {
	res := Result{Admitted: true, ProviderCount: providerCount, ModelCount: modelCount}
	if providerLimit != nil && providerCount >= int64(*providerLimit) {
		res.Admitted = false
		res.Reason = ReasonProviderLimit
		return res
	}
	if modelLimit != nil && modelCount >= int64(*modelLimit) {
		res.Admitted = false
		res.Reason = ReasonModelLimit
		return res
	}
	return res
}

// Remaining returns how much of a cap is left. It is nil for an unlimited
// scope and never negative.
func Remaining(limit *int, admitted int64) *int {
	if limit == nil {
		return nil
	}
	left := *limit - int(admitted)
	if left < 0 {
		left = 0
	}
	return &left
}

// Scope is the state of one cap in the current period.
type Scope struct {
	// Limit is the configured cap; nil when the scope is unlimited.
	Limit *int
	// Admitted is how many attempts the scope has admitted.
	Admitted int64
	// Remaining is how many attempts the scope can still admit; nil when the
	// scope is unlimited.
	Remaining *int
}

// Status is the read view of a budget.
type Status struct {
	// Timezone is the zone the period runs in.
	Timezone string
	// Period is the current period.
	Period Period
	// Provider is the provider-wide scope, Model the provider and model scope.
	Provider Scope
	Model    Scope
}

// Reset is the instant the current period ends and the next one begins.
func (s Status) Reset() time.Time { return s.Period.End }

// Admission is one attempt asking for a budget slot.
type Admission struct {
	// AttemptID is the opaque identity of the attempt. It is unique: the same
	// identity never consumes two slots, and a retry gets a new one.
	AttemptID string
	// Identity is the canonical provider and model the attempt resolves to.
	Identity settings.Identity
	// At is the instant the attempt was admitted, in UTC.
	At time.Time
	// Period is the period the attempt is charged to.
	Period Period
	// ProviderLimit and ModelLimit are the caps that apply; nil is unlimited.
	ProviderLimit *int
	ModelLimit    *int
}

// Ledger is the durable admission ledger the service counts against. It is
// the authority for a cap: callback rows and usage telemetry are
// observational and may be missing.
type Ledger interface {
	Admit(ctx context.Context, a Admission) (Result, error)
	Counts(ctx context.Context, provider, model string, period Period) (providerCount, modelCount int64, err error)
}

// ErrInvalidAdmission reports an admission that breaks the contract of the
// ledger: a missing attempt identity or canonical identity, a period that
// does not contain the attempt, or a negative cap. Such an admission is
// refused instead of charged, because counting it would make the cap wrong
// in a way nobody could see.
var ErrInvalidAdmission = errors.New("budget: invalid admission")

// Validate checks the invariants of an admission: the attempt identity and
// the canonical identity are present, the period is a non-empty half-open
// interval that contains the attempt instant, and the caps are not
// negative.
//
// The period is not repaired here: the service computes it, and a period that
// does not contain the attempt is a bug of the caller, not something to fix
// silently.
func (a Admission) Validate() error {
	if a.AttemptID == "" {
		return fmt.Errorf("%w: empty attempt id", ErrInvalidAdmission)
	}
	if a.Identity.Provider == "" {
		return fmt.Errorf("%w: empty canonical provider", ErrInvalidAdmission)
	}
	if a.Identity.Model == "" {
		return fmt.Errorf("%w: empty canonical model", ErrInvalidAdmission)
	}
	if !a.Period.Start.Before(a.Period.End) {
		return fmt.Errorf("%w: period start %s is not before its end %s", ErrInvalidAdmission, a.Period.Start, a.Period.End)
	}
	if a.At.Before(a.Period.Start) || !a.At.Before(a.Period.End) {
		return fmt.Errorf("%w: attempt instant %s is outside the period [%s, %s)", ErrInvalidAdmission, a.At, a.Period.Start, a.Period.End)
	}
	if a.ProviderLimit != nil && *a.ProviderLimit < 0 {
		return fmt.Errorf("%w: negative provider limit %d", ErrInvalidAdmission, *a.ProviderLimit)
	}
	if a.ModelLimit != nil && *a.ModelLimit < 0 {
		return fmt.Errorf("%w: negative model limit %d", ErrInvalidAdmission, *a.ModelLimit)
	}
	return nil
}

// ErrUnknownTimezone reports a policy whose zone cannot be resolved. The
// loader rejects such a configuration, so a service only sees it when a
// policy was built by hand.
var ErrUnknownTimezone = errors.New("budget: unknown timezone")

// ErrNoLedger reports a service built without a ledger. The ledger is the
// authority for every cap, so a service without one is refused at startup
// instead of panicking on the first admission.
var ErrNoLedger = errors.New("budget: the ledger is required")

// Service admits attempts against the policy and the ledger.
type Service struct {
	policy Policy
	loc    *time.Location
	ledger Ledger
}

// NewService builds the service. The policy's timezone must be an IANA name;
// an unknown one is refused rather than silently resolved to UTC.
func NewService(policy Policy, ledger Ledger) (*Service, error) {
	if isNilLedger(ledger) {
		return nil, ErrNoLedger
	}
	loc, err := time.LoadLocation(policy.Timezone)
	if err != nil {
		return nil, fmt.Errorf("%w: %q", ErrUnknownTimezone, policy.Timezone)
	}
	return &Service{policy: policy, loc: loc, ledger: ledger}, nil
}

// isNilLedger reports whether the ledger is missing. A typed nil pointer is
// missing too: it would panic on the first admission instead of failing at
// startup.
func isNilLedger(ledger Ledger) bool {
	if ledger == nil {
		return true
	}
	v := reflect.ValueOf(ledger)
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan:
		return v.IsNil()
	}
	return false
}

// Admit charges one attempt to the current period and reports whether it
// fits. An attempt with no applicable cap is admitted without touching the
// ledger: an installation without budgets behaves exactly as before.
//
// A ledger error fails closed: the attempt is not admitted, because a count
// that cannot be verified is not capacity.
func (s *Service) Admit(ctx context.Context, attemptID string, id settings.Identity, now time.Time) (Result, error) {
	providerLimit, hasProvider := s.policy.ProviderLimit(id.Provider)
	modelLimit, hasModel := s.policy.ModelLimit(id)
	period := PeriodAt(now, s.loc)
	if !hasProvider && !hasModel {
		return Result{Admitted: true, Period: period}, nil
	}
	admission := Admission{
		AttemptID:     attemptID,
		Identity:      id,
		At:            now.UTC(),
		Period:        period,
		ProviderLimit: limitPtr(providerLimit, hasProvider),
		ModelLimit:    limitPtr(modelLimit, hasModel),
	}
	result, err := s.ledger.Admit(ctx, admission)
	if err != nil {
		return Result{}, err
	}
	result.Period = period
	return result, nil
}

// Status reports the current state of a budget: the caps, how much of them
// is used, what is left, when the period ends and the zone it runs in.
func (s *Service) Status(ctx context.Context, id settings.Identity, now time.Time) (Status, error) {
	period := PeriodAt(now, s.loc)
	providerCount, modelCount, err := s.ledger.Counts(ctx, id.Provider, id.Model, period)
	if err != nil {
		return Status{}, err
	}
	providerLimit, hasProvider := s.policy.ProviderLimit(id.Provider)
	modelLimit, hasModel := s.policy.ModelLimit(id)
	status := Status{Timezone: s.policy.Timezone, Period: period}
	if hasProvider {
		status.Provider = Scope{Limit: limitPtr(providerLimit, true), Admitted: providerCount, Remaining: Remaining(limitPtr(providerLimit, true), providerCount)}
	}
	if hasModel {
		status.Model = Scope{Limit: limitPtr(modelLimit, true), Admitted: modelCount, Remaining: Remaining(limitPtr(modelLimit, true), modelCount)}
	}
	return status, nil
}

// limitPtr returns a pointer to the limit, or nil when there is none.
func limitPtr(limit int, set bool) *int {
	if !set {
		return nil
	}
	return &limit
}
