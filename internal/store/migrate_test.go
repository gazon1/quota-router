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
)

// TestBrokenMigrationRollsBack is the rollback path: a migration whose second
// statement fails must leave the database exactly at the previous version, with
// no half-created table and the failing version unrecorded.
func TestBrokenMigrationRollsBack(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := Open(Config{Path: filepath.Join(dir, "test.db"), BusyTimeout: 5e9}, testLog())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	// A copy of the real migrations plus one that creates a table and then fails.
	mig := t.TempDir()
	apply(t, mig, "0001_persistence.sql", readMigration(t, "0001_persistence.sql"))
	apply(t, mig, "0002_poll_state.sql", readMigration(t, "0002_poll_state.sql"))
	apply(t, mig, "0003_usage_attempts.sql", readMigration(t, "0003_usage_attempts.sql"))
	apply(t, mig, "0004_routing_decisions.sql", readMigration(t, "0004_routing_decisions.sql"))
	apply(t, mig, "0005_provider_cooldown.sql", readMigration(t, "0005_provider_cooldown.sql"))
	apply(t, mig, "0006_session_affinity.sql", readMigration(t, "0006_session_affinity.sql"))
	apply(t, mig, "0007_poll_cycle.sql", readMigration(t, "0007_poll_cycle.sql"))
	apply(t, mig, "0008_broken.sql", `
-- +goose Up
CREATE TABLE half_applied (id INTEGER PRIMARY KEY);
INSERT INTO no_such_table (id) VALUES (1);

-- +goose Down
DROP TABLE half_applied;
`)
	provider, err := goose.NewProvider(goose.DialectSQLite3, s.db, os.DirFS(mig),
		goose.WithDisableGlobalRegistry(true))
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	if _, err := provider.Up(ctx); err == nil {
		t.Fatal("a broken migration was applied without error")
	}

	// The failed migration's first statement must have rolled back with it.
	var name string
	if err := s.db.QueryRow("SELECT name FROM sqlite_master WHERE name='half_applied'").Scan(&name); err == nil {
		t.Fatal("half_applied survived: the failed migration was not rolled back")
	}
	var applied int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM goose_db_version WHERE version_id = 8 AND is_applied = 1").Scan(&applied); err != nil {
		t.Fatalf("count versions: %v", err)
	}
	if applied != 0 {
		t.Fatal("the failed version is recorded as applied")
	}
	// The versions that already committed must still be intact and usable:
	// startup can report where it stopped.
	v, err := s.Version(ctx)
	if err != nil {
		t.Fatalf("Version: %v", err)
	}
	if v != 7 {
		t.Fatalf("version = %d after a failed migration, want 7", v)
	}
	if err := s.SaveUsageRecord(ctx, UsageRecord{Source: "test", Provider: "p", Provenance: Reported, ObservedAt: time.Now()}); err != nil {
		t.Fatalf("the database is not usable after a rolled-back migration: %v", err)
	}
}

// Upgrading from a pre-cycle-id schema must keep the observations a controller
// already persisted: migration 0007 pins each provider's newest rows to the
// initial cycle id, so the cycle readers find the legacy state instead of
// dropping it on a NULL comparison, and the next committed cycle follows it.
func TestMigration0007BackfillsLegacyPollCycles(t *testing.T) {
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
		t.Fatalf("migrate to version 7: %v", err)
	}

	// The pre-existing rows are pinned to one initial cycle, and the read picks
	// them up again instead of comparing NULL against a NULL MAX.
	for _, tc := range []struct {
		provider string
	}{
		{"minimax"}, {"vertex"},
	} {
		var cycleID int
		if err := s.db.QueryRow(
			`SELECT poll_cycle_id FROM quota_snapshots WHERE provider = ?`, tc.provider).Scan(&cycleID); err != nil {
			t.Fatalf("read backfilled cycle id for %s: %v", tc.provider, err)
		}
		if cycleID != 1 {
			t.Fatalf("cycle id of %s = %d, want the backfilled initial cycle 1", tc.provider, cycleID)
		}
		var attempt, success sql.NullString
		if err := s.db.QueryRow(
			`SELECT last_attempt_at, last_success_at FROM poll_state WHERE provider = ?`, tc.provider).Scan(&attempt, &success); err != nil {
			t.Fatalf("read backfilled poll state of %s: %v", tc.provider, err)
		}
		if !attempt.Valid || !success.Valid {
			t.Fatalf("backfilled poll state of %s is incomplete: %v/%v", tc.provider, attempt, success)
		}
	}

	cycles, err := s.PollCycles(ctx)
	if err != nil {
		t.Fatalf("PollCycles after backfill: %v", err)
	}
	minimax, ok := cycles["minimax"]
	if !ok {
		t.Fatalf("PollCycles = %v, want the backfilled legacy cycle of minimax", cycles)
	}
	if minimax.Snapshot.State != QuotaAvailable {
		t.Fatalf("cycle snapshot state = %s, want AVAILABLE for the backfilled legacy cycle", minimax.Snapshot.State)
	}
	if !minimax.AttemptAt.Equal(first) {
		t.Fatalf("cycle attempt_at = %s, want the legacy anchor %s", minimax.AttemptAt, first)
	}
	if minimax.Health.State != Healthy {
		t.Fatalf("cycle health state = %s, want HEALTHY for the backfilled legacy cycle", minimax.Health.State)
	}
	vertex, ok := cycles["vertex"]
	if !ok {
		t.Fatalf("PollCycles = %v, want the backfilled legacy cycle of vertex", cycles)
	}
	if vertex.Snapshot.State != QuotaExhausted {
		t.Fatalf("vertex cycle snapshot state = %s, want EXHAUSTED", vertex.Snapshot.State)
	}

	// A provider without legacy rows stays without a cycle until it polls, so it
	// is treated as stale rather than invented.
	if _, ok := cycles["ghost"]; ok {
		t.Fatalf("PollCycles = %v, want no cycle for a provider without legacy rows", cycles)
	}

	// The first committed cycle after the backfill continues after the initial
	// one instead of colliding with it.
	var nextCycle int
	if err := s.db.QueryRow(
		`SELECT COALESCE(MAX(poll_cycle_id), 0) + 1 FROM quota_snapshots WHERE provider = 'minimax'`).Scan(&nextCycle); err != nil {
		t.Fatalf("next cycle: %v", err)
	}
	if nextCycle != 2 {
		t.Fatalf("next cycle = %d, want 2 after the backfilled initial cycle", nextCycle)
	}
}

// TestMigrateReportsAFailureClearly asserts startup gets a real cause, not a
// bare "migration failed".
func TestMigrateReportsAFailureClearly(t *testing.T) {
	dir := t.TempDir()
	// A directory where the database file should be: SQLite cannot open it.
	bad := filepath.Join(dir, "adir")
	if err := os.Mkdir(bad, 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := Open(Config{Path: bad, BusyTimeout: 5e9}, testLog())
	if err == nil {
		s.Close()
		t.Fatal("Open succeeded on a directory")
	}
	if !errors.Is(err, ErrIO) && !errors.Is(err, ErrBusy) {
		t.Fatalf("error = %v, want a classified storage error naming the path", err)
	}
}

func readMigration(t *testing.T, name string) string {
	t.Helper()
	b, err := fs.ReadFile(migrationsFS, "migrations/"+name)
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(b)
}

func apply(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}
