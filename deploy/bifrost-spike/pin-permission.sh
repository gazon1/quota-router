#!/usr/bin/env bash
# Prove that the token of this run may open the deployment pin.
#
# The deployment pin is a pull request, and the token of a run may not open
# one: the repository setting "Allow GitHub Actions to create and approve
# pull requests" can be off. A publication that runs into that at the end
# publishes an image that no deployment can be pointed at, dies on the last
# step and leaves the branch of the pin behind without a pull request.
#
# The probe asks the API of the repository the question the publication
# needs answered, with the token of the run and before anything is
# published. The head branch of the probe does not exist, so the API cannot
# create a pull request for it and the probe leaves nothing behind: no
# branch, no pull request. The API checks the permission before it checks
# the branch, so the answer of the probe is the answer of the permission.
#
# The answer is read from the status of the response and not from the text
# of the refusal: a token that may not open a pull request is refused by
# the API with a status of 403 and with a text that changes from time to
# time, while a token that may open one is refused by the validation of the
# branch that does not exist, with a status of 422. The permission is
# therefore granted when the API answered with the validation and with
# nothing else.
#
# The script needs no secret and no personal access token: the token of the
# run is enough. It writes nothing and publishes nothing.
set -eu

token=${GH_TOKEN:-}
repository=${GITHUB_REPOSITORY:-}
gh=${GH_COMMAND:-gh}
# The head branch of the probe does not exist on purpose: the pull request
# of the probe cannot be created, whatever the answer of the API is.
head=bifrost-image/permission-probe-branch-that-does-not-exist

if [ -z "$token" ]; then
  echo "the run has no token to ask the repository about the permission of the pin" >&2
  echo "no image was published and the deployment pin was not changed" >&2
  exit 1
fi
if [ -z "$repository" ]; then
  echo "the run does not name the repository whose permission it has to ask about" >&2
  echo "no image was published and the deployment pin was not changed" >&2
  exit 1
fi

# The answer of the API is the body of the error and the line of gh. The
# body carries the message of the refusal, and its absence means that the
# API was not reached at all.
answer=$("$gh" api --include -X POST "repos/$repository/pulls" \
  -f title="the permission probe of the deployment pin" \
  -f head="$head" -f base=main 2>&1) && created=true || created=false
message=$(printf '%s' "$answer" | sed -n 's/.*"message":"\([^"]*\)".*/\1/p' | head -1)
status=$(printf '%s' "$answer" | sed -n 's/.*"status":"\([0-9][0-9]*\)".*/\1/p' | head -1)
if [ -z "$status" ]; then
  status=$(printf '%s' "$answer" | sed -n 's#^HTTP/[0-9.]* \([0-9][0-9]*\).*#\1#p' | head -1)
fi

if [ "$created" = "true" ]; then
  # The API created a pull request although the head branch does not exist.
  # The probe must leave nothing behind, so the pull request is closed
  # again and the run stops: the state of the repository is not what the
  # probe expects.
  number=$(printf '%s' "$answer" | sed -n 's/.*"number":\([0-9][0-9]*\).*/\1/p' | head -1)
  if [ -n "$number" ]; then
    "$gh" pr close "$number" --comment "the probe of the permission of the deployment pin" >/dev/null 2>&1 || true
  fi
  echo "the probe of the permission opened a pull request ($number) and closed it again" >&2
  echo "no image was published and the deployment pin was not changed" >&2
  exit 1
fi

if [ -z "$message" ]; then
  echo "the API of the repository did not answer the probe of the permission: $answer" >&2
  echo "no image was published and the deployment pin was not changed" >&2
  exit 1
fi

if [ "$status" = "422" ]; then
  # The API was reached and it refused only the branch that does not
  # exist: the token may open the deployment pin.
  echo "the token of this run may open the deployment pin"
  exit 0
fi

echo "the token of this run may not open the deployment pin: $message (status $status)" >&2
echo 'the repository setting "Allow GitHub Actions to create and approve pull requests" is off' >&2
echo "enable it in the repository: Settings -> Actions -> General -> Workflow permissions" >&2
echo "no image was published and the deployment pin was not changed" >&2
exit 1

echo "the token of this run may open the deployment pin"
