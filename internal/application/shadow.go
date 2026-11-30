package application

import (
	"context"
	"encoding/json"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/gazon1/quota-router/internal/routing"
	"github.com/gazon1/quota-router/internal/settings"
	"github.com/gazon1/quota-router/internal/store"
)

// ShadowRecorder persists shadow evaluations: the hypothetical results of the
// routing policy, kept apart from the live decisions.
type ShadowRecorder interface {
	SaveShadowDecision(ctx context.Context, r store.ShadowDecisionRecord) error
}

const (
	// shadowQueueCapacity is how many evaluations may wait to be written. The
	// queue is bounded on purpose: a slow store must not become a slow live
	// route, and it must not become unbounded memory either.
	shadowQueueCapacity = 1024
	// shadowWriteTimeout bounds one shadow write. The write is off the
	// response path, so the bound may be generous: a write should finish,
	// but a stuck store must not block the queue forever.
	shadowWriteTimeout = 5 * time.Second
	// shadowNoticeQueue is how many operational messages of the shadow branch
	// may wait to be written. The messages are a diagnostic: the counters
	// behind them are the fact, so a message that does not fit is left out
	// rather than held back.
	shadowNoticeQueue = 64
)

// ShadowWriterState is what the shadow writer reports about itself: how many
// evaluations it wrote, how many failed, how many it dropped for want of a
// queue slot, and how big the queue is.
type ShadowWriterState struct {
	// QueueCapacity is how many evaluations may wait to be written.
	QueueCapacity int `json:"queue_capacity"`
	// Stored is how many evaluations were written.
	Stored int64 `json:"stored"`
	// Failed is how many evaluations the store refused. A failed write is a
	// hole in the evidence, just like a dropped one.
	Failed int64 `json:"failed"`
	// Dropped is how many evaluations were dropped because the queue was
	// full. A dropped evaluation is a hole in the evidence.
	Dropped int64 `json:"dropped"`
	// Pending is how many evaluations are accepted but not written yet: they
	// sit in the queue or are being written. They are not a hole yet, but
	// they are not evidence either, so a report that certifies a window
	// while they are outstanding would certify a window it has not read.
	Pending int64 `json:"pending"`
	// OldestPendingAt is when the oldest outstanding evaluation was
	// accepted. The writer stamps every evaluation when it accepts it, so
	// this timestamp tells a report whether an evaluation that is still on
	// its way to the store belongs to the window the report certifies: an
	// evaluation that was accepted after the window closed belongs to a
	// later window and says nothing about this one. The zero time means
	// nothing is outstanding.
	OldestPendingAt time.Time `json:"oldest_pending_at,omitempty"`
	// NewestPendingAt is when the newest outstanding evaluation was
	// accepted. Together with the oldest one it tells a report whether
	// every outstanding evaluation lies outside its window: an evaluation
	// that was accepted before the window opened belongs to an earlier
	// window and says nothing about this one either. The zero time means
	// nothing is outstanding.
	NewestPendingAt time.Time `json:"newest_pending_at,omitempty"`
	// Scope says what the counters cover: they are process-local, so a
	// restart resets them. They say nothing about a window that predates
	// this process.
	Scope string `json:"scope"`
	// StartedAt is when this writer started. The counters cover the writes
	// since then and nothing before it.
	StartedAt time.Time `json:"started_at,omitempty"`
}

// shadowWriter persists shadow evaluations off the live response path.
//
// One worker drains a bounded queue, so the number of goroutines does not grow
// with the traffic and the live route never waits for the store. A full queue
// drops the evaluation and counts it: the shadow branch is evidence, and
// evidence that cannot be stored must never hold a live route open.
type shadowWriter struct {
	rec   ShadowRecorder
	queue chan store.ShadowDecisionRecord

	// start runs the worker on the first evaluation, so a service that never
	// routes keeps no goroutine.
	start sync.Once
	// mu guards the closed flag, the closed flag of the notices and the
	// sends on both channels.
	mu            sync.Mutex
	closed        bool
	noticesClosed bool
	wg            sync.WaitGroup

	// pendMu guards the outstanding evaluations and the outcome counters.
	// The list holds the timestamps of the evaluations that are accepted but
	// not written yet, in the order they were accepted: the writer writes
	// them in that order, so the head of the list is the one it writes next.
	// The list is the only account of them: its length is how many are
	// outstanding, so the count and the timestamps cannot come apart.
	//
	// The counters live under the same lock, and every transition moves the
	// list and its counter in one step. A report reads the whole state under
	// this lock, so it can never see an evaluation that is neither
	// outstanding nor counted: the counters and the list are one snapshot.
	pendMu       sync.Mutex
	pendingTimes []time.Time
	stored       int64
	failed       int64
	dropped      int64

	log     *slog.Logger
	started time.Time
	// notices carries the operational messages of the shadow branch to the
	// goroutine that writes them.
	notices chan shadowNotice
	// stamp takes the time an evaluation is stamped with. It is a field so a
	// test can decide when the stamp is taken and see that it is taken under
	// the lock the registration takes.
	stamp func() time.Time
	// settleHook runs inside the accounting transition, under the lock the
	// state is read under, before the evaluation leaves the outstanding list
	// and the counter goes up. It is a field so a test can hold the
	// transition there and read the state of the writer from another
	// goroutine: the state is read under the same lock, so the snapshot
	// waits for the transition to finish and never sees an evaluation that
	// is half-moved.
	settleHook func()
	// dropHook runs inside enqueue's critical section, right after the drop
	// is counted and before the message about it is handed over. It is a
	// field so a test can hold the drop exactly where a shutdown would have
	// to interleave to lose the message, and prove that the message is
	// handed over under the lock that shutdown takes.
	dropHook func()
}

