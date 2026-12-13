#!/usr/bin/env bash
# Prove that the token of this run may open the deployment pin.
#
# The deployment pin is a pull request, and the token of a run may not open
# one: the repository setting "Allow GitHub Actions to create and approve
# pull requests" can be off, and the token of the job can hold fewer rights
# than the publication needs. A publication that runs into that at the end
# publishes an image that no deployment can be pointed at, dies on the last
# step and leaves the branch of the pin behind without a pull request.
#
# The probe asks the API of the repository the question the publication
# needs answered, with the token of the run and before anything is published.
# The head branch of the probe does not exist, so the API cannot create a
# pull request for it and the probe leaves nothing behind: no branch, no
# pull request.
#
# The API checks the permission before it checks the branch, and the answers
# of the API are told apart by their status and by their body:
#
#   422 with an error of the field "head" and the code "invalid"
#       the API was reached, the token may open a pull request and the only
#       thing it refused is the branch of the probe that does not exist:
#       the permission is granted;
#   403 with "GitHub Actions is not permitted to create or approve pull
#   requests"
#       the setting of the repository is off;
#   403 with "Resource not accessible by integration"
#       the token of the run does not hold the right to open a pull request:
#       the setting of the repository is not named, because the answer does
#       not prove anything about it;
#   anything else
#       the permission is unknown, and an unknown permission is no
#       permission: the publication stops.
#
# The answer is read from the structure of the answer and not from the mere
# presence of a status: a refusal of any other kind is not a proof of the
# permission, and the script never tells the operator that a setting of the
# repository is off unless the API says so.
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

refuse() {
  echo "$1" >&2
  echo "no image was published and the deployment pin was not changed" >&2
  exit 1
}

if [ -z "$token" ]; then
  refuse "the run has no token to ask the repository about the permission of the pin"
fi
if [ -z "$repository" ]; then
  refuse "the run does not name the repository whose permission it has to ask about"
fi
if ! command -v "$gh" >/dev/null 2>&1; then
  refuse "the run has no GitHub client to ask the repository about the permission of the pin"
fi

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# The answer of the API is the status of the response and the body of the
# error. The body carries the message of the refusal and the errors of the
# validation, and its absence means that the API was not reached at all.
set +e
"$gh" api --include -X POST "repos/$repository/pulls" \
  -f title="the permission probe of the deployment pin" \
  -f head="$head" -f base=main >"$work/answer" 2>"$work/error"
set -e

# The answer is read by the parser of the repository: the status and the
# errors of the API are a structure, and a text that is cut in the middle is
# not a proof of anything.
answer=$(python3 - "$work/answer" <<'PY'
import json
import sys


def read_answer(path):
    """Read the status and the body of the answer of the API."""
    with open(path, "rb") as handle:
        raw = handle.read().decode("utf-8", "replace")
    head, separator, body = raw.partition("\r\n\r\n")
    if not separator:
        head, separator, body = raw.partition("\n\n")
    if not separator:
        head, body = "", raw
    status = ""
    for line in head.splitlines():
        parts = line.split(" ", 2)
        if len(parts) >= 2 and parts[0].startswith("HTTP/") and parts[1].isdigit():
            status = parts[1]
    return status, body.strip()


def classify(header_status, body):
    """Name the answer of the API."""
    if not body:
        # The API answered nothing: it was not reached.
        return "network"
    try:
        document = json.loads(body)
    except ValueError:
        document = None
    if not isinstance(document, dict):
        return "unknown"
    # The status of the response is in the header of the answer, and the
    # body of an error of the API carries it as well. The header is the
    # answer of the server, the body is the answer of the API, and the two
    # are told apart by the answer of the server.
    status = header_status
    if not status:
        carried = document.get("status")
        if isinstance(carried, int):
            status = str(carried)
        elif isinstance(carried, str) and carried.isdigit():
            status = carried
    if not status:
        return "unknown"
    if status == "201":
        return "created"
    message = document.get("message")
    message = message if isinstance(message, str) else ""
    if status == "422":
        errors = document.get("errors")
        if not isinstance(errors, list) or not errors:
            return "unknown"
        fields = []
        for entry in errors:
            if not isinstance(entry, dict):
                return "unknown"
            field = entry.get("field")
            fields.append(field if isinstance(field, str) else "")
        # The proof is the refusal of the branch of the probe: the errors of
        # the validation all have to be about that head branch, and one of
        # them has to say that the branch is invalid.
        if fields and all(field == "head" for field in fields):
            for entry in errors:
                if entry.get("code") == "invalid":
                    return "allowed"
        return "unexpected"
    if status == "403":
        if "not permitted to create or approve pull requests" in message:
            return "setting-off"
        if "Resource not accessible by integration" in message:
            return "token-denied"
        return "unknown"
    if status in ("500", "502", "503", "504"):
        return "server-error"
    return "unknown"


status, body = read_answer(sys.argv[1])
decision = classify(status, body)
number = ""
if decision == "created":
    try:
        number = str(json.loads(body).get("number", ""))
    except ValueError:
        number = ""
print("%s %s" % (decision, number))
PY
)

decision=${answer%% *}
number=${answer#* }
if [ "$decision" = "$answer" ]; then
  number=""
fi
# The complaint of the client is the detail of a failure that nobody can
# read from the answer of the API alone.
detail=$(cat "$work/error" 2>/dev/null || true)

case "$decision" in
  allowed)
    echo "the token of this run may open the deployment pin"
    exit 0
    ;;
  created)
    # The API created a pull request although the head branch does not
    # exist. The probe must leave nothing behind, so the pull request is
    # closed again, the branch is deleted if it exists, and the run stops:
    # the state of the repository is not what the probe expects.
    if [ -n "$number" ]; then
      "$gh" pr close "$number" --comment "the probe of the permission of the deployment pin" >/dev/null 2>&1 || true
    fi
    "$gh" api -X DELETE "repos/$repository/git/refs/heads/$head" >/dev/null 2>&1 || true
    refuse "the probe of the permission opened a pull request ($number) and closed it again"
    ;;
  setting-off)
    echo "the token of this run may not open the deployment pin: the setting of the repository is off" >&2
    echo 'the repository setting "Allow GitHub Actions to create and approve pull requests" is off' >&2
    echo "enable it in the repository: Settings -> Actions -> General -> Workflow permissions" >&2
    echo "no image was published and the deployment pin was not changed" >&2
    exit 1
    ;;
  token-denied)
    echo "the token of this run may not open the deployment pin: the token does not hold the right to open a pull request" >&2
    echo 'the job needs the right "pull-requests: write": the workflow has to ask for it' >&2
    echo "the right of the token is not the setting of the repository, and the answer of the API does not name it" >&2
    echo "no image was published and the deployment pin was not changed" >&2
    exit 1
    ;;
  unexpected)
    refuse "the API refused the probe of the permission for another reason than the branch that does not exist: the permission is unknown ${detail}"
    ;;
  server-error)
    refuse "the API of the repository failed to answer the probe of the permission: the permission is unknown ${detail}"
    ;;
  network)
    refuse "the API of the repository did not answer the probe of the permission: the permission is unknown ${detail}"
    ;;
  *)
    refuse "the answer of the API of the repository to the probe of the permission is not understood: the permission is unknown ${detail}"
    ;;
esac
