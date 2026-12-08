package deployment

import (
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/gazon1/quota-router/internal/quota"
	"github.com/gazon1/quota-router/internal/routing"
	"github.com/gazon1/quota-router/internal/settings"
)

// The corpus is the specification of the per-deployment filtering: the same
// inputs on both sides, compared on the eligible deployments, the rejection
// reasons and the no-eligible outcome. It is written by this test and read by
// the Python policy, so the Go implementation stays the oracle.
var update = flag.Bool("update", false, "rewrite the committed corpus")

const corpusPath = "../../deploy/litellm-filter/corpus.json"

// corpusCase is one case of the corpus: the inputs, the published snapshot and
// the expectation the oracle produced.
type corpusCase struct {
	Name       string            `json:"name"`
	Now        time.Time         `json:"now"`
	Request    corpusRequest     `json:"request"`
	Candidates []string          `json:"candidates"`
	Snapshot   Snapshot          `json:"snapshot"`
	Expected   corpusExpectation `json:"expected"`
}

type corpusRequest struct {
	TaskClass    string                       `json:"task_class"`
	Capabilities routing.RequiredCapabilities `json:"capabilities"`
}

type corpusExpectation struct {
	Eligible []string                      `json:"eligible"`
	Rejected map[string]routing.ReasonCode `json:"rejected"`
}

// corpusFile is the committed corpus document.
type corpusFile struct {
	SnapshotVersion int          `json:"snapshot_version"`
	Cases           []corpusCase `json:"cases"`
}

// caseInput is one case before it is computed: the catalogue, the state, the
// request and the deployments of the group.
type caseInput struct {
	name string
	cat  settings.Catalogue
	now  time.Time
	req  routing.RouteRequest
	deps []Deployment
	st   routing.SelectState
}

const (
	aliasM2x7         = "minimax/MiniMax-M2.7"
	aliasM2x5         = "minimax/MiniMax-M2.5"
	aliasGlyph        = "commandcode/stealth/glyph-cluster:free"
	aliasFree         = "commandcode/stealth/free-model"
	aliasOvernight    = "other/overnight-model"
	identityM2x7      = "openai/MiniMax-M2.7"
	identityM2x5      = "openai/MiniMax-M2.5"
	identityGlyph     = "openai/glyph-cluster"
	identityFree      = "openai/free-model"
	identityOvernight = "openai/overnight-model"
)

// baseCatalogue is the catalogue the corpus runs on. Four aliases, two
// providers, so the deployments of one group can carry different state.
//
// Every alias serves exactly one task class, like the shipped catalogue
// does: the plugin filters a group whose deployments all serve the class of
// the instance, and a group that serves two classes is outside that subset.
func baseCatalogue() settings.Catalogue {
	return settings.Catalogue{
		ModelAliases: map[string]settings.Model{
			aliasM2x7: {
				Model:        aliasM2x7,
				Capabilities: settings.Capabilities{Streaming: settings.CapabilitySupported, ToolCalling: settings.CapabilitySupported},
				Tasks:        []string{"coding"},
			},
			aliasGlyph: {
				Model:        aliasGlyph,
				Capabilities: settings.Capabilities{Streaming: settings.CapabilitySupported, ToolCalling: settings.CapabilitySupported},
				Tasks:        []string{"coding"},
			},
			aliasM2x5: {
				Model:        aliasM2x5,
				Capabilities: settings.Capabilities{Streaming: settings.CapabilitySupported, ToolCalling: settings.CapabilitySupported},
				Tasks:        []string{"routine"},
				Unavailable: &settings.Unavailable{
					Timezone: "Europe/Moscow",
					Windows: []settings.UnavailableWindow{
						{Days: []string{"Monday", "Tuesday", "Wednesday", "Thursday", "Friday"}, Start: "09:00", End: "18:00"},
					},
				},
			},
			aliasFree: {
				Model:        aliasFree,
				Capabilities: settings.Capabilities{Streaming: settings.CapabilitySupported, ToolCalling: settings.CapabilitySupported},
				Tasks:        []string{"routine"},
			},
			aliasOvernight: {
				Model:        aliasOvernight,
				Capabilities: settings.Capabilities{Streaming: settings.CapabilitySupported, ToolCalling: settings.CapabilitySupported},
				Tasks:        []string{"routine"},
				Unavailable: &settings.Unavailable{
					Timezone: "Europe/Moscow",
					Windows: []settings.UnavailableWindow{
						{Days: []string{"Saturday"}, Start: "23:00", End: "02:00"},
					},
				},
			},
		},
		Routing: settings.Routing{
			LowQuotaThreshold: 0.1,
			ReserveFraction:   0.1,
		},
	}
}

