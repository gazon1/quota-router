package deploy

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

// The gate of the publication is a decision of the repository, not a piece
// of the wiring of the workflow: the script that makes it is tested here
// with the events and the refs of a real run. The workflow is read only to
// prove that its jobs follow that answer, and that the digest reaches the
// deployment pin after the proof of the published digest.

// TestPublishGateDecidesThePublication proves that only a merge into main
// publishes the image, and that a manual run that asks for the publication
// of a branch that was never merged is refused with an error instead of
// ending quietly.
func TestPublishGateDecidesThePublication(t *testing.T) {
	cases := []struct {
		name string
		// The context of the run: the event, the ref and the answer of the
		// operator to the input of the manual run.
		event   string
		ref     string
		publish string
		// The answer of the gate: the run may publish, or it may not, or
		// the gate refuses the run.
		wantPublish string
		wantRefused bool
	}{
		{
			name:        "a merge into main publishes",
			event:       "push",
			ref:         "refs/heads/main",
			publish:     "",
			wantPublish: "true",
		},
		{
			name:        "a push to a feature branch publishes nothing",
			event:       "push",
			ref:         "refs/heads/feature",
			publish:     "",
			wantPublish: "false",
		},
		{
			name:        "a pull request publishes nothing",
			event:       "pull_request",
			ref:         "refs/pull/187/merge",
			publish:     "",
			wantPublish: "false",
		},
		{
			name:        "a manual run of main that asks for a publication publishes",
			event:       "workflow_dispatch",
			ref:         "refs/heads/main",
			publish:     "true",
			wantPublish: "true",
		},
		{
			name:        "a manual run of main that asks for nothing publishes nothing",
			event:       "workflow_dispatch",
			ref:         "refs/heads/main",
			publish:     "false",
			wantPublish: "false",
		},
		{
			name:        "a manual run of a feature branch that asks for nothing publishes nothing",
			event:       "workflow_dispatch",
			ref:         "refs/heads/feature",
			publish:     "false",
			wantPublish: "false",
		},
		{
			name:        "a manual run of a feature branch that asks for a publication is refused",
			event:       "workflow_dispatch",
			ref:         "refs/heads/feature",
			publish:     "true",
			wantRefused: true,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			output := filepath.Join(t.TempDir(), "gate-output")
			command := exec.Command("bash", filepath.Join("bifrost-spike", "publish-gate.sh"))
			command.Env = append(os.Environ(),
				"GITHUB_EVENT_NAME="+testCase.event,
				"GITHUB_REF="+testCase.ref,
				"PUBLISH_INPUT="+testCase.publish,
				"GITHUB_OUTPUT="+output,
			)
			result, err := command.CombinedOutput()
			if testCase.wantRefused {
				assert.Error(t, err, "the gate accepted the publication of a branch")
				assert.Contains(t, string(result), "the publication is the gate of a merge")
				// The refusal names the reason and publishes nothing.
				assert.Empty(t, readGateOutput(t, output), "the gate published a refused run")
				return
			}
			require.NoError(t, err, "the gate refused the run: %s", result)
			assert.Equal(t, "publish="+testCase.wantPublish, readGateOutput(t, output))
		})
	}
}

// readGateOutput reads the answer of the gate.
func readGateOutput(t *testing.T, path string) string {
	t.Helper()
	payload, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(payload))
}

// workflowJob is one job of the workflow of the image.
type workflowJob struct {
	If          string            `yaml:"if"`
	Needs       workflowNeeds     `yaml:"needs"`
	Permissions map[string]string `yaml:"permissions"`
	Concurrency workflowConc      `yaml:"concurrency"`
	Outputs     map[string]string `yaml:"outputs"`
	Steps       []workflowStep    `yaml:"steps"`
}

// workflowConc is the concurrency control of a job. The group names the
// queue of the runs, and the flag says whether a run that waits cancels the
// one that runs.
type workflowConc struct {
	Group            string `yaml:"group"`
	CancelInProgress *bool  `yaml:"cancel-in-progress"`
}

// workflowNeeds is the list of the jobs a job waits for. The workflow names
// one job or a list of them.
type workflowNeeds []string

// UnmarshalYAML reads the list of the jobs a job waits for.
func (n *workflowNeeds) UnmarshalYAML(value *yaml.Node) error {
	switch value.Kind {
	case yaml.ScalarNode:
		*n = workflowNeeds{value.Value}
	case yaml.SequenceNode:
		var list []string
		if err := value.Decode(&list); err != nil {
			return err
		}
		*n = list
	}
	return nil
}

// workflowStep is one step of a job of the workflow.
type workflowStep struct {
	ID              string            `yaml:"id"`
	Name            string            `yaml:"name"`
	Run             string            `yaml:"run"`
	Uses            string            `yaml:"uses"`
	If              string            `yaml:"if"`
	ContinueOnError bool              `yaml:"continue-on-error"`
	Env             map[string]string `yaml:"env"`
	With            map[string]string `yaml:"with"`
}

// workflowDocument is the workflow of the image.
type workflowDocument struct {
	On          workflowOn             `yaml:"on"`
	Concurrency workflowConcurrency    `yaml:"concurrency"`
	Jobs        map[string]workflowJob `yaml:"jobs"`
}

// workflowConcurrency is the concurrency control of the workflow. The flag
// of the workflow is an expression of the event of the run, so it is read
// as the text of that expression and not as a boolean.
type workflowConcurrency struct {
	Group            string `yaml:"group"`
	CancelInProgress string `yaml:"cancel-in-progress"`
}

// workflowOn are the events that start the workflow.
type workflowOn struct {
	PullRequest workflowPullRequest `yaml:"pull_request"`
}

// workflowPullRequest is the pull request trigger of the workflow.
type workflowPullRequest struct {
	Paths []string `yaml:"paths"`
}

// readImageWorkflow reads the workflow of the image.
func readImageWorkflow(t *testing.T) workflowDocument {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", ".github", "workflows", "bifrost-image.yml"))
	require.NoError(t, err, "read the workflow of the image")
	var document workflowDocument
	require.NoError(t, yaml.Unmarshal(raw, &document), "parse the workflow of the image")
	return document
}

// proofJobs are the jobs of the workflow that prove one domain of the
// image. Every one of them runs a proof of the run on the image of the
// run, and every one of them names its domain, so a failure of a proof is
// a failure of a domain and not of a job that proves everything.
var proofJobs = []string{"image-check", "spool", "crash", "conformance", "managed-path", "overlay"}

// proofDomains are the domains of the summary of every proof job. The job
// of the checks of the image proves two things and writes two reports: the
// checks of the image and the proof of the cancellation. Every report has
// its own section, and a report that is not summarized is a report that
// nobody reads.
var proofDomains = map[string][]string{
	"image-check":  {"image", "cancellation"},
	"spool":        {"spool"},
	"crash":        {"crash"},
	"conformance":  {"conformance"},
	"managed-path": {"managed-path"},
	"overlay":      {"overlay"},
}

// readRunScript reads the shared entry point of the proofs of the image.
// The workflow and the operator run the same commands, and the script is
// the one place where they are written down.
func readRunScript(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "deploy", "run-bifrost-ci.sh"))
	require.NoError(t, err, "read the entry point of the proofs of the image")
	return string(raw)
}

// stepOf returns the step of a job with the given id and the place it
// stands at. The tests of the workflow look at the ids of the steps and at
// the order of the steps: the text of a step is allowed to change, the
// contract of the workflow is not.
func stepOf(t *testing.T, job workflowJob, id string) (workflowStep, int) {
	t.Helper()
	for position, step := range job.Steps {
		if step.ID == id {
			return step, position
		}
	}
	require.Fail(t, "the job has no step with the id "+id)
	return workflowStep{}, -1
}

// requiresCondition proves that the condition of a job or a step holds a
// gate on the exact answer of the gate. The answer has to be the one the
// publication waits for: a condition that holds for another answer is a
// condition that does not hold.
func requiresCondition(t *testing.T, what string, condition string, output string, answer string) {
	t.Helper()
	assert.Contains(t, condition, "needs.gate.outputs."+output+" == '"+answer+"'",
		"%s does not wait for the answer %q of the gate", what, answer)
}

// TestImageWorkflowFollowsTheGate proves that the jobs of the workflow follow
// the answer of the gate: the job that publishes and the job that builds
// without publishing read the same decision, and the job that decides holds
// no rights to write anything.
func TestImageWorkflowFollowsTheGate(t *testing.T) {
	document := readImageWorkflow(t)
	gate, ok := document.Jobs["gate"]
	require.True(t, ok, "the workflow has no gate job")
	for name, right := range gate.Permissions {
		assert.NotEqual(t, "write", right, "the gate holds the right %q", name)
	}
	// The gate answers two questions and both answers are named: the run may
	// publish, and the artifact of the run may differ from the published one.
	assert.Equal(t, "${{ steps.gate.outputs.publish }}", gate.Outputs["publish"])
	assert.Equal(t, "${{ steps.decision.outputs.publish }}", gate.Outputs["can_change"])
	stepOf(t, gate, "gate")
	stepOf(t, gate, "decision")
	for _, step := range gate.Steps {
		assert.NotContains(t, step.Uses, "docker/build-push-action", "the gate builds an image")
		assert.NotContains(t, step.Uses, "create-pull-request", "the gate opens a pull request")
	}

	publish, ok := document.Jobs["publish"]
	require.True(t, ok, "the workflow has no publish job")
	image, ok := document.Jobs["image"]
	require.True(t, ok, "the workflow has no image job")
	// The publication starts only when both answers are yes, and the path
	// that publishes nothing is the other side of the same decision.
	requiresCondition(t, "the publish job", publish.If, "publish", "true")
	requiresCondition(t, "the publish job", publish.If, "can_change", "true")
	assert.NotContains(t, publish.If, "!= 'true'", "the publish job publishes on a negative answer")
	assert.Contains(t, image.If, "needs.gate.outputs.publish != 'true'", "the image job ignores the gate")
	assert.Contains(t, image.If, "needs.gate.outputs.can_change != 'true'", "the image job ignores the artifact")
	assert.Contains(t, publish.Needs, "gate", "the publish job does not wait for the gate")
	assert.Contains(t, image.Needs, "gate", "the image job does not wait for the gate")

	// Every proof of the run waits for the image of the run: a proof that
	// runs against another build than the one of the run proves nothing of
	// the run.
	for _, name := range proofJobs {
		job, ok := document.Jobs[name]
		require.True(t, ok, "the workflow has no %s job", name)
		assert.Contains(t, job.Needs, "image", "the %s job does not wait for the image of the run", name)
	}
}

