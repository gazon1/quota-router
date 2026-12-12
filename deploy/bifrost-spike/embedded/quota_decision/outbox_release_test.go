package quota_decision

import (
	"net/http"
	"os"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
)

// A request the Controller refuses before the dispatch never reached a
// provider. The release of its reservation must not be forgotten: a
// reservation that is dropped from the memory of the gateway comes back
// after the restart as an attempt with an unknown outcome, and the attempt
// never happened.
func TestTheRefusedRequestKeepsItsReservationWhenTheReleaseFails(t *testing.T) {
	// The marker of the release and the removal of the reservation are the
	// two steps of the release that can fail.
	for _, fault := range []struct {
		op           string
		targetPrefix string
	}{
		{op: "write", targetPrefix: releasedPrefix},
		{op: "remove", targetPrefix: resvPrefix},
	} {
		t.Run(fault.op, func(t *testing.T) {
			dir := t.TempDir()
			fs := &faultFS{op: fault.op, targetPrefix: fault.targetPrefix, err: os.ErrPermission, sticky: true}
			outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
			if err != nil {
				t.Fatalf("open outbox: %v", err)
			}
			controller := decisionControllerWithAdmission(t, nil, http.StatusTooManyRequests)
			defer controller.Close()
			plugin := &Plugin{
				cfg: Config{
					ControllerURL: controller.URL, ControllerToken: "token", ProviderPrefix: "stub-account-",
					DecisionHeader: defaultDecisionHeader, SessionHeader: defaultSessionHeader, TimeoutSeconds: 5,
					UsageURL: controller.URL + "/v1/usage", AllowUnauthenticatedUsage: true,
				},
				client: controller.Client(),
				outbox: outbox,
			}
			ctx := decisionContext()
			req := &schemas.BifrostRequest{ChatRequest: &schemas.BifrostChatRequest{Provider: "stub-account-a", Model: "placeholder"}}
			// The Controller refuses the attempt: the reservation is released.
			fs.armed = true
			if err := plugin.PreRequestHook(ctx, req); err != nil {
				t.Fatalf("PreRequestHook: %v", err)
			}
			// The reservation and the admission of the attempt happen right
			// before the dispatch: the refusal of the Controller releases the
			// reservation of the attempt that never happened.
			if _, shortCircuit, err := plugin.PreLLMHook(ctx, req); err != nil || shortCircuit == nil {
				t.Fatalf("PreLLMHook: %v (%v), want a refusal", err, shortCircuit)
			}
			v, _ := ctx.Value(resolvedKey{}).(*resolved)
			if v == nil {
				t.Fatal("the request was not resolved")
			}
			// A reservation that is still on the disk keeps its identity in the
			// request: a reservation that is forgotten comes back after the
			// restart as an attempt with an unknown outcome.
			if outbox.status().Reservations > 0 && v.reservation == "" {
				t.Fatal("the reservation was forgotten although the release failed: the attempt would come back after the restart")
			}
			if state := outbox.status(); state.Healthy {
				t.Fatal("the spool is healthy, want an unhealthy spool after a failed release")
			}
			// The gateway restarts: the attempt never happened, so it is not an
			// attempt.
			reopened, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
			if err != nil {
				t.Fatalf("reopen outbox: %v", err)
			}
			state := reopened.status()
			if state.Pending != 0 {
				t.Fatalf("pending = %d, want 0: the attempt never reached a provider", state.Pending)
			}
			if state.Reservations > 0 && state.Healthy {
				t.Fatalf("the spool is healthy with %d reservations on the disk: the release did not finish", state.Reservations)
			}
		})
	}
}
