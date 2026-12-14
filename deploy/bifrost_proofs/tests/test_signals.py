"""The stop of a proof that is asked to stop.

A proof owns containers, volumes and processes. When the run is asked to
stop, the signal has to reach the proof as a cancellation of its task: the
cleanup of the run then runs on the way out, and the report of the run is
written before the proof leaves.
"""
import asyncio
import os
import signal
import sys

import anyio
import pytest

from bifrost_proofs import process
from bifrost_proofs.signals import stop_on_signals

# The tests of this module are the tests of the event loop of AnyIO.
pytestmark = pytest.mark.anyio

# A child that writes its process id down and then waits for a long time.
SLEEPER = (
    "import os, sys, time\n"
    "open(sys.argv[1], 'w').write(str(os.getpid()))\n"
    "time.sleep(120)\n"
)


def is_alive(pid: int) -> bool:
    """Whether the process of the id is still there."""
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return False
    except PermissionError:
        return True
    return True


async def test_the_run_is_cancelled_when_the_signal_arrives():
    """The signal cancels the task of the proof, it does not kill it."""
    with pytest.raises(asyncio.CancelledError):
        async with stop_on_signals(signal.SIGTERM):
            os.kill(os.getpid(), signal.SIGTERM)
            await anyio.sleep(5)


async def test_the_handler_of_the_signal_is_removed_after_the_run():
    """The handler belongs to the run and to nothing else."""
    assert signal.getsignal(signal.SIGTERM) == signal.SIG_DFL
    async with stop_on_signals(signal.SIGTERM):
        assert signal.getsignal(signal.SIGTERM) is not signal.SIG_DFL
    assert signal.getsignal(signal.SIGTERM) == signal.SIG_DFL


async def test_the_handler_of_the_signal_is_removed_after_a_failure():
    """A proof that failed does not leave its handler behind."""
    with pytest.raises(RuntimeError):
        async with stop_on_signals(signal.SIGTERM):
            raise RuntimeError("the proof failed")
    assert signal.getsignal(signal.SIGTERM) == signal.SIG_DFL


async def test_a_signal_leaves_no_child_behind(tmp_path):
    """The signal stops the proof and the child of the proof dies with it.

    The proof waits for the answer of a command of its own. The signal
    cancels the wait: the command belongs to the proof and it is gone when
    the proof leaves.
    """
    pid_file = tmp_path / "pid"
    with pytest.raises(asyncio.CancelledError):
        async with stop_on_signals(signal.SIGTERM):
            async with anyio.create_task_group() as group:
                async def run() -> None:
                    await process.run([sys.executable, "-c", SLEEPER, str(pid_file)])

                group.start_soon(run)
                # The signal arrives when the command of the proof is
                # really running: the child wrote its process id down.
                with anyio.fail_after(10):
                    while True:
                        try:
                            pid = int(pid_file.read_text())
                            break
                        except (OSError, ValueError):
                            await anyio.sleep(0.05)
                os.kill(os.getpid(), signal.SIGTERM)
                await anyio.sleep(5)
    assert not is_alive(pid)
