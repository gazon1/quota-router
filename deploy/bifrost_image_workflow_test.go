package deploy

import (
	"encoding/json"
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
	Name string            `yaml:"name"`
	Run  string            `yaml:"run"`
	Uses string            `yaml:"uses"`
	Env  map[string]string `yaml:"env"`
	With map[string]string `yaml:"with"`
}

// workflowDocument is the workflow of the image.
type workflowDocument struct {
	On   workflowOn             `yaml:"on"`
	Jobs map[string]workflowJob `yaml:"jobs"`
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
	found := false
	for _, step := range gate.Steps {
		if strings.Contains(step.Run, "publish-gate.sh") {
			found = true
		}
		assert.NotContains(t, step.Uses, "docker/build-push-action", "the gate builds an image")
		assert.NotContains(t, step.Uses, "create-pull-request", "the gate opens a pull request")
	}
	assert.True(t, found, "the gate does not run the script of the decision")

	publish, ok := document.Jobs["publish"]
	require.True(t, ok, "the workflow has no publish job")
	build, ok := document.Jobs["build"]
	require.True(t, ok, "the workflow has no build job")
	assert.Contains(t, publish.If, "needs.gate.outputs.publish", "the publish job ignores the gate")
	assert.Contains(t, build.If, "needs.gate.outputs.publish", "the build job ignores the gate")
	assert.Contains(t, publish.Needs, "gate", "the publish job does not wait for the gate")
	assert.Contains(t, build.Needs, "gate", "the build job does not wait for the gate")

	buildPushes := stepsUsing(build, "docker/build-push-action")
	require.NotEmpty(t, buildPushes, "the build job does not build an image")
	for _, step := range buildPushes {
		assert.Equal(t, "false", step.With["push"],
			"a pull request build publishes an image")
	}
	publishPushes := stepsUsing(publish, "docker/build-push-action")
	require.NotEmpty(t, publishPushes, "the publish job does not build an image")
	for _, step := range publishPushes {
		assert.Equal(t, "true", step.With["push"],
			"the publish job builds without publishing")
	}
}

// stepsUsing returns the steps that invoke an action. The tests describe the
// action of a step, not its display name or position in the file.
func stepsUsing(job workflowJob, action string) []workflowStep {
	var found []workflowStep
	for _, step := range job.Steps {
		if strings.Contains(step.Uses, action) {
			found = append(found, step)
		}
	}
	return found
}

// TestImageWorkflowProvesTheDigestBeforeThePin proves that the digest
// reaches the deployment pin only after the proof ran for the published
// digest itself, and that the path that publishes nothing proves the image
// in the same way.
func TestImageWorkflowProvesTheDigestBeforeThePin(t *testing.T) {
	document := readImageWorkflow(t)
	publish := document.Jobs["publish"]

	// The checks of the image: the schema of the configuration, the static
	// binary, the UI and the proof of the gateway. The path of the
	// publication may not skip a check that the path of the build runs.
	for _, name := range []string{"build", "publish"} {
		job := document.Jobs[name]
		schema := false
		checks := false
		for _, step := range job.Steps {
			if strings.Contains(step.Run, "check-config-schema.py") {
				schema = true
			}
			if strings.Contains(step.Run, "check-image.sh") {
				checks = true
			}
		}
		assert.True(t, schema, "the job %q does not check the schema of the configuration", name)
		assert.True(t, checks, "the job %q does not run the checks of the image", name)
	}

	// The path of the publication checks the artifact of the run by its
	// digest: the digest of the deployment is a digest that was proved.
	// Nothing is proved by a tag, because a tag is a name that the next
	// publication moves.
	checked := false
	for _, step := range publish.Steps {
		if !strings.Contains(step.Run, "check-image.sh") {
			continue
		}
		checked = true
		assert.Contains(t, step.Run, "steps.digest.outputs.image",
			"a check of the publication does not name the artifact by the digest of the run")
	}
	assert.True(t, checked, "the publication does not check the published artifact")

	// The pin comes after the proof of the digest.
	digestCheck := -1
	for position, step := range publish.Steps {
		if strings.Contains(step.Run, "check-image.sh") && strings.Contains(step.Run, "steps.digest.outputs.image") {
			digestCheck = position
		}
	}
	require.NotEqual(t, -1, digestCheck, "the publication does not check the published digest")
	for position, step := range publish.Steps {
		if strings.Contains(step.Run, "deploy/bifrost-image.env") {
			assert.Greater(t, position, digestCheck, "the pin is written before the proof of the digest")
		}
		if strings.Contains(step.Uses, "create-pull-request") {
			assert.Greater(t, position, digestCheck, "the pull request of the pin comes before the proof of the digest")
		}
	}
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
	for name, job := range document.Jobs {
		for _, step := range job.Steps {
			// The job that publishes writes the file of the pin. A job that
			// only reads it, to prove the overlay of the pinned digest, writes
			// nothing.
			if strings.Contains(step.Run, "cat > deploy/bifrost-image.env") {
				assert.Equal(t, "publish", name, "the job %q writes the digest of the deployment", name)
			}
			if strings.Contains(step.Uses, "create-pull-request") {
				assert.Equal(t, "publish", name, "the job %q opens the pull request of the pin", name)
			}
			if strings.Contains(step.Run, "compose.bifrost.override.yaml") {
				assert.Equal(t, "publish", name, "the job %q changes the overlay of the deployment", name)
			}
		}
	}
}