// TestImageWorkflowRunsTheProofsInTheLockedEnvironment proves that the
// proofs of the image run in one locked environment: the libraries of the
// proofs are declared once, in the manifest of the proofs, and the manifest
// is the lock file of the environment. A second manifest of the same
// libraries would let two runs of the same proof measure two versions of
// the same library.
func TestImageWorkflowRunsTheProofsInTheLockedEnvironment(t *testing.T) {
	document := readImageWorkflow(t)
	// Every job that runs a proof of the image installs the locked
	// environment of the proofs: the contract, the domains and the
	// publication.
	for _, name := range append(append([]string{}, proofJobs...), "contract", "publish") {
		job, ok := document.Jobs[name]
		require.True(t, ok, "the workflow has no %s job", name)
		found := false
		for _, step := range job.Steps {
			if strings.Contains(step.Run, "uv sync --frozen --project deploy/bifrost_proofs") {
				found = true
			}
			assert.NotContains(t, step.Run, "requirements.txt",
				"the %s job installs the proofs outside of the locked environment", name)
		}
		assert.True(t, found, "the %s job does not install the locked environment of the proofs", name)
	}
}

// TestImageWorkflowAddsTheLockedEnvironmentAfterTheSchemaCheck proves that
// the environment of the proofs is on the PATH of the run after the check
// of the schema of the configuration.
//
// The check needs a python with a pip of its own: the venv of uv carries
// none, and a run that puts the venv on the PATH before the check resolves
// the python of the check inside the venv and fails with "No module named
// pip". The proofs that follow the check run with the python of the
// locked environment.
func TestImageWorkflowAddsTheLockedEnvironmentAfterTheSchemaCheck(t *testing.T) {
	document := readImageWorkflow(t)
	for _, name := range []string{"image", "publish"} {
		job, ok := document.Jobs[name]
		require.True(t, ok, "the workflow has no %s job", name)

		// The schema of the configuration is checked with the python of the
		// system, which carries a pip of its own.
		schema, schemaAt := stepOf(t, job, name+"-schema")
		assert.Contains(t, schema.Run, "python3 -m pip install",
			"the %s job checks the schema with a python without a pip of its own", name)
		assert.Contains(t, schema.Run, "check-config-schema.py",
			"the %s job does not check the schema of the configuration", name)

		// The venv of the proofs is on the PATH of the run after that check.
		// The job that only builds the image proves nothing and needs no
		// PATH: the proof of the domain runs in the job of the domain.
		if name == "image" {
			continue
		}
		pathAt := -1
		for position, step := range job.Steps {
			if !strings.Contains(step.Run, "GITHUB_PATH") {
				continue
			}
			pathAt = position
			assert.Contains(t, step.Run, "deploy/bifrost_proofs/.venv/bin",
				"the %s job puts another environment on the PATH of the run", name)
		}
		require.NotEqual(t, -1, pathAt,
			"the %s job never puts the venv of the proofs on the PATH of the run", name)
		assert.Greater(t, pathAt, schemaAt,
			"the %s job puts the venv of the proofs on the PATH before the check of the schema", name)

		// The environment of the proofs is prepared before the check of the
		// schema, and the preparation does not put it on the PATH yet.
		prepared := false
		for _, step := range job.Steps {
			if !strings.Contains(step.Run, "uv sync --frozen --project deploy/bifrost_proofs") {
				continue
			}
			prepared = true
			assert.NotContains(t, step.Run, "GITHUB_PATH",
				"the %s job puts the venv of the proofs on the PATH before the check of the schema", name)
		}
		assert.True(t, prepared,
			"the %s job does not install the locked environment of the proofs", name)

		// The proofs that follow the check run with the python of the
		// locked environment.
		proofs := 0
		for position, step := range job.Steps {
			if position <= pathAt {
				continue
			}
			assert.NotContains(t, step.Run, "python3 deploy/bifrost-spike/",
				"the proof of the %s job runs with the python of the system", name)
			if !strings.Contains(step.Run, "deploy/run-bifrost-ci.sh") {
				continue
			}
			proofs++
		}
		assert.Greater(t, proofs, 0,
			"the %s job runs no proof after the check of the schema", name)
	}
}

// TestImageWorkflowProvesTheDeploymentOverlay proves that the overlay of
// the deployment is a gate of the run and not a script that somebody runs
// by hand: both jobs call the proof of the overlay, compare its report
// with the committed fixture and upload the report, and the publish job
// proves the overlay before the pin of the deployment is written.
func TestImageWorkflowProvesTheDeploymentOverlay(t *testing.T) {
	document := readImageWorkflow(t)
	script := readRunScript(t)
	for _, name := range []string{"overlay", "publish"} {
		job, ok := document.Jobs[name]
		require.True(t, ok, "the workflow has no %q job", name)

		step, at := stepOf(t, job, "overlay")
		assert.Contains(t, step.Run, "deploy/run-bifrost-ci.sh overlay",
			"the %s job does not prove the overlay of the deployment", name)
		assert.Contains(t, step.Run, "set -eu",
			"the proof of the overlay of the %s job does not stop at the first failure", name)

		// A failed proof is a failed run: the step is not allowed to forgive
		// a failure and to go on.
		assert.Empty(t, step.If,
			"the proof of the overlay of the %s job may be skipped", name)
		assert.NotContains(t, step.Run, "continue-on-error",
			"the proof of the overlay of the %s job forgives a failure", name)
		assert.NotContains(t, step.Run, "|| true",
			"the proof of the overlay of the %s job forgives a failure", name)

		// The image of the proof is an argument of the proof and never a
		// part of a command line that is built out of a file.
		assert.NotContains(t, step.Run, "eval ",
			"the proof of the overlay of the %s job builds its command line", name)

		// The report of the proof is uploaded, so that the state the run
		// stopped in can be looked at.
		uploaded := false
		for position, upload := range job.Steps {
			if position <= at || !strings.Contains(upload.Uses, "actions/upload-artifact") {
				continue
			}
			if upload.With["path"] == "overlay-report.json" &&
				strings.Contains(upload.With["name"], "overlay-report") {
				uploaded = true
			}
		}
		assert.True(t, uploaded,
			"the %s job uploads no report of the proof of the overlay", name)
	}

	// The commands of the proof are written down in the shared entry point
	// of the proofs, so the CI and the operator run the same proof and the
	// same comparison with the committed fixture.
	assert.Contains(t, script, "deploy/bifrost-rollout/overlay-check.py",
		"the entry point of the proofs does not prove the overlay of the deployment")
	assert.Contains(t, script, "overlay-summary.json",
		"the entry point of the proofs does not compare the report of the overlay with the committed evidence")
	// The proof reads the pin of the deployment: a pin without an image is
	// a deployment without a gateway, and the run says so before the proof.
	assert.Contains(t, script, "deploy/bifrost-image.env",
		"the entry point of the proofs does not read the pin of the deployment")
	assert.Contains(t, script, `if [ -z "$pinned" ]`,
		"the entry point of the proofs proves the overlay with an empty pin")

	// The domain of the overlay proves the image of the run: the artifact
	// of the tree under test is the artifact the deployment will run.
	overlay, ok := document.Jobs["overlay"]
	require.True(t, ok, "the workflow has no overlay job")
	domainOverlay, _ := stepOf(t, overlay, "overlay")
	assert.Equal(t, "bifrost-image:ci", domainOverlay.Env["BIFROST_IMAGE"],
		"the overlay job does not prove the overlay with the image of the run")

	// The publish job proves the overlay with the digest it published, and
	// the proof runs before the pin of the deployment is written and before
	// the pull request of the pin is opened.
	publish, ok := document.Jobs["publish"]
	require.True(t, ok, "the workflow has no publish job")
	publishOverlay, overlayAt := stepOf(t, publish, "overlay")
	assert.Contains(t, publishOverlay.Run, "steps.digest.outputs.image",
		"the publish job does not prove the overlay with the digest it published")
	pinnedAt, written := -1, false
	for position, step := range publish.Steps {
		if step.Name == "Write the pinned digest" {
			pinnedAt, written = position, true
		}
	}
	require.True(t, written, "the publish job writes no pinned digest")
	assert.Less(t, overlayAt, pinnedAt,
		"the publish job writes the pin of the deployment before it proves the overlay")
}

// TestImageWorkflowComparesTheReportsWithTheCommittedEvidence proves that
// the reports of the run are compared with the committed fixtures: a proof
// that lost a check is not the proof the fixture describes, and the CI
// never rewrites the fixture.
func TestImageWorkflowComparesTheReportsWithTheCommittedEvidence(t *testing.T) {
	document := readImageWorkflow(t)
	script := readRunScript(t)
	reports, ok := document.Jobs["reports"]
	require.True(t, ok, "the workflow has no reports job")
	step, _ := stepOf(t, reports, "build-reports")
	assert.Contains(t, step.Run, "deploy/run-bifrost-ci.sh reports",
		"the reports of the run are not compared with the committed evidence")
	assert.NotContains(t, step.Run, ">",
		"the comparison of the reports writes the fixture instead of reading it")

	// Every proof of the image is compared with the fixture of that proof,
	// and the comparison is strict in both directions.
	for _, fixture := range []string{
		"e2e-image-summary.json",
		"cancellation-summary.json",
		"conformance-summary.json",
		"managed-path-summary.json",
		"overlay-summary.json",
	} {
		assert.Contains(t, script, fixture,
			"the entry point of the proofs does not compare the report of the run with %s", fixture)
	}

	// The report of the cancellation is the artifact of the run: a run that
	// does not publish it cannot be looked at afterwards.
	uploaded := false
	for _, step := range document.Jobs["image-check"].Steps {
		if strings.Contains(step.Uses, "upload-artifact") &&
			strings.Contains(step.With["path"], "cancellation-report.json") {
			uploaded = true
		}
	}
	assert.True(t, uploaded, "the report of the cancellation is not an artifact of the run")
}

