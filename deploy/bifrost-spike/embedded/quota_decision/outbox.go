package quota_decision

import (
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
	RequestID   string `json:"request_id"`
	Attempt     int    `json:"attempt"`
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
// The spool is bounded. The bound is on the number of events and on their
// total size, and it is enforced before an event is written: a spool that is
// full refuses the event and says so, so the loss is visible instead of
// silent. The Controller stays the only owner of the quota truth; the spool
// only carries the events to it.
//
// The spool has three states for an event:
//   - pending: the event waits for the delivery;
//   - delivered: the Controller acknowledged it, or it already holds it, and
//     the file is gone;
//   - dead-letter: the Controller refused the event for good. The file stays
//     on disk with the reason of the refusal, so the loss is visible and the
//     event is not destroyed.
type usageOutbox struct {
	dir       string
	maxEvents int
	maxBytes  int64
	fs        outboxFS

	mu            sync.Mutex
	pending       map[string]*outboxEntry
	dead          map[string]*outboxEntry
	bytes         int64
	delivered     int
	storageErrors int
	lastError     string
	lastDelivery  time.Time
}

// outboxStatus is the aggregated state of the spool. It is the evidence the
// health check of the container and the operator read: the backlog, the dead
// letters, the errors of the file system and the moment of the last
// successful delivery.
type outboxStatus struct {
	// Healthy is the readiness of the usage path: nothing waits for the
	// delivery, nothing was refused for good, and the file system of the
	// spool works. The liveness of the gateway is a different question, and
	// the health check of the gateway itself answers it.
	Healthy bool `json:"healthy"`
	// Pending is the number of the events that wait for the delivery.
	Pending int `json:"pending"`
	// Delivered is the number of the events the Controller accepted (or
	// already holds) since the gateway started.
	Delivered int `json:"delivered"`
	// DeadLetter is the number of the events the Controller refused for good.
	// They are kept on the disk, and they need an operator.
	DeadLetter int `json:"dead_letter"`
	// Bytes is the total size of the pending events.
	Bytes int64 `json:"bytes"`
	// StorageErrors is the number of the errors of the file system of the
	// spool since the gateway started. A spool that cannot write or cannot
	// remove is not a spool that works, and the count is never reset by a
	// later success: the operator has to look at it.
	StorageErrors int `json:"storage_errors"`
	// LastError is the last error of the spool. It is empty when the last
	// cycle of the spool was clean.
	LastError string `json:"last_error"`
	// LastDelivery is the moment of the last delivery the Controller
	// accepted.
	LastDelivery string `json:"last_delivery_at"`
	// DeadReasons are the reasons of the refusals of the Controller. They
	// survive the restart of the gateway: they are stored with the event.
	DeadReasons []string `json:"dead_letter_reasons"`
}

// outboxEntry is one event of the spool.
type outboxEntry struct {
	name   string
	size   int64
	reason string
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
	// what was lost and why.
	corruptPrefix = "corrupt-"
	// tempPrefix marks the temporary files of a write. A temporary file was
	// never committed, so it is removed by the recovery.
	tempPrefix = ".tmp-"
	// statusName is the file that carries the state of the spool, so the
	// health check of the container can see the backlog without asking the
	// gateway.
	statusName = "status.json"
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
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("usage outbox directory %s: %w", dir, err)
	}
	o := &usageOutbox{
		dir:       dir,
		maxEvents: maxEvents,
		maxBytes:  maxBytes,
		fs:        fs,
		pending:   map[string]*outboxEntry{},
		dead:      map[string]*outboxEntry{},
	}
	if err := o.recover(); err != nil {
		return nil, err
	}
	return o, nil
}

