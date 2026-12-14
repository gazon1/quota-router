"""The fixtures of the tests of the proofs of the gateway.

The tests of the double and of the cancellation run against a real server
on a real TCP port: a test that answers in the process of the test proves
the routing of a request, and not the disconnect of a caller that goes
away. The server is a Uvicorn server of a Litestar application, and it
lives in a thread of its own so that a test can stop it while a stream is
open - the shutdown of the gateway is a fact of the proof, and not a
detail of the fixture.
"""
import importlib.util
import os
import sys
import socket
import threading
import time
from typing import Any, Dict

import httpx
import pytest
import uvicorn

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


def free_port() -> int:
    """A port of the loopback that nothing listens on."""
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return int(sock.getsockname()[1])


class Server:
    """A Uvicorn server on a real port of the loopback."""

    def __init__(self, app: Any, port: int = 0) -> None:
        self.port = port or free_port()
        self.config = uvicorn.Config(app, host="127.0.0.1", port=self.port,
                                     log_level="warning", lifespan="off")
        self.server = uvicorn.Server(self.config)
        self.thread = threading.Thread(target=self.server.run, daemon=True,
                                       name="proof-server-%d" % self.port)

    @property
    def url(self) -> str:
        return "http://127.0.0.1:%d" % self.port

    def start(self, timeout: float = 20.0) -> "Server":
        self.thread.start()
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            if self.server.started:
                return self
            if not self.thread.is_alive():
                raise RuntimeError("the server of the test did not start")
            time.sleep(0.01)
        raise RuntimeError("the server of the test did not start in %ss" % timeout)

    def stop(self, timeout: float = 20.0, force: bool = False) -> None:
        """Stop the server and wait for it to be gone."""
        if force:
            self.server.force_exit = True
        else:
            self.server.should_exit = True
        self.thread.join(timeout)
        if self.thread.is_alive():
            self.server.force_exit = True
            self.thread.join(5)
        if self.thread.is_alive():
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
def stub_server(stub_app):
    """The double of the proofs on a real port of the loopback."""
    server = Server(stub_app).start()
    try:
        yield server
    finally:
        server.stop()


@pytest.fixture
async def client():
    """The HTTP client of a test."""
    async with httpx.AsyncClient(timeout=httpx.Timeout(connect=5.0, read=30.0,
                                                      write=30.0, pool=30.0)) as http:
        yield http


@pytest.fixture
def anyio_backend() -> str:
    return "asyncio"
