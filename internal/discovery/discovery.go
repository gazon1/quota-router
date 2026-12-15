// Package discovery refreshes the model catalogue from the providers that
// document a model listing.
//
// Discovery is metadata synchronization, never a routing decision: a
// discovered model is a candidate, not a routable model. A model becomes
// routable when an operator puts it in the catalogue, and it then passes the
// same quota, account and capability checks as every other entry. The
// Controller stays the only authority for routing and quota.
//
// A provider that documents no listing is never asked for one: it keeps its
// explicit local model entries. A provider that stops answering keeps its
// last known good listing, and the status says the result is stale.
package discovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gazon1/quota-router/internal/config"
	"github.com/gazon1/quota-router/internal/settings"
	"github.com/gazon1/quota-router/internal/store"
)

// The states of a provider's discovery.
const (
	// StateUnknown is the state before the first refresh.
	StateUnknown = "unknown"
	// StateOK is the state after a refresh that established a listing.
	StateOK = "ok"
	// StateDegraded is the state after a refresh that did not. The last known
	// good listing stays in place and is reported as stale.
	StateDegraded = "degraded"
)

// The closed reasons of a refresh that did not establish a listing. They
// name the failure and never carry a credential or a provider body.
var (
	// ErrAuth means the provider refused the credential.
	ErrAuth = errors.New("the provider refused the credential")
	// ErrMalformed means the answer was not a model listing.
	ErrMalformed = errors.New("the answer was not a model listing")
	// ErrRateLimited means the provider refused the request for now.
	ErrRateLimited = errors.New("the provider refused the request for now")
	// ErrUnavailable means the provider did not answer.
	ErrUnavailable = errors.New("the provider did not answer")
	// ErrEmpty means the provider answered with a listing that names no model
	// at all. Such an answer is not credible: a provider that lists models
	// does not suddenly list none, and taking the answer at face value would
	// erase a working catalogue. It is refused like a malformed answer.
	ErrEmpty = errors.New("the listing names no model")
	// ErrIncomplete means the listing could not be read to the end: the
	// provider named more pages than the bounds allow, or the listing has
	// more models than the bounds allow. Such a listing is refused: a
	// truncated one would replace the models of the last good refresh and
	// make the models that are missing from it look retired.
	ErrIncomplete = errors.New("the listing is incomplete")
)

// Bounds of one refresh. A listing is small, and a provider that keeps
// answering with pages would otherwise hold the refresh forever.
const (
	// maxBody bounds the answer of one page.
	maxBody = 1 << 20
	// maxPages bounds the pages of one listing.
	maxPages = 20
	// maxModels bounds the models of one listing.
	maxModels = 5000
)

// Fetcher reads the model listing of one provider.
type Fetcher struct {
	// Client performs the request; nil means http.DefaultClient.
	Client *http.Client
	// URL is the listing endpoint: the inference base URL of the provider and
	// the documented path of its listing.
	URL string
	// Key is the credential of the provider. config.Secret keeps it out of
	// logs and formatted output.
	Key config.Secret
	// Timeout bounds one request.
	Timeout time.Duration
}

// Fetch reads the listing of the provider and returns the model ids it
// lists. The ids are the upstream ids of the provider, without a provider
// prefix: they are compared with the catalogue, which names the same ids.
//
// A listing is read page by page: a page may name the next one with a
// cursor, and the cursor is asked for again until the provider stops naming
// one. Duplicate ids are one model: a provider that lists a model twice does
// not make it two models.
//
// The listing is read to the end or it is refused. A listing that stops
// early - because the provider names more pages than the bounds allow, or
// because it repeats a cursor - is incomplete, and an incomplete listing
// would replace the models of the last good refresh with a subset of them.
func (f *Fetcher) Fetch(ctx context.Context) ([]string, error) {
	seen := map[string]bool{}
	models := []string{}
	cursor := ""
	// cursors are the cursors the provider already named. A provider that
	// names the same cursor again is not paging forward, and the refresh
	// would ask for the same page forever.
	cursors := map[string]bool{}
	for page := 0; page < maxPages; page++ {
		body, next, err := f.page(ctx, cursor)
		if err != nil {
			return nil, err
		}
		for _, id := range body {
			if seen[id] {
				continue
			}
			seen[id] = true
			models = append(models, id)
		}
		if len(models) > maxModels {
			return nil, fmt.Errorf("%w: the listing names more models than a listing may hold", ErrIncomplete)
		}
		if next == "" {
			// The listing ends here: there is no page left to ask for.
			cursor = ""
			break
		}
		if len(models) >= maxModels {
			// The provider promises another page and the bound of the models
			// is reached: the rest of the listing cannot be read, so the
			// listing is incomplete.
			return nil, fmt.Errorf("%w: the listing has more models than a listing may hold", ErrIncomplete)
		}
		if cursors[next] {
			return nil, fmt.Errorf("%w: the provider names a cursor it already named", ErrIncomplete)
		}
		cursors[next] = true
		cursor = next
	}
	if cursor != "" {
		// The last allowed page still promised another one: the listing was
		// not read to the end.
		return nil, fmt.Errorf("%w: the provider names more pages than a listing may hold", ErrIncomplete)
	}
	if len(models) == 0 {
		// A listing that names no model at all is refused, not published: a
		// provider that lists models does not suddenly list none, and taking
		// the answer at face value would erase a working catalogue. The last
		// known good listing stays in place and the status says the answer
		// was empty.
		return nil, ErrEmpty
	}
	sort.Strings(models)
	return models, nil
}

