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

// The probe of the permission of the deployment pin asks the repository
// whether the token of the run may open the pull request of the pin. The
// answers of the API are the ones of the real API: the API checks the
// permission before it checks the branch, so a token that may open a pull
// request is refused with the validation of the branch of the probe that
// does not exist, and a token that may not is refused with a 403 that names
// the reason.
//
// The probe owns nothing of the repository: the ref of the probe is a ref of
// the run alone, the probe deletes no branch, and the pull request the API
// opens unexpectedly is closed again and the closing is checked.

// probeRepository is a repository of its own for the probe of the
// permission: the answers of the API are the ones the caller writes, and
// every call of the probe is recorded.
type probeRepository struct {
	dir    string
	calls  string
	client string
}

// newProbeRepository writes the GitHub client of a repository of its own.
//
// The client answers the lookup of the ref of the probe with the answer of
// the ref, the probe with the answer of the probe, and it remembers the ref
// of the probe so that the pull request of the probe carries the ref of the
// run, the way the API does.
func newProbeRepository(t *testing.T, refAnswer string, probeAnswer string) probeRepository {
	t.Helper()
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls.txt")
	refFile := filepath.Join(dir, "ref-answer")
	probeFile := filepath.Join(dir, "probe-answer")
	require.NoError(t, os.WriteFile(refFile, []byte(refAnswer), 0o600))
	require.NoError(t, os.WriteFile(probeFile, []byte(probeAnswer), 0o600))
	script := `#!/usr/bin/env bash
set -eu
echo "$@" >> "$GH_CALLS"
case "$*" in
  *git/ref/heads/*)
    cat "$GH_REF_ANSWER"
    exit "${GH_REF_EXIT:-1}"
    ;;
  *"-X POST"*)
    head=""
    for argument in "$@"; do
      case "$argument" in
        head=*) head=${argument#head=} ;;
      esac
    done
    printf '%s' "$head" > "$GH_CALLS.head"
    sed "s|@HEAD@|$head|g" "$GH_PROBE_ANSWER"
    exit "${GH_PROBE_EXIT:-1}"
    ;;
  *"pr list"*)
    printf '%s' "${GH_PR_LIST:-}"
    exit 0
    ;;
  *"pr close"*)
    exit "${GH_PR_CLOSE_EXIT:-0}"
    ;;
  *"pr view"*)
    case "$*" in
      *"--json headRefName"*) if [ -n "${GH_PR_HEAD:-}" ]; then printf '%s' "$GH_PR_HEAD"; else cat "${GH_CALLS}.head"; fi ;;
      *"--json state"*) printf '%s' "${GH_PR_STATE:-CLOSED}" ;;
    esac
    exit "${GH_PR_VIEW_EXIT:-0}"
    ;;
esac
exit 1
`
	client := filepath.Join(dir, "gh")
	require.NoError(t, os.WriteFile(client, []byte(script), 0o700))
	return probeRepository{dir: dir, calls: calls, client: client}
}

// run runs the probe of the permission against the repository of the test.
func (repository probeRepository) run(t *testing.T, extra ...string) (string, error) {
	t.Helper()
	command := exec.Command("bash", filepath.Join("bifrost-spike", "pin-permission.sh"))
	command.Env = append(os.Environ(),
		"GH_COMMAND="+repository.client,
		"GH_CALLS="+repository.calls,
		"GH_REF_ANSWER="+filepath.Join(repository.dir, "ref-answer"),
		"GH_PROBE_ANSWER="+filepath.Join(repository.dir, "probe-answer"),
		"GH_TOKEN=a-token-of-the-run",
		"GITHUB_REPOSITORY=gazon1/quota-router",
	)
	command.Env = append(command.Env, extra...)
	result, err := command.CombinedOutput()
	return string(result), err
}

// recorded reads the calls the probe made to the repository.
func (repository probeRepository) recorded(t *testing.T) string {
	t.Helper()
	payload, err := os.ReadFile(repository.calls)
	if err != nil {
		return ""
	}
	return string(payload)
}

