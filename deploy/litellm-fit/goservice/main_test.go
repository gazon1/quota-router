package main

import (
	"testing"
	"time"
)

func fixtureSnapshot(accounts ...account) snapshot {
	return snapshot{Version: 7, ObservedAt: time.Now().UTC(), Accounts: accounts}
}

func TestDecideWorstWindowAndUnknown(t *testing.T) {
	snap := fixtureSnapshot(
		account{Deployment: "openai/deploy-a", Status: "known", Windows: map[string]float64{"5h": 100, "weekly": 0}},
		account{Deployment: "openai/deploy-b", Status: "known", Windows: map[string]float64{"5h": 65, "weekly": 40}},
		account{Deployment: "openai/deploy-c", Status: "unknown", Windows: map[string]float64{"5h": 100, "weekly": 100}},
	)
	candidates := []string{"openai/deploy-a", "openai/deploy-b", "openai/deploy-c", "openai/not-in-snapshot"}
	got := decide(snap, "normal", time.Now().UTC(), candidates, "exact", "")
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
			got := decide(tc.snap, tc.mode, tc.now, []string{"openai/deploy-a"}, "exact", "")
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
	got := decide(snap, "normal", time.Now().UTC(), []string{"openai/deploy-a", "openai/deploy-b"}, "pool", "")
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
	got := decide(snap, "normal", time.Now().UTC(), []string{"openai/deploy-y", "openai/deploy-z"}, "exact", "")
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
