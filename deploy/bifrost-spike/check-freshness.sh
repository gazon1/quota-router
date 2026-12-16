#!/usr/bin/env bash
# The branch of this run is proved against the base of the run (issue #256).
#
# A pull request is proved by a merge ref: the head of the branch and the
# head of the base, merged. The merge ref of a rerun of an old run is the
# old one, and the base has moved since it was made: the run proves then a
# state of the repository that nobody runs any more, and its failure says
# nothing about the branch as it is now.
#
# The guard fetches the base of the pull request and proves that the tested
# merge ref contains it. A merge ref that does not contain the current base
# is stale: the run says so and asks for a fresh run, because a rerun of an
# old run is not evidence.
#
# A push to main and a manual run have no base to be behind: they prove the
# commit they checked out.
set -eu

event=${GITHUB_EVENT_NAME:-}
base=${GITHUB_BASE_REF:-}

if [ "$event" != "pull_request" ]; then
  echo "the run is not a pull request: there is no base to be behind"
  exit 0
fi

if [ -z "$base" ]; then
  echo "the pull request names no base" >&2
  exit 1
fi

remote="refs/remotes/origin/$base"
if ! git fetch --no-tags --quiet origin "+refs/heads/$base:$remote"; then
  echo "the base $base could not be fetched" >&2
  exit 1
fi

if ! git merge-base --is-ancestor "$remote" HEAD; then
  echo "the tested merge ref does not contain the current $base" >&2
  echo "the base $base moved after the merge ref of this run was made" >&2
  echo "update the branch from $base and let a fresh run prove it: a rerun of an old run is not evidence" >&2
  if [ "${GITHUB_ACTIONS:-}" = "true" ]; then
    echo "::error title=The branch is behind $base::update the branch from $base and let a fresh run prove it; a rerun of an old run is not evidence"
  fi
  exit 1
fi

echo "the tested merge ref contains the current $base"

# The branch itself may lag behind the base: the merge ref carries the base
# and the proof of the run is a proof of the merge. The lag is reported, and
# the branch is updated before the merge.
head=$(git rev-parse --verify --quiet 'HEAD^2' 2>/dev/null || true)
if [ -n "$head" ] && ! git merge-base --is-ancestor "$remote" "$head"; then
  echo "the branch of the pull request is behind $base: update it before the merge"
fi
