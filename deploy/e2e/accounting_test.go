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
		error_class, decision_id, source, input_tokens, output_tokens, stream_state,
		ttft_ms, latency_ms, task_class FROM usage_records`)
	if err != nil {
		t.Fatalf("read the usage rows: %v", err)
	}
	defer rows.Close()
	type row struct {
		requestID, provider, model, outcome string
		attempt                             int
		// The failure class and the decision are absent on a row that has
		// neither, and the database stores an absent value as NULL. The
		// route source is absent on the row of the proxy's callback: the
		// proxy never sees the routing decision, so it cannot say whether
		// the route came from the controller or was a manual one.
		errorClass, decisionID, routeSource sql.NullString
		// The channel that reported the row.
		source string
		input  sql.NullInt64
		output sql.NullInt64
		// The state of the stream the attempt served. It is absent on a
		// row that had no stream.
		streamState sql.NullString
		// The time to the first token and the duration of the attempt.
		// Both are absent when the boundary did not measure them.
		ttft, latency sql.NullInt64
		// The class of work the request named. It is absent when the
		// request named none.
		taskClass sql.NullString
	}
	var all []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.requestID, &r.attempt, &r.provider, &r.model, &r.routeSource,
			&r.outcome, &r.errorClass, &r.decisionID, &r.source, &r.input, &r.output,
			&r.streamState, &r.ttft, &r.latency, &r.taskClass); err != nil {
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
		if !r.routeSource.Valid || r.routeSource.String != agent.RouteSourceController {
			t.Errorf("the successful row says route_source %q, want %q", r.routeSource.String, agent.RouteSourceController)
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
		if !r.routeSource.Valid || r.routeSource.String != agent.RouteSourceManual {
			t.Errorf("the manual row says route_source %q, want %q", r.routeSource.String, agent.RouteSourceManual)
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
		if !r.routeSource.Valid || r.routeSource.String != agent.RouteSourceController {
			t.Errorf("the row of the agent inside the compose network says route_source %q, want %q", r.routeSource.String, agent.RouteSourceController)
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
	// The row the proxy's callback shim reported is on record as a row of
	// its own: one report, one row, with the counts the provider
	// reported and the decision the request carried.
	callbackRows := byRequest[callbackRequestID]
	if len(callbackRows) != 1 {
		t.Errorf("the request of the proxy callback has %d rows, want exactly 1", len(callbackRows))
	}
	for _, r := range callbackRows {
		if r.source != "litellm.callback" {
			t.Errorf("the row of the proxy callback says source %q, want %q", r.source, "litellm.callback")
		}
		if r.outcome != agent.OutcomeSuccess {
			t.Errorf("the row of the proxy callback says outcome %q, want %q", r.outcome, agent.OutcomeSuccess)
		}
		if r.decisionID.String != callbackDecisionID {
			t.Errorf("the row of the proxy callback carries decision %q, want %q", r.decisionID.String, callbackDecisionID)
		}
		if r.provider != providerName {
			t.Errorf("the row of the proxy callback names provider %q, want %q", r.provider, providerName)
		}
		if r.model != alias {
			t.Errorf("the row of the proxy callback names model %q, want %q", r.model, alias)
		}
		if !r.input.Valid || r.input.Int64 != 11 || !r.output.Valid || r.output.Int64 != 7 {
			t.Errorf("the row of the proxy callback carries the token counts %v/%v, want 11/7", r.input, r.output)
		}
		// A whole answer has no first token: the proxy reports the end of
		// the attempt as its completion time, so a time to the first token
		// here would be the request duration under the wrong name.
		if r.ttft.Valid {
			t.Errorf("the row of the proxy callback carries the time to the first token %v, want none", r.ttft)
		}
		// The class of work the request named is on record: the shim
		// forwards a known one and leaves an unknown one out.
		if !r.taskClass.Valid || r.taskClass.String != "routine" {
			t.Errorf("the row of the proxy callback carries the task class %v, want %q", r.taskClass, "routine")
		}
	}
	// The interrupted stream is on record as a partial stream: the caller
	// got part of the answer, and the row must say that instead of
	// calling it a failure before the first token.
	interruptedRows := byRequest[interruptedRequestID]
	if len(interruptedRows) != 1 {
		t.Errorf("the interrupted stream has %d rows, want exactly 1", len(interruptedRows))
	}
	for _, r := range interruptedRows {
		if r.source != "litellm.callback" {
			t.Errorf("the row of the interrupted stream says source %q, want %q", r.source, "litellm.callback")
		}
		if r.outcome != agent.OutcomePartialStream {
			t.Errorf("the row of the interrupted stream says outcome %q, want %q", r.outcome, agent.OutcomePartialStream)
		}
		if !r.streamState.Valid || r.streamState.String != agent.StreamInterrupted {
			t.Errorf("the row of the interrupted stream says stream_state %q, want %q", r.streamState.String, agent.StreamInterrupted)
		}
		// The connection broke while the proxy read the answer, so the
		// row names the failure it was: a broken network.
		if !r.errorClass.Valid || r.errorClass.String != "network" {
			t.Errorf("the row of the interrupted stream says error_class %q, want %q", r.errorClass.String, "network")
		}
		// The stream delivered a chunk, so the time to its first token
		// was measured - and it is shorter than the attempt itself,
		// which is what tells it apart from a mislabelled duration.
		if !r.ttft.Valid || !r.latency.Valid {
			t.Errorf("the row of the interrupted stream carries the timings %v/%v, want both", r.ttft, r.latency)
		} else if r.ttft.Int64 >= r.latency.Int64 {
			t.Errorf("the row of the interrupted stream says the first token came at %v of an attempt of %v", r.ttft.Int64, r.latency.Int64)
		}
	}
	// The attempt the caller walked away from is on record as a
	// cancellation, and it carries no counts: a cancelled stream has no
	// usage object.
	cancelledRows := byRequest[cancelledRequestID]
	if len(cancelledRows) != 1 {
		t.Errorf("the cancelled attempt has %d rows, want exactly 1", len(cancelledRows))
	}
	for _, r := range cancelledRows {
		if r.source != "litellm.callback" {
			t.Errorf("the row of the cancelled attempt says source %q, want %q", r.source, "litellm.callback")
		}
		if r.outcome != agent.OutcomeCancelled {
			t.Errorf("the row of the cancelled attempt says outcome %q, want %q", r.outcome, agent.OutcomeCancelled)
		}
		if r.input.Valid || r.output.Valid {
			t.Errorf("the row of the cancelled attempt carries the token counts %v/%v, want none", r.input, r.output)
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
