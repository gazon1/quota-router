package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gazon1/quota-router/internal/admin"
	"github.com/gazon1/quota-router/internal/config"
	"github.com/gazon1/quota-router/internal/discovery"
	"github.com/gazon1/quota-router/internal/metrics"
	"github.com/gazon1/quota-router/internal/poll"
	"github.com/gazon1/quota-router/internal/provider/commandcode"
	"github.com/gazon1/quota-router/internal/provider/generic"
	"github.com/gazon1/quota-router/internal/provider/minimax"
	"github.com/gazon1/quota-router/internal/server"
	"github.com/gazon1/quota-router/internal/store"

	"github.com/gazon1/quota-router/internal/aliasstate"
	"github.com/gazon1/quota-router/internal/budget"
)

func main() {
	// A subcommand is not a configuration error, so it is dispatched before the
	// logger and the config load: `init-config` is how an operator creates the
	// file the daemon later reads.
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "init-config":
			os.Exit(initConfig(os.Args[2:], os.Stdout, os.Stderr))
		case "setup":
			os.Exit(setup(os.Args[2:], os.Stdout, os.Stderr))
		case "performance":
			os.Exit(performanceReport(os.Args[2:], os.Stdout, os.Stderr, time.Now().UTC()))
		case "backup", "verify-backup":
			os.Exit(backupCmd(os.Args[1:], os.Stdout, os.Stderr))
		case "backup-deployment", "verify-deployment-backup", "restore-deployment":
			os.Exit(deploymentCmd(os.Args[1:], os.Stdout, os.Stderr))
		case "-h", "--help", "help":
			fmt.Fprint(os.Stdout, helpText())
			os.Exit(0)
		}
	}
	level := new(slog.LevelVar)
	os.Exit(run(context.Background(), newLogger(os.Stdout, level), level))
}

// newLogger builds the production logger: JSON, filtered by level. Tests use it
// too, so a change to this wiring is covered rather than duplicated.
func newLogger(w io.Writer, level *slog.LevelVar) *slog.Logger {
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level}))
}

// pruneInterval is how often retention runs while the controller serves. This
// bounds what a long-running process can accumulate; a restart also prunes, so
// the interval only matters for uptime longer than one tick.
const pruneInterval = time.Hour

