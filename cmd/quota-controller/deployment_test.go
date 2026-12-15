package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gazon1/quota-router/internal/budget"
	"github.com/gazon1/quota-router/internal/settings"
	"github.com/gazon1/quota-router/internal/store"
)

// deploymentStore opens a migrated database of the controller with a decision
// and a usage event in it: the history a restore has to bring back.
func deploymentStore(t *testing.T) (string, *store.Store) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "quota-router.db")
	st, err := store.Open(store.Config{Path: path}, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	require.NoError(t, err)
	t.Cleanup(func() { st.Close() })
	require.NoError(t, st.Migrate(context.Background()))

	ctx := context.Background()
	now := time.Now().UTC()
	require.NoError(t, st.SaveRoutingDecision(ctx, store.RoutingDecisionRecord{
		DecisionID:         "dec-1",
		PolicyVersion:      "routing.v1",
		SessionID:          "sess-1",
		TaskClass:          "coding",
		SelectedAlias:      "fast",
		SelectedProvider:   "commandcode",
		SelectedDeployment: "commandcode/glyph:free",
		SelectedReasonCode: "selected_by_preference",
		SelectedReason:     "highest configured priority",
		Payload:            `{"selected_alias":"fast"}`,
		CreatedAt:          now,
	}))
	inserted, err := st.SaveUsageRecordInserted(ctx, store.UsageRecord{
		RequestID: "req-1", Attempt: 1, Provider: "commandcode", Model: "glyph:free",
		Source: "gateway", Outcome: store.OutcomeSuccess, ObservedAt: now,
	})
	require.NoError(t, err)
	require.True(t, inserted, "the usage event was stored")

	// The admission of the attempt is part of the history as well: the
	// ledger of the daily cap has to come back with the archive.
	period := budget.PeriodAt(now, time.UTC)
	admitted, err := st.Admit(ctx, budget.Admission{
		AttemptID: "attempt-1",
		Identity:  settings.Identity{Provider: "commandcode", Model: "glyph:free"},
		At:        period.Start.Add(time.Hour),
		Period:    period,
	})
	require.NoError(t, err)
	require.True(t, admitted.Admitted, "the attempt was admitted")
	return path, st
}

// deploymentSpool writes a usage spool with a pending event, a dead letter
// and an ambiguous reservation: the records a restore has to preserve.
func deploymentSpool(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "usage-outbox")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	files := map[string]string{
		"event-pending.json":     `{"request_id":"req-1","attempt":1}`,
		"dead-refused.json":      `{"reason":"refused by the controller"}`,
		"resv-ambiguous.json":    `{"request_id":"req-1","attempt":1,"state":"AMBIGUOUS"}`,
		"status.json":            `{"healthy":true}`,
		"commit-failed-abc.json": `{"request_id":"req-2","attempt":1}`,
	}
	for name, content := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	}
	return dir
}

