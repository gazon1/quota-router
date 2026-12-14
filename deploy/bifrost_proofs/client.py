"""The HTTP client of a proof run.

Every proof of the gateway is a client of HTTPX: the same transport, the
same decoding of the answers and the same handling of the failures. The
client of a run is created once and lives as long as the run, so the
connections of the run are pooled instead of opened again for every
request.

The timeouts are explicit: a proof waits for a state it can observe, and
a request that hangs is a failure of the proof and not a wait that never
ends.
"""
import httpx

# The timeouts of a request of a proof. The connect timeout is short: the
# endpoint of a proof is on the loopback of the host or in the network of
# the run. The read timeout is long: a stream of the gateway is long, and
# the deadline of a stream is the deadline of the proof, not of a read.
CONNECT_TIMEOUT = 10.0
READ_TIMEOUT = 120.0
WRITE_TIMEOUT = 30.0
POOL_TIMEOUT = 30.0


def timeouts(connect: float = CONNECT_TIMEOUT, read: float = READ_TIMEOUT,
             write: float = WRITE_TIMEOUT, pool: float = POOL_TIMEOUT) -> httpx.Timeout:
    """The timeouts of the requests of a proof."""
    return httpx.Timeout(connect=connect, read=read, write=write, pool=pool)


def client(**kwargs) -> httpx.AsyncClient:
    """The client of a proof run.

    The client pools the connections of the run and carries the explicit
    timeouts of the proofs. The caller owns the client and closes it.
    """
    # The proofs follow the redirects of a gateway: a proof that measures
    # a refusal must measure the refusal of the gateway and not the
    # redirect of a proxy in front of it.
    options = {"timeout": timeouts(), "follow_redirects": True}
    options.update(kwargs)
    return httpx.AsyncClient(**options)
