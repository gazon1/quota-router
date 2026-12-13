package quota_decision

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// The archive of a record is the evidence of a refusal, of a corrupt file
// or of an uncertain attempt. The archiving must never destroy an earlier
// archive and must never lose the only copy of a record: the tests below
// prove both.

// archiveTestRecord writes a dead letter into the spool and returns its
// name.
func archiveTestRecord(t *testing.T, dir string, payload string) string {
	t.Helper()
	name := deadFileName(eventFileName(usageEvent{RequestID: "req-1", Attempt: 1}))
	if err := os.WriteFile(filepath.Join(dir, name), []byte(payload), 0o600); err != nil {
		t.Fatalf("write the record %s: %v", name, err)
	}
	return name
}

// archiveTestPayload reads a file of the spool or of the archive. A file
// that is not there reads as an empty string.
func archiveTestPayload(path string) string {
	payload, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(payload)
}

// TestArchiveOutboxRecordKeepsTheEarlierArchive proves that a record that
// is archived twice does not land on the evidence of the first archive.
func TestArchiveOutboxRecordKeepsTheEarlierArchive(t *testing.T) {
	dir := t.TempDir()
	first := `{"reason":"first refusal","event":{"request_id":"req-1","attempt":1}}`
	second := `{"reason":"second refusal","event":{"request_id":"req-1","attempt":1}}`
	name := archiveTestRecord(t, dir, first)

	target, err := ArchiveOutboxRecord(dir, name)
	if err != nil {
		t.Fatalf("archive the first record: %v", err)
	}
	if want := filepath.Join(dir+"-archive", name); target != want {
		t.Fatalf("archive target = %q, want %q", target, want)
	}

	// The same name is archived again: the evidence of the first archive
	// must survive it.
	archiveTestRecord(t, dir, second)
	secondTarget, err := ArchiveOutboxRecord(dir, name)
	if err != nil {
		t.Fatalf("archive the second record: %v", err)
	}
	if secondTarget == target {
		t.Fatalf("the second archive reused the name of the first: %q", secondTarget)
	}
	if want := filepath.Join(dir+"-archive", name+".archived"); secondTarget != want {
		t.Fatalf("the second archive target = %q, want %q", secondTarget, want)
	}
	if got := archiveTestPayload(target); got != first {
		t.Fatalf("the first archive holds %q, want %q", got, first)
	}
	if got := archiveTestPayload(secondTarget); got != second {
		t.Fatalf("the second archive holds %q, want %q", got, second)
	}

	// A third record of the same name must not land on the archive of the
	// second one either.
	third := `{"reason":"third refusal","event":{"request_id":"req-1","attempt":1}}`
	archiveTestRecord(t, dir, third)
	thirdTarget, err := ArchiveOutboxRecord(dir, name)
	if err != nil {
		t.Fatalf("archive the third record: %v", err)
	}
	if thirdTarget == target || thirdTarget == secondTarget {
		t.Fatalf("the third archive reused the name of an earlier archive: %q", thirdTarget)
	}
	if got := archiveTestPayload(target); got != first {
		t.Fatalf("the first archive holds %q, want %q", got, first)
	}
	if got := archiveTestPayload(secondTarget); got != second {
		t.Fatalf("the second archive holds %q, want %q", got, second)
	}
	if got := archiveTestPayload(thirdTarget); got != third {
		t.Fatalf("the third archive holds %q, want %q", got, third)
	}
}

// TestArchiveOutboxRecordKeepsAnExistingName proves that an archive that is
// already there under the name of the record is not overwritten and not
// reused: the record lands under the next free name.
func TestArchiveOutboxRecordKeepsAnExistingName(t *testing.T) {
	dir := t.TempDir()
	archive := dir + "-archive"
	payload := `{"reason":"terminal refusal","event":{"request_id":"req-1","attempt":1}}`
	name := archiveTestRecord(t, dir, payload)
	if err := os.MkdirAll(archive, 0o700); err != nil {
		t.Fatalf("create the archive: %v", err)
	}
	kept := `{"reason":"the archive of an earlier operator","event":{"request_id":"req-1","attempt":1}}`
	keptName := name + ".archived"
	if err := os.WriteFile(filepath.Join(archive, keptName), []byte(kept), 0o600); err != nil {
		t.Fatalf("write the earlier archive: %v", err)
	}

	target, err := ArchiveOutboxRecord(dir, name)
	if err != nil {
		t.Fatalf("archive the record: %v", err)
	}
	if want := filepath.Join(archive, name); target != want {
		t.Fatalf("the archive target = %q, want %q", target, want)
	}
	if got := archiveTestPayload(filepath.Join(archive, keptName)); got != kept {
		t.Fatalf("the earlier archive holds %q, want %q", got, kept)
	}
	if got := archiveTestPayload(target); got != payload {
		t.Fatalf("the archive holds %q, want %q", got, payload)
	}
}

