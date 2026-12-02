#!/usr/bin/env python3
"""Decide whether the acceptance matrix may stop a container, and start it again.

The matrix stops the controller for one leg: it has to see the proxy serve a
model while the controller is down. That container is the operator's, and its
name arrives from the environment - so a name alone must not be enough. The
container has to carry the compose labels of the acceptance project, and
anything else is refused: a wrong name in the environment must not be able to
stop a production controller (issue #124).

A name is not an identity either: between the check and the stop the name can
point at another container. So the check answers with the id of the container
it accepted, and the stop is done by that id, with the compose labels checked
again on that very id. A container that took the name in the meantime is
never stopped, and only the container that was stopped is started again
(issue #127).

Usage:
    acceptance-container.py check <container> [project]
    acceptance-container.py stop --id <id> [--project <p>] [--service <s>]
    acceptance-container.py start <container>
    acceptance-container.py start --id <id>
    acceptance-container.py running --id <id> [--project <p>] [--service <s>]

Exit codes:
    0  the container is the acceptance controller / it runs again / it runs
    1  the container is refused / it could not be started / it is stopped
    2  the container could not be examined at all
    3  the configuration of the helper is refused, so no container is touched

Every docker call is bounded (QUOTA_ROUTER_DOCKER_TIMEOUT, 60 seconds by
default - the same bound the reader of the database uses). A call that timed
out is a refusal, never an answer.

The whole restore of a container is bounded as well
(QUOTA_ROUTER_RESTORE_TIMEOUT, the same bound by default): one deadline
covers every attempt, every docker call gets only the time that is left of
it, and no attempt is started once the deadline is gone. A restore that gives
up says that the controller could not be restored.

Both bounds have to be whole numbers of seconds between 1 and an hour. A
bound of zero would expire before the first attempt, so the restore would
fail at once and leave the controller stopped - and the controller is what
the matrix stops in the first place. A configuration that is refused is
refused before anything is touched: the helper answers with exit code 3 and
the matrix stops no container at all.

`check` prints the id of the container it accepted on stdout; every refusal is
printed with its reason on stderr. The expected project defaults to the
acceptance project of the runbook (QUOTA_ROUTER_ACCEPTANCE_PROJECT), the
expected service to `quota-controller` (QUOTA_ROUTER_ACCEPTANCE_SERVICE).
"""
import argparse
import json
import os
import re
import subprocess
import sys
import time

DEFAULT_PROJECT = "quota-router-acceptance"
DEFAULT_SERVICE = "quota-controller"

PROJECT_LABEL = "com.docker.compose.project"
SERVICE_LABEL = "com.docker.compose.service"

# A container id is hex: the full id has 64 characters, the short one 12. A
# name is not an id, so a name can never be passed where an id is expected.
ID_PATTERN = re.compile(r"^[0-9a-f]{12,64}$")

# Every docker call is bounded. A daemon that accepts a command and never
# answers must not hold the acceptance run forever, and a call that timed out
# is never an answer: it is a refusal, not an empty one.
#
# The bound is the same in both helpers of the harness: the reader of the
# database and the owner of the container wait for the same daemon.
DEFAULT_DOCKER_TIMEOUT = 60
# The largest bound a deployment may name. An hour is already longer than any
# docker call of the harness should take, and a number that large is a
# mistake rather than a decision.
MAX_TIMEOUT = 3600


def _timeout(value, default):
    """A whole number of seconds within the bounds, or None.

    A value that is not a whole number of seconds is not turned into one: a
    deployment that named "soon" does not get a wait of "soon", and a
    deployment that named 0 does not get a deadline that is already gone -
    that would expire before the first attempt of a restore and leave the
    controller stopped.
    """
    if value is None:
        return default
    try:
        number = int(value)
    except (TypeError, ValueError):
        return None
    if number < 1 or number > MAX_TIMEOUT:
        return None
    return number


def _configured_timeout(name, default):
    """The bound the environment names, and whether it is usable."""
    raw = os.environ.get(name)
    if raw is None:
        return default, True
    value = _timeout(raw, default)
    if value is None:
        return default, False
    return value, True