// recover takes over the files of a previous run of the gateway.
//
// Only the files whose name is exactly the name of an event are taken over.
// A temporary file of a crash was never committed, so it is removed. A file
// that cannot be read is renamed, not deleted: the loss stays visible.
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
				o.noteStorageError(fmt.Sprintf("usage outbox temporary file %s could not be removed: %v", name, err))
			}
		case isEventName(name):
			size, err := o.fs.stat(filepath.Join(o.dir, name))
			if err != nil {
				o.noteStorageError(fmt.Sprintf("usage outbox event %s could not be read: %v", name, err))
				continue
			}
			payload, err := o.fs.readFile(filepath.Join(o.dir, name))
			if err != nil {
				o.noteStorageError(fmt.Sprintf("usage outbox event %s could not be read: %v", name, err))
				continue
			}
			var event usageEvent
			if err := json.Unmarshal(payload, &event); err != nil || event.RequestID == "" {
				// The file is not an event: it is kept under a name that says
				// so, and the operator sees what was lost.
				o.quarantine(name)
				continue
			}
			o.pending[name] = &outboxEntry{name: name, size: size}
			o.bytes += size
		case isDeadName(name):
			size, err := o.fs.stat(filepath.Join(o.dir, name))
			if err != nil {
				o.noteStorageError(fmt.Sprintf("usage outbox dead letter %s could not be read: %v", name, err))
				continue
			}
			dead, _ := o.deadEntry(name)
			o.dead[name] = dead
			_ = size
		}
	}
	return nil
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
func (o *usageOutbox) quarantine(name string) {
	target := filepath.Join(o.dir, corruptPrefix+name)
	if err := o.fs.rename(filepath.Join(o.dir, name), target); err != nil {
		o.noteStorageError(fmt.Sprintf("usage outbox file %s could not be quarantined: %v", name, err))
		return
	}
	o.noteStorageError(fmt.Sprintf("usage outbox file %s is unreadable and was kept as %s", name, corruptPrefix+name))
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
	payload, err := json.Marshal(event)
	if err != nil {
		return "", fmt.Errorf("marshal usage event: %w", err)
	}
	name := eventFileName(event)

	o.mu.Lock()
	defer o.mu.Unlock()

	old, known := o.pending[name]
	oldSize := int64(0)
	if known {
		oldSize = old.size
	}
	if !known {
		if o.maxEvents > 0 && len(o.pending)+len(o.dead) >= o.maxEvents {
			return "", fmt.Errorf("usage outbox holds %d events, the bound is %d", len(o.pending)+len(o.dead), o.maxEvents)
		}
	}
	// The bound is checked against the size the spool would have after the
	// write: a rewrite of an event that is already in the spool replaces the
	// old size, so the difference counts, not the whole payload.
	if o.maxBytes > 0 && o.bytes-oldSize+int64(len(payload)) > o.maxBytes {
		return "", fmt.Errorf("usage outbox holds %d bytes, the bound is %d", o.bytes, o.maxBytes)
	}

	if err := o.writeEvent(name, payload); err != nil {
		o.storageErrors++
		o.lastError = err.Error()
		return "", err
	}
	if known {
		o.bytes -= oldSize
	}
	o.pending[name] = &outboxEntry{name: name, size: int64(len(payload))}
	o.bytes += int64(len(payload))
	return name, nil
}

// writeEvent writes the payload of an event durably: a temporary file that
// is flushed, renamed over the name of the event, and a directory that is
// flushed as well, so the rename itself survives a crash of the system.
func (o *usageOutbox) writeEvent(name string, payload []byte) error {
	tmp, err := o.fs.createTemp(o.dir, tempPrefix+"*")
	if err != nil {
		return fmt.Errorf("write usage event %s: %w", name, err)
	}
	tmpName := tmp.name()
	removeTemp := func() {
		if err := o.fs.remove(tmpName); err != nil && !os.IsNotExist(err) {
			fmt.Fprintf(os.Stderr, "quota-decision: usage outbox temporary file %s could not be removed: %v\n", tmpName, err)
		}
	}
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.close()
		removeTemp()
		return fmt.Errorf("write usage event %s: %w", name, err)
	}
	if err := tmp.sync(); err != nil {
		_ = tmp.close()
		removeTemp()
		return fmt.Errorf("flush usage event %s: %w", name, err)
	}
	if err := tmp.close(); err != nil {
		removeTemp()
		return fmt.Errorf("close usage event %s: %w", name, err)
	}
	if err := o.fs.rename(tmpName, filepath.Join(o.dir, name)); err != nil {
		removeTemp()
		return fmt.Errorf("commit usage event %s: %w", name, err)
	}
	if err := o.fs.syncDir(o.dir); err != nil {
		return fmt.Errorf("flush usage outbox directory %s: %w", o.dir, err)
	}
	return nil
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
// spool with a leftover file an empty one.
func (o *usageOutbox) remove(name string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := o.fs.remove(filepath.Join(o.dir, name)); err != nil && !os.IsNotExist(err) {
		o.storageErrors++
		o.lastError = fmt.Sprintf("usage outbox event %s could not be removed: %v", name, err)
		return fmt.Errorf("usage outbox event %s could not be removed: %w", name, err)
	}
	if entry, known := o.pending[name]; known {
		o.bytes -= entry.size
		delete(o.pending, name)
	}
	o.delivered++
	return nil
}

