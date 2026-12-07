// Command goservice is the test-only quota-state service for the #142 spike.
//
// It stores one immutable quota snapshot in memory, serves it over HTTP, and
// exposes a reference decision computed with the Controller's quota model. It
// is not a production service and is never wired into the shipped deployment.
package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gazon1/quota-router/internal/quota"
)

const (
	maxBody       = 64 << 10
	maxAge        = 30 * time.Second
	lowFraction   = 0.1
	defaultListen = "127.0.0.1:18991"
)

type account struct {
	Deployment string             `json:"deployment"`
	Status     string             `json:"status"`
	Windows    map[string]float64 `json:"windows"`
	Priority   int                `json:"priority"`
}

type snapshot struct {
	ProducerEpoch   string    `json:"producer_epoch"`
	Version         int       `json:"version"`
	ObservedAt      time.Time `json:"observed_at"`
	ReserveFraction float64   `json:"reserve_fraction"`
	Accounts        []account `json:"accounts"`
	ContentHash     string    `json:"content_hash"`
}

type state struct {
	Mode     string   `json:"mode"`
	Snapshot snapshot `json:"snapshot"`
}

type service struct {
	mu          sync.RWMutex
	state       state
	lastVersion map[string]int
}

type decision struct {
	Version    int      `json:"version"`
	Mode       string   `json:"mode"`
	Candidates []string `json:"candidates"`
	Eligible   []string `json:"eligible"`
	Selected   string   `json:"selected,omitempty"`
	Reason     string   `json:"reason"`
}

func main() {
	addr := os.Getenv("FIT_GO_ADDR")
	if addr == "" {
		addr = defaultListen
	}
	s := &service{lastVersion: map[string]int{}, state: state{Mode: "normal", Snapshot: snapshot{ProducerEpoch: "", Version: 0, ObservedAt: time.Now().UTC(), Accounts: nil}}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/quota/snapshot", s.handleSnapshot)
	mux.HandleFunc("GET /v1/quota/decide", s.handleDecide)
	mux.HandleFunc("GET /__state", s.handleState)
	mux.HandleFunc("POST /__state", s.handleSetState)
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})
	log.Printf("quota fit state service on %s", addr)
	log.Fatal(http.ListenAndServe(addr, mux))
}

func (s *service) handleSnapshot(w http.ResponseWriter, _ *http.Request) {
	s.mu.RLock()
	mode := s.state.Mode
	snap := cloneSnapshot(s.state.Snapshot)
	s.mu.RUnlock()

	w.Header().Set("Content-Type", "application/json")
	switch mode {
	case "unavailable":
		http.Error(w, "quota state unavailable", http.StatusServiceUnavailable)
		return
	case "corrupt":
		_, _ = w.Write([]byte(`{"version":"broken"`))
		return
	case "rewind":
		// Simulate a producer that replays an older version without being
		// rejected: the consumer must fail closed until it sees a newer one.
		if snap.Version > 2 {
			snap.Version -= 2
		}
	case "slow":
		time.Sleep(2 * time.Second)
	}
	_ = json.NewEncoder(w).Encode(snap)
}