// The digest of the artifact is the digest of the build of the run, and not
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
			output := filepath.Join(t.TempDir(), "digest-output")
			digestFile := filepath.Join(t.TempDir(), "image-digest.txt")
			command := exec.Command("bash", filepath.Join("bifrost-spike", "publish-digest.sh"))
			command.Env = append(os.Environ(),
				"BUILD_DIGEST="+run.digest,
				"IMAGE="+tag,
				"GITHUB_OUTPUT="+output,
				"DIGEST_FILE="+digestFile,
			)
			result, err := command.CombinedOutput()
			require.NoError(t, err, "the digest of the run was refused: %s", result)
			answer := readGateOutput(t, output)
			assert.Contains(t, answer, "digest="+run.digest,
				"the run did not record the digest of its own build")
			assert.Contains(t, answer, "image="+tag+"@"+run.digest,
				"the run did not name the artifact by the digest of its own build")
			// The file of the run names the same digest: the record of the run
			// and the reference of the run cannot drift apart.
			recorded, err := os.ReadFile(digestFile)
			require.NoError(t, err, "read the digest file of the run")
			assert.Equal(t, run.digest, strings.TrimSpace(string(recorded)))
		})
	}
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

	// Every use of the artifact names it by the digest of the run.
	for _, step := range publish.Steps {
		if strings.Contains(step.Run, "imagetools inspect") {
			assert.Contains(t, step.Run, "steps.digest.outputs.image",
				"a lookup of the registry names the artifact by a mutable tag")
		}
		if strings.Contains(step.Run, "docker pull") || strings.Contains(step.Run, "check-image.sh") {
			assert.Contains(t, step.Run, "steps.digest.outputs.image",
				"the artifact is used without the digest of the run")
		}
	}

	// The pin of the deployment names the same artifact.
	pin := ""
	for _, step := range publish.Steps {
		if strings.Contains(step.Run, "deploy/bifrost-image.env") || strings.Contains(step.Run, "compose.bifrost.override.yaml") {
			pin += step.Run
		}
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

// The proof of the image is one entry point, and that entry point runs the
// proof of the cancellation as well: a run cannot skip it, because the
// workflow asks for the script and the script does the work itself.
func TestTheCheckOfTheImageRunsTheProofOfTheCancellation(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("bifrost-spike", "check-image.sh"))
	require.NoError(t, err, "read the entry point of the proof")
	script := string(raw)
	assert.Contains(t, script, "cancel-check.sh",
		"the entry point of the proof does not run the proof of the cancellation")
	assert.Contains(t, script, "CANCEL_REPORT",
		"the entry point of the proof does not name the report of the cancellation")
	assert.Contains(t, script, "BIFROST_IMAGE",
		"the proof of the cancellation does not run against the image of the run")
}