// TestImageWorkflowProvesTheDigestBeforeThePin proves that the digest
// reaches the deployment pin only after the proof ran for the published
// digest itself, and that the path that publishes nothing proves the image
// in the same way.
func TestImageWorkflowProvesTheDigestBeforeThePin(t *testing.T) {
	document := readImageWorkflow(t)
	publish := document.Jobs["publish"]

	// The path that publishes nothing proves the image in the same way: the
	// absence of a publication is not a reason to skip a proof. The proofs
	// of the domains of the run are the jobs of their domain, and the
	// publication proves the same domains against the digest it published.
	imageProof, _ := stepOf(t, document.Jobs["image-check"], "proof")
	assert.NotEmpty(t, imageProof.Run, "the image-check job does not run the checks of the image")
	crashProof, _ := stepOf(t, document.Jobs["crash"], "crash")
	assert.NotEmpty(t, crashProof.Run, "the crash job does not run the crash matrix")
	publishedProof, _ := stepOf(t, document.Jobs["publish"], "proof")
	publishedCrash, _ := stepOf(t, document.Jobs["publish"], "crash")
	assert.NotEmpty(t, publishedProof.Run, "the publish job does not run the checks of the image")
	assert.NotEmpty(t, publishedCrash.Run, "the publish job does not run the crash matrix")

	// The pin is written after the proof of the published digest: the order
	// of the steps is the contract, not the text of a step.
	_, digestAt := stepOf(t, publish, "digest")
	pull, pullAt := stepOf(t, publish, "pull")
	proof, proofAt := stepOf(t, publish, "proof")
	crash, crashAt := stepOf(t, publish, "crash")
	pinFile, pinFileAt := stepOf(t, publish, "pin-file")
	_, pinOverlayAt := stepOf(t, publish, "pin-overlay")
	_, pinPRAt := stepOf(t, publish, "pin-pr")
	assert.Less(t, digestAt, pullAt, "the artifact is pulled before the digest of the run is known")
	assert.Less(t, pullAt, proofAt, "the published artifact is checked before it is pulled")
	assert.Less(t, proofAt, crashAt, "the crash matrix runs before the checks of the image")
	assert.Less(t, crashAt, pinFileAt, "the pin is written before the crash matrix of the published digest")
	assert.Less(t, pinFileAt, pinOverlayAt, "the overlay is changed before the record of the digest")
	assert.Less(t, pinOverlayAt, pinPRAt, "the pull request of the pin is written before the overlay")

	// Every proof runs against the artifact of the run by its digest: a tag
	// is a name that the next publication moves.
	for name, step := range map[string]workflowStep{
		"the pull":         pull,
		"the checks":       proof,
		"the crash matrix": crash,
	} {
		assert.Contains(t, step.Run, "steps.digest.outputs.image",
			"%s does not name the artifact by the digest of the run", name)
	}
	assert.Contains(t, pinFile.Run, "steps.digest.outputs.image",
		"the record of the pin does not name the artifact by the digest of the run")
}

// The published image is identified by the manifest digest with the containerd
// image store and by the config digest with the classic store. The pull check
// accepts both identities of the same manifest.
func TestPublishedImageAcceptsBothDockerImageStores(t *testing.T) {
	document := readImageWorkflow(t)
	publish := document.Jobs["publish"]
	pull, _ := stepOf(t, publish, "pull")
	assert.Contains(t, pull.Run, `test "$config" = "$pulled" || test "$digest" = "$pulled"`,
		"the pull check assumes one Docker image store")
}

// TestImageWorkflowKeepsTheRightsOfThePublication proves that only the job
// that publishes holds the rights to write the deployment pin: the build of
// a pull request needs none of them.
func TestImageWorkflowKeepsTheRightsOfThePublication(t *testing.T) {
	document := readImageWorkflow(t)
	publish := document.Jobs["publish"]
	assert.Equal(t, "write", publish.Permissions["contents"], "the publish job writes a branch")
	assert.Equal(t, "write", publish.Permissions["pull-requests"], "the publish job opens a pull request")

	for name, job := range document.Jobs {
		if name == "publish" {
			continue
		}
		for right, value := range job.Permissions {
			assert.NotEqual(t, "write", value, "the job %q holds the right %q", name, right)
		}
	}
}

// TestImageWorkflowWritesThePinOnlyWhenItPublishes proves that the
// deployment pin belongs to the job that publishes: no other job of the
// workflow writes the file of the digest or opens a pull request with it.
func TestImageWorkflowWritesThePinOnlyWhenItPublishes(t *testing.T) {
	document := readImageWorkflow(t)
	// The steps of the pin are named, and every one of them belongs to the
	// job that publishes: no other job of the workflow writes the file of
	// the digest, changes the overlay or opens the pull request of the pin.
	for name, job := range document.Jobs {
		for _, step := range job.Steps {
			switch step.ID {
			case "pin-file", "pin-overlay", "pin-pr":
				assert.Equal(t, "publish", name, "the job %q writes the deployment pin", name)
			}
			if step.ID != "pin-pr" {
				assert.NotContains(t, step.Uses, "create-pull-request",
					"the job %q opens a pull request", name)
			}
		}
	}
	publish := document.Jobs["publish"]
	pinPR, _ := stepOf(t, publish, "pin-pr")
	assert.Contains(t, pinPR.Uses, "create-pull-request",
		"the step of the pull request of the pin does not open one")
}

// The digest of the artifact is the digest of the image of this run and not
// the digest a mutable tag happens to point at. The script of the repository
// makes that decision, so the test runs it: two runs with two different
// builds and one tag must each name their own artifact.
func TestThePublicationNamesTheArtifactByTheDigestOfItsOwnBuild(t *testing.T) {
	const tag = "ghcr.io/gazon1/quota-router-bifrost:v2.9.0-embedded"
	runs := []struct {
		name   string
		digest string
	}{
		{"the first run", "sha256:" + strings.Repeat("a", 64)},
		{"the second run", "sha256:" + strings.Repeat("b", 64)},
	}
	for _, run := range runs {
		t.Run(run.name, func(t *testing.T) {
			dir := t.TempDir()
			// The index of the build carries the manifest of the image and
			// the attestation of the build. The attestation carries the
			// moment of the build, so the digest of the index moves for a
			// source that did not change: the identity of the artifact is
			// the digest of the manifest of the image.
			manifest := "sha256:" + strings.Repeat("c", 64)
			index := filepath.Join(dir, "index.json")
			require.NoError(t, os.WriteFile(index, []byte(
				indexOf(attestationManifest(strings.Repeat("d", 64), strings.Repeat("c", 64)),
					imageManifest(strings.Repeat("c", 64)))), 0o600))
			fakeDocker(t, dir, index)

			output := filepath.Join(dir, "digest-output")
			digestFile := filepath.Join(dir, "image-digest.txt")
			command := exec.Command("bash", filepath.Join("bifrost-spike", "publish-digest.sh"))
			command.Env = append(os.Environ(),
				"BUILD_DIGEST="+run.digest,
				"IMAGE="+tag,
				"GITHUB_OUTPUT="+output,
				"DIGEST_FILE="+digestFile,
				"DOCKER_COMMAND="+filepath.Join(dir, "docker"),
			)
			result, err := command.CombinedOutput()
			require.NoError(t, err, "the digest of the run was refused: %s", result)
			answer := readGateOutput(t, output)
			assert.Contains(t, answer, "digest="+manifest,
				"the run did not record the digest of the image of its own build")
			assert.Contains(t, answer, "image="+tag+"@"+manifest,
				"the run did not name the artifact by the digest of its own build")
			assert.Contains(t, answer, "index_image="+tag+"@"+run.digest,
				"the run did not name the index that carries its attestations")
			assert.Contains(t, answer, "index_digest="+run.digest,
				"the run did not record the digest of its index")
			// The file of the run names the same digest: the record of the run
			// and the reference of the run cannot drift apart.
			recorded, err := os.ReadFile(digestFile)
			require.NoError(t, err, "read the digest file of the run")
			assert.Equal(t, manifest, strings.TrimSpace(string(recorded)))
		})
	}
}

// The workflow verifies the registry-side attestations of the published
// manifest, not the request that asked BuildKit to create them.
func TestImageWorkflowVerifiesThePublishedAttestations(t *testing.T) {
	document := readImageWorkflow(t)
	publish := document.Jobs["publish"]
	attestation, _ := stepOf(t, publish, "attestation")
	assert.Contains(t, attestation.Run, "verify-attestations.sh")
	assert.Equal(t, "${{ steps.digest.outputs.index_image }}", attestation.Env["INDEX_IMAGE"])
	assert.Equal(t, "${{ steps.digest.outputs.image }}", attestation.Env["IMAGE_REFERENCE"])
}

// fakeDocker writes a Docker of its own for the script of the digest: it
// answers the lookup of the index with the index of the run.
func fakeDocker(t *testing.T, dir string, index string) {
	t.Helper()
	script := "#!/usr/bin/env bash\nset -eu\necho \"$@\" >> \"$DOCKER_CALLS\"\ncat \"$DOCKER_INDEX\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o700))
	t.Setenv("DOCKER_CALLS", filepath.Join(dir, "docker-calls.txt"))
	t.Setenv("DOCKER_INDEX", index)
}