// TestArchiveOutboxRecordFailureKeepsTheRecord proves that a failure of the
// archiving never costs the only copy of a record.
func TestArchiveOutboxRecordFailureKeepsTheRecord(t *testing.T) {
	payload := `{"reason":"terminal refusal","event":{"request_id":"req-1","attempt":1}}`
	cases := []struct {
		name string
		ops  func(dir string, ops archiveOps) archiveOps
		// The copies of the record that have to be there after the failure:
		// the record in the spool and the record in the archive.
		wantSpool   bool
		wantArchive bool
	}{
		{
			name: "the archive directory cannot be created",
			ops: func(_ string, ops archiveOps) archiveOps {
				ops.mkdirAll = func(string, os.FileMode) error {
					return errors.New("no space left on device")
				}
				return ops
			},
			wantSpool: true,
		},
		{
			name: "the record cannot be moved",
			ops: func(_ string, ops archiveOps) archiveOps {
				ops.publish = func(string, string) error {
					return errors.New("the archive is read only")
				}
				return ops
			},
			wantSpool: true,
		},
		{
			name: "the archive cannot be flushed",
			ops: func(dir string, ops archiveOps) archiveOps {
				ops.syncDir = func(path string) error {
					if path == dir+"-archive" {
						return errors.New("the flush failed")
					}
					return nil
				}
				return ops
			},
			wantSpool:   true,
			wantArchive: true,
		},
		{
			name: "the spool cannot be flushed",
			ops: func(dir string, ops archiveOps) archiveOps {
				ops.syncDir = func(path string) error {
					if path == dir {
						return errors.New("the flush failed")
					}
					return nil
				}
				return ops
			},
			wantArchive: true,
		},
		{
			name: "the record cannot leave the spool",
			ops: func(_ string, ops archiveOps) archiveOps {
				ops.remove = func(string) error {
					return errors.New("the spool is read only")
				}
				return ops
			},
			wantSpool:   true,
			wantArchive: true,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			name := archiveTestRecord(t, dir, payload)
			if _, err := archiveOutboxRecord(dir, name, testCase.ops(dir, hostArchiveOps())); err == nil {
				t.Fatal("the archiving reported success")
			}
			// The record is not lost: the content is in the spool or in the
			// archive, and every copy that was made before the failure is
			// still there.
			inSpool := archiveTestPayload(filepath.Join(dir, name)) == payload
			inArchive := archiveHoldsPayload(t, dir+"-archive", payload)
			if !inSpool && !inArchive {
				t.Fatal("the record was lost")
			}
			if testCase.wantSpool && !inSpool {
				t.Fatal("the only copy of the record left the spool")
			}
			if testCase.wantArchive && !inArchive {
				t.Fatal("the archive copy of the record is gone")
			}
		})
	}
}

// TestArchiveOutboxRecordKeepsEveryEarlierArchive proves that a record that
// is archived when the archive already holds its name and its suffixed name
// lands on the next free name and changes none of the archives that are
// already there.
func TestArchiveOutboxRecordKeepsEveryEarlierArchive(t *testing.T) {
	dir := t.TempDir()
	archive := dir + "-archive"
	if err := os.MkdirAll(archive, 0o700); err != nil {
		t.Fatalf("create the archive: %v", err)
	}
	first := `{"reason":"the first refusal","event":{"request_id":"req-1","attempt":1}}`
	second := `{"reason":"the second refusal","event":{"request_id":"req-1","attempt":1}}`
	third := `{"reason":"the third refusal","event":{"request_id":"req-1","attempt":1}}`
	name := archiveTestRecord(t, dir, third)
	if err := os.WriteFile(filepath.Join(archive, name), []byte(first), 0o600); err != nil {
		t.Fatalf("write the first archive: %v", err)
	}
	if err := os.WriteFile(filepath.Join(archive, name+".archived"), []byte(second), 0o600); err != nil {
		t.Fatalf("write the second archive: %v", err)
	}

	target, err := ArchiveOutboxRecord(dir, name)
	if err != nil {
		t.Fatalf("archive the record: %v", err)
	}
	if want := filepath.Join(archive, name+".archived.2"); target != want {
		t.Fatalf("the archive target = %q, want %q", target, want)
	}
	if got := archiveTestPayload(filepath.Join(archive, name)); got != first {
		t.Fatalf("the first archive holds %q, want %q", got, first)
	}
	if got := archiveTestPayload(filepath.Join(archive, name+".archived")); got != second {
		t.Fatalf("the second archive holds %q, want %q", got, second)
	}
	if got := archiveTestPayload(target); got != third {
		t.Fatalf("the archive holds %q, want %q", got, third)
	}
}

