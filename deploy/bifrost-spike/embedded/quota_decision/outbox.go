package quota_decision

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// usageEvent is the usage event of one provider attempt.
//
// The event is typed: the identity of the event (the request id and the
// attempt) is read from the fields of the struct and never guessed from a
// generic map. A map made the identity depend on the numeric type of the
// field, so an attempt that was written as an integer was read as a float
// and every attempt of a request landed in the same file of the spool.
type usageEvent struct {
	RequestID string `json:"request_id"`
	Attempt   int    `json:"attempt"`
	// AttemptID is the identity of the attempt the Controller charged
	// against the daily request budget of the account. The Controller
	// matches the usage of the attempt with the charge, so the identity
	// travels with the event from the reservation to the delivery. It is
	// the same identity on every stage of the attempt, and an event that
	// carries another one is never committed: the Controller would
	// attribute the observation to an attempt nobody charged.
	AttemptID   string `json:"attempt_id,omitempty"`
	Provider    string `json:"provider"`
	Model       string `json:"model"`
	RouteSource string `json:"route_source"`
	Source      string `json:"source"`
	DecisionID  string `json:"decision_id"`
	LatencyMS   int64  `json:"latency_ms"`
	// The token counts and their provenance are present only when the
	// provider reported them: a missing count is not a zero.
	InputTokens      *int   `json:"input_tokens,omitempty"`
	InputProvenance  string `json:"input_provenance,omitempty"`
	OutputTokens     *int   `json:"output_tokens,omitempty"`
	OutputProvenance string `json:"output_provenance,omitempty"`
	Outcome          string `json:"outcome"`
	StreamState      string `json:"stream_state"`
	ErrorClass       string `json:"error_class,omitempty"`
}

// usageReservation is the durable record of an attempt that has not ended
// yet.
//
// The reservation is written before the dispatch of the attempt, so a
// gateway that dies between the dispatch and the report still leaves a trace
// of the attempt on the disk. A reservation that survives a crash is an
// attempt whose outcome is unknown: it is reported as ambiguous, and the
// provider is never called again for it.
type usageReservation struct {
	RequestID string `json:"request_id"`
	Attempt   int    `json:"attempt"`
	// AttemptID is the identity of the attempt the Controller charged
	// against the daily request budget of the account. A reservation that
	// survives a crash becomes an ambiguous event, and the charge of the
	// attempt is matched with the event, so the identity travels with it.
	AttemptID  string `json:"attempt_id,omitempty"`
	DecisionID string `json:"decision_id"`
	Provider   string `json:"provider"`
	Model      string `json:"model"`
	At         string `json:"reserved_at"`
	// State says whether the attempt may have reached a provider.
	//
	// A reservation is written before the admission of the attempt, so a
	// spool that cannot hold it refuses the request before any provider is
	// called. The reservation is armed when the attempt is about to reach a
	// provider, and only an armed reservation can become an ambiguous event
	// after a crash: a reservation that was never armed belongs to an attempt
	// that never reached a provider, and the recovery drops it instead of
	// reporting an attempt that did not happen.
	//
	// A reservation without a state comes from a gateway that did not know
	// about the arming. It is treated as armed, because such an attempt may
	// have reached the provider.
	State string `json:"state,omitempty"`
}

const (
	// reservationStateReserved is the state of a reservation whose attempt
	// has not reached a provider yet.
	reservationStateReserved = "reserved"
	// reservationStateArmed is the state of a reservation whose armed content
	// was written. It is not sufficient for recovery: the separate
	// arm-confirmed marker must also be present.
	reservationStateArmed = "armed"
	// reservationStateUncertain is the state of a reservation whose arming
	// transition could not be made durable. The attempt was not dispatched,
	// but the file system could have kept the armed content. Recovery keeps
	// this state visible instead of reporting an ambiguous attempt.
	reservationStateUncertain = "uncertain"
)

// releasedMarker is the marker of a released reservation. It names the
// reservation it releases, so a marker of an earlier attempt of the same
// identity never releases a later one.
type releasedMarker struct {
	ReservedAt string `json:"reserved_at"`
	ReleasedAt string `json:"released_at"`
}

// armFailedMarker records that an arming transition returned an error. It
// names the reservation it belongs to, so a marker of an earlier attempt
// never changes the meaning of a later one.
type armFailedMarker struct {
	ReservedAt string `json:"reserved_at"`
	FailedAt   string `json:"failed_at"`
}

// armIntentMarker is written durably before the reservation becomes armed.
// While it exists, recovery cannot treat the reservation as a dispatched
// attempt, even when the armed content survived a failed transition.
type armIntentMarker struct {
	ReservedAt string `json:"reserved_at"`
	StartedAt  string `json:"started_at"`
}

// armConfirmedMarker is the durable fact that arming completed and the
// provider may have been called. It is written after the intent veto is gone.
type armConfirmedMarker struct {
	ReservedAt  string `json:"reserved_at"`
	ConfirmedAt string `json:"confirmed_at"`
}

// commitFailedMarker says that the terminal event did not become a durable
// pending record. Recovery must keep the reservation uncertain and must not
// deliver a visible event left by the failed commit.
type commitFailedMarker struct {
	ReservedAt string `json:"reserved_at"`
	FailedAt   string `json:"failed_at"`
}

// usageOutbox is the durable spool of the usage events of the gateway.
//
// An event is written to the spool before it is delivered, so a gateway that
// dies between the attempt and the delivery does not lose the event, and a
// Controller that is down when the attempt ends does not turn the event into
// a loss. The spool is a directory with one file per event: the file is
// written under a temporary name, flushed, renamed and the directory is
// flushed, so a crash leaves either the whole event or nothing, never half
// of one.
//
// The spool is bounded. The bound is on the number of the records and on
// their total size, and it is enforced before a record is written: a spool
// that is full refuses the record and says so, so the loss is visible
// instead of silent. The bound counts every record the spool keeps: the
// pending events, the reservations, the dead letters and the quarantined
// files. The Controller stays the only owner of the quota truth; the spool
// only carries the events to it.
//
// The spool has four states for a record:
//   - reserved: the attempt was dispatched (or is about to be) and the
//     spool holds the promise of its report;
//   - pending: the event waits for the delivery;
//   - delivered: the Controller acknowledged it, or it already holds it, and
//     the file is gone;
//   - dead-letter: the Controller refused the event for good. The file stays
//     on disk with the reason of the refusal, so the loss is visible and the
//     event is not destroyed.
//
// A file that cannot be read is quarantined: it is renamed, never deleted,
// and it keeps the spool unhealthy until an operator looks at it. The loss
// stays visible across the restart of the gateway.
type usageOutbox struct {
	dir       string
	maxEvents int
	maxBytes  int64
	fs        outboxFS

	mu             sync.Mutex
	pending        map[string]*outboxEntry
	dead           map[string]*outboxEntry
	corrupt        map[string]*outboxEntry
	reservations   map[string]*outboxEntry
	bytes          int64
	delivered      int
	storageErrors  int
	recoveryErrors int
	// publishMu serializes the publication of the state of the spool. The
	// publication is a sequence of file operations: the state is read, the
	// state file is written, the marker is withdrawn and the metrics are
	// written. Two publications that run at the same time write two states
	// that do not belong to the same moment, and the one that finishes last
	// wins: a publication that carries an older state overwrites the newer
	// one and the newer evidence is lost.
	//
	// The lock of the spool is not the lock of the publication: the lock of
	// the spool is held while the state is read, and the files are written
	// without it, so a slow disk does not stop the spool from serving.
	publishMu sync.Mutex
	// publishedRefused is the count of the refusals that the last successful
	// publication carried. A refusal that is not in it yet is a refusal the
	// operator does not see, and it has to be published.
	publishedRefused int
	// refused is the number of the records the spool refused to write
	// because a bound was reached. The count is never reset by a later
	// success: a spool that was full once is a fact the operator has to see.
	refused int
	// refusedReason is the stable code of the bound that refused the last
	// record: "max_events" or "max_bytes".
	refusedReason string
	lastError     string
	lastDelivery  time.Time
}

// outboxStatus is the aggregated state of the spool. It is the evidence the
// health check of the container and the operator read: the backlog, the dead
// letters, the quarantined files, the errors of the file system and the
// moment of the last successful delivery.
type outboxStatus struct {
	// Healthy is the readiness of the usage path: nothing waits for the
	// delivery, nothing was refused for good, nothing was lost and the file
	// system of the spool works. The liveness of the gateway is a different
	// question, and the health check of the gateway itself answers it.
	Healthy bool `json:"healthy"`
	// Pending is the number of the events that wait for the delivery.
	Pending int `json:"pending"`
	// Delivered is the number of the events the Controller accepted (or
	// already holds) since the gateway started.
	Delivered int `json:"delivered"`
	// DeadLetter is the number of the events the Controller refused for good.
	// They are kept on the disk, and they need an operator.
	DeadLetter int `json:"dead_letter"`
	// Corrupt is the number of the files the spool could not read. They are
	// kept on the disk under a name that says so, and they need an operator.
	// The count survives the restart of the gateway: a lost event that
	// becomes invisible is a lost event nobody looks at.
	Corrupt int `json:"corrupt"`
	// Reservations is the number of the attempts that were reserved and did
	// not end yet.
	Reservations int `json:"reservations"`
	// Uncertain is the number of reservations whose arming result could not
	// be established. They are not usage events: no provider was called, and
	// an operator has to resolve them.
	Uncertain int `json:"uncertain"`
	// Bytes is the total size of the records the spool keeps.
	Bytes int64 `json:"bytes"`
	// StorageErrors is the number of the errors of the file system of the
	// spool since the gateway started. A spool that cannot write or cannot
	// remove is not a spool that works, and the count is never reset by a
	// later success: the operator has to look at it.
	StorageErrors int `json:"storage_errors"`
	// RecoveryErrors is the number of the operations of the recovery that did
	// not finish. A spool that could not clean up after itself is not a spool
	// that works, and it is not healthy until it is.
	RecoveryErrors int `json:"recovery_errors"`
	// LastError is the last error of the spool. It is empty when the last
	// cycle of the spool was clean.
	LastError string `json:"last_error"`
	// LastDelivery is the moment of the last delivery the Controller
	// accepted.
	LastDelivery string `json:"last_delivery_at"`
	// UpdatedAt is the moment the state was written. A health check that
	// reads an old state reads a state of a gateway that stopped reporting.
	UpdatedAt string `json:"updated_at"`
	// UpdatedAtUnix is the same moment in seconds, so a shell can compare it
	// with the clock of the host without parsing a date.
	UpdatedAtUnix int64 `json:"updated_at_unix"`
	// DeadReasons are the reasons of the refusals of the Controller. They
	// survive the restart of the gateway: they are stored with the event.
	DeadReasons []string `json:"dead_letter_reasons"`
	// Refused is the number of the records the spool refused to write
	// because a bound was reached. A record that was refused is a usage event
	// that was not recorded, so the count is never reset by a later success:
	// the operator has to look at it.
	Refused int `json:"refused"`
	// RefusedReason is the stable code of the bound that refused the last
	// record: "max_events" or "max_bytes". The code is a code and not a
	// message, so a monitoring can alert on it without parsing a text.
	RefusedReason string `json:"refused_reason"`
	// Reason is the stable code of the state of the spool: "ok",
	// "max_events", "max_bytes", "refused", "backlog", "dead_letter",
	// "corrupt", "uncertain", "storage_error", "recovery_error" or
	// "delivery_error". It is the code of the state the spool is in, and not
	// the message of the last error: a monitoring alerts on the code.
	//
	// The codes of the bounds ("max_events" and "max_bytes") are the codes
	// of a spool that refused a record: a usage event that was not recorded
	// is a loss, and the code of the bound that refused it is what the
	// operator has to see.
	Reason string `json:"reason"`
}

// The stable codes of the state of the spool and of the bounds that refused
// a record.
//
// The codes are the contract of the status file: an alert names them and
// does not parse a message. A message changes with the wording of the code
// that produced it, a code does not.
const (
	// reasonOK is the code of a spool that holds nothing that needs an
	// operator.
	reasonOK = "ok"
	// reasonBacklog is the code of a spool that holds events that wait for
	// the delivery.
	reasonBacklog = "backlog"
	// reasonDeadLetter is the code of a spool that holds events the
	// Controller refused for good.
	reasonDeadLetter = "dead_letter"
	// reasonCorrupt is the code of a spool that holds files it could not
	// read.
	reasonCorrupt = "corrupt"
	// reasonUncertain is the code of a spool that holds reservations whose
	// outcome could not be established.
	reasonUncertain = "uncertain"
	// reasonStorageError is the code of a spool whose file system failed.
	reasonStorageError = "storage_error"
	// reasonRecoveryError is the code of a spool whose recovery did not
	// finish.
	reasonRecoveryError = "recovery_error"
	// reasonDeliveryError is the code of a spool whose last cycle failed.
	reasonDeliveryError = "delivery_error"
	// reasonRefused is the code of a spool that refused a record and does not
	// name the bound that refused it. The bound is known in every normal
	// case, so the code is the fallback of a damaged state.
	reasonRefused = "refused"
	// reasonMaxEvents is the code of the bound on the number of the records.
	reasonMaxEvents = "max_events"
	// reasonMaxBytes is the code of the bound on the size of the records.
	reasonMaxBytes = "max_bytes"
)

// outboxEntry is one record of the spool.
type outboxEntry struct {
	name   string
	size   int64
	reason string
	// requestID, attempt and attemptID are the identity of the record. The
	// identity of a reservation is the identity of the attempt it promises:
	// the event that replaces it may not carry another one.
	requestID string
	attempt   int
	attemptID string
	// state is the durable state of a reservation. It is empty for the other
	// kinds of records.
	state string
	// at is the moment the record was written. The reservation carries it,
	// so the marker of a release names the exact reservation it releases.
	at string
}

// spooledEvent is one pending event of the spool.
type spooledEvent struct {
	Name    string
	Payload []byte
}

