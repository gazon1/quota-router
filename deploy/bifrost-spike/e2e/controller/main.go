// Command e2e-controller starts the real quota-controller with one seeded
// manual CommandCode alias. It is used only by the Bifrost full E2E harness.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/gazon1/quota-router/internal/budget"
	"github.com/gazon1/quota-router/internal/config"
	"github.com/gazon1/quota-router/internal/server"
	"github.com/gazon1/quota-router/internal/settings"
	"github.com/gazon1/quota-router/internal/store"
)

func main() {
	dbPath := env("CONTROLLER_DB", "/tmp/bifrost-e2e-controller.db")
	addr := env("CONTROLLER_ADDR", "127.0.0.1:18084")
	token := env("CONTROLLER_TOKEN", "bifrost-e2e-token")
	deployment := env("CONTROLLER_DEPLOYMENT", "commandcode-account-a/stealth/glyph-cluster:free")
	provider := env("CONTROLLER_PROVIDER", "commandcode-account-a")

	st, err := store.Open(store.Config{Path: dbPath, BusyTimeout: 5 * time.Second}, slog.Default())
	if err != nil {
		fatal("open store", err)
	}
	defer st.Close()
	if err := st.Migrate(context.Background()); err != nil {
		fatal("migrate store", err)
	}
	now := time.Now().UTC()
	limit, remaining := 100.0, 80.0
	if err := st.SavePollResult(context.Background(), store.PollResult{
		Provider: provider,
		Snapshot: store.QuotaSnapshot{
			Provider: provider, State: store.QuotaAvailable, Source: "e2e", Confidence: store.Reported,
			ObservedAt: now,
			Windows:    []store.QuotaWindow{{Window: "requests", Limit: &limit, Remaining: &remaining}},
		},
		Health:      store.HealthRecord{Provider: provider, State: store.Healthy, ObservedAt: now},
		AttemptedAt: now,
		SuccessAt:   &now,
	}); err != nil {
		fatal("seed poll result", err)
	}

	cfg := config.Default()
	cfg.Routing.Mode = settings.RoutingModeActive
	cfg.Polling.Interval = 10 * time.Minute
	on := true
	cfg.LiteLLM.ModelAliases = map[string]config.Model{
		"free-coding": {
			Model: deployment, Deployment: deployment, Enabled: &on,
			Capabilities: config.Capabilities{
				Streaming: config.CapabilitySupported, ToolCalling: config.CapabilitySupported,
			},
		},
	}
	cfg.Routing.Providers = map[string]config.ProviderRouting{
		provider: {Priority: 1, Models: map[string]int{"free-coding": 1}},
	}
	// The daily request budget of the account is capped, so the admission of
	// every attempt is a row of the ledger and not a decision without a
	// record. The cap is the local budget of the installation, not the quota
	// of the provider.
	daily := 100
	cfg.Budgets.Providers = map[string]config.Budget{provider: {DailyRequests: &daily}}
	// The budget service owns the admission of an attempt against the daily
	// request cap. The gateway asks the Controller for it before every
	// dispatch, so a proof of the managed path needs the real one.
	budgetSvc, err := budget.NewService(cfg.BudgetPolicy(), st)
	if err != nil {
		fatal("budget service", err)
	}
	srv := server.New(nil, server.Options{Config: cfg, AuthToken: token, Store: st, Usage: st, BudgetService: budgetSvc})
	defer srv.Close()

	httpServer := &http.Server{Addr: addr, Handler: srv.Handler()}
	fmt.Printf("controller listening on %s\n", addr)
	if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		fatal("serve", err)
	}
}

func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func fatal(what string, err error) {
	fmt.Fprintf(os.Stderr, "%s: %v\n", what, err)
	os.Exit(1)
}