const (
	// The answer of the API for a ref that does not exist.
	refNotFound = "HTTP/2.0 404 Not Found\r\n\r\n" +
		"{\"message\":\"Not Found\",\"status\":\"404\"}"
	// The answer of the API for a ref that exists.
	refFound = "HTTP/2.0 200 OK\r\n\r\n" +
		"{\"ref\":\"refs/heads/bifrost-image/permission-probe\",\"object\":{\"sha\":\"c0ffee\"}}"
	// The answer of the API for a token that may open a pull request: the
	// branch of the probe does not exist, and nothing else is refused.
	probeAllowed = "HTTP/2.0 422 Unprocessable Entity\r\n\r\n" +
		"{\"message\":\"Validation Failed\",\"errors\":[{\"resource\":\"PullRequest\"," +
		"\"field\":\"head\",\"code\":\"invalid\"}],\"status\":\"422\"}"
)

// The probe asks the repository whether it may open the deployment pin, and
// it reads the answers of the API apart: a refusal of any other kind is not
// a permission, and the probe never tells the operator that a setting of the
// repository is off unless the API says so.
func TestThePublicationProbesThePermissionOfThePinBeforeItPushes(t *testing.T) {
	cases := []struct {
		name string
		// the answer of the API of the repository, headers and body
		answer string
		// the permission is granted
		wantAllowed bool
		// the refusal has to say this
		wantRefusal string
		// the refusal must not say this
		wantNotRefusal string
	}{
		{
			name:        "the token may open the deployment pin",
			answer:      probeAllowed,
			wantAllowed: true,
		},
		{
			name: "the repository setting is off",
			answer: "HTTP/2.0 403 Forbidden\r\n\r\n" +
				"{\"message\":\"GitHub Actions is not permitted to create or approve pull requests.\"," +
				"\"documentation_url\":\"https://docs.github.com/rest\",\"status\":\"403\"}",
			wantRefusal: "Allow GitHub Actions to create and approve pull requests",
		},
		{
			name: "the token does not hold the right to open a pull request",
			answer: "HTTP/2.0 403 Forbidden\r\n\r\n" +
				"{\"message\":\"Resource not accessible by integration\"," +
				"\"documentation_url\":\"https://docs.github.com/rest\",\"status\":\"403\"}",
			wantRefusal: "pull-requests: write",
			// The right of the token is not the setting of the repository, and
			// the answer of the API does not prove anything about it.
			wantNotRefusal: "Allow GitHub Actions to create and approve pull requests",
		},
		{
			name: "the API refuses for another reason than the branch that does not exist",
			answer: "HTTP/2.0 422 Unprocessable Entity\r\n\r\n" +
				"{\"message\":\"Validation Failed\",\"errors\":[{\"resource\":\"PullRequest\"," +
				"\"field\":\"base\",\"code\":\"invalid\"}],\"status\":\"422\"}",
			wantRefusal:    "unknown",
			wantNotRefusal: "Allow GitHub Actions to create and approve pull requests",
		},
		{
			name: "the API refuses for the branch and for another reason as well",
			answer: "HTTP/2.0 422 Unprocessable Entity\r\n\r\n" +
				"{\"message\":\"Validation Failed\",\"errors\":[{\"resource\":\"PullRequest\"," +
				"\"field\":\"head\",\"code\":\"invalid\"},{\"resource\":\"PullRequest\"," +
				"\"field\":\"base\",\"code\":\"invalid\"}],\"status\":\"422\"}",
			wantRefusal:    "unknown",
			wantNotRefusal: "Allow GitHub Actions to create and approve pull requests",
		},
		{
			name: "the API refuses with a code that is not the one of a missing branch",
			answer: "HTTP/2.0 422 Unprocessable Entity\r\n\r\n" +
				"{\"message\":\"Validation Failed\",\"errors\":[{\"resource\":\"PullRequest\"," +
				"\"field\":\"head\",\"code\":\"missing\"}],\"status\":\"422\"}",
			wantRefusal: "unknown",
		},
		{
			name: "the API failed",
			answer: "HTTP/2.0 500 Internal Server Error\r\n\r\n" +
				"{\"message\":\"Server Error\",\"status\":\"500\"}",
			wantRefusal: "unknown",
		},
		{
			name:        "the API was not reached",
			answer:      "",
			wantRefusal: "unknown",
		},
		{
			name:        "the answer of the API is not an answer",
			answer:      "HTTP/2.0 403 Forbidden\r\n\r\nthis is not a body of an answer",
			wantRefusal: "unknown",
		},
		{
			name: "the answer of the API carries several answers",
			answer: "HTTP/2.0 302 Found\r\n\r\nHTTP/2.0 422 Unprocessable Entity\r\n\r\n" +
				"{\"message\":\"Validation Failed\",\"errors\":[{\"resource\":\"PullRequest\"," +
				"\"field\":\"head\",\"code\":\"invalid\"}],\"status\":\"422\"}",
			wantRefusal: "unknown",
		},
		{
			name:        "the answer of the API has no status",
			answer:      "the client answered something that is not an answer",
			wantRefusal: "unknown",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			repository := newProbeRepository(t, refNotFound, testCase.answer)
			result, err := repository.run(t)
			if !testCase.wantAllowed {
				assert.Error(t, err, "the publication continued without the permission of the pin")
				assert.Contains(t, result, testCase.wantRefusal,
					"the refusal does not say what the answer of the API says")
				if testCase.wantNotRefusal != "" {
					assert.NotContains(t, result, testCase.wantNotRefusal,
						"the refusal names a setting the answer of the API does not prove")
				}
				assert.Contains(t, result, "no image was published",
					"the refusal does not say that nothing was published")
				assert.Contains(t, result, "the deployment pin was not changed",
					"the refusal does not say that the pin did not move")
				return
			}
			require.NoError(t, err, "the probe refused a repository that may open the pin: %s", result)
			assert.Contains(t, result, "may open the deployment pin")
			// The probe leaves nothing behind: it asks about a branch that
			// does not exist, so no pull request is ever opened.
			recorded := repository.recorded(t)
			assert.Contains(t, recorded, "-X POST repos/gazon1/quota-router/pulls")
			assert.NotContains(t, recorded, "pr close")
			assert.NotContains(t, recorded, "-X DELETE")
		})
	}
}