// TestArchiveOutboxRecordKeepsTheMarkers proves that the archiving of a
// reservation leaves the markers of the attempt in the spool: the markers
// carry what happened to the attempt, and an operator reads them to decide
// what the archive means.
func TestArchiveOutboxRecordKeepsTheMarkers(t *testing.T) {
	dir := t.TempDir()
	event := usageEvent{RequestID: "req-1", Attempt: 1}
	name := reservationFileName(event)
	payload := `{"request_id":"req-1","attempt":1,"state":"uncertain"}`
	if err := os.WriteFile(filepath.Join(dir, name), []byte(payload), 0o600); err != nil {
		t.Fatalf("write the reservation: %v", err)
	}
	markers := []string{
		releasedNameOfReservation(name),
		armFailedNameOfReservation(name),
		armIntentNameOfReservation(name),
		armConfirmedNameOfReservation(name),
		commitFailedNameOfReservation(name),
	}
	for _, marker := range markers {
		if err := os.WriteFile(filepath.Join(dir, marker), []byte("marker of "+marker), 0o600); err != nil {
			t.Fatalf("write the marker %s: %v", marker, err)
		}
	}

	if _, err := ArchiveOutboxRecord(dir, name); err != nil {
		t.Fatalf("archive the reservation: %v", err)
	}
	for _, marker := range markers {
		if got := archiveTestPayload(filepath.Join(dir, marker)); got != "marker of "+marker {
			t.Fatalf("the marker %s holds %q, want it unchanged", marker, got)
		}
	}
	// The archive holds the reservation and nothing else: the markers are
	// not evidence of the reservation, they are evidence of the attempt.
	entries, err := os.ReadDir(dir + "-archive")
	if err != nil {
		t.Fatalf("read the archive: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != name {
		t.Fatalf("the archive holds %v, want only %s", entries, name)
	}
}

// TestArchiveOutboxRecordAfterAPartialFailure proves that an operator that
// runs the archiving again after a failure recovers the state: the earlier
// archive survives, the record leaves the spool and no copy of the content is
// lost.
func TestArchiveOutboxRecordAfterAPartialFailure(t *testing.T) {
	dir := t.TempDir()
	payload := `{"reason":"terminal refusal","event":{"request_id":"req-1","attempt":1}}`
	name := archiveTestRecord(t, dir, payload)

	// The record cannot leave the spool: the archive holds a copy and the
	// spool holds the record.
	ops := hostArchiveOps()
	ops.remove = func(string) error { return errors.New("the spool is read only") }
	_, err := archiveOutboxRecord(dir, name, ops)
	if err == nil {
		t.Fatal("the archiving reported success")
	}
	first := filepath.Join(dir+"-archive", name)
	if got := archiveTestPayload(filepath.Join(dir, name)); got != payload {
		t.Fatalf("the spool holds %q, want %q", got, payload)
	}
	if got := archiveTestPayload(first); got != payload {
		t.Fatalf("the archive holds %q, want %q", got, payload)
	}

	// The operator runs the archiving again: the record leaves the spool and
	// the earlier archive is still there.
	second, err := ArchiveOutboxRecord(dir, name)
	if err != nil {
		t.Fatalf("archive the record again: %v", err)
	}
	if second == first {
		t.Fatalf("the second archive reused the name of the first: %q", second)
	}
	if got := archiveTestPayload(first); got != payload {
		t.Fatalf("the first archive holds %q, want %q", got, payload)
	}
	if got := archiveTestPayload(second); got != payload {
		t.Fatalf("the second archive holds %q, want %q", got, payload)
	}
	if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
		t.Fatalf("the record is still in the spool: %v", err)
	}
}

// archiveHoldsPayload reports whether the archive holds a file with the
// given content.
func archiveHoldsPayload(t *testing.T, archive string, payload string) bool {
	t.Helper()
	entries, err := os.ReadDir(archive)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if archiveTestPayload(filepath.Join(archive, entry.Name())) == payload {
			return true
		}
	}
	return false
}

// TestArchiveOutboxRecordMovesTheRecord proves that a successful archiving
// leaves the record in the archive, takes it out of the spool and flushes
// the directories that take part in the move.
func TestArchiveOutboxRecordMovesTheRecord(t *testing.T) {
	dir := t.TempDir()
	payload := `{"reason":"terminal refusal","event":{"request_id":"req-1","attempt":1}}`
	name := archiveTestRecord(t, dir, payload)
	archive := dir + "-archive"

	var flushed []string
	ops := hostArchiveOps()
	ops.syncDir = func(path string) error {
		flushed = append(flushed, path)
		return syncDirectory(path)
	}
	target, err := archiveOutboxRecord(dir, name, ops)
	if err != nil {
		t.Fatalf("archive the record: %v", err)
	}
	if got := archiveTestPayload(target); got != payload {
		t.Fatalf("the archive holds %q, want %q", got, payload)
	}
	if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
		t.Fatalf("the record is still in the spool: %v", err)
	}
	// The parent of the archive directory is flushed when the directory is
	// created, and both directories of the move are flushed after it.
	want := []string{filepath.Dir(archive), archive, dir, archive}
	if !slices.Equal(flushed, want) {
		t.Fatalf("the flushed directories are %v, want %v", flushed, want)
	}
}
