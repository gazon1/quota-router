#!/bin/sh
# shellcheck shell=sh
# The local verification of a change: the gates of the CI workflow, in the
# order the CI runs them.
#
# Every step writes its exit code to the summary file as soon as the step is
# over, so a run that is interrupted still leaves the result of the steps that
# were done on disk. The run fails as a whole when a step failed, and it says
# which one failed.
#
# The gates are the jobs of the CI that need nothing but Go, the standard
# library of Python, the locked environment of the proofs and the pinned
# tools of the repository:
#
#   build             the job "build" of the workflow
#   checks            the job "checks" of the workflow
#   proofs            the job "proofs" of the workflow
#   shim              the job "shim" of the workflow
#   bifrost-contract  the local gates of the job "bifrost-contract"
#   bifrost-path      the job "bifrost-path" of the workflow
#
# The jobs that need something this machine does not have are the jobs of the
# CI, and the reason is named here:
#
#   deployment-filter           the pinned image of LiteLLM (docker pull)
#   alias-slice-request-scope   the pinned image of LiteLLM (docker pull)
#   deployment-backup           the image of the controller and the pinned
#                               image of the gateway (docker build, docker pull)
#   codex-router-hook           the checkout of the pinned revision of the
#                               Codex Router and the pinned image of LiteLLM
#   ui                          the browser of the smoke test (playwright)
#
# The local run of the job "bifrost-contract" leaves out the two gates that
# are covered elsewhere: the race detector of the embedded module runs in the
# job "checks", and the pinned revision of the Codex Router is a checkout of
# another repository.
#
# The local run and the CI run the same commands in the same directories, but
# not in the same environment: the CI pins its tools and the local run uses the
# tools of the machine of the operator. The differences are named here, and
# they are the differences of the environment and not of the commands:
#
#   uv          the CI installs "uv==0.13.0" with pip; the local run uses the
#               uv of the machine, which can be another version.
#   python      the CI runs Python 3.13; the local run runs the python3 of the
#               machine, which can be another version.
#   the linter  the CI pins v0.10.0 and downloads it; the local run uses the
#               linter of the machine, so a finding of another version is a
#               finding of the local run and not of the CI.
#
# The local run installs nothing and changes nothing of the machine of the
# operator: the tools it needs are the tools of the machine, and the
# environment of the proofs is installed from the lockfile by uv sync.

set -u

REPO=$(cd "$(dirname "$0")/.." && pwd) || exit 1
cd "$REPO" || exit 1

# The summary of this run: the file is emptied when the run starts, and every
# step that ends adds its line. A step that has not ended has no line.
#
# The summary is created before the first step: a run that cannot write it
# cannot report the result of a step, so it stops right away.
#
# Every run has a summary of its own: two runs at the same time do not write
# the same file, so one run cannot change the results of another one. The name
# of the file is printed when the run is over.
RESULTS=${VERIFY_RESULTS:-}
if [ -n "$RESULTS" ]; then
	if ! ( : >"$RESULTS" ) 2>/dev/null; then
		printf 'the verification cannot write its summary: %s\n' "$RESULTS" >&2
		exit 1
	fi
else
	RESULTS=$(mktemp "$REPO/verify-results.XXXXXX" 2>/dev/null) || RESULTS=""
	if [ -z "$RESULTS" ]; then
		printf 'the verification cannot write its summary: %s\n' \
			"$REPO/verify-results.XXXXXX" >&2
		exit 1
	fi
fi

failed=""
steps=0

# run_step <name> <directory> <command...>: the gate of one step.
#
# The command runs in the directory of the step, so the module of the gateway
# is checked in its own directory. The exit code of the step is printed when
# the step is over and is written to the summary file right away.
#
# A step that failed does not stop the run: the other gates still have to
# run, and the summary of the run is what says which of them failed.
run_step() {
	step_name=$1
	step_directory=$2
	shift 2
	(
		cd "$step_directory" || exit 1
		"$@"
	)
	step_code=$?
	steps=$((steps + 1))
	# The result of the step is written to the summary as soon as the step
	# is over: a run that is interrupted still leaves the result of the
	# steps that were done on disk. A summary that cannot be written is a
	# failure of the verification itself and not of a gate: the run stops,
	# because a verification that cannot say what it did is not a
	# verification.
	if ! printf '%s\t%d\n' "$step_name" "$step_code" >>"$RESULTS"; then
		printf 'the verification cannot write its summary: %s\n' "$RESULTS" >&2
		exit 1
	fi
	printf '==> %s: exit %d\n' "$step_name" "$step_code"
	if [ "$step_code" -ne 0 ]; then
		failed="$failed $step_name"
	fi
}

# The build of the controller: the image of the deployment builds it without
# CGO, so the build of the gate is the build of the image.
run_step "build" "." env CGO_ENABLED=0 go build ./...

