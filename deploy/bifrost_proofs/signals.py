"""The stop of a proof that is asked to stop.

A proof owns containers, volumes and processes. When the run is asked to
stop, the signal arrives while the proof waits, so the handler cancels the
task of the proof: the cleanup of the run runs on the way out and the
report of the run is written before the proof leaves.
"""
import asyncio
import signal
from contextlib import contextmanager
from typing import Iterator, List


@contextmanager
def stop_on_signals(*numbers: int) -> Iterator[None]:
    """Cancel the task of the proof when the run is asked to stop.

    The handler is installed on the loop of the run, so the cancellation
    reaches the proof at its next await and not in the middle of a byte
    code of the loop itself.
    """
    task = asyncio.current_task()
    loop = asyncio.get_running_loop()

    def stop() -> None:
        if task is not None and not task.done():
            task.cancel()

    installed: List[int] = []
    for number in numbers:
        try:
            loop.add_signal_handler(number, stop)
        except (NotImplementedError, RuntimeError, ValueError):
            continue
        installed.append(number)
    try:
        yield
    finally:
        for number in installed:
            loop.remove_signal_handler(number)
