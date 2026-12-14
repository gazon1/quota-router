"""The double of the proofs, from the side of the proofs.

The double refuses a reset while a provider call of the case before is
not finished: a reset that cleared the state under such a call would
count the stream of the old case into the counters of the new one. A
proof waits for the calls to end and resets the double then.
"""
import time

import anyio
import httpx


async def reset(http: httpx.AsyncClient, url: str, timeout: float = 60.0) -> bool:
    """Reset the double and wait for the calls of the case before to end.

    The url is the address of the double itself.
    The wait is bounded: a double that never ends its calls is not reset,
    and the proof says that it failed instead of measuring the state of a
    case that never started.
    """
    deadline = time.monotonic() + timeout
    while True:
        try:
            response = await http.post(url.rstrip("/") + "/reset", json={})
        except httpx.HTTPError:
            return False
        if response.status_code == 200:
            return True
        if response.status_code != 409:
            # The double refused the reset for another reason: it will not
            # answer differently on the next try.
            return False
        if time.monotonic() >= deadline:
            return False
        await anyio.sleep(0.1)