DOCKER_TIMEOUT, DOCKER_TIMEOUT_OK = _configured_timeout(
    "QUOTA_ROUTER_DOCKER_TIMEOUT", DEFAULT_DOCKER_TIMEOUT
)
# The whole restore of a container is bounded as well. The restore is the last
# thing an emergency cleanup does, and a daemon that hangs must not hold it
# for minutes: one deadline covers every attempt, and every docker call gets
# only the time that is left of it.
RESTORE_TIMEOUT, RESTORE_TIMEOUT_OK = _configured_timeout(
    "QUOTA_ROUTER_RESTORE_TIMEOUT", DOCKER_TIMEOUT
)


def _timeout_refusal():
    """Why the bounds of the helper are refused, or None when they are fine."""
    for name, usable in (
        ("QUOTA_ROUTER_DOCKER_TIMEOUT", DOCKER_TIMEOUT_OK),
        ("QUOTA_ROUTER_RESTORE_TIMEOUT", RESTORE_TIMEOUT_OK),
    ):
        if not usable:
            return (
                "the %s is not a number of seconds between 1 and %d, so no "
                "container is touched" % (name, MAX_TIMEOUT)
            )
    return None


def remaining(deadline):
    """The time a deadline leaves, or None when there is no deadline."""
    if deadline is None:
        return None
    left = deadline - time.monotonic()
    return left if left > 0 else 0


def docker(*arguments, timeout=None):
    """One bounded docker call, or None when it failed or timed out.

    The timeout is the time the call may take. A caller that waits for
    something passes the time it has left, so a docker call cannot outlast
    the wait that asked for it.
    """
    try:
        return subprocess.run(
            ["docker", *arguments],
            capture_output=True,
            text=True,
            timeout=DOCKER_TIMEOUT if timeout is None else timeout,
        )
    except subprocess.TimeoutExpired:
        return None
    except OSError:
        return None


def inspect_container(reference, timeout=None):
    """The whole inspection of a container, or None when it cannot be read.

    One call, so the id and the labels belong to the same container: two calls
    could read two different containers.
    """
    result = docker("inspect", reference, timeout=timeout)
    if result is None or result.returncode != 0:
        return None
    try:
        data = json.loads(result.stdout)
    except json.JSONDecodeError:
        return None
    if not isinstance(data, list) or not data or not isinstance(data[0], dict):
        return None
    return data[0]


def labels_of(entry):
    """The compose labels of an inspected container."""
    config = entry.get("Config")
    labels = config.get("Labels") if isinstance(config, dict) else None
    return labels if isinstance(labels, dict) else {}


def is_running(entry):
    """Whether an inspected container runs."""
    state = entry.get("State")
    return bool(state.get("Running")) if isinstance(state, dict) else False


def check_labels(entry, reference, project, service):
    """The refusal of a container whose labels are not the acceptance ones."""
    labels = labels_of(entry)
    actual_project = labels.get(PROJECT_LABEL, "")
    actual_service = labels.get(SERVICE_LABEL, "")
    if not actual_project or not actual_service:
        print(
            "the container %s carries no compose labels, so it is not the acceptance controller"
            % reference,
            file=sys.stderr,
        )
        return 1
    if actual_project != project:
        print(
            "the container %s belongs to the compose project %s, not %s, so it is not touched"
            % (reference, actual_project, project),
            file=sys.stderr,
        )
        return 1
    if actual_service != service:
        print(
            "the container %s belongs to the compose service %s, not %s, so it is not touched"
            % (reference, actual_service, service),
            file=sys.stderr,
        )
        return 1
    return 0


def resolves_to_itself(entry, container_id):
    """Whether the inspected container is the one the id names."""
    full_id = entry.get("Id")
    if not isinstance(full_id, str) or not full_id:
        return False
    return full_id.lower().startswith(container_id.lower())