// The backup of the deployment carries both stores, and a restore of it
// brings the decision history and the spool records back.
func TestTheDeploymentBackupRestoresBothStores(t *testing.T) {
	db, st := deploymentStore(t)
	spool := deploymentSpool(t)
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")

	var out, errOut bytes.Buffer
	code := deploymentCmd([]string{"backup-deployment",
		"--controller-db", db, "--spool", spool, "--out", archive,
		"--controller-revision", "abc1234", "--bifrost-digest", "sha256:deadbeef",
		"--config-revision", "cfg-1", "--backup-id", "backup-1"}, &out, &errOut)
	require.Equal(t, 0, code, "stderr: %s", errOut.String())
	assert.Contains(t, out.String(), "backup-1")

	// The archive is checked before it is trusted.
	out.Reset()
	errOut.Reset()
	code = deploymentCmd([]string{"verify-deployment-backup", archive}, &out, &errOut)
	require.Equal(t, 0, code, "stderr: %s", errOut.String())
	assert.Contains(t, out.String(), "sha256:deadbeef")

	// The restore writes into a new place: the live stores are never the
	// target of a restore.
	restored := filepath.Join(t.TempDir(), "staged")
	out.Reset()
	errOut.Reset()
	code = deploymentCmd([]string{"restore-deployment", "--archive", archive, "--out", restored}, &out, &errOut)
	require.Equal(t, 0, code, "stderr: %s", errOut.String())

	// The decision history is back.
	restoredStore, err := store.Open(store.Config{Path: filepath.Join(restored, "controller", "quota-router.db")}, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	require.NoError(t, err)
	defer restoredStore.Close()
	// The restored database is opened like the controller opens it: the
	// schema of a backup of an older controller is migrated forward on the
	// next start.
	require.NoError(t, restoredStore.Migrate(context.Background()))
	decisions, err := restoredStore.LatestRoutingDecisions(context.Background(), 10)
	require.NoError(t, err)
	require.Len(t, decisions, 1, "the decision history is restored")
	assert.Equal(t, "dec-1", decisions[0].DecisionID)

	ctx := context.Background()
	usage, err := restoredStore.QueryUsageRecords(ctx, store.UsageQuery{})
	require.NoError(t, err)
	require.Len(t, usage, 1, "the usage event is restored")

	// The admission history is back: the daily cap counts the attempt of the
	// archive again.
	period := budget.PeriodAt(usage[0].ObservedAt, time.UTC)
	providerCount, modelCount, err := restoredStore.Counts(ctx, "commandcode", "glyph:free", period)
	require.NoError(t, err)
	assert.Equal(t, int64(1), providerCount, "the admission of the provider scope is restored")
	assert.Equal(t, int64(1), modelCount, "the admission of the model scope is restored")

	// The usage event is back, and the delivery of it is idempotent: a
	// redelivery of the same attempt stores nothing.
	inserted, err := restoredStore.SaveUsageRecordInserted(ctx, store.UsageRecord{
		RequestID: "req-1", Attempt: 1, Provider: "commandcode", Model: "glyph:free",
		Source: "gateway", Outcome: store.OutcomeSuccess, ObservedAt: usage[0].ObservedAt,
	})
	require.NoError(t, err)
	assert.False(t, inserted, "the redelivery of the attempt stores nothing")
	usage, err = restoredStore.QueryUsageRecords(ctx, store.UsageQuery{})
	require.NoError(t, err)
	assert.Len(t, usage, 1, "the redelivery did not duplicate the event")

	// The spool records are back, the pending one and the dead letter and the
	// ambiguous reservation alike: a restore never discards a record.
	for _, name := range []string{"event-pending.json", "dead-refused.json", "resv-ambiguous.json", "commit-failed-abc.json", "status.json"} {
		content, err := os.ReadFile(filepath.Join(restored, "bifrost", "usage-outbox", name))
		require.NoError(t, err, "the record %s is restored", name)
		original, err := os.ReadFile(filepath.Join(spool, name))
		require.NoError(t, err)
		assert.Equal(t, original, content, "the record %s is restored unchanged", name)
	}

	// The live database was not touched by the restore.
	live, err := st.LatestRoutingDecisions(ctx, 10)
	require.NoError(t, err)
	assert.Len(t, live, 1, "the live database is the one the restore did not touch")
}

// An archive that is corrupt is refused, and the refusal leaves the live
// stores as they are.
func TestACorruptArchiveIsRefused(t *testing.T) {
	db, _ := deploymentStore(t)
	spool := deploymentSpool(t)
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")

	var out, errOut bytes.Buffer
	code := deploymentCmd([]string{"backup-deployment", "--controller-db", db, "--spool", spool, "--out", archive}, &out, &errOut)
	require.Equal(t, 0, code, "stderr: %s", errOut.String())

	// The archive is cut in half: it is no longer a complete archive.
	raw, err := os.ReadFile(archive)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(archive, raw[:len(raw)/2], 0o600))

	out.Reset()
	errOut.Reset()
	code = deploymentCmd([]string{"verify-deployment-backup", archive}, &out, &errOut)
	assert.Equal(t, 1, code, "a corrupt archive is refused")

	out.Reset()
	errOut.Reset()
	code = deploymentCmd([]string{"restore-deployment", "--archive", archive, "--out", filepath.Join(t.TempDir(), "staged")}, &out, &errOut)
	assert.Equal(t, 1, code, "a corrupt archive is not restored")
}

// A restore never writes over an existing directory: the only copy of a
// restore is not replaced by it.
func TestTheRestoreNeverOverwritesAnExistingDirectory(t *testing.T) {
	db, _ := deploymentStore(t)
	spool := deploymentSpool(t)
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")

	var out, errOut bytes.Buffer
	code := deploymentCmd([]string{"backup-deployment", "--controller-db", db, "--spool", spool, "--out", archive}, &out, &errOut)
	require.Equal(t, 0, code, "stderr: %s", errOut.String())

	restored := filepath.Join(t.TempDir(), "staged")
	out.Reset()
	errOut.Reset()
	code = deploymentCmd([]string{"restore-deployment", "--archive", archive, "--out", restored}, &out, &errOut)
	require.Equal(t, 0, code, "stderr: %s", errOut.String())

	before, err := os.ReadFile(filepath.Join(restored, "bifrost", "usage-outbox", "event-pending.json"))
	require.NoError(t, err)

	out.Reset()
	errOut.Reset()
	code = deploymentCmd([]string{"restore-deployment", "--archive", archive, "--out", restored}, &out, &errOut)
	assert.Equal(t, 1, code, "the second restore is refused")
	assert.Contains(t, errOut.String(), "already exists")

	after, err := os.ReadFile(filepath.Join(restored, "bifrost", "usage-outbox", "event-pending.json"))
	require.NoError(t, err)
	assert.Equal(t, before, after, "the first restore is untouched")
}

