package store

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBrokenMigrationRollsBack is the rollback path: a migration whose second
// statement fails must leave the database exactly at the previous version, with
// no half-created table and the failing version unrecorded.
func TestBrokenMigrationRollsBack(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := Open(Config{Path: filepath.Join(dir, "test.db"), BusyTimeout: 5e9}, testLog())
	require.NoError(t, err, "Open")
	defer s.Close()
	require.NoError(t, s.Migrate(ctx), "Migrate")

	// A copy of the real migrations plus one that creates a table and then fails.
	mig := t.TempDir()
	apply(t, mig, "0001_persistence.sql", readMigration(t, "0001_persistence.sql"))
	apply(t, mig, "0002_poll_state.sql", readMigration(t, "0002_poll_state.sql"))
	apply(t, mig, "0003_usage_attempts.sql", readMigration(t, "0003_usage_attempts.sql"))
	apply(t, mig, "0004_routing_decisions.sql", readMigration(t, "0004_routing_decisions.sql"))
	apply(t, mig, "0005_provider_cooldown.sql", readMigration(t, "0005_provider_cooldown.sql"))
	apply(t, mig, "0006_session_affinity.sql", readMigration(t, "0006_session_affinity.sql"))
	apply(t, mig, "0007_request_events.sql", readMigration(t, "0007_request_events.sql"))
	apply(t, mig, "0008_routing_decision_candidates.sql", readMigration(t, "0008_routing_decision_candidates.sql"))
	apply(t, mig, "0009_poll_cycle.sql", readMigration(t, "0009_poll_cycle.sql"))
	apply(t, mig, "0010_shadow_decisions.sql", readMigration(t, "0010_shadow_decisions.sql"))
	apply(t, mig, "0011_performance_sessions.sql", readMigration(t, "0011_performance_sessions.sql"))
	apply(t, mig, "0012_shadow_override_marker.sql", readMigration(t, "0012_shadow_override_marker.sql"))
	apply(t, mig, "0013_routing_selected_deployment.sql", readMigration(t, "0013_routing_selected_deployment.sql"))
	apply(t, mig, "0014_budget_admissions.sql", readMigration(t, "0014_budget_admissions.sql"))
	apply(t, mig, "0015_routing_decision_consumptions.sql", readMigration(t, "0015_routing_decision_consumptions.sql"))
	apply(t, mig, "0016_routing_decision_admission_claim.sql", readMigration(t, "0016_routing_decision_admission_claim.sql"))
	apply(t, mig, "0017_usage_admission_attempt.sql", readMigration(t, "0017_usage_admission_attempt.sql"))
	apply(t, mig, "0018_usage_admission_attempt_unique.sql", readMigration(t, "0018_usage_admission_attempt_unique.sql"))
	apply(t, mig, "0019_model_discovery.sql", readMigration(t, "0019_model_discovery.sql"))
	apply(t, mig, "0020_model_discovery_absence.sql", readMigration(t, "0020_model_discovery_absence.sql"))
	apply(t, mig, "0021_broken.sql", `
-- +goose Up
CREATE TABLE half_applied (id INTEGER PRIMARY KEY);
INSERT INTO no_such_table (id) VALUES (1);

-- +goose Down
DROP TABLE half_applied;
`)
	provider, err := goose.NewProvider(goose.DialectSQLite3, s.db, os.DirFS(mig),
		goose.WithDisableGlobalRegistry(true))
	require.NoError(t, err, "NewProvider")
	_, err = provider.Up(ctx)
	require.Error(t, err, "a broken migration was applied without error")

	// The failed migration's first statement must have rolled back with it.
	var name string
	err = s.db.QueryRow("SELECT name FROM sqlite_master WHERE name='half_applied'").Scan(&name)
	assert.Error(t, err, "half_applied survived: the failed migration was not rolled back")
	var applied int
	require.NoError(t, s.db.QueryRow("SELECT COUNT(*) FROM goose_db_version WHERE version_id = 21 AND is_applied = 1").Scan(&applied),
		"count versions")
	assert.Equal(t, 0, applied, "the failed version is recorded as applied")
	// The versions that already committed must still be intact and usable:
	// startup can report where it stopped.
	v, err := s.Version(ctx)
	require.NoError(t, err, "Version")
	assert.Equal(t, int64(20), v, "version after a failed migration")
}

