"""The bounded waits of the proofs.

A proof waits for a state that it can observe and never for a moment it
does not measure. The wait is bounded and it says so: a wait that ran out
of time is a failure of the proof and never the last state that was read
before the deadline.
"""
import inspect
from typing import Any, Callable, Optional, Tuple

import anyio
import httpx

Predicate = Callable[[], Any]


async def wait_for(predicate: Predicate, timeout: float = 60.0,
                   interval: float = 0.5) -> Tuple[bool, Any]:
    """Wait for a condition and report whether it held.

    The predicate is called until it holds or the deadline passes. The
    second value is the answer of the predicate: it is the answer of the
    proof only when the first value says that the wait held.
    """
    value: Any = None
    with anyio.move_on_after(timeout):
        while True:
            value = predicate()
            if inspect.isawaitable(value):
                value = await value
            if value:
                return True, value
            await anyio.sleep(interval)
    return False, value


async def wait_for_url(client: httpx.AsyncClient, url: str, timeout: float = 60.0,
                       interval: float = 1.0,
                       ok: Optional[Callable[[int], bool]] = None,
                       request_timeout: float = 10.0) -> bool:
    """Wait for an endpoint that answers with an acceptable status.

    This is the one readiness helper of the proofs: a harness that waits for
    an endpoint and a proof that waits for the same endpoint wait the same
    way. The status that is acceptable is a success by default.
    """

    def acceptable(status: int) -> bool:
        return ok(status) if ok is not None else status == 200

    async def reachable() -> bool:
        try:
            response = await client.get(url, timeout=request_timeout)
        except httpx.HTTPError:
            return False
        return acceptable(response.status_code)

    ready, _value = await wait_for(reachable, timeout=timeout, interval=interval)
    return ready
