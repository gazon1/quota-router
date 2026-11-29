//go:build e2e

// Package e2e drives the deployed quota-router the way an agent does and
// asserts what the deployment has to guarantee (issue #76).
//
// The deployment under test is the production one - the production controller
// image and the pinned LiteLLM image - with a provider double in place of a
// real provider, so every answer is deterministic and no provider key is
// needed. deploy/e2e/run-e2e.sh starts it and runs this package.
//
// The build tag keeps the scenarios out of the ordinary test run: they need
// Docker and a running deployment.
//
// This file holds the orchestration: the run's configuration, the evidence the
// scenarios collect and the ordered lifecycle. The scenarios live in the files
// named after their responsibility.
package e2e

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gazon1/quota-router/internal/agent"
)

const (
	// alias is the catalogue alias the controller returns. The agent calls the
	// proxy with the alias the controller returned (docs/agent-integration.md),
	// so the proxy serves it as a model name of its own.
	alias = "fast"
	// providerName is the provider the alias belongs to.
	providerName = "minimax"
	// upstreamModel is the model the provider is asked for. The proxy serves
	// the alias and the model id under different names, so the provider sees
	// the model id behind the alias. The double records only a name from its
	// allowlist, so this is the only model name the call log can hold.
	upstreamModel = "MiniMax-M2.7"
	// promptMarker is the marker the test looks for when it asserts that no
	// prompt reached the controller, the logs or the database.
	promptMarker = "e2e-secret-prompt-9f3a"
	// dbPathInContainer is where the controller keeps its database.
	dbPathInContainer = "/var/lib/quota-router"
	// callbackRequestID and callbackDecisionID are the identity of the
	// request the proxy's callback shim reports (issue #69). They are the
	// shim's own, so the row they produce is a row of its own.
	callbackRequestID  = "e2e-callback-request"
	callbackDecisionID = "e2e-callback-decision"
	// interruptedRequestID and cancelledRequestID are the identities of the
	// two streaming scenarios: a stream that broke after a chunk and a
	// caller that walked away in the middle of one. Their rows are rows of
	// the proxy's callback channel as well.
	interruptedRequestID = "e2e-interrupted-request"
	cancelledRequestID   = "e2e-cancelled-request"
)

// forbiddenSecrets are the strings that must not reach a log, a database or a
// payload: the prompt the test sends, the proxy key and the controller token.
var forbiddenSecrets = []string{
	promptMarker, "sk-e2e-master-key", "sk-e2e-stub-key", "e2e-controller-token",
}

// smokeConfig is the configuration of one run: where the deployment answers,
// how to authenticate against it and how to drive its compose project.
//
// It is loaded at the start of the run and handed to the scenarios and the
// helpers that need it, so no scenario depends on a package-level variable.
type smokeConfig struct {
	project        string
	baseFile       string
	overrideFile   string
	deployDir      string
	controllerURL  string
	proxyURL       string
	controllerAddr string
	proxyAddr      string
	token          string
	proxyKey       string
}

// smokeEvidence is what the scenarios leave for the later ones: the routed
// attempts and the reported failures the final accounting check compares the
// database with.
type smokeEvidence struct {
	controllerRouted agent.Routed
	manualRouted     agent.Routed
	manualAttempt    agent.Attempt
	// networkAgent is what the agent inside the compose network reported,
	// so the accounting can be checked against it as well.
	networkAgent probeResult
	// reported holds the provider failures the client reported, so the
	// accounting can be checked against them.
	reported []reportedFailure
}

// smokeRun is one run: its configuration and the evidence the scenarios
// collect on the way.
type smokeRun struct {
	cfg smokeConfig
	ev  smokeEvidence
}

// loadSmokeConfig reads the configuration of the run from the environment and
// the repository layout.
func loadSmokeConfig(t *testing.T) smokeConfig {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("e2e: cannot determine the working directory: %v", err)
	}
	deployDir := filepath.Join(wd, "..")
	controllerURL := envOr("E2E_CONTROLLER_URL", "http://127.0.0.1:8080")
	proxyURL := envOr("E2E_PROXY_URL", "http://127.0.0.1:4000")
	return smokeConfig{
		project:        envOr("E2E_COMPOSE_PROJECT", "quota-router-e2e"),
		baseFile:       filepath.Join(deployDir, "compose.yaml"),
		overrideFile:   filepath.Join(wd, "compose.e2e.yaml"),
		deployDir:      deployDir,
		controllerURL:  controllerURL,
		proxyURL:       proxyURL,
		controllerAddr: hostPort(t, controllerURL),
		proxyAddr:      hostPort(t, proxyURL),
		token:          envOr("E2E_TOKEN", "e2e-controller-token"),
		proxyKey:       envOr("E2E_PROXY_KEY", "sk-e2e-master-key"),
	}
}

// TestDeploymentSmoke walks the deployment through the scenarios it has to
// survive. The subtests run in order, because each one leaves the deployment
// in the state the next one expects.
func TestDeploymentSmoke(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	run := &smokeRun{cfg: loadSmokeConfig(t)}

	t.Run("the routing request carries metadata only", func(t *testing.T) {
		scenarioRoutingMetadata(t, ctx, run)
	})

	t.Run("a route, a call and a report", func(t *testing.T) {
		scenarioRouteCallReport(t, ctx, run)
	})

	t.Run("the proxy callback reports the attempt", func(t *testing.T) {
		scenarioProxyCallbackReport(t, ctx, run)
	})

	t.Run("an interrupted stream is reported as a partial stream", func(t *testing.T) {
		scenarioInterruptedStream(t, ctx, run)
	})

	t.Run("a caller that walks away is reported as a cancellation", func(t *testing.T) {
		scenarioCancelledStream(t, ctx, run)
	})

	t.Run("the call log keeps no untrusted request field", func(t *testing.T) {
		scenarioCallLogSafety(t, ctx, run)
	})

	t.Run("a controller outage fails closed", func(t *testing.T) {
		scenarioControllerOutage(t, ctx, run)
	})

	t.Run("an explicit manual route serves the outage", func(t *testing.T) {
		scenarioManualRoute(t, ctx, run)
	})

	t.Run("the controller restarts and keeps its state", func(t *testing.T) {
		scenarioControllerRestart(t, ctx, run)
	})

	t.Run("an unusable quota does not route", func(t *testing.T) {
		scenarioUnusableQuota(t, ctx, run)
	})

	t.Run("a provider failure is bounded and is not retried blindly", func(t *testing.T) {
		scenarioProviderFailure(t, ctx, run)
	})

	t.Run("the network boundary holds", func(t *testing.T) {
		scenarioNetworkBoundary(t, ctx, run)
	})

	t.Run("the agent lifecycle works from inside the compose network", func(t *testing.T) {
		scenarioInNetworkAgent(t, ctx, run)
	})

	t.Run("no prompt and no key in the logs", func(t *testing.T) {
		scenarioLogsCarryNoSecret(t, ctx, run)
	})

	t.Run("the accounting holds", func(t *testing.T) {
		scenarioAccounting(t, ctx, run)
	})
}
