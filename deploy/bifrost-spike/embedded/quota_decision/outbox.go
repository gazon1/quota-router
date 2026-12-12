package quota_decision

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// usageOutbox is the durable spool of the usage events of the gateway.
//
// An event is written to the spool before it is delivered, so a gateway that
// dies between the attempt and the delivery does not lose the event, and a
// Controller that is down when the attempt ends does not turn the event into
// a loss. The spool is a directory with one file per event: the file is
// written under a temporary name and renamed, so a crash leaves either the
// whole event or nothing, never half of one.
//
// The spool is bounded. The bound is on the number of events and on their
// total size, and it is enforced before an event is written: a spool that is
// full refuses the event and says so, so the loss is visible instead of
// silent. The Controller stays the only owner of the quota truth; the spool
// only carries the events to it.
type usageOutbox struct {
	dir       string
	maxEvents int
	maxBytes  int64

	mu      sync.Mutex
	pending map[string]int64
	bytes   int64
}

// spooledEvent is one event of the spool.
type spooledEvent struct {
	Name    string
	Payload []byte
}

// openUsageOutbox opens the spool in a directory and takes over the events a
// previous run of the gateway left behind. The events of a previous run are
// pending events of this one: the gateway delivers them again, and the
// Controller deduplicates them by the request id and the attempt.
func openUsageOutbox(dir string, maxEvents int, maxBytes int64) (*usageOutbox, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("usage outbox directory %s: %w", dir, err)
	}
	o := &usageOutbox{dir: dir, maxEvents: maxEvents, maxBytes: maxBytes, pending: map[string]int64{}}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read usage outbox directory %s: %w", dir, err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), eventPrefix) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		o.pending[entry.Name()] = info.Size()
		o.bytes += info.Size()
	}
	return o, nil
}

const (
	// eventPrefix marks the files of the spool. The status file and any other
	// file of the directory are not events and are never delivered.
	eventPrefix = "event-"
	// statusName is the file that carries the state of the spool, so the
	// health check of the container can see the backlog without asking the
	// gateway.
	statusName = "status.json"
)

// store writes an event to the spool and returns the name of its file.
//
// The bound of the spool is checked before the write: an event that does not
// fit is refused, and the refusal is an error the caller reports. A spool
// that grew past its bound is a condition an operator must see, not a reason
// to drop the oldest event silently.
func (o *usageOutbox) store(event map[string]any) (string, error) {
	payload, err := json.Marshal(event)
	if err != nil {
		return "", fmt.Errorf("marshal usage event: %w", err)
	}
	name, err := eventFileName(event)
	if err != nil {
		return "", err
	}

	o.mu.Lock()
	defer o.mu.Unlock()
	if _, known := o.pending[name]; !known {
		if o.maxEvents > 0 && len(o.pending) >= o.maxEvents {
			return "", fmt.Errorf("usage outbox holds %d events, the bound is %d", len(o.pending), o.maxEvents)
		}
		if o.maxBytes > 0 && o.bytes+int64(len(payload)) > o.maxBytes {
			return "", fmt.Errorf("usage outbox holds %d bytes, the bound is %d", o.bytes, o.maxBytes)
		}
	}

	tmp, err := os.CreateTemp(o.dir, eventPrefix+"tmp-")
	if err != nil {
		return "", fmt.Errorf("write usage event: %w", err)
	}
	if _, err := tmp.Write(payload); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return "", fmt.Errorf("write usage event: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return "", fmt.Errorf("write usage event: %w", err)
	}
	if err := os.Rename(tmp.Name(), filepath.Join(o.dir, name)); err != nil {
		os.Remove(tmp.Name())
		return "", fmt.Errorf("write usage event: %w", err)
	}
	if old, known := o.pending[name]; known {
		o.bytes -= old
	}
	o.pending[name] = int64(len(payload))
	o.bytes += int64(len(payload))
	return name, nil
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
		payload, err := os.ReadFile(filepath.Join(o.dir, name))
		if err != nil {
			continue
		}
		events = append(events, spooledEvent{Name: name, Payload: payload})
	}
	return events
}

// remove drops an event from the spool. The event is delivered already, or it
// is a terminal failure that will never be accepted, so keeping it would
// only grow the spool.
func (o *usageOutbox) remove(name string) {
	o.mu.Lock()
	if size, known := o.pending[name]; known {
		o.bytes -= size
		delete(o.pending, name)
	}
	o.mu.Unlock()
	if err := os.Remove(filepath.Join(o.dir, name)); err != nil && !os.IsNotExist(err) {
		fmt.Fprintf(os.Stderr, "quota-decision: usage outbox event %s could not be removed: %v\n", name, err)
	}
}