func run(ctx context.Context, log *slog.Logger, level *slog.LevelVar) int {
	cfg, err := config.Load()
	if err != nil {
		log.Error("configuration error", "error", err)
		return 1
	}
	level.Set(cfg.Observability.SlogLevel())
	// Load the persisted operator overlay before catalogue verification,
	// polling, routing, metrics, or the HTTP server are constructed: every
	// consumer must see the same effective configuration as the management API.
	adminService, err := admin.NewService(cfg, cfg.Admin.ConfigPath)
	if err != nil {
		log.Error("operator config load failed", "error", err)
		return 1
	}
	cfg = adminService.Config()

	// One signal-aware context covers the poller and the listener, so a
	// shutdown stops polling and serving together.
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	// A configured alias the proxy does not serve cannot work at request time, so
	// that is fatal. A proxy that is merely not answering is not: the two
	// containers have no dependency edge and either may start first.
	if err := cfg.VerifyCatalogue(ctx, nil); err != nil {
		if errors.Is(err, config.ErrCatalogueUnavailable) {
			log.Warn("model catalogue not verified; routing may hit an unknown alias", "error", err)
		} else {
			log.Error("model catalogue error", "error", err)
			return 1
		}
	}

	st, err := store.Open(store.Config{Path: cfg.SQLite.Path, BusyTimeout: cfg.SQLite.BusyTimeout}, log)
	if err != nil {
		log.Error("storage unavailable", "error", err)
		return 1
	}
	defer st.Close()

	// Migrations finish before the listener starts: a database this build cannot
	// migrate must fail startup, not serve with a stale schema.
	if err := st.Migrate(ctx); err != nil {
		log.Error("database migration failed", "error", err)
		return 1
	}
	// A failed cleanup does not stop the controller: the schema is current and
	// the database readable, so it can route. Only a full database is fatal —
	// writes will fail anyway, and that is what cleanup exists to prevent.
	if err := prune(ctx, log, st, cfg.SQLite.Retention); err != nil {
		if retentionBlocksStartup(err) {
			log.Error("retention cleanup failed on a full database", "error", err)
			return 1
		}
		log.Warn("retention cleanup failed, keeping history until the next tick", "error", err)
	}
	defer startPruner(ctx, log, st, cfg.SQLite.Retention, pruneInterval)()

	targets, err := pollingTargets(cfg)
	if err != nil {
		log.Error("polling configuration error", "error", err)
		return 1
	}
	// The routing mode is a configuration change, so it takes effect here and
	// is recorded with the moment it took effect: the log line is the mode
	// transition an operator looks for after a rollback.
	log.Info("routing mode in effect", "mode", cfg.Routing.Mode.OrDefault(), "effective_since", time.Now().UTC().Format(time.RFC3339))
	// The metrics read the same persisted state the selector reads, so the
	// endpoint and the routing decisions cannot disagree about a provider.
	obs := metrics.New(cfg, st)
	// The poller is stopped before the store closes: Run waits for the polls in
	// flight, so no write lands on a closed database.
	stopPolling := startPoller(ctx, cfg, log, st, targets, obs)
	defer stopPolling()

	// The model discovery runs beside the controller and is stopped before the
	// store closes: it writes the last known good listing of every provider,
	// and a write must not land on a closed database.
	discoveryService, stopDiscovery := startDiscovery(ctx, cfg, log, st)
	defer stopDiscovery()

	// The metrics endpoint is a separate listener on a loopback address: it
	// needs no bearer token, so it must not be reachable from the network the
	// controller API is on.
	if cfg.Observability.MetricsAddr != "" {
		if !loopbackOnly(cfg.Observability.MetricsAddr) {
			// The endpoint serves without a token, so an operator who publishes
			// it must know that it is open to whoever can reach the address.
			log.Warn("metrics endpoint is not bound to loopback; it serves without authentication",
				"addr", cfg.Observability.MetricsAddr)
		}
		stopMetrics := startMetrics(ctx, log, cfg.Observability.MetricsAddr, obs.Handler())
		// The metrics listener is stopped before the store closes: a scrape
		// reads the persisted poll state, and it must not read it from a
		// closed database. The stop waits for the scrapes in flight, so the
		// store stays open until they are done.
		defer stopMetrics()
	}

	// The server is closed before the store: the shadow writer it owns drains
	// its queued evaluations while the database is still open.
	// The published alias decision is persisted through the controller state
	// table and restored here, so a restart does not empty GET /v1/alias/state
	// while the doc is still within its max age. A stored doc that cannot be
	// read or validated is fatal: starting with a reset version would republish
	// version 1, which the plugin rejects as a rollback.
	aliasPub := aliasstate.NewPublisher().WithStore(st)
	if err := aliasPub.Rehydrate(ctx); err != nil {
		log.Error("alias state rehydration failed", "error", err)
		return 1
	}
	budgetSvc, err := budget.NewService(cfg.BudgetPolicy(), st)
	if err != nil {
		log.Error("budget service unavailable", "error", err)
		return 1
	}
	srv := server.New(log, server.Options{
		Usage:          st,
		AuthToken:      string(cfg.Auth.Token),
		Admin:          adminService,
		AdminToken:     string(cfg.Admin.Token),
		AdminPath:      cfg.Admin.ConfigPath,
		Config:         cfg,
		Store:          st,
		Metrics:        obs,
		AliasPublisher: aliasPub,
		BudgetService:  budgetSvc,
		Discovery:      discoveryService,
	})
	defer srv.Close()

	return serve(ctx, log, cfg, srv.Handler())
}

// startPoller runs one independently supervised loop per configured provider
// until ctx is cancelled, and returns a function that waits for it to stop.
func startPoller(ctx context.Context, cfg config.Config, log *slog.Logger, st *store.Store, targets []poll.Target, obs poll.Observer) func() {
	if len(targets) == 0 {
		log.Info("no quota providers configured, polling is idle")
		return func() {}
	}
	p := poll.New(cfg.Polling.Interval, staleAfter(cfg.Polling.Interval), log, st, targets...)
	p.Observer = obs
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.Run(ctx)
	}()
	log.Info("quota polling started", "providers", len(targets), "interval", cfg.Polling.Interval,
		"stale_after", staleAfter(cfg.Polling.Interval))
	return func() { <-done }
}