// page reads one page of the listing and returns its model ids and the
// cursor of the next page, if the provider names one.
func (f *Fetcher) page(ctx context.Context, cursor string) ([]string, string, error) {
	target := f.URL
	if cursor != "" {
		u, err := url.Parse(f.URL)
		if err != nil {
			return nil, "", fmt.Errorf("%w: %v", ErrMalformed, err)
		}
		q := u.Query()
		q.Set("after", cursor)
		u.RawQuery = q.Encode()
		target = u.String()
	}

	timeout := f.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if f.Key != "" {
		req.Header.Set("Authorization", "Bearer "+string(f.Key))
	}
	res, err := f.client().Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	if err != nil {
		return nil, "", fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if len(body) > maxBody {
		return nil, "", fmt.Errorf("%w: the answer is larger than a model listing", ErrMalformed)
	}
	switch {
	case res.StatusCode == http.StatusUnauthorized, res.StatusCode == http.StatusForbidden:
		return nil, "", ErrAuth
	case res.StatusCode == http.StatusTooManyRequests:
		return nil, "", ErrRateLimited
	case res.StatusCode < 200 || res.StatusCode >= 300:
		return nil, "", fmt.Errorf("%w: the provider answered %d", ErrUnavailable, res.StatusCode)
	}
	return parseListing(body)
}

// client is the HTTP client the fetcher uses. It never follows a redirect: a
// redirect would carry the credential of the provider to another origin, so a
// 3xx is an answer like any other and the refresh does not use it.
func (f *Fetcher) client() *http.Client {
	client := http.Client{}
	if f.Client != nil {
		client = *f.Client
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &client
}

// parseListing reads the documented listing: an object that calls itself a
// list and carries models, each with an id. A body that is not a listing says
// nothing about the provider, so it is refused rather than guessed at.
func parseListing(body []byte) ([]string, string, error) {
	var listing struct {
		Object string `json:"object"`
		Data   []struct {
			ID string `json:"id"`
		} `json:"data"`
		// next_cursor names the next page of the listing. It is optional: a
		// provider whose listing is one page does not name one.
		NextCursor string `json:"next_cursor"`
	}
	if err := json.Unmarshal(body, &listing); err != nil {
		return nil, "", fmt.Errorf("%w: %v", ErrMalformed, err)
	}
	if listing.Object != "list" {
		return nil, "", fmt.Errorf("%w: the answer calls itself %q", ErrMalformed, listing.Object)
	}
	if listing.Data == nil {
		return nil, "", fmt.Errorf("%w: the answer carries no list of models", ErrMalformed)
	}
	models := make([]string, 0, len(listing.Data))
	for _, m := range listing.Data {
		if m.ID == "" {
			return nil, "", fmt.Errorf("%w: a model of the answer has no id", ErrMalformed)
		}
		models = append(models, m.ID)
	}
	return models, listing.NextCursor, nil
}

// Target is one provider that is refreshed.
type Target struct {
	// Provider is the provider id of the catalogue.
	Provider string
	// Fetcher reads the listing of the provider.
	Fetcher *Fetcher
}

// Store persists the last known good listing of every provider. store.Store
// implements it.
type Store interface {
	SaveDiscovery(ctx context.Context, refresh store.DiscoveryRefresh) error
	// DiscoveryStates returns the state of the last refresh of every provider.
	DiscoveryStates(ctx context.Context) (map[string]store.DiscoveryState, error)
	// DiscoveryEntries returns the models of the last good refresh of every
	// provider.
	DiscoveryEntries(ctx context.Context) (map[string][]store.DiscoveryEntry, error)
}

// ProviderStatus is the state of one provider's discovery.
type ProviderStatus struct {
	Provider string `json:"provider"`
	// State is unknown, ok or degraded.
	State string `json:"state"`
	// LastAttemptAt is when the last refresh ran.
	LastAttemptAt *time.Time `json:"last_attempt_at,omitempty"`
	// LastSuccessAt is when the last refresh established a listing.
	LastSuccessAt *time.Time `json:"last_success_at,omitempty"`
	// NextAttemptAt is when the next refresh runs.
	NextAttemptAt *time.Time `json:"next_attempt_at,omitempty"`
	// Error is the reason of the last refresh that did not establish a
	// listing. It is a closed reason, never a provider body.
	Error string `json:"error,omitempty"`
	// Models are the models of the last known good listing.
	Models []string `json:"models,omitempty"`
	// Confirmed are the catalogue models the provider lists.
	Confirmed []string `json:"confirmed,omitempty"`
	// Candidates are the discovered models the catalogue does not name. They
	// are not routable: an operator has to put them in the catalogue first.
	Candidates []string `json:"candidates,omitempty"`
	// Missing are the catalogue models the provider no longer lists. They stay
	// in the catalogue: discovery never deletes what an operator wrote.
	Missing []string `json:"missing,omitempty"`
	// Stale reports that the listing is older than the freshness bound.
	Stale bool `json:"stale,omitempty"`
}

// Snapshot is the published state of the discovery of every provider. It is
// replaced as a whole, so a reader sees either the previous complete
// snapshot or the next one, never a half-written mixture.
type Snapshot struct {
	Providers []ProviderStatus `json:"providers"`
}

// Service refreshes the listings of the providers and publishes the result.
type Service struct {
	store Store
	log   *slog.Logger
	// catalogue is the operator's catalogue. It is read-only: discovery never
	// writes it.
	catalogue  settings.Catalogue
	interval   time.Duration
	attempts   int
	staleAfter time.Duration
	targets    []Target

	// published is the snapshot the readers see. It is swapped as a whole.
	published atomic.Pointer[Snapshot]
	// now and wait are the clock and the sleep, replaceable in tests so the
	// scheduling is deterministic instead of sleep-driven.
	now  func() time.Time
	wait func(ctx context.Context, d time.Duration) bool
}

// Options are the deployment settings of the service.
type Options struct {
	// Interval is the normal cadence between two refreshes of one provider.
	Interval time.Duration
	// Attempts bounds one refresh, the first attempt included.
	Attempts int
	// StaleAfter is how long a listing stays fresh.
	StaleAfter time.Duration
}

// NewService builds the service. The catalogue is the operator's: discovery
// compares the listings with it and never writes to it.
func NewService(store Store, log *slog.Logger, catalogue settings.Catalogue, opts Options, targets []Target) *Service {
	if log == nil {
		log = slog.Default()
	}
	interval := opts.Interval
	if interval <= 0 {
		interval = 6 * time.Hour
	}
	attempts := opts.Attempts
	if attempts < 1 {
		attempts = 3
	}
	staleAfter := opts.StaleAfter
	if staleAfter <= 0 {
		staleAfter = 24 * time.Hour
	}
	s := &Service{
		store:      store,
		log:        log,
		catalogue:  catalogue,
		interval:   interval,
		attempts:   attempts,
		staleAfter: staleAfter,
		targets:    targets,
		now:        func() time.Time { return time.Now().UTC() },
		wait:       sleep,
	}
	s.published.Store(&Snapshot{})
	return s
}

// Run refreshes every provider until the context ends, and returns when every
// provider loop finished.
//
// Every provider gets its own goroutine, so a provider that hangs, fails or
// backs off never delays another provider's refresh. The service owns the
// goroutines it starts: Run does not return while one of them is still
// running, so a caller may close the store it writes to as soon as Run
// returned.
func (s *Service) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for _, target := range s.targets {
		wg.Add(1)
		go func(target Target) {
			defer wg.Done()
			s.loop(ctx, target)
		}(target)
	}
	wg.Wait()
}

// Restore publishes the persisted listing of the last good refresh of every
// provider.
//
// A restart does not start from nothing: the catalogue of the last good
// refresh is on disk, so it is published before the first refresh of this run
// answers. A provider that is down right after the restart therefore still
// shows what it listed last, marked stale when it is older than the freshness
// bound.
func (s *Service) Restore(ctx context.Context) error {
	if s.store == nil {
		return nil
	}
	states, err := s.store.DiscoveryStates(ctx)
	if err != nil {
		return err
	}
	entries, err := s.store.DiscoveryEntries(ctx)
	if err != nil {
		return err
	}
	for provider, state := range states {
		models := make([]string, 0, len(entries[provider]))
		for _, entry := range entries[provider] {
			models = append(models, entry.ModelID)
		}
		status := ProviderStatus{
			Provider:      provider,
			State:         state.State,
			Error:         state.Error,
			LastAttemptAt: &state.LastAttemptAt,
			LastSuccessAt: state.LastSuccessAt,
			Models:        models,
		}
		if status.State == "" {
			status.State = StateUnknown
		}
		if status.LastSuccessAt != nil && s.now().Sub(*status.LastSuccessAt) > s.staleAfter {
			status.Stale = true
		}
		s.reconcile(&status)
		s.publish(status)
	}
	return nil
}

// loop refreshes one provider forever: one refresh, then the interval. The
// loop ends when the context ends, also between two refreshes: a cancelled
// deployment does not start a refresh it cannot finish.
func (s *Service) loop(ctx context.Context, target Target) {
	for {
		if ctx.Err() != nil {
			return
		}
		s.Refresh(ctx, target)
		if !s.wait(ctx, s.interval) {
			return
		}
	}
}

// Refresh reads the listing of one provider and publishes the result. It
// returns the error of the refresh, so a caller can report it; the last known
// good listing stays in place either way.
func (s *Service) Refresh(ctx context.Context, target Target) error {
	var err error
	for attempt := 1; attempt <= s.attempts; attempt++ {
		var models []string
		models, err = target.Fetcher.Fetch(ctx)
		if err == nil {
			if ctx.Err() != nil {
				// The deployment is shutting down: the listing arrived, but the
				// refresh was cut short before it was written. A refresh that
				// was cut short is not a failure of the provider, so it writes
				// nothing and publishes nothing.
				return ctx.Err()
			}
			// The listing is published only after it is persisted: a listing
			// that a restart would lose is not a result.
			return s.commit(ctx, target, models)
		}
		if !retryable(err) {
			break
		}
		if attempt < s.attempts && !s.wait(ctx, backoff(attempt)) {
			break
		}
	}
	if ctx.Err() != nil {
		// The deployment is shutting down: the refresh did not fail, it was
		// cut short. The published snapshot stays as it is and nothing is
		// written, so a cancelled refresh leaves no trace of itself.
		return ctx.Err()
	}
	s.fail(ctx, target, err)
	return err
}

// retryable reports whether another attempt may establish a listing. A
// refused credential and an answer that is not a listing answer the same way
// on a second try, so those are not retried; a timeout, an unreachable host,
// a rate limit and a server error are.
func retryable(err error) bool {
	switch {
	case errors.Is(err, ErrAuth), errors.Is(err, ErrMalformed), errors.Is(err, ErrEmpty), errors.Is(err, ErrIncomplete):
		return false
	}
	return true
}

// backoff is the wait before the next attempt of one refresh: it grows and is
// capped, so a refresh stays inside its budget.
func backoff(attempt int) time.Duration {
	d := time.Second
	for i := 1; i < attempt; i++ {
		d *= 2
	}
	if d > 30*time.Second {
		d = 30 * time.Second
	}
	return d
}

// commit publishes the listing of a provider that answered.
//
// The boundary of a cancellation is the operation itself. A write that was
// cut short by the shutdown is not a failure of the store: the refresh
// writes no failure state and publishes nothing, so the last known good
// listing stays as it is. A write that reports a failure of the database is
// a genuine failure of the store, and it is reported as one, even when the
// shutdown happened in the same moment: a real failure is never hidden
// behind a cancellation.
//
// The write is the end of the cancellable part of the operation. A listing
// that is on the disk is published even when the shutdown began right after
// the write: the published snapshot and the database are two views of one
// state, and a listing that is persisted but not published would leave the
// readers with the previous listing until the next refresh, six hours away
// by default.
func (s *Service) commit(ctx context.Context, target Target, models []string) error {
	if ctx.Err() != nil {
		// The refresh was cut short before it wrote anything: there is
		// nothing to persist and nothing to publish.
		return ctx.Err()
	}
	now := s.now()
	status := s.status(target.Provider)
	status.State = StateOK
	status.Error = ""
	status.LastAttemptAt = &now
	status.LastSuccessAt = &now
	next := now.Add(s.interval)
	status.NextAttemptAt = &next
	status.Models = models
	status.Stale = false
	s.reconcile(&status)

	if s.store != nil {
		refresh := store.DiscoveryRefresh{
			State: store.DiscoveryState{
				Provider:      target.Provider,
				LastSuccessAt: &now,
				LastAttemptAt: now,
				State:         StateOK,
			},
			Established: true,
		}
		for _, model := range models {
			refresh.Entries = append(refresh.Entries, store.DiscoveryEntry{
				Provider:    target.Provider,
				ModelID:     model,
				FirstSeenAt: now,
				LastSeenAt:  now,
			})
		}
		if err := s.store.SaveDiscovery(ctx, refresh); err != nil {
			s.log.Error("persist the model discovery", "provider", target.Provider, "error", err)
			if cancelled(ctx, err) {
				// The write was cut short by the shutdown. The refresh did not
				// establish a listing, but it did not fail either: no failure
				// state is written and nothing is published, so the last known
				// listing stays as it is.
				return fmt.Errorf("the model discovery of %s was cut short: %w", target.Provider, err)
			}
			// The listing is not published: a reader would see a listing that
			// a restart would lose, and the provider would look healthy while
			// its last known good listing is not the one on the disk. The
			// previous listing stays published and the provider is reported as
			// degraded, so the failure is visible without pretending that the
			// new listing was saved.
			failed := s.status(target.Provider)
			failed.State = StateDegraded
			failed.Error = "persistence_failed"
			failed.LastAttemptAt = &now
			s.publish(failed)
			return fmt.Errorf("persist the model discovery of %s: %w", target.Provider, err)
		}
	}
	// The listing is on the disk, so it is published. The shutdown may have
	// begun in the meantime, but the write is done: a listing that was
	// persisted and not published would leave the readers with the previous
	// listing until the next refresh, and the database and the published
	// snapshot would describe two different states.
	s.publish(status)
	s.log.Info("model catalogue refreshed", "provider", target.Provider, "models", len(models))
	return nil
}

// fail publishes the failure of a refresh. The last known good listing stays
// in place and is marked stale, so a provider outage does not empty the
// catalogue.
func (s *Service) fail(ctx context.Context, target Target, cause error) {
	if ctx.Err() != nil {
		// The refresh was cut short by the shutdown: it is not a failure of
		// the provider, so no failure state is written and nothing is
		// published.
		return
	}
	now := s.now()
	status := s.status(target.Provider)
	status.State = StateDegraded
	status.Error = reason(cause)
	status.LastAttemptAt = &now
	next := now.Add(s.interval)
	status.NextAttemptAt = &next
	if status.LastSuccessAt != nil {
		status.Stale = now.Sub(*status.LastSuccessAt) > s.staleAfter
	}
	s.reconcile(&status)

	if s.store != nil {
		if ctx.Err() != nil {
			// The shutdown began before the failure state was written: a
			// refresh that was cut short writes no diagnostic state.
			return
		}
		refresh := store.DiscoveryRefresh{
			State: store.DiscoveryState{
				Provider:      target.Provider,
				LastAttemptAt: now,
				State:         StateDegraded,
				Error:         status.Error,
			},
		}
		if err := s.store.SaveDiscovery(ctx, refresh); err != nil {
			s.log.Error("persist the model discovery", "provider", target.Provider, "error", err)
			if cancelled(ctx, err) {
				// The write was cut short by the shutdown: the failure is not
				// on the disk, so it is not published either. A cancelled
				// refresh leaves no trace of itself.
				return
			}
		}
	}
	// The failure is published: either it is on the disk, or the database
	// refused the write, which is a failure the operator has to see as well.
	s.publish(status)
	s.log.Warn("model catalogue refresh failed", "provider", target.Provider, "error", status.Error)
}

// cancelled reports whether the error of a write is the cancellation of the
// refresh rather than a failure of the store.
//
// The error of the operation decides, not the state of the parent context.
// A write that reports a cancellation was cut short by the shutdown, and a
// write that reports a database error failed - even when the shutdown
// happened in the same moment, a genuine failure of the database is never
// hidden behind a cancellation. An operation that reported no error of its
// own and ended with the context is a cancellation.
func cancelled(ctx context.Context, err error) bool {
	if err == nil {
		return ctx.Err() != nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	return false
}

// reason maps an error to the closed reason a reader sees. The error of the
// transport is kept out of the status: it may carry a URL with a credential
// in it, and the status is read by operators and by the API.
func reason(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrAuth):
		return "auth_failed"
	case errors.Is(err, ErrMalformed):
		return "malformed_response"
	case errors.Is(err, ErrEmpty):
		return "empty_listing"
	case errors.Is(err, ErrIncomplete):
		return "incomplete_listing"
	case errors.Is(err, ErrRateLimited):
		return "rate_limited"
	case errors.Is(err, ErrUnavailable):
		return "unavailable"
	}
	return "failed"
}

