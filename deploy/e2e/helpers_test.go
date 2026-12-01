//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/gazon1/quota-router/internal/agent"
	"github.com/gazon1/quota-router/internal/routing"
	"github.com/gazon1/quota-router/internal/settings"
)

// smokeHTTP is the client the scenarios' own requests use.
//
// It has a timeout of its own: a deployment that accepts the connection and
// then stalls must fail the scenario, not hold the run until the global test
// timeout. The agent client has its own timeout, but that one covers the
// route, the proxy call and the report only.
var smokeHTTP = &http.Client{Timeout: 10 * time.Second}

// assertNoSecret fails when a payload carries the prompt or a credential. The
// provider's answer comes back through the proxy, so the payload the caller
// sees is part of what the deployment must keep clean.
func assertNoSecret(t *testing.T, what string, payload []byte) {
	t.Helper()
	for _, secret := range forbiddenSecrets {
		if strings.Contains(string(payload), secret) {
			t.Errorf("%s carries %q", what, secret)
		}
	}
}

// envOr reads an environment variable or falls back to the default.
func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// hostPort is the address an endpoint is published on.
func hostPort(t *testing.T, raw string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("e2e: parse the endpoint %s: %v", raw, err)
	}
	return u.Host
}

// compose runs a compose command against the smoke deployment.
func (r *smokeRun) compose(t *testing.T, args ...string) (string, error) {
	t.Helper()
	full := []string{"compose", "-p", r.cfg.project, "-f", r.cfg.baseFile, "-f", r.cfg.overrideFile}
	cmd := exec.Command("docker", append(full, args...)...)
	cmd.Dir = r.cfg.deployDir
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// mustCompose runs a compose command and fails the test when it does not work.
func (r *smokeRun) mustCompose(t *testing.T, args ...string) {
	t.Helper()
	out, err := r.compose(t, args...)
	if err != nil {
		t.Fatalf("docker compose %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

// findFile looks for a file by name below a directory.
func findFile(t *testing.T, dir, name string) string {
	t.Helper()
	var found string
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() && info.Name() == name {
			found = path
		}
		return nil
	})
	if err != nil {
		t.Fatalf("search for %s: %v", name, err)
	}
	if found == "" {
		t.Fatalf("no %s below %s", name, dir)
	}
	return found
}

// usageDB copies the controller's database out of the container and opens it.
//
// The database is copied instead of read in place: the controller keeps
// writing while it runs, and a copy that was caught mid-write is not
// readable.
func (r *smokeRun) usageDB(t *testing.T) *sql.DB {
	t.Helper()
	dir := t.TempDir()
	if out, err := r.compose(t, "cp", "quota-controller:"+dbPathInContainer, dir); err != nil {
		t.Fatalf("copy the database: %v\n%s", err, out)
	}
	dbPath := findFile(t, dir, "quota-router.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open the database: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// usageRow is one row of the usage table as the proxy-origin scenario reads
// it: the identity of the attempt, the channel that reported it and the
// decision it carries.
type usageRow struct {
	RequestID   string
	Attempt     int
	Provider    string
	Model       string
	Source      string
	Outcome     string
	DecisionID  sql.NullString
	RouteSource sql.NullString
}

// usageRowsFor returns the rows of one request.
func (r *smokeRun) usageRowsFor(t *testing.T, requestID string) []usageRow {
	t.Helper()
	db := r.usageDB(t)
	rows, err := db.Query(`SELECT request_id, attempt, provider, model, source, outcome,
		decision_id, route_source FROM usage_records WHERE request_id = ?`, requestID)
	if err != nil {
		t.Fatalf("read the usage rows of %q: %v", requestID, err)
	}
	defer rows.Close()
	var all []usageRow
	for rows.Next() {
		var row usageRow
		if err := rows.Scan(&row.RequestID, &row.Attempt, &row.Provider, &row.Model,
			&row.Source, &row.Outcome, &row.DecisionID, &row.RouteSource); err != nil {
			t.Fatalf("scan a usage row: %v", err)
		}
		all = append(all, row)
	}
	return all
}

// proxyOriginRequestIDs lists the requests the proxy-origin channel
// reported: the rows of the requests that carried no metadata of their own
// (issue #123).
func (r *smokeRun) proxyOriginRequestIDs(t *testing.T) []string {
	t.Helper()
	db := r.usageDB(t)
	rows, err := db.Query(`SELECT request_id FROM usage_records WHERE source = ?`, "litellm.proxy")
	if err != nil {
		t.Fatalf("read the proxy-origin rows: %v", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan a usage row: %v", err)
		}
		ids = append(ids, id)
	}
	return ids
}

// waitUsageRow waits until the controller holds a usage row for the request.
//
// The proxy's callback shim posts its report in the background, so the row
// appears a moment after the call. The database is copied out of the
// container, which keeps writing while it runs: a copy that was caught
// mid-write is not readable, and is simply tried again.
func (r *smokeRun) waitUsageRow(t *testing.T, requestID string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		db := r.usageDB(t)
		var n int
		err := db.QueryRow(`SELECT COUNT(*) FROM usage_records WHERE request_id = ?`, requestID).Scan(&n)
		if err == nil && n > 0 {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("the controller stored no usage row for %q", requestID)
}

// newClient is the agent's own client, pointed at the deployed endpoints.
func (r *smokeRun) newClient(withManual bool) *agent.Client {
	c := &agent.Client{
		ControllerURL: r.cfg.controllerURL,
		ProxyURL:      r.cfg.proxyURL,
		Token:         settings.Secret(r.cfg.token),
		ProxyKey:      settings.Secret(r.cfg.proxyKey),
		// The credential the proxy checks before it stays silent for this
		// client's own attempt.
		SelfReportedSecret: settings.Secret(r.cfg.selfReportedSecret),
		HTTP:               &http.Client{Timeout: 30 * time.Second},
	}
	if withManual {
		c.Manual = agent.ManualRoute{Alias: alias, Provider: providerName}
	}
	return c
}

// routeRequest is one routing request: task metadata, never content.
func routeRequest(session string) routing.RouteRequest {
	return routing.RouteRequest{
		Version:      routing.RouteRequestVersionV1,
		SessionID:    session,
		Capabilities: &routing.RequiredCapabilities{},
		TaskClass:    routing.TaskRoutine,
	}
}

// chatBody is the call the agent makes. The prompt marker proves where the
// content went: to the proxy, and nowhere else.
func chatBody() []byte {
	return []byte(`{"model":"ignored-by-the-agent","messages":[{"role":"user","content":"` + promptMarker + `"}]}`)
}

// quotaStatus is the provider's view as the status endpoint reports it: the
// actionable quota state and the provider health behind it.
type quotaStatus struct {
	state         string
	unknownReason string
	healthState   string
	healthReason  string
}

// matches reports whether the observed status carries everything the scenario
// waits for. An empty field in the expectation is not checked.
func (s quotaStatus) matches(want quotaStatus) bool {
	return s.state == want.state &&
		(want.unknownReason == "" || s.unknownReason == want.unknownReason) &&
		(want.healthState == "" || s.healthState == want.healthState) &&
		(want.healthReason == "" || s.healthReason == want.healthReason)
}

// waitQuota waits until the controller reports the given quota state and
// provider health. The controller polls the double every couple of seconds, so
// a scenario waits for the observation instead of assuming it.
//
// The wait has a deadline, and so has every request it makes: a controller
// that stalls must fail this scenario and not hold the run until the global
// test timeout.
func (r *smokeRun) waitQuota(t *testing.T, want quotaStatus) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	last := quotaStatus{}
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithDeadline(context.Background(), deadline)
		last = r.readQuotaStatus(t, ctx)
		cancel()
		if last.matches(want) {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("the controller did not report the quota %+v (last %+v)", want, last)
}

// waitQuotaState waits until the controller reports the given quota state.
func (r *smokeRun) waitQuotaState(t *testing.T, state string) {
	t.Helper()
	r.waitQuota(t, quotaStatus{state: state})
}

// readQuotaStatus reads the provider's quota and health state from the status
// endpoint.
func (r *smokeRun) readQuotaStatus(t *testing.T, ctx context.Context) quotaStatus {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.cfg.controllerURL+"/v1/status", nil)
	if err != nil {
		return quotaStatus{}
	}
	req.Header.Set("Authorization", "Bearer "+r.cfg.token)
	resp, err := smokeHTTP.Do(req)
	if err != nil {
		return quotaStatus{}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return quotaStatus{}
	}
	var out struct {
		Providers []struct {
			Provider string `json:"provider"`
			Quota    *struct {
				State         string `json:"state"`
				UnknownReason string `json:"unknown_reason"`
			} `json:"quota"`
			Health *struct {
				State  string `json:"state"`
				Reason string `json:"reason"`
			} `json:"health"`
		} `json:"providers"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return quotaStatus{}
	}
	for _, p := range out.Providers {
		if p.Provider != providerName {
			continue
		}
		status := quotaStatus{}
		if p.Quota != nil {
			status.state = p.Quota.State
			status.unknownReason = p.Quota.UnknownReason
		}
		if p.Health != nil {
			status.healthState = p.Health.State
			status.healthReason = p.Health.Reason
		}
		return status
	}
	return quotaStatus{}
}

// decisionOnRecord reports whether the controller still holds the decision.
//
// The request carries a deadline: a controller that stalls must fail the
// scenario and not hold the run until the global test timeout.
func (r *smokeRun) decisionOnRecord(t *testing.T, ctx context.Context, id string) bool {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.cfg.controllerURL+"/v1/routing/decisions", nil)
	if err != nil {
		t.Fatalf("read the decisions: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+r.cfg.token)
	resp, err := smokeHTTP.Do(req)
	if err != nil {
		t.Fatalf("read the decisions: %v", err)
	}
	defer resp.Body.Close()
	found, err := decisionInAnswer(resp, id)
	if err != nil {
		t.Fatalf("read the decisions: %v", err)
	}
	return found
}

// decisionInAnswer reports whether the controller's answer holds the decision.
//
// An answer that does not say whether the decision is there is an error and
// not an absent decision: a controller that fails must not be read as a
// controller that forgot the decision.
func decisionInAnswer(resp *http.Response, id string) (bool, error) {
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("the controller answered %d", resp.StatusCode)
	}
	var out struct {
		Decisions []struct {
			DecisionID string `json:"decision_id"`
		} `json:"decisions"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return false, fmt.Errorf("decode the decisions: %w", err)
	}
	for _, d := range out.Decisions {
		if d.DecisionID == id {
			return true, nil
		}
	}
	return false, nil
}

// TestDecisionInAnswer proves that only a successful answer can say that a
// decision is gone: an answer of a failing controller is an error.
func TestDecisionInAnswer(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   bool
		fails  bool
	}{
		{name: "the decision is on record", status: http.StatusOK, body: `{"decisions":[{"decision_id":"d1"}]}`, want: true},
		{name: "the decision is not on record", status: http.StatusOK, body: `{"decisions":[]}`},
		{name: "the controller fails with an empty list", status: http.StatusInternalServerError, body: `{"decisions":[]}`, fails: true},
		{name: "the controller fails with an error", status: http.StatusBadGateway, body: `{"error":"bad gateway"}`, fails: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			resp := &http.Response{
				StatusCode: c.status,
				Body:       io.NopCloser(strings.NewReader(c.body)),
			}
			got, err := decisionInAnswer(resp, "d1")
			if c.fails {
				if err == nil {
					t.Fatalf("the answer %d was read as a decision that is gone", c.status)
				}
				return
			}
			if err != nil {
				t.Fatalf("the answer was rejected: %v", err)
			}
			if got != c.want {
				t.Fatalf("the answer was read as %v, want %v", got, c.want)
			}
		})
	}
}

// waitController waits until the controller answers or stops answering.
func (r *smokeRun) waitController(t *testing.T, up bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		answering := reachable(t, r.cfg.controllerAddr)
		if answering == up {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("the controller did not come %s in time", map[bool]string{true: "up", false: "down"}[up])
}

// restartController starts the stopped controller again and waits until it
// answers.
//
// It reports the failure instead of failing the test: it runs after the
// assertions of the accounting check, and a test that already failed must not
// be turned into a panic by a second failure in a deferred call.
func (r *smokeRun) restartController(t *testing.T) {
	t.Helper()
	if out, err := r.compose(t, "start", "quota-controller"); err != nil {
		t.Errorf("start the controller again: %v\n%s", err, out)
		return
	}
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if reachable(t, r.cfg.controllerAddr) {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Error("the controller did not come up again in time")
}

// proxyServes reports whether the proxy still answers a model call.
//
// The request carries a deadline: a proxy that stalls must fail the scenario
// and not hold the run until the global test timeout.
func (r *smokeRun) proxyServes(t *testing.T, ctx context.Context) bool {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.cfg.proxyURL+"/v1/chat/completions", strings.NewReader(`{"model":"`+alias+`","messages":[]}`))
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+r.cfg.proxyKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := smokeHTTP.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	return resp.StatusCode == http.StatusOK
}

// reachable reports whether a TCP connection to the address succeeds.
func reachable(t *testing.T, address string) bool {
	t.Helper()
	conn, err := net.DialTimeout("tcp", address, 2*time.Second)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// recorder stands in front of the controller and records the request bodies it
// forwards, so the test can prove what the controller was asked.
type recorder struct {
	mu        sync.Mutex
	records   [][]byte
	responses [][]byte
	server    *httptest.Server
}

func newRecorder(t *testing.T, target string) *recorder {
	t.Helper()
	r := &recorder{}
	r.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			http.Error(w, "read the request", http.StatusBadRequest)
			return
		}
		r.mu.Lock()
		r.records = append(r.records, body)
		r.mu.Unlock()
		out, err := http.NewRequestWithContext(req.Context(), req.Method, target+req.URL.RequestURI(), bytes.NewReader(body))
		if err != nil {
			http.Error(w, "build the request", http.StatusInternalServerError)
			return
		}
		for name, values := range req.Header {
			for _, v := range values {
				out.Header.Add(name, v)
			}
		}
		resp, err := smokeHTTP.Do(out)
		if err != nil {
			http.Error(w, "forward the request", http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		answer, err := io.ReadAll(resp.Body)
		if err != nil {
			http.Error(w, "read the answer", http.StatusBadGateway)
			return
		}
		r.mu.Lock()
		r.responses = append(r.responses, answer)
		r.mu.Unlock()
		for name, values := range resp.Header {
			for _, v := range values {
				w.Header().Add(name, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		w.Write(answer)
	}))
	t.Cleanup(r.server.Close)
	return r
}

func (r *recorder) bodies() [][]byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][]byte(nil), r.records...)
}

// answers returns the bodies the proxy answered with.
func (r *recorder) answers() [][]byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][]byte(nil), r.responses...)
}