// The probe needs the token of the run and no secret of its own.
func TestTheProbeOfThePermissionNeedsNoSecretOfItsOwn(t *testing.T) {
	repository := newProbeRepository(t, refNotFound, probeAllowed)
	result, err := repository.run(t)
	require.NoError(t, err, "the probe refused a repository that may open the pin: %s", result)

	// A run without a token cannot ask the repository anything, and it
	// publishes nothing.
	repository = newProbeRepository(t, refNotFound, probeAllowed)
	result, err = repository.run(t, "GH_TOKEN=")
	assert.Error(t, err, "the probe asked the repository without a token")
	assert.Contains(t, result, "no image was published")
}

// The ref of the probe is a ref of the run alone: the probe checks that it
// does not exist before it asks the API about it, and a ref that exists
// stops the probe without touching anything.
func TestTheProbeOfThePermissionTouchesNoRefThatExists(t *testing.T) {
	repository := newProbeRepository(t, refFound, probeAllowed)
	result, err := repository.run(t)
	assert.Error(t, err, "the probe went on with a ref that exists")
	assert.Contains(t, result, "exists already",
		"the refusal does not say that the ref of the probe exists")
	assert.Contains(t, result, "no image was published")

	recorded := repository.recorded(t)
	assert.NotContains(t, recorded, "-X POST",
		"the probe asked the API about a ref that exists")
	assert.NotContains(t, recorded, "pr close",
		"the probe closed a pull request that is not its own")
	assert.NotContains(t, recorded, "-X DELETE",
		"the probe deleted a ref that is not its own")
}

// The ref of the probe is a ref of the run alone: two runs of the probe do
// not ask about the same branch.
func TestTheProbeOfThePermissionUsesARefOfItsOwn(t *testing.T) {
	first := newProbeRepository(t, refNotFound, probeAllowed)
	_, err := first.run(t)
	require.NoError(t, err)
	second := newProbeRepository(t, refNotFound, probeAllowed)
	_, err = second.run(t)
	require.NoError(t, err)

	headOf := func(repository probeRepository) string {
		recorded := repository.recorded(t)
		for _, line := range strings.Split(recorded, "\n") {
			if strings.Contains(line, "git/ref/heads/") {
				parts := strings.Split(line, "/git/ref/heads/")
				return parts[len(parts)-1]
			}
		}
		return ""
	}
	firstHead := headOf(first)
	secondHead := headOf(second)
	assert.NotEmpty(t, firstHead, "the probe did not ask about a ref")
	assert.NotEqual(t, firstHead, secondHead,
		"two runs of the probe asked about the same ref")
}