// newShadowWriter creates a writer with a bounded queue.
func newShadowWriter(rec ShadowRecorder, capacity int) *shadowWriter {
	return &shadowWriter{
		rec:     rec,
		queue:   make(chan store.ShadowDecisionRecord, capacity),
		notices: make(chan shadowNotice, shadowNoticeQueue),
		started: time.Now().UTC(),
		stamp:   func() time.Time { return time.Now().UTC() },
	}
}

// shadowNotice is an operational message of the shadow branch: an evaluation
// that was dropped, or a write that failed.
//
// The messages are written by a goroutine of their own. A logger that blocks
// must not hold the request that produced the evaluation, and it must not hold
// the queue that has to drain either.
type shadowNotice struct {
	reason string
	err    error
}

// notify hands one operational message to the goroutine that writes it.
func (w *shadowWriter) notify(n shadowNotice) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.notifyLocked(n)
}

// notifyLocked is notify for a caller that already holds the lock that guards
// the notices channel. It never blocks on the logger and never drops the live
// route for a message: a message that does not fit in the queue is left out,
// because the counters behind the messages are the fact and the message is
// only the diagnostic.
//
// The message has to be handed over under the lock that close() takes, not
// after it is released: a caller that counted a drop and then released the
// lock could lose the message to a shutdown that closed the channel in the
// meantime, and the warning about a lost evaluation is exactly what an
// operator must not have to go without.
func (w *shadowWriter) notifyLocked(n shadowNotice) {
	if w.noticesClosed {
		// The writer has closed and its reporting goroutine is on its way
		// out: a message written after that point has nowhere to go. The
		// terminal outcome of the evaluation is already counted.
		return
	}
	select {
	case w.notices <- n:
	default:
	}
}

// report writes the operational messages of the shadow branch until the writer
// closes them. It runs on a goroutine of its own and is deliberately not part
// of the wait group: a logger that blocks must hold nothing that a request or
// the queue waits for, and the shutdown must not wait for a message that is
// never written. The shutdown therefore does not wait for this goroutine, and
// it can leave it behind when the logger never returns; see close.
func (w *shadowWriter) report() {
	for n := range w.notices {
		if n.err != nil {
			w.logError(n.reason, n.err)
			continue
		}
		w.logWarn(n.reason)
	}
}

// enqueue hands one evaluation to the writer. It never blocks and never waits
// for the store: a full queue drops the evaluation and counts it.
//
// The message about a dropped evaluation is written by the goroutine of the
// operational messages, not here: a logger that blocks would hold the live
// route, and the request that lost its evaluation is over by the time the
// message is due. The drop is already counted when the message is due.
func (w *shadowWriter) enqueue(rec store.ShadowDecisionRecord, log *slog.Logger) {
	w.mu.Lock()
	// A closed writer starts nothing: the worker would outlive the shutdown
	// and its wait group would be raised after the wait had begun.
	if w.closed {
		w.countDropped()
		// The writer has closed, but the goroutine of the messages may still
		// be draining: the reason of the drop is handed over while the lock
		// is held, exactly like a full queue, so an operator learns of an
		// evaluation that arrived too late as well.
		w.notifyLocked(shadowNotice{reason: "the writer is closed"})
		w.mu.Unlock()
		return
	}
	// The worker starts under the lock that close() takes, so the wait group
	// is raised before any wait for it can begin.
	w.start.Do(func() {
		w.log = log
		w.wg.Add(1)
		go w.run()
		// The goroutine of the operational messages is not part of the wait
		// group: a logger that blocks holds it and nothing else, and the
		// shutdown does not wait for a message that is never written.
		go w.report()
	})
	// The evaluation is stamped and registered in one step, and the counter
	// goes up before the evaluation is handed over, because the worker may
	// take it from the queue the moment it is sent; a counter that went up
	// afterwards could drop below zero.
	w.markPending(&rec)
	select {
	case w.queue <- rec:
	default:
		w.dropPending()
		// The message about the drop is handed over while the lock is still
		// held: the drop is already counted, and a shutdown that followed
		// the release would close the channel of the messages and lose the
		// warning about the evaluation that was just lost.
		if w.dropHook != nil {
			w.dropHook()
		}
		w.notifyLocked(shadowNotice{reason: "the write queue is full"})
	}
	w.mu.Unlock()
}

