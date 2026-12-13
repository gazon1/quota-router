package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The identity of an attempt crosses the boundary between the gateway and the
// Controller as a document. The document is a contract of the repository:
// the gateway writes it and the Controller reads it, so both sides are proved
// against the same file and a change of the form on one side fails the test
// of the other side instead of reaching the deployment.
func TestTheControllerKeepsTheAttemptsOfOneRequestApart(t *testing.T) {
	srv, _ := newUsageHistoryServer(t)
	events := readUsageEventContract(t)
	require.Len(t, events, 2, "the contract must name two attempts of one request")

	// The first attempt of the request.
	w := post(t, srv, testToken, events[0])
	require.Equal(t, http.StatusAccepted, w.Code, "body: %s", w.Body.String())

	// The second attempt of the same request is a row of its own: the two
	// attempts do not overwrite each other.
	w = post(t, srv, testToken, events[1])
	require.Equal(t, http.StatusAccepted, w.Code, "body: %s", w.Body.String())

	rows := usageRowsOfOneRequest(t, srv)
	require.Len(t, rows, 2, "the two attempts of one request must be two rows")
	byAttempt := map[int]usageItem{}
	for _, row := range rows {
		byAttempt[row.Attempt] = row
	}
	first, ok := byAttempt[1]
	require.True(t, ok, "the first attempt of the request is missing")
	second, ok := byAttempt[2]
	require.True(t, ok, "the second attempt of the request is missing")
	assert.Equal(t, first.RequestID, second.RequestID, "the two attempts are of one request")
	// The identity of the admission that the Controller charged travels with
	// the row of the attempt: the charge and the observation meet in one
	// record.
	assert.Equal(t, "attempt-contract-1", first.AttemptID)
	assert.Equal(t, "attempt-contract-2", second.AttemptID)
	// The two attempts keep their own observation: the second one does not
	// replace the counts of the first one.
	require.NotNil(t, first.InputTokens)
	require.NotNil(t, second.InputTokens)
	assert.Equal(t, 11, *first.InputTokens)
	assert.Equal(t, 13, *second.InputTokens)

	// The delivery of the same attempt again is a success that writes
	// nothing: the row of the attempt stays the row of that attempt.
	w = post(t, srv, testToken, events[0])
	require.Equal(t, http.StatusAccepted, w.Code, "body: %s", w.Body.String())
	assert.Len(t, usageRowsOfOneRequest(t, srv), 2, "a repeated delivery created a row")

	// The same identity with a different content is a disagreement, not a
	// second observation: the Controller keeps the row it has and answers a
	// conflict.
	conflicting := changeAttemptID(t, events[0], "attempt-contract-other")
	w = post(t, srv, testToken, conflicting)
	require.Equal(t, http.StatusConflict, w.Code, "body: %s", w.Body.String())
	rows = usageRowsOfOneRequest(t, srv)
	require.Len(t, rows, 2, "the conflict changed the rows")
	for _, row := range rows {
		if row.Attempt == 1 {
			assert.Equal(t, "attempt-contract-1", row.AttemptID,
				"the conflict replaced the identity of the stored attempt")
		}
	}
}

// usageRowsOfOneRequest reads the rows of the request of the contract.
func usageRowsOfOneRequest(t *testing.T, srv *Server) []usageItem {
	t.Helper()
	body := decodeUsageHistory(t, getUsage(t, srv, testToken, "/v1/usage"))
	rows := []usageItem{}
	for _, item := range body.Usage {
		if item.RequestID == "req-contract-1" {
			rows = append(rows, item)
		}
	}
	return rows
}

// readUsageEventContract reads the wire form of the usage event of the
// gateway. The file is the contract between the two sides of the boundary.
func readUsageEventContract(t *testing.T) []string {
	t.Helper()
	path := contractFile(t)
	raw, err := os.ReadFile(path)
	require.NoError(t, err, "read %s", path)
	var document struct {
		Events []map[string]any `json:"events"`
	}
	require.NoError(t, json.Unmarshal(raw, &document), "parse %s", path)
	events := make([]string, 0, len(document.Events))
	for _, event := range document.Events {
		body, err := json.Marshal(event)
		require.NoError(t, err, "marshal the event of the contract")
		events = append(events, string(body))
	}
	return events
}

// changeAttemptID returns the event of the contract with another identity of
// the admission.
func changeAttemptID(t *testing.T, event string, attemptID string) string {
	t.Helper()
	var document map[string]any
	require.NoError(t, json.Unmarshal([]byte(event), &document), "parse the event of the contract")
	document["attempt_id"] = attemptID
	body, err := json.Marshal(document)
	require.NoError(t, err, "marshal the event of the contract")
	return string(body)
}

// contractFile finds the wire form of the usage event of the gateway in the
// repository.
func contractFile(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	require.NoError(t, err, "the working directory")
	for i := 0; i < 6; i++ {
		candidate := filepath.Join(dir, "deploy", "bifrost-spike", "usage-event.contract.json")
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	t.Skip("the contract of the usage event is not next to the module")
	return ""
}