const (
	// eventPrefix marks the files of the pending events. The name of a file
	// is strict: the recovery accepts only the files whose name is exactly
	// the name of an event, so a temporary file of a crash is never taken for
	// an event.
	eventPrefix = "event-"
	// deadPrefix marks the files of the dead-letter events. A dead-letter
	// event is an event the Controller refused for good: it stays on disk
	// with the reason of the refusal, and it is not delivered again.
	deadPrefix = "dead-"
	// corruptPrefix marks the files that could not be read. A file that
	// cannot be parsed is not deleted: it is renamed, so an operator can see
	// what was lost and why. The file stays on the disk and keeps the spool
	// unhealthy across the restarts.
	corruptPrefix = "corrupt-"
	// resvPrefix marks the files of the reservations: the attempts that were
	// dispatched and did not end yet.
	resvPrefix = "resv-"
	// releasedPrefix marks the marker of a released reservation: the attempt
	// was refused before the dispatch, so it never happened and there is
	// nothing to report. The marker is written before the reservation is
	// removed, so a crash between the two steps cannot turn a cancelled
	// attempt into an ambiguous usage event.
	releasedPrefix = "released-"
	// armFailedPrefix marks a reservation whose arming failed after the
	// rename could already have happened. The marker is written before the
	// armed reservation is repaired, so recovery never mistakes the failed
	// transition for a dispatched attempt.
	armFailedPrefix = "arm-failed-"
	// armIntentPrefix is the veto of an arming transition. It is written
	// before the armed reservation and removed only after the arming is
	// durably confirmed. A surviving intent marker means no provider call.
	armIntentPrefix = "arm-intent-"
	// armConfirmedPrefix is the durable confirmation of arming. Recovery only
	// promotes a reservation to AMBIGUOUS when this marker matches it.
	armConfirmedPrefix = "arm-confirmed-"
	// commitFailedPrefix protects a reservation whose terminal event did not
	// become a durable pending record.
	commitFailedPrefix = "commit-failed-"
	// tempPrefix marks the temporary files of a write. A temporary file was
	// never committed, so it is removed by the recovery.
	tempPrefix = ".tmp-"
	// statusName is the file that carries the state of the spool, so the
	// health check of the container can see the backlog without asking the
	// gateway.
	statusName = "status.json"
	// statusErrorName is the marker of a failed write of the state. The
	// health check refuses a gateway whose state file could not be
	// refreshed: the file on the disk is then the state of an earlier
	// moment, not the state of the spool.
	statusErrorName = "status.json.failed"
	metricsName     = "status.prom"
)

// outboxFS is the file system the spool uses. The interface is small on
// purpose: the tests inject a failing operation to prove the behaviour of
// the error paths, and nothing else is abstracted.
type outboxFS interface {
	// createTemp creates a temporary file in the directory.
	createTemp(dir, pattern string) (outboxFile, error)
	// rename renames a file of the directory.
	rename(oldPath, newPath string) error
	// remove removes a file of the directory.
	remove(name string) error
	// readDir lists the entries of the directory.
	readDir(dir string) ([]os.DirEntry, error)
	// readFile reads a file of the directory.
	readFile(name string) ([]byte, error)
	// stat returns the size of a file of the directory.
	stat(name string) (int64, error)
	// syncDir flushes the directory itself, so a rename survives a crash of
	// the operating system.
	syncDir(dir string) error
}

// outboxFile is the file a write of the spool uses.
type outboxFile interface {
	io.Writer
	// sync flushes the content of the file to the disk.
	sync() error
	// close closes the file.
	close() error
	// name is the path of the file.
	name() string
}

// osOutboxFS is the file system of the host.
type osOutboxFS struct{}

func (osOutboxFS) createTemp(dir, pattern string) (outboxFile, error) {
	file, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return nil, err
	}
	return &osOutboxFile{file: file}, nil
}

func (osOutboxFS) rename(oldPath, newPath string) error { return os.Rename(oldPath, newPath) }
func (osOutboxFS) remove(name string) error             { return os.Remove(name) }
func (osOutboxFS) readDir(dir string) ([]os.DirEntry, error) {
	return os.ReadDir(dir)
}
func (osOutboxFS) readFile(name string) ([]byte, error) { return os.ReadFile(name) }
func (osOutboxFS) stat(name string) (int64, error) {
	info, err := os.Stat(name)
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}
func (osOutboxFS) syncDir(dir string) error {
	handle, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer handle.Close()
	return handle.Sync()
}

// osOutboxFile is a file of the host.
type osOutboxFile struct {
	file *os.File
}

func (f *osOutboxFile) Write(payload []byte) (int, error) { return f.file.Write(payload) }
func (f *osOutboxFile) sync() error                       { return f.file.Sync() }
func (f *osOutboxFile) close() error                      { return f.file.Close() }
func (f *osOutboxFile) name() string                      { return f.file.Name() }

// openUsageOutbox opens the spool in a directory and takes over the events a
// previous run of the gateway left behind. The events of a previous run are
// pending events of this one: the gateway delivers them again, and the
// Controller deduplicates them by the request id and the attempt.
func openUsageOutbox(dir string, maxEvents int, maxBytes int64) (*usageOutbox, error) {
	return openUsageOutboxWithFS(dir, maxEvents, maxBytes, osOutboxFS{})
}

// openUsageOutboxWithFS opens the spool on a given file system. The tests
// use it to inject the failures of the file system.
func openUsageOutboxWithFS(dir string, maxEvents int, maxBytes int64, fs outboxFS) (*usageOutbox, error) {
	if maxEvents <= 0 {
		return nil, fmt.Errorf("usage outbox max events must be positive")
	}
	if maxBytes <= 0 {
		return nil, fmt.Errorf("usage outbox max bytes must be positive")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("usage outbox directory %s: %w", dir, err)
	}
	o := &usageOutbox{
		dir:          dir,
		maxEvents:    maxEvents,
		maxBytes:     maxBytes,
		fs:           fs,
		pending:      map[string]*outboxEntry{},
		dead:         map[string]*outboxEntry{},
		corrupt:      map[string]*outboxEntry{},
		reservations: map[string]*outboxEntry{},
	}
	// The history of the refusals is restored before anything else: the
	// state of the spool is written right after the open, and a state that
	// forgets the refusals of the previous run would publish a healthy spool
	// over the evidence of a lost usage event.
	o.restoreRefusalHistory()
	if err := o.recover(); err != nil {
		return nil, err
	}
	return o, nil
}

// restoreRefusalHistory takes the count of the refusals of the previous run
// of the gateway from the state file of the spool.
//
// The count of the refusals is the evidence of the usage events the spool
// did not record, so it has to survive the restart of the gateway: a loss
// that happened before the restart and becomes invisible after it is a loss
// nobody looks at.
//
// The state file is written the way every record is written, so a state file
// that cannot be read is not the state of the spool. The history cannot be
// restored from it, and the spool says so instead of claiming to be healthy.
// The count is restored even when the code of the bound is damaged: the
// evidence of the loss is not thrown away because its code is broken.
//
// The state file of a version of the gateway that did not know the history
// of the refusals is read as well: an upgrade of the gateway must not leave
// the spool of a running deployment unhealthy for good. Such a file carries
// no evidence of a refused record, so the history of the refusals starts
// where the new version starts and nothing is invented.
func (o *usageOutbox) restoreRefusalHistory() {
	// The marker of a failed write of the state means the state file on the
	// disk is not the state of the spool any more.
	if _, err := o.fs.stat(filepath.Join(o.dir, statusErrorName)); err == nil {
		o.recoveryError("usage outbox status marker is on the disk: the state of the spool could not be written before the restart")
	} else if !os.IsNotExist(err) {
		o.recoveryError(fmt.Sprintf("usage outbox status marker could not be read: %v", err))
	}
	payload, err := o.fs.readFile(filepath.Join(o.dir, statusName))
	if err != nil {
		if os.IsNotExist(err) {
			// The spool never wrote a state: there is no history to restore.
			return
		}
		o.recoveryError(fmt.Sprintf("usage outbox status could not be read: %v", err))
		return
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(payload, &fields); err != nil {
		o.recoveryError(fmt.Sprintf("usage outbox status could not be read: %v", err))
		return
	}
	// The count of the refusals and the code of the bound are the fields the
	// history lives in.
	refusedRaw, hasRefused := fields["refused"]
	reasonRaw, hasReason := fields["refused_reason"]
	switch {
	case !hasRefused && !hasReason:
		// The state file of a version of the gateway that did not know the
		// history of the refusals. It is the state of the spool, and it is
		// not a damaged one: the upgrade of the gateway reads it and goes on.
		o.restoreLegacyStatus(fields)
		return
	case hasRefused != hasReason:
		// One field of the two: the history of the refusals is half known,
		// and half known is not known. The spool says so instead of taking
		// the missing half for a zero.
		o.recoveryError("usage outbox status carries only one of the count of the refusals and the code of the bound")
		return
	}
	// The values are read strictly: a value that is not a number, and a
	// value that is null, are not a zero. The evidence of a lost usage event
	// is never counted as nothing because the file that carries it is
	// damaged.
	count, err := decodeRefusalCount(refusedRaw)
	if err != nil {
		o.recoveryError(fmt.Sprintf("usage outbox status carries a count of the refusals that is not a number: %v", err))
		return
	}
	code, err := decodeRefusalCode(reasonRaw)
	if err != nil {
		o.recoveryError(fmt.Sprintf("usage outbox status carries a code of a refusal that is not a text: %v", err))
		return
	}
	if count < 0 {
		o.recoveryError("usage outbox status carries a negative count of refusals")
		return
	}
	if count == 0 {
		if code != "" {
			o.recoveryError("usage outbox status carries the code of a refusal without a refusal")
		}
		return
	}
	o.refused = count
	o.refusedReason = code
	if code != reasonMaxEvents && code != reasonMaxBytes {
		o.recoveryError(fmt.Sprintf("usage outbox status carries the unknown code of a refusal %q", code))
	}
}

// legacyStatusFields are the fields of the state file of a version of the
// gateway that did not know the history of the refusals. Every version that
// wrote the state file wrote all of them, so a state file that carries all
// of them and none of the new ones is the state of a spool of an older
// version of the gateway.
var legacyStatusFields = []string{
	"healthy",
	"pending",
	"delivered",
	"dead_letter",
	"corrupt",
	"reservations",
	"uncertain",
	"bytes",
	"storage_errors",
	"recovery_errors",
	"last_error",
	"last_delivery_at",
	"updated_at",
	"updated_at_unix",
	"dead_letter_reasons",
}

// legacyOutboxStatus is the state of the spool as a version of the gateway
// that did not know the history of the refusals wrote it. It is read to
// tell a state file of an older version from a file that is not a state file
// at all.
type legacyOutboxStatus struct {
	Healthy        bool     `json:"healthy"`
	Pending        int      `json:"pending"`
	Delivered      int      `json:"delivered"`
	DeadLetter     int      `json:"dead_letter"`
	Corrupt        int      `json:"corrupt"`
	Reservations   int      `json:"reservations"`
	Uncertain      int      `json:"uncertain"`
	Bytes          int64    `json:"bytes"`
	StorageErrors  int      `json:"storage_errors"`
	RecoveryErrors int      `json:"recovery_errors"`
	LastError      string   `json:"last_error"`
	LastDelivery   string   `json:"last_delivery_at"`
	UpdatedAt      string   `json:"updated_at"`
	UpdatedAtUnix  int64    `json:"updated_at_unix"`
	DeadReasons    []string `json:"dead_letter_reasons"`
}

// restoreLegacyStatus reads the state file of a version of the gateway that
// did not know the history of the refusals.
//
// The file is the state of the spool of that version, and it is not a
// damaged one: the upgrade of the gateway reads it and goes on. The file
// carries no evidence of a refused record, so the history of the refusals
// starts with this version and nothing is invented.
//
// A file that carries neither the new fields nor the fields of the state of
// the spool is not the state of a spool of any version: it is incomplete,
// and the spool says so instead of claiming to be healthy.
func (o *usageOutbox) restoreLegacyStatus(fields map[string]json.RawMessage) {
	// The values of the file are read as well: a state file of an older
	// version carries the fields of the state of the spool, and a file that
	// carries them with the wrong types is a damaged file.
	if _, err := decodeLegacyStatus(fields); err != nil {
		o.recoveryError(fmt.Sprintf("usage outbox status could not be read: %v", err))
	}
}

// decodeLegacyStatus reads the state file of a version of the gateway that
// did not know the history of the refusals.
//
// Every mandatory field has to carry a value of the type of the state of
// the spool. A field of another type, and a field that is null, are a
// damaged file and not the state of an older version: the keys of the file
// alone do not make it the state of a spool of any version.
//
// The list of the reasons of the dead letters is the one exception: the old
// version wrote a null list, so a null list is a list it wrote and not a
// damaged file.
func decodeLegacyStatus(fields map[string]json.RawMessage) (legacyOutboxStatus, error) {
	var legacy legacyOutboxStatus
	for _, name := range legacyStatusFields {
		if _, ok := fields[name]; !ok {
			return legacy, fmt.Errorf("the state of the spool does not carry the field %q", name)
		}
	}
	scalars := []struct {
		name string
		out  any
	}{
		{"healthy", &legacy.Healthy},
		{"pending", &legacy.Pending},
		{"delivered", &legacy.Delivered},
		{"dead_letter", &legacy.DeadLetter},
		{"corrupt", &legacy.Corrupt},
		{"reservations", &legacy.Reservations},
		{"uncertain", &legacy.Uncertain},
		{"bytes", &legacy.Bytes},
		{"storage_errors", &legacy.StorageErrors},
		{"recovery_errors", &legacy.RecoveryErrors},
		{"last_error", &legacy.LastError},
		{"last_delivery_at", &legacy.LastDelivery},
		{"updated_at", &legacy.UpdatedAt},
		{"updated_at_unix", &legacy.UpdatedAtUnix},
	}
	for _, scalar := range scalars {
		raw := fields[scalar.name]
		// A null value is not a value of the type of the field, and the
		// decoder of the standard library does not say so: it leaves the
		// value of the field as it was and reports no error. The check is
		// here, before the value is read.
		if isJSONNull(raw) {
			return legacy, fmt.Errorf("the field %q of the state of the spool is null", scalar.name)
		}
		if err := json.Unmarshal(raw, scalar.out); err != nil {
			return legacy, fmt.Errorf("the field %q of the state of the spool is damaged: %w", scalar.name, err)
		}
	}
	// The list of the reasons of the dead letters is a list of texts, and a
	// null list is a list the old version wrote.
	if raw := fields["dead_letter_reasons"]; !isJSONNull(raw) {
		if err := json.Unmarshal(raw, &legacy.DeadReasons); err != nil {
			return legacy, fmt.Errorf("the field %q of the state of the spool is damaged: %w", "dead_letter_reasons", err)
		}
	}
	return legacy, nil
}

// isJSONNull tells whether a value of the state file is a null.
func isJSONNull(raw json.RawMessage) bool {
	return strings.TrimSpace(string(raw)) == "null"
}

// decodeRefusalCount reads the count of the refusals of the state file.
// The count is a number: a value that is not a number, and a value that is
// null, are not a count of nothing.
func decodeRefusalCount(raw json.RawMessage) (int, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return 0, fmt.Errorf("the count of the refusals is not a number")
	}
	var count int
	if err := json.Unmarshal(raw, &count); err != nil {
		return 0, err
	}
	return count, nil
}