// reconcile compares the listing with the operator's catalogue.
//
// The catalogue is authoritative: a model the catalogue names and the
// provider no longer lists is reported as missing and stays in the catalogue,
// and a model the provider lists and the catalogue does not name is reported
// as a candidate. Neither becomes routable by itself.
func (s *Service) reconcile(status *ProviderStatus) {
	catalogue := map[string]bool{}
	for _, alias := range settings.SortedAliases(s.catalogue.ModelAliases) {
		model := s.catalogue.ModelAliases[alias]
		if !model.IsEnabled() || model.Provider() != status.Provider {
			continue
		}
		identity := model.Identity()
		if identity.Model == "" {
			continue
		}
		catalogue[identity.Model] = true
	}
	listed := map[string]bool{}
	for _, model := range status.Models {
		listed[model] = true
	}
	status.Confirmed = nil
	status.Candidates = nil
	status.Missing = nil
	for model := range catalogue {
		if listed[model] {
			status.Confirmed = append(status.Confirmed, model)
			continue
		}
		status.Missing = append(status.Missing, model)
	}
	for model := range listed {
		if !catalogue[model] {
			status.Candidates = append(status.Candidates, model)
		}
	}
	sort.Strings(status.Confirmed)
	sort.Strings(status.Candidates)
	sort.Strings(status.Missing)
}

