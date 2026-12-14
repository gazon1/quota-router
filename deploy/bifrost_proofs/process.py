"""The external commands of the proofs.

A proof runs programs of its own: Docker Compose, the image of the
gateway, a helper of the repository. They are started without a shell,
with an executable and an argument list, so nothing of the proof is
interpolated into a string of a shell.

The command is bounded: a command that runs too long is killed and the
answer of the proof says that it timed out.

The command belongs to the run that started it. A run that is cancelled
while it waits for the answer of its command kills the command and waits
for its end: a Docker CLI of a proof that walks away from its container
is a container of the proof that nobody owns any more.
"""
import asyncio
import os
import time
from dataclasses import dataclass
from typing import Mapping, Optional, Sequence

import anyio

# The time a killed child may take to die and to be reaped.
REAP_TIMEOUT = 10.0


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

    The command belongs to this call: a timeout and a cancellation of the
    caller both kill it and wait for its end before this returns.
    """
    environment = dict(os.environ)
    if env:
        environment.update(env)
    process = await asyncio.create_subprocess_exec(
        *[str(part) for part in argv],
        stdout=asyncio.subprocess.PIPE,
        stderr=asyncio.subprocess.PIPE,
        # A command of a proof never reads the input of the terminal of the
        # operator: a child that reads the terminal of a run that did not
        # put it in the foreground stops itself with SIGTTIN, and the proof
        # waits for a command that will never answer. The input of a command
        # is data, and the data is passed as data.
        stdin=asyncio.subprocess.PIPE if stdin is not None else asyncio.subprocess.DEVNULL,
        env=environment,
        cwd=cwd,
    )
    try:
        stdout, stderr = await asyncio.wait_for(
            process.communicate(stdin), timeout=timeout)
    except asyncio.TimeoutError:
        await _stop(process)
        return Result(returncode=124, stdout="", stderr="the command timed out after %gs" % timeout)
    except BaseException:
        # The run was cancelled or failed while it waited for the answer of
        # the command. The command belongs to the run: it dies with the run
        # and it is reaped before the failure travels on.
        await _stop(process)
        raise
    return Result(
        returncode=process.returncode or 0,
        stdout=stdout.decode("utf-8", "replace"),
        stderr=stderr.decode("utf-8", "replace"),
    )


async def _stop(process: asyncio.subprocess.Process) -> None:
    """Kill the child of the run and wait for its end.

    The cleanup never raises: the failure that brought the run here is the
    failure the caller has to see, and a cleanup that hides it is a worse
    proof than a loud one.

    The wait is shielded: a cancellation that arrives while the child dies
    does not interrupt the kill and the wait, and the child of the run is
    gone when this returns. A cancellation that arrives again does not
    interrupt it either: the reap of the child carries on until the child
    is gone or the time of the reap is over.
    """
    try:
        if process.returncode is None:
            process.kill()
    except (ProcessLookupError, OSError):
        pass
    waiter = asyncio.ensure_future(process.wait())
    deadline = time.monotonic() + REAP_TIMEOUT
    cancellations = 0
    try:
        # The scope of the wait is shielded: the cancellation of the run
        # does not interrupt the kill and the reap of the child.
        with anyio.CancelScope(shield=True):
            with anyio.move_on_after(REAP_TIMEOUT):
                while not waiter.done():
                    remaining = deadline - time.monotonic()
                    if remaining <= 0:
                        break
                    try:
                        await asyncio.wait_for(asyncio.shield(waiter), timeout=remaining)
                    except asyncio.TimeoutError:
                        break
                    except asyncio.CancelledError:
                        # A cancellation that reaches the wait of the reap
                        # does not leave the child of the run behind: the
                        # reap carries on. A run that is cancelled again
                        # and again does not wait for the reap forever: the
                        # child is killed, and the watcher of the event
                        # loop reaps it even when the run walks away.
                        cancellations += 1
                        if cancellations >= 5:
                            break
                        continue
    finally:
        if not waiter.done():
            waiter.cancel()
        _close_pipes(process)


def _close_pipes(process: asyncio.subprocess.Process) -> None:
    """Close the pipes of the child, so that no handle of it is left open."""
    transport = getattr(process, "_transport", None)
    if transport is None:
        return
    try:
        transport.close()
    except Exception:  # noqa: BLE001 - the cleanup of the run must not fail
        pass