// The reports of a run are compared with the committed evidence and are
// uploaded as artifacts of the run: a report that nobody reads proves
// nothing, and a stale fixture that is never compared hides a change of the
// behaviour of the image.
func TestImageWorkflowComparesTheReportsWithTheCommittedEvidence(t *testing.T) {
	document := readImageWorkflow(t)
	fixtures := []string{
		"docs/fixtures/bifrost/e2e-image-summary.json",
		"docs/fixtures/bifrost/cancellation-summary.json",
		"docs/fixtures/bifrost/overlay-summary.json",
	}
	for _, name := range []string{"build", "publish"} {
		job := document.Jobs[name]
		compared := ""
		uploaded := map[string]bool{}
		for _, step := range job.Steps {
			if strings.Contains(step.Run, "compare-report.py") ||
				strings.Contains(step.Run, "jq -S '.summary'") {
				compared += step.Run
			}
			if strings.Contains(step.Uses, "upload-artifact") {
				uploaded[step.With["path"]] = true
			}
		}
		for _, fixture := range fixtures {
			assert.Contains(t, compared, fixture,
				"the job %q does not compare the report with %s", name, fixture)
		}
		for _, report := range []string{
			"e2e-report.json",
			"cancellation-report.json",
			"overlay-report.json",
		} {
			assert.True(t, uploaded[report],
				"the job %q does not upload %s as an artifact of the run", name, report)
		}
	}
}

// The three proofs of the workflow are three facts and not one: the image
// of the build of the run, the digest the deployment pins and the digest
// the registry serves for the build of the run. A proof of the build of a
// pull request says nothing about the artifact the deployment runs, and the
// workflow says so in the names of its steps.
func TestImageWorkflowProvesTheBuildAndThePinnedDigestApart(t *testing.T) {
	document := readImageWorkflow(t)
	build := document.Jobs["build"]
	buildProof := ""
	pinnedProof := ""
	for _, step := range build.Steps {
		if !strings.Contains(step.Run, "check-image.sh") {
			continue
		}
		if strings.Contains(step.Run, "bifrost-image:ci") {
			buildProof = step.Run
		}
		if strings.Contains(step.Run, "deploy/bifrost-image.env") {
			pinnedProof = step.Run
		}
	}
	require.NotEmpty(t, buildProof,
		"the build does not prove the image it built")
	require.NotEmpty(t, pinnedProof,
		"the build does not prove the digest the deployment pins")
	assert.NotContains(t, pinnedProof, "bifrost-image:ci",
		"the proof of the pinned digest runs against the build of the run")

	// The overlay of the build job runs against the pinned digest: the
	// evidence of the overlay belongs to the artifact the deployment runs.
	overlay := ""
	for _, step := range build.Steps {
		if strings.Contains(step.Run, "overlay-check.py") {
			overlay = step.Run
		}
	}
	require.NotEmpty(t, overlay, "the build does not prove the overlay")
	assert.Contains(t, overlay, "deploy/bifrost-image.env",
		"the proof of the overlay does not run against the pinned digest")

	// The publication proves the digest of its own build before the pin is
	// written: the two are different facts and the workflow keeps them
	// apart.
	publish := document.Jobs["publish"]
	published := ""
	for _, step := range publish.Steps {
		if strings.Contains(step.Run, "check-image.sh") &&
			strings.Contains(step.Run, "steps.digest.outputs.image") {
			published = step.Run
		}
	}
	require.NotEmpty(t, published,
		"the publication does not prove the digest of its own build")
}

// The comparison of a report with the committed evidence is strict: a
// report that failed never passes it, a check that is missing is a failure
// and a check that the fixture does not know is a failure too. The script
// of the comparison is the one of the repository, and it never writes the
// fixture.
func TestTheComparisonOfTheReportsIsStrict(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("bifrost-spike", "compare-report.py"))
	require.NoError(t, err, "read the comparison of the reports")
	comparison := string(raw)
	assert.Contains(t, comparison, "is not a passed proof",
		"the comparison lets a failed report pass")
	assert.Contains(t, comparison, "is missing from the report",
		"the comparison lets a missing check pass")
	assert.Contains(t, comparison, "is not in the fixture",
		"the comparison lets an unknown check pass")
	assert.NotContains(t, comparison, "open(sys.argv[2], ",
		"the comparison writes the fixture it compares with")
}