def check(container, project=DEFAULT_PROJECT, service=DEFAULT_SERVICE):
    """Whether the container belongs to the acceptance project.

    Returns (code, container_id). The id is empty when the container is
    refused.
    """
    entry = inspect_container(container)
    if entry is None:
        print(
            "the container %s could not be examined, so it is not touched" % container,
            file=sys.stderr,
        )
        return 2, ""
    code = check_labels(entry, container, project, service)
    if code != 0:
        return code, ""
    container_id = entry.get("Id")
    if not isinstance(container_id, str) or not container_id:
        print("the container %s has no id, so it is not touched" % container, file=sys.stderr)
        return 2, ""
    print(container_id)
    return 0, container_id


def stop(container_id, project=DEFAULT_PROJECT, service=DEFAULT_SERVICE):
    """Stop exactly this container, after checking its labels again.

    The stop is done by the id, so a container that took the name in the
    meantime is not stopped. The labels are read from that same id, so a
    container of another project is not stopped either.
    """
    if not ID_PATTERN.match(container_id):
        print("%s is not a container id, so nothing is stopped" % container_id, file=sys.stderr)
        return 2
    entry = inspect_container(container_id)
    if entry is None:
        print(
            "the container %s could not be examined, so nothing is stopped" % container_id,
            file=sys.stderr,
        )
        return 2
    if not resolves_to_itself(entry, container_id):
        print(
            "the container %s does not resolve to itself, so nothing is stopped" % container_id,
            file=sys.stderr,
        )
        return 2
    code = check_labels(entry, container_id, project, service)
    if code != 0:
        return code
    result = docker("stop", container_id)
    if result is None:
        print(
            "the docker call that stops %s did not answer within %ds, so nothing is stopped"
            % (container_id, DOCKER_TIMEOUT),
            file=sys.stderr,
        )
        return 2
    if result.returncode != 0:
        reason = ""
        for line in (result.stderr or "").splitlines():
            if line.strip():
                reason = line.strip()
                break
        print(
            "the container %s could not be stopped: %s"
            % (container_id, reason or "no reason given"),
            file=sys.stderr,
        )
        return 1
    return 0


def start_container(container, deadline=None):
    """Start the container and wait until it runs again.

    The start is retried: a start that races the stop that is still running
    leaves the container stopped, and a container that was stopped by this
    matrix has to come back.

    One deadline covers the whole restore. Every docker call gets only the
    time that is left of it, and no attempt is started once the deadline is
    gone - a daemon that hangs must not turn the restore into minutes of
    waiting.
    """
    if deadline is None:
        deadline = time.monotonic() + RESTORE_TIMEOUT
    for _ in range(3):
        left = remaining(deadline)
        if left <= 0:
            break
        docker("start", container, timeout=left)
        # The container needs a moment to come up. The wait is inside the
        # deadline as well: a restore may not outlast it.
        pause = min(1, remaining(deadline))
        if pause > 0:
            time.sleep(pause)
        left = remaining(deadline)
        if left <= 0:
            break
        entry = inspect_container(container, timeout=left)
        if entry is not None and is_running(entry):
            return 0
    print(
        "the controller container %s could not be restored: the deadline of %ds "
        "expired before it ran again" % (container, RESTORE_TIMEOUT),
        file=sys.stderr,
    )
    return 1


def start(container, project=DEFAULT_PROJECT, service=DEFAULT_SERVICE, deadline=None):
    """Start the container by name, after checking that it is ours."""
    entry = inspect_container(container, timeout=remaining(deadline))
    if entry is None:
        print(
            "the container %s does not exist, so nothing is started" % container,
            file=sys.stderr,
        )
        return 2
    code = check_labels(entry, container, project, service)
    if code != 0:
        return code
    return start_container(container, deadline)


