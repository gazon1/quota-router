package deploy

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The list of the inputs of the image is a file of the repository, and the
// decision of the publication reads it. The tests of this file prove that
// the list holds every input of the build, and that every change of the
// list, of an input of the build or of the published commit publishes.

// readImageInputs reads the list of the inputs of the image of the
// repository. The empty lines and the comments are not inputs.
func readImageInputs(t *testing.T) []string {
	t.Helper()
	payload, err := os.ReadFile(filepath.Join("bifrost-spike", "image-inputs.txt"))
	require.NoError(t, err, "read the list of the inputs of the image")
	var inputs []string
	for _, line := range strings.Split(string(payload), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		inputs = append(inputs, line)
	}
	return inputs
}

// coversInput proves that the list of the inputs holds the given path of
// the repository, either as the path itself or as one of its parents.
func coversInput(inputs []string, path string) bool {
	for _, input := range inputs {
		if input == path {
			return true
		}
		if strings.HasPrefix(path, strings.TrimSuffix(input, "/")+"/") {
			return true
		}
	}
	return false
}

// TestTheListOfTheInputsHoldsEveryInputOfTheBuild proves that the list of
// the inputs of the image names every file that the build reads. The build
// reads the hook sources from the named context of the workflow and copies
// them into the image, so the list has to hold them.
func TestTheListOfTheInputsHoldsEveryInputOfTheBuild(t *testing.T) {
	inputs := readImageInputs(t)
	require.NotEmpty(t, inputs, "the list of the inputs of the image is empty")

	// The inputs that the build cannot do without.
	for _, want := range []string{
		"deploy/bifrost-spike/bifrost-source.lock",
		"deploy/bifrost-spike/checkout-upstream.sh",
		"deploy/bifrost-spike/Dockerfile.embedded",
		"deploy/bifrost-spike/embedded",
		"deploy/bifrost-config.json",
		".github/workflows/bifrost-image.yml",
	} {
		assert.Contains(t, inputs, want, "the list of the inputs of the image does not hold %s", want)
	}

	// The files that the build copies from the context of the hook sources.
	dockerfile, err := os.ReadFile(filepath.Join("bifrost-spike", "Dockerfile.embedded"))
	require.NoError(t, err, "read the build of the image")
	copied := 0
	for _, line := range strings.Split(string(dockerfile), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 || fields[0] != "COPY" || !strings.HasPrefix(fields[1], "--from=quota") {
			continue
		}
		copied++
		path := "deploy/bifrost-spike/" + fields[2]
		assert.True(t, coversInput(inputs, path),
			"the build copies %s and the list of the inputs of the image does not hold it", path)
	}
	assert.NotZero(t, copied, "the build copies no source of the hook: the check is empty")

	// The script that takes the upstream source out of its repository
	// prepares the context of the build: it decides which commit is built
	// and it proves that the checkout is the pinned one. A change of it can
	// change the source that is built, so the list has to hold it.
	document := readImageWorkflow(t)
	for _, name := range []string{"build", "reproducible", "publish"} {
		job, ok := document.Jobs[name]
		require.True(t, ok, "the workflow has no %s job", name)
		found := false
		for _, step := range job.Steps {
			if !strings.Contains(step.Run, "checkout-upstream.sh") {
				continue
			}
			found = true
			for _, field := range strings.Fields(step.Run) {
				if !strings.HasSuffix(field, "checkout-upstream.sh") {
					continue
				}
				assert.True(t, coversInput(inputs, field),
					"the %s job takes the upstream source with %s and the list of the inputs does not hold it",
					name, field)
			}
		}
		assert.True(t, found, "the %s job does not take the upstream source", name)
	}

	// The parameters of the build live in the workflow: the file of the
	// build and the context of the hook sources are named there.
	for _, name := range []string{"build", "publish"} {
		job, ok := document.Jobs[name]
		require.True(t, ok, "the workflow has no %s job", name)
		for _, step := range job.Steps {
			if !strings.Contains(step.Uses, "docker/build-push-action") {
				continue
			}
			file := step.With["file"]
			require.NotEmpty(t, file, "the build of the %s job names no file", name)
			assert.True(t, coversInput(inputs, file),
				"the build of the %s job reads %s and the list of the inputs does not hold it", name, file)
			contexts := step.With["build-contexts"]
			require.NotEmpty(t, contexts, "the build of the %s job names no context of the hook sources", name)
			for _, context := range strings.Split(contexts, ",") {
				parts := strings.SplitN(context, "=", 2)
				require.Len(t, parts, 2, "the context of the hook sources of the %s job is malformed", name)
				path := parts[1]
				if index := strings.Index(path, "}}/"); index >= 0 {
					path = path[index+3:]
				}
				held := false
				for _, input := range inputs {
					if strings.HasPrefix(input, strings.TrimSuffix(path, "/")+"/") {
						held = true
					}
				}
				assert.True(t, held,
					"the build of the %s job reads the context %s and the list of the inputs holds nothing of it",
					name, path)
			}
		}
	}

	// The list holds no documentation and no test of the repository: a
	// change of them cannot change the artifact of the image.
	for _, input := range inputs {
		assert.False(t, strings.HasPrefix(input, "docs/"), "the list of the inputs holds the documentation %s", input)
		assert.False(t, strings.HasSuffix(input, "_test.go"), "the list of the inputs holds the test %s", input)
	}
}