// status is the state of the spool: the number of the pending events and
// their total size.
func (o *usageOutbox) status() (pending int, bytes int64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.pending), o.bytes
}

// writeStatus records the state of the spool in the status file of the
// directory. The file is the evidence a health check reads: a backlog that
// grows is a gateway that is losing its usage events.
func (o *usageOutbox) writeStatus(lastError string) error {
	pending, bytes := o.status()
	doc := map[string]any{
		"pending":    pending,
		"bytes":      bytes,
		"last_error": lastError,
	}
	payload, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(o.dir, statusName), payload, 0o600)
}

// eventFileName is the name of the file of one event. The name carries the
// request id and the attempt, so a second delivery of the same attempt
// replaces the first one instead of adding a copy, and the hash keeps two
// different request ids apart after the name is sanitized.
func eventFileName(event map[string]any) (string, error) {
	id, _ := event["request_id"].(string)
	attempt, err := attemptOf(event)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(id))
	return fmt.Sprintf("%s%s-%d-%s.json", eventPrefix, sanitizeName(id), attempt, hex.EncodeToString(sum[:4])), nil
}

// attemptOf reads the attempt number of an event from every numeric form the
// event can carry: the int of the production path in usage.go, the float64 of
// an event reloaded from JSON, an int64 and a json.Number. Missing,
// malformed, non-integral, zero and negative attempts are errors, never
// attempt 0: the file name must not merge two attempts of one request.
func attemptOf(event map[string]any) (int, error) {
	raw, known := event["attempt"]
	if !known || raw == nil {
		return 0, fmt.Errorf("usage event request_id=%v has no attempt", event["request_id"])
	}
	var attempt int64
	switch v := raw.(type) {
	case int:
		attempt = int64(v)
	case int32:
		attempt = int64(v)
	case int64:
		attempt = v
	case float32:
		if float64(v) != math.Trunc(float64(v)) {
			return 0, fmt.Errorf("usage event attempt=%v is not an integer", raw)
		}
		attempt = int64(v)
	case float64:
		if v != math.Trunc(v) || math.Abs(v) > math.MaxInt32 {
			return 0, fmt.Errorf("usage event attempt=%v is not an integer", raw)
		}
		attempt = int64(v)
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return 0, fmt.Errorf("usage event attempt=%v is not an integer", raw)
		}
		attempt = n
	default:
		return 0, fmt.Errorf("usage event attempt has type %T", raw)
	}
	if attempt <= 0 {
		return 0, fmt.Errorf("usage event attempt=%d must be positive", attempt)
	}
	if attempt > math.MaxInt32 {
		return 0, fmt.Errorf("usage event attempt=%d is out of range", attempt)
	}
	return int(attempt), nil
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
// refuses as it is leaves the spool too, and the refusal is reported: it will
// never be accepted, and a spool that keeps it would only grow. An event
// whose delivery failed in a way that may succeed later stays in the spool
// and is tried again in the next cycle.
func (p *Plugin) flushOutbox() {
	if p.outbox == nil {
		return
	}
	lastError := ""
	for _, event := range p.outbox.events() {
		var report map[string]any
		if err := json.Unmarshal(event.Payload, &report); err != nil {
			p.outbox.remove(event.Name)
			lastError = fmt.Sprintf("usage outbox event %s is unreadable: %v", event.Name, err)
			fmt.Fprintf(os.Stderr, "quota-decision: %s\n", lastError)
			continue
		}
		switch p.deliverUsage(report) {
		case usageDelivered, usageDuplicate:
			p.outbox.remove(event.Name)
		case usageTerminal:
			p.outbox.remove(event.Name)
			lastError = fmt.Sprintf("usage event request_id=%v attempt=%v was refused by the controller", report["request_id"], report["attempt"])
			fmt.Fprintf(os.Stderr, "quota-decision: %s\n", lastError)
		default:
			lastError = fmt.Sprintf("usage event request_id=%v attempt=%v was not delivered", report["request_id"], report["attempt"])
		}
	}
	pending, _ := p.outbox.status()
	if pending > 0 {
		fmt.Fprintf(os.Stderr, "quota-decision: usage outbox backlog of %d events\n", pending)
	}
	if err := p.outbox.writeStatus(lastError); err != nil {
		fmt.Fprintf(os.Stderr, "quota-decision: usage outbox status could not be written: %v\n", err)
	}
}
