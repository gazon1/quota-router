package quota_decision

import (
	"fmt"
	"os"
	"time"
)

// The crash point of the proof of the crash matrix.
//
// A seam is a point of the state machine where the gateway can die. The
// proof of the image kills the container at such a point and looks at the
// state of the spool after the restart, so the matrix of the crash is
// proven against the artifact the deployment runs and not only against the
// package.
//
// The seam changes nothing but the moment the process waits: the state
// machine is the same with and without it, and it does nothing at all when
// the environment does not name it. The wait has no end, so the process
// stays exactly where the proof can kill it: a crash is not a graceful
// stop, and a graceful stop would flush what a crash leaves behind.
const crashPointEnv = "QUOTA_ROUTER_CRASH_POINT"

const (
	// crashAfterAdmission is the point after the Controller admitted the
	// attempt and before the reservation of the attempt is armed. The
	// attempt never reached a provider, so a crash here leaves no usage
	// event: the recovery drops a reservation that was never armed.
	crashAfterAdmission = "after-admission"
	// crashAfterArming is the point after the arming of the reservation was
	// confirmed and the attempt was dispatched, and before the terminal
	// event of the attempt is committed. The outcome of the attempt is
	// unknown, so a crash here leaves exactly one ambiguous event and the
	// provider is never called again for the attempt.
	crashAfterArming = "after-arming"
	// crashAfterEventWrite is the point after the terminal event became a
	// durable pending record and before the reservation of the attempt is
	// removed. Both files are on the disk, so the recovery keeps the event
	// and drops the reservation: the attempt is reported once and never
	// twice.
	crashAfterEventWrite = "after-event-write"
	// crashDuringEventWrite is the point inside the write of the terminal
	// event: the content of the event is durable in the temporary file and
	// the file does not carry the name of the record yet. A crash here
	// leaves an attempt whose outcome is unknown and a temporary file that
	// was never committed, so the attempt is reported once as ambiguous and
	// the provider is never called again for it.
	crashDuringEventWrite = "during-event-write"
)

// crashPointWait is how long a seam waits before it gives up. The proof
// kills the container long before that, and the wait ends the seam of a
// gateway that runs with the environment of the proof and is never killed.
const crashPointWait = 24 * time.Hour

// crashPoint waits when the environment names the point.
//
// The wait is a channel with a timer and not an empty select, so the
// runtime of Go does not call the blocked goroutine a deadlock of the whole
// program: the rest of the gateway keeps serving while the attempt waits
// at the seam.
func crashPoint(point string) {
	if os.Getenv(crashPointEnv) != point {
		return
	}
	fmt.Fprintf(os.Stderr, "quota-decision: the crash point %q was reached\n", point)
	<-time.After(crashPointWait)
}