// decodeRefusalCode reads the code of the bound that refused a record from
// the state file. The code is a text: a value that is not a text, and a
// value that is null, are not a code of nothing.
func decodeRefusalCode(raw json.RawMessage) (string, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return "", fmt.Errorf("the code of a refusal is not a text")
	}
	var code string
	if err := json.Unmarshal(raw, &code); err != nil {
		return "", err
	}
	return code, nil
}

// recover takes over the files of a previous run of the gateway.
//
// Only the files whose name is exactly the name of a record are taken over.
// A temporary file of a crash was never committed, so it is removed. A file
// that cannot be read is renamed, not deleted: the loss stays visible. A
// reservation that survived the crash is an attempt whose outcome is
// unknown, so it becomes an ambiguous event.
func (o *usageOutbox) recover() error {
	entries, err := o.fs.readDir(o.dir)
	if err != nil {
		return fmt.Errorf("read usage outbox directory %s: %w", o.dir, err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		switch {
		case strings.HasPrefix(name, tempPrefix):
			// A temporary file was never committed: the event it carried is
			// either in the spool under its own name or lost with the crash.
			if err := o.fs.remove(filepath.Join(o.dir, name)); err != nil && !os.IsNotExist(err) {
				o.recoveryError(fmt.Sprintf("usage outbox temporary file %s could not be removed: %v", name, err))
			}
		case isCorruptName(name):
			// A file that was quarantined before the restart is still a loss
			// that needs an operator: the count survives the restart, so the
			// spool does not become healthy again behind the back of the
			// operator.
			size, err := o.fs.stat(filepath.Join(o.dir, name))
			if err != nil {
				o.recoveryError(fmt.Sprintf("usage outbox file %s could not be read: %v", name, err))
				continue
			}
			o.corrupt[name] = &outboxEntry{name: name, size: size}
			o.bytes += size
			o.recoveryError(fmt.Sprintf("usage outbox file %s is unreadable and needs an operator", name))
		case isEventName(name):
			size, err := o.fs.stat(filepath.Join(o.dir, name))
			if err != nil {
				o.recoveryError(fmt.Sprintf("usage outbox event %s could not be read: %v", name, err))
				continue
			}
			payload, err := o.fs.readFile(filepath.Join(o.dir, name))
			if err != nil {
				o.recoveryError(fmt.Sprintf("usage outbox event %s could not be read: %v", name, err))
				continue
			}
			var event usageEvent
			if err := json.Unmarshal(payload, &event); err != nil || event.RequestID == "" || event.Attempt <= 0 {
				// The file is not an event: it is kept under a name that says
				// so, and the operator sees what was lost. An event without a
				// request id or without a real attempt number carries no
				// identity, so it is never delivered under the name of the
				// attempt zero.
				if err := o.quarantine(name); err != nil {
					o.recoveryError(fmt.Sprintf("usage outbox file %s could not be quarantined: %v", name, err))
				}
				continue
			}
			if !identityMatches(name, event) {
				// The name of the file and the event it carries disagree: the
				// event is not delivered under an identity it does not own.
				if err := o.quarantine(name); err != nil {
					o.recoveryError(fmt.Sprintf("usage outbox file %s could not be quarantined: %v", name, err))
				}
				continue
			}
			o.pending[name] = &outboxEntry{name: name, size: size}
			o.bytes += size
		case isDeadName(name):
			dead, err := o.deadEntry(name)
			if err != nil {
				// A dead letter that cannot be read is a loss like any other:
				// it is quarantined, never dropped, and the spool stays
				// unhealthy until an operator looks at it.
				o.recoveryError(fmt.Sprintf("usage outbox dead letter %s could not be read: %v", name, err))
				if err := o.quarantine(name); err != nil {
					o.recoveryError(fmt.Sprintf("usage outbox file %s could not be quarantined: %v", name, err))
				}
				continue
			}
			size, err := o.fs.stat(filepath.Join(o.dir, name))
			if err != nil {
				o.recoveryError(fmt.Sprintf("usage outbox dead letter %s could not be read: %v", name, err))
				continue
			}
			dead.size = size
			o.dead[name] = dead
			o.bytes += size
		case strings.HasPrefix(name, resvPrefix):
			size, err := o.fs.stat(filepath.Join(o.dir, name))
			if err != nil {
				o.recoveryError(fmt.Sprintf("usage outbox reservation %s could not be read: %v", name, err))
				continue
			}
			o.reservations[name] = &outboxEntry{name: name, size: size}
			o.bytes += size
		}
	}
	o.recoverReservations()
	o.preferDeadLetters()
	o.removeReleasedMarkers()
	return nil
}

// recoverReservations takes over the reservations of a previous run of the
// gateway.
//
// A reservation that survived the crash belongs to an attempt that may or
// may not have happened: the provider may have served it and the report was
// lost. The attempt is reported as ambiguous, because an attempt that was
// not billed and an attempt that was billed look alike from here, and the
// provider is never called again for it.
func (o *usageOutbox) recoverReservations() {
	for name, entry := range o.reservations {
		payload, err := o.fs.readFile(filepath.Join(o.dir, name))
		if err != nil {
			o.recoveryError(fmt.Sprintf("usage outbox reservation %s could not be read: %v", name, err))
			continue
		}
		var reservation usageReservation
		if err := json.Unmarshal(payload, &reservation); err != nil || reservation.RequestID == "" || reservation.Attempt <= 0 {
			// The file is not a reservation: it is kept under a name that says
			// so, and the operator sees what was lost. It is never converted
			// into an event.
			if err := o.quarantine(name); err != nil {
				o.recoveryError(fmt.Sprintf("usage outbox reservation %s could not be quarantined: %v", name, err))
			}
			continue
		}
		if !reservationIdentityMatches(name, reservation) {
			// The name of the file and the reservation it holds disagree: the
			// reservation is not converted into an event, because the event
			// would carry an identity it does not own.
			if err := o.quarantine(name); err != nil {
				o.recoveryError(fmt.Sprintf("usage outbox reservation %s could not be quarantined: %v", name, err))
			}
			continue
		}
		entry.at = reservation.At
		entry.state = reservation.State
		entry.requestID = reservation.RequestID
		entry.attempt = reservation.Attempt
		entry.attemptID = reservation.AttemptID
		if entry.state == "" {
			// A reservation written by a gateway that did not know about the
			// arming state is treated as armed: that attempt may have reached
			// a provider.
			entry.state = reservationStateArmed
		}
		event := usageEvent{
			RequestID:   reservation.RequestID,
			Attempt:     reservation.Attempt,
			AttemptID:   reservation.AttemptID,
			Provider:    reservation.Provider,
			Model:       reservation.Model,
			RouteSource: "controller",
			Source:      "bifrost.quota_decision",
			DecisionID:  reservation.DecisionID,
			Outcome:     outcomeAmbiguous,
			StreamState: "not_streamed",
			ErrorClass:  classUnknown,
		}
		eventName := eventFileName(event)
		commitFailed, err := o.wasCommitFailed(name, entry)
		if err != nil {
			entry.state = reservationStateUncertain
			o.recoveryError(fmt.Sprintf("usage outbox commit-failed marker for %s could not be read: %v", name, err))
			continue
		}
		if commitFailed {
			entry.state = reservationStateUncertain
			if _, known := o.pending[eventName]; known {
				if err := o.quarantine(eventName); err != nil {
					o.recoveryError(fmt.Sprintf("usage outbox event %s from a failed commit could not be quarantined: %v", eventName, err))
				}
			}
			o.recoveryError(fmt.Sprintf("usage outbox reservation %s has a failed terminal commit and needs an operator", name))
			continue
		}
		if _, known := o.pending[eventName]; known {
			// The event of the attempt is on the disk: the event wins. A crash
			// between the write of the event and the removal of the reservation
			// leaves both files behind, and the event carries the real outcome
			// of the attempt. The reservation is dropped, and the event is
			// never replaced with an ambiguous one.
			if err := o.dropReservation(name, entry); err != nil {
				o.recoveryError(fmt.Sprintf("usage outbox reservation %s could not be removed: %v", name, err))
			}
			continue
		}
		released, err := o.wasReleased(name, entry)
		if err != nil {
			entry.state = reservationStateUncertain
			o.recoveryError(fmt.Sprintf("usage outbox release marker for %s could not be read: %v", name, err))
			continue
		}
		if released {
			// The attempt was refused before the dispatch: it never happened,
			// and there is nothing to report. The reservation is dropped
			// instead of becoming an ambiguous event.
			if err := o.dropReservation(name, entry); err != nil {
				o.recoveryError(fmt.Sprintf("usage outbox reservation %s could not be removed: %v", name, err))
			}
			continue
		}
		confirmed, err := o.wasArmConfirmed(name, entry)
		if err != nil {
			entry.state = reservationStateUncertain
			o.recoveryError(fmt.Sprintf("usage outbox arm-confirmed marker for %s could not be read: %v", name, err))
			continue
		}
		if confirmed {
			// The confirmation is the durable fact that allows the attempt
			// to be reported as ambiguous. The reservation itself must still
			// describe an armed attempt; a failed diagnostic rewrite to
			// uncertain wins over a visible marker left by the same failure.
			if entry.state == reservationStateReserved || entry.state == reservationStateUncertain {
				entry.state = reservationStateUncertain
				o.recoveryError(fmt.Sprintf("usage outbox reservation %s has conflicting confirmation and state %s and needs an operator", name, reservation.State))
				continue
			}
			// Cleanup of an older marker does not undo a valid confirmation.
			if err := o.promoteReservation(name, entry, event); err != nil {
				o.recoveryError(fmt.Sprintf("usage outbox reservation %s could not become an event: %v", name, err))
			}
			continue
		}
		armIntent, err := o.hasArmIntent(name, entry)
		if err != nil {
			entry.state = reservationStateUncertain
			o.recoveryError(fmt.Sprintf("usage outbox arm-intent marker for %s could not be read: %v", name, err))
			continue
		}
		if armIntent {
			// The arming began but was not confirmed. The armed content may
			// have survived the failed transition, so it is not a usage event
			// until an operator resolves the reservation.
			entry.state = reservationStateUncertain
			o.recoveryError(fmt.Sprintf("usage outbox reservation %s has an unconfirmed arming transition and needs an operator", name))
			continue
		}
		armFailed, err := o.wasArmFailed(name, entry)
		if err != nil {
			entry.state = reservationStateUncertain
			o.recoveryError(fmt.Sprintf("usage outbox failed-arm marker for %s could not be read: %v", name, err))
			continue
		}
		if armFailed {
			// The arming returned an error after the rename may have happened.
			// No provider was called, so this reservation must never become an
			// ambiguous usage event. It stays visible until an operator or a
			// release resolves it.
			entry.state = reservationStateUncertain
			o.recoveryError(fmt.Sprintf("usage outbox reservation %s has an uncertain arming result and needs an operator", name))
			continue
		}
		if entry.state == reservationStateReserved {
			// The reservation was never armed: the attempt never reached a
			// provider, so there is nothing to report. The reservation is
			// dropped instead of becoming an ambiguous event, and the attempt
			// that never happened is never billed to the Controller.
			//
			// The admission of the attempt may have happened already: the
			// Controller charged it and does not undo the charge. The budget
			// and the telemetry are two streams, and the telemetry of an
			// attempt that never reached a provider does not exist. The
			// state of the spool says nothing about the charge: it reports
			// the events it holds, and a dropped reservation is not a
			// delivery. The contract of the two streams is written down in
			// docs/bifrost-admission-usage-contract-adr.md.
			if err := o.dropReservation(name, entry); err != nil {
				o.recoveryError(fmt.Sprintf("usage outbox reservation %s could not be removed: %v", name, err))
			}
			continue
		}
		// Armed content without a durable confirmation is never enough to
		// report usage. It stays visible until an operator resolves it.
		entry.state = reservationStateUncertain
		o.recoveryError(fmt.Sprintf("usage outbox reservation %s has no durable arming confirmation and needs an operator", name))
	}
	if err := o.fs.syncDir(o.dir); err != nil {
		o.recoveryError(fmt.Sprintf("usage outbox directory %s could not be flushed: %v", o.dir, err))
	}
}

// promoteReservation replaces a reservation with the event of its attempt.
//
// The reservation leaves the spool and the event takes its place: the bound
// counts the result of the replacement, not the sum of the two, so a spool
// that is full of reservations can still recover them.
//
// The event is written before the reservation is removed, and the event is
// never overwritten: a crash between the two steps leaves both files on the
// disk, and the recovery prefers the event. The event enters the state of
// the spool as soon as it is on the disk, so a failure of the removal never
// hides it from the delivery.
func (o *usageOutbox) promoteReservation(name string, entry *outboxEntry, event usageEvent) error {
	payload, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("marshal usage event: %w", err)
	}
	eventName := eventFileName(event)
	old, known := o.pending[eventName]
	oldSize := int64(0)
	if known {
		oldSize = old.size
	}
	// The reservation is replaced by the event: the bound counts the result
	// of the replacement, and the replacement needs no free slot.
	used := o.actualBytesLocked()
	if o.maxBytes > 0 && used-entry.size-oldSize+int64(len(payload)) > o.maxBytes {
		return fmt.Errorf("usage outbox holds %d bytes, the bound is %d", used, o.maxBytes)
	}
	if err := o.writeEvent(eventName, payload); err != nil {
		o.storageErrors++
		o.lastError = err.Error()
		return err
	}
	// The event is on the disk: it waits for the delivery from now on,
	// whatever happens to the reservation.
	if known {
		o.bytes -= oldSize
	}
	o.pending[eventName] = &outboxEntry{name: eventName, size: int64(len(payload))}
	o.bytes += int64(len(payload))
	return o.dropReservation(name, entry)
}

