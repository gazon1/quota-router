package deploy

import (
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The conditions of the jobs of the workflow are the decision of the
// publication, and the test proves what they decide and not how they are
// written. The grammar of the conditions of this workflow is small: the
// answers of the gate job, compared with a literal, joined by && and ||.
// The test knows that grammar and nothing else, so a condition of another
// shape fails the test instead of passing it unproven.

// gateOperand is one comparison of the grammar of the conditions: the
// answer of the gate job and the literal it is compared with.
var gateOperand = regexp.MustCompile(`needs\.gate\.outputs\.(\w+)\s*(==|!=)\s*'([^']*)'`)

// evaluateGateCondition reads the condition of a job for the given answers
// of the gate job.
func evaluateGateCondition(t *testing.T, condition string, answers map[string]string) bool {
	t.Helper()
	expression := strings.TrimSpace(condition)
	expression = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(expression, "${{"), "}}"))
	require.NotEmpty(t, expression, "the condition is empty")

	// The whole expression has to be the grammar and nothing else.
	rest := gateOperand.ReplaceAllString(expression, "")
	rest = strings.ReplaceAll(rest, "&&", "")
	rest = strings.ReplaceAll(rest, "||", "")
	assert.Equal(t, "", strings.TrimSpace(rest),
		"the condition %q holds a form the test does not know", condition)

	for _, group := range strings.Split(expression, "||") {
		holds := true
		for _, factor := range strings.Split(group, "&&") {
			match := gateOperand.FindStringSubmatch(strings.TrimSpace(factor))
			require.NotNil(t, match, "the condition %q holds a form the test does not know", condition)
			answer, known := answers[match[1]]
			require.True(t, known, "the condition %q names the unknown answer %q", condition, match[1])
			equal := answer == match[3]
			if match[2] == "!=" {
				equal = !equal
			}
			holds = holds && equal
		}
		if holds {
			return true
		}
	}
	return false
}

// TestTheJobsFollowTheDecisionOfTheGate proves that the jobs of the
// workflow follow the answer of the gate for every combination of the
// answers: the job that publishes runs exactly when the run may publish
// and the artifact of the run can change, and the jobs that build and
// prove without publishing run exactly when it does not.
func TestTheJobsFollowTheDecisionOfTheGate(t *testing.T) {
	document := readImageWorkflow(t)
	gate, ok := document.Jobs["gate"]
	require.True(t, ok, "the workflow has no gate job")
	publish, ok := document.Jobs["publish"]
	require.True(t, ok, "the workflow has no publish job")
	image, ok := document.Jobs["image"]
	require.True(t, ok, "the workflow has no image job")
	reproducible, ok := document.Jobs["reproducible"]
	require.True(t, ok, "the workflow has no reproducible job")

	// The gate job always runs: it is the decision itself.
	assert.Empty(t, gate.If, "the gate job does not always run")

	// The answers of the gate job reach the jobs that wait for it.
	for _, name := range []string{"publish", "image", "reproducible"} {
		job := document.Jobs[name]
		assert.Contains(t, job.Needs, "gate", "the job %q does not wait for the decision", name)
	}

	for _, publishAnswer := range []string{"true", "false"} {
		for _, canChange := range []string{"true", "false"} {
			answers := map[string]string{"publish": publishAnswer, "can_change": canChange}
			mayPublish := publishAnswer == "true" && canChange == "true"
			name := publishAnswer + "/" + canChange
			t.Run(name, func(t *testing.T) {
				assert.Equal(t, mayPublish, evaluateGateCondition(t, publish.If, answers),
					"the publish job does not follow the decision of the gate")
				assert.Equal(t, !mayPublish, evaluateGateCondition(t, image.If, answers),
					"the image job does not follow the decision of the gate")
				assert.Equal(t, !mayPublish, evaluateGateCondition(t, reproducible.If, answers),
					"the reproducible job does not follow the decision of the gate")
			})
		}
	}
}

// TestTheDigestReachesThePinThroughTheProofs proves that the digest of the
// run is the one that the proof runs against and the one that the pin
// names: the pull, the checks and the crash matrix read the digest of the
// build of the run, and the pin is written after them.
func TestTheDigestReachesThePinThroughTheProofs(t *testing.T) {
	document := readImageWorkflow(t)
	publish := document.Jobs["publish"]

	digest, digestAt := stepOf(t, publish, "digest")
	pull, pullAt := stepOf(t, publish, "pull")
	proof, proofAt := stepOf(t, publish, "proof")
	crash, crashAt := stepOf(t, publish, "crash")
	pinFile, pinFileAt := stepOf(t, publish, "pin-file")
	pinOverlay, pinOverlayAt := stepOf(t, publish, "pin-overlay")
	_, pinPRAt := stepOf(t, publish, "pin-pr")

	// The order of the proofs and of the pin.
	assert.Less(t, digestAt, pullAt, "the image is pulled before its digest is known")
	assert.Less(t, pullAt, proofAt, "the published image is checked before it is pulled")
	assert.Less(t, proofAt, crashAt, "the crash matrix runs before the checks of the image")
	assert.Less(t, crashAt, pinFileAt, "the pin is written before the crash matrix of the published digest")
	assert.Less(t, pinFileAt, pinOverlayAt, "the overlay is pinned before the file of the pin")
	assert.Less(t, pinOverlayAt, pinPRAt, "the pull request of the pin is written before the overlay is pinned")

	// The digest of the run is the one that every proof and the pin read.
	for _, step := range []workflowStep{pull, proof, crash} {
		assert.Contains(t, step.Run, "steps.digest.outputs.image",
			"the proof does not read the digest of the run")
	}
	assert.Equal(t, "${{ steps.publish.outputs.digest }}", digest.Env["BUILD_DIGEST"],
		"the digest of the run does not come from the build of the run")
	assert.Contains(t, pinFile.Run, "steps.digest.outputs.digest",
		"the file of the pin does not name the digest of the run")
	assert.Contains(t, pinOverlay.Run, "steps.digest.outputs.digest",
		"the overlay of the deployment does not name the digest of the run")
}