// markPending registers an accepted evaluation that is not written yet, and
// stamps it.
//
// The stamp and the registration happen together, under the lock the report
// reads the writer state under. The report certifies a window, and an
// evaluation that belongs to the window has to be countable either in the
// store or in the outstanding evaluations: an evaluation stamped after the
// report read the state lies outside the window the report certifies, and an
// evaluation stamped before it is visible to the report as an outstanding
// one. A stamp taken before the registration could fall into a window the
// report already closed, and an evaluation that was registered after the
// report read the state would be missing from both.
func (w *shadowWriter) markPending(rec *store.ShadowDecisionRecord) {
	w.pendMu.Lock()
	defer w.pendMu.Unlock()
	rec.CreatedAt = w.stamp()
	w.pendingTimes = append(w.pendingTimes, rec.CreatedAt)
}

// settleStored records that the oldest outstanding evaluation was written.
//
// The evaluation leaves the outstanding list and the counter goes up in the
// same step, under the lock the report reads the writer state under: a report
// can never see an evaluation that is neither outstanding nor counted.
func (w *shadowWriter) settleStored() {
	w.pendMu.Lock()
	defer w.pendMu.Unlock()
	w.holdSettle()
	if len(w.pendingTimes) > 0 {
		w.pendingTimes = w.pendingTimes[1:]
	}
	w.stored++
}

// settleFailed records that the oldest outstanding evaluation could not be
// written. It moves the list and the counter in one step, like settleStored.
func (w *shadowWriter) settleFailed() {
	w.pendMu.Lock()
	defer w.pendMu.Unlock()
	w.holdSettle()
	if len(w.pendingTimes) > 0 {
		w.pendingTimes = w.pendingTimes[1:]
	}
	w.failed++
}

// holdSettle holds the accounting transition where a test can watch it. It
// runs under the lock of the transition, so a snapshot taken while it is held
// waits for the transition to finish.
func (w *shadowWriter) holdSettle() {
	if w.settleHook != nil {
		w.settleHook()
	}
}

// dropPending records that the newest outstanding evaluation was dropped
// instead of being written: it never reached the queue, so it is the last one
// on the list. The list and the counter move in one step, under the lock the
// report reads the writer state under.
func (w *shadowWriter) dropPending() {
	w.pendMu.Lock()
	defer w.pendMu.Unlock()
	if n := len(w.pendingTimes); n > 0 {
		w.pendingTimes = w.pendingTimes[:n-1]
	}
	w.dropped++
}

// countDropped records an evaluation that was dropped before it was ever
// outstanding: a writer that is already closed accepts nothing.
func (w *shadowWriter) countDropped() {
	w.pendMu.Lock()
	defer w.pendMu.Unlock()
	w.dropped++
}

// run writes the queued evaluations one at a time.
func (w *shadowWriter) run() {
	defer w.wg.Done()
	for rec := range w.queue {
		// The write runs on its own context: the request that produced the
		// evaluation is over by now, and its cancellation must not take the
		// evidence with it.
		ctx, cancel := context.WithTimeout(context.Background(), shadowWriteTimeout)
		err := w.rec.SaveShadowDecision(ctx, rec)
		cancel()
		// The evaluation is no longer outstanding, whatever the write did.
		// The list and the counter move in one step, under the lock the
		// report reads the writer state under.
		if err != nil {
			w.settleFailed()
			// The message about the failed write is handed over instead of
			// written here: a logger that blocks must not keep the queue from
			// draining, and the shutdown waits for the queue to drain.
			w.notify(shadowNotice{reason: "store shadow evaluation", err: err})
			continue
		}
		w.settleStored()
	}
}