// codingGroup and routineGroup are the groups of the corpus. Each one holds
// one deployment of each provider, so the two deployments of a group carry
// different state.
func codingGroup() []Deployment {
	return []Deployment{
		{Identity: identityM2x7, Alias: aliasM2x7},
		{Identity: identityGlyph, Alias: aliasGlyph},
	}
}

func routineGroup() []Deployment {
	return []Deployment{
		{Identity: identityM2x5, Alias: aliasM2x5},
		{Identity: identityFree, Alias: aliasFree},
	}
}

// overnightGroup is the group of the deployment whose window runs over
// midnight: the window starts on Saturday evening and ends on Sunday morning.
func overnightGroup() []Deployment {
	return []Deployment{
		{Identity: identityOvernight, Alias: aliasOvernight},
	}
}

func window(name string, limit, remaining float64) quota.Window {
	return quota.Window{Name: name, Limit: &limit, Remaining: &remaining}
}

func healthy(provider string, at time.Time) quota.ProviderState {
	return quota.NewProviderState(provider, quota.Healthy, quota.ReasonNone, at)
}

func cooldown(provider string, at time.Time, until time.Time) quota.ProviderState {
	state := healthy(provider, at)
	state.CooldownUntil = until
	return state
}

func request(task string, caps routing.RequiredCapabilities) routing.RouteRequest {
	return routing.RouteRequest{
		Version:      routing.RouteRequestVersionV1,
		SessionID:    "corpus",
		TaskClass:    routing.TaskClass(task),
		Capabilities: &caps,
	}
}

