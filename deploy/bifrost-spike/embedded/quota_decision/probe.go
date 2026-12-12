package quota_decision

import "fmt"

// ReservationProbe is the identity of an acceptance-only armed reservation.
// It uses the same writer and recovery format as a real gateway reservation.
type ReservationProbe struct {
	RequestID  string
	Attempt    int
	AttemptID  string
	DecisionID string
	Provider   string
	Model      string
}

// CreateArmedReservation writes and arms a reservation through the production
// outbox path. The canary uses it to prove that the gateway can create the
// record that it later recovers; it is not a second outbox writer.
func CreateArmedReservation(dir string, probe ReservationProbe) (string, error) {
	if dir == "" || probe.RequestID == "" || probe.AttemptID == "" || probe.DecisionID == "" || probe.Provider == "" || probe.Model == "" {
		return "", fmt.Errorf("reservation probe identity is incomplete")
	}
	if probe.Attempt <= 0 {
		probe.Attempt = 1
	}
	outbox, err := openUsageOutbox(dir, defaultOutboxMaxEvents, defaultOutboxMaxBytes)
	if err != nil {
		return "", fmt.Errorf("open usage outbox for reservation probe: %w", err)
	}
	name, err := outbox.reserve(usageEvent{
		RequestID:  probe.RequestID,
		Attempt:    probe.Attempt,
		AttemptID:  probe.AttemptID,
		DecisionID: probe.DecisionID,
		Provider:   probe.Provider,
		Model:      probe.Model,
	})
	if err != nil {
		return "", fmt.Errorf("reserve usage outbox probe: %w", err)
	}
	if err := outbox.arm(name); err != nil {
		return "", fmt.Errorf("arm usage outbox probe: %w", err)
	}
	return name, nil
}