// deadLetter moves an event the Controller refused for good out of the
// pending state. The file stays on the disk under the name of a dead letter
// with the reason of the refusal, so the event is not destroyed and the
// reason survives the restart of the gateway.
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
	if err := o.writeEvent(deadName, wrapper); err != nil {
		o.storageErrors++
		o.lastError = err.Error()
		return err
	}
	if err := o.fs.remove(filepath.Join(o.dir, name)); err != nil && !os.IsNotExist(err) {
		o.storageErrors++
		o.lastError = fmt.Sprintf("usage outbox event %s could not be removed: %v", name, err)
		return fmt.Errorf("usage outbox event %s could not be removed: %w", name, err)
	}
	o.bytes -= entry.size
	delete(o.pending, name)
	o.dead[deadName] = &outboxEntry{name: deadName, size: int64(len(wrapper)), reason: reason}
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
// Controller and an error of the file system are not cleared: they are the
// state of the spool, not the state of a cycle, and they need an operator.
func (o *usageOutbox) endCycle(cycleError string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if cycleError != "" {
		o.lastError = cycleError
		return
	}
	if len(o.dead) > 0 || o.storageErrors > 0 {
		return
	}
	o.lastError = ""
}

// status is the state of the spool.
func (o *usageOutbox) status() outboxStatus {
	o.mu.Lock()
	defer o.mu.Unlock()
	reasons := make([]string, 0, len(o.dead))
	for _, entry := range o.dead {
		reasons = append(reasons, entry.reason)
	}
	sort.Strings(reasons)
	state := outboxStatus{
		Pending:       len(o.pending),
		Delivered:     o.delivered,
		DeadLetter:    len(o.dead),
		Bytes:         o.bytes,
		StorageErrors: o.storageErrors,
		LastError:     o.lastError,
		DeadReasons:   reasons,
	}
	if !o.lastDelivery.IsZero() {
		state.LastDelivery = o.lastDelivery.UTC().Format(time.RFC3339)
	}
	// The spool is healthy when it holds nothing that needs an operator: no
	// event waits for the delivery, no event was refused for good, and the
	// file system of the spool works.
	state.Healthy = state.Pending == 0 && state.DeadLetter == 0 && state.StorageErrors == 0 && state.LastError == ""
	return state
}

// writeStatus records the state of the spool in the status file of the
// directory. The file is the evidence a health check reads: a backlog that
// grows is a gateway that is losing its usage events, and a dead letter is a
// usage event the Controller refused for good.
func (o *usageOutbox) writeStatus() error {
	state := o.status()
	payload, err := json.Marshal(state)
	if err != nil {
		return err
	}
	// The status file is written the way an event is written: a temporary
	// file that is flushed and renamed. A health check that reads a half
	// written file must not see a state that was never one.
	return o.writeEvent(statusName, payload)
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
	sum := sha256.Sum256([]byte(event.RequestID))
	return fmt.Sprintf("%s%s-%d-%s.json", eventPrefix, sanitizeName(event.RequestID), event.Attempt, hex.EncodeToString(sum[:4]))
}

// deadFileName is the name of the file of a dead-letter event.
func deadFileName(name string) string {
	return deadPrefix + strings.TrimPrefix(name, eventPrefix)
}

// isEventName reports whether the name is the name of an event. The check is
// strict: the name of a temporary file or of a file of another kind is not
// the name of an event.
func isEventName(name string) bool {
	if !strings.HasPrefix(name, eventPrefix) {
		return false
	}
	rest := strings.TrimPrefix(name, eventPrefix)
	if !strings.HasSuffix(rest, ".json") || len(rest) <= len(".json") {
		return false
	}
	parts := strings.Split(strings.TrimSuffix(rest, ".json"), "-")
	// The name is <id>-<attempt>-<hash>: the id may carry dashes, so the
	// attempt and the hash are read from the end.
	if len(parts) < 3 {
		return false
	}
	if _, err := strconv.Atoi(parts[len(parts)-2]); err != nil {
		return false
	}
	if len(parts[len(parts)-1]) != 8 {
		return false
	}
	_, err := hex.DecodeString(parts[len(parts)-1])
	return err == nil
}

// isDeadName reports whether the name is the name of a dead-letter event.
func isDeadName(name string) bool {
	if !strings.HasPrefix(name, deadPrefix) {
		return false
	}
	return isEventName(eventPrefix + strings.TrimPrefix(name, deadPrefix))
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
	interval := time.Duration(p.cfg.UsageOutboxFlushSeconds * float64(time.Second))
	if interval <= 0 {
		interval = defaultOutboxFlushSeconds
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
				p.flushOutbox()
			}
		}
	}()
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
	if p.outbox == nil {
		return
	}
	cycleError := ""
	for _, event := range p.outbox.events() {
		var report usageEvent
		if err := json.Unmarshal(event.Payload, &report); err != nil || report.RequestID == "" {
			// The file is not an event. It is kept under a name that says so,
			// so the operator sees what was lost instead of finding a gap.
			p.outbox.quarantine(event.Name)
			cycleError = fmt.Sprintf("usage outbox file %s is unreadable", event.Name)
			continue
		}
		switch p.deliverUsage(report) {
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
