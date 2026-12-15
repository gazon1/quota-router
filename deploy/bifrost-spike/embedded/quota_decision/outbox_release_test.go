package quota_decision

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
)

// A request the Controller refuses before the dispatch never reached a
// provider. Every failed step of its release has its own expected state: the
// runtime identity, the files on disk and the state after recovery must all
// agree that no usage event happened.
func TestTheRefusedRequestReleaseFaultsHaveExactStates(t *testing.T) {
	cases := []struct {
		name             string
		rules            []*faultRule
		wantReservation  int
		wantDiskReserved bool
		wantMarker       bool
		wantIdentity     bool
	}{
		{
			name:             "release marker write",
			rules:            []*faultRule{{op: "write", targetPrefix: releasedPrefix, err: os.ErrPermission, sticky: true}},
			wantReservation:  1,
			wantDiskReserved: true,
			wantIdentity:     true,
		},
		{
			name:             "reservation removal",
			rules:            []*faultRule{{op: "remove", targetPrefix: resvPrefix, err: os.ErrPermission, sticky: true}},
			wantReservation:  1,
			wantDiskReserved: true,
			wantMarker:       true,
			wantIdentity:     true,
		},
		{
			name:             "directory flush after removal",
			rules:            []*faultRule{{op: "syncDir", err: os.ErrPermission, skip: 2}},
			wantReservation:  0,
			wantDiskReserved: false,
			wantMarker:       true,
			// The removal succeeded, so the first release failed only on the
			// durable flush. The immediate retry sees that the reservation is
			// gone and safely clears the runtime identity.
			wantIdentity: false,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			fs := &faultFS{}
			outbox, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
			if err != nil {
				t.Fatalf("open outbox: %v", err)
			}
			controller := decisionControllerWithAdmission(t, nil, http.StatusTooManyRequests)
			defer controller.Close()
			plugin := &Plugin{
				cfg: Config{
					ControllerURL: controller.URL, ControllerToken: "token", ProviderInstances: []string{"stub-account-a", "stub-account-b"},
					DecisionHeader: defaultDecisionHeader, SessionHeader: defaultSessionHeader, TimeoutSeconds: 5,
					UsageURL: controller.URL + "/v1/usage", AllowUnauthenticatedUsage: true,
				},
				client: controller.Client(),
				outbox: outbox,
			}
			ctx := decisionContext()
			req := &schemas.BifrostRequest{ChatRequest: &schemas.BifrostChatRequest{Provider: "stub-account-a", Model: "placeholder"}}
			fs.rules = testCase.rules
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
			state := outbox.status()
			if state.Reservations != testCase.wantReservation {
				t.Fatalf("reservations = %d, want %d", state.Reservations, testCase.wantReservation)
			}
			if state.Healthy {
				t.Fatal("the spool is healthy, want an unhealthy spool after a failed release")
			}
			if (v.reservation != "") != testCase.wantIdentity {
				t.Fatalf("runtime reservation identity = %q, want present = %v", v.reservation, testCase.wantIdentity)
			}
			if v.reservation != "" {
				_, err := os.Stat(filepath.Join(dir, v.reservation))
				if testCase.wantDiskReserved && err != nil {
					t.Fatalf("the reservation is not on the disk: %v", err)
				}
				if !testCase.wantDiskReserved && !os.IsNotExist(err) {
					t.Fatalf("the reservation is still on the disk: %v", err)
				}
				marker := filepath.Join(dir, releasedNameOfReservation(v.reservation))
				_, markerErr := os.Stat(marker)
				if testCase.wantMarker && markerErr != nil {
					t.Fatalf("the release marker is not on the disk: %v", markerErr)
				}
				if !testCase.wantMarker && !os.IsNotExist(markerErr) {
					t.Fatalf("the release marker is on the disk: %v", markerErr)
				}
			}
			// The release is idempotent. Once the file system works again,
			// the runtime identity can be dropped without creating an event.
			fs.rules = nil
			plugin.releaseReservation(ctx)
			if v.reservation != "" {
				t.Fatalf("the repeated release kept the identity %q", v.reservation)
			}
			// The gateway restarts: the attempt never happened, so it is not
			// an attempt.
			reopened, err := openUsageOutboxWithFS(dir, 10, 1<<20, fs)
			if err != nil {
				t.Fatalf("reopen outbox: %v", err)
			}
			state = reopened.status()
			if state.Pending != 0 {
				t.Fatalf("pending = %d, want 0: the attempt never reached a provider", state.Pending)
			}
			if state.Reservations != 0 || state.Uncertain != 0 {
				t.Fatalf("state = %+v, want no reservation after the repeated release", state)
			}
			if events := reopened.events(); len(events) != 0 {
				t.Fatalf("events = %d, want none: the attempt never reached a provider", len(events))
			}
			// The reservation file is gone and the marker is only garbage.
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatalf("read the spool: %v", err)
			}
			for _, entry := range entries {
				if strings.HasPrefix(entry.Name(), resvPrefix) {
					t.Fatalf("a reservation survived the release: %s", entry.Name())
				}
			}
		})
	}
}