// dropReservation removes the file of a reservation and flushes the
// directory of the spool, so the removal survives a crash.
//
// The result says whether the file is gone from the directory: a failed
// removal leaves it there, and a failed flush leaves it gone from the
// directory but possibly back after a crash. The state of the spool follows
// the disk in both cases, so the spool never claims a record it does not
// hold and never forgets one it does.
func (o *usageOutbox) dropReservation(name string, entry *outboxEntry) error {
	if err := o.fs.remove(filepath.Join(o.dir, name)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("usage outbox reservation %s could not be removed: %w", name, err)
	}
	// The markers of the reservation are garbage once the reservation is
	// gone: they protect the reservation, and there is no reservation left
	// to protect. A marker that survives the cleanup is ignored by the
	// recovery, but it must not stay in the spool forever either: the spool
	// holds the records of the attempts, not the bookkeeping of attempts
	// that ended.
	o.removeReservationMarkers(name)
	if err := o.fs.syncDir(o.dir); err != nil {
		// The file is gone from the directory: the reservation leaves the
		// state of the spool even though the flush failed. The error stays
		// visible, and the recovery takes the reservation away if it comes
		// back after a crash.
		o.bytes -= entry.size
		delete(o.reservations, name)
		return fmt.Errorf("usage outbox directory %s could not be flushed: %w", o.dir, err)
	}
	o.bytes -= entry.size
	delete(o.reservations, name)
	return nil
}

// removeReservationMarkers removes the markers of a reservation.
//
// The markers are the durable facts about the reservation: the release of
// an attempt that never reached a provider, the failed, the begun and the
// confirmed arming and the failed terminal commit. They mean something
// while the reservation exists and nothing after it. The result says
// whether a marker could not be removed: a failed cleanup stays visible
// without making a completed transition look like a failure.
func (o *usageOutbox) removeReservationMarkers(reservation string) bool {
	cleanupFailed := false
	for _, marker := range []string{
		releasedNameOfReservation(reservation),
		armFailedNameOfReservation(reservation),
		armIntentNameOfReservation(reservation),
		armConfirmedNameOfReservation(reservation),
		commitFailedNameOfReservation(reservation),
	} {
		if err := o.fs.remove(filepath.Join(o.dir, marker)); err != nil && !os.IsNotExist(err) {
			o.storageErrors++
			o.lastError = fmt.Sprintf("usage outbox marker %s could not be removed: %v", marker, err)
			cleanupFailed = true
		}
	}
	return cleanupFailed
}

// wasReleased reports whether the attempt of a reservation was released
// before the dispatch. The marker of the release is on the disk, so the
// answer survives the crash of the gateway.
func (o *usageOutbox) wasReleased(reservation string, entry *outboxEntry) (bool, error) {
	if entry.at == "" {
		return false, nil
	}
	payload, err := o.fs.readFile(filepath.Join(o.dir, releasedNameOfReservation(reservation)))
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	var marker releasedMarker
	if err := json.Unmarshal(payload, &marker); err != nil {
		return false, err
	}
	return marker.ReservedAt == entry.at, nil
}

// wasArmFailed reports whether the arming of a reservation returned an
// error. The marker survives a restart and overrides an armed content that
// may have survived the failed transition.
func (o *usageOutbox) wasArmFailed(reservation string, entry *outboxEntry) (bool, error) {
	if entry.at == "" {
		return false, nil
	}
	payload, err := o.fs.readFile(filepath.Join(o.dir, armFailedNameOfReservation(reservation)))
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	var marker armFailedMarker
	if err := json.Unmarshal(payload, &marker); err != nil {
		return false, err
	}
	return marker.ReservedAt == entry.at, nil
}

// hasArmIntent reports whether the arming of a reservation started but was
// not durably confirmed. A marker that cannot be read is uncertainty too: the
// gateway cannot prove that the marker is absent.
func (o *usageOutbox) hasArmIntent(reservation string, entry *outboxEntry) (bool, error) {
	if entry.at == "" {
		return false, nil
	}
	payload, err := o.fs.readFile(filepath.Join(o.dir, armIntentNameOfReservation(reservation)))
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	var marker armIntentMarker
	if err := json.Unmarshal(payload, &marker); err != nil {
		return false, err
	}
	return marker.ReservedAt == entry.at, nil
}

// wasArmConfirmed reports whether arming completed durably. The confirmation
// is written after the intent veto is gone and before provider dispatch.
func (o *usageOutbox) wasArmConfirmed(reservation string, entry *outboxEntry) (bool, error) {
	if entry.at == "" {
		return false, nil
	}
	payload, err := o.fs.readFile(filepath.Join(o.dir, armConfirmedNameOfReservation(reservation)))
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	var marker armConfirmedMarker
	if err := json.Unmarshal(payload, &marker); err != nil {
		return false, err
	}
	return marker.ReservedAt == entry.at, nil
}

// wasCommitFailed reports whether the terminal event of a reservation did not
// become a durable pending record.
func (o *usageOutbox) wasCommitFailed(reservation string, entry *outboxEntry) (bool, error) {
	if entry.at == "" {
		return false, nil
	}
	payload, err := o.fs.readFile(filepath.Join(o.dir, commitFailedNameOfReservation(reservation)))
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	var marker commitFailedMarker
	if err := json.Unmarshal(payload, &marker); err != nil {
		return false, err
	}
	return marker.ReservedAt == entry.at, nil
}

// removeReleasedMarkers removes the markers of the released reservations.
// The markers are garbage: the reservation they protect is gone, and the
// recovery ignores a marker whose reservation is still there.
func (o *usageOutbox) removeReleasedMarkers() {
	entries, err := o.fs.readDir(o.dir)
	if err != nil {
		o.recoveryError(fmt.Sprintf("usage outbox directory %s could not be read: %v", o.dir, err))
		return
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		reservation := ""
		switch {
		case strings.HasPrefix(entry.Name(), releasedPrefix):
			reservation = reservationNameOfReleasedMarker(entry.Name())
		case strings.HasPrefix(entry.Name(), armFailedPrefix):
			reservation = reservationNameOfArmFailedMarker(entry.Name())
		case strings.HasPrefix(entry.Name(), armIntentPrefix):
			reservation = reservationNameOfArmIntentMarker(entry.Name())
		case strings.HasPrefix(entry.Name(), armConfirmedPrefix):
			reservation = reservationNameOfArmConfirmedMarker(entry.Name())
		case strings.HasPrefix(entry.Name(), commitFailedPrefix):
			reservation = reservationNameOfCommitFailedMarker(entry.Name())
		default:
			continue
		}
		if _, stillReserved := o.reservations[reservation]; stillReserved {
			// The marker protects a reservation that could not be removed.
			// Removing it here would turn the next recovery into a false
			// ambiguous event.
			continue
		}
		if err := o.fs.remove(filepath.Join(o.dir, entry.Name())); err != nil && !os.IsNotExist(err) {
			o.recoveryError(fmt.Sprintf("usage outbox marker %s could not be removed: %v", entry.Name(), err))
		}
	}
}

// preferDeadLetters resolves the records that exist in two states.
//
// A crash between the write of the dead letter and the removal of the event
// leaves both files on the disk. The dead letter is the final state of the
// event, so the event is dropped: the refusal of the Controller must not be
// delivered again.
func (o *usageOutbox) preferDeadLetters() {
	for name, entry := range o.pending {
		deadName := deadFileName(name)
		if _, known := o.dead[deadName]; !known || !sameIdentity(name, deadName) {
			continue
		}
		if err := o.fs.remove(filepath.Join(o.dir, name)); err != nil && !os.IsNotExist(err) {
			o.recoveryError(fmt.Sprintf("usage outbox event %s could not be removed: %v", name, err))
			continue
		}
		delete(o.pending, name)
		o.bytes -= entry.size
	}
	if err := o.fs.syncDir(o.dir); err != nil {
		o.recoveryError(fmt.Sprintf("usage outbox directory %s could not be flushed: %v", o.dir, err))
	}
}

// deadEntry reads a dead-letter file and returns the entry of the spool. The
// reason of the refusal is stored in the file, so the reason survives the
// restart of the gateway.
func (o *usageOutbox) deadEntry(name string) (*outboxEntry, error) {
	payload, err := o.fs.readFile(filepath.Join(o.dir, name))
	if err != nil {
		return nil, err
	}
	var wrapper struct {
		Reason string          `json:"reason"`
		At     string          `json:"at"`
		Event  json.RawMessage `json:"event"`
	}
	if err := json.Unmarshal(payload, &wrapper); err != nil {
		return nil, err
	}
	return &outboxEntry{name: name, reason: wrapper.Reason}, nil
}

// quarantine renames a file that cannot be read, so the loss stays visible.
// The file is never deleted: the operator has to see what was lost.
//
// The source record keeps its place in the accounting until the rename
// succeeds. A failed rename therefore leaves the file and its bytes counted,
// and the spool cannot accept new records as if the space were free.
func (o *usageOutbox) quarantine(name string) error {
	o.mu.Lock()
	source := o.stateOfLocked(name)
	entry := source[name]
	if entry == nil {
		size, err := o.fs.stat(filepath.Join(o.dir, name))
		if err != nil {
			o.storageErrors++
			o.lastError = fmt.Sprintf("usage outbox file %s could not be read: %v", name, err)
			o.mu.Unlock()
			return fmt.Errorf("usage outbox file %s could not be read: %w", name, err)
		}
		entry = &outboxEntry{name: name, size: size}
		source[name] = entry
		o.bytes += size
	}
	oldSize := entry.size
	o.mu.Unlock()

	target := corruptPrefix + name
	for i := 1; i < 100; i++ {
		if _, err := o.fs.stat(filepath.Join(o.dir, target)); os.IsNotExist(err) {
			break
		}
		target = fmt.Sprintf("%s%s.%d", corruptPrefix, name, i)
	}
	if err := o.fs.rename(filepath.Join(o.dir, name), filepath.Join(o.dir, target)); err != nil {
		o.noteStorageError(fmt.Sprintf("usage outbox file %s could not be quarantined: %v", name, err))
		return fmt.Errorf("usage outbox file %s could not be quarantined: %w", name, err)
	}
	size := oldSize
	renamed, err := o.fs.stat(filepath.Join(o.dir, target))
	if err != nil {
		// The size of the quarantined file is unknown: the spool keeps the
		// size it knew, and the error is visible. A spool that cannot read
		// its own records is not healthy, and it does not pretend that the
		// record is empty.
		err = fmt.Errorf("usage outbox file %s could not be read back: %w", target, err)
	} else {
		size = renamed
	}
	o.mu.Lock()
	if current := source[name]; current == entry {
		delete(source, name)
		o.bytes -= oldSize
	}
	o.corrupt[target] = &outboxEntry{name: target, size: size}
	o.bytes += size
	o.storageErrors++
	if err != nil {
		o.lastError = err.Error()
	} else {
		o.lastError = fmt.Sprintf("usage outbox file %s is unreadable and was kept as %s", name, target)
	}
	o.mu.Unlock()
	if err != nil {
		return err
	}
	return nil
}

// stateOfLocked returns the map that holds the current state of a record.
func (o *usageOutbox) stateOfLocked(name string) map[string]*outboxEntry {
	switch {
	case isDeadName(name):
		return o.dead
	case strings.HasPrefix(name, resvPrefix):
		return o.reservations
	default:
		return o.pending
	}
}

// noteStorageError records an error of the file system. The count of the
// errors is part of the state of the spool: a spool that cannot write or
// cannot remove is not a spool that works.
func (o *usageOutbox) noteStorageError(message string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.storageErrors++
	o.lastError = message
}

// recoveryError records an operation of the recovery that did not finish.
// The count is part of the state of the spool: a spool that could not clean
// up after itself is not healthy.
func (o *usageOutbox) recoveryError(message string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.recoveryErrors++
	o.lastError = message
}

// noteRefusal records a record the spool refused to write because a bound
// was reached. The count and the code of the bound are part of the state of
// the spool: a record that was refused is a usage event that was not
// recorded, and the operator has to see it.
//
// The caller holds the lock of the spool.
func (o *usageOutbox) noteRefusal(reason string) {
	o.refused++
	o.refusedReason = reason
}

// publishRefusal writes the state of the spool when a refusal was recorded
// since the last write.
//
// The count of the refusals is the evidence of a usage event the spool did
// not record, and the evidence has to be on the disk before the gateway does
// anything else: a gateway that dies right after the refusal must not lose
// the count of it. The state is written the way every record is written, so
// a state file that cannot be written is a state file that says so.
//
// The publication is serialized with the other publications of the spool,
// and the count of the refusals is compared with the count of the last
// publication under that lock: two refusals that happen at the same time
// publish the state of the spool twice, and the state file carries the
// bigger count and never the smaller one.
//
// The caller does not hold the lock of the spool.
func (o *usageOutbox) publishRefusal() {
	o.mu.Lock()
	refused := o.refused
	o.mu.Unlock()
	o.publishMu.Lock()
	published := o.publishedRefused
	o.publishMu.Unlock()
	if refused <= published {
		return
	}
	if err := o.writeStatus(); err != nil {
		fmt.Fprintf(os.Stderr, "quota-decision: usage outbox status could not be written after a refusal: %v\n", err)
	}
}

// eventCount is the number of the records the spool holds: the pending
// events, the dead letters, the reservations and the quarantined files.
//
// Every record the spool keeps counts, and a record that is moved to another
// state does not free its place: a dead letter or a quarantined file is a
// record of the spool, and a spool that moves its records around must not
// grow past the bound it promised.
func (o *usageOutbox) eventCount() int {
	return len(o.pending) + len(o.dead) + len(o.reservations) + len(o.corrupt)
}

// actualBytesLocked measures every regular file in the spool directory. The
// byte bound covers records, temporary files and all service markers; there is
// no unaccounted file category. The caller holds the lock.
func (o *usageOutbox) actualBytesLocked() int64 {
	entries, err := o.fs.readDir(o.dir)
	if err != nil {
		o.storageErrors++
		o.lastError = fmt.Sprintf("usage outbox directory %s could not be measured: %v", o.dir, err)
		return o.bytes
	}
	total := int64(0)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		size, err := o.fs.stat(filepath.Join(o.dir, entry.Name()))
		if err != nil {
			o.storageErrors++
			o.lastError = fmt.Sprintf("usage outbox file %s could not be measured: %v", entry.Name(), err)
			return o.bytes
		}
		total += size
	}
	o.bytes = total
	return total
}

