package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func fixtureSnapshot(accounts ...account) snapshot {
	return snapshot{ProducerEpoch: "test", Version: 7, ObservedAt: time.Now().UTC(), Accounts: accounts}
}

func TestDecideWorstWindowAndUnknown(t *testing.T) {
	snap := fixtureSnapshot(
		account{Deployment: "openai/deploy-a", Status: "known", Windows: map[string]float64{"5h": 100, "weekly": 0}},
		account{Deployment: "openai/deploy-b", Status: "known", Windows: map[string]float64{"5h": 65, "weekly": 40}},
		account{Deployment: "openai/deploy-c", Status: "unknown", Windows: map[string]float64{"5h": 100, "weekly": 100}},
	)
	candidates := []string{"openai/deploy-a", "openai/deploy-b", "openai/deploy-c", "openai/not-in-snapshot"}
	got := decide(snap, "normal", time.Now().UTC(), candidates, "exact", "routine")
	if got.Selected != "openai/deploy-b" {
		t.Fatalf("selected %q, want deploy-b: %+v", got.Selected, got)
	}
	if len(got.Eligible) != 1 || got.Eligible[0] != "openai/deploy-b" {
		t.Fatalf("eligible %v, want only deploy-b", got.Eligible)
	}
}

func TestDecideFailsClosed(t *testing.T) {
	now := time.Now().UTC()
	for name, tc := range map[string]struct {
		snap snapshot
		mode string
		now  time.Time
	}{
		"all exhausted": {snap: fixtureSnapshot(
			account{Deployment: "openai/deploy-a", Status: "known", Windows: map[string]float64{"5h": 0, "weekly": 0}},
		), mode: "normal", now: now},
		"stale": {snap: snapshot{Version: 7, ObservedAt: now.Add(-time.Minute), Accounts: []account{
			{Deployment: "openai/deploy-a", Status: "known", Windows: map[string]float64{"5h": 100, "weekly": 100}},
		}}, mode: "normal", now: now},
		"endpoint unavailable": {snap: fixtureSnapshot(
			account{Deployment: "openai/deploy-a", Status: "known", Windows: map[string]float64{"5h": 100, "weekly": 100}},
		), mode: "unavailable", now: now},
	} {
		t.Run(name, func(t *testing.T) {
			got := decide(tc.snap, tc.mode, tc.now, []string{"openai/deploy-a"}, "exact", "routine")
			if got.Selected != "" || len(got.Eligible) != 0 {
				t.Fatalf("state was not closed: %+v", got)
			}
		})
	}
}

func TestDecidePoolKeepsAllEligibleAndNeverAdds(t *testing.T) {
	snap := fixtureSnapshot(
		account{Deployment: "openai/deploy-a", Status: "known", Windows: map[string]float64{"5h": 100, "weekly": 100}},
		account{Deployment: "openai/deploy-b", Status: "known", Windows: map[string]float64{"5h": 65, "weekly": 40}},
		account{Deployment: "openai/deploy-extra", Status: "known", Windows: map[string]float64{"5h": 100, "weekly": 100}},
	)
	got := decide(snap, "normal", time.Now().UTC(), []string{"openai/deploy-a", "openai/deploy-b"}, "pool", "routine")
	if len(got.Eligible) != 2 || got.Eligible[0] != "openai/deploy-a" || got.Eligible[1] != "openai/deploy-b" {
		t.Fatalf("eligible %v, want the two candidates only", got.Eligible)
	}
	if got.Selected != "" {
		t.Fatalf("pool mode selected %q; selection belongs to LiteLLM", got.Selected)
	}
}

func TestDecideUsesPriorityNotCandidateOrder(t *testing.T) {
	snap := fixtureSnapshot(
		account{Deployment: "openai/deploy-z", Status: "known", Priority: 1, Windows: map[string]float64{"5h": 100, "weekly": 100}},
		account{Deployment: "openai/deploy-y", Status: "known", Priority: 2, Windows: map[string]float64{"5h": 100, "weekly": 100}},
	)
	got := decide(snap, "normal", time.Now().UTC(), []string{"openai/deploy-y", "openai/deploy-z"}, "exact", "routine")
	if got.Selected != "openai/deploy-z" {
		t.Fatalf("selected %q, want priority deployment z: %+v", got.Selected, got)
	}
}

func TestDecideReserveAppliesToCodingOnly(t *testing.T) {
	snap := fixtureSnapshot(
		account{Deployment: "openai/deploy-a", Status: "known", Windows: map[string]float64{"5h": 8, "weekly": 50}},
		account{Deployment: "openai/deploy-b", Status: "known", Windows: map[string]float64{"5h": 50, "weekly": 50}},
	)
	snap.ReserveFraction = 0.1
	candidates := []string{"openai/deploy-a", "openai/deploy-b"}
	if got := decide(snap, "normal", time.Now().UTC(), candidates, "pool", "routine"); len(got.Eligible) != 2 {
		t.Fatalf("routine eligible %v, want both: %+v", got.Eligible, got)
	}
	if got := decide(snap, "normal", time.Now().UTC(), candidates, "pool", "coding"); len(got.Eligible) != 1 || got.Eligible[0] != "openai/deploy-b" {
		t.Fatalf("coding eligible %v, want only deploy-b: %+v", got.Eligible, got)
	}
}