// status returns the published status of one provider, or an empty one when
// the provider was never refreshed.
func (s *Service) status(provider string) ProviderStatus {
	snapshot := s.published.Load()
	if snapshot == nil {
		return ProviderStatus{Provider: provider, State: StateUnknown}
	}
	for _, status := range snapshot.Providers {
		if status.Provider == provider {
			return status
		}
	}
	return ProviderStatus{Provider: provider, State: StateUnknown}
}

// publish replaces the published snapshot as a whole: the readers see either
// the previous complete snapshot or the next one.
//
// The snapshot is replaced with a compare-and-swap loop. Two providers that
// refresh at the same time both read the previous snapshot and both write
// their own provider into it: a plain store would let the second write drop
// the result of the first one. The loop retries on a snapshot that changed in
// between, so no result is lost.
func (s *Service) publish(status ProviderStatus) {
	for {
		previous := s.published.Load()
		providers := make([]ProviderStatus, 0, len(previous.Providers)+1)
		for _, old := range previous.Providers {
			if old.Provider == status.Provider {
				continue
			}
			providers = append(providers, old)
		}
		providers = append(providers, status)
		sort.Slice(providers, func(i, j int) bool { return providers[i].Provider < providers[j].Provider })
		next := &Snapshot{Providers: providers}
		if s.published.CompareAndSwap(previous, next) {
			return
		}
	}
}

// Status returns the published snapshot of the discovery.
func (s *Service) Status() Snapshot {
	snapshot := s.published.Load()
	if snapshot == nil {
		return Snapshot{}
	}
	return *snapshot
}

// sleep waits for d unless the context ends first; false means cancelled.
func sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
