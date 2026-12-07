// Command goservice is the test-only quota-state service for the #142 spike.
//
// It stores one immutable quota snapshot in memory, serves it over HTTP, and
// exposes a reference decision computed with the Controller's quota model. It
// is not a production service and is never wired into the shipped deployment.
package main

import (
	"encoding/json"
	"fmt"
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
	maxAge        = 5 * time.Second
	lowFraction   = 0.1
	defaultListen = "127.0.0.1:18991"
)

type account struct {
	Deployment string             `json:"deployment"`
	Status     string             `json:"status"`
	Windows    map[string]float64 `json:"windows"`
}

type snapshot struct {
	Version    int       `json:"version"`
	ObservedAt time.Time `json:"observed_at"`
	Accounts   []account `json:"accounts"`
}

type state struct {
	Mode     string   `json:"mode"`
	Snapshot snapshot `json:"snapshot"`
}

type service struct {
	mu    sync.RWMutex
	state state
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
	s := &service{state: state{Mode: "normal", Snapshot: snapshot{Version: 1, ObservedAt: time.Now().UTC(), Accounts: nil}}}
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
	out := decide(snap, mode, time.Now().UTC(), candidates, decisionMode)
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
	if next.Snapshot.Version <= 0 {
		next.Snapshot.Version = 1
	}
	if next.Snapshot.ObservedAt.IsZero() {
		next.Snapshot.ObservedAt = time.Now().UTC()
	}
	s.mu.Lock()
	s.state = next
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(next)
}

func decide(snap snapshot, mode string, now time.Time, candidates []string, decisionMode string) decision {
	out := decision{Version: snap.Version, Mode: decisionMode, Candidates: candidates, Eligible: []string{}, Reason: "no_eligible_candidate"}
	if mode != "normal" {
		out.Reason = "snapshot_unavailable"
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
	for _, a := range snap.Accounts {
		if !want[a.Deployment] {
			continue
		}
		snapshot, ok := snaps[a.Deployment]
		if !ok {
			continue
		}
		st, _ := snapshot.StateAt(now, maxAge)
		if st == quota.Available || st == quota.LowQuota {
			out.Eligible = append(out.Eligible, a.Deployment)
		}
	}
	if len(out.Eligible) == 0 {
		if len(snap.Accounts) == 0 || len(out.Candidates) > 0 {
			out.Reason = "no_eligible_candidate"
		}
		return out
	}
	sort.Strings(out.Eligible)
	out.Reason = "eligible"
	if decisionMode == "exact" {
		out.Selected = out.Eligible[0]
		out.Eligible = []string{out.Selected}
	}
	return out
}

func cloneSnapshot(in snapshot) snapshot {
	out := snapshot{Version: in.Version, ObservedAt: in.ObservedAt.UTC(), Accounts: make([]account, len(in.Accounts))}
	for i, a := range in.Accounts {
		out.Accounts[i] = account{Deployment: a.Deployment, Status: a.Status, Windows: make(map[string]float64, len(a.Windows))}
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
	if os.Getenv("FIT_GO_ADDR") == "" {
		_ = fmt.Sprintf("%s", defaultListen)
	}
}