// store writes an event to the spool and returns the name of its file.
//
// The bound of the spool is checked before the write: an event that does not
// fit is refused, and the refusal is an error the caller reports. A spool
// that grew past its bound is a condition an operator must see, not a reason
// to drop the oldest event silently.
//
// The event is durable when this function returns without an error: the file
// is flushed, renamed and the directory is flushed. An error of any step of
// that sequence leaves the spool as it was, and the event is not counted as
// stored.
func (o *usageOutbox) store(event usageEvent) (string, error) {
	o.mu.Lock()
	name, err := o.storeLocked(event)
	o.mu.Unlock()
	// A refusal is published right away: the count of the lost events is on
	// the disk before the gateway does anything else.
	o.publishRefusal()
	return name, err
}

// storeLocked is the store of an event with the lock of the spool held.
func (o *usageOutbox) storeLocked(event usageEvent) (string, error) {
	if event.Attempt <= 0 {
		// The attempt is the second half of the identity of the event. An
		// event without a real attempt number has no identity, so it is
		// refused instead of being written under the name of the attempt
		// zero: two attempts of a request must never share one name.
		return "", fmt.Errorf("the attempt of the usage event is %d, it must be a positive number", event.Attempt)
	}
	payload, err := json.Marshal(event)
	if err != nil {
		return "", fmt.Errorf("marshal usage event: %w", err)
	}
	name := eventFileName(event)

	old, known := o.pending[name]
	oldSize := int64(0)
	if known {
		oldSize = old.size
	}
	if !known {
		if o.maxEvents > 0 && o.eventCount() >= o.maxEvents {
			o.noteRefusal(reasonMaxEvents)
			return "", fmt.Errorf("usage outbox holds %d events, the bound is %d", o.eventCount(), o.maxEvents)
		}
	}
	// The bound is checked against the size the spool would have after the
	// write: a rewrite of an event that is already in the spool replaces the
	// old size, so the difference counts, not the whole payload.
	used := o.actualBytesLocked()
	if o.maxBytes > 0 && used-oldSize+int64(len(payload)) > o.maxBytes {
		o.noteRefusal(reasonMaxBytes)
		return "", fmt.Errorf("usage outbox holds %d bytes, the bound is %d", used, o.maxBytes)
	}

	result, err := o.writeEventResult(name, payload)
	if err != nil {
		o.storageErrors++
		o.lastError = err.Error()
		if result.renamed {
			// The event name is visible but its directory flush failed. It is
			// not a durable pending record; remove it so recovery cannot
			// deliver a commit that the callback refused.
			if removeErr := o.fs.remove(filepath.Join(o.dir, name)); removeErr != nil && !os.IsNotExist(removeErr) {
				o.storageErrors++
				o.lastError = fmt.Sprintf("usage outbox event %s from a failed commit could not be removed: %v", name, removeErr)
			}
		}
		return "", err
	}
	if known {
		o.bytes -= oldSize
	}
	o.pending[name] = &outboxEntry{name: name, size: int64(len(payload))}
	o.bytes += int64(len(payload))
	return name, nil
}

// reserve writes the reservation of an attempt to the spool and returns the
// name of its file.
//
// The reservation is the promise of the spool that the attempt will be
// reported: it takes a place in the bound of the spool, so an attempt that
// cannot be reserved is never dispatched. A request that is not reported is
// a request whose spend nobody knows.
func (o *usageOutbox) reserve(event usageEvent) (string, error) {
	o.mu.Lock()
	name, err := o.reserveLocked(event)
	o.mu.Unlock()
	o.publishRefusal()
	return name, err
}

// reserveLocked is the reserve of an attempt with the lock of the spool
// held.
func (o *usageOutbox) reserveLocked(event usageEvent) (string, error) {
	if event.Attempt <= 0 {
		return "", fmt.Errorf("the attempt of the usage reservation is %d, it must be a positive number", event.Attempt)
	}
	reservation := usageReservation{
		RequestID:  event.RequestID,
		Attempt:    event.Attempt,
		AttemptID:  event.AttemptID,
		DecisionID: event.DecisionID,
		Provider:   event.Provider,
		Model:      event.Model,
		At:         time.Now().UTC().Format(time.RFC3339Nano),
		State:      reservationStateReserved,
	}
	payload, err := json.Marshal(reservation)
	if err != nil {
		return "", fmt.Errorf("marshal usage reservation: %w", err)
	}
	name := reservationFileName(event)
	if o.maxEvents > 0 && o.eventCount() >= o.maxEvents {
		o.noteRefusal(reasonMaxEvents)
		return "", fmt.Errorf("usage outbox holds %d events, the bound is %d", o.eventCount(), o.maxEvents)
	}
	used := o.actualBytesLocked()
	if o.maxBytes > 0 && used+int64(len(payload)) > o.maxBytes {
		o.noteRefusal(reasonMaxBytes)
		return "", fmt.Errorf("usage outbox holds %d bytes, the bound is %d", used, o.maxBytes)
	}
	if err := o.writeEvent(name, payload); err != nil {
		o.storageErrors++
		o.lastError = err.Error()
		// The write of the reservation did not finish. The file may be on the
		// disk without the state of the spool knowing it, and a reservation
		// that survives without the dispatch comes back after the restart as
		// an attempt with an unknown outcome - an attempt that never happened.
		// The failed write is undone instead: the reservation of an attempt
		// that was not recorded is not an attempt.
		o.undoWrite(name)
		return "", err
	}
	o.reservations[name] = &outboxEntry{
		name: name, size: int64(len(payload)), at: reservation.At, state: reservationStateReserved,
		requestID: event.RequestID, attempt: event.Attempt, attemptID: event.AttemptID,
	}
	o.bytes += int64(len(payload))
	return name, nil
}

// undoWrite removes a record whose write did not finish. The write of a
// record is committed by the flush of the directory; a record whose flush
// failed is not committed, so it is removed and the state of the spool and
// the disk agree again.
//
// The removal is best effort: a file system that refuses the removal keeps
// the record, and the error is visible in the state of the spool. A record
// that stays on the disk is recovered by the next run of the gateway, and
// the recovery decides what it is.
func (o *usageOutbox) undoWrite(name string) {
	if err := o.fs.remove(filepath.Join(o.dir, name)); err != nil && !os.IsNotExist(err) {
		o.noteStorageError(fmt.Sprintf("usage outbox file %s could not be undone: %v", name, err))
		return
	}
	if err := o.fs.syncDir(o.dir); err != nil {
		o.noteStorageError(fmt.Sprintf("usage outbox directory %s could not be flushed: %v", o.dir, err))
	}
}

// arm marks the reservation of an attempt that is about to reach a provider.
//
// The arming is the durable proof that the attempt may have reached the
// provider: it is written after the admission of the attempt and before the
// dispatch, so the recovery of a crash knows what the reservation means. A
// reservation becomes an ambiguous event only when the separate durable
// arm-confirmed marker is present. Armed content alone is an uncertain
// reservation: it may be the residue of a failed transition. A reservation
// that was never armed belongs to an attempt that never reached a provider.
//
// The arming is durable: the file is written, flushed, renamed and the
// directory is flushed. An arming that does not finish is an error the
// caller reports: the attempt is not dispatched, because a dispatch without
// the proof of the dispatch would lose the attempt in a crash.
//
// The real guarantee is asymmetric on purpose. A durable intent marker is
// written before the armed content. After the intent is durably removed, a
// separate confirmation marker is written and flushed before the provider is
// called. Recovery promotes a reservation only when that confirmation is
// valid. If any transition or cleanup step fails, armed content without a
// confirmation stays uncertain. A filesystem that loses a marker after
// acknowledging its own fsync cannot be repaired from the spool alone; the
// storage error and the surviving files are the operator signal, and this
// code does not claim a healthy state in that case.
func (o *usageOutbox) arm(reservation string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	entry, known := o.reservations[reservation]
	if !known {
		return fmt.Errorf("usage outbox reservation %s is not in the spool", reservation)
	}
	return o.armLocked(reservation, entry)
}

