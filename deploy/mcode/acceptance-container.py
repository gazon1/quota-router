#!/usr/bin/env python3
"""Decide whether the acceptance matrix may stop a container, and start it again.

The matrix stops the controller for one leg: it has to see the proxy serve a
model while the controller is down. That container is the operator's, and its
name arrives from the environment - so a name alone must not be enough. The
container has to carry the compose labels of the acceptance project, and
anything else is refused: a wrong name in the environment must not be able to
stop a production controller (issue #124).

Usage:
    acceptance-container.py check <container> [project]
    acceptance-container.py start <container>

Exit codes:
    0  the container is the acceptance controller / it runs again
    1  the container is refused / it could not be started
    2  the container could not be examined at all

The expected project defaults to the acceptance project of the runbook
(QUOTA_ROUTER_ACCEPTANCE_PROJECT), the expected service to
`quota-controller` (QUOTA_ROUTER_ACCEPTANCE_SERVICE).
"""
import json
import os
import subprocess
import sys
import time

DEFAULT_PROJECT = "quota-router-acceptance"
DEFAULT_SERVICE = "quota-controller"

PROJECT_LABEL = "com.docker.compose.project"
SERVICE_LABEL = "com.docker.compose.service"


def inspect(container, template):
    """The value of one inspect template for the container, or None on failure."""
    result = subprocess.run(
        ["docker", "inspect", "-f", template, container],
        capture_output=True,
        text=True,
    )
    if result.returncode != 0:
        return None
    return result.stdout.strip()


def compose_labels(container):
    """The compose labels of the container, or None when they cannot be read."""
    raw = inspect(container, "{{json .Config.Labels}}")
    if raw is None or raw == "":
        return None
    try:
        labels = json.loads(raw)
    except json.JSONDecodeError:
        return None
    return labels if isinstance(labels, dict) else {}


def check(container, project, service):
    """Whether the container belongs to the acceptance project."""
    labels = compose_labels(container)
    if labels is None:
        print("the container %s could not be examined, so it is not touched" % container)
        return 2
    actual_project = labels.get(PROJECT_LABEL, "")
    actual_service = labels.get(SERVICE_LABEL, "")
    if not actual_project or not actual_service:
        print(
            "the container %s carries no compose labels, so it is not the acceptance controller"
            % container
        )
        return 1
    if actual_project != project:
        print(
            "the container %s belongs to the compose project %s, not %s, so it is not touched"
            % (container, actual_project, project)
        )
        return 1
    if actual_service != service:
        print(
            "the container %s belongs to the compose service %s, not %s, so it is not touched"
            % (container, actual_service, service)
        )
        return 1
    return 0


def start(container):
    """Start the container and wait until it runs again.

    The start is retried: a start that races the stop that is still running
    leaves the container stopped, and a container that was stopped by this
    matrix has to come back.
    """
    for _ in range(3):
        subprocess.run(["docker", "start", container], capture_output=True, text=True)
        time.sleep(1)
        if inspect(container, "{{.State.Running}}") == "true":
            return 0
    print("the container %s could not be started again" % container)
    return 1


def main(argv):
    if len(argv) < 3:
        print("usage: acceptance-container.py check <container> [project] | start <container>", file=sys.stderr)
        return 2
    command = argv[1]
    container = argv[2]
    project = os.environ.get("QUOTA_ROUTER_ACCEPTANCE_PROJECT", DEFAULT_PROJECT)
    service = os.environ.get("QUOTA_ROUTER_ACCEPTANCE_SERVICE", DEFAULT_SERVICE)
    if command == "check":
        if len(argv) > 3:
            project = argv[3]
        return check(container, project, service)
    if command == "start":
        return start(container)
    print("unknown command %s" % command, file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv))
