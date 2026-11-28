package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The Prometheus endpoint is a listener of its own: it serves the exposition
// on its address, and it is stopped and joined before the controller returns,
// so the store is never closed under a scrape that is still reading from it.
func TestMetricsEndpointServesScrapesAndStopsWithTheController(t *testing.T) {
	apiAddr := freeAddr(t)
	metricsAddr := freeAddr(t)
	t.Setenv("QUOTA_ROUTER_SERVER__ADDR", apiAddr)
	t.Setenv("QUOTA_ROUTER_OBSERVABILITY__METRICS_ADDR", metricsAddr)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	go func() { done <- run(ctx, log, new(slog.LevelVar)) }()

	waitForHTTP(t, "http://"+apiAddr+"/health", 5*time.Second)
	waitForHTTP(t, "http://"+metricsAddr+"/metrics", 5*time.Second)

	resp, err := http.Get("http://" + metricsAddr + "/metrics")
	require.NoError(t, err, "scrape")
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.NoError(t, err, "read the exposition")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, string(body), "quota_router_", "the exposition carries no metrics")

	// The endpoint answers scrapes only: another path is not found and
	// another method is not allowed.
	assert.Equal(t, http.StatusNotFound, requestStatus(t, http.MethodGet, "http://"+metricsAddr+"/anything"),
		"the endpoint served something else than the exposition")
	assert.Equal(t, http.StatusMethodNotAllowed, requestStatus(t, http.MethodPost, "http://"+metricsAddr+"/metrics"),
		"the endpoint served the exposition to a method that is not a scrape")

	cancel()
	select {
	case code := <-done:
		assert.Equal(t, 0, code, "run()")
	case <-time.After(5 * time.Second):
		require.Fail(t, "run() did not exit after cancellation")
	}

	// The listener was joined, so its address is free again.
	conn, err := net.DialTimeout("tcp", metricsAddr, 200*time.Millisecond)
	if err == nil {
		conn.Close()
		require.Fail(t, "the metrics listener is still accepting connections after the shutdown")
	}
}

// The stop waits for the scrape that is in flight: the store closes right
// after it, and a scrape reads the persisted poll state.
func TestMetricsListenerWaitsForAnInFlightScrape(t *testing.T) {
	addr := freeAddr(t)
	blocked := make(chan struct{})
	release := make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(blocked)
		<-release
		w.WriteHeader(http.StatusOK)
	})
	stop := startMetrics(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), addr, handler)
	waitForTCP(t, addr, 2*time.Second)

	go func() {
		resp, err := http.Get("http://" + addr + "/metrics")
		if err == nil {
			resp.Body.Close()
		}
	}()
	select {
	case <-blocked:
	case <-time.After(2 * time.Second):
		require.Fail(t, "the scrape never reached the handler")
	}

	stopped := make(chan struct{})
	go func() { stop(); close(stopped) }()
	select {
	case <-stopped:
		require.Fail(t, "the stop returned while a scrape was in flight")
	case <-time.After(100 * time.Millisecond):
	}

	close(release)
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		require.Fail(t, "the stop did not return after the scrape finished")
	}
}

// A scrape that outlives the graceful shutdown must not see the store closed
// underneath it: the stop closes the connection, waits for the handler and
// only then lets the caller close the store.
func TestMetricsListenerKeepsTheStoreOpenUntilAHandlerFinishes(t *testing.T) {
	addr := freeAddr(t)
	blocked := make(chan struct{})
	release := make(chan struct{})
	st := &fakeStore{}
	var once sync.Once
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(blocked) })
		<-release
		// The store read is what a scrape really does, and it is the read
		// that must not happen on a closed database.
		assert.NoError(t, st.read(), "the store was closed under a running scrape")
		w.WriteHeader(http.StatusOK)
	})

	logs := &synchronizedBuffer{}
	stop := startMetrics(context.Background(), slog.New(slog.NewTextHandler(logs, nil)), addr, handler)
	waitForTCP(t, addr, 2*time.Second)

	go func() {
		resp, err := http.Get("http://" + addr + "/metrics")
		if err == nil {
			resp.Body.Close()
		}
	}()
	select {
	case <-blocked:
	case <-time.After(2 * time.Second):
		require.Fail(t, "the scrape never reached the handler")
	}

	stopped := make(chan struct{})
	go func() {
		// This mirrors run(): the store closes right after the listener stops.
		stop()
		st.close()
		close(stopped)
	}()

	// The graceful shutdown runs out of time while the handler is blocked, so
	// the stop must not have returned by then.
	select {
	case <-stopped:
		require.Fail(t, "the stop returned while a scrape was still running")
	case <-time.After(metricsShutdownTimeout + 2*time.Second):
	}
	assert.Contains(t, logs.String(), "metrics endpoint shutdown failed", "the shutdown timeout was not reported")

	close(release)
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		require.Fail(t, "the stop did not return after the handler finished")
	}
}