// armLocked is the arming of a reservation with the lock of the spool held.
func (o *usageOutbox) armLocked(reservation string, entry *outboxEntry) error {
	payload, err := o.fs.readFile(filepath.Join(o.dir, reservation))
	if err != nil {
		o.storageErrors++
		o.lastError = fmt.Sprintf("usage outbox reservation %s could not be read: %v", reservation, err)
		return fmt.Errorf("usage outbox reservation %s could not be read: %w", reservation, err)
	}
	var current usageReservation
	if err := json.Unmarshal(payload, &current); err != nil {
		o.storageErrors++
		o.lastError = fmt.Sprintf("usage outbox reservation %s could not be read: %v", reservation, err)
		return fmt.Errorf("usage outbox reservation %s could not be read: %w", reservation, err)
	}
	if current.State == reservationStateArmed || current.State == "" {
		intent, intentErr := o.hasArmIntent(reservation, entry)
		if intentErr != nil {
			entry.state = reservationStateUncertain
			o.storageErrors++
			o.lastError = fmt.Sprintf("usage outbox reservation %s has an unreadable arm-intent marker: %v", reservation, intentErr)
			return fmt.Errorf("usage outbox reservation %s has an unreadable arm-intent marker: %w", reservation, intentErr)
		}
		if intent {
			entry.state = reservationStateUncertain
			return fmt.Errorf("usage outbox reservation %s has an unconfirmed arming transition", reservation)
		}
		return nil
	}
	if current.State == reservationStateUncertain {
		return fmt.Errorf("usage outbox reservation %s has an uncertain arming result", reservation)
	}
	current.State = reservationStateArmed
	armed, err := json.Marshal(current)
	if err != nil {
		o.storageErrors++
		o.lastError = fmt.Sprintf("usage outbox reservation %s could not be armed: %v", reservation, err)
		return fmt.Errorf("usage outbox reservation %s could not be armed: %w", reservation, err)
	}
	// The bound counts the result of the write: the arming replaces the
	// reservation of the same size, it does not add a record.
	used := o.actualBytesLocked()
	if o.maxBytes > 0 && used-entry.size+int64(len(armed)) > o.maxBytes {
		return fmt.Errorf("usage outbox holds %d bytes, the bound is %d", used, o.maxBytes)
	}
	intent := armIntentNameOfReservation(reservation)
	intentPayload, err := json.Marshal(armIntentMarker{
		ReservedAt: entry.at,
		StartedAt:  time.Now().UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		o.storageErrors++
		o.lastError = fmt.Sprintf("usage outbox reservation %s could not record the arming intent: %v", reservation, err)
		return fmt.Errorf("usage outbox reservation %s could not record the arming intent: %w", reservation, err)
	}
	intentResult, err := o.writeEventResult(intent, intentPayload)
	if err != nil {
		o.storageErrors++
		o.lastError = err.Error()
		if intentResult.renamed {
			entry.state = reservationStateUncertain
		}
		return fmt.Errorf("arm usage outbox reservation %s: %w", reservation, err)
	}
	result, err := o.writeEventResult(reservation, armed)
	if err != nil {
		o.storageErrors++
		o.lastError = err.Error()
		if result.renamed {
			o.bytes -= entry.size
			entry.size = int64(len(armed))
			o.bytes += entry.size
		}
		entry.state = reservationStateUncertain
		o.recordArmFailureLocked(reservation, entry, current)
		return fmt.Errorf("arm usage outbox reservation %s is uncertain: %w", reservation, err)
	}
	o.bytes -= entry.size
	entry.size = int64(len(armed))
	o.bytes += entry.size
	entry.state = reservationStateArmed

	// The intent marker is the durable veto. It is removed only after the
	// armed reservation is durable, and the removal is flushed before the
	// provider can be called. A failed removal keeps the attempt uncertain.
	if err := o.fs.remove(filepath.Join(o.dir, intent)); err != nil {
		o.storageErrors++
		o.lastError = fmt.Sprintf("usage outbox arming intent %s could not be removed: %v", intent, err)
		entry.state = reservationStateUncertain
		o.recordArmFailureLocked(reservation, entry, current)
		return fmt.Errorf("arm usage outbox reservation %s: arming intent could not be removed: %w", reservation, err)
	}
	if err := o.fs.syncDir(o.dir); err != nil {
		o.storageErrors++
		o.lastError = fmt.Sprintf("usage outbox directory %s could not be flushed: %v", o.dir, err)
		entry.state = reservationStateUncertain
		o.recordArmFailureLocked(reservation, entry, current)
		return fmt.Errorf("arm usage outbox reservation %s: arming intent could not be flushed: %w", reservation, err)
	}
	confirmed := armConfirmedNameOfReservation(reservation)
	confirmedPayload, err := json.Marshal(armConfirmedMarker{
		ReservedAt:  entry.at,
		ConfirmedAt: time.Now().UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		o.storageErrors++
		o.lastError = fmt.Sprintf("usage outbox reservation %s could not record the arming confirmation: %v", reservation, err)
		entry.state = reservationStateUncertain
		o.recordArmFailureLocked(reservation, entry, current)
		return fmt.Errorf("arm usage outbox reservation %s could not be confirmed: %w", reservation, err)
	}
	confirmedResult, err := o.writeEventResult(confirmed, confirmedPayload)
	if err != nil {
		o.storageErrors++
		o.lastError = err.Error()
		entry.state = reservationStateUncertain
		if confirmedResult.renamed {
			// A failed confirmation must not be promoted. Remove the visible
			// marker before recording the diagnostic uncertainty.
			if removeErr := o.fs.remove(filepath.Join(o.dir, confirmed)); removeErr != nil && !os.IsNotExist(removeErr) {
				o.storageErrors++
				o.lastError = fmt.Sprintf("usage outbox arming confirmation %s could not be removed: %v", confirmed, removeErr)
			}
		}
		o.recordArmFailureLocked(reservation, entry, current)
		return fmt.Errorf("arm usage outbox reservation %s could not be confirmed: %w", reservation, err)
	}
	return nil
}

// recordArmFailureLocked adds diagnostic evidence for an arming that returned
// an error. Recovery never promotes an attempt without a valid confirmation
// marker, so these writes only make the uncertain state easier for an
// operator to read. Their failure cannot turn the reservation into usage.
func (o *usageOutbox) recordArmFailureLocked(reservation string, entry *outboxEntry, current usageReservation) {
	marker := armFailedNameOfReservation(reservation)
	markerPayload, err := json.Marshal(armFailedMarker{
		ReservedAt: entry.at,
		FailedAt:   time.Now().UTC().Format(time.RFC3339Nano),
	})
	if err == nil {
		err = o.writeEvent(marker, markerPayload)
	}
	if err != nil {
		o.storageErrors++
		o.lastError = fmt.Sprintf("usage outbox reservation %s could not record the failed arming: %v", reservation, err)
	}

	current.State = reservationStateUncertain
	uncertain, err := json.Marshal(current)
	if err != nil {
		o.storageErrors++
		o.lastError = fmt.Sprintf("usage outbox reservation %s could not be marked uncertain: %v", reservation, err)
		return
	}
	result, err := o.writeEventResult(reservation, uncertain)
	if result.renamed {
		o.bytes -= entry.size
		entry.size = int64(len(uncertain))
		o.bytes += entry.size
	}
	if err != nil {
		o.storageErrors++
		o.lastError = fmt.Sprintf("usage outbox reservation %s could not be marked uncertain: %v", reservation, err)
	}
}

// commit replaces the reservation of an attempt with the event of the
// attempt and returns the name of the file of the event.
//
// The event is written before the reservation is removed: a crash between
// the two leaves both files on the disk, and the recovery keeps the event and
// drops the reservation. The attempt is never reported twice and never
// lost.
func (o *usageOutbox) commit(reservation string, event usageEvent) (string, error) {
	o.mu.Lock()
	name, err := o.commitLocked(reservation, event)
	o.mu.Unlock()
	o.publishRefusal()
	return name, err
}

// commitLocked is the commit of a reservation with the lock of the spool
// held.
func (o *usageOutbox) commitLocked(reservation string, event usageEvent) (string, error) {
	if event.Attempt <= 0 {
		// The attempt is the second half of the identity of the event. An
		// event without a real attempt number has no identity, so it is
		// refused instead of replacing the reservation of the attempt.
		return "", fmt.Errorf("the attempt of the usage event is %d, it must be a positive number", event.Attempt)
	}
	payload, err := json.Marshal(event)
	if err != nil {
		return "", fmt.Errorf("marshal usage event: %w", err)
	}
	name := eventFileName(event)
	reserved, hasReservation := o.reservations[reservation]
	reservedSize := int64(0)
	if hasReservation {
		reservedSize = reserved.size
		// The event replaces the reservation of one attempt, so it carries
		// the identity of that attempt. An event with another identity would
		// be delivered as the observation of another attempt, and the
		// Controller would attribute it to the wrong charge.
		if err := checkReservationIdentity(reserved, event); err != nil {
			return "", err
		}
	}
	old, known := o.pending[name]
	oldSize := int64(0)
	if known {
		oldSize = old.size
	}
	// The reservation is replaced by the event: the bound counts the result
	// of the replacement, not the sum of the two, and the replacement needs
	// no free slot.
	used := o.actualBytesLocked()
	if o.maxBytes > 0 && used-reservedSize-oldSize+int64(len(payload)) > o.maxBytes {
		o.noteRefusal(reasonMaxBytes)
		return "", fmt.Errorf("usage outbox holds %d bytes, the bound is %d", used, o.maxBytes)
	}
	// The write of the terminal event is the point of the crash matrix that
	// kills the gateway inside the write: the content of the event is
	// durable and the file does not carry the name of the record yet.
	result, err := o.writeEventResultAt(crashDuringEventWrite, name, payload)
	if err != nil {
		o.storageErrors++
		o.lastError = err.Error()
		if result.renamed {
			// The event name is visible but its directory flush failed. It is
			// not a durable pending record; remove it so recovery cannot
			// deliver a commit that the callback refused.
			if removeErr := o.fs.remove(filepath.Join(o.dir, name)); removeErr != nil && !os.IsNotExist(removeErr) {
				o.storageErrors++
				o.lastError = fmt.Sprintf("usage outbox event %s from a failed commit could not be removed: %v", name, removeErr)
			}
		}
		return "", err
	}
	// The event is on the disk: it waits for the delivery from now on,
	// whatever happens to the reservation. An event that is not in the state
	// of the spool is an event nobody delivers.
	if known {
		o.bytes -= oldSize
	}
	o.pending[name] = &outboxEntry{name: name, size: int64(len(payload))}
	o.bytes += int64(len(payload))
	if !hasReservation {
		return name, nil
	}
	// The crash point of the proof of the crash matrix: the event of the
	// attempt is a durable pending record and the reservation of the attempt
	// is still on the disk. A crash here leaves both files behind, and the
	// recovery keeps the event and drops the reservation: the attempt is
	// reported once and never twice.
	crashPoint(crashAfterEventWrite)
	// The reservation leaves the spool. The removal is durable: the
	// directory is flushed after it, so a crash cannot bring the reservation
	// back and turn a reported attempt into an ambiguous one.
	if err := o.dropReservation(reservation, reserved); err != nil {
		o.storageErrors++
		o.lastError = err.Error()
		// The event stays pending and the delivery sees it. The caller knows
		// that the commit did not finish, so it may try again.
		return name, err
	}
	return name, nil
}

// checkReservationIdentity compares the identity of a reservation with the
// identity of the event that replaces it.
//
// The identity of an attempt is the pair of the request and the attempt, and
// the identity of the admission is the attempt id the Controller charged the
// attempt with. The event of an attempt carries both, from the reservation to
// the row of the Controller, so the two halves of the identity meet in one
// record. An event that carries another identity is refused: it would be
// delivered as the observation of an attempt nobody charged.
//
// A reservation without an attempt id belongs to a gateway that did not know
// about it, and the identity of the admission cannot be compared then. The
// identity of the attempt is always compared.
//
// A reservation with an attempt id was charged by the Controller under that
// id, so the event that replaces it must carry the same id. An event
// without an id is refused as well: the Controller would count an
// observation it cannot attribute to the charge it holds.
func checkReservationIdentity(reservation *outboxEntry, event usageEvent) error {
	if reservation.requestID == "" && reservation.attempt == 0 {
		// The identity of the reservation is unknown, so there is nothing to
		// compare. The name of the record still carries the identity of the
		// attempt, and the recovery checks it.
		return nil
	}
	if reservation.requestID != event.RequestID || reservation.attempt != event.Attempt {
		return fmt.Errorf("usage outbox reservation %s belongs to another attempt", reservation.name)
	}
	if reservation.attemptID != "" {
		if event.AttemptID == "" {
			return fmt.Errorf("usage outbox reservation %s was admitted as %q, the event carries no admission", reservation.name, reservation.attemptID)
		}
		if reservation.attemptID != event.AttemptID {
			return fmt.Errorf("usage outbox reservation %s belongs to another admission", reservation.name)
		}
	}
	return nil
}

// markCommitFailed makes a reservation whose terminal event did not become a
// durable pending record visibly uncertain. It is called by the request
// callback, never from the delivery flusher.
func (o *usageOutbox) markCommitFailed(reservation string, cause error) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	entry, known := o.reservations[reservation]
	if !known {
		return fmt.Errorf("usage outbox reservation %s is not in the spool", reservation)
	}
	marker := commitFailedNameOfReservation(reservation)
	payload, err := json.Marshal(commitFailedMarker{
		ReservedAt: entry.at,
		FailedAt:   time.Now().UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		return fmt.Errorf("marshal commit-failed marker: %w", err)
	}
	if err := o.writeEvent(marker, payload); err != nil {
		o.storageErrors++
		o.lastError = fmt.Sprintf("usage outbox reservation %s could not record the failed commit: %v", reservation, err)
		return err
	}
	raw, readErr := o.fs.readFile(filepath.Join(o.dir, reservation))
	if readErr != nil {
		entry.state = reservationStateUncertain
		o.storageErrors++
		o.lastError = fmt.Sprintf("usage outbox reservation %s could not be read after a failed commit: %v", reservation, readErr)
		return readErr
	}
	var current usageReservation
	if unmarshalErr := json.Unmarshal(raw, &current); unmarshalErr != nil {
		entry.state = reservationStateUncertain
		o.storageErrors++
		o.lastError = fmt.Sprintf("usage outbox reservation %s could not be read after a failed commit: %v", reservation, unmarshalErr)
		return unmarshalErr
	}
	current.State = reservationStateUncertain
	encoded, err := json.Marshal(current)
	if err != nil {
		return err
	}
	result, writeErr := o.writeEventResult(reservation, encoded)
	if result.renamed {
		o.bytes -= entry.size
		entry.size = int64(len(encoded))
		o.bytes += entry.size
	}
	entry.state = reservationStateUncertain
	o.storageErrors++
	o.lastError = fmt.Sprintf("usage outbox reservation %s commit failed: %v", reservation, cause)
	return writeErr
}

// release drops the reservation of an attempt that never reached a
// provider. The attempt did not happen, so there is nothing to report and
// the reservation must not stay in the spool.
//
// The release is durable. The marker of the release is written before the
// reservation is removed, so a crash between the two steps cannot turn an
// attempt that never reached a provider into an ambiguous usage event: the
// recovery finds the marker and drops the reservation instead of reporting
// it.
func (o *usageOutbox) release(reservation string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	entry, known := o.reservations[reservation]
	if !known {
		return nil
	}
	return o.releaseLocked(reservation, entry)
}

// releaseLocked is the release of a reservation with the lock of the spool
// held.
//
// The release marker is the durable proof that the attempt never reached a
// provider. It is written before the reservation is removed. If the marker
// itself cannot be written, the reservation is left in place: removing it
// would make the current directory look released while a crash could bring
// an armed reservation back as an ambiguous usage event.
func (o *usageOutbox) releaseLocked(reservation string, entry *outboxEntry) error {
	marker := releasedNameOfReservation(reservation)
	markerPayload, err := json.Marshal(releasedMarker{
		ReservedAt: entry.at,
		ReleasedAt: time.Now().UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		o.storageErrors++
		o.lastError = fmt.Sprintf("usage outbox reservation %s could not be released: %v", reservation, err)
		return fmt.Errorf("usage outbox reservation %s could not be released: %w", reservation, err)
	}
	if err := o.writeEvent(marker, markerPayload); err != nil {
		o.storageErrors++
		o.lastError = fmt.Sprintf("usage outbox reservation %s could not be released: %v", reservation, err)
		return fmt.Errorf("usage outbox reservation %s could not be released: %w", reservation, err)
	}
	if err := o.fs.remove(filepath.Join(o.dir, reservation)); err != nil && !os.IsNotExist(err) {
		o.storageErrors++
		o.lastError = fmt.Sprintf("usage outbox reservation %s could not be removed: %v", reservation, err)
		return fmt.Errorf("usage outbox reservation %s could not be removed: %w", reservation, err)
	}
	if err := o.fs.syncDir(o.dir); err != nil {
		// The reservation is gone from the current directory and the durable
		// marker protects it if the removal comes back after a crash.
		o.storageErrors++
		o.lastError = fmt.Sprintf("usage outbox directory %s could not be flushed: %v", o.dir, err)
		o.bytes -= entry.size
		delete(o.reservations, reservation)
		return fmt.Errorf("usage outbox directory %s could not be flushed: %w", o.dir, err)
	}
	o.bytes -= entry.size
	delete(o.reservations, reservation)

	// The markers are garbage once the reservation is gone. Their removal is
	// flushed too, but a marker that survives is ignored by recovery. A failed
	// cleanup stays visible without making a completed release look like an
	// attempt that reached a provider.
	cleanupFailed := o.removeReservationMarkers(reservation)
	if err := o.fs.syncDir(o.dir); err != nil {
		o.storageErrors++
		o.lastError = fmt.Sprintf("usage outbox directory %s could not be flushed: %v", o.dir, err)
		return fmt.Errorf("usage outbox directory %s could not be flushed: %w", o.dir, err)
	}
	if cleanupFailed {
		return fmt.Errorf("usage outbox reservation %s was released but its markers could not be removed", reservation)
	}
	return nil
}

// writeResult says how far a durable write got. A rename that succeeded but
// whose directory flush failed is visible in the current directory, so the
// caller can preserve that uncertainty instead of treating the old content
// as the state of the file.
type writeResult struct {
	renamed bool
}

// writeEvent writes the payload of a record durably: a temporary file that
// is flushed, renamed over the name of the record, and a directory that is
// flushed as well, so the rename itself survives a crash of the system.
func (o *usageOutbox) writeEvent(name string, payload []byte) error {
	_, err := o.writeEventResult(name, payload)
	return err
}

// writeEventResult is writeEvent with the state of the rename reported to
// the caller. The result matters for a rewrite: after a failed directory
// flush the old content may already be replaced.
func (o *usageOutbox) writeEventResult(name string, payload []byte) (writeResult, error) {
	return o.writeEventResultAt("", name, payload)
}

// writeEventResultAt is writeEventResult with a seam of the proof of the
// crash matrix. The seam is the point after the content of the record is
// durable in its temporary file and before the file carries the name of the
// record: a crash there leaves a record that was written and never named.
// The seam is empty for every write but the one of the proof, and it waits
// for nothing when it is empty.
func (o *usageOutbox) writeEventResultAt(seam string, name string, payload []byte) (writeResult, error) {
	var result writeResult
	// The name of the record is part of the name of the temporary file: a
	// temporary file that survives a crash says which record it carried, and
	// the tests can break the write of one record without breaking the
	// writes of the others.
	tmp, err := o.fs.createTemp(o.dir, tempPrefix+sanitizeName(name)+"-*")
	if err != nil {
		return result, fmt.Errorf("write usage event %s: %w", name, err)
	}
	tmpName := tmp.name()
	removeTemp := func() {
		if err := o.fs.remove(tmpName); err != nil && !os.IsNotExist(err) {
			o.storageErrors++
			o.lastError = fmt.Sprintf("usage outbox temporary file %s could not be removed: %v", tmpName, err)
		}
	}
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.close()
		removeTemp()
		return result, fmt.Errorf("write usage event %s: %w", name, err)
	}
	if err := tmp.sync(); err != nil {
		_ = tmp.close()
		removeTemp()
		return result, fmt.Errorf("flush usage event %s: %w", name, err)
	}
	if err := tmp.close(); err != nil {
		removeTemp()
		return result, fmt.Errorf("close usage event %s: %w", name, err)
	}
	if seam != "" {
		crashPoint(seam)
	}
	if err := o.fs.rename(tmpName, filepath.Join(o.dir, name)); err != nil {
		removeTemp()
		return result, fmt.Errorf("commit usage event %s: %w", name, err)
	}
	result.renamed = true
	if err := o.fs.syncDir(o.dir); err != nil {
		return result, fmt.Errorf("flush usage outbox directory %s: %w", o.dir, err)
	}
	return result, nil
}

// events returns the pending events of the spool, oldest name first.
func (o *usageOutbox) events() []spooledEvent {
	o.mu.Lock()
	names := make([]string, 0, len(o.pending))
	for name := range o.pending {
		names = append(names, name)
	}
	o.mu.Unlock()
	sort.Strings(names)

	events := make([]spooledEvent, 0, len(names))
	for _, name := range names {
		payload, err := o.fs.readFile(filepath.Join(o.dir, name))
		if err != nil {
			continue
		}
		events = append(events, spooledEvent{Name: name, Payload: payload})
	}
	return events
}

// remove drops an event from the spool. The event is delivered already, or it
// is a duplicate the Controller already holds.
//
// The file is removed first and the counters are updated only when the
// removal worked: an event whose file is still on the disk stays pending, so
// the spool does not lose sight of it and the health check does not call a
// spool with a leftover file an empty one. Only a real transition of a
// known event into a delivered one counts as a delivery.
func (o *usageOutbox) remove(name string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	entry, known := o.pending[name]
	if err := o.fs.remove(filepath.Join(o.dir, name)); err != nil && !os.IsNotExist(err) {
		o.storageErrors++
		o.lastError = fmt.Sprintf("usage outbox event %s could not be removed: %v", name, err)
		return fmt.Errorf("usage outbox event %s could not be removed: %w", name, err)
	}
	if known {
		o.bytes -= entry.size
		delete(o.pending, name)
		o.delivered++
	}
	// The removal is durable: the directory is flushed, so a crash cannot
	// bring the event back and report it a second time. The Controller
	// deduplicates the second report, but the spool does not need it.
	if err := o.fs.syncDir(o.dir); err != nil {
		o.storageErrors++
		o.lastError = fmt.Sprintf("usage outbox directory %s could not be flushed: %v", o.dir, err)
		return fmt.Errorf("usage outbox directory %s could not be flushed: %w", o.dir, err)
	}
	// The reservation of the same attempt, if it is still on the disk, is
	// garbage: the attempt is on record, and a reservation that comes back
	// after a crash must not become an ambiguous event of an attempt that is
	// already reported.
	o.dropSiblingReservation(name)
	return nil
}

// dropSiblingReservation removes the reservation of the same attempt as the
// event that leaves the spool. The reservation and the event of one attempt
// share their identity, so the reservation of a reported attempt is a
// leftover of the commit and never a second attempt.
func (o *usageOutbox) dropSiblingReservation(event string) {
	name := reservationNameOfEvent(event)
	entry, known := o.reservations[name]
	if !known {
		return
	}
	if err := o.releaseLocked(name, entry); err != nil {
		o.storageErrors++
		o.lastError = err.Error()
	}
}

// deadLetter moves an event the Controller refused for good out of the
// pending state. The file stays on the disk under the name of a dead letter
// with the reason of the refusal, so the event is not destroyed and the
// reason survives the restart of the gateway.
//
// The dead letter counts in the bound of the spool like any other record: a
// spool that moves its events to the dead letters one by one must not grow
// past the bound it promised.
func (o *usageOutbox) deadLetter(name string, reason string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	entry, known := o.pending[name]
	if !known {
		return nil
	}
	payload, err := o.fs.readFile(filepath.Join(o.dir, name))
	if err != nil {
		o.storageErrors++
		o.lastError = fmt.Sprintf("usage outbox event %s could not be read: %v", name, err)
		return fmt.Errorf("usage outbox event %s could not be read: %w", name, err)
	}
	deadName := deadFileName(name)
	wrapper, err := json.Marshal(map[string]any{
		"reason": reason,
		"at":     time.Now().UTC().Format(time.RFC3339),
		"event":  json.RawMessage(payload),
	})
	if err != nil {
		o.storageErrors++
		o.lastError = fmt.Sprintf("usage outbox event %s could not be written: %v", name, err)
		return fmt.Errorf("usage outbox event %s could not be written: %w", name, err)
	}
	deadSize := int64(len(wrapper))
	if existing, known := o.dead[deadName]; known {
		deadSize = existing.size
	}
	// The bound counts the dead letter: the event leaves the pending state,
	// but its bytes stay in the spool.
	used := o.actualBytesLocked()
	if o.maxBytes > 0 && used-entry.size+deadSize > o.maxBytes {
		o.storageErrors++
		o.lastError = fmt.Sprintf("usage outbox holds %d bytes, the bound is %d", used, o.maxBytes)
		return fmt.Errorf("usage outbox holds %d bytes, the bound is %d", used, o.maxBytes)
	}
	result, err := o.writeEventResult(deadName, wrapper)
	if err != nil && !result.renamed {
		o.storageErrors++
		o.lastError = err.Error()
		return err
	}
	// The dead letter is on the disk: it is a record of the spool from now
	// on, and the refusal of the Controller stays visible even if the event
	// cannot be removed yet.
	if _, known := o.dead[deadName]; !known {
		o.dead[deadName] = &outboxEntry{name: deadName, size: deadSize, reason: reason}
		o.bytes += deadSize
	}
	if err != nil {
		o.storageErrors++
		o.lastError = err.Error()
		// The dead letter is visible and accounted for. The pending event is
		// kept until the removal or the next recovery resolves the pair.
		return err
	}
	if err := o.fs.remove(filepath.Join(o.dir, name)); err != nil && !os.IsNotExist(err) {
		o.storageErrors++
		o.lastError = fmt.Sprintf("usage outbox event %s could not be removed: %v", name, err)
		// The dead letter is on the disk and the event is still there: the
		// recovery prefers the dead letter and removes the event, so the
		// refusal is never delivered again.
		return fmt.Errorf("usage outbox event %s could not be removed: %w", name, err)
	}
	if err := o.fs.syncDir(o.dir); err != nil {
		o.storageErrors++
		o.lastError = fmt.Sprintf("usage outbox directory %s could not be flushed: %v", o.dir, err)
		return fmt.Errorf("usage outbox directory %s could not be flushed: %w", o.dir, err)
	}
	o.bytes -= entry.size
	delete(o.pending, name)
	return nil
}

// counts returns the number of the pending events and their total size.
func (o *usageOutbox) counts() (int, int64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.pending), o.bytes
}

// endCycle records the result of a cycle of the spool.
//
// A clean cycle clears the error of the previous cycle. A refusal of the
// Controller, a quarantined file and an error of the file system are not
// cleared: they are the state of the spool, not the state of a cycle, and
// they need an operator.
func (o *usageOutbox) endCycle(cycleError string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if cycleError != "" {
		o.lastError = cycleError
		return
	}
	if len(o.dead) > 0 || len(o.corrupt) > 0 || o.hasUncertainLocked() || o.storageErrors > 0 || o.recoveryErrors > 0 {
		return
	}
	o.lastError = ""
}

// hasUncertainLocked reports whether a reservation has an unresolved arming
// transition. The caller holds the lock.
func (o *usageOutbox) hasUncertainLocked() bool {
	for _, entry := range o.reservations {
		if entry.state == reservationStateUncertain {
			return true
		}
	}
	return false
}

// status is the state of the spool.
func (o *usageOutbox) status() outboxStatus {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.actualBytesLocked()
	reasons := make([]string, 0, len(o.dead))
	for _, entry := range o.dead {
		reasons = append(reasons, entry.reason)
	}
	uncertain := 0
	for _, entry := range o.reservations {
		if entry.state == reservationStateUncertain {
			uncertain++
		}
	}
	sort.Strings(reasons)
	now := time.Now().UTC()
	state := outboxStatus{
		Pending:        len(o.pending),
		Delivered:      o.delivered,
		DeadLetter:     len(o.dead),
		Corrupt:        len(o.corrupt),
		Reservations:   len(o.reservations),
		Uncertain:      uncertain,
		Bytes:          o.bytes,
		StorageErrors:  o.storageErrors,
		RecoveryErrors: o.recoveryErrors,
		Refused:        o.refused,
		RefusedReason:  o.refusedReason,
		LastError:      o.lastError,
		DeadReasons:    reasons,
		UpdatedAt:      now.Format(time.RFC3339),
		UpdatedAtUnix:  now.Unix(),
	}
	if !o.lastDelivery.IsZero() {
		state.LastDelivery = o.lastDelivery.UTC().Format(time.RFC3339)
	}
	// The code of the state is the code of the first thing that needs an
	// operator, in the order of what an operator has to look at first. The
	// spool is healthy when it holds nothing that needs an operator, and the
	// code says which one it is not.
	//
	// A refusal comes first: a record the spool refused is a usage event that
	// was never recorded, and the loss of an event is worse than the events
	// that wait, than a file that needs an operator and than a cycle that
	// failed. The count of the refusals is never reset, so the code of the
	// refusal stays until the operator looks at the spool.
	state.Reason = reasonOK
	switch {
	case state.Refused > 0:
		state.Reason = refusalReason(state.RefusedReason)
	case state.DeadLetter > 0:
		state.Reason = reasonDeadLetter
	case state.Corrupt > 0:
		state.Reason = reasonCorrupt
	case state.Uncertain > 0:
		state.Reason = reasonUncertain
	case state.StorageErrors > 0:
		state.Reason = reasonStorageError
	case state.RecoveryErrors > 0:
		state.Reason = reasonRecoveryError
	case state.Pending > 0:
		state.Reason = reasonBacklog
	case state.LastError != "":
		state.Reason = reasonDeliveryError
	}
	state.Healthy = state.Reason == reasonOK
	return state
}

// metricsText renders the state of the spool as a Prometheus textfile
// collector document. Every counter of the status file has a counterpart
// with the same meaning and the same unit; the file carries no payload.
func (o *usageOutbox) metricsText(state outboxStatus) string {
	var b strings.Builder
	b.WriteString("# HELP usage_outbox_pending Events waiting for delivery.\n")
	b.WriteString("# TYPE usage_outbox_pending gauge\n")
	fmt.Fprintf(&b, "usage_outbox_pending %d\n", state.Pending)
	b.WriteString("# HELP usage_outbox_delivered Events accepted by the Controller.\n")
	b.WriteString("# TYPE usage_outbox_delivered counter\n")
	fmt.Fprintf(&b, "usage_outbox_delivered %d\n", state.Delivered)
	b.WriteString("# HELP usage_outbox_dead_letter Events refused by the Controller for good.\n")
	b.WriteString("# TYPE usage_outbox_dead_letter gauge\n")
	fmt.Fprintf(&b, "usage_outbox_dead_letter %d\n", state.DeadLetter)
	b.WriteString("# HELP usage_outbox_corrupt Files the spool could not read.\n")
	b.WriteString("# TYPE usage_outbox_corrupt gauge\n")
	fmt.Fprintf(&b, "usage_outbox_corrupt %d\n", state.Corrupt)
	b.WriteString("# HELP usage_outbox_reservations Attempts reserved and not ended.\n")
	b.WriteString("# TYPE usage_outbox_reservations gauge\n")
	fmt.Fprintf(&b, "usage_outbox_reservations %d\n", state.Reservations)
	b.WriteString("# HELP usage_outbox_uncertain Reservations whose arming could not be established.\n")
	b.WriteString("# TYPE usage_outbox_uncertain gauge\n")
	fmt.Fprintf(&b, "usage_outbox_uncertain %d\n", state.Uncertain)
	b.WriteString("# HELP usage_outbox_bytes Total size of the records the spool keeps.\n")
	b.WriteString("# TYPE usage_outbox_bytes gauge\n")
	fmt.Fprintf(&b, "usage_outbox_bytes %d\n", state.Bytes)
	b.WriteString("# HELP usage_outbox_storage_errors Errors of the file system of the spool.\n")
	b.WriteString("# TYPE usage_outbox_storage_errors counter\n")
	fmt.Fprintf(&b, "usage_outbox_storage_errors %d\n", state.StorageErrors)
	b.WriteString("# HELP usage_outbox_recovery_errors Errors of the recovery operations.\n")
	b.WriteString("# TYPE usage_outbox_recovery_errors counter\n")
	fmt.Fprintf(&b, "usage_outbox_recovery_errors %d\n", state.RecoveryErrors)
	b.WriteString("# HELP usage_outbox_healthy Whether the spool is healthy.\n")
	b.WriteString("# TYPE usage_outbox_healthy gauge\n")
	healthy := 0
	if state.Healthy {
		healthy = 1
	}
	fmt.Fprintf(&b, "usage_outbox_healthy %d\n", healthy)
	lastDeliveryUnix := int64(0)
	if state.LastDelivery != "" {
		if parsed, err := time.Parse(time.RFC3339, state.LastDelivery); err == nil {
			lastDeliveryUnix = parsed.Unix()
		}
	}
	b.WriteString("# HELP usage_outbox_last_delivery_at Moment of the last successful delivery.\n")
	b.WriteString("# TYPE usage_outbox_last_delivery_at gauge\n")
	fmt.Fprintf(&b, "usage_outbox_last_delivery_at %d\n", lastDeliveryUnix)
	b.WriteString("# HELP usage_outbox_updated_at_unix Moment the state was written.\n")
	b.WriteString("# TYPE usage_outbox_updated_at_unix gauge\n")
	fmt.Fprintf(&b, "usage_outbox_updated_at_unix %d\n", state.UpdatedAtUnix)
	if state.LastError != "" {
		b.WriteString("# HELP usage_outbox_last_error Last error of the spool.\n")
		b.WriteString("# TYPE usage_outbox_last_error gauge\n")
		// LastError is free text for operators; the metric carries only a
		// stable reason code, never the text or any path or payload.
		fmt.Fprintf(&b, "usage_outbox_last_error{reason=%q} 1\n", "spool_error")
	}
	return b.String()
}

// failStatus makes a failed status publication visible to the health check:
// the old files are withdrawn and the marker names the failure. Every failure
// after the state is sampled takes this path, including a failed directory
// flush after both files were written.
func (o *usageOutbox) failStatus(cause error, detail string) error {
	o.mu.Lock()
	o.storageErrors++
	o.lastError = detail
	o.mu.Unlock()
	for _, name := range []string{statusName, metricsName} {
		if removeErr := o.fs.remove(filepath.Join(o.dir, name)); removeErr != nil && !os.IsNotExist(removeErr) {
			o.noteStorageError(fmt.Sprintf("usage outbox stale %s could not be removed: %v", name, removeErr))
		}
	}
	if markerErr := o.writeEvent(statusErrorName, []byte(cause.Error())); markerErr != nil {
		fmt.Fprintf(os.Stderr, "quota-decision: usage outbox status marker could not be written: %v\n", markerErr)
	}
	return cause
}

// refusalReason is the code of the state of a spool that refused a record.
// The code of the bound is the code of the state: an operator has to know
// which bound of the spool was reached. A code that is not known falls back
// to the generic code of a refusal, so the state of the spool is never
// reported as the healthy one.
func refusalReason(code string) string {
	switch code {
	case reasonMaxEvents, reasonMaxBytes:
		return code
	default:
		return reasonRefused
	}

}

// writeStatus records the state of the spool in the status file of the
// directory. The file is the evidence a health check reads: a backlog that
// grows is a gateway that is losing its usage events, and a dead letter is a
// usage event the Controller refused for good.
//
// A failed write leaves the old file on the disk, and the old file says the
// spool was healthy. The marker of the failed write is what tells the health
// check that the file is not the state of the spool any more.
func (o *usageOutbox) writeStatus() error {
	// The publication is a sequence of file operations, and it is one
	// sequence: the state that is written, the marker that is withdrawn and
	// the metrics that are written belong to the same moment. The lock is
	// taken before the state is read, so a publication that waits for the
	// lock reads the state of the spool after the publication it waited for,
	// and it never writes a state that is older than the one on the disk.
	//
	// The lock of the spool is not held while the files are written: the
	// state is read under that lock and the disk is slow on its own.
	o.publishMu.Lock()
	defer o.publishMu.Unlock()
	state := o.status()
	payload, err := json.Marshal(state)
	if err != nil {
		return err
	}
	// The status file is written the way an event is written: a temporary
	// file that is flushed and renamed. A health check that reads a half
	// written file must not see a state that was never one.
	if err := o.writeEvent(statusName, payload); err != nil {
		return o.failStatus(err, err.Error())
	}
	if err := o.fs.remove(filepath.Join(o.dir, statusErrorName)); err != nil && !os.IsNotExist(err) {
		o.mu.Lock()
		o.storageErrors++
		o.lastError = fmt.Sprintf("usage outbox status marker could not be removed: %v", err)
		o.mu.Unlock()
		return err
	}
	if err := o.writeEvent(metricsName, []byte(o.metricsText(state))); err != nil {
		return o.failStatus(err, fmt.Sprintf("usage outbox metrics could not be written: %v", err))
	}
	if err := o.fs.syncDir(o.dir); err != nil {
		return o.failStatus(err, fmt.Sprintf("usage outbox directory %s could not be flushed after status: %v", o.dir, err))
	}
	// The state of the spool is on the disk now, and the count of the
	// refusals it carries is the count the operator sees.
	o.publishedRefused = state.Refused
	return nil
}

// noteDelivery records a successful delivery, so the state of the spool says
// when the last delivery happened.
func (o *usageOutbox) noteDelivery() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.lastDelivery = time.Now()
}

