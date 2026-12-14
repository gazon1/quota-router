"""The fixtures of the tests of the proofs of the gateway.

The tests of the double and of the cancellation run against a real server
on a real TCP port: a test that answers in the process of the test proves
the routing of a request, and not the disconnect of a caller that goes
away. The server is a Uvicorn server of a Litestar application, and it
lives in the task group of the fixture, so a test can stop it while a
stream is open - the shutdown of the gateway is a fact of the proof, and
not a detail of the fixture.

The socket of the server is created once and handed to Uvicorn as it is:
a port that is looked for and closed before the server binds it is a port
that another process can take in between.
"""
import importlib.util
import os
import sys
import socket
from typing import Any

import anyio
import httpx
import pytest
import uvicorn
from httpx_sse import aconnect_sse

from bifrost_proofs.waiting import wait_for

DEPLOY = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
SPIKE = os.path.join(DEPLOY, "bifrost-spike")
BENCH = os.path.join(DEPLOY, "bifrost-bench")


def load_module(name: str, path: str):
    """The module of a script of the repository, loaded by its path.

    The module is registered in the modules of the process: the handlers of
    Litestar are inspected in the module they are defined in.
    """
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    sys.modules[name] = module
    spec.loader.exec_module(module)
    return module


async def read_stream(client: httpx.AsyncClient, url: str, body: dict) -> list:
    """Read the stream of the double until it is over.

    The events of the answer are the ones of the stream of the provider,
    and the end of the stream is the end of the answer.
    """
    events = []
    async with aconnect_sse(client, "POST", url, json=body) as source:
        assert source.response.status_code == 200
        async for event in source.aiter_sse():
            data = str(event.data or "").strip()
            if data and data != "[DONE]":
                events.append(data)
    return events


async def wait_for_state(client: httpx.AsyncClient, server, predicate, timeout: float = 15.0):
    """Wait for a state of the double that the predicate accepts.

    The wait is bounded and it is never a success that the predicate did
    not accept: a state that is read too late is not the state of the
    proof.
    """
    async def current():
        response = await client.get(server.url + "/state")
        state = response.json()
        return state if predicate(state) else {}

    return await wait_for(current, timeout=timeout, interval=0.05)


class Server:
    """A Uvicorn server on a real port of the loopback.

    The server runs in the task group of the fixture: it starts when the
    fixture starts it and it ends when the fixture stops it, and a test
    that stops it stops it for good.
    """

    def __init__(self, app: Any) -> None:
        self._socket = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        self._socket.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        self._socket.bind(("127.0.0.1", 0))
        self.port = int(self._socket.getsockname()[1])
        self.config = uvicorn.Config(app, log_level="warning", lifespan="off")
        self.server = uvicorn.Server(self.config)
        self._started = anyio.Event()
        self._finished = anyio.Event()

    @property
    def url(self) -> str:
        return "http://127.0.0.1:%d" % self.port

    @property
    def finished(self) -> bool:
        """Whether the task of the server ended."""
        return self._finished.is_set()

    @property
    def socket_closed(self) -> bool:
        """Whether the socket of the test is closed."""
        return self._socket.fileno() == -1

    def listens_on_the_socket_of_the_fixture(self) -> bool:
        """Whether the server listens on the socket the fixture bound.

        The socket of the fixture is bound to the port of the test and is
        handed to Uvicorn as it is: a server that binds the port a second
        time is a server that serves another port than the one the test
        reads, and the race between the two is the race of the test.
        """
        if self._socket.fileno() < 0:
            return False
        for server in self.server.servers or []:
            for sock in getattr(server, "sockets", ()):
                if sock.fileno() == self._socket.fileno():
                    return True
        return False

    async def serve(self) -> None:
        """The server of the test, in the task group of the fixture."""
        if not self.config.loaded:
            self.config.load()
        # The lifespan of the server belongs to the server: the startup of
        # Uvicorn expects it to be there before it starts listening.
        self.server.lifespan = self.config.lifespan_class(self.config)
        try:
            await self.server.startup(sockets=[self._socket])
            self._started.set()
            await self.server.main_loop()
        finally:
            if self.server.started:
                await self.server.shutdown(sockets=[self._socket])
            self._finished.set()

    async def wait_ready(self, timeout: float = 20.0) -> None:
        """Wait for the server to be ready to answer."""
        with anyio.fail_after(timeout):
            await self._started.wait()

    async def stop(self, force: bool = False, timeout: float = 20.0) -> None:
        """Stop the server and wait for its task to end.

        The shutdown of Uvicorn is asked for and not forced on the first
        try: a server that waits for its connections is a server that ends
        on its own. A server that does not end is forced.
        """
        if force:
            self.server.force_exit = True
        self.server.should_exit = True
        with anyio.move_on_after(timeout):
            await self._finished.wait()
        if not self._finished.is_set():
            self.server.force_exit = True
            with anyio.move_on_after(5):
                await self._finished.wait()
        if not self._finished.is_set():
            raise RuntimeError("the server of the test did not stop")


@pytest.fixture(scope="session")
def stub_module():
    """The double of the proofs, loaded from the file of the tree."""
    return load_module("bifrost_stub", os.path.join(SPIKE, "stub.py"))


@pytest.fixture(scope="session")
def cancel_client():
    """The client of the cancellation, loaded from the file of the tree."""
    return load_module("cancel_client", os.path.join(BENCH, "cancel_client.py"))


@pytest.fixture
def stub_app(stub_module):
    """The application of one run of the double, with its own state."""
    return stub_module.create_app()


@pytest.fixture
def stub(stub_app):
    """The state of the double of one run."""
    return stub_app.state.stub


@pytest.fixture
async def stub_server(stub_app):
    """The double of the proofs on a real port of the loopback."""
    server = Server(stub_app)
    async with anyio.create_task_group() as group:
        group.start_soon(server.serve)
        await server.wait_ready()
        try:
            yield server
        finally:
            await server.stop(force=True)


@pytest.fixture
async def client():
    """The HTTP client of a test."""
    async with httpx.AsyncClient(timeout=httpx.Timeout(connect=5.0, read=30.0,
                                                      write=30.0, pool=30.0)) as http:
        yield http


@pytest.fixture
def anyio_backend() -> str:
    return "asyncio"