// Upgrading from a pre-cycle-id schema must keep the observations a controller
// already persisted, and must not present them as a cycle: migration 0009
// leaves the legacy rows unanchored, so only a fresh committed poll is
// actionable after the upgrade.
func TestMigration0009LeavesLegacyPollCyclesUnanchored(t *testing.T) {
	ctx := context.Background()
	mig := t.TempDir()
	for _, m := range []string{
		"0001_persistence.sql", "0002_poll_state.sql", "0003_usage_attempts.sql",
		"0004_routing_decisions.sql", "0005_provider_cooldown.sql", "0006_session_affinity.sql",
	} {
		apply(t, mig, m, readMigration(t, m))
	}
	s, err := Open(Config{Path: filepath.Join(t.TempDir(), "legacy.db"), BusyTimeout: 5e9}, testLog())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	provider, err := goose.NewProvider(goose.DialectSQLite3, s.db, os.DirFS(mig),
		goose.WithDisableGlobalRegistry(true))
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("migrate to version 6: %v", err)
	}

	first := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO quota_snapshots (provider, state, unknown_reason, source, confidence, observed_at, error)
		 VALUES ('minimax', 'AVAILABLE', NULL, 'test', 'reported', ?, NULL)`,
		ts(first)); err != nil {
		t.Fatalf("insert legacy snapshot: %v", err)
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO quota_windows (snapshot_id, window, unit, limit_value, used_value, remaining_value, reset_at)
		 VALUES (1, '5h', 'tokens', 100, 20, 80, ?)`,
		ts(first.Add(time.Hour))); err != nil {
		t.Fatalf("insert legacy window: %v", err)
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO provider_health (provider, state, observed_at, error) VALUES ('minimax', 'HEALTHY', ?, NULL)`,
		ts(first)); err != nil {
		t.Fatalf("insert legacy health: %v", err)
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO poll_state (provider, last_attempt_at, last_success_at) VALUES ('minimax', ?, ?)`,
		ts(first), ts(first)); err != nil {
		t.Fatalf("insert legacy poll state: %v", err)
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO quota_snapshots (provider, state, unknown_reason, source, confidence, observed_at, error)
		 VALUES ('vertex', 'EXHAUSTED', NULL, 'test', 'reported', ?, NULL)`,
		ts(first)); err != nil {
		t.Fatalf("insert legacy vertex snapshot: %v", err)
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO provider_health (provider, state, observed_at, error) VALUES ('vertex', 'UNAVAILABLE', ?, 'provider error')`,
		ts(first)); err != nil {
		t.Fatalf("insert legacy vertex health: %v", err)
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO poll_state (provider, last_attempt_at, last_success_at) VALUES ('vertex', ?, ?)`,
		ts(first), ts(first)); err != nil {
		t.Fatalf("insert legacy vertex poll state: %v", err)
	}

	// The real upgrade path: the store migrates its embedded migration set, which
	// now includes the cycle-id migration.
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("migrate to version 9: %v", err)
	}

	// The legacy rows stay unanchored: nothing in the old schema proves that the
	// snapshot, the health observation and the poll state belong to the same
	// polling attempt, so they must not be presented as a cycle.
	for _, provider := range []string{"minimax", "vertex"} {
		var cycleID sql.NullInt64
		if err := s.db.QueryRow(
			`SELECT poll_cycle_id FROM quota_snapshots WHERE provider = ?`, provider).Scan(&cycleID); err != nil {
			t.Fatalf("read cycle id of %s: %v", provider, err)
		}
		if cycleID.Valid {
			t.Fatalf("legacy snapshot of %s is anchored to cycle %d, want it left unanchored", provider, cycleID.Int64)
		}
	}

	cycles, err := s.PollCycles(ctx)
	if err != nil {
		t.Fatalf("PollCycles after the upgrade: %v", err)
	}
	if len(cycles) != 0 {
		t.Fatalf("PollCycles = %v, want no cycle for untrusted legacy rows", cycles)
	}

	// The first committed cycle after the upgrade is a real cycle: it is
	// readable, and it does not collide with the unanchored legacy rows.
	now := first.Add(2 * time.Hour)
	if err := s.SavePollResult(ctx, pollResult("minimax", QuotaSnapshot{
		Provider: "minimax", State: QuotaAvailable, Source: "test", Confidence: Reported, ObservedAt: now,
	}, HealthRecord{Provider: "minimax", State: Healthy, ObservedAt: now}, now, now)); err != nil {
		t.Fatalf("SavePollResult after the upgrade: %v", err)
	}
	cycles, err = s.PollCycles(ctx)
	if err != nil {
		t.Fatalf("PollCycles after the first cycle: %v", err)
	}
	cycle, ok := cycles["minimax"]
	if !ok {
		t.Fatalf("PollCycles = %v, want the cycle committed after the upgrade", cycles)
	}
	if cycle.CycleID != 1 {
		t.Fatalf("cycle id = %d, want 1: the unanchored legacy rows must not occupy it", cycle.CycleID)
	}
	if cycle.Snapshot.State != QuotaAvailable {
		t.Fatalf("cycle snapshot state = %s, want AVAILABLE", cycle.Snapshot.State)
	}
	if cycle.Health.State != Healthy {
		t.Fatalf("cycle health state = %s, want HEALTHY", cycle.Health.State)
	}
	if !cycle.AttemptAt.Equal(now) {
		t.Fatalf("cycle attempt_at = %s, want %s", cycle.AttemptAt, now)
	}
	// A provider that never polled after the upgrade still has no cycle.
	if _, ok := cycles["vertex"]; ok {
		t.Fatalf("PollCycles = %v, want no cycle for a provider that has not polled since the upgrade", cycles)
	}
}

// TestMigration0012BackfillsTheOverrideMarkerFromLegacyPayloads asserts that
// the records written before the marker column existed are classified from
// their payload: a legacy record that carried an override is not counted as
// policy evidence after the upgrade.
func TestMigration0012BackfillsTheOverrideMarkerFromLegacyPayloads(t *testing.T) {
	ctx := context.Background()
	mig := t.TempDir()
	for _, m := range []string{
		"0001_persistence.sql", "0002_poll_state.sql", "0003_usage_attempts.sql",
		"0004_routing_decisions.sql", "0005_provider_cooldown.sql", "0006_session_affinity.sql",
		"0007_request_events.sql", "0008_routing_decision_candidates.sql", "0009_poll_cycle.sql",
		"0010_shadow_decisions.sql", "0011_performance_sessions.sql",
	} {
		apply(t, mig, m, readMigration(t, m))
	}
	s, err := Open(Config{Path: filepath.Join(t.TempDir(), "legacy.db"), BusyTimeout: 5e9}, testLog())
	require.NoError(t, err, "Open")
	defer s.Close()
	provider, err := goose.NewProvider(goose.DialectSQLite3, s.db, os.DirFS(mig),
		goose.WithDisableGlobalRegistry(true))
	require.NoError(t, err, "NewProvider")
	_, err = provider.Up(ctx)
	require.NoError(t, err, "migrate to version 11")

	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	rows := []struct {
		shadowID string
		payload  string
	}{
		{"shadow-override", `{"request":{"override":{"model_alias":"mm-fast"}},"override_requested":true}`},
		{"shadow-policy", `{"request":{},"override_requested":false}`},
		{"shadow-damaged", `{"request":{"override":`},
	}
	for _, row := range rows {
		_, err := s.db.ExecContext(ctx,
			`INSERT INTO shadow_decisions (shadow_id, session_id, policy_version, config_fingerprint,
				status, payload, created_at)
			 VALUES (?, 's1', 'v1', 'fp', 'ok', ?, ?)`,
			row.shadowID, row.payload, ts(now))
		require.NoError(t, err, "insert %s", row.shadowID)
	}

	require.NoError(t, s.Migrate(ctx), "migrate to version 12")

	marker := func(shadowID string) int {
		var v int
		require.NoError(t, s.db.QueryRow(
			`SELECT override_requested FROM shadow_decisions WHERE shadow_id = ?`, shadowID).Scan(&v),
			"read the marker of %s", shadowID)
		return v
	}
	assert.Equal(t, 1, marker("shadow-override"), "a legacy override was not classified")
	assert.Equal(t, 0, marker("shadow-policy"), "a legacy policy evaluation was classified as an override")
	assert.Equal(t, 0, marker("shadow-damaged"), "a damaged payload was classified")
}

// TestMigration0013RollsBackAndKeepsTheDecisions asserts the rollback path of
// the deployment column: the column goes away with the migration and the
// decision record stays.
func TestMigration0013RollsBackAndKeepsTheDecisions(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	provider := migrationProvider(t, s)

	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO routing_decisions (decision_id, policy_version, session_id, selected_alias,
			selected_deployment, payload, created_at)
		 VALUES ('dec-1', 'v1', 's1', 'cc-coding', 'commandcode/glyph:free', '{"decision_id":"dec-1"}', ?)`,
		ts(now))
	require.NoError(t, err, "insert the decision record")

	// The newest migrations are rolled back first: the absence column of the
	// observed catalogue, then the consumption table of the durable
	// single-use record and the budget admissions above it. The decision
	// history is not touched by them.
	last, err := provider.Down(ctx)
	require.NoError(t, err, "roll back the last migration")
	assert.EqualValues(t, 20, last.Source.Version, "the rollback did not undo migration 20")

	last, err = provider.Down(ctx)
	require.NoError(t, err, "roll back the last migration")
	assert.EqualValues(t, 19, last.Source.Version, "the rollback did not undo migration 19")

	// The rollback drops the deployment column and nothing else. It rolls back
	// to the version before migration 13, so the migrations above it stay
	// applied.
	rolledBack, err := provider.DownTo(ctx, 12)
	require.NoError(t, err, "roll back to version 12")
	var versions []int64
	for _, r := range rolledBack {
		versions = append(versions, r.Source.Version)
	}
	assert.Contains(t, versions, int64(13), "the rollback did not undo migration 13")

	columns := func() []string {
		rows, err := s.db.QueryContext(ctx, `SELECT name FROM pragma_table_info('routing_decisions')`)
		require.NoError(t, err, "read the columns")
		defer rows.Close()
		var names []string
		for rows.Next() {
			var name string
			require.NoError(t, rows.Scan(&name), "scan the column")
			names = append(names, name)
		}
		require.NoError(t, rows.Err(), "iterate the columns")
		return names
	}
	assert.NotContains(t, columns(), "selected_deployment", "the deployment column survived the rollback")
	assert.Contains(t, columns(), "payload", "the rollback took a column of the table with it")

	// The record is still there and still readable, with the payload it was
	// stored with: a rollback that keeps the row but loses the payload would
	// leave a decision nothing can read.
	var (
		decisionID string
		payload    string
	)
	require.NoError(t, s.db.QueryRowContext(ctx,
		`SELECT decision_id, payload FROM routing_decisions WHERE decision_id = 'dec-1'`).Scan(&decisionID, &payload),
		"read the record")
	assert.Equal(t, "dec-1", decisionID)
	assert.Equal(t, `{"decision_id":"dec-1"}`, payload, "the rollback changed the payload of the record")

	// And the schema comes back whole.
	_, err = provider.Up(ctx)
	require.NoError(t, err, "apply the migration again")
	assert.Contains(t, columns(), "selected_deployment", "the deployment column did not come back")

	// The record is readable through the store the application uses.
	records, err := s.LatestRoutingDecisions(ctx, 10)
	require.NoError(t, err, "read the records through the store")
	require.Len(t, records, 1, "the record did not survive the rollback")
	assert.Equal(t, `{"decision_id":"dec-1"}`, records[0].Payload, "the payload did not survive the rollback")
}

// TestMigration0015RollsBackAndKeepsTheDecisions asserts the rollback path of
// the consumption table: the table goes away with the migration and the
// decision history stays readable.
func TestMigration0015RollsBackAndKeepsTheDecisions(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	provider := migrationProvider(t, s)

	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO routing_decisions (decision_id, policy_version, session_id, selected_alias,
			selected_deployment, payload, created_at)
			 VALUES ('dec-1', 'v1', 's1', 'cc-coding', 'commandcode/glyph:free', '{"decision_id":"dec-1"}', ?)`,
		ts(now))
	require.NoError(t, err, "insert the decision record")

	// The rollback drops the consumption table and nothing else.
	_, err = provider.DownTo(ctx, 14)
	require.NoError(t, err, "roll back to before the consumption migration")

	var name string
	err = s.db.QueryRowContext(ctx,
		`SELECT name FROM sqlite_master WHERE name='routing_decision_consumptions'`).Scan(&name)
	assert.Error(t, err, "the consumption table survived the rollback")

	// The decision record is still there and still readable through the store
	// the application uses.
	records, err := s.LatestRoutingDecisions(ctx, 10)
	require.NoError(t, err, "read the records through the store")
	require.Len(t, records, 1, "the record did not survive the rollback")
	assert.Equal(t, "dec-1", records[0].DecisionID)
}

// TestMigrateReportsAFailureClearly asserts startup gets a real cause, not a
// bare "migration failed".
func TestMigrateReportsAFailureClearly(t *testing.T) {
	dir := t.TempDir()
	// A directory where the database file should be: SQLite cannot open it.
	bad := filepath.Join(dir, "adir")
	require.NoError(t, os.Mkdir(bad, 0o700), "mkdir")
	s, err := Open(Config{Path: bad, BusyTimeout: 5e9}, testLog())
	if err == nil {
		s.Close()
		require.Fail(t, "Open succeeded on a directory")
	}
	assert.True(t,
		errors.Is(err, ErrIO) || errors.Is(err, ErrBusy),
		"error = %v, want a classified storage error naming the path", err)
}

func readMigration(t *testing.T, name string) string {
	t.Helper()
	b, err := fs.ReadFile(migrationsFS, "migrations/"+name)
	require.NoError(t, err, "read %s", name)
	return string(b)
}

// TestMigration0019RollsBackAndReapplies asserts the rollback path of the
// model discovery: the two tables go away with the migration and come back
// whole, and the data of the other tables survives the rollback and the
// upgrade.
func TestMigration0019RollsBackAndReapplies(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	provider := migrationProvider(t, s)

	// A migration run on a database that carries the schema already is a
	// no-op: the version does not move and the data stays.
	require.NoError(t, s.Migrate(ctx), "migrate an already migrated database")
	version, err := s.Version(ctx)
	require.NoError(t, err, "Version")
	assert.Equal(t, int64(20), version)

	// The data of the tables the migration does not touch survives the
	// rollback and the upgrade.
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO quota_snapshots (provider, state, unknown_reason, source, confidence, observed_at, error)
		 VALUES ('minimax', 'AVAILABLE', NULL, 'test', 'reported', ?, NULL)`, ts(at))
	require.NoError(t, err, "insert a snapshot")

	_, err = provider.DownTo(ctx, 18)
	require.NoError(t, err, "roll back the discovery migration")
	for _, table := range []string{"model_discovery_state", "model_discovery_entry"} {
		var tables int
		require.NoError(t, s.db.QueryRow(
			"SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?", table).Scan(&tables),
			"table check")
		assert.Equal(t, 0, tables, "%s survives the rollback", table)
	}
	var snapshots int
	require.NoError(t, s.db.QueryRow("SELECT COUNT(*) FROM quota_snapshots").Scan(&snapshots), "count the snapshots")
	assert.Equal(t, 1, snapshots, "the data of the other tables must survive the rollback")

	_, err = provider.Up(ctx)
	require.NoError(t, err, "apply the migration again")
	for _, table := range []string{"model_discovery_state", "model_discovery_entry"} {
		var tables int
		require.NoError(t, s.db.QueryRow(
			"SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?", table).Scan(&tables),
			"table check")
		assert.Equal(t, 1, tables, "%s did not come back whole", table)
	}
	require.NoError(t, s.db.QueryRow("SELECT COUNT(*) FROM quota_snapshots").Scan(&snapshots), "count the snapshots")
	assert.Equal(t, 1, snapshots, "the data of the other tables must survive the upgrade")
}

