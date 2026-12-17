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
# library of Python and the pinned tools of the CI: the job "checks" and the
# job "shim" of .github/workflows/ci.yml. The jobs that pull a pinned image
# (the gateway, the proxy, the Codex Router) or that need a browser are the
# jobs of the CI: they need the images and the network of the CI, and a local
# run of them is the run of the CI itself.

set -u

REPO=$(cd "$(dirname "$0")/.." && pwd) || exit 1
RESULTS="$REPO/verify-results.txt"
cd "$REPO" || exit 1

# The summary of this run: the file is emptied when the run starts, and every
# step that ends adds its line. A step that has not ended has no line.
: >"$RESULTS"

failed=""

# run_step <name> <directory> <command...>: the gate of one step.
#
# The command runs in the directory of the step, so the module of the gateway
# is checked in its own directory. The exit code of the step is printed when
# the step is over and is written to the summary file right away.
run_step() {
	step_name=$1
	step_directory=$2
	shift 2
	(
		cd "$step_directory" || exit 1
		"$@"
	)
	step_code=$?
	printf '%s\t%d\n' "$step_name" "$step_code" >>"$RESULTS"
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

if [ -n "$failed" ]; then
	printf 'the verification failed: %s\n' "$failed"
	printf 'the exit code of every step is in %s\n' "$RESULTS"
	exit 1
fi

printf 'the verification passed: the exit code of every step is in %s\n' "$RESULTS"