func (s *service) handleDecide(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	mode := s.state.Mode
	snap := cloneSnapshot(s.state.Snapshot)
	s.mu.RUnlock()

	candidates := queryList(r.URL.Query().Get("candidates"))
	decisionMode := r.URL.Query().Get("mode")
	if decisionMode == "" {
		decisionMode = "exact"
	}
	out := decide(snap, mode, time.Now().UTC(), candidates, decisionMode, r.URL.Query().Get("task_class"))
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func (s *service) handleState(w http.ResponseWriter, _ *http.Request) {
	s.mu.RLock()
	state := s.state
	s.mu.RUnlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(state)
}

func (s *service) handleSetState(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()
	var next state
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&next); err != nil {
		http.Error(w, "invalid state: "+err.Error(), http.StatusBadRequest)
		return
	}
	if next.Mode == "" {
		next.Mode = "normal"
	}
	if next.Mode != "normal" && next.Mode != "unavailable" && next.Mode != "corrupt" && next.Mode != "slow" && next.Mode != "rewind" {
		http.Error(w, "unknown mode", http.StatusBadRequest)
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		http.Error(w, "request must contain exactly one JSON object", http.StatusBadRequest)
		return
	}
	if next.Snapshot.ProducerEpoch == "" {
		http.Error(w, "producer_epoch is required", http.StatusBadRequest)
		return
	}
	if next.Snapshot.Version <= 0 {
		http.Error(w, "version must be positive", http.StatusBadRequest)
		return
	}
	if next.Snapshot.ObservedAt.IsZero() {
		next.Snapshot.ObservedAt = time.Now().UTC()
	}
	if next.Snapshot.ReserveFraction < 0 || next.Snapshot.ReserveFraction > 1 {
		http.Error(w, "reserve_fraction must be in [0,1]", http.StatusBadRequest)
		return
	}
	for _, account := range next.Snapshot.Accounts {
		for name := range account.Windows {
			if name != "5h" && name != "weekly" {
				http.Error(w, "unknown quota window: "+name, http.StatusBadRequest)
				return
			}
		}
	}
	seenDeployments := make(map[string]bool, len(next.Snapshot.Accounts))
	for _, a := range next.Snapshot.Accounts {
		if a.Deployment == "" || seenDeployments[a.Deployment] {
			http.Error(w, "deployment must be unique and non-empty", http.StatusBadRequest)
			return
		}
		seenDeployments[a.Deployment] = true
		if a.Status != "known" && a.Status != "unknown" {
			http.Error(w, "status must be known or unknown", http.StatusBadRequest)
			return
		}
		for _, name := range []string{"5h", "weekly"} {
			value, ok := a.Windows[name]
			if !ok || value < 0 || value > 100 {
				http.Error(w, "quota window must be present and in [0,100]", http.StatusBadRequest)
				return
			}
		}
		if a.Priority < 0 {
			http.Error(w, "priority must be non-negative", http.StatusBadRequest)
			return
		}
	}
	next.Snapshot.ContentHash = ""
	hashBody, err := json.Marshal(canonicalize(next.Snapshot))
	if err != nil {
		http.Error(w, "state cannot be encoded", http.StatusBadRequest)
		return
	}
	next.Snapshot.ContentHash = fmt.Sprintf("%x", sha256.Sum256(hashBody))
	s.mu.Lock()
	if next.Snapshot.Version <= s.lastVersion[next.Snapshot.ProducerEpoch] {
		s.mu.Unlock()
		http.Error(w, "snapshot version must increase", http.StatusConflict)
		return
	}
	s.lastVersion[next.Snapshot.ProducerEpoch] = next.Snapshot.Version
	s.state = next
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(next)
}

// canonicalSnapshot hashes logical fields only, ignoring wire order and the
// hash field itself, so a consumer can recompute the same digest from parsed
// values.
type canonicalAccount struct {
	Deployment string             `json:"deployment"`
	Status     string             `json:"status"`
	Priority   int                `json:"priority"`
	Windows    map[string]float64 `json:"windows"`
}

type canonicalSnapshot struct {
	ProducerEpoch   string             `json:"producer_epoch"`
	Version         int                `json:"version"`
	ObservedAt      string             `json:"observed_at"`
	ReserveFraction float64            `json:"reserve_fraction"`
	Accounts        []canonicalAccount `json:"accounts"`
}

func canonicalize(in snapshot) canonicalSnapshot {
	accounts := append([]account(nil), in.Accounts...)
	sort.SliceStable(accounts, func(i, j int) bool { return accounts[i].Deployment < accounts[j].Deployment })
	out := canonicalSnapshot{
		ProducerEpoch:   in.ProducerEpoch,
		Version:         in.Version,
		ObservedAt:      in.ObservedAt.UTC().Format(time.RFC3339Nano),
		ReserveFraction: in.ReserveFraction,
		Accounts:        make([]canonicalAccount, len(accounts)),
	}
	for i, a := range accounts {
		windows := make(map[string]float64, len(a.Windows))
		for k, v := range a.Windows {
			windows[k] = v
		}
		out.Accounts[i] = canonicalAccount{Deployment: a.Deployment, Status: a.Status, Priority: a.Priority, Windows: windows}
	}
	return out
}