// close drains the queue and waits for the worker to stop, so the store is
// never closed under a write in flight.
//
// The queue is closed under the lock that enqueue takes, so a late evaluation
// can neither be sent to a closed queue nor start a worker after the wait.
//
// The wait covers the worker alone, not the goroutine of the messages. That
// goroutine is told to stop after the drain, so it takes the messages the
// drain produced and leaves once the logger has written what it holds — but
// close() does not wait for it, because a logger that never returns would hold
// the shutdown forever. Two consequences follow, and they are the contract:
// a message still buffered when the process exits is lost, and a logger that
// blocks for good leaves that one goroutine behind. The messages are a
// best-effort diagnostic; the counters are the fact.
func (w *shadowWriter) close() {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.closed = true
	close(w.queue)
	w.mu.Unlock()
	// The drain runs while the reporting goroutine is still open: a write
	// that fails now has to reach the log like any other.
	w.wg.Wait()
	// The reporter is told to stop, and the closed flag tells a message that
	// is already on its way that the channel no longer takes one. Both
	// happen under the lock the send takes, so a close can never race a send.
	w.mu.Lock()
	w.noticesClosed = true
	close(w.notices)
	w.mu.Unlock()
}

// state reports what the writer has done. The counters are process-local: they
// cover the writes of this process and say nothing about an earlier one.
//
// The whole state is read under one lock, so the outstanding evaluations and
// the counters that account for the ones that are not outstanding are one
// snapshot: a report can never see an evaluation that is neither outstanding
// nor counted.
func (w *shadowWriter) state() ShadowWriterState {
	if w == nil {
		return ShadowWriterState{}
	}
	// The outstanding evaluations and their timestamps are read together with
	// the counters: a report that saw one without the others could not tell
	// whether the evaluation it is missing belongs to the window it certifies.
	w.pendMu.Lock()
	defer w.pendMu.Unlock()
	pending := int64(len(w.pendingTimes))
	// The bounds are the real bounds of the stamps, not the order they were
	// taken in: the wall clock can go backwards, so the head of the list is
	// not necessarily the oldest stamp and the tail is not necessarily the
	// newest one.
	var oldest, newest time.Time
	for i, at := range w.pendingTimes {
		if i == 0 || at.Before(oldest) {
			oldest = at
		}
		if i == 0 || at.After(newest) {
			newest = at
		}
	}
	return ShadowWriterState{
		QueueCapacity:   cap(w.queue),
		Stored:          w.stored,
		Failed:          w.failed,
		Dropped:         w.dropped,
		Pending:         pending,
		OldestPendingAt: oldest,
		NewestPendingAt: newest,
		Scope:           "process",
		StartedAt:       w.started,
	}
}

// logError surfaces a shadow failure in the operational log. The shadow
// branch has no other channel: its failures must be visible without touching
// the live route.
func (w *shadowWriter) logError(msg string, err error) {
	if w.log == nil {
		return
	}
	w.log.Error("shadow evaluation failed", "error", err, "detail", msg)
}

// logWarn surfaces an evaluation that was dropped: the evidence has a hole
// and the operator has to know about it.
func (w *shadowWriter) logWarn(reason string) {
	if w.log == nil {
		return
	}
	w.log.Warn("shadow evaluation dropped", "detail", "the evaluation was not stored", "reason", reason)
}

