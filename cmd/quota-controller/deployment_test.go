package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gazon1/quota-router/internal/budget"
	"github.com/gazon1/quota-router/internal/deploymentbackup"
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

// The shell of the restore asks the binary, and the binary reads the rule
// from the one place that has it: the effective presence of the spool of the
// gateway is decided in exactly one place in Go. The two answers are
// compared here over the fixtures of the archive, so that they cannot drift
// apart (issue #265).
func TestTheAnswerOfTheShellAndTheAnswerOfTheManifestAreTheSame(t *testing.T) {
	db, _ := deploymentStore(t)
	spool := deploymentSpool(t)
	empty := filepath.Join(t.TempDir(), "usage-outbox")
	require.NoError(t, os.MkdirAll(empty, 0o700))

	cases := []struct {
		name     string
		spoolDir string
		want     bool
	}{
		{name: "a deployment with a gateway", spoolDir: spool, want: true},
		{name: "a deployment without a gateway", want: false},
		{name: "a deployment with an empty spool", spoolDir: empty, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
			args := []string{"backup-deployment", "--controller-db", db, "--out", archive}
			if tc.spoolDir != "" {
				args = append(args, "--spool", tc.spoolDir)
			}
			var out, errOut bytes.Buffer
			code := deploymentCmd(args, &out, &errOut)
			require.Equal(t, 0, code, "stderr: %s", errOut.String())

			manifest, err := deploymentbackup.Verify(archive)
			require.NoError(t, err)
			assert.Equal(t, tc.want, manifest.HasSpool(), "the manifest and the answer of the shell disagree")

			out.Reset()
			errOut.Reset()
			code = deploymentCmd([]string{"verify-deployment-backup", "--spool-presence", archive}, &out, &errOut)
			require.Equal(t, 0, code, "stderr: %s", errOut.String())
			want := "no\n"
			if tc.want {
				want = "yes\n"
			}
			assert.Equal(t, want, out.String(), "the answer of the shell and the answer of the manifest differ")
		})
	}
}

// An archive that the build cannot read is refused with a message that
// names the reason: the shell of the restore asks the binary, and the
// refusal of the binary is the refusal of the shell (issue #265).
func TestAnArchiveOfAnOlderControllerIsRefusedWithItsReason(t *testing.T) {
	db := []byte("the database")
	sum := sha256.Sum256(db)
	files := []deploymentbackup.FileEntry{{
		Path:   deploymentbackup.ControllerPath,
		Size:   int64(len(db)),
		SHA256: hex.EncodeToString(sum[:]),
	}}
	old := &deploymentbackup.Manifest{
		BackupID:   "backup-1",
		CreatedAt:  "2026-12-16T00:00:00Z",
		Controller: deploymentbackup.ControllerInfo{Revision: "r", SchemaVersion: 1},
		Files:      files,
	}
	noVersion := *old
	present := true
	withPresence := noVersion
	withPresence.SpoolPresent = &present
	versionedWithoutPresence := noVersion
	versionedWithoutPresence.ManifestVersion = deploymentbackup.CurrentManifestVersion

	cases := []struct {
		name     string
		manifest *deploymentbackup.Manifest
		reason   string
	}{
		{name: "an archive of the old format", manifest: old, reason: "carries no version"},
		{name: "an archive without a version", manifest: &withPresence, reason: "carries no version"},
		{name: "an archive without the presence of the spool", manifest: &versionedWithoutPresence, reason: "gateway"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.manifest)
			require.NoError(t, err)
			archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
			deploymentArchiveWithManifest(t, archive, string(raw),
				map[string][]byte{deploymentbackup.ControllerPath: db})

			var out, errOut bytes.Buffer
			code := deploymentCmd([]string{"verify-deployment-backup", "--spool-presence", archive}, &out, &errOut)
			assert.Equal(t, 1, code, "the archive of an older controller is read")
			assert.Contains(t, errOut.String(), tc.reason, "the refusal does not name the reason")
			assert.Empty(t, out.String(), "the refusal answers the question of the shell")
		})
	}
}

