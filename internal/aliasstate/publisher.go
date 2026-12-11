package aliasstate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

// DecisionDoc is the narrow handoff document consumed by the LiteLLM alias-slice plugin.
// It mirrors the contract used by deploy/litellm-alias-slice/goservice.
type DecisionDoc struct {
	// DocumentVersion is the schema version of this document. It is separate
	// from Version, which is the monotonic state version of the alias state: a
	// consumer that does not understand DocumentVersion must refuse the
	// document instead of interpreting fields whose meaning may have changed.
	DocumentVersion  int       `json:"document_version"`
	Version          int       `json:"version"`
	ObservedAt       time.Time `json:"observed_at"`
	MaxAgeSeconds    int       `json:"max_age_seconds"`
	ChosenDeployment string    `json:"chosen_deployment"`
	DecisionID       string    `json:"decision_id,omitempty"`
	SessionID        string    `json:"session_id,omitempty"`
	SelectedReason   string    `json:"selected_reason_code,omitempty"`
	NoRouteReason    string    `json:"no_route_reason_code,omitempty"`
}

// DecisionDocumentVersion is the schema version of the decision document this
// Controller publishes. It changes only when the meaning of a field changes.
const DecisionDocumentVersion = 1

// StateKey is the controller_state key the latest DecisionDoc is persisted under.
const StateKey = "alias_state"

// ErrVersionConflict is returned when a doc reuses the current version with
// different content, which the plugin rejects as "state changed under the same
// version", or names an older version, which it rejects as a rollback.
var ErrVersionConflict = errors.New("alias state version conflict")

// Store persists the latest DecisionDoc so a restart does not lose it. It is
// the controller_state key/value surface of the controller store.
type Store interface {
	SaveControllerState(ctx context.Context, key, value string, updatedAt time.Time) error
	ControllerState(ctx context.Context, key string) (value string, ok bool, err error)
}

// Publisher holds the latest published DecisionDoc in memory (thread-safe),
// optionally persisted across restarts.
type Publisher struct {
	mu      sync.RWMutex
	lastVer int
	state   *DecisionDoc
	// digest is the canonical JSON of state, to tell an idempotent republication
	// from a conflicting one at the same version.
	digest string
	store  Store
	now    func() time.Time
}

func NewPublisher() *Publisher {
	return &Publisher{now: time.Now}
}

// WithStore persists every published doc and allows Rehydrate to restore the
// last one after a restart.
func (p *Publisher) WithStore(s Store) *Publisher {
	p.store = s
	return p
}

// Rehydrate restores the last persisted doc after a restart. A doc that is
// already stale is restored too but is not served (Get applies the freshness
// bound), so the version keeps increasing while clients stay fail-closed until
// the next routing decision.
//
// A stored doc that cannot be read, decoded or validated is an error, never a
// silent reset: starting with lastVer 0 would republish version 1 and the plugin
// would reject it as a rollback.
func (p *Publisher) Rehydrate(ctx context.Context) error {
	if p.store == nil {
		return nil
	}
	raw, ok, err := p.store.ControllerState(ctx, StateKey)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	if raw == "" {
		// A present but empty value is corruption, not absence: resuming from
		// version 0 would republish version 1 under the plugin.
		return errors.New("alias state: persisted doc is empty")
	}
	var doc DecisionDoc
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return fmt.Errorf("alias state: decode persisted doc: %w", err)
	}
	if err := doc.Validate(); err != nil {
		return fmt.Errorf("alias state: invalid persisted doc: %w", err)
	}
	digest, err := canonical(doc)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if doc.Version > p.lastVer {
		p.lastVer = doc.Version
	}
	p.state = &doc
	p.digest = digest
	return nil
}

// Validate reports whether doc satisfies the handoff contract the plugin
// enforces on the required fields.
func (d DecisionDoc) Validate() error {
	if d.Version <= 0 {
		return errors.New("version must be positive")
	}
	if d.ObservedAt.IsZero() {
		return errors.New("observed_at must be set")
	}
	if d.MaxAgeSeconds <= 0 {
		return errors.New("max_age_seconds must be positive")
	}
	if d.ChosenDeployment == "" {
		return errors.New("chosen_deployment must not be empty")
	}
	return nil
}