def start_by_id(
    container_id, project=DEFAULT_PROJECT, service=DEFAULT_SERVICE, deadline=None
):
    """Start exactly the container this id names, and nothing else.

    A container that took the name in the meantime is not started: the id
    vanished with the container it named.
    """
    if not ID_PATTERN.match(container_id):
        print("%s is not a container id, so nothing is started" % container_id, file=sys.stderr)
        return 2
    entry = inspect_container(container_id, timeout=remaining(deadline))
    if entry is None:
        print(
            "the container %s does not exist any more, so nothing is started" % container_id,
            file=sys.stderr,
        )
        return 2
    if not resolves_to_itself(entry, container_id):
        print(
            "the container %s does not resolve to itself, so nothing is started" % container_id,
            file=sys.stderr,
        )
        return 2
    code = check_labels(entry, container_id, project, service)
    if code != 0:
        return code
    return start_container(container_id, deadline)


def running(container_id, project=DEFAULT_PROJECT, service=DEFAULT_SERVICE):
    """Whether the container with this id runs, after the same checks.

    The checks are the ones the stop makes: the id has to resolve to itself and
    to carry the compose labels of the acceptance controller. A container that
    does not is not the one the matrix may stop.
    """
    if not ID_PATTERN.match(container_id):
        print("%s is not a container id, so its state is unknown" % container_id, file=sys.stderr)
        return 2
    entry = inspect_container(container_id)
    if entry is None:
        print("the container %s could not be examined" % container_id, file=sys.stderr)
        return 2
    if not resolves_to_itself(entry, container_id):
        print("the container %s does not resolve to itself" % container_id, file=sys.stderr)
        return 2
    code = check_labels(entry, container_id, project, service)
    if code != 0:
        return code
    if is_running(entry):
        print("running")
        return 0
    print("stopped")
    return 1


def main(argv):
    parser = argparse.ArgumentParser(
        description="Decide whether the acceptance matrix may stop a container.",
    )
    commands = parser.add_subparsers(dest="command", required=True)

    check_command = commands.add_parser("check", help="check the ownership of a container")
    check_command.add_argument("container", help="the container, by name or by id")
    check_command.add_argument("project", nargs="?", help="the compose project to expect")

    stop_command = commands.add_parser("stop", help="stop a container by id")
    stop_command.add_argument("--id", required=True, help="the id of the container to stop")
    stop_command.add_argument("--project", help="the compose project to expect")
    stop_command.add_argument("--service", help="the compose service to expect")

    start_command = commands.add_parser("start", help="start a container again")
    start_command.add_argument("container", nargs="?", help="the container, by name or by id")
    start_command.add_argument("--id", help="the id of the container to start")

    running_command = commands.add_parser("running", help="whether a container runs")
    running_command.add_argument("--id", required=True, help="the id of the container")
    running_command.add_argument("--project", help="the compose project to expect")
    running_command.add_argument("--service", help="the compose service to expect")

    arguments = parser.parse_args(argv[1:])
    # The bounds are checked before any command runs: a bound that is not one
    # would leave the restore without a deadline at all, and the controller
    # that the matrix stops would stay stopped. A refused configuration stops
    # nothing.
    refusal = _timeout_refusal()
    if refusal:
        print(refusal, file=sys.stderr)
        return 3
    project = os.environ.get("QUOTA_ROUTER_ACCEPTANCE_PROJECT", DEFAULT_PROJECT)
    service = os.environ.get("QUOTA_ROUTER_ACCEPTANCE_SERVICE", DEFAULT_SERVICE)

    if arguments.command == "check":
        if arguments.project:
            project = arguments.project
        code, _ = check(arguments.container, project, service)
        return code

    if arguments.command == "stop":
        if arguments.project:
            project = arguments.project
        if arguments.service:
            service = arguments.service
        return stop(arguments.id, project, service)

    if arguments.command == "start":
        # One deadline for the whole restore: the check and the start may not
        # outlast it together.
        deadline = time.monotonic() + RESTORE_TIMEOUT
        if arguments.id:
            return start_by_id(arguments.id, project, service, deadline)
        if arguments.container:
            return start(arguments.container, project, service, deadline)
        parser.error("start needs a container or an --id")

    if arguments.command == "running":
        if arguments.project:
            project = arguments.project
        if arguments.service:
            service = arguments.service
        return running(arguments.id, project, service)

    parser.error("unknown command %s" % arguments.command)


if __name__ == "__main__":
    sys.exit(main(sys.argv))