// evaluateShadow re-evaluates the routing policy on a branch of its own and
// hands the hypothetical result to the shadow writer.
//
// The branch is read-only with respect to live routing. It reuses the same
// request and the same state snapshot the live decision was made from, calls no
// provider, polls no quota, probes no health and touches no affinity: the
// selector is a pure function of (request, state), so evaluating it again
// cannot change what the live decision saw. Nothing here writes the affinity
// pin, a cooldown, a health state or a quota snapshot.
//
// The evaluation is written off the response path: the live route does not wait
// for the store. A shadow failure is a diagnostic, never a routing error.
func (s *RouteService) evaluateShadow(req routing.RouteRequest, live routing.Decision, state routing.SelectState) {
	if s.mode() != settings.RoutingModeShadow || s.shadow == nil {
		return
	}
	// The same selector, the same request, the same snapshot: the suggestion is
	// a second evaluation of the one policy, not a second policy.
	//
	// The request is evaluated as it was, override included. The branch must
	// reproduce the live decision: the suggestion is compared with the route
	// the live decision returned, and a branch that left the override out
	// could never reproduce a decision made under one.
	//
	// The record is the audit trail of the evaluation, and an evaluation of a
	// request that named its route stays in it. It is not evidence, though:
	// such a request answers no policy question, so the report excludes it
	// from the readiness evidence (see overrideBacked in shadow_report.go).
	suggestion := s.selector.Select(req, state)
	if s.shadowSelect != nil {
		suggestion = s.shadowSelect(req, state)
	}
	// The record says whether the request named its own route. The flag is
	// taken from the request, not from the selector, so the marker holds even
	// when the branch was stubbed.
	suggestion.OverrideRequested = req.Override != nil
	payload, err := json.Marshal(suggestion)
	if err != nil {
		s.logShadow("encode shadow evaluation", err)
		return
	}
	snapshotAt := state.Now
	// The record carries the reason of the policy result: the reason of the
	// route it selected, or the reason it found none. A decision that found
	// no route has a reason as well, and it is persisted beside the payload
	// so that the report can tell a no-route apart from a record that lost
	// its reason.
	reasonCode, reason := suggestion.ResultReason()
	s.shadow.enqueue(store.ShadowDecisionRecord{
		ShadowID:          shadowID(live.DecisionID),
		DecisionID:        live.DecisionID,
		SessionID:         req.SessionID,
		PolicyVersion:     suggestion.PolicyVersion,
		ConfigFingerprint: routing.ConfigFingerprint(s.selector.Catalogue),
		TaskClass:         string(req.TaskClass),
		RequestedAlias:    requestedAlias(req),
		RequestedProvider: requestedProvider(req),
		// The record says whether the request named its own route, beside the
		// payload and not inside it: the classification of the evaluation as
		// policy evidence must survive a payload that cannot be read.
		OverrideRequested: req.Override != nil,
		SuggestedAlias:    suggestion.SelectedAlias,
		SuggestedProvider: suggestion.SelectedProvider,
		LiveAlias:         live.SelectedAlias,
		LiveProvider:      live.SelectedProvider,
		ReasonCode:        string(reasonCode),
		Reason:            reason,
		Status:            store.ShadowStatusOK,
		SnapshotAt:        &snapshotAt,
		Payload:           string(payload),
		// The timestamp is the writer's: it is taken when the writer accepts
		// the evaluation, so that the evaluation and the account of the
		// outstanding ones cannot come apart.
	}, s.log)
}

// recordShadowUnavailable records an evaluation that could not be made.
//
// It happens when the state snapshot the live decision needs could not be
// obtained: no consistent snapshot means no comparable suggestion, so the
// evaluation is stored as unavailable with its reason rather than compared
// against decisions made from unrelated state.
func (s *RouteService) recordShadowUnavailable(req routing.RouteRequest, reason string) {
	if s.mode() != settings.RoutingModeShadow || s.shadow == nil || req.SessionID == "" {
		return
	}
	payload, err := json.Marshal(map[string]string{"status": store.ShadowStatusUnavailable, "reason": reason})
	if err != nil {
		s.logShadow("encode shadow evaluation", err)
		return
	}
	s.shadow.enqueue(store.ShadowDecisionRecord{
		ShadowID:          "shadow-unavailable-" + strconv.FormatInt(time.Now().UnixNano(), 36),
		SessionID:         req.SessionID,
		PolicyVersion:     routing.PolicyVersion,
		ConfigFingerprint: routing.ConfigFingerprint(s.selector.Catalogue),
		TaskClass:         string(req.TaskClass),
		Status:            store.ShadowStatusUnavailable,
		StatusReason:      reason,
		Payload:           string(payload),
	}, s.log)
}

// logShadow surfaces a shadow failure in the operational log. The shadow
// branch has no other channel: its failures must be visible without touching
// the live route.
func (s *RouteService) logShadow(msg string, err error) {
	if s.log == nil {
		return
	}
	s.log.Error("shadow evaluation failed", "error", err, "detail", msg)
}

// ShadowWriterState reports what the shadow writer has done: how many
// evaluations it wrote, how many failed, how many it dropped for want of a
// queue slot, and how big the queue is.
func (s *RouteService) ShadowWriterState() ShadowWriterState {
	if s.shadow == nil {
		return ShadowWriterState{}
	}
	return s.shadow.state()
}

// Close stops the shadow writer and waits for the queued evaluations to be
// written. It must be called before the store closes, so no shadow write lands
// on a closed database. The live route is unaffected: the writer holds nothing
// but shadow records.
func (s *RouteService) Close() {
	if s.shadow == nil {
		return
	}
	s.shadow.close()
}

// shadowID names an evaluation apart from the decision it belongs to, so a
// shadow record is never mistaken for a live one in storage, logs or reports.
func shadowID(decisionID string) string {
	if decisionID == "" {
		return "shadow-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return "shadow-" + decisionID
}