// corpusCases are the cases of the corpus. Each one names the state and the
// request; the oracle says what the answer is.
func corpusCases() []caseInput {
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	fresh := now.Add(-1 * time.Minute)
	old := now.Add(-2 * time.Hour)
	// The instant of the overnight window: Sunday 00:30 in Moscow is Saturday
	// 21:30 UTC, and the window of that model runs from Saturday 23:00 to
	// Sunday 02:00 in the local zone.
	overnight := time.Date(2026, 12, 12, 21, 30, 0, 0, time.UTC)
	overnightFresh := overnight.Add(-1 * time.Minute)

	available := func(provider string) quota.Snapshot {
		return quota.Observed(provider, "fixture", fresh,
			[]quota.Window{window("5h", 100, 42), window("weekly", 100, 55)}, 0.1)
	}
	lowQuota := func(provider string) quota.Snapshot {
		return quota.Observed(provider, "fixture", fresh,
			[]quota.Window{window("5h", 100, 5), window("weekly", 100, 55)}, 0.1)
	}
	exhausted := func(provider string) quota.Snapshot {
		return quota.Observed(provider, "fixture", fresh,
			[]quota.Window{window("5h", 100, 0), window("weekly", 100, 55)}, 0.1)
	}
	stale := func(provider string) quota.Snapshot {
		return quota.Observed(provider, "fixture", old,
			[]quota.Window{window("5h", 100, 42), window("weekly", 100, 55)}, 0.1)
	}

	// stateAt builds the runtime state of a case at a given instant: the quota
	// and health of the providers, and the freshness bounds that go with them.
	stateAt := func(at time.Time, quotaSnapshots map[string]quota.Snapshot, healthStates map[string]quota.ProviderState) routing.SelectState {
		return routing.SelectState{
			Now:          at,
			Quota:        quotaSnapshots,
			Health:       healthStates,
			QuotaMaxAge:  15 * time.Minute,
			HealthMaxAge: 15 * time.Minute,
		}
	}
	state := func(quotaSnapshots map[string]quota.Snapshot, healthStates map[string]quota.ProviderState) routing.SelectState {
		return stateAt(now, quotaSnapshots, healthStates)
	}

	bothAvailable := state(
		map[string]quota.Snapshot{"minimax": available("minimax"), "commandcode": available("commandcode")},
		map[string]quota.ProviderState{"minimax": healthy("minimax", fresh), "commandcode": healthy("commandcode", fresh)},
	)
	routine := request("routine", routing.RequiredCapabilities{Streaming: true})
	coding := request("coding", routing.RequiredCapabilities{Streaming: true})

	cases := []caseInput{
		{
			name: "all_eligible",
			cat:  baseCatalogue(),
			now:  now,
			req:  coding,
			deps: codingGroup(),
			st:   bothAvailable,
		},
		{
			name: "quota_exhausted",
			cat:  baseCatalogue(),
			now:  now,
			req:  coding,
			deps: codingGroup(),
			st: state(
				map[string]quota.Snapshot{"minimax": exhausted("minimax"), "commandcode": available("commandcode")},
				map[string]quota.ProviderState{"minimax": healthy("minimax", fresh), "commandcode": healthy("commandcode", fresh)},
			),
		},
		{
			name: "quota_unknown",
			cat:  baseCatalogue(),
			now:  now,
			req:  coding,
			deps: codingGroup(),
			st: state(
				map[string]quota.Snapshot{
					"minimax":     quota.Failed("minimax", "fixture", fresh, quota.TransientFetchFailure),
					"commandcode": available("commandcode"),
				},
				map[string]quota.ProviderState{"minimax": healthy("minimax", fresh), "commandcode": healthy("commandcode", fresh)},
			),
		},
		{
			name: "quota_not_observed",
			cat:  baseCatalogue(),
			now:  now,
			req:  coding,
			deps: codingGroup(),
			st: state(
				map[string]quota.Snapshot{"commandcode": available("commandcode")},
				map[string]quota.ProviderState{"minimax": healthy("minimax", fresh), "commandcode": healthy("commandcode", fresh)},
			),
		},
		{
			name: "quota_stale",
			cat:  baseCatalogue(),
			now:  now,
			req:  coding,
			deps: codingGroup(),
			st: state(
				map[string]quota.Snapshot{"minimax": stale("minimax"), "commandcode": available("commandcode")},
				map[string]quota.ProviderState{"minimax": healthy("minimax", fresh), "commandcode": healthy("commandcode", fresh)},
			),
		},
		{
			name: "unknown_quota_opt_in",
			cat:  catalogueWithOptIn(),
			now:  now,
			req:  coding,
			deps: codingGroup(),
			st: state(
				map[string]quota.Snapshot{
					"minimax":     available("minimax"),
					"commandcode": quota.Failed("commandcode", "none", fresh, quota.UnsupportedNoQuotaAPI),
				},
				map[string]quota.ProviderState{"minimax": healthy("minimax", fresh), "commandcode": healthy("commandcode", fresh)},
			),
		},
		{
			name: "unknown_quota_without_opt_in",
			cat:  baseCatalogue(),
			now:  now,
			req:  coding,
			deps: codingGroup(),
			st: state(
				map[string]quota.Snapshot{
					"minimax":     available("minimax"),
					"commandcode": quota.Failed("commandcode", "none", fresh, quota.UnsupportedNoQuotaAPI),
				},
				map[string]quota.ProviderState{"minimax": healthy("minimax", fresh), "commandcode": healthy("commandcode", fresh)},
			),
		},
		{
			name: "reserve_blocks_coding",
			cat:  baseCatalogue(),
			now:  now,
			req:  coding,
			deps: codingGroup(),
			st: state(
				map[string]quota.Snapshot{"minimax": lowQuota("minimax"), "commandcode": available("commandcode")},
				map[string]quota.ProviderState{"minimax": healthy("minimax", fresh), "commandcode": healthy("commandcode", fresh)},
			),
		},
		{
			name: "reserve_allows_routine",
			cat:  baseCatalogue(),
			now:  now,
			req:  routine,
			deps: codingGroup(),
			st: state(
				map[string]quota.Snapshot{"minimax": lowQuota("minimax"), "commandcode": available("commandcode")},
				map[string]quota.ProviderState{"minimax": healthy("minimax", fresh), "commandcode": healthy("commandcode", fresh)},
			),
		},
		{
			name: "provider_unavailable",
			cat:  baseCatalogue(),
			now:  now,
			req:  coding,
			deps: codingGroup(),
			st: state(
				map[string]quota.Snapshot{"minimax": available("minimax"), "commandcode": available("commandcode")},
				map[string]quota.ProviderState{
					"minimax":     quota.NewProviderState("minimax", quota.Unavailable, quota.ReasonServerError, fresh),
					"commandcode": healthy("commandcode", fresh),
				},
			),
		},
		{
			name: "health_stale",
			cat:  baseCatalogue(),
			now:  now,
			req:  coding,
			deps: codingGroup(),
			st: state(
				map[string]quota.Snapshot{"minimax": available("minimax"), "commandcode": available("commandcode")},
				map[string]quota.ProviderState{"minimax": healthy("minimax", old), "commandcode": healthy("commandcode", fresh)},
			),
		},
		{
			name: "health_unknown",
			cat:  baseCatalogue(),
			now:  now,
			req:  coding,
			deps: codingGroup(),
			st: state(
				map[string]quota.Snapshot{"minimax": available("minimax"), "commandcode": available("commandcode")},
				map[string]quota.ProviderState{
					"minimax":     quota.NewProviderState("minimax", quota.HealthUnknown, quota.ReasonNotProbed, fresh),
					"commandcode": healthy("commandcode", fresh),
				},
			),
		},
		{
			name: "provider_cooldown",
			cat:  baseCatalogue(),
			now:  now,
			req:  coding,
			deps: codingGroup(),
			st: state(
				map[string]quota.Snapshot{"minimax": available("minimax"), "commandcode": available("commandcode")},
				map[string]quota.ProviderState{
					"minimax":     cooldown("minimax", fresh, now.Add(1*time.Hour)),
					"commandcode": healthy("commandcode", fresh),
				},
			),
		},
		{
			name: "capability_mismatch",
			cat:  baseCatalogue(),
			now:  now,
			req:  request("coding", routing.RequiredCapabilities{Streaming: true, StructuredOutput: true}),
			deps: codingGroup(),
			st:   bothAvailable,
		},
		{
			name: "structured_output_mismatch",
			cat:  baseCatalogue(),
			now:  now,
			req:  request("coding", routing.RequiredCapabilities{StructuredOutput: true}),
			deps: codingGroup(),
			st:   bothAvailable,
		},
		{
			name: "task_class_mismatch",
			cat:  baseCatalogue(),
			now:  now,
			req:  coding,
			deps: routineGroup(),
			st:   bothAvailable,
		},
		{
			name: "unavailable_window",
			cat:  baseCatalogue(),
			now:  now,
			req:  routine,
			deps: routineGroup(),
			st:   bothAvailable,
		},
		{
			name: "no_eligible_candidate",
			cat:  baseCatalogue(),
			now:  now,
			req:  routine,
			deps: routineGroup(),
			st: state(
				map[string]quota.Snapshot{"minimax": exhausted("minimax"), "commandcode": available("commandcode")},
				map[string]quota.ProviderState{"minimax": healthy("minimax", fresh), "commandcode": healthy("commandcode", fresh)},
			),
		},
		{
			// The window is checked before the quota, so the deployment inside
			// its window is refused for the window even though its quota is
			// exhausted too. The stages keep their order on both sides.
			name: "unavailable_window_before_quota",
			cat:  baseCatalogue(),
			now:  now,
			req:  routine,
			deps: routineGroup(),
			st: state(
				map[string]quota.Snapshot{"minimax": exhausted("minimax"), "commandcode": available("commandcode")},
				map[string]quota.ProviderState{"minimax": healthy("minimax", fresh), "commandcode": healthy("commandcode", fresh)},
			),
		},
		{
			// A window that runs over midnight. The instant is Sunday morning in
			// the local zone, and the window started on Saturday evening, so the
			// deployment is inside a window that belongs to the previous day.
			name: "unavailable_overnight_window",
			cat:  baseCatalogue(),
			now:  overnight,
			req:  routine,
			deps: overnightGroup(),
			st: stateAt(overnight,
				map[string]quota.Snapshot{"other": quota.Observed("other", "fixture", overnightFresh,
					[]quota.Window{window("5h", 100, 42)}, 0.1)},
				map[string]quota.ProviderState{"other": healthy("other", overnightFresh)},
			),
		},
	}
	return cases
}