// The comparison of the inputs of the image that fails is not a proof of
// their identity: the publication publishes, because a wrong guess of the
// pin is worse than a publication.
func TestThePublicationPublishesWhenTheComparisonOfTheInputsFails(t *testing.T) {
	repo := newSourcesRepository(t)
	published := commitSourcesRepository(t, repo, map[string]string{})
	writeSourceCommit(t, repo, published)
	commitSourcesRepository(t, repo, map[string]string{"docs/bifrost-rollout.md": "a line of the runbook\n"})

	// A git that fails to compare the trees of the repository.
	git, err := exec.LookPath("git")
	require.NoError(t, err, "find git")
	shim := t.TempDir()
	script := "#!/usr/bin/env bash\n" +
		"if [ \"$1\" = \"diff\" ]; then echo \"fatal: cannot compare\" >&2; exit 128; fi\n" +
		"exec " + git + " \"$@\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(shim, "git"), []byte(script), 0o700))

	output := filepath.Join(t.TempDir(), "decision-output")
	command := exec.Command("bash", filepath.Join(repo, "deploy", "bifrost-spike", "publish-decision.sh"))
	command.Dir = repo
	command.Env = append(os.Environ(), "GITHUB_OUTPUT="+output,
		"PATH="+shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	result, err := command.CombinedOutput()
	require.NoError(t, err, "the decision of the publication failed: %s", result)
	assert.Equal(t, "publish=true", readGateOutput(t, output))
}

// The decision follows the inputs of the image: a change of one of them
// publishes, and a change of a file that the build never reads publishes
// nothing. The list of the inputs is a file of the repository, so the
// cases of this test are the files of the repository and not a description
// of them.
func TestThePublicationFollowsTheInputsOfTheImage(t *testing.T) {
	cases := []struct {
		name    string
		change  map[string]string
		publish string
	}{
		{
			name:    "the pinned upstream source changes",
			change:  map[string]string{"deploy/bifrost-spike/bifrost-source.lock": "commit=other\n"},
			publish: "publish=true",
		},
		{
			name:    "the checkout of the upstream source changes",
			change:  map[string]string{"deploy/bifrost-spike/checkout-upstream.sh": "#!/usr/bin/env bash\n# another checkout\n"},
			publish: "publish=true",
		},
		{
			name:    "the build changes",
			change:  map[string]string{"deploy/bifrost-spike/Dockerfile.embedded": "# another build\n"},
			publish: "publish=true",
		},
		{
			name:    "the sources of the hook change",
			change:  map[string]string{"deploy/bifrost-spike/embedded/quota_decision/plugin.go": "package quota_decision\n\n// a change\n"},
			publish: "publish=true",
		},
		{
			name:    "the patch of the hook changes",
			change:  map[string]string{"deploy/bifrost-spike/embedded/plugins.patch": "--- another patch\n"},
			publish: "publish=true",
		},
		{
			name:    "the configuration of the proof changes",
			change:  map[string]string{"deploy/bifrost-config.json": "{\"another\": true}\n"},
			publish: "publish=true",
		},
		{
			name:    "the parameters of the build change",
			change:  map[string]string{".github/workflows/bifrost-image.yml": "name: Bifrost image\n\non: push\n"},
			publish: "publish=true",
		},
		{
			name:    "the list of the inputs changes",
			change:  map[string]string{"deploy/bifrost-spike/image-inputs.txt": "# a change of the list\n"},
			publish: "publish=true",
		},
		{
			name:    "the documentation changes",
			change:  map[string]string{"docs/bifrost-rollout.md": "a line of the runbook\n"},
			publish: "publish=false",
		},
		{
			name:    "the tests of the repository change",
			change:  map[string]string{"deploy/bifrost_publish_decision_test.go": "package deploy\n"},
			publish: "publish=false",
		},
		{
			name:    "the scripts of the publication change",
			change:  map[string]string{"deploy/bifrost-spike/manifest-digest.py": "# another parser\n"},
			publish: "publish=false",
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
			assert.Equal(t, testCase.publish, readGateOutput(t, output))
		})
	}
}