// eventFileName is the name of the file of one event. The name carries the
// request id and the attempt, so a second delivery of the same attempt
// replaces the first one instead of adding a copy, and the hash keeps two
// different request ids apart after the name is sanitized.
func eventFileName(event usageEvent) string {
	return fmt.Sprintf("%s%s-%d-%s.json", eventPrefix, sanitizeName(event.RequestID), event.Attempt, identityHash(event.RequestID))
}

// reservationFileName is the name of the file of the reservation of an
// attempt. It carries the same identity as the event of the attempt, so the
// reservation and the event of one attempt are found together.
func reservationFileName(event usageEvent) string {
	return fmt.Sprintf("%s%s-%d-%s.json", resvPrefix, sanitizeName(event.RequestID), event.Attempt, identityHash(event.RequestID))
}

// deadFileName is the name of the file of a dead-letter event.
func deadFileName(name string) string {
	return deadPrefix + strings.TrimPrefix(name, eventPrefix)
}

// reservationNameOfEvent is the name of the file of the reservation of the
// attempt of an event. The reservation and the event of one attempt share
// their identity, so the reservation of a reported attempt is found by the
// name of its event.
func reservationNameOfEvent(name string) string {
	return resvPrefix + strings.TrimPrefix(name, eventPrefix)
}

