"""The Docker commands of the proofs.

Docker Compose stays an external command: the proofs call it with an
executable and an argument list, never through a shell, and they own only
the resources of their own run.
"""
import os
from typing import Any, List, Sequence

from bifrost_proofs.process import Result, run  # noqa: F401 - re-exported for the proofs

DEPLOY = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
REPO = os.path.dirname(DEPLOY)
# The image of the upstream double of the proofs. The double is a Litestar
# application, so the image carries the locked environment of the proofs.
STUB_IMAGE = os.environ.get("BIFROST_STUB_IMAGE", "quota-router-bifrost-stub:local")
STUB_DOCKERFILE = os.path.join(DEPLOY, "bifrost-spike", "Dockerfile.stub")


def compose(project: str, files: Sequence[str], *args: Any) -> List[str]:
    """The command of Compose for a project of the proof."""
    command = ["docker", "compose", "-p", project]
    for path in files:
        command += ["-f", path]
    return command + [str(part) for part in args]


async def build_stub_image(timeout: float = 900.0) -> Result:
    """Build the image of the upstream double of the proofs.

    The image is built from the locked environment of the proofs, so the
    double of every run is the same double. The layers are cached by
    Docker: a proof that runs again does not install the environment again.
    """
    return await run(
        ["docker", "build", "-f", STUB_DOCKERFILE, "-t", STUB_IMAGE, REPO],
        timeout=timeout,
    )