// The API opened a pull request although the ref of the probe does not
// exist: the probe closes that pull request, proves that it is closed and
// stops. It never deletes the ref: the probe did not create it.
func TestTheProbeOfThePermissionClosesThePullRequestItOpened(t *testing.T) {
	repository := newProbeRepository(t, refNotFound,
		"HTTP/2.0 201 Created\r\n\r\n{\"number\":42,\"head\":{\"ref\":\"@HEAD@\"}}")
	result, err := repository.run(t)
	assert.Error(t, err, "the publication continued after the probe opened a pull request")
	assert.Contains(t, result, "no image was published",
		"the refusal does not say that nothing was published")

	recorded := repository.recorded(t)
	assert.Contains(t, recorded, "pr close 42",
		"the pull request of the probe was not closed")
	assert.Contains(t, recorded, "pr view 42",
		"the probe did not prove that the pull request of the probe is closed")
	assert.NotContains(t, recorded, "-X DELETE",
		"the probe deleted a ref it does not own")
}

// The answer of the API does not name the pull request it opened: the probe
// looks for the pull request of its own ref and closes it.
func TestTheProbeOfThePermissionFindsThePullRequestItOpened(t *testing.T) {
	repository := newProbeRepository(t, refNotFound,
		"HTTP/2.0 201 Created\r\n\r\n{\"head\":{\"ref\":\"@HEAD@\"}}")
	result, err := repository.run(t, "GH_PR_LIST=42")
	assert.Error(t, err, "the publication continued after the probe opened a pull request")
	assert.Contains(t, result, "no image was published")

	recorded := repository.recorded(t)
	assert.Contains(t, recorded, "pr list",
		"the probe did not look for the pull request of its own ref")
	assert.Contains(t, recorded, "pr close 42",
		"the pull request of the probe was not closed")
}

// A pull request of the probe that could not be closed is an unclean
// repository: the probe names the pull request and does not claim that the
// repository is clean.
func TestTheProbeOfThePermissionReportsAnUncleanRepository(t *testing.T) {
	cases := []struct {
		name  string
		extra []string
		// what the refusal has to say
		want string
	}{
		{
			name:  "the pull request could not be closed",
			extra: []string{"GH_PR_LIST=42", "GH_PR_CLOSE_EXIT=1"},
			want:  "could not be closed",
		},
		{
			name:  "the pull request is not closed",
			extra: []string{"GH_PR_LIST=42", "GH_PR_STATE=OPEN"},
			want:  "is not closed",
		},
		{
			name:  "the pull request of the probe cannot be found",
			extra: []string{"GH_PR_LIST=", "GH_PR_CLOSE_EXIT=0"},
			want:  "does not name it",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			repository := newProbeRepository(t, refNotFound,
				"HTTP/2.0 201 Created\r\n\r\n{\"head\":{\"ref\":\"@HEAD@\"}}")
			result, err := repository.run(t, testCase.extra...)
			assert.Error(t, err, "the publication continued after the probe opened a pull request")
			assert.Contains(t, result, testCase.want,
				"the refusal does not say that the repository is unclean")
			assert.Contains(t, result, "may hold a leftover of the probe",
				"the refusal does not say that the repository has to be looked at")
			assert.Contains(t, result, "no image was published",
				"the refusal does not say that nothing was published")
		})
	}
}