// deploymentArchiveWithManifest writes an archive whose manifest is the given
// text and whose files are the given ones. The fixtures of the version of the
// manifest are archives of an older controller, and the code of this build
// cannot write them.
func deploymentArchiveWithManifest(t *testing.T, path, manifest string, files map[string][]byte) {
	t.Helper()
	out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	require.NoError(t, err)
	defer out.Close()
	gz := gzip.NewWriter(out)
	tw := tar.NewWriter(gz)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: deploymentbackup.ManifestName, Mode: 0o600, Size: int64(len(manifest))}))
	_, err = tw.Write([]byte(manifest))
	require.NoError(t, err)
	for name, body := range files {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(body))}))
		_, err = tw.Write(body)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
}

// The answer of the controller is refused for every manifest it cannot read
// in one way only.
//
// The shell of the restore asks the binary whether the archive carries the
// spool of the gateway, and it goes on with the answer. An answer that was
// given for a manifest the binary refuses would let the procedure publish a
// restore of an archive it does not understand, so the answer is refused
// together with the archive, and the reason of the refusal is named
// (issue #265).
func TestTheAnswerAboutTheSpoolIsRefusedForEveryManifestTheControllerCannotRead(t *testing.T) {
	db := []byte("the database")
	sum := sha256.Sum256(db)
	controller := deploymentbackup.FileEntry{
		Path:   deploymentbackup.ControllerPath,
		Size:   int64(len(db)),
		SHA256: hex.EncodeToString(sum[:]),
	}
	record := []byte(`{"request_id":"req-1"}`)
	recordSum := sha256.Sum256(record)
	spool := deploymentbackup.FileEntry{
		Path:   deploymentbackup.SpoolPath + "/event-1.json",
		Size:   int64(len(record)),
		SHA256: hex.EncodeToString(recordSum[:]),
	}
	entry := func(e deploymentbackup.FileEntry) string {
		raw, err := json.Marshal(e)
		require.NoError(t, err)
		return string(raw)
	}
	// The head of a manifest of the version of this build: the fields every
	// manifest of this version has to name, apart from the presence of the
	// spool, which is the field every case of the table below is about.
	head := `{"manifest_version":2,"backup_id":"backup-1","created_at":"2026-12-16T00:00:00Z",` +
		`"controller":{"revision":"r","schema_version":1},"files":[`
	onlyTheDatabase := map[string][]byte{deploymentbackup.ControllerPath: db}
	withTheSpool := map[string][]byte{
		deploymentbackup.ControllerPath: db,
		spool.Path:                      record,
	}

	cases := []struct {
		name     string
		manifest string
		files    map[string][]byte
		reason   string
	}{
		{
			name:     "a manifest that is not a document",
			manifest: `{"manifest_version": 2,`,
			files:    onlyTheDatabase,
			reason:   "not valid JSON",
		},
		{
			name:     "a manifest without a version",
			manifest: `{"backup_id":"backup-1","created_at":"2026-12-16T00:00:00Z","controller":{"revision":"r","schema_version":1},"files":[` + entry(controller) + `],"spool_present":false}`,
			files:    onlyTheDatabase,
			reason:   "carries no version",
		},
		{
			name:     "a manifest without the presence of the spool",
			manifest: head + entry(controller) + `]}`,
			files:    onlyTheDatabase,
			reason:   "does not say whether the deployment had a gateway",
		},
		{
			name:     "a manifest whose presence of the spool is not a yes or a no",
			manifest: head + entry(controller) + `],"spool_present":"yes"}`,
			files:    onlyTheDatabase,
			reason:   "unreadable",
		},
		{
			name:     "a manifest that says there is no spool and names one",
			manifest: head + entry(controller) + `,` + entry(spool) + `],"spool_present":false}`,
			files:    withTheSpool,
			reason:   "had no gateway",
		},
		{
			name:     "a manifest that carries the presence of the spool twice",
			manifest: head + entry(controller) + `],"spool_present":false,"spool_present":true}`,
			files:    onlyTheDatabase,
			reason:   "ambiguous",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			archive := filepath.Join(t.TempDir(), "deployment.tar.gz")
			deploymentArchiveWithManifest(t, archive, tc.manifest, tc.files)

			var out, errOut bytes.Buffer
			code := deploymentCmd([]string{"verify-deployment-backup", "--spool-presence", archive}, &out, &errOut)
			assert.Equal(t, 1, code, "the manifest was read: %s", errOut.String())
			assert.Empty(t, out.String(), "the refusal answers the question of the shell")
			assert.Contains(t, errOut.String(), tc.reason, "the refusal does not name the reason")
		})
	}
}