// The list of the inputs is an input of the publication itself: a change of
// it changes the question the publication asks, so it publishes.
func TestThePublicationPublishesWhenTheListOfTheInputsChanges(t *testing.T) {
	repo := newSourcesRepository(t)
	published := commitSourcesRepository(t, repo, map[string]string{})
	writeSourceCommit(t, repo, published)
	commitSourcesRepository(t, repo, map[string]string{
		"deploy/bifrost-spike/image-inputs.txt": "# a change of the list\n",
	})

	output := filepath.Join(t.TempDir(), "decision-output")
	command := exec.Command("bash", filepath.Join(repo, "deploy", "bifrost-spike", "publish-decision.sh"))
	command.Dir = repo
	command.Env = append(os.Environ(), "GITHUB_OUTPUT="+output)
	result, err := command.CombinedOutput()
	require.NoError(t, err, "the decision of the publication failed: %s", result)
	assert.Equal(t, "publish=true", readGateOutput(t, output))
}

// The published artifact is the build of the commit that the pin names. A
// pin that names another commit compares the inputs of this run with the
// inputs of that commit: the inputs differ, so the publication publishes.
func TestThePublicationComparesWithTheCommitOfThePin(t *testing.T) {
	t.Run("the pin names a commit with other inputs", func(t *testing.T) {
		repo := newSourcesRepository(t)
		published := commitSourcesRepository(t, repo, map[string]string{})
		writeSourceCommit(t, repo, published)
		commitSourcesRepository(t, repo, map[string]string{
			"deploy/bifrost-spike/embedded/quota_decision/plugin.go": "package quota_decision\n\n// a change\n",
		})

		output := filepath.Join(t.TempDir(), "decision-output")
		command := exec.Command("bash", filepath.Join(repo, "deploy", "bifrost-spike", "publish-decision.sh"))
		command.Dir = repo
		command.Env = append(os.Environ(), "GITHUB_OUTPUT="+output)
		result, err := command.CombinedOutput()
		require.NoError(t, err, "the decision of the publication failed: %s", result)
		assert.Equal(t, "publish=true", readGateOutput(t, output))
	})

	t.Run("the pin names a commit with the same inputs", func(t *testing.T) {
		repo := newSourcesRepository(t)
		published := commitSourcesRepository(t, repo, map[string]string{})
		writeSourceCommit(t, repo, published)
		commitSourcesRepository(t, repo, map[string]string{
			"docs/bifrost-rollout.md": "a line of the runbook\n",
		})

		output := filepath.Join(t.TempDir(), "decision-output")
		command := exec.Command("bash", filepath.Join(repo, "deploy", "bifrost-spike", "publish-decision.sh"))
		command.Dir = repo
		command.Env = append(os.Environ(), "GITHUB_OUTPUT="+output)
		result, err := command.CombinedOutput()
		require.NoError(t, err, "the decision of the publication failed: %s", result)
		assert.Equal(t, "publish=false", readGateOutput(t, output))
	})
}
