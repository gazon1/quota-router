"""The stop of a proof that is asked to stop.

A proof owns containers, volumes and processes. When the run is asked to
stop, the signal has to reach the proof as a cancellation of its task: the
cleanup of the run then runs on the way out, and the report of the run is
written before the proof leaves.
"""
import asyncio
import os
import signal

import anyio
import pytest

from bifrost_proofs.signals import stop_on_signals

# The tests of this module are the tests of the event loop of AnyIO.
pytestmark = pytest.mark.anyio


async def test_the_run_is_cancelled_when_the_signal_arrives():
    """The signal cancels the task of the proof, it does not kill it."""
    with pytest.raises(asyncio.CancelledError):
        with stop_on_signals(signal.SIGTERM):
            os.kill(os.getpid(), signal.SIGTERM)
            await anyio.sleep(5)


async def test_the_handler_of_the_signal_is_removed_after_the_run():
    """The handler belongs to the run and to nothing else."""
    assert signal.getsignal(signal.SIGTERM) == signal.SIG_DFL
    with stop_on_signals(signal.SIGTERM):
        assert signal.getsignal(signal.SIGTERM) is not signal.SIG_DFL
    assert signal.getsignal(signal.SIGTERM) == signal.SIG_DFL
