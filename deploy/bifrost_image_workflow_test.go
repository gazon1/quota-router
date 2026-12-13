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
	Steps       []workflowStep    `yaml:"steps"`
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
	Name string `yaml:"name"`
	Run  string `yaml:"run"`
	Uses string `yaml:"uses"`
}

// workflowDocument is the workflow of the image.
type workflowDocument struct {
	Jobs map[string]workflowJob `yaml:"jobs"`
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
		checks := 0
		for _, step := range job.Steps {
			if strings.Contains(step.Run, "check-config-schema.py") {
				schema = true
			}
			if strings.Contains(step.Run, "check-image.sh") {
				checks++
			}
		}
		assert.True(t, schema, "the job %q does not check the schema of the configuration", name)
		assert.GreaterOrEqual(t, checks, 1, "the job %q does not run the checks of the image", name)
	}

	// The path of the publication checks the image of the build and the
	// image the registry serves by its digest: the digest of the
	// deployment is a digest that was proved twice.
	built := false
	digest := false
	for _, step := range publish.Steps {
		if !strings.Contains(step.Run, "check-image.sh") {
			continue
		}
		if strings.Contains(step.Run, "steps.image.outputs.image") {
			digest = true
			continue
		}
		built = true
	}
	assert.True(t, built, "the publication does not check the image of the build")
	assert.True(t, digest, "the publication does not check the published digest")

	// The pin comes after the proof of the digest.
	digestCheck := -1
	for position, step := range publish.Steps {
		if strings.Contains(step.Run, "check-image.sh") && strings.Contains(step.Run, "steps.image.outputs.image") {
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
			if strings.Contains(step.Run, "deploy/bifrost-image.env") {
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
