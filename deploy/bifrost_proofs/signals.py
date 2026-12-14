"""The stop of a proof that is asked to stop.

A proof owns containers, volumes and processes. When the run is asked to
stop, the signal arrives while the proof waits, so the handler cancels the
run: the cleanup of the run runs on the way out and the report of the run
is written before the proof leaves.

The signals are received by AnyIO and the cancellation is the cancellation
of a scope of AnyIO, so the cleanup of the proof runs under the same rules
as the rest of the run. A signal that stops a proof is not a successful
proof: the cancellation travels on and the proof leaves with it.
"""
from contextlib import asynccontextmanager
from typing import AsyncIterator

import anyio


@asynccontextmanager
async def stop_on_signals(*numbers: int) -> AsyncIterator[None]:
    """Cancel the proof run when the run is asked to stop.

    The receiver is installed before the proof starts its work, so a signal
    that arrives in the first moments of the run is not lost. It is removed
    when the run ends, whatever ended it.
    """
    stopped = False
    failure: BaseException | None = None
    async with anyio.create_task_group() as group:
        with anyio.open_signal_receiver(*numbers) as signals:

            async def watch() -> None:
                nonlocal stopped
                async for _number in signals:
                    stopped = True
                    # The scope of the group holds the proof: cancelling it
                    # stops the proof at its next await and lets the cleanup
                    # of the run run on the way out.
                    group.cancel_scope.cancel()
                    return

            group.start_soon(watch)
            try:
                yield
            except BaseException as error:
                # The failure of the proof is not the failure of the group
                # of the watch: the group would wrap it in a group of
                # exceptions and the caller of the proof would read the
                # wrapper and not the failure.
                failure = error
            finally:
                # The watch waits for a signal that will never come when the
                # proof ends on its own: the scope of the group ends it.
                group.cancel_scope.cancel()
    if failure is not None:
        raise failure
    if stopped:
        # The scope of the group owns the cancellation it asked for and
        # swallows it on the way out. The proof was stopped and not
        # finished, and the run has to say so.
        raise anyio.get_cancelled_exc_class()()