// requestStatus performs one request and returns the status code the
// endpoint answered with.
func requestStatus(t *testing.T, method, url string) int {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	require.NoError(t, err, "build the request")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err, "request")
	defer resp.Body.Close()
	_, err = io.Copy(io.Discard, resp.Body)
	require.NoError(t, err, "read the response")
	return resp.StatusCode
}

// fakeStore stands in for the SQLite store: a scrape reads it, and the
// controller closes it right after the metrics listener stops.
type fakeStore struct {
	mu     sync.Mutex
	closed bool
}

// read is the read a scrape does on the persisted poll state.
func (s *fakeStore) read() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("the store is closed")
	}
	return nil
}

func (s *fakeStore) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
}

// A busy metrics port must not take the router down: the listener failure is
// logged and the controller keeps serving.
func TestMetricsListenerFailureDoesNotStopTheController(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err, "listen")
	defer ln.Close()

	apiAddr := freeAddr(t)
	t.Setenv("QUOTA_ROUTER_SERVER__ADDR", apiAddr)
	t.Setenv("QUOTA_ROUTER_OBSERVABILITY__METRICS_ADDR", ln.Addr().String())

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	logs := &synchronizedBuffer{}
	log := slog.New(slog.NewTextHandler(logs, nil))
	go func() { done <- run(ctx, log, new(slog.LevelVar)) }()

	waitForHTTP(t, "http://"+apiAddr+"/health", 5*time.Second)
	cancel()
	select {
	case code := <-done:
		assert.Equal(t, 0, code, "run() with a busy metrics port")
	case <-time.After(5 * time.Second):
		require.Fail(t, "run() did not exit after cancellation")
	}

	// The failure is observable: an operator has to be able to see that the
	// endpoint is not running.
	assert.Contains(t, logs.String(), "metrics endpoint failed", "the listener failure was not logged")
}

// An empty address disables the endpoint: no listener is started, and the
// controller serves without one.
func TestDisabledMetricsListenerStartsNothing(t *testing.T) {
	// The default address is the one a listener would take. If something else
	// on this machine already owns it, the test cannot say anything.
	const defaultAddr = "127.0.0.1:9100"
	if conn, err := net.DialTimeout("tcp", defaultAddr, 100*time.Millisecond); err == nil {
		conn.Close()
		t.Skipf("%s is already in use on this machine", defaultAddr)
	}

	// An empty address in the configuration file disables the endpoint. An
	// empty environment variable would not: a variable without a value carries
	// no setting, so the default address would still apply.
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("observability:\n  metrics_addr: \"\"\n"), 0o600))
	t.Setenv("QUOTA_ROUTER_CONFIG_FILE", path)

	apiAddr := freeAddr(t)
	t.Setenv("QUOTA_ROUTER_SERVER__ADDR", apiAddr)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	go func() { done <- run(ctx, log, new(slog.LevelVar)) }()

	waitForHTTP(t, "http://"+apiAddr+"/health", 5*time.Second)
	if conn, err := net.DialTimeout("tcp", defaultAddr, 200*time.Millisecond); err == nil {
		conn.Close()
		require.Fail(t, "a metrics listener was started although the endpoint is disabled")
	}

	cancel()
	select {
	case code := <-done:
		assert.Equal(t, 0, code, "run() without the metrics endpoint")
	case <-time.After(5 * time.Second):
		require.Fail(t, "run() did not exit after cancellation")
	}
}
