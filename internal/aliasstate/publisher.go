package aliasstate

import (
	"context"
	"encoding/json"
	"sync"
	"time"
)

// DecisionDoc is the narrow handoff document consumed by the LiteLLM alias-slice plugin.
// It mirrors the contract used by deploy/litellm-alias-slice/goservice.
type DecisionDoc struct {
	Version          int       `json:"version"`
	ObservedAt       time.Time `json:"observed_at"`
	MaxAgeSeconds    int       `json:"max_age_seconds"`
	ChosenDeployment string    `json:"chosen_deployment"`
	DecisionID       string    `json:"decision_id,omitempty"`
	SessionID        string    `json:"session_id,omitempty"`
	SelectedReason   string    `json:"selected_reason_code,omitempty"`
	NoRouteReason    string    `json:"no_route_reason_code,omitempty"`
}

// StateKey is the controller_state key the latest DecisionDoc is persisted under.
const StateKey = "alias_state"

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
	store   Store
	now     func() time.Time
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
func (p *Publisher) Rehydrate(ctx context.Context) error {
	if p.store == nil {
		return nil
	}
	raw, ok, err := p.store.ControllerState(ctx, StateKey)
	if err != nil || !ok || raw == "" {
		return err
	}
	var doc DecisionDoc
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if doc.Version > p.lastVer {
		p.lastVer = doc.Version
	}
	p.state = &doc
	return nil
}

// Publish sets the latest state, enforcing monotonic versioning.
// If doc.Version is <= 0 it will be auto-assigned as lastVer+1.
//
// With a store attached the doc is persisted before it becomes the served
// state. A failed write returns the error and clears the served state: the
// endpoint answers 503 instead of continuing to serve an older decision that
// may contradict the routing decision just returned (fail closed, never
// stale-but-plausible). The version counter is not advanced, so the next
// publish reuses the version the failed one would have had.
func (p *Publisher) Publish(ctx context.Context, doc DecisionDoc) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if doc.Version <= 0 {
		doc.Version = p.lastVer + 1
	} else {
		if doc.Version < p.lastVer {
			// Do not roll back; keep lastVer as is but we still won't publish older.
			return nil
		}
	}
	if p.store != nil {
		raw, err := json.Marshal(doc)
		if err != nil {
			return err
		}
		if err := p.store.SaveControllerState(ctx, StateKey, string(raw), p.now().UTC()); err != nil {
			p.state = nil
			return err
		}
	}
	if doc.Version > p.lastVer {
		p.lastVer = doc.Version
	}
	p.state = &doc
	return nil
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