// staleAfter is the freshness bound of a persisted observation. Three intervals
// give a provider two failed polls of grace before its last good reading stops
// counting as current, which is the retry window this poller actually has.
func staleAfter(interval time.Duration) time.Duration { return 3 * interval }

// pollingTargets builds one adapter per configured provider. A provider this
// build has no adapter for is a configuration error rather than a silently
// unmonitored provider.
func pollingTargets(cfg config.Config) ([]poll.Target, error) {
	names := make([]string, 0, len(cfg.Providers))
	for name := range cfg.Providers {
		names = append(names, name)
	}
	sort.Strings(names) // deterministic startup order and log output

	var targets []poll.Target
	for _, name := range names {
		p := cfg.Providers[name]
		if !p.IsEnabled() {
			continue
		}
		switch name {
		case minimax.Provider:
			// A provider that declares no quota API is never read for
			// quota. The declaration is the operator's own statement about
			// the provider, and an adapter that reads a quota surface
			// anyway contradicts it. The check is a startup error: a
			// contradiction is a configuration fault, not a runtime
			// condition.
			if p.DeclaredQuotaAPI() == config.CapabilityUnsupported {
				return nil, fmt.Errorf("providers.%s.capabilities.quota_api is unsupported but the controller reads the quota of this provider", name)
			}
			if p.APIKey == "" {
				return nil, fmt.Errorf("providers.%s.api_key is not set", name)
			}
			if p.BaseURL == "" {
				return nil, fmt.Errorf("providers.%s.base_url is not set", name)
			}
			a, err := minimax.New(p, cfg.Routing.LowQuotaThreshold, cfg.Polling.RequestTimeout)
			if err != nil {
				return nil, err
			}
			targets = append(targets, poll.Target{Name: name, Source: a})
		case commandcode.Provider:
			// The adapter records that the provider documents no quota source
			// at all. That is the observation the operator's unknown-quota
			// opt-in needs.
			//
			// Health is observed separately, by the documented model listing,
			// and only when a credential is configured: a provider nobody
			// probed stays unknown and is excluded from routing, so the
			// opt-in never carries a provider whose availability is unknown.
			a, err := commandcode.New(p, cfg.Polling.RequestTimeout)
			if err != nil {
				return nil, err
			}
			targets = append(targets, poll.Target{Name: name, Source: a})
		default:
			// A provider that names no quota surface is a provider this build
			// has no adapter for: its quota stays unknown and its health stays
			// unobserved. That is how an operator adds a provider of their
			// own. A provider that does name a quota surface and has no
			// adapter is a configuration error instead: the operator expects
			// that surface to be read, and nothing would read it.
			if p.BaseURL != "" {
				return nil, fmt.Errorf("providers.%s: no quota adapter for this provider", name)
			}
			targets = append(targets, poll.Target{Name: name, Source: generic.Adapter{Provider: name}})
		}
	}
	return targets, nil
}

// retentionBlocksStartup reports whether a failed cleanup must stop startup.
// Only a full database justifies it: the write path cannot grow, so serving
// would fail on the first observation anyway.
func retentionBlocksStartup(err error) bool { return errors.Is(err, store.ErrFull) }

// startPruner runs cleanup every interval until the returned function is called,
// and waits for a tick in flight so the caller may close the store afterwards.
// A periodic failure is logged, never fatal: a transient lock or I/O error must
// not take down a controller that is otherwise serving.
func startPruner(ctx context.Context, log *slog.Logger, st *store.Store, r config.Retention, interval time.Duration) func() {
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := prune(ctx, log, st, r); err != nil {
					log.Warn("retention cleanup failed", "error", err)
				}
			}
		}
	}()
	return func() {
		close(stop)
		wg.Wait()
	}
}

// prune applies the configured retention bounds and logs what it removed.
func prune(ctx context.Context, log *slog.Logger, st *store.Store, r config.Retention) error {
	deleted, err := st.Prune(ctx, store.Retention{
		QuotaSnapshots:   r.QuotaSnapshots,
		ProviderHealth:   r.ProviderHealth,
		UsageRecords:     r.UsageRecords,
		RoutingDecisions: r.RoutingDecisions,
		BudgetAdmissions: r.BudgetAdmissions,
	}, time.Now())
	if err != nil {
		return err
	}
	for table, n := range deleted {
		if n > 0 {
			log.Info("retention removed rows", "table", table, "rows", n)
		}
	}
	return nil
}