// A backup never replaces an earlier one: a recovery point that can be
// replaced by accident is not a recovery point.
func TestTheBackupNeverOverwritesAnEarlierArchive(t *testing.T) {
	db, _ := deploymentStore(t)
	spool := deploymentSpool(t)
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")

	var out, errOut bytes.Buffer
	code := deploymentCmd([]string{"backup-deployment", "--controller-db", db, "--spool", spool, "--out", archive}, &out, &errOut)
	require.Equal(t, 0, code, "stderr: %s", errOut.String())

	out.Reset()
	errOut.Reset()
	code = deploymentCmd([]string{"backup-deployment", "--controller-db", db, "--spool", spool, "--out", archive}, &out, &errOut)
	assert.Equal(t, 1, code, "the second backup is refused")
	assert.Contains(t, errOut.String(), "already exists")
}

// A listing of the spool records that cannot be read stops the backup: the
// counts of the manifest would be a guess of the file names, and an archive
// that describes its records by a guess is not a recovery point. Nothing is
// published either.
func TestTheBackupRefusesAListingOfTheSpoolRecordsItCannotRead(t *testing.T) {
	db, _ := deploymentStore(t)
	spool := deploymentSpool(t)
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
	listing := filepath.Join(t.TempDir(), "spool-records.json")
	require.NoError(t, os.WriteFile(listing, []byte("{not a listing"), 0o600))

	var out, errOut bytes.Buffer
	code := deploymentCmd([]string{"backup-deployment", "--controller-db", db, "--spool", spool,
		"--spool-records", listing, "--out", archive}, &out, &errOut)
	assert.Equal(t, 1, code, "the backup went on without the records of the spool")
	assert.Contains(t, errOut.String(), "listing of the records of the spool")
	assert.NoFileExists(t, archive, "the backup published an archive it could not describe")
}

// A backup of a deployment whose spool holds a record that cannot be read is
// refused as well: a backup that loses an undelivered event is not a
// recovery point.
func TestTheBackupRefusesASpoolRecordItCannotRead(t *testing.T) {
	db, _ := deploymentStore(t)
	spool := deploymentSpool(t)
	// A record whose name leads nowhere: the backup cannot measure it and
	// cannot copy it either.
	require.NoError(t, os.Symlink("there-is-no-such-record", filepath.Join(spool, "event-broken.json")))
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")

	var out, errOut bytes.Buffer
	code := deploymentCmd([]string{"backup-deployment", "--controller-db", db, "--spool", spool,
		"--out", archive}, &out, &errOut)
	assert.Equal(t, 1, code, "the backup went on with a record it cannot read")
	assert.Contains(t, errOut.String(), "spool record")
	assert.NoFileExists(t, archive, "the backup published an archive it could not describe")
}

// The presence of the spool of the gateway is a fact of the archive, and the
// procedure of the restore asks the binary about it. The answer is a single
// word, so the caller does not read the manifest itself: the rule about the
// presence of the spool is the rule of the code that reads the manifest.
func TestTheVerificationAnswersWhetherTheArchiveCarriesTheSpool(t *testing.T) {
	db, _ := deploymentStore(t)
	spool := deploymentSpool(t)
	archive := filepath.Join(t.TempDir(), "deployment.tar.gz")

	var out, errOut bytes.Buffer
	code := deploymentCmd([]string{"backup-deployment",
		"--controller-db", db, "--spool", spool, "--out", archive}, &out, &errOut)
	require.Equal(t, 0, code, "stderr: %s", errOut.String())

	out.Reset()
	errOut.Reset()
	code = deploymentCmd([]string{"verify-deployment-backup", "--spool-presence", archive}, &out, &errOut)
	require.Equal(t, 0, code, "stderr: %s", errOut.String())
	assert.Equal(t, "yes\n", out.String(), "the answer is one word and nothing else")

	// A deployment without a gateway has no spool: the answer says so.
	withoutGateway := filepath.Join(t.TempDir(), "deployment.tar.gz")
	out.Reset()
	errOut.Reset()
	code = deploymentCmd([]string{"backup-deployment",
		"--controller-db", db, "--out", withoutGateway}, &out, &errOut)
	require.Equal(t, 0, code, "stderr: %s", errOut.String())

	out.Reset()
	errOut.Reset()
	code = deploymentCmd([]string{"verify-deployment-backup", "--spool-presence", withoutGateway}, &out, &errOut)
	require.Equal(t, 0, code, "stderr: %s", errOut.String())
	assert.Equal(t, "no\n", out.String(), "the answer is one word and nothing else")

	// The ordinary verification still tells the operator what the archive
	// holds.
	out.Reset()
	errOut.Reset()
	code = deploymentCmd([]string{"verify-deployment-backup", archive}, &out, &errOut)
	require.Equal(t, 0, code, "stderr: %s", errOut.String())
	assert.Contains(t, out.String(), "gateway spool yes")
}
