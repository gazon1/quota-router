package quota_decision

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

func TestParseDeployment(t *testing.T) {
	provider, model, err := parseDeployment("commandcode-account-a/stealth/glyph-cluster:free")
	if err != nil || provider != "commandcode-account-a" || model != "stealth/glyph-cluster:free" {
		t.Fatalf("parseDeployment() = %q, %q, %v", provider, model, err)
	}
	for _, bad := range []string{"", "__no_route__", "commandcode-account-a/", "/model", "model"} {
		if _, _, err := parseDeployment(bad); err == nil {
			t.Errorf("parseDeployment(%q) accepted an invalid deployment", bad)
		}
	}
}

func TestFetchDecisionValidation(t *testing.T) {
	now := time.Now().UTC()
	cases := []struct {
		name    string
		status  int
		doc     decisionDoc
		wantErr bool
	}{
		{"valid", http.StatusOK, decisionDoc{Version: 1, ObservedAt: now, MaxAgeSeconds: 60, ChosenDeployment: "stub-account-a/anything", DecisionID: "dec-a", SessionID: "sess-a"}, false},
		{"unknown", http.StatusNotFound, decisionDoc{}, true},
		{"expired", http.StatusOK, decisionDoc{Version: 1, ObservedAt: now.Add(-time.Hour), MaxAgeSeconds: 60, ChosenDeployment: "stub-account-a/anything", DecisionID: "dec-a", SessionID: "sess-a"}, true},
		{"mismatch", http.StatusOK, decisionDoc{Version: 1, ObservedAt: now, MaxAgeSeconds: 60, ChosenDeployment: "stub-account-a/anything", DecisionID: "dec-other", SessionID: "sess-a"}, true},
		{"no route", http.StatusOK, decisionDoc{Version: 1, ObservedAt: now, MaxAgeSeconds: 60, ChosenDeployment: "__no_route__", DecisionID: "dec-a", SessionID: "sess-a"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				if tc.status == http.StatusOK {
					_ = json.NewEncoder(w).Encode(tc.doc)
				}
			}))
			defer srv.Close()
			p := &Plugin{
				cfg:    Config{ControllerURL: srv.URL, ProviderPrefix: "stub-account-", DecisionHeader: defaultDecisionHeader, SessionHeader: defaultSessionHeader, TimeoutSeconds: 5},
				client: srv.Client(),
			}
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			_, err := p.fetch(ctx, "dec-a", "sess-a")
			if (err != nil) != tc.wantErr {
				t.Fatalf("fetch() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestInitRequiresControllerAndPrefix(t *testing.T) {
	if _, err := Init(map[string]any{"controller_url": "", "provider_prefix": "x"}); err == nil {
		t.Fatal("Init accepted an empty controller_url")
	}
	if _, err := Init(map[string]any{"controller_url": "http://127.0.0.1:1", "provider_prefix": ""}); err == nil {
		t.Fatal("Init accepted an empty provider_prefix")
	}
}
