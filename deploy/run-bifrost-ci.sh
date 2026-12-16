#!/usr/bin/env bash
# One entry point for the proof steps of the Bifrost image (issue #255).
#
# The workflow and the operator run the same commands: the commands of the
# proofs, the environment they run in, the paths of their reports and the
# comparison with the committed fixtures are written down here and nowhere
# else, so a step of the CI cannot drift away from the command that
# reproduces it locally.
#
# Every step prints the command it runs, stops at the first failure and
# names the step and the exit code of the failure. The proofs own the
# containers, the networks and the directories of their run and remove them
# themselves, so the script leaves nothing behind.
#
# Usage:
#   bash deploy/run-bifrost-ci.sh <step>
#
# The steps:
#   image-check     the checks of the image, the proof of the gateway and the
#                   proof of the cancellation
#   spool           the durability of the events of the usage on the disk
#   crash           the crash matrix of the spool
#   conformance     the conformance of every provider of the catalogue
#   managed-path    the path of a managed request
#   overlay         the deployment overlay of the image
#   reports         the comparison of the reports of the run with the
#                   committed fixtures
#   all             every step above, in the order of the workflow
#
# The environment of the run:
#   BIFROST_IMAGE   the image of the run. The pinned image of
#                   deploy/bifrost-image.env is used when it is not set.
#   REPORT_DIR      where the reports of the run are written. The root of
#                   the repository is used when it is not set.
#   PYTHON          the python of the proofs. The locked environment of
#                   deploy/bifrost_proofs is used when it is not set.
set -eu

root=$(cd "$(dirname "$0")/.." && pwd)
cd "$root"

PYTHON=${PYTHON:-}
if [ -z "$PYTHON" ]; then
  if [ -x "$root/deploy/bifrost_proofs/.venv/bin/python" ]; then
    PYTHON="$root/deploy/bifrost_proofs/.venv/bin/python"
  else
    PYTHON=python3
  fi
fi

IMAGE=
# The image of the run. It is read when a proof needs it and not before:
# the comparison of the reports needs no image at all.
resolve_image() {
  if [ -n "$IMAGE" ]; then
    return
  fi
  IMAGE=${BIFROST_IMAGE:-}
  if [ -z "$IMAGE" ]; then
    IMAGE=$(sed -n 's/^BIFROST_IMAGE=//p' deploy/bifrost-image.env)
  fi
  if [ -z "$IMAGE" ]; then
    echo "no image of the run: set BIFROST_IMAGE or name one in deploy/bifrost-image.env" >&2
    exit 2
  fi
}

REPORT_DIR=${REPORT_DIR:-$root}
mkdir -p "$REPORT_DIR"

step=0
# The subcommand that reproduces the step that failed.
repro=

run_step() {
  name=$1
  shift
  step=$((step + 1))
  echo "---- [$step] $name: $* ----"
  set +e
  "$@"
  code=$?
  set -e
  if [ "$code" -ne 0 ]; then
    echo "the step $name failed with the exit code $code" >&2
    echo "reproduce it with: bash deploy/run-bifrost-ci.sh $repro" >&2
    exit "$code"
  fi
}

# The comparison of a report of the run with the committed fixture of it.
# The comparison is strict in both directions: every check of the fixture
# must be in the report and every check of the report must be in the
# fixture. The fixtures are never rewritten by a run.
compare() {
  run_step "compare $1" "$PYTHON" deploy/bifrost-spike/compare-report.py \
    "$REPORT_DIR/$1" "$root/docs/fixtures/bifrost/$2"
}

image_check() {
  repro=image-check
  resolve_image
  run_step image-check bash deploy/bifrost-spike/check-image.sh \
    "$IMAGE" "$REPORT_DIR/e2e-report.json" "$REPORT_DIR/cancellation-report.json"
}

spool() {
  repro=spool
  resolve_image
  run_step spool "$PYTHON" deploy/bifrost-spike/e2e-spool.py "$IMAGE" \
    --report "$REPORT_DIR/spool-report.json"
}

crash() {
  repro=crash
  resolve_image
  run_step crash "$PYTHON" deploy/bifrost-spike/e2e-crash.py "$IMAGE" \
    --report "$REPORT_DIR/crash-report.json"
}

conformance() {
  repro=conformance
  resolve_image
  run_step conformance "$PYTHON" deploy/bifrost-conformance/conformance.py "$IMAGE" \
    --report "$REPORT_DIR/conformance-report.json"
  compare conformance-report.json conformance-summary.json
}

managed_path() {
  repro=managed-path
  resolve_image
  run_step managed-path "$PYTHON" deploy/bifrost-e2e/managed-path.py "$IMAGE" \
    --report "$REPORT_DIR/managed-path-report.json"
  compare managed-path-report.json managed-path-summary.json
}

overlay() {
  repro=overlay
  resolve_image
  # The pin of the deployment must name an artifact: a pin without an image
  # is a deployment without a gateway, and the run says so before it
  # spends the time of the proof.
  pinned=$(sed -n 's/^BIFROST_IMAGE=//p' deploy/bifrost-image.env)
  if [ -z "$pinned" ]; then
    echo "the deployment overlay has no pinned image: deploy/bifrost-image.env names none" >&2
    echo "reproduce it with: bash deploy/run-bifrost-ci.sh overlay" >&2
    exit 1
  fi
  run_step overlay "$PYTHON" deploy/bifrost-rollout/overlay-check.py "$IMAGE" \
    --report "$REPORT_DIR/overlay-report.json"
  compare overlay-report.json overlay-summary.json
}

reports() {
  repro=reports
  compare e2e-report.json e2e-image-summary.json
  compare cancellation-report.json cancellation-summary.json
  compare conformance-report.json conformance-summary.json
  compare managed-path-report.json managed-path-summary.json
  compare overlay-report.json overlay-summary.json
}

all() {
  image_check
  spool
  crash
  conformance
  managed_path
  overlay
  reports
}

command=${1:-}
case "$command" in
  image-check) image_check ;;
  spool) spool ;;
  crash) crash ;;
  conformance) conformance ;;
  managed-path) managed_path ;;
  overlay) overlay ;;
  reports) reports ;;
  all) all ;;
  *)
    echo "usage: bash deploy/run-bifrost-ci.sh {image-check|spool|crash|conformance|managed-path|overlay|reports|all}" >&2
    exit 2
    ;;
esac