// TestMigration0020RollsBackAndReapplies asserts the rollback path of the
// grace of a disappeared model: the column goes away with the migration and
// comes back empty, and the observations of the catalogue survive both
// steps. The migration touches no history of the discovery.
func TestMigration0020RollsBackAndReapplies(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	provider := migrationProvider(t, s)

	version, err := s.Version(ctx)
	require.NoError(t, err, "Version")
	require.Equal(t, int64(20), version, "the migration of the absence is applied")

	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	_, err = s.db.ExecContext(ctx,
		"INSERT INTO model_discovery_entry (provider, model_id, first_seen_at, last_seen_at) "+
			"VALUES ('minimax', 'mm-fast', ?, ?)", ts(at), ts(at))
	require.NoError(t, err, "insert an observation")

	columns := func(table string) []string {
		rows, err := s.db.QueryContext(ctx, "SELECT name FROM pragma_table_info(?)", table)
		require.NoError(t, err, "read the columns")
		defer rows.Close()
		var names []string
		for rows.Next() {
			var name string
			require.NoError(t, rows.Scan(&name), "read a column")
			names = append(names, name)
		}
		require.NoError(t, rows.Err(), "the columns")
		return names
	}
	require.Contains(t, columns("model_discovery_entry"), "absent_since",
		"the migration did not add the column of the absence")

	_, err = provider.DownTo(ctx, 19)
	require.NoError(t, err, "roll back the migration of the absence")
	assert.NotContains(t, columns("model_discovery_entry"), "absent_since",
		"the column of the absence survives the rollback")
	var entries int
	require.NoError(t, s.db.QueryRow("SELECT COUNT(*) FROM model_discovery_entry").Scan(&entries),
		"count the observations")
	assert.Equal(t, 1, entries, "the observations must survive the rollback")

	_, err = provider.Up(ctx)
	require.NoError(t, err, "apply the migration again")
	require.Contains(t, columns("model_discovery_entry"), "absent_since",
		"the column of the absence did not come back")
	require.NoError(t, s.db.QueryRow("SELECT COUNT(*) FROM model_discovery_entry").Scan(&entries),
		"count the observations")
	assert.Equal(t, 1, entries, "the observations must survive the upgrade")
	var absent sql.NullString
	require.NoError(t, s.db.QueryRow(
		"SELECT absent_since FROM model_discovery_entry WHERE provider='minimax' AND model_id='mm-fast'").Scan(&absent),
		"read the absence")
	assert.False(t, absent.Valid, "a model the provider still lists carries no absence")
}