// The attestation verifier accepts the BuildKit layout only when the pinned
// image is the subject and the attestation carries one provenance and one
// SPDX predicate.
func TestTheAttestationVerifierChecksThePublishedImage(t *testing.T) {
	var (
		tag          = "ghcr.io/gazon1/quota-router-bifrost:v2.9.0-embedded"
		indexDigest  = "sha256:" + strings.Repeat("a", 64)
		imageDigest  = "sha256:" + strings.Repeat("c", 64)
		attDigest    = "sha256:" + strings.Repeat("d", 64)
		provDigest   = "sha256:" + strings.Repeat("e", 64)
		sbomDigest   = "sha256:" + strings.Repeat("f", 64)
		imageRef     = "ghcr.io/gazon1/quota-router-bifrost@" + imageDigest
		indexRef     = tag + "@" + indexDigest
		attestation  = attestationDocument(attDigest, imageDigest, provDigest, sbomDigest)
		validIndex   = indexOf(attestationManifest(strings.TrimPrefix(attDigest, "sha256:"), strings.TrimPrefix(imageDigest, "sha256:")), imageManifest(strings.TrimPrefix(imageDigest, "sha256:")))
		missingSBOM  = attestationDocument(attDigest, imageDigest, provDigest, "")
		wrongSubject = attestationDocument(attDigest, "sha256:"+strings.Repeat("b", 64), provDigest, sbomDigest)
	)
	for _, testCase := range []struct {
		name        string
		index       string
		attestation string
		wantError   bool
	}{
		{"valid", validIndex, attestation, false},
		{"missing SBOM", validIndex, missingSBOM, true},
		{"wrong subject", validIndex, wrongSubject, true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "index.json"), []byte(testCase.index), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "attestation.json"), []byte(testCase.attestation), 0o600))
			script := "#!/usr/bin/env bash\nset -eu\nif [[ \"$*\" == *\"$INDEX_REF\"* ]]; then cat \"$ATTESTATION_INDEX\"; else cat \"$ATTESTATION_MANIFEST\"; fi\n"
			require.NoError(t, os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o700))
			report := filepath.Join(dir, "report.txt")
			command := exec.Command("bash", filepath.Join("bifrost-spike", "verify-attestations.sh"))
			command.Env = append(os.Environ(),
				"INDEX_IMAGE="+indexRef,
				"IMAGE_REFERENCE="+imageRef,
				"REPORT="+report,
				"DOCKER_COMMAND="+filepath.Join(dir, "docker"),
				"INDEX_REF="+indexRef,
				"ATTESTATION_INDEX="+filepath.Join(dir, "index.json"),
				"ATTESTATION_MANIFEST="+filepath.Join(dir, "attestation.json"),
			)
			result, err := command.CombinedOutput()
			if testCase.wantError {
				assert.Error(t, err, "the verifier accepted a damaged attestation: %s", result)
				return
			}
			require.NoError(t, err, "the verifier refused a valid attestation: %s", result)
			answer, err := os.ReadFile(report)
			require.NoError(t, err)
			assert.Contains(t, string(answer), "published_image_digest="+imageDigest)
			assert.Contains(t, string(answer), "provenance_predicate_digest="+provDigest)
			assert.Contains(t, string(answer), "sbom_predicate_digest="+sbomDigest)
		})
	}
}

func attestationDocument(digest, subject, provenance, sbom string) string {
	layers := []string{
		`{"mediaType":"application/vnd.in-toto+json","digest":"` + provenance + `","size":1,"annotations":{"in-toto.io/predicate-type":"https://slsa.dev/provenance/v1"}}`,
	}
	if sbom != "" {
		layers = append(layers, `{"mediaType":"application/vnd.in-toto+json","digest":"`+sbom+`","size":1,"annotations":{"in-toto.io/predicate-type":"https://spdx.dev/Document"}}`)
	}
	return `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","artifactType":"application/vnd.docker.attestation.manifest.v1+json","config":{"mediaType":"application/vnd.oci.empty.v1+json","digest":"sha256:44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a","size":2},"layers":[` +
		strings.Join(layers, ",") + `],"subject":{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"` + subject + `","size":1}}`
}

// A build that reported no usable digest is a failed run: the proof and the
// pin of an artifact nobody can name would be a proof of nothing.
func TestThePublicationRefusesABuildWithoutADigest(t *testing.T) {
	for name, digest := range map[string]string{
		"no digest":       "",
		"a truncated one": "sha256:abc",
		"a tag":           "v2.9.0-embedded",
		"another form":    "sha512:" + strings.Repeat("a", 64),
	} {
		t.Run(name, func(t *testing.T) {
			output := filepath.Join(t.TempDir(), "digest-output")
			command := exec.Command("bash", filepath.Join("bifrost-spike", "publish-digest.sh"))
			command.Env = append(os.Environ(),
				"BUILD_DIGEST="+digest,
				"IMAGE=ghcr.io/gazon1/quota-router-bifrost:v2.9.0-embedded",
				"GITHUB_OUTPUT="+output,
			)
			result, err := command.CombinedOutput()
			assert.Error(t, err, "the run accepted a build without a usable digest")
			assert.Contains(t, string(result), "no image was proven")
			assert.Empty(t, readGateOutput(t, output), "the refused run named an artifact")
		})
	}
}

// The workflow takes the digest of the artifact from the build of the run and
// uses the immutable reference everywhere the artifact is proven, pulled and
// pinned. A tag is never the source of the identity of the artifact.
func TestTheWorkflowProvesAndPinsTheImmutableReference(t *testing.T) {
	document := readImageWorkflow(t)
	publish := document.Jobs["publish"]
	require.NotEmpty(t, publish.Steps, "the publish job has no steps")

	// The digest of the run comes from the build of the run.
	fromBuild := false
	for _, step := range publish.Steps {
		if step.Env["BUILD_DIGEST"] != "" {
			fromBuild = true
			assert.Contains(t, step.Env["BUILD_DIGEST"], "steps.publish.outputs.digest",
				"the digest of the run does not come from the build of the run")
		}
	}
	assert.True(t, fromBuild, "the publication does not take the digest of its own build")

	// Every use of the artifact names it by the digest of the run, and the
	// pin of the deployment names the same artifact.
	pull, _ := stepOf(t, publish, "pull")
	proof, _ := stepOf(t, publish, "proof")
	crash, _ := stepOf(t, publish, "crash")
	pinFile, _ := stepOf(t, publish, "pin-file")
	pinOverlay, _ := stepOf(t, publish, "pin-overlay")
	pin := pinFile.Run + pinOverlay.Run
	for name, step := range map[string]workflowStep{
		"the pull":         pull,
		"the checks":       proof,
		"the crash matrix": crash,
	} {
		assert.Contains(t, step.Run, "steps.digest.outputs.image",
			"%s names the artifact by a mutable tag", name)
	}
	assert.Contains(t, pin, "steps.digest.outputs.image",
		"the deployment pin does not name the artifact by the digest of the run")
	assert.NotContains(t, pin, "steps.publish.outputs.digest",
		"the deployment pin reads the digest of the build directly")
}

// Two publications of the same branch must not compete for the deployment
// pin, and a publication that already started must not be cancelled.
func TestThePublicationDoesNotRaceTheDeploymentPin(t *testing.T) {
	document := readImageWorkflow(t)
	publish := document.Jobs["publish"]
	assert.NotEmpty(t, publish.Concurrency.Group, "the publication has no concurrency control")
	assert.Contains(t, publish.Concurrency.Group, "github.ref",
		"the concurrency control does not separate the branches")
	if publish.Concurrency.CancelInProgress != nil {
		assert.False(t, *publish.Concurrency.CancelInProgress,
			"a publication that started would be cancelled")
	}

	// The concurrency serializes the publications, but the pull request of
	// the pin is the other half of the race: two publications must not leave
	// two pull requests open, and merging the older one must not roll the
	// deployment back to an older image.
	pin := ""
	plan := false
	closes := false
	for _, step := range publish.Steps {
		if strings.Contains(step.Uses, "create-pull-request") {
			pin = step.With["branch"]
		}
		if strings.Contains(step.Run, "pin-pr.sh") {
			plan = true
		}
		if strings.Contains(step.Run, "close-pin-prs.sh") {
			closes = true
		}
	}
	assert.True(t, plan, "the publication does not decide the plan of the deployment pin")
	assert.True(t, closes, "the publication does not close the pull requests of the older publications")
	assert.NotEmpty(t, pin, "the pull request of the pin has no branch")
	assert.NotContains(t, pin, "github.sha",
		"the branch of the pin is the branch of one commit, so two publications open two pull requests")
	assert.Contains(t, pin, "steps.pin.outputs.branch",
		"the branch of the pin is not the decision of the repository")
}

// The leftovers of the older publications are closed before the pull request
// of the newest publication is written, and the run proves that no leftover is
// open any more. The order and the proof are the script of the repository, so
// the test runs the script against a repository of its own.
func TestThePublicationClosesTheOlderPinPullRequestsBeforeTheNewOne(t *testing.T) {
	t.Run("the leftovers are closed and the pin is the only pull request left", func(t *testing.T) {
		dir := t.TempDir()
		fakeGitHub(t, dir)
		open := filepath.Join(dir, "open-prs.txt")
		require.NoError(t, os.WriteFile(open, []byte("9 bifrost-image/old\n10 bifrost-image/pin\n"), 0o600))
		list := filepath.Join(dir, "close.txt")
		require.NoError(t, os.WriteFile(list, []byte("9\n"), 0o600))
		calls := filepath.Join(dir, "calls.txt")

		command := exec.Command("bash", filepath.Join("bifrost-spike", "close-pin-prs.sh"), list)
		command.Env = append(os.Environ(),
			"GH_COMMAND="+filepath.Join(dir, "gh"),
			"GH_OPEN="+open,
			"GH_CALLS="+calls,
		)
		result, err := command.CombinedOutput()
		require.NoError(t, err, "the leftovers were not closed: %s", result)

		recorded, err := os.ReadFile(calls)
		require.NoError(t, err, "read the calls of the repository")
		assert.Contains(t, string(recorded), "pr close 9",
			"the leftover of the older publication was not closed")
		left, err := os.ReadFile(open)
		require.NoError(t, err, "read the open pull requests")
		assert.NotContains(t, string(left), "bifrost-image/old",
			"the leftover of the older publication is still open")
		assert.Contains(t, string(left), "bifrost-image/pin",
			"the pull request of the pin was closed")
	})

	t.Run("a leftover that stayed open stops the publication", func(t *testing.T) {
		dir := t.TempDir()
		fakeGitHub(t, dir)
		open := filepath.Join(dir, "open-prs.txt")
		require.NoError(t, os.WriteFile(open, []byte("9 bifrost-image/old\n"), 0o600))
		list := filepath.Join(dir, "close.txt")
		require.NoError(t, os.WriteFile(list, []byte("9\n"), 0o600))
		calls := filepath.Join(dir, "calls.txt")

		command := exec.Command("bash", filepath.Join("bifrost-spike", "close-pin-prs.sh"), list)
		command.Env = append(os.Environ(),
			"GH_COMMAND="+filepath.Join(dir, "gh"),
			"GH_OPEN="+open,
			"GH_CALLS="+calls,
			// The repository does not close the leftover, so it is still open
			// after the closing.
			"GH_KEEPS=9",
		)
		result, err := command.CombinedOutput()
		assert.Error(t, err, "the publication continued with a leftover that is still open")
		assert.Contains(t, string(result), "is still open",
			"the run did not say that a leftover is still open")
	})
}

