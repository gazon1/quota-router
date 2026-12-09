package aliasstate

import (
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

// Publisher holds the latest published DecisionDoc in memory (thread-safe).
type Publisher struct {
	mu      sync.RWMutex
	lastVer int
	state   *DecisionDoc
}

func NewPublisher() *Publisher {
	return &Publisher{}
}

// Publish sets the latest state, enforcing monotonic versioning.
// If doc.Version is <= 0 it will be auto-assigned as lastVer+1.
func (p *Publisher) Publish(doc DecisionDoc) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if doc.Version <= 0 {
		p.lastVer++
		doc.Version = p.lastVer
	} else {
		if doc.Version > p.lastVer {
			p.lastVer = doc.Version
		} else if doc.Version < p.lastVer {
			// Do not roll back; keep lastVer as is but we still won't publish older.
			return
		}
		// same version: allow update (e.g. refresh) only if desired; for now allow overwrite
	}
	p.state = &doc
}

// Get returns the current state, or nil if none published yet.
func (p *Publisher) Get() *DecisionDoc {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.state == nil {
		return nil
	}
	// return a copy
	cp := *p.state
	return &cp
}