// The overlay of the deployment is proved in CI: the proof of the image is
// not the proof of the deployment. The proof of the overlay of the build of
// a pull request runs against the pinned digest the deployment runs, and
// the proof of the overlay of a publication runs against the digest of the
// run before the pin is written.
func TestImageWorkflowProvesTheOverlayOfTheDeployment(t *testing.T) {
	document := readImageWorkflow(t)
	build := document.Jobs["build"]
	proof := ""
	for _, step := range build.Steps {
		if strings.Contains(step.Run, "overlay-check.py") {
			proof = step.Run
		}
	}
	assert.Contains(t, proof, "deploy/bifrost-rollout/overlay-check.py",
		"the build does not prove the overlay of the deployment")
	assert.Contains(t, proof, "deploy/bifrost-image.env",
		"the proof of the overlay does not run against the pinned digest")

	publish := document.Jobs["publish"]
	overlay := -1
	pin := -1
	for position, step := range publish.Steps {
		if strings.Contains(step.Run, "overlay-check.py") {
			overlay = position
		}
		if strings.Contains(step.Run, "deploy/bifrost-image.env") {
			pin = position
		}
	}
	require.NotEqual(t, -1, overlay, "the publication does not prove the overlay")
	require.NotEqual(t, -1, pin, "the publication does not write the pin")
	assert.Less(t, overlay, pin,
		"the pin is written before the proof of the overlay of the digest")
	for _, step := range publish.Steps {
		if strings.Contains(step.Run, "overlay-check.py") {
			assert.Contains(t, step.Run, "steps.digest.outputs.image",
				"the overlay is proved against something else than the digest of the run")
		}
	}
}

// The proof of the overlay needs no credential of a provider and no
// deploy/.env: it proves the overlay of the deployment in a project of its
// own, with a double as the provider, so the proof cannot read the secret
// of a real account and cannot be moved off the machine by a file of the
// environment of the deployment.
func TestTheProofOfTheOverlayNeedsNoCredentialAndNoEnvFile(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("bifrost-rollout", "overlay-check.py"))
	require.NoError(t, err, "read the proof of the overlay")
	proof := string(raw)
	assert.NotContains(t, proof, `"deploy/.env"`,
		"the proof of the overlay reads the environment of the deployment")
	assert.Contains(t, proof, `os.path.join(self.work, ".env")`,
		"the proof of the overlay does not write an environment of its own")
	assert.NotContains(t, proof, "os.environ[\"COMMAND_CODE_API_KEY\"]",
		"the proof of the overlay reads a credential of a provider from the environment")
}

// The committed evidence is the proof of a green run: every check of it is
// true. A fixture that holds a failed check is the proof of a broken image.
func TestTheCommittedEvidenceHoldsOnlyPassedChecks(t *testing.T) {
	for _, fixture := range []string{
		"e2e-image-summary.json",
		"cancellation-summary.json",
		"overlay-summary.json",
	} {
		path := filepath.Join("..", "docs", "fixtures", "bifrost", fixture)
		raw, err := os.ReadFile(path)
		require.NoError(t, err, "read the fixture %s", fixture)
		var summary struct {
			Status string          `json:"status"`
			Checks map[string]bool `json:"checks"`
		}
		require.NoError(t, json.Unmarshal(raw, &summary), "parse the fixture %s", fixture)
		assert.Equal(t, "passed", summary.Status,
			"the fixture %s does not describe a passed run", fixture)
		require.NotEmpty(t, summary.Checks, "the fixture %s holds no check", fixture)
		for check, verdict := range summary.Checks {
			assert.True(t, verdict, "the fixture %s holds the failed check %q", fixture, check)
		}
	}
}