# The gates of the job "checks" of the CI, in the order of the workflow.
# shellcheck disable=SC2016 # the command runs in the shell of the step
run_step "gofmt" "." sh -c 'test -z "$(gofmt -l .)"'
run_step "go vet" "." go vet ./...
run_step "sqlc generate" "." env GOTOOLCHAIN=go1.27.5 \
	go run github.com/sqlc-dev/sqlc/cmd/sqlc@v1.31.1 generate
# shellcheck disable=SC2016 # the command runs in the shell of the step
run_step "sqlc generated code is up to date" "." \
	sh -c 'test -z "$(git status --porcelain -- internal/store/sqlc)"'
run_step "go test" "." go test ./... -count=1
run_step "the generated Bifrost configuration matches its source" "." \
	go run ./cmd/bifrost-config --config deploy/bifrost-config.source.yaml \
	--out deploy/bifrost-config.json --check
run_step "go test -race" "." go test -race ./... -count=1
run_step "go vet (embedded module)" "deploy/bifrost-spike/embedded" go vet ./...
run_step "go test (embedded module)" "deploy/bifrost-spike/embedded" \
	go test ./... -count=1
run_step "go test -race (embedded module)" "deploy/bifrost-spike/embedded" \
	go test -race ./... -count=1
run_step "staticcheck" "." env GOTOOLCHAIN=go1.27.5 \
	go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...
run_step "govulncheck" "." go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...

# The gates of the job "proofs" of the CI: the locked environment of the
# proofs and the tests of the proofs. The environment is installed from the
# lockfile, so the first run on a machine needs the network and the later
# ones do not.
run_step "the environment of the proofs" "." \
	uv sync --frozen --project deploy/bifrost_proofs
run_step "the tests of the proofs" "deploy/bifrost_proofs" \
	.venv/bin/python -m pytest -q

# The gates of the job "shim" of the CI: the tests of the Python of the
# deployment. The discovery does not recurse into a directory that is not a
# package, so the directories are named one by one.
run_step "the usage callback shim's tests" "." \
	sh -c 'python3 -m unittest discover -s deploy -p "test_*.py"'
run_step "the tests of the filter (litellm-fit)" "." \
	sh -c 'python3 -m unittest discover -s deploy/litellm-fit -p "test_*.py"'
run_step "the tests of the filter (litellm-filter)" "." \
	sh -c 'python3 -m unittest discover -s deploy/litellm-filter -p "test_*.py"'
run_step "the tests of the spike (litellm-spike)" "." \
	sh -c 'python3 -m unittest discover -s deploy/litellm-spike -p "test_*.py"'

# The gates of the job "bifrost-contract" of the CI that run on this machine:
# the contract of the two sides of the boundary, the harness of the proofs of
# the image and the agreement of the reports of the proofs with the fixtures.
# The race detector of the embedded module runs in the job "checks" already,
# and the pinned revision of the Codex Router is a checkout of another
# repository: both are the gates of the CI.
run_step "the cross-boundary contract" "." go test ./deploy/bifrost-spike/ -count=1
run_step "the harness of the proofs of the image" "." \
	deploy/bifrost_proofs/.venv/bin/python -m unittest discover \
	-s deploy/bifrost-spike -p "test_*.py"
run_step "the reports of the proofs and the fixtures agree" "." \
	deploy/bifrost_proofs/.venv/bin/python deploy/bifrost-spike/preflight.py

# The gates of the job "bifrost-path" of the CI: the scripts of the path and
# the deployment they render.
#
# The CI pins the version of the linter (v0.10.0) and downloads it. The local
# run uses the linter of the machine, so a finding of a version that is not
# the version of the CI is a finding of the local run and not of the CI.
run_step "shellcheck" "." shellcheck \
	deploy/*.sh \
	deploy/bifrost-spike/*.sh \
	deploy/bifrost-bench/*.sh \
	deploy/bifrost-rollout/*.sh \
	scripts/*.sh \
	deploy/backup-deployment.sh \
	deploy/restore-deployment.sh \
	deploy/rehearse-deployment-restore.sh
run_step "the rendered deployment" "." \
	go test ./deploy/ -count=1 -run 'TestBifrostOverlayContract|TestTheDeploymentHasNoFloatingImageTag'

# The summary is the result of the run: a run whose summary does not hold
# every step did not report what it did, so it does not pass.
# The count of the lines of the summary: the spaces of the count of the tool
# are not a part of it, or the count would never be the count of the steps.
summary_lines=$(wc -l <"$RESULTS" 2>/dev/null | tr -d '[:space:]')
if [ -z "$summary_lines" ] || [ "$summary_lines" != "$steps" ]; then
	printf 'the verification cannot write its summary: %s holds %s line(s) for %s step(s)\n' \
		"$RESULTS" "${summary_lines:-none}" "$steps" >&2
	exit 1
fi

if [ -n "$failed" ]; then
	printf 'the verification failed:%s\n' "$failed"
	printf 'the exit code of every step is in %s\n' "$RESULTS"
	exit 1
fi

printf 'the verification passed: the exit code of every step is in %s\n' "$RESULTS"