// catalogueWithOptIn is the catalogue of the case that accepts an unknown
// quota: the operator named the provider explicitly.
func catalogueWithOptIn() settings.Catalogue {
	cat := baseCatalogue()
	cat.Routing.UnknownQuotaOptIn = []string{"commandcode"}
	return cat
}

// TestCorpusMatchesTheCommittedDocument computes every case with the oracle
// and compares the result with the committed corpus, so a change in the Go
// selector cannot pass unnoticed: the corpus is the contract both sides read.
func TestCorpusMatchesTheCommittedDocument(t *testing.T) {
	doc := corpusFile{SnapshotVersion: SnapshotVersion}
	for _, in := range corpusCases() {
		snapshot, err := Publish(in.cat, in.st, in.deps, "corpus-epoch", 7, in.now)
		if err != nil {
			t.Fatalf("case %s: publish: %v", in.name, err)
		}
		eligible, rejected, err := Filter(in.cat, in.st, in.deps, in.req)
		if err != nil {
			t.Fatalf("case %s: filter: %v", in.name, err)
		}
		doc.Cases = append(doc.Cases, corpusCase{
			Name:       in.name,
			Now:        in.now,
			Request:    corpusRequest{TaskClass: string(in.req.TaskClass), Capabilities: *in.req.Capabilities},
			Candidates: Identities(in.deps),
			Snapshot:   snapshot,
			Expected:   corpusExpectation{Eligible: eligible, Rejected: rejected},
		})
	}
	encoded, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatalf("encode corpus: %v", err)
	}
	encoded = append(encoded, '\n')
	path := filepath.Clean(corpusPath)
	if *update {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("create corpus directory: %v", err)
		}
		if err := os.WriteFile(path, encoded, 0o644); err != nil {
			t.Fatalf("write corpus: %v", err)
		}
		t.Logf("wrote %s", path)
		return
	}
	committed, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read corpus: %v", err)
	}
	var want, got corpusFile
	if err := json.Unmarshal(committed, &want); err != nil {
		t.Fatalf("decode committed corpus: %v", err)
	}
	if err := json.Unmarshal(encoded, &got); err != nil {
		t.Fatalf("decode computed corpus: %v", err)
	}
	if want.SnapshotVersion != got.SnapshotVersion {
		t.Fatalf("corpus version: want %d, got %d", want.SnapshotVersion, got.SnapshotVersion)
	}
	if len(want.Cases) != len(got.Cases) {
		t.Fatalf("corpus cases: want %d, got %d", len(want.Cases), len(got.Cases))
	}
	for i := range want.Cases {
		if !reflect.DeepEqual(want.Cases[i], got.Cases[i]) {
			t.Errorf("case %s differs from the committed corpus; run go test ./internal/deployment -update to rewrite it",
				got.Cases[i].Name)
		}
	}
}