func decide(snap snapshot, mode string, now time.Time, candidates []string, decisionMode, taskClass string) decision {
	out := decision{Version: snap.Version, Mode: decisionMode, Candidates: candidates, Eligible: []string{}, Reason: "no_eligible_candidate"}
	if mode != "normal" {
		out.Reason = "snapshot_unavailable"
		return out
	}
	if decisionMode != "exact" && decisionMode != "pool" {
		out.Reason = "invalid_decision_mode"
		return out
	}
	if taskClass != "routine" && taskClass != "coding" && taskClass != "reasoning" {
		out.Reason = "invalid_task_class"
		return out
	}
	snaps := make(map[string]quota.Snapshot, len(snap.Accounts))
	for _, a := range snap.Accounts {
		if a.Status != "known" {
			snaps[a.Deployment] = quota.Failed("fit", "fixture", snap.ObservedAt, quota.TransientFetchFailure)
			continue
		}
		windows := make([]quota.Window, 0, len(a.Windows))
		for _, name := range []string{"5h", "weekly"} {
			v, ok := a.Windows[name]
			if !ok {
				windows = nil
				break
			}
			limit, remaining := 100.0, v
			windows = append(windows, quota.Window{Name: name, Limit: &limit, Remaining: &remaining})
		}
		if len(windows) == 0 {
			snaps[a.Deployment] = quota.Failed("fit", "fixture", snap.ObservedAt, quota.MalformedResponse)
			continue
		}
		snaps[a.Deployment] = quota.Observed("fit", "fixture", snap.ObservedAt, windows, lowFraction)
	}

	want := make(map[string]bool, len(candidates))
	for _, c := range candidates {
		want[c] = true
	}
	sort.SliceStable(snap.Accounts, func(i, j int) bool {
		if snap.Accounts[i].Priority != snap.Accounts[j].Priority {
			return snap.Accounts[i].Priority < snap.Accounts[j].Priority
		}
		return snap.Accounts[i].Deployment < snap.Accounts[j].Deployment
	})
	reserve := taskClass == "coding" || taskClass == "reasoning"
	for _, a := range snap.Accounts {
		if !want[a.Deployment] {
			continue
		}
		snapshot, ok := snaps[a.Deployment]
		if !ok {
			continue
		}
		st, _ := snapshot.StateAt(now, maxAge)
		if (st == quota.Available || st == quota.LowQuota) && !(reserve && belowReserve(snapshot, snap.ReserveFraction)) {
			out.Eligible = append(out.Eligible, a.Deployment)
		}
	}
	if len(out.Eligible) == 0 {
		if len(snap.Accounts) == 0 || len(out.Candidates) > 0 {
			out.Reason = "no_eligible_candidate"
		}
		return out
	}
	out.Reason = "eligible"
	if decisionMode == "exact" {
		out.Selected = out.Eligible[0]
		out.Eligible = []string{out.Selected}
	}
	return out
}

func belowReserve(snapshot quota.Snapshot, reserve float64) bool {
	if reserve <= 0 {
		return false
	}
	for _, w := range snapshot.Windows {
		if w.Remaining == nil || w.Limit == nil || *w.Limit <= 0 {
			continue
		}
		if *w.Remaining <= *w.Limit*reserve {
			return true
		}
	}
	return false
}

func cloneSnapshot(in snapshot) snapshot {
	out := snapshot{ProducerEpoch: in.ProducerEpoch, Version: in.Version, ObservedAt: in.ObservedAt.UTC(), ReserveFraction: in.ReserveFraction, ContentHash: in.ContentHash, Accounts: make([]account, len(in.Accounts))}
	for i, a := range in.Accounts {
		out.Accounts[i] = account{Deployment: a.Deployment, Status: a.Status, Priority: a.Priority, Windows: make(map[string]float64, len(a.Windows))}
		for k, v := range a.Windows {
			out.Accounts[i].Windows[k] = v
		}
	}
	return out
}

func queryList(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return []string{}
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	seen := map[string]bool{}
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func init() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
}
