//go:build e2e

package e2e

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/gazon1/quota-router/internal/agent"
)

// scenarioLogsCarryNoSecret proves that neither the container logs nor the
// provider double's own call log carry the prompt or a credential.
func scenarioLogsCarryNoSecret(t *testing.T, ctx context.Context, run *smokeRun) {
	t.Helper()
	out, err := run.compose(t, "logs", "--no-color")
	if err != nil {
		t.Fatalf("read the logs: %v\n%s", err, out)
	}
	secrets := forbiddenSecrets
	for _, secret := range secrets {
		if strings.Contains(out, secret) {
			t.Errorf("the container logs carry %q", secret)
		}
	}
	// The double's own call log holds what it saw of every request, so
	// it has to be clean as well.
	data := run.callLog(t)
	for _, secret := range secrets {
		if strings.Contains(data, secret) {
			t.Errorf("the call log carries %q", secret)
		}
	}
}

// scenarioAccounting reads the deployment's own database and checks that it
// holds exactly the attempts the run made.
func scenarioAccounting(t *testing.T, ctx context.Context, run *smokeRun) {
	t.Helper()
	// The controller is stopped first, so the database is closed and its
	// write-ahead log is checkpointed before it is read.
	run.mustCompose(t, "stop", "quota-controller")
	// It is started again whatever the check says: a run that leaves the
	// deployment behind has to leave a deployment that serves, and the
	// next run needs a controller that answers.
	defer run.restartController(t)
	dir := t.TempDir()
	if out, err := run.compose(t, "cp", "quota-controller:"+dbPathInContainer, dir); err != nil {
		t.Fatalf("copy the database: %v\n%s", err, out)
	}
	dbPath := findFile(t, dir, "quota-router.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open the database: %v", err)
	}
	defer db.Close()

	rows, err := db.Query(`SELECT request_id, attempt, provider, model, route_source, outcome,
		error_class, decision_id, input_tokens, output_tokens FROM usage_records`)
	if err != nil {
		t.Fatalf("read the usage rows: %v", err)
	}
	defer rows.Close()
	type row struct {
		requestID, provider, model, routeSource, outcome string
		attempt                                          int
		// The failure class and the decision are absent on a row that has
		// neither, and the database stores an absent value as NULL.
		errorClass, decisionID sql.NullString
		input, output          sql.NullInt64
	}
	var all []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.requestID, &r.attempt, &r.provider, &r.model, &r.routeSource,
			&r.outcome, &r.errorClass, &r.decisionID, &r.input, &r.output); err != nil {
			t.Fatalf("scan a usage row: %v", err)
		}
		all = append(all, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read the usage rows: %v", err)
	}
	if len(all) == 0 {
		t.Fatal("the deployment stored no usage at all")
	}
	byRequest := map[string][]row{}
	for _, r := range all {
		byRequest[r.requestID] = append(byRequest[r.requestID], r)
	}
	// One report, one row: the repeated report added nothing.
	if got := len(byRequest[run.ev.controllerRouted.RequestID]); got != 1 {
		t.Errorf("the successful request has %d rows, want exactly 1", got)
	}
	for _, r := range byRequest[run.ev.controllerRouted.RequestID] {
		if r.routeSource != agent.RouteSourceController {
			t.Errorf("the successful row says route_source %q, want %q", r.routeSource, agent.RouteSourceController)
		}
		if r.decisionID.String != run.ev.controllerRouted.DecisionID {
			t.Errorf("the successful row carries decision %q, want %q", r.decisionID.String, run.ev.controllerRouted.DecisionID)
		}
		if r.outcome != agent.OutcomeSuccess {
			t.Errorf("the successful row says %q", r.outcome)
		}
		if !r.input.Valid || r.input.Int64 != 11 || !r.output.Valid || r.output.Int64 != 7 {
			t.Errorf("the successful row carries the token counts %v/%v, want 11/7", r.input, r.output)
		}
	}
	// The manual attempt is on record as a manual route without a decision.
	if got := len(byRequest[run.ev.manualRouted.RequestID]); got != 1 {
		t.Errorf("the manual request has %d rows, want exactly 1", got)
	}
	for _, r := range byRequest[run.ev.manualRouted.RequestID] {
		if r.routeSource != agent.RouteSourceManual {
			t.Errorf("the manual row says route_source %q, want %q", r.routeSource, agent.RouteSourceManual)
		}
		if r.decisionID.Valid && r.decisionID.String != "" {
			t.Errorf("the manual row carries decision %q, want none", r.decisionID.String)
		}
	}
	// The attempt of the agent inside the compose network is on record as
	// well: a report the controller accepts but does not store would leave
	// the second topology unaccounted.
	if run.ev.networkAgent.RequestID == "" {
		t.Fatal("the agent inside the compose network reported no request id")
	}
	if got := len(byRequest[run.ev.networkAgent.RequestID]); got != 1 {
		t.Errorf("the request of the agent inside the compose network has %d rows, want exactly 1", got)
	}
	for _, r := range byRequest[run.ev.networkAgent.RequestID] {
		if r.routeSource != agent.RouteSourceController {
			t.Errorf("the row of the agent inside the compose network says route_source %q, want %q", r.routeSource, agent.RouteSourceController)
		}
		if r.decisionID.String != run.ev.networkAgent.DecisionID {
			t.Errorf("the row of the agent inside the compose network carries decision %q, want %q", r.decisionID.String, run.ev.networkAgent.DecisionID)
		}
		if r.provider != run.ev.networkAgent.Provider {
			t.Errorf("the row of the agent inside the compose network names provider %q, want %q", r.provider, run.ev.networkAgent.Provider)
		}
		if r.model != run.ev.networkAgent.Alias {
			t.Errorf("the row of the agent inside the compose network names model %q, want %q", r.model, run.ev.networkAgent.Alias)
		}
		if r.outcome != agent.OutcomeSuccess {
			t.Errorf("the row of the agent inside the compose network says %q, want %q", r.outcome, agent.OutcomeSuccess)
		}
	}
	// A failed attempt is never stored as a success.
	for _, r := range all {
		if r.errorClass.Valid && r.errorClass.String != "" && r.outcome == agent.OutcomeSuccess {
			t.Errorf("the row for %q carries the failure class %q and the outcome %q", r.requestID, r.errorClass.String, r.outcome)
		}
	}
	// Every provider failure is on record with its own class: a failure
	// that was never stored, or stored as another failure, would leave the
	// accounting wrong.
	if len(run.ev.reported) == 0 {
		t.Fatal("no provider failure was reported")
	}
	for _, f := range run.ev.reported {
		rows := byRequest[f.requestID]
		if len(rows) != 1 {
			t.Errorf("the failed request %q has %d rows, want exactly 1", f.requestID, len(rows))
			continue
		}
		if !rows[0].errorClass.Valid || rows[0].errorClass.String != f.class {
			t.Errorf("the row for %q carries the failure class %q, want %q", f.requestID, rows[0].errorClass.String, f.class)
		}
		if rows[0].outcome != f.outcome {
			t.Errorf("the row for %q carries the outcome %q, want %q", f.requestID, rows[0].outcome, f.outcome)
		}
	}
	// No duplicate identity, and no prompt anywhere in the stored rows.
	var duplicates int
	if err := db.QueryRow(`SELECT COUNT(*) FROM (
		SELECT request_id, attempt FROM usage_records GROUP BY request_id, attempt HAVING COUNT(*) > 1
	)`).Scan(&duplicates); err != nil {
		t.Fatalf("count duplicates: %v", err)
	}
	if duplicates != 0 {
		t.Errorf("the database holds %d duplicate (request_id, attempt) rows", duplicates)
	}
	for _, r := range all {
		if strings.Contains(r.model, promptMarker) || strings.Contains(r.requestID, promptMarker) {
			t.Errorf("a stored row carries the prompt marker")
		}
	}
}
