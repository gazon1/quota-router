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
#
# The probe owns nothing of the repository:
#
#   * the head branch of the probe is a random ref that this run invented,
#     and the probe checks that the ref does not exist before it asks the
#     API about it. A ref that exists is not touched, not deleted and not
#     closed: the probe does not own it;
#   * the probe never deletes a branch. It never created one;
#   * the pull request of the probe is closed again when the API opens it
#     unexpectedly, and the proof checks that it is closed. A pull request
#     that could not be closed is reported as an unclean repository with the
#     number of the pull request, and the probe never says that the
#     repository is clean when it is not.
#
# The API checks the permission before it checks the branch, and the answers
# of the API are told apart by their status and by their body:
#
#   422 with an error of the resource "PullRequest", of the field "head"
#   and of the code "invalid", and nothing else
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

refuse() {
  echo "$1" >&2
  echo "no image was published and the deployment pin was not changed" >&2
  exit 1
}

# unclean reports a state of the repository the probe could not put right.
# It is not the same as a refusal: the repository may hold a pull request of
# the probe, and an operator has to look at it.
unclean() {
  echo "$1" >&2
  echo "the repository may hold a leftover of the probe and has to be looked at" >&2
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

# The head branch of the probe is a ref of this run alone: a fixed name is a
# name somebody else may use, and a probe that runs against a branch of
# somebody else may open a pull request of somebody else.
branch="bifrost-image/permission-probe-$(python3 -c 'import uuid; print(uuid.uuid4().hex)')"

# status_of reads the status of the answer of the API out of its headers.
status_of() {
  python3 - "$1" <<'PY'
import sys


raw = open(sys.argv[1], "rb").read().decode("utf-8", "replace")
if "\r\n\r\n" in raw:
    head = raw.partition("\r\n\r\n")[0]
else:
    head = raw.partition("\n\n")[0]
status = ""
for line in head.splitlines():
    parts = line.split(" ", 2)
    if len(parts) >= 2 and parts[0].startswith("HTTP/") and parts[1].isdigit():
        status = parts[1]
print(status)
PY
}

# The probe owns no branch, so it checks that the ref of this run does not
# exist before it asks the API about it. A ref that exists stops the probe
# without a word to the API and without touching anything.
set +e
"$gh" api --include "repos/$repository/git/ref/heads/$branch" >"$work/ref-answer" 2>"$work/ref-error"
set -e
ref_status=$(status_of "$work/ref-answer")
case "$ref_status" in
  404)
    # The ref of this run does not exist: the probe may ask about it.
    ;;
  200)
    refuse "the ref of the probe ($branch) exists already: the probe stops and touches nothing"
    ;;
  *)
    refuse "the API did not answer whether the ref of the probe exists (status ${ref_status:-none}): the permission is unknown"
    ;;
esac

# The answer of the API is the status of the response and the body of the
# error. The body carries the message of the refusal and the errors of the
# validation, and its absence means that the API was not reached at all.
set +e
"$gh" api --include -X POST "repos/$repository/pulls" \
  -f title="the permission probe of the deployment pin" \
  -f head="$branch" -f base=main >"$work/answer" 2>"$work/error"
set -e

# The answer is read by the parser of the repository: the status and the
# errors of the API are a structure, and a text that is cut in the middle is
# not a proof of anything.
answer=$(python3 - "$work/answer" "$branch" <<'PY'
import json
import sys


def read_answer(path):
    """Read the status and the body of the answer of the API."""
    with open(path, "rb") as handle:
        raw = handle.read().decode("utf-8", "replace")
    if "\r\n\r\n" in raw:
        head, _, body = raw.partition("\r\n\r\n")
    else:
        head, _, body = raw.partition("\n\n")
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
        return "network", "", ""
    try:
        document = json.loads(body)
    except ValueError:
        document = None
    if not isinstance(document, dict):
        return "unknown", "", ""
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
        return "unknown", "", ""
    if status == "201":
        number = document.get("number")
        number = str(number) if isinstance(number, int) and number > 0 else ""
        head = document.get("head")
        ref = head.get("ref") if isinstance(head, dict) else ""
        return "created", number, ref if isinstance(ref, str) else ""
    message = document.get("message")
    message = message if isinstance(message, str) else ""
    if status == "422":
        errors = document.get("errors")
        if not isinstance(errors, list) or not errors:
            return "unknown", "", ""
        # The proof is the refusal of the branch of the probe: every error
        # of the validation has to be about that head branch, and one of
        # them has to say that the branch is invalid. An error of another
        # kind is a refusal of another kind, and the permission is unknown.
        for entry in errors:
            if not isinstance(entry, dict):
                return "unknown", "", ""
            if (entry.get("resource") != "PullRequest" or
                    entry.get("field") != "head" or
                    entry.get("code") != "invalid"):
                return "unexpected", "", ""
        return "allowed", "", ""
    if status == "403":
        if "not permitted to create or approve pull requests" in message:
            return "setting-off", "", ""
        if "Resource not accessible by integration" in message:
            return "token-denied", "", ""
        return "unknown", "", ""
    if status in ("500", "502", "503", "504"):
        return "server-error", "", ""
    return "unknown", "", ""


status, body = read_answer(sys.argv[1])
decision, number, ref = classify(status, body)
print("%s %s %s" % (decision, number, ref))
PY
)

decision=$(printf '%s' "$answer" | cut -d' ' -f1)
number=$(printf '%s' "$answer" | cut -d' ' -f2)
head_ref=$(printf '%s' "$answer" | cut -d' ' -f3)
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
    # exist. The pull request of the probe is closed again, and the probe
    # checks that it is closed: a pull request that stayed open can be
    # merged, and the run stops either way.
    probe=$number
    if [ -z "$probe" ]; then
      # The answer does not name the pull request. The probe looks for the
      # pull request of its own head ref, and it does not assume that the
      # cleanup happened when it cannot find it.
      probe=$("$gh" pr list --state all --head "$branch" --json number --jq '.[0].number // empty' 2>/dev/null || true)
      if [ -z "$probe" ]; then
        unclean "the API opened a pull request for the probe and the answer does not name it: the repository may hold it open"
      fi
    fi
    if [ -n "$head_ref" ] && [ "$head_ref" != "$branch" ]; then
      unclean "the API opened the pull request $probe with the head $head_ref and not with the ref of the probe: it was not closed"
    fi
    # The pull request has to be the one of the probe: the probe closes its
    # own pull request and never the pull request of somebody else.
    pr_head=$("$gh" pr view "$probe" --json headRefName --jq '.headRefName' 2>/dev/null || true)
    if [ -z "$pr_head" ] || [ "$pr_head" != "$branch" ]; then
      unclean "the pull request $probe that the API opened does not carry the ref of the probe: it was not closed"
    fi
    if ! "$gh" pr close "$probe" --comment "the probe of the permission of the deployment pin" >/dev/null 2>&1; then
      unclean "the pull request $probe of the probe could not be closed: the repository may still hold it open"
    fi
    pr_state=$("$gh" pr view "$probe" --json state --jq '.state' 2>/dev/null || true)
    if [ "$pr_state" != "CLOSED" ]; then
      unclean "the pull request $probe of the probe is not closed (state ${pr_state:-unknown}): the repository may still hold it open"
    fi
    refuse "the probe of the permission opened a pull request ($probe) and closed it again: the permission is unknown"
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
