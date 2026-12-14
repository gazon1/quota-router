"""The external commands of the proofs.

A proof runs programs of its own: Docker Compose, the image of the
gateway, a helper of the repository. They are started without a shell,
with an executable and an argument list, so nothing of the proof is
interpolated into a string of a shell.

The command is bounded: a command that runs too long is killed and the
answer of the proof says that it timed out.
"""
import asyncio
import os
from dataclasses import dataclass
from typing import Mapping, Optional, Sequence


@dataclass
class Result:
    """The answer of a command."""

    returncode: int
    stdout: str
    stderr: str

    @property
    def ok(self) -> bool:
        return self.returncode == 0

    @property
    def output(self) -> str:
        return (self.stdout or self.stderr or "").strip()


async def run(argv: Sequence[str], timeout: float = 120.0,
              env: Optional[Mapping[str, str]] = None,
              cwd: Optional[str] = None,
              stdin: Optional[bytes] = None) -> Result:
    """Run a command and collect its answer.

    The command is started without a shell: the arguments of the proof are
    the arguments of the command and nothing is interpolated into a string.
    """
    environment = dict(os.environ)
    if env:
        environment.update(env)
    process = await asyncio.create_subprocess_exec(
        *[str(part) for part in argv],
        stdout=asyncio.subprocess.PIPE,
        stderr=asyncio.subprocess.PIPE,
        stdin=asyncio.subprocess.PIPE if stdin is not None else None,
        env=environment,
        cwd=cwd,
    )
    try:
        stdout, stderr = await asyncio.wait_for(
            process.communicate(stdin), timeout=timeout)
    except asyncio.TimeoutError:
        process.kill()
        await process.wait()
        return Result(returncode=124, stdout="", stderr="the command timed out after %gs" % timeout)
    return Result(
        returncode=process.returncode or 0,
        stdout=stdout.decode("utf-8", "replace"),
        stderr=stderr.decode("utf-8", "replace"),
    )
