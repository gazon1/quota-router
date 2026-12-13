package quota_decision

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"time"
)

// usageDeliveryKey carries the result of the delivery of the usage event of
// the attempt to the caller of the hook.
type usageDeliveryKey struct{}

// usageDelivery is the result of one delivery: whether the Controller
// acknowledged it and whether the failure was terminal.
type usageDelivery struct {
	Delivered bool
	Terminal  bool
}

// deliveryState is the state of the usage events of the attempts of one
// request. It keeps the event of an attempt from being posted twice: two
// concurrent callbacks of the same attempt post one event.
//
// The state belongs to the request, so the reservation of an attempt needs no
// global lock and no second place in the context of the request.
type deliveryState struct {
	mu        sync.Mutex
	delivered map[int]bool
	failed    map[int]bool
	inflight  map[int]bool
}

// claim reserves the delivery of one attempt. It returns false when the
// attempt was already delivered, already failed or is in flight.
func (s *deliveryState) claim(attemptNo int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.delivered[attemptNo] || s.failed[attemptNo] || s.inflight[attemptNo] {
		return false
	}
	if s.inflight == nil {
		s.inflight = map[int]bool{}
	}
	s.inflight[attemptNo] = true
	return true
}

// record remembers the outcome of the delivery of one attempt and ends its
// reservation.
func (s *deliveryState) record(attemptNo int, delivered bool, terminal bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.inflight, attemptNo)
	if delivered {
		if s.delivered == nil {
			s.delivered = map[int]bool{}
		}
		s.delivered[attemptNo] = true
		return
	}
	if terminal {
		if s.failed == nil {
			s.failed = map[int]bool{}
		}
		s.failed[attemptNo] = true
	}
}

// usageOutcome is the outcome of one delivery of a usage event.
type usageOutcome int

const (
	// usageDelivered means the Controller acknowledged the event.
	usageDelivered usageOutcome = iota
	// usageRetryable means the delivery failed in a way that may succeed
	// later: a network error, a rate limit or a server error of the
	// Controller. The event stays in the spool and is retried.
	usageRetryable
	// usageTerminal means the Controller will not accept the event as it is:
	// the request is refused. The event leaves the pending state but stays on
	// the disk as a dead letter with the reason of the refusal.
	usageTerminal
	// usageDuplicate means the Controller already holds the event: the
	// request id and the attempt are on record. The answer belongs to the
	// identity of the request it was asked about and to nothing else, so it
	// settles that attempt alone: the Controller keeps the row it has and
	// keeps the disagreement as a conflict record, and the gateway never
	// resolves it, because it holds no second copy of the truth of the
	// Controller. The event is not lost, so it leaves the spool, but the
	// delivery is not a fresh acknowledgement.
	usageDuplicate
)

// deliverUsage delivers one usage event to the Controller and says what the
// answer means for the event.
//
// The delivery has one deadline: the retries share the budget of the delivery
// instead of getting the timeout of a call each, so the callback never waits
// for the attempts times the configured timeout.
func (p *Plugin) deliverUsage(parent context.Context, report usageEvent) usageOutcome {
	body, err := json.Marshal(report)
	if err != nil {
		return usageTerminal
	}
	const attempts = 3
	budget := maxUsageDelivery
	if p.cfg.UsageDeliveryTimeoutSeconds > 0 {
		budget = time.Duration(p.cfg.UsageDeliveryTimeoutSeconds * float64(time.Second))
	}
	deadline, stop := context.WithTimeout(parent, budget)
	defer stop()
	for i := 0; i < attempts; i++ {
		usageCtx, cancel := context.WithTimeout(deadline, p.timeout())
		req, err := http.NewRequestWithContext(usageCtx, http.MethodPost, p.cfg.UsageURL, bytes.NewReader(body))
		if err != nil {
			cancel()
			return usageTerminal
		}
		req.Header.Set("Content-Type", "application/json")
		if p.cfg.UsageToken != "" {
			req.Header.Set("Authorization", "Bearer "+p.cfg.UsageToken)
		}
		resp, err := p.usageHTTPClient().Do(req)
		if err != nil {
			cancel()
			if i+1 < attempts {
				if !sleep(deadline, time.Duration(i+1)*50*time.Millisecond) {
					return usageRetryable
				}
				continue
			}
			return usageRetryable
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		cancel()
		if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
			return usageDelivered
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= http.StatusInternalServerError {
			if i+1 < attempts {
				if !sleep(deadline, time.Duration(i+1)*50*time.Millisecond) {
					return usageRetryable
				}
				continue
			}
			return usageRetryable
		}
		if resp.StatusCode == http.StatusConflict {
			return usageDuplicate
		}
		return usageTerminal
	}
	return usageRetryable
}

// sleep waits for the backoff of a retry, but not past the deadline of the
// delivery: the callback returns when the delivery is over, not later.
func sleep(deadline context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-deadline.Done():
		return false
	}
}

// usageHTTPClient returns the client of the usage delivery. It is a copy
// of the plugin client that refuses to follow redirects, so a 3xx answer of
// the usage endpoint stays a failed delivery.
func (p *Plugin) usageHTTPClient() *http.Client {
	p.usageOnce.Do(func() {
		clone := *p.client
		clone.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		p.usageClient = &clone
	})
	return p.usageClient
}

// timeout is the timeout of one call the plugin makes.
func (p *Plugin) timeout() time.Duration {
	return time.Duration(p.cfg.TimeoutSeconds * float64(time.Second))
}