// The timings of the Prometheus endpoint. The header timeout is what a scrape
// has to send its request in, and the shutdown budget is what the endpoint may
// take to stop. The first has to stay below the second, or a connection that
// never sends a request makes the shutdown run out of time.
const (
	metricsReadHeaderTimeout = 2 * time.Second
	metricsShutdownTimeout   = 5 * time.Second
)

// requestTracker counts the requests that are in flight on the metrics
// endpoint.
//
// A scrape reads the persisted poll state, so the store must not be closed
// while one is running. The tracker also knows when the endpoint stops taking
// work: a handler that starts after that point is not served at all. Without
// that, a scrape could begin between the check for a running handler and the
// close of the store, and the store would close under it after all.
type requestTracker struct {
	mu      sync.Mutex
	cond    *sync.Cond
	running int
	closed  bool
}

func newRequestTracker() *requestTracker {
	t := &requestTracker{}
	t.cond = sync.NewCond(&t.mu)
	return t
}

// enter registers a request that is about to run. It reports false when the
// endpoint is already closing, and the request must then not run at all.
func (t *requestTracker) enter() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return false
	}
	t.running++
	return true
}

// leave deregisters a finished request.
func (t *requestTracker) leave() {
	t.mu.Lock()
	t.running--
	t.cond.Broadcast()
	t.mu.Unlock()
}

// close stops the tracker from taking new requests.
func (t *requestTracker) close() {
	t.mu.Lock()
	t.closed = true
	t.cond.Broadcast()
	t.mu.Unlock()
}

// wait blocks until every registered request has finished.
func (t *requestTracker) wait() {
	t.mu.Lock()
	for t.running > 0 {
		t.cond.Wait()
	}
	t.mu.Unlock()
}

// wrap counts the requests that run through the handler.
func (t *requestTracker) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !t.enter() {
			// The endpoint is closing and the connection is already gone:
			// there is nothing to serve, and nothing may read the store.
			return
		}
		defer t.leave()
		next.ServeHTTP(w, r)
	})
}

// startMetrics runs the Prometheus endpoint until the returned function is
// called.
//
// The endpoint is observability, not the service: a listener that cannot bind
// is logged and leaves the controller serving, because a busy metrics port
// must not take the router down.
//
// The returned function stops the listener and waits for it, and for the
// scrapes that are in flight, so the store is never closed under a scrape that
// is still reading from it.
func startMetrics(ctx context.Context, log *slog.Logger, addr string, handler http.Handler) func() {
	tracker := newRequestTracker()
	httpServer := &http.Server{
		Addr:    addr,
		Handler: tracker.wrap(handler),
		// A scrape sends its request as soon as it connects, so the header
		// timeout only has to cover a slow client. It also has to stay below
		// the shutdown budget: a client that connects and never sends a
		// request holds the graceful shutdown until its header timeout
		// expires, and a shutdown that waits for the whole budget is a
		// shutdown that fails.
		ReadHeaderTimeout: metricsReadHeaderTimeout,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	metricsCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-metricsCtx.Done()
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), metricsShutdownTimeout)
		defer shutdownCancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			// The graceful shutdown ran out of time, so a scrape may still be
			// running and the endpoint cannot claim that it is finished. The
			// connection is closed to tear the scrape down — that cancels the
			// request context, so a scrape that waits on the store returns —
			// and the stop below waits for the handler to be done.
			log.Error("metrics endpoint shutdown failed", "error", err)
			if cerr := httpServer.Close(); cerr != nil {
				log.Error("metrics endpoint close failed", "error", cerr)
			}
		}
		// From here on no scrape can start, so the wait below cannot be
		// overtaken by a scrape that begins afterwards.
		tracker.close()
	}()
	go func() {
		defer wg.Done()
		log.Info("metrics endpoint starting", "addr", addr)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("metrics endpoint failed", "error", err)
		}
	}()
	return func() {
		cancel()
		wg.Wait()
		// The caller closes the store right after this function returns, so a
		// scrape that is still running has to finish first.
		tracker.wait()
	}
}