func TestDecideFullEligibleSetMatchesReserve(t *testing.T) {
	snap := fixtureSnapshot(
		account{Deployment: "openai/deploy-a", Status: "known", Priority: 1, Windows: map[string]float64{"5h": 8, "weekly": 50}},
		account{Deployment: "openai/deploy-b", Status: "known", Priority: 2, Windows: map[string]float64{"5h": 50, "weekly": 50}},
	)
	snap.ReserveFraction = 0.1
	candidates := []string{"openai/deploy-b", "openai/deploy-a"}
	tests := []struct {
		class string
		want  []string
	}{
		{"routine", []string{"openai/deploy-a", "openai/deploy-b"}},
		{"coding", []string{"openai/deploy-b"}},
		{"reasoning", []string{"openai/deploy-b"}},
	}
	for _, tc := range tests {
		got := decide(snap, "normal", time.Now().UTC(), candidates, "pool", tc.class)
		if len(got.Eligible) != len(tc.want) {
			t.Fatalf("%s eligible %v, want %v", tc.class, got.Eligible, tc.want)
		}
		for i := range tc.want {
			if got.Eligible[i] != tc.want[i] {
				t.Fatalf("%s eligible %v, want %v", tc.class, got.Eligible, tc.want)
			}
		}
	}
}

func postState(t *testing.T, s *service, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	s.handleSetState(rec, httptest.NewRequest(http.MethodPost, "/__state", strings.NewReader(body)))
	return rec
}

func stateBody(t *testing.T, snap snapshot) string {
	t.Helper()
	raw, err := json.Marshal(state{Mode: "normal", Snapshot: snap})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestSetStateRejectsSameEpochRollback(t *testing.T) {
	s := &service{lastVersion: map[string]int{}}
	if rec := postState(t, s, stateBody(t, fixtureSnapshot())); rec.Code != http.StatusOK {
		t.Fatalf("first state status %d: %s", rec.Code, rec.Body)
	}
	older := fixtureSnapshot()
	older.Version = 6
	if rec := postState(t, s, stateBody(t, older)); rec.Code != http.StatusConflict {
		t.Fatalf("rollback status %d, want 409", rec.Code)
	}
}

func TestSetStateAcceptsNewEpochRestart(t *testing.T) {
	s := &service{lastVersion: map[string]int{}}
	old := fixtureSnapshot()
	old.Version = 900
	if rec := postState(t, s, stateBody(t, old)); rec.Code != http.StatusOK {
		t.Fatalf("old epoch status %d: %s", rec.Code, rec.Body)
	}
	fresh := fixtureSnapshot()
	fresh.ProducerEpoch = "restarted"
	fresh.Version = 1
	if rec := postState(t, s, stateBody(t, fresh)); rec.Code != http.StatusOK {
		t.Fatalf("new epoch status %d: %s", rec.Code, rec.Body)
	}
}

func TestSetStateRejectsUnknownWindow(t *testing.T) {
	s := &service{lastVersion: map[string]int{}}
	snap := fixtureSnapshot(account{Deployment: "d", Status: "known", Windows: map[string]float64{"5h": 1, "weekly": 1, "monthly": 1}})
	if rec := postState(t, s, stateBody(t, snap)); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown window status %d, want 400", rec.Code)
	}
}

func TestContentHashIsStableAcrossEncoding(t *testing.T) {
	a := canonicalize(snapshot{ProducerEpoch: "e", Version: 1, ObservedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		Accounts: []account{{Deployment: "d", Status: "known", Priority: 1, Windows: map[string]float64{"5h": 10, "weekly": 20}}}})
	b := canonicalize(snapshot{ProducerEpoch: "e", Version: 1, ObservedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		Accounts: []account{{Deployment: "d", Status: "known", Priority: 1, Windows: map[string]float64{"weekly": 20, "5h": 10}}}})
	rawA, _ := json.Marshal(a)
	rawB, _ := json.Marshal(b)
	if string(rawA) != string(rawB) {
		t.Fatalf("canonical encoding differs:\n%s\n%s", rawA, rawB)
	}
}

func TestCanonicalizeSortsAccounts(t *testing.T) {
	a := canonicalize(snapshot{ProducerEpoch: "e", Version: 1, ObservedAt: time.Now().UTC(), Accounts: []account{
		{Deployment: "b", Status: "known", Windows: map[string]float64{"5h": 1, "weekly": 1}},
		{Deployment: "a", Status: "known", Windows: map[string]float64{"5h": 1, "weekly": 1}},
	}})
	if a.Accounts[0].Deployment != "a" || a.Accounts[1].Deployment != "b" {
		t.Fatalf("accounts not sorted: %+v", a.Accounts)
	}
}