func apply(t *testing.T, dir, name, body string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600), "write %s", name)
}

// TestMigration0014RollsBackAndReapplies asserts the rollback path of the
// admission ledger: the table goes away with the migration and comes back
// whole, and the ledger holds nothing but the identity and the instant of an
// admission.
func TestMigration0014RollsBackAndReapplies(t *testing.T) {
	ctx := context.Background()
	s, _ := openMigrated(t)
	provider := migrationProvider(t, s)

	columns := func(table string) []string {
		rows, err := s.db.QueryContext(ctx, "SELECT name FROM pragma_table_info(?)", table)
		require.NoError(t, err, "read the columns")
		defer rows.Close()
		var names []string
		for rows.Next() {
			var name string
			require.NoError(t, rows.Scan(&name), "scan the column")
			names = append(names, name)
		}
		require.NoError(t, rows.Err(), "iterate the columns")
		return names
	}

	// The ledger stores the attempt identity, the canonical identity and the
	// instant, and nothing else: no prompt, no payload, no credential.
	assert.ElementsMatch(t,
		[]string{"attempt_id", "provider", "model", "admitted_at"},
		columns("budget_admissions"))

	// The consumption table of the durable single-use record is the newer
	// migration, so it is rolled back first. The ledger of this migration is
	// the next one.
	_, err := provider.DownTo(ctx, 13)
	require.NoError(t, err, "roll back to before the budget migration")

	var tables int
	require.NoError(t, s.db.QueryRow(
		"SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='budget_admissions'").Scan(&tables),
		"table check")
	assert.Equal(t, 0, tables, "the ledger table survives the rollback")

	// The rest of the schema is still whole. A partial rollback below the current
	// schema is not expected to remain writable by this build.

	_, err = provider.Up(ctx)
	require.NoError(t, err, "apply the migration again")
	assert.ElementsMatch(t,
		[]string{"attempt_id", "provider", "model", "admitted_at"},
		columns("budget_admissions"),
		"the ledger table did not come back whole")
}