// releasedNameOfReservation is the name of the marker of a released
// reservation. The marker carries the identity of the attempt, so the
// recovery finds it by the name of the reservation.
func releasedNameOfReservation(name string) string {
	return releasedPrefix + strings.TrimPrefix(name, resvPrefix)
}

// armFailedNameOfReservation is the name of the marker of a failed arming.
func armFailedNameOfReservation(name string) string {
	return armFailedPrefix + strings.TrimPrefix(name, resvPrefix)
}

// armIntentNameOfReservation is the name of the durable veto of an arming
// transition.
func armIntentNameOfReservation(name string) string {
	return armIntentPrefix + strings.TrimPrefix(name, resvPrefix)
}

// armConfirmedNameOfReservation is the name of the durable confirmation.
func armConfirmedNameOfReservation(name string) string {
	return armConfirmedPrefix + strings.TrimPrefix(name, resvPrefix)
}

// commitFailedNameOfReservation is the name of the failed-commit marker.
func commitFailedNameOfReservation(name string) string {
	return commitFailedPrefix + strings.TrimPrefix(name, resvPrefix)
}

// reservationNameOfReleasedMarker maps a release marker back to the
// reservation it protects.
func reservationNameOfReleasedMarker(name string) string {
	return resvPrefix + strings.TrimPrefix(name, releasedPrefix)
}

// reservationNameOfArmFailedMarker maps a failed-arm marker back to the
// reservation it protects.
func reservationNameOfArmFailedMarker(name string) string {
	return resvPrefix + strings.TrimPrefix(name, armFailedPrefix)
}

// reservationNameOfArmIntentMarker maps an arming-intent marker back to the
// reservation it protects.
func reservationNameOfArmIntentMarker(name string) string {
	return resvPrefix + strings.TrimPrefix(name, armIntentPrefix)
}

// reservationNameOfArmConfirmedMarker maps a confirmation marker back to the
// reservation it protects.
func reservationNameOfArmConfirmedMarker(name string) string {
	return resvPrefix + strings.TrimPrefix(name, armConfirmedPrefix)
}

// reservationNameOfCommitFailedMarker maps a failed-commit marker back to the
// reservation it protects.
func reservationNameOfCommitFailedMarker(name string) string {
	return resvPrefix + strings.TrimPrefix(name, commitFailedPrefix)
}

// identityHash is the short hash of the request id. It is the part of the
// name of a file that makes the identity of the event verifiable: a file
// whose content does not match its name is not the event it claims to be.
func identityHash(requestID string) string {
	sum := sha256.Sum256([]byte(requestID))
	return hex.EncodeToString(sum[:4])
}

// identityMatches reports whether the name of a file and the event it holds
// carry the same identity. A file whose name and content disagree is not
// delivered: the Controller would attribute the event to another request.
func identityMatches(name string, event usageEvent) bool {
	attemptNo, hash, ok := eventIdentity(name)
	if !ok {
		return false
	}
	return attemptNo == event.Attempt && hash == identityHash(event.RequestID)
}

// reservationIdentityMatches reports whether the name of a reservation and
// the reservation it holds carry the same identity. The name of a
// reservation carries the request id, the attempt and the hash of the
// request id, so a file whose content does not match its name is not the
// reservation it claims to be: it is never converted into an event, because
// the event would carry an identity it does not own.
func reservationIdentityMatches(name string, reservation usageReservation) bool {
	if reservation.RequestID == "" || reservation.Attempt <= 0 {
		return false
	}
	want := reservationFileName(usageEvent{RequestID: reservation.RequestID, Attempt: reservation.Attempt})
	return want == name
}

// sameIdentity reports whether two files of the spool carry the same
// identity: the same request id and the same attempt.
func sameIdentity(left string, right string) bool {
	leftAttempt, leftHash, leftOK := eventIdentity(left)
	rightAttempt, rightHash, rightOK := eventIdentity(right)
	return leftOK && rightOK && leftAttempt == rightAttempt && leftHash == rightHash
}

// eventIdentity reads the attempt and the hash of the request id out of the
// name of a file. The name is <id>-<attempt>-<hash>: the id may carry
// dashes, so the attempt and the hash are read from the end.
func eventIdentity(name string) (int, string, bool) {
	for _, prefix := range []string{eventPrefix, deadPrefix, resvPrefix} {
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		rest := strings.TrimPrefix(name, prefix)
		if !strings.HasSuffix(rest, ".json") || len(rest) <= len(".json") {
			return 0, "", false
		}
		parts := strings.Split(strings.TrimSuffix(rest, ".json"), "-")
		if len(parts) < 3 {
			return 0, "", false
		}
		attemptNo, err := strconv.Atoi(parts[len(parts)-2])
		if err != nil {
			return 0, "", false
		}
		hash := parts[len(parts)-1]
		if len(hash) != 8 {
			return 0, "", false
		}
		if _, err := hex.DecodeString(hash); err != nil {
			return 0, "", false
		}
		return attemptNo, hash, true
	}
	return 0, "", false
}

// isEventName reports whether the name is the name of an event. The check is
// strict: the name of a temporary file or of a file of another kind is not
// the name of an event.
func isEventName(name string) bool {
	if !strings.HasPrefix(name, eventPrefix) {
		return false
	}
	_, _, ok := eventIdentity(name)
	return ok
}

// isDeadName reports whether the name is the name of a dead-letter event.
func isDeadName(name string) bool {
	if !strings.HasPrefix(name, deadPrefix) {
		return false
	}
	_, _, ok := eventIdentity(name)
	return ok
}

// isCorruptName reports whether the name is the name of a quarantined file.
func isCorruptName(name string) bool {
	return strings.HasPrefix(name, corruptPrefix)
}

// sanitizeName keeps the characters that are safe in a file name and
// replaces everything else. The identity of the event is carried by the
// hash of the id, so a lossy name loses nothing.
func sanitizeName(name string) string {
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() > 64 {
		return b.String()[:64]
	}
	return b.String()
}

// startOutboxFlusher starts the background retry of the spooled events.
//
// The retry is what makes the delivery durable: an event the Controller did
// not accept in the request path stays in the spool and is delivered again
// until it is accepted, so the event survives a Controller that is down and
// a gateway that restarts.
func (p *Plugin) startOutboxFlusher() {
	if p.outbox == nil {
		return
	}
	p.flushStop = make(chan struct{})
	p.flushDone = make(chan struct{})
	p.flushWake = make(chan struct{}, 1)
	p.flushCtx, p.flushCancel = context.WithCancel(context.Background())
	interval := time.Duration(p.cfg.UsageOutboxFlushSeconds * float64(time.Second))
	if interval <= 0 {
		interval = defaultOutboxFlushInterval
	}
	go func() {
		defer close(p.flushDone)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-p.flushStop:
				return
			case <-ticker.C:
				p.flushOutboxContext(p.flushCtx)
			case <-p.flushWake:
				p.flushOutboxContext(p.flushCtx)
			}
		}
	}()
}

// kickFlusher asks the single background sender to run soon without blocking
// the request callback.
func (p *Plugin) kickFlusher() {
	if p.flushWake == nil {
		return
	}
	select {
	case p.flushWake <- struct{}{}:
	default:
	}
}

// flushOutbox delivers the pending events of the spool once.
//
// An event the Controller accepts leaves the spool. An event the Controller
// already holds leaves the spool too: the event is not lost, so the delivery
// is a success for the accounting. An event the Controller refuses as it is
// leaves the pending state but stays on the disk as a dead letter with the
// reason of the refusal: it will never be accepted, and a spool that destroys
// it would turn a refusal into a silent loss. An event whose delivery failed
// in a way that may succeed later stays in the spool and is tried again in
// the next cycle.
func (p *Plugin) flushOutbox() {
	p.flushOutboxContext(context.Background())
}

func (p *Plugin) flushOutboxContext(ctx context.Context) {
	if p.outbox == nil {
		return
	}
	cycleError := ""
	for _, event := range p.outbox.events() {
		if ctx.Err() != nil {
			return
		}
		var report usageEvent
		if err := json.Unmarshal(event.Payload, &report); err != nil || report.RequestID == "" {
			// The file is not an event. It is kept under a name that says so,
			// so the operator sees what was lost instead of finding a gap.
			cycleError = fmt.Sprintf("usage outbox file %s is unreadable", event.Name)
			if err := p.outbox.quarantine(event.Name); err != nil {
				cycleError = err.Error()
			}
			continue
		}
		switch p.deliverUsage(ctx, report) {
		case usageDelivered, usageDuplicate:
			if err := p.outbox.remove(event.Name); err != nil {
				cycleError = err.Error()
				continue
			}
			p.outbox.noteDelivery()
		case usageTerminal:
			reason := fmt.Sprintf("usage event request_id=%s attempt=%d was refused by the controller", report.RequestID, report.Attempt)
			if err := p.outbox.deadLetter(event.Name, reason); err != nil {
				cycleError = err.Error()
				continue
			}
			cycleError = reason
			fmt.Fprintf(os.Stderr, "quota-decision: %s\n", reason)
		default:
			cycleError = fmt.Sprintf("usage event request_id=%s attempt=%d was not delivered", report.RequestID, report.Attempt)
		}
	}
	pending, _ := p.outbox.counts()
	if pending > 0 {
		fmt.Fprintf(os.Stderr, "quota-decision: usage outbox backlog of %d events\n", pending)
	}
	p.outbox.endCycle(cycleError)
	if err := p.outbox.writeStatus(); err != nil {
		fmt.Fprintf(os.Stderr, "quota-decision: usage outbox status could not be written: %v\n", err)
	}
}