// canonical is the JSON the version contract compares: same version means the
// same document, exactly as the plugin hashes what it received.
func canonical(doc DecisionDoc) (string, error) {
	raw, err := json.Marshal(doc)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// Publish sets the latest state.
//
// Version contract: a doc with Version <= 0 gets lastVer+1; a higher version is
// published; the same version is idempotent only when the content is identical
// and otherwise ErrVersionConflict; a lower version is ErrVersionConflict. The
// plugin rejects rollbacks and same-version changes, so the publisher never
// hands it either.
//
// With a store attached the doc is persisted before it becomes the served
// state. A failed write returns the error and keeps the last successfully
// published doc served - it is the last committed decision - while the caller
// fails the routing request, so an unpersisted decision is never reported as
// success.
func (p *Publisher) Publish(ctx context.Context, doc DecisionDoc) error {
	if p.store == nil {
		_, err := p.PublishWith(ctx, doc, func(DecisionDoc, string) error { return nil })
		return err
	}
	_, err := p.PublishWith(ctx, doc, func(d DecisionDoc, canonical string) error {
		return p.store.SaveControllerState(ctx, StateKey, canonical, p.now().UTC())
	})
	return err
}

// PublishWith is Publish with the persistence step supplied by the caller: it
// assigns and validates the version, serializes the canonical JSON and calls
// persist(doc, canonical) before the doc becomes the served state. That lets a
// caller write the alias state in the same transaction as the rest of its
// outcome, instead of a second, separately-committed write.
//
// The returned doc carries the assigned version. On error nothing is installed
// in memory. An unchanged doc (idempotent) still calls persist - the caller may
// rely on it as the transaction of the whole outcome - so its upserts must be
// idempotent.
func (p *Publisher) PublishWith(ctx context.Context, doc DecisionDoc, persist func(DecisionDoc, string) error) (DecisionDoc, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if doc.Version <= 0 {
		doc.Version = p.lastVer + 1
	}
	if err := doc.Validate(); err != nil {
		return DecisionDoc{}, err
	}
	digest, err := canonical(doc)
	if err != nil {
		return DecisionDoc{}, err
	}
	if doc.Version <= p.lastVer {
		if doc.Version == p.lastVer && digest == p.digest {
			// Idempotent republication. persist still runs: the caller may be
			// using it as the transaction that commits the rest of the outcome,
			// so skipping it would silently drop that write. Its upserts are
			// idempotent, so writing the same doc twice is harmless.
			if persist != nil {
				if err := persist(doc, digest); err != nil {
					return DecisionDoc{}, err
				}
			}
			return *p.state, nil
		}
		return DecisionDoc{}, ErrVersionConflict
	}
	if persist != nil {
		if err := persist(doc, digest); err != nil {
			return DecisionDoc{}, err
		}
	}
	p.lastVer = doc.Version
	p.state = &doc
	p.digest = digest
	return doc, nil
}

// Get returns the current state, or nil if none was published or the state is
// older than its own max_age_seconds. A stale doc is never served: the plugin
// would reject it anyway, and serving it as current would misrepresent it.
func (p *Publisher) Get() *DecisionDoc {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.state == nil {
		return nil
	}
	if !fresh(*p.state, p.now()) {
		return nil
	}
	// return a copy
	cp := *p.state
	return &cp
}

// maxFutureSkew is how far ahead of the clock an observed_at may be before the
// doc counts as invalid. It matches the plugin's tolerance, so the publisher
// never serves a doc the plugin would reject as future state.
const maxFutureSkew = 60 * time.Second

// fresh reports whether doc is within its declared age bound.
func fresh(doc DecisionDoc, now time.Time) bool {
	if doc.ObservedAt.IsZero() || doc.MaxAgeSeconds <= 0 {
		return false
	}
	age := now.Sub(doc.ObservedAt)
	if age < -maxFutureSkew {
		return false
	}
	return age <= time.Duration(doc.MaxAgeSeconds)*time.Second
}