// loopbackOnly reports whether an address binds the loopback interface only.
// The metrics endpoint serves without a token, so an address that reaches
// further than the machine itself is worth a warning.
func loopbackOnly(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// serve runs the HTTP server until ctx is cancelled or the listener fails. The
// caller owns signal handling (run does), so a shutdown cancels polling and
// serving through the same context.
func serve(ctx context.Context, log *slog.Logger, cfg config.Config, handler http.Handler) int {
	httpServer := &http.Server{
		Addr:              cfg.Server.Addr,
		Handler:           handler,
		ReadHeaderTimeout: cfg.Server.ReadHeaderTimeout,
		ReadTimeout:       cfg.Server.ReadTimeout,
		WriteTimeout:      cfg.Server.WriteTimeout,
		IdleTimeout:       cfg.Server.IdleTimeout,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Info("http server starting", "addr", cfg.Server.Addr)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		log.Info("shutdown signal received")
	case err := <-errCh:
		if err != nil {
			log.Error("http server failed", "error", err)
			return 1
		}
		return 0
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.Server.ShutdownTimeout)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		log.Error("graceful shutdown failed", "error", err)
		return 1
	}

	log.Info("shutdown complete")
	return 0
}

// startDiscovery builds the model discovery of the providers that declare a
// model listing and runs it beside the controller.
//
// The first refresh runs at startup and is bounded by the request timeout of
// one attempt, so a provider that does not answer costs one refresh and not
// the availability of the controller. The returned function stops the
// discovery and waits for the refreshes in flight, so no write lands on a
// closed database.
func startDiscovery(ctx context.Context, cfg config.Config, log *slog.Logger, st *store.Store) (server.DiscoveryReader, func()) {
	targets := discoveryTargets(cfg)
	if len(targets) == 0 {
		log.Info("no provider declares a model listing, discovery is idle")
		// The nil is an interface value and not a nil pointer in one: a
		// deployment without a discovery answers an empty snapshot instead
		// of calling a method on nothing.
		return nil, func() {}
	}
	service := discovery.NewService(st, log, cfg.Catalogue(), discovery.Options{
		Interval:     cfg.ModelDiscovery.Interval,
		Attempts:     cfg.ModelDiscovery.Attempts,
		StaleAfter:   cfg.ModelDiscovery.StaleAfter,
		MissingGrace: cfg.ModelDiscovery.MissingGrace,
	}, targets)
	// The listing of the last good refresh is on disk, so it is published
	// before the first refresh of this run answers: a restart does not start
	// from nothing, and a provider that is down right after the restart still
	// shows what it listed last.
	if err := service.Restore(ctx); err != nil {
		log.Error("the persisted model discovery could not be read", "error", err)
	}
	// The discovery owns a context of its own: the stop function has to end
	// it even when the process shuts down for another reason than the signal
	// that ends the parent context.
	discoveryCtx, cancelDiscovery := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		service.Run(discoveryCtx)
	}()
	log.Info("model discovery started", "providers", len(targets), "interval", cfg.ModelDiscovery.Interval)
	// The stop ends the context of the discovery and waits for it: Run
	// returns when every provider loop finished, so no write lands on a
	// closed database.
	return service, func() {
		cancelDiscovery()
		<-done
	}
}

// discoveryTargets builds one fetcher per provider that declares a model
// listing. A provider without one is never asked for a listing: it keeps its
// explicit local model entries.
func discoveryTargets(cfg config.Config) []discovery.Target {
	names := make([]string, 0, len(cfg.Providers))
	for name := range cfg.Providers {
		names = append(names, name)
	}
	sort.Strings(names)

	var targets []discovery.Target
	for _, name := range names {
		p := cfg.Providers[name]
		if !p.IsEnabled() || !p.Discovery.Enabled {
			continue
		}
		targets = append(targets, discovery.Target{
			Provider: name,
			Fetcher: &discovery.Fetcher{
				URL:     strings.TrimSuffix(p.InferenceBaseURL, "/") + p.Discovery.Path,
				Key:     p.APIKey,
				Timeout: cfg.ModelDiscovery.RequestTimeout,
			},
		})
	}
	return targets
}
