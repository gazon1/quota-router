package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/gazon1/quota-router/deploy/bifrost-spike/embedded/quota_decision"
)

func main() {
	dir := flag.String("dir", "", "usage outbox directory")
	requestID := flag.String("request-id", "", "request identity")
	attempt := flag.Int("attempt", 1, "attempt number")
	attemptID := flag.String("attempt-id", "", "admission attempt identity")
	decisionID := flag.String("decision-id", "", "decision identity")
	provider := flag.String("provider", "commandcode-account-a", "provider identity")
	model := flag.String("model", "stealth/glyph-cluster:free", "model identity")
	flag.Parse()
	name, err := quota_decision.CreateArmedReservation(*dir, quota_decision.ReservationProbe{
		RequestID: *requestID, Attempt: *attempt, AttemptID: *attemptID,
		DecisionID: *decisionID, Provider: *provider, Model: *model,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println(name)
}
