#!/usr/bin/env python3
"""Classify the answer of the API of the repository to the probe of the pin.

The probe of the permission of the deployment pin asks the API of the
repository a question with the token of the run. The answer of the API is a
structure: the status of the response and the body of the error. This
script is the one parser of that structure, and it is closed: it reads the
shapes it knows and refuses every other one.

The script reads the raw answer of the client on the standard input and
writes one line on the standard output:

   <decision> <number> <head-ref>

The decisions are:

   allowed        the API refused the probe for the one reason that proves
                  the permission: the branch of the probe does not exist;
   created        the API opened a pull request, although the branch of the
                  probe does not exist. The number and the head of the pull
                  request are given when the answer carries them;
   setting-off    the setting of the repository that allows the token to
                  open a pull request is off;
   token-denied   the token of the run does not hold the right to open a
                  pull request;
   unexpected     the API refused the probe for another reason;
   server-error   the API of the repository failed;
   network        the API was not reached at all;
   unknown        the answer is not understood.

An answer that is not understood is never a permission: the caller of the
script refuses the publication when it reads "unknown".
"""
import json
import re
import sys

# The status line of an answer of the API. The client writes the headers of
# the response and then the body of it.
STATUS_LINE = re.compile(r"^HTTP/\d(?:\.\d)?\s+(\d{3})(?:\s|$)")

ATTESTATION_ERROR = ("PullRequest", "head", "invalid")


def split_answer(raw):
    """Split the raw answer of the client into the status and the body.

    The answer of the client is a header block and a body. A chain of
    redirects has several header blocks, and such an answer is not the
    answer of the API of the repository: the script refuses it.
    """
    statuses = []
    header_end = None
    lines = raw.splitlines()
    for position, line in enumerate(lines):
        match = STATUS_LINE.match(line)
        if match:
            statuses.append(match.group(1))
            if header_end is None:
                header_end = position
    if not statuses:
        # No status line at all: the answer of the client is not an answer
        # of the API, and the body of it is kept as the complaint of the
        # client.
        return [], raw.strip()
    if len(statuses) > 1:
        return statuses, ""
    body = ""
    if header_end is not None:
        rest = lines[header_end + 1:]
        # The body starts after the empty line that ends the header.
        for position, line in enumerate(rest):
            if line.strip() == "":
                body = "\n".join(rest[position + 1:])
                break
    return statuses, body.strip()


def classify(statuses, body):
    """Name the answer of the API."""
    if not statuses:
        # No status line at all: the client did not reach the API.
        return "network" if not body else "unknown", "", ""
    if len(statuses) > 1:
        # Several answers in one: a redirect or a chain of them. The probe
        # does not know which one is the answer of the API.
        return "unknown", "", ""
    status = statuses[0]
    if status == "201":
        document = read_json(body)
        if document is None:
            # The answer says that a pull request was opened and does not
            # carry it. The caller looks for it by its head ref.
            return "created", "", ""
        number = document.get("number")
        number = str(number) if isinstance(number, int) and not isinstance(number, bool) and number > 0 else ""
        head = document.get("head")
        ref = head.get("ref") if isinstance(head, dict) else ""
        return "created", number, ref if isinstance(ref, str) else ""
    document = read_json(body)
    if document is None:
        return "unknown", "", ""
    if status == "422":
        errors = document.get("errors")
        if not isinstance(errors, list) or not errors:
            return "unknown", "", ""
        # The proof of the permission is the refusal of the branch of the
        # probe: every error of the validation has to be about that head
        # branch, and one of them has to say that the branch is invalid. An
        # error of another kind is a refusal of another kind, and the
        # permission is unknown.
        for entry in errors:
            if not isinstance(entry, dict):
                return "unknown", "", ""
            if (entry.get("resource"), entry.get("field"), entry.get("code")) != ATTESTATION_ERROR:
                return "unexpected", "", ""
        return "allowed", "", ""
    if status == "403":
        message = document.get("message")
        message = message if isinstance(message, str) else ""
        if "not permitted to create or approve pull requests" in message:
            return "setting-off", "", ""
        if "Resource not accessible by integration" in message:
            return "token-denied", "", ""
        return "unknown", "", ""
    if status in ("500", "502", "503", "504"):
        return "server-error", "", ""
    return "unknown", "", ""


def read_json(body):
    """Read the body of the answer, or answer that it cannot be read."""
    if not body:
        return None
    try:
        document = json.loads(body)
    except ValueError:
        return None
    return document if isinstance(document, dict) else None


def main():
    raw = sys.stdin.read()
    statuses, body = split_answer(raw)
    if len(sys.argv) > 1 and sys.argv[1] == "--status":
        # The caller asks only for the status of the answer: the check
        # whether a ref exists needs nothing else. An answer that carries
        # several statuses has no single status.
        print(statuses[0] if len(statuses) == 1 else "unknown")
        return 0
    decision, number, ref = classify(statuses, body)
    print("%s %s %s" % (decision, number, ref))
    return 0


if __name__ == "__main__":
    sys.exit(main())