// The pull request of the probe is closed only when it is the pull request
// of the ref of this run: a pull request of somebody else is never closed,
// and a repository that holds one is not clean.
func TestTheProbeOfThePermissionClosesOnlyItsOwnPullRequest(t *testing.T) {
	cases := []struct {
		name string
		// the answer of the API
		answer string
		// the answer of the repository about the head of the pull request
		head string
		// what the refusal has to say
		want string
	}{
		{
			name:   "the API opened a pull request of another ref",
			answer: "HTTP/2.0 201 Created\r\n\r\n{\"number\":42,\"head\":{\"ref\":\"a-ref-of-somebody-else\"}}",
			want:   "and not with the ref of the probe",
		},
		{
			name:   "the pull request of the number carries another ref",
			answer: "HTTP/2.0 201 Created\r\n\r\n{\"number\":42,\"head\":{\"ref\":\"@HEAD@\"}}",
			head:   "a-ref-of-somebody-else",
			want:   "does not carry the ref of the probe",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			repository := newProbeRepository(t, refNotFound, testCase.answer)
			extra := []string{"GH_PR_HEAD=" + testCase.head}
			result, err := repository.run(t, extra...)
			assert.Error(t, err, "the publication continued after the probe opened a pull request")
			assert.Contains(t, result, testCase.want,
				"the refusal does not say that the pull request is not the one of the probe")
			assert.Contains(t, result, "may hold a leftover of the probe",
				"the refusal does not say that the repository has to be looked at")
			recorded := repository.recorded(t)
			assert.NotContains(t, recorded, "pr close",
				"the probe closed a pull request that is not its own")
		})
	}
}

// The answer of the API does not name the pull request it opened, and the
// search by the ref of the run finds more than one: the probe does not
// guess which one is its own and does not close any of them.
func TestTheProbeOfThePermissionDoesNotGuessThePullRequestItOpened(t *testing.T) {
	cases := []struct {
		name  string
		extra []string
		want  string
	}{
		{
			name:  "the search finds two pull requests",
			extra: []string{"GH_PR_LIST=42\n43"},
			want:  "found 2 pull requests",
		},
		{
			name:  "the search finds none",
			extra: []string{"GH_PR_LIST="},
			want:  "found 0 pull requests",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			repository := newProbeRepository(t, refNotFound,
				"HTTP/2.0 201 Created\r\n\r\n{\"head\":{\"ref\":\"@HEAD@\"}}")
			result, err := repository.run(t, testCase.extra...)
			assert.Error(t, err, "the publication continued after the probe opened a pull request")
			assert.Contains(t, result, testCase.want,
				"the refusal does not say what the search found")
			assert.Contains(t, result, "may hold a leftover of the probe",
				"the refusal does not say that the repository has to be looked at")
			recorded := repository.recorded(t)
			assert.NotContains(t, recorded, "pr close",
				"the probe closed a pull request it did not find")
		})
	}
}

// The answer of the API is not a body the probe can read: the probe looks
// for the pull request of its own ref and closes that one.
func TestTheProbeOfThePermissionClosesThePullRequestItFindsAfterAnUnreadableAnswer(t *testing.T) {
	repository := newProbeRepository(t, refNotFound,
		"HTTP/2.0 201 Created\r\n\r\nthis is not the pull request of the probe")
	result, err := repository.run(t, "GH_PR_LIST=42")
	assert.Error(t, err, "the publication continued after the probe opened a pull request")
	assert.Contains(t, result, "no image was published")

	recorded := repository.recorded(t)
	assert.Contains(t, recorded, "pr list",
		"the probe did not look for the pull request of its own ref")
	assert.Contains(t, recorded, "pr close 42",
		"the pull request of the probe was not closed")
}

// The state of the pull request cannot be read: the probe does not claim
// that the pull request is closed.
func TestTheProbeOfThePermissionDoesNotClaimACleanRepositoryItCannotProve(t *testing.T) {
	repository := newProbeRepository(t, refNotFound,
		"HTTP/2.0 201 Created\r\n\r\n{\"number\":42,\"head\":{\"ref\":\"@HEAD@\"}}")
	result, err := repository.run(t, "GH_PR_VIEW_EXIT=1")
	assert.Error(t, err, "the publication continued after the probe opened a pull request")
	assert.Contains(t, result, "may hold a leftover of the probe",
		"the refusal does not say that the repository has to be looked at")
	assert.NotContains(t, result, "the repository is clean",
		"the probe claims a clean repository it cannot prove")
}