// fakeGitHub writes a repository of its own for the script of the pin: it
// answers the calls of the script and keeps the pull requests that are open.
// The pull request named by GH_KEEPS stays open, so the proof of the script
// can be seen to fail.
func fakeGitHub(t *testing.T, dir string) {
	t.Helper()
	script := `#!/usr/bin/env bash
set -eu
echo "$1 $2 ${3:-}" >> "$GH_CALLS"
if [ "$1" = "pr" ] && [ "$2" = "close" ]; then
  number=$3
  if [ "${GH_KEEPS:-}" = "$number" ]; then
    exit 0
  fi
  grep -v "^$number " "$GH_OPEN" > "$GH_OPEN.new" || true
  mv "$GH_OPEN.new" "$GH_OPEN"
  exit 0
fi
if [ "$1" = "pr" ] && [ "$2" = "list" ]; then
  cat "$GH_OPEN"
  exit 0
fi
exit 1
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0o700))
}

// The pull request of the newest publication is written after the leftovers
// of the older ones are closed: while a leftover is open, it can be merged
// over the pin of the newest publication.
func TestThePublicationClosesTheLeftoversBeforeItWritesThePin(t *testing.T) {
	document := readImageWorkflow(t)
	publish := document.Jobs["publish"]
	close := -1
	pin := -1
	for position, step := range publish.Steps {
		if strings.Contains(step.Run, "close-pin-prs.sh") {
			close = position
		}
		if strings.Contains(step.Uses, "create-pull-request") {
			pin = position
		}
	}
	require.NotEqual(t, -1, close, "the publication does not close the leftovers of the older publications")
	require.NotEqual(t, -1, pin, "the publication does not write the pull request of the pin")
	assert.Less(t, close, pin,
		"the leftovers are closed after the pin is written, so one of them can still be merged over it")
}

// The deployment pin lives in one pull request. Two publications update that
// one pull request, and the pull request of an older publication is closed,
// so a stale digest cannot be merged over the pin of the newest publication.
// The decision is the script of the repository, so the test runs it.
func TestThePublicationKeepsOneDeploymentPinPullRequest(t *testing.T) {
	cases := []struct {
		name string
		// the open pull requests of the publications, as the workflow reads
		// them from the repository
		open string
		// the pull requests the publication closes
		wantClose []string
	}{
		{
			name:      "the second publication updates the pull request of the first one",
			open:      "10 bifrost-image/pin\n",
			wantClose: []string{},
		},
		{
			name:      "the pull request of an older publication is closed",
			open:      "9 bifrost-image/48e9e6b7b17e63652d7ed1548bfe278c3e382299\n10 bifrost-image/pin\n",
			wantClose: []string{"9"},
		},
		{
			name:      "a publication that only left a leftover closes it",
			open:      "9 bifrost-image/48e9e6b7b17e63652d7ed1548bfe278c3e382299\n",
			wantClose: []string{"9"},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			list := filepath.Join(dir, "open-pin-prs.txt")
			output := filepath.Join(dir, "pin-output.txt")
			require.NoError(t, os.WriteFile(list, []byte(testCase.open), 0o600))
			command := exec.Command("bash", filepath.Join("bifrost-spike", "pin-pr.sh"), list)
			command.Env = append(os.Environ(), "GITHUB_OUTPUT="+output)
			result, err := command.CombinedOutput()
			require.NoError(t, err, "the plan of the pin was refused: %s", result)
			answer := readGateOutput(t, output)
			assert.Contains(t, answer, "branch=bifrost-image/pin",
				"the publication does not pin the deployment in one branch")
			closed := closedPullRequests(answer)
			assert.Equal(t, testCase.wantClose, closed,
				"the publication closed the wrong pull requests")
		})
	}
}

// closedPullRequests reads the pull requests the plan of the pin closes. The
// answer of a script of the repository is written in the format of the
// outputs of a workflow: a value is a line, and a list is a block.
func closedPullRequests(answer string) []string {
	closed := []string{}
	lines := strings.Split(answer, "\n")
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if strings.HasPrefix(line, "close=") {
			closed = append(closed, strings.TrimPrefix(line, "close="))
			continue
		}
		if line != "close<<EOF" {
			continue
		}
		for i++; i < len(lines) && lines[i] != "EOF"; i++ {
			closed = append(closed, lines[i])
		}
	}
	return closed
}

// The list of the pull requests the publication closes is written as a block,
// so a number cannot be read as the end of the list and the rest of the
// numbers are lost.
func TestThePlanOfThePinNamesEveryPullRequestItCloses(t *testing.T) {
	dir := t.TempDir()
	list := filepath.Join(dir, "open-pin-prs.txt")
	output := filepath.Join(dir, "pin-output.txt")
	require.NoError(t, os.WriteFile(list, []byte("9 bifrost-image/first\n11 bifrost-image/second\n12 bifrost-image/pin\n"), 0o600))
	command := exec.Command("bash", filepath.Join("bifrost-spike", "pin-pr.sh"), list)
	command.Env = append(os.Environ(), "GITHUB_OUTPUT="+output)
	result, err := command.CombinedOutput()
	require.NoError(t, err, "the plan of the pin was refused: %s", result)
	answer := readGateOutput(t, output)
	assert.Contains(t, answer, "close<<EOF", "the plan does not write a block of pull requests")
	assert.Contains(t, answer, "\n9\n11\n", "the plan lost a pull request to close: %q", answer)
}

// The configuration of the gateway is generated. A change of the generator
// or of the catalogue it projects changes the document the gateway runs, so
// the check of the image has to run for it like it runs for the document.
func TestThePullRequestCheckRunsForEveryInputOfTheGeneratedConfiguration(t *testing.T) {
	document := readImageWorkflow(t)
	paths := document.On.PullRequest.Paths
	require.NotEmpty(t, paths, "the workflow does not filter the pull requests by their paths")
	for _, want := range []string{
		"internal/bifrostconfig/**",
		"internal/config/**",
		"internal/settings/**",
		"cmd/bifrost-config/**",
		"deploy/bifrost-config.json",
		"config.example.yaml",
	} {
		assert.Contains(t, paths, want,
			"a change of %s does not run the check of the image", want)
	}
}

// The decision of the publication is a script of the repository: a merge
// that changes none of the sources of the image publishes nothing, and a
// merge that changes one of them publishes. The test runs the script
// against a repository of its own, so the decision is proven and not only
// described.
//
// Every input of the build is a source of the image, and the workflow is one
// of them: it names the context, the arguments, the platforms and the
// settings of BuildKit, so a change of it can change the bytes of the
// artifact even when no file of the build changes.
func TestThePublicationDecidesFromTheSourcesOfTheImage(t *testing.T) {
	cases := []struct {
		name string
		// the change of the merge, as the paths of the repository
		change      map[string]string
		wantPublish string
	}{
		{
			name:        "a merge that changes the documentation publishes nothing",
			change:      map[string]string{"docs/bifrost-rollout.md": "a line of the runbook\n"},
			wantPublish: "false",
		},
		{
			name:        "a merge that changes the tests of the repository publishes nothing",
			change:      map[string]string{"deploy/bifrost_image_workflow_test.go": "a line of a test\n"},
			wantPublish: "false",
		},
		{
			name:        "a merge that changes the hook sources publishes",
			change:      map[string]string{"deploy/bifrost-spike/embedded/quota_decision/plugin.go": "// a change\n"},
			wantPublish: "true",
		},
		{
			name:        "a merge that changes the patch of the hook publishes",
			change:      map[string]string{"deploy/bifrost-spike/embedded/plugins.patch": "// a change\n"},
			wantPublish: "true",
		},
		{
			name:        "a merge that changes the tests of the hook publishes",
			change:      map[string]string{"deploy/bifrost-spike/embedded/quota_decision/usage_test.go": "// a change\n"},
			wantPublish: "true",
		},
		{
			name:        "a merge that changes the Dockerfile publishes",
			change:      map[string]string{"deploy/bifrost-spike/Dockerfile.embedded": "# a change\n"},
			wantPublish: "true",
		},
		{
			name:        "a merge that changes the pinned upstream publishes",
			change:      map[string]string{"deploy/bifrost-spike/bifrost-source.lock": "commit=0000000000000000000000000000000000000000\n"},
			wantPublish: "true",
		},
		{
			name:        "a merge that changes the configuration publishes",
			change:      map[string]string{"deploy/bifrost-config.json": "{\"changed\":true}\n"},
			wantPublish: "true",
		},
		{
			name:        "a merge that changes the workflow of the image publishes",
			change:      map[string]string{".github/workflows/bifrost-image.yml": "# a change of the parameters of the build\n"},
			wantPublish: "true",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			repo := newSourcesRepository(t)
			published := commitSourcesRepository(t, repo, map[string]string{})
			writeSourceCommit(t, repo, published)
			commitSourcesRepository(t, repo, testCase.change)

			output := filepath.Join(t.TempDir(), "decision-output")
			command := exec.Command("bash", filepath.Join(repo, "deploy", "bifrost-spike", "publish-decision.sh"))
			command.Dir = repo
			command.Env = append(os.Environ(), "GITHUB_OUTPUT="+output)
			result, err := command.CombinedOutput()
			require.NoError(t, err, "the decision of the publication failed: %s", result)
			assert.Equal(t, "publish="+testCase.wantPublish, readGateOutput(t, output))
		})
	}
}

// A published artifact whose source commit is unknown here may differ from
// the artifact of the run: the publication publishes, because a guess that
// the artifact cannot change is a wrong pin.
func TestThePublicationPublishesWhenThePublishedSourceIsUnknown(t *testing.T) {
	cases := []struct {
		name string
		// the content of the file of the pin, and whether the file is there
		pin    string
		absent bool
	}{
		{name: "the pin names no source commit", pin: "BIFROST_IMAGE=ghcr.io/gazon1/quota-router-bifrost:v2.9.0-embedded\n"},
		{name: "the pin names a commit that is not here", pin: "BIFROST_SOURCE_COMMIT=0000000000000000000000000000000000000000\n"},
		{name: "the pin is not there at all", absent: true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			repo := newSourcesRepository(t)
			commitSourcesRepository(t, repo, map[string]string{})
			if !testCase.absent {
				require.NoError(t, os.WriteFile(filepath.Join(repo, "deploy", "bifrost-image.env"),
					[]byte(testCase.pin), 0o600))
			}

			output := filepath.Join(t.TempDir(), "decision-output")
			command := exec.Command("bash", filepath.Join(repo, "deploy", "bifrost-spike", "publish-decision.sh"))
			command.Dir = repo
			command.Env = append(os.Environ(), "GITHUB_OUTPUT="+output)
			result, err := command.CombinedOutput()
			require.NoError(t, err, "the decision of the publication failed: %s", result)
			assert.Equal(t, "publish=true", readGateOutput(t, output))
		})
	}
}

// newSourcesRepository writes a repository of its own with the sources of
// the image and the script of the decision of the publication.
func newSourcesRepository(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	files := map[string]string{
		"deploy/bifrost-spike/bifrost-source.lock":                   "repository=https://example.invalid/bifrost\ntag=transports/v2.9.0\ncommit=0b3f2a6bef7a6fe52f31fd7a7bde524d96a9492e\n",
		"deploy/bifrost-spike/checkout-upstream.sh":                  "#!/usr/bin/env bash\n# a checkout\n",
		"deploy/bifrost-spike/Dockerfile.embedded":                   "# a build\n",
		"deploy/bifrost-spike/embedded/quota_decision/plugin.go":     "package quota_decision\n",
		"deploy/bifrost-spike/embedded/quota_decision/usage_test.go": "package quota_decision\n",
		"deploy/bifrost-spike/embedded/plugins.patch":                "--- a patch\n",
		"deploy/bifrost-config.json":                                 "{}\n",
		".github/workflows/bifrost-image.yml":                        "name: Bifrost image\n",
	}
	for name, content := range files {
		path := filepath.Join(repo, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	}
	// The list of the inputs of the image is a file of the repository: the
	// decision reads it, so the test copies it too.
	list, err := os.ReadFile(filepath.Join("bifrost-spike", "image-inputs.txt"))
	require.NoError(t, err, "read the list of the inputs of the image")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "deploy", "bifrost-spike", "image-inputs.txt"),
		list, 0o600))
	// The script of the decision is the one of the repository: the test
	// runs it where it lives.
	script, err := os.ReadFile(filepath.Join("bifrost-spike", "publish-decision.sh"))
	require.NoError(t, err, "read the script of the decision")
	require.NoError(t, os.WriteFile(filepath.Join(repo, "deploy", "bifrost-spike", "publish-decision.sh"),
		script, 0o700))
	commitSourcesRepository(t, repo, map[string]string{})
	return repo
}

// commitSourcesRepository writes the changes and commits them.
func commitSourcesRepository(t *testing.T, repo string, changes map[string]string) string {
	t.Helper()
	for name, content := range changes {
		path := filepath.Join(repo, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	}
	run := func(args ...string) string {
		command := exec.Command("git", args...)
		command.Dir = repo
		command.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=proof", "GIT_AUTHOR_EMAIL=proof@example.invalid",
			"GIT_COMMITTER_NAME=proof", "GIT_COMMITTER_EMAIL=proof@example.invalid")
		result, err := command.CombinedOutput()
		require.NoError(t, err, "git %s failed: %s", strings.Join(args, " "), result)
		return strings.TrimSpace(string(result))
	}
	if _, err := os.Stat(filepath.Join(repo, ".git")); err != nil {
		run("init", "--quiet")
	}
	run("add", "--all")
	run("commit", "--quiet", "--allow-empty", "-m", "a change")
	return run("rev-parse", "HEAD")
}

// writeSourceCommit writes the commit of the source of the published
// artifact into the file of the pin.
func writeSourceCommit(t *testing.T, repo string, commit string) {
	t.Helper()
	path := filepath.Join(repo, "deploy", "bifrost-image.env")
	content := "BIFROST_IMAGE=ghcr.io/gazon1/quota-router-bifrost:v2.9.0-embedded\n" +
		"BIFROST_SOURCE_COMMIT=" + commit + "\n"
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
}

// The workflow proves the permission of the pin before it pushes the image,
// and the decision of the publication is one decision of the gate job.
func TestImageWorkflowProbesThePermissionBeforeItPushes(t *testing.T) {
	document := readImageWorkflow(t)
	publish := document.Jobs["publish"]
	probe := -1
	build := -1
	for position, step := range publish.Steps {
		if strings.Contains(step.Run, "pin-permission.sh") {
			probe = position
		}
		if strings.Contains(step.Uses, "docker/build-push-action") {
			build = position
		}
	}
	require.NotEqual(t, -1, probe, "the publication does not probe the permission of the pin")
	require.NotEqual(t, -1, build, "the publication does not build the image")
	assert.Less(t, probe, build, "the publication pushes the image before it proves the permission of the pin")
	for _, step := range publish.Steps {
		if strings.Contains(step.Run, "pin-permission.sh") {
			assert.Contains(t, step.Env["GH_TOKEN"], "github.token",
				"the probe does not use the token of the run")
			assert.Empty(t, step.Env["GITHUB_TOKEN"],
				"the probe uses a secret of the repository")
		}
	}
}

// The gate job answers two questions: may this run publish, and can the
// artifact of this run differ from the published one. The publication
// follows both answers.
func TestImageWorkflowPublishesOnlyWhenTheArtifactCanChange(t *testing.T) {
	document := readImageWorkflow(t)
	gate := document.Jobs["gate"]
	stepOf(t, gate, "decision")
	publish := document.Jobs["publish"]
	requiresCondition(t, "the publish job", publish.If, "can_change", "true")
	requiresCondition(t, "the publish job", publish.If, "publish", "true")
}

// The gate job needs the history of the repository: the decision compares
// the sources of this commit with the sources of the published artifact.
func TestImageWorkflowGivesTheHistoryToTheGate(t *testing.T) {
	document := readImageWorkflow(t)
	gate := document.Jobs["gate"]
	history := false
	for _, step := range gate.Steps {
		if strings.HasPrefix(step.Uses, "actions/checkout") {
			history = true
			assert.Equal(t, "0", step.With["fetch-depth"],
				"the gate does not have the history the decision needs")
		}
	}
	assert.True(t, history, "the gate does not check the repository out")
}

// The pin names the commit of the source of the published image, so the next
// run can tell whether the artifact of that run can differ from it.
func TestThePinNamesTheSourceOfThePublishedImage(t *testing.T) {
	document := readImageWorkflow(t)
	publish := document.Jobs["publish"]
	pin, _ := stepOf(t, publish, "pin-file")
	assert.Contains(t, pin.Run, "BIFROST_SOURCE_COMMIT",
		"the pin names no commit of the source of the published image")
	assert.Contains(t, pin.Run, "github.sha",
		"the pin names no commit of the source of the published image")
}

// The image is a function of its source: the check of the property runs in
// the continuous integration and outside the path of the publication, so the
// publication keeps building the image once per run.
func TestImageWorkflowProvesTheReproducibilityOfTheImage(t *testing.T) {
	document := readImageWorkflow(t)
	reproducible, ok := document.Jobs["reproducible"]
	require.True(t, ok, "the workflow has no job that proves the reproducibility of the image")
	check := false
	for _, step := range reproducible.Steps {
		if strings.Contains(step.Run, "check-reproducible.sh") {
			check = true
		}
	}
	assert.True(t, check, "the job does not run the check of the reproducibility")
	assert.Contains(t, reproducible.If, "needs.gate.outputs.publish",
		"the check of the reproducibility does not follow the gate")
	assert.Contains(t, reproducible.If, "needs.gate.outputs.can_change",
		"the check of the reproducibility ignores the decision of the artifact")
	// The check runs where nothing is published: a merge that cannot change
	// the artifact publishes nothing and checks the sources anyway.
	assert.Contains(t, reproducible.If, "!= 'true'",
		"the check of the reproducibility does not run on the path that publishes nothing")

	// The publication builds the image once: the reproducibility check is
	// not a second build of the path of the publication.
	builds := 0
	for _, step := range document.Jobs["publish"].Steps {
		if strings.Contains(step.Uses, "docker/build-push-action") {
			builds++
		}
	}
	assert.Equal(t, 1, builds, "the publication builds the image more than once")
}

// The crash matrix of the spool runs against the published digest, in the
// gate that proves every published digest.
func TestImageWorkflowProvesTheCrashMatrixAgainstThePublishedDigest(t *testing.T) {
	document := readImageWorkflow(t)
	publish := document.Jobs["publish"]
	crash, _ := stepOf(t, publish, "crash")
	assert.Contains(t, crash.Run, "deploy/run-bifrost-ci.sh crash",
		"the publication does not prove the crash matrix")
	assert.Contains(t, readRunScript(t), "e2e-crash.py",
		"the entry point of the proofs does not run the crash matrix")
	assert.Contains(t, crash.Run, "steps.digest.outputs.image",
		"the crash matrix does not run against the published digest")
}

// The identity of a published artifact is the digest of the manifest of the
// image and not the digest of the index: the index carries the attestations
// of the build, and the attestations carry the moment of the build. The
// script that reads the index is the script of the repository, so the test
// runs it.
func TestTheManifestOfTheImageIsTheIdentityOfTheArtifact(t *testing.T) {
	cases := []struct {
		name string
		// the index of the publication
		index string
		// the digest the script has to report
		want string
	}{
		{
			name:  "the index carries the image alone",
			index: indexOf(imageManifest(strings.Repeat("c", 64))),
			want:  "sha256:" + strings.Repeat("c", 64),
		},
		{
			name: "the index carries the image and the attestation of the build",
			index: indexOf(attestationManifest(strings.Repeat("d", 64), strings.Repeat("c", 64)),
				imageManifest(strings.Repeat("c", 64))),
			want: "sha256:" + strings.Repeat("c", 64),
		},
		{
			name: "the index carries the image and two attestations of the build",
			index: indexOf(attestationManifest(strings.Repeat("d", 64), strings.Repeat("c", 64)),
				attestationManifest(strings.Repeat("e", 64), strings.Repeat("c", 64)),
				imageManifest(strings.Repeat("c", 64))),
			want: "sha256:" + strings.Repeat("c", 64),
		},
		{
			name: "the image of the index carries annotations of its own",
			index: indexOf("{\"mediaType\":\"application/vnd.oci.image.manifest.v1+json\"," +
				"\"digest\":\"sha256:" + strings.Repeat("c", 64) + "\",\"annotations\":{" +
				"\"org.opencontainers.image.created\":\"2026-01-01T00:00:00Z\"}," +
				"\"size\":1434,\"platform\":{\"architecture\":\"amd64\",\"os\":\"linux\"}}"),
			want: "sha256:" + strings.Repeat("c", 64),
		},
		{
			name:  "the index of an archive names no media type",
			index: "{\"schemaVersion\":2,\"manifests\":[" + imageManifest(strings.Repeat("c", 64)) + "]}",
			want:  "sha256:" + strings.Repeat("c", 64),
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			command := exec.Command("python3", filepath.Join("bifrost-spike", "manifest-digest.py"))
			command.Stdin = strings.NewReader(testCase.index)
			result, err := command.CombinedOutput()
			require.NoError(t, err, "the index of the publication was refused: %s", result)
			assert.Equal(t, testCase.want, strings.TrimSpace(string(result)))
		})
	}
}

// indexOf is the index of a publication with the entries it names. The
// index of Buildx carries the version of the specification and the media
// type of an index, and the parser refuses an index of another shape.
func indexOf(entries ...string) string {
	return "{\"schemaVersion\":2,\"mediaType\":\"application/vnd.oci.image.index.v1+json\",\"manifests\":[" +
		strings.Join(entries, ",") + "]}"
}

// imageManifest is one entry of an index that names the image of a build.
func imageManifest(digest string) string {
	return "{\"mediaType\":\"application/vnd.oci.image.manifest.v1+json\",\"digest\":\"sha256:" + digest +
		"\",\"size\":1434,\"platform\":{\"architecture\":\"amd64\",\"os\":\"linux\"}}"
}

// attestationManifest is one entry of an index that names an attestation of
// a build. The attestation carries the moment of the build, so it is not the
// image and it is not the identity of the artifact. It names the manifest of
// the image it belongs to, the way the builder of this repository writes it.
func attestationManifest(digest string, image string) string {
	return "{\"mediaType\":\"application/vnd.oci.image.manifest.v1+json\",\"digest\":\"sha256:" + digest +
		"\",\"annotations\":{\"vnd.docker.reference.type\":\"attestation-manifest\"," +
		"\"vnd.docker.reference.digest\":\"sha256:" + image + "\"}," +
		"\"size\":1111," +
		"\"platform\":{\"architecture\":\"unknown\",\"os\":\"unknown\"}}"
}

// An index without one image of this repository is not the index of a
// publication: the artifact of the run would be an artifact nobody can name,
// or an artifact of another build.
func TestTheManifestOfTheImageRefusesAnIndexWithoutAnImage(t *testing.T) {
	for name, index := range map[string]string{
		"the index carries no manifest":   indexOf(),
		"the index carries only proofs":   indexOf(attestationManifest(strings.Repeat("d", 64), strings.Repeat("c", 64))),
		"the index is not an index":       "{\"not\":\"an index\"}",
		"the index carries two images":    indexOf(imageManifest(strings.Repeat("a", 64)), imageManifest(strings.Repeat("b", 64))),
		"the index cannot be read at all": "not json",
		"the index has no version of the specification": "{\"manifests\":[" +
			imageManifest(strings.Repeat("c", 64)) + "]}",
		"the index is of another version of the specification": "{\"schemaVersion\":1,\"manifests\":[" +
			imageManifest(strings.Repeat("c", 64)) + "]}",
		"the index is of an unexpected media type": "{\"schemaVersion\":2," +
			"\"mediaType\":\"application/vnd.example.index+json\",\"manifests\":[" +
			imageManifest(strings.Repeat("c", 64)) + "]}",
		"the digest of the image is not a digest": indexOf("{\"mediaType\":\"application/vnd.oci.image.manifest.v1+json\"," +
			"\"digest\":\"sha256:abc\",\"size\":1434,\"platform\":{\"architecture\":\"amd64\",\"os\":\"linux\"}}"),
		"the size of the image is not a size": indexOf("{\"mediaType\":\"application/vnd.oci.image.manifest.v1+json\"," +
			"\"digest\":\"sha256:" + strings.Repeat("c", 64) + "\",\"size\":-1," +
			"\"platform\":{\"architecture\":\"amd64\",\"os\":\"linux\"}}"),
		"the size of the image is not a number": indexOf("{\"mediaType\":\"application/vnd.oci.image.manifest.v1+json\"," +
			"\"digest\":\"sha256:" + strings.Repeat("c", 64) + "\",\"size\":\"1434\"," +
			"\"platform\":{\"architecture\":\"amd64\",\"os\":\"linux\"}}"),
		"the manifest has no size at all": indexOf("{\"mediaType\":\"application/vnd.oci.image.manifest.v1+json\"," +
			"\"digest\":\"sha256:" + strings.Repeat("c", 64) + "\"," +
			"\"platform\":{\"architecture\":\"amd64\",\"os\":\"linux\"}}"),
		"the index does not name the platform of the image": indexOf("{\"mediaType\":\"application/vnd.oci.image.manifest.v1+json\"," +
			"\"digest\":\"sha256:" + strings.Repeat("c", 64) + "\",\"size\":1434}}"),
		"the image of the index is for another platform": indexOf("{\"mediaType\":\"application/vnd.oci.image.manifest.v1+json\"," +
			"\"digest\":\"sha256:" + strings.Repeat("c", 64) + "\",\"size\":1434," +
			"\"platform\":{\"architecture\":\"arm64\",\"os\":\"linux\"}}"),
		"the index carries an index and not an image": indexOf("{\"mediaType\":\"application/vnd.oci.image.index.v1+json\"," +
			"\"digest\":\"sha256:" + strings.Repeat("c", 64) + "\",\"size\":1434}"),
		"the index carries an image and a manifest of an unknown media type": indexOf(
			imageManifest(strings.Repeat("c", 64)),
			"{\"mediaType\":\"application/vnd.example.artifact+json\","+
				"\"digest\":\"sha256:"+strings.Repeat("f", 64)+"\",\"size\":1434}"),
		"the index carries an image and an index of an index": indexOf(
			imageManifest(strings.Repeat("c", 64)),
			"{\"mediaType\":\"application/vnd.oci.image.index.v1+json\","+
				"\"digest\":\"sha256:"+strings.Repeat("f", 64)+"\",\"size\":1434}"),
		"the index carries an image and an artifact of an unknown kind": indexOf(
			imageManifest(strings.Repeat("c", 64)),
			"{\"mediaType\":\"application/vnd.oci.image.manifest.v1+json\","+
				"\"digest\":\"sha256:"+strings.Repeat("f", 64)+"\",\"size\":1434,"+
				"\"annotations\":{\"vnd.docker.reference.type\":\"sbom-manifest\","+
				"\"vnd.docker.reference.digest\":\"sha256:"+strings.Repeat("c", 64)+"\"}}"),
		"the index carries an image and an attestation without the digest of the image": indexOf(
			imageManifest(strings.Repeat("c", 64)),
			"{\"mediaType\":\"application/vnd.oci.image.manifest.v1+json\","+
				"\"digest\":\"sha256:"+strings.Repeat("f", 64)+"\",\"size\":1434,"+
				"\"annotations\":{\"vnd.docker.reference.type\":\"attestation-manifest\"}}"),
		"the index carries an image and an attestation of another manifest": indexOf(
			imageManifest(strings.Repeat("c", 64)),
			attestationManifest(strings.Repeat("f", 64), strings.Repeat("a", 64))),
		"the index carries an image and an attestation without a digest": indexOf(
			imageManifest(strings.Repeat("c", 64)),
			"{\"mediaType\":\"application/vnd.oci.image.manifest.v1+json\","+
				"\"annotations\":{\"vnd.docker.reference.type\":\"attestation-manifest\","+
				"\"vnd.docker.reference.digest\":\"sha256:"+strings.Repeat("c", 64)+"\"}}"),
		"the index carries an image and a descriptor that is not a descriptor": indexOf(
			imageManifest(strings.Repeat("c", 64)),
			"\"not a descriptor\""),
	} {
		t.Run(name, func(t *testing.T) {
			command := exec.Command("python3", filepath.Join("bifrost-spike", "manifest-digest.py"))
			command.Stdin = strings.NewReader(index)
			result, err := command.CombinedOutput()
			assert.Error(t, err, "the script accepted an index without an image")
			// The script does not answer with a digest of an index it did not
			// understand: the refusal is a refusal and not a guess.
			assert.NotRegexp(t, `(?m)^sha256:[0-9a-f]{64}$`, string(result),
				"the script answered with a digest of an index it refused")
		})
	}
}

// TestImageWorkflowChecksTheContractBeforeTheImage proves that the
// contract of the reports and of the fixtures is checked before anything
// expensive runs (issues #250 and #253): a report that lost its status is
// found in seconds and not after a build of the image and a proof of a
// provider.
func TestImageWorkflowChecksTheContractBeforeTheImage(t *testing.T) {
	document := readImageWorkflow(t)
	contract, ok := document.Jobs["contract"]
	require.True(t, ok, "the workflow has no contract job")
	found := false
	for _, step := range contract.Steps {
		if strings.Contains(step.Run, "preflight.py") {
			found = true
		}
	}
	assert.True(t, found, "the run does not check the contract of the reports")

	image, ok := document.Jobs["image"]
	require.True(t, ok, "the workflow has no image job")
	assert.Contains(t, image.Needs, "contract",
		"the image of the run is built before the contract of the reports is checked")
}

// TestImageWorkflowGuardsTheFreshnessOfTheBranch proves that the run
// proves the branch against the base of the run, and that a stale run
// cannot compete with a fresh one (issue #256).
func TestImageWorkflowGuardsTheFreshnessOfTheBranch(t *testing.T) {
	document := readImageWorkflow(t)
	freshness, ok := document.Jobs["freshness"]
	require.True(t, ok, "the workflow has no freshness job")
	found := false
	for _, step := range freshness.Steps {
		if strings.Contains(step.Run, "check-freshness.sh") {
			found = true
		}
		if !strings.HasPrefix(step.Uses, "actions/checkout") {
			continue
		}
		assert.Equal(t, "0", step.With["fetch-depth"],
			"the guard of the freshness does not have the history it needs")
	}
	assert.True(t, found, "the run does not guard the freshness of the branch")

	// One commit of a pull request has one authoritative result: a new run
	// cancels the older run of the same pull request, and a run of main is
	// never cancelled.
	assert.Contains(t, document.Concurrency.Group, "pull_request.number",
		"the runs of a pull request do not share one group")
	assert.Contains(t, document.Concurrency.CancelInProgress, "pull_request",
		"a stale run of a pull request is not cancelled")
}

// TestImageWorkflowUploadsTheReportsOfAFailedProof proves that the report
// of a failed proof is uploaded anyway: the state the proof stopped in is
// the thing that has to be looked at (issue #254).
func TestImageWorkflowUploadsTheReportsOfAFailedProof(t *testing.T) {
	document := readImageWorkflow(t)
	for _, name := range proofJobs {
		job := document.Jobs[name]
		uploads := 0
		for _, step := range job.Steps {
			if !strings.Contains(step.Uses, "actions/upload-artifact") {
				continue
			}
			uploads++
			assert.Equal(t, "always()", step.If,
				"the report of the %s job is not uploaded when the proof failed", name)
			assert.Equal(t, "warn", step.With["if-no-files-found"],
				"a missing report of the %s job is not a warning", name)
		}
		assert.NotZero(t, uploads, "the %s job uploads no report", name)
	}
}

// TestImageWorkflowSummarizesEveryProofDomain proves that the summary of
// the run names every domain of the proofs, its verdict and the command
// that reproduces it (issue #254).
func TestImageWorkflowSummarizesEveryProofDomain(t *testing.T) {
	document := readImageWorkflow(t)
	for _, name := range proofJobs {
		job := document.Jobs[name]
		summaries := 0
		for _, step := range job.Steps {
			if !strings.Contains(step.Run, "summary.py") {
				continue
			}
			summaries++
			assert.Equal(t, "always()", step.If,
				"the summary of the %s job is not written when the proof failed", name)
			assert.Contains(t, step.Run, "--reproduce",
				"the summary of the %s job names no command that reproduces the proof", name)
			assert.Contains(t, step.Run, "--commit",
				"the summary of the %s job names no commit of the run", name)
			// The diagnostics of a run never change the verdict of a proof: a
			// summary that failed does not fail a proof that passed.
			assert.True(t, step.ContinueOnError,
				"the summary of the %s job can fail a proof that passed", name)
		}
		assert.NotZero(t, summaries, "the %s job writes no summary of its proof", name)
		// Every domain of the job has its own section of the summary.
		run := summaryOf(job)
		for _, domain := range proofDomains[name] {
			assert.Contains(t, run, "--domain "+domain,
				"the summary of the %s job names no section for the domain %s", name, domain)
		}
	}
}

// summaryOf is the text of the steps of a job that write the summary of
// its proofs. The text of a step is allowed to change, the contract of the
// summary is not: the tests of the workflow look at the domains, at the
// reports and at the artifact that the summary names.
func summaryOf(job workflowJob) string {
	text := ""
	for _, step := range job.Steps {
		if strings.Contains(step.Run, "summary.py") {
			text += step.Run
		}
	}
	return text
}

// TestImageWorkflowSummarizesEveryReportOfTheImageCheck proves that the two
// reports of the job of the checks of the image have a section each: the
// checks of the image and the proof of the cancellation are two reports of
// one job, and a cancellation that failed is not hidden by an image check
// that passed (issue #254).
func TestImageWorkflowSummarizesEveryReportOfTheImageCheck(t *testing.T) {
	document := readImageWorkflow(t)
	job, ok := document.Jobs["image-check"]
	require.True(t, ok, "the workflow has no image-check job")
	summary := summaryOf(job)
	require.NotEmpty(t, summary, "the image-check job writes no summary of its proof")

	// One call per report: the reports are not merged into one another, and
	// the identity of the checks of every report is kept.
	assert.Equal(t, 2, strings.Count(summary, "summary.py"),
		"the image-check job does not write one section per report")
	assert.Contains(t, summary, "--domain image",
		"the image-check job writes no section for the checks of the image")
	assert.Contains(t, summary, "--report e2e-report.json",
		"the section of the checks of the image names no report")
	assert.Contains(t, summary, "--domain cancellation",
		"the image-check job writes no section for the proof of the cancellation")
	assert.Contains(t, summary, "--report cancellation-report.json",
		"the section of the proof of the cancellation names no report")

	// Both sections name the artifact that holds their report and the
	// command that reproduces the proof, and they name the same commit and
	// the same merge commit: the sections are of one run.
	assert.Equal(t, 2, strings.Count(summary, "--artifact bifrost-image-check-report"),
		"the sections of the image-check job name no artifact of their report")
	assert.Equal(t, 2, strings.Count(summary, "--reproduce"),
		"the sections of the image-check job name no command that reproduces the proof")
	assert.Equal(t, 2, strings.Count(summary, "--commit"),
		"the sections of the image-check job name no commit of the run")
	assert.Equal(t, 2, strings.Count(summary, "--merge"),
		"the sections of the image-check job name no merge commit of the run")

	// The artifact of the job holds both reports: a section that names an
	// artifact without its report names nothing.
	uploaded := false
	for _, step := range job.Steps {
		if !strings.Contains(step.Uses, "actions/upload-artifact") {
			continue
		}
		if step.With["name"] != "bifrost-image-check-report" {
			continue
		}
		uploaded = true
		assert.Contains(t, step.With["path"], "e2e-report.json",
			"the artifact of the image-check job holds no report of the checks of the image")
		assert.Contains(t, step.With["path"], "cancellation-report.json",
			"the artifact of the image-check job holds no report of the cancellation")
	}
	assert.True(t, uploaded, "the image-check job uploads no report of its proof")
}

// TestThePublicationSummarizesTheCancellationOfTheDigest proves that the
// publication writes a section for the cancellation of the published digest
// too: the digest is proved for the cancellation as well, and the verdict of
// that proof is a report of its own.
func TestThePublicationSummarizesTheCancellationOfTheDigest(t *testing.T) {
	document := readImageWorkflow(t)
	publish, ok := document.Jobs["publish"]
	require.True(t, ok, "the workflow has no publish job")
	summary := summaryOf(publish)
	require.NotEmpty(t, summary, "the publish job writes no summary of its proofs")
	assert.Contains(t, summary, "--domain cancellation",
		"the publication writes no section for the proof of the cancellation")
	assert.Contains(t, summary, "--report cancellation-report.json",
		"the section of the proof of the cancellation names no report")
	assert.Contains(t, summary, "--artifact bifrost-published-cancellation-report",
		"the section of the proof of the cancellation names no artifact of its report")
}

// TestImageWorkflowRunsOnAChangeOfTheDeploymentPin proves that the workflow
// runs when the pin of the deployment changes: the pin is an input of the
// proof of the overlay, and the proof of the overlay is a gate of the run.
// A change of the pin that does not run the workflow is a change that no
// proof ever sees.
func TestImageWorkflowRunsOnAChangeOfTheDeploymentPin(t *testing.T) {
	document := readImageWorkflow(t)
	paths := document.On.PullRequest.Paths
	assert.Contains(t, paths, "deploy/bifrost-image.env",
		"a change of the pin of the deployment does not run the workflow")
	// The deployment that the proof of the overlay composes is an input of
	// the proof as well.
	for _, path := range []string{
		"deploy/compose.yaml",
		"deploy/compose.bifrost.override.yaml",
		"deploy/litellm-config.yaml",
		"deploy/custom_callbacks.py",
		"deploy/litellm-alias-slice/plugin/**",
	} {
		assert.Contains(t, paths, path,
			"a change of %s does not run the workflow", path)
	}
	// The filters that were there stay: the sources of the proofs, the entry
	// point of the proofs and the contract of the reports are inputs of the
	// run.
	for _, path := range []string{
		"deploy/bifrost-spike/**",
		"deploy/bifrost-bench/**",
		"deploy/bifrost-conformance/**",
		"deploy/bifrost-e2e/**",
		"deploy/bifrost-rollout/**",
		"deploy/bifrost_proofs/**",
		"docs/fixtures/bifrost/**",
		"deploy/bifrost-config.json",
		"deploy/bifrost-config.source.yaml",
		"deploy/run-bifrost-ci.sh",
		".github/workflows/bifrost-image.yml",
	} {
		assert.Contains(t, paths, path, "the filter %s was removed", path)
	}
}
