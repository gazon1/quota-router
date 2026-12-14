"""The external commands of the proofs.

A command belongs to the run that started it: a run that waits too long
and a run that is cancelled both leave the machine without the child of
the command. The tests here prove it with a child that writes its own
process id down: a child that is still there can be found, and a child
that was killed and reaped cannot.
"""
import os
import sys

import anyio
import pytest

from bifrost_proofs import process

# The tests of this module are the tests of the event loop of AnyIO.
pytestmark = pytest.mark.anyio

# A child that writes its process id down and then waits for a long time.
SLEEPER = (
    "import os, sys, time\n"
    "open(sys.argv[1], 'w').write(str(os.getpid()))\n"
    "time.sleep(120)\n"
)


async def wait_for_the_pid_file(path, timeout: float = 10.0) -> int:
    """The process id of the child, once the child wrote it down."""
    with anyio.fail_after(timeout):
        while True:
            try:
                return int(path.read_text())
            except (OSError, ValueError):
                await anyio.sleep(0.05)
    raise AssertionError("the child did not write its process id down")


def is_alive(pid: int) -> bool:
    """Whether the process of the id is still there."""
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return False
    except PermissionError:
        return True
    return True


async def test_a_command_that_ends_gives_its_answer():
    result = await process.run([sys.executable, "-c", "print('the answer')"])
    assert result.ok is True
    assert result.stdout.strip() == "the answer"


async def test_a_command_that_fails_gives_its_exit_code():
    result = await process.run([sys.executable, "-c", "raise SystemExit(3)"])
    assert result.ok is False
    assert result.returncode == 3


async def test_the_arguments_of_a_command_are_not_a_string_of_a_shell():
    """The arguments of a command are arguments and not a script."""
    result = await process.run(
        [sys.executable, "-c", "import sys; print(sys.argv[1])", "a b; rm -rf /"])
    assert result.stdout.strip() == "a b; rm -rf /"


async def test_a_command_does_not_read_the_terminal_of_the_run():
    """A command of a proof never waits for the input of the operator.

    A child that reads the terminal of a run that did not put it in the
    foreground stops itself with SIGTTIN, and the proof waits for a
    command that will never answer. The input of a command is data, and a
    command that was given no data ends at the end of its input.
    """
    result = await process.run([sys.executable, "-c", "import sys; sys.stdout.write(sys.stdin.read())"])
    assert result.ok is True
    assert result.stdout == ""


async def test_a_command_that_runs_too_long_is_killed(tmp_path):
    """The command of the run that timed out does not walk away."""
    pid_file = tmp_path / "pid"
    with anyio.move_on_after(30):
        result = await process.run(
            [sys.executable, "-c", SLEEPER, str(pid_file)], timeout=0.5)
    assert result.returncode == 124
    assert "timed out" in result.stderr
    pid = await wait_for_the_pid_file(pid_file)
    assert not is_alive(pid)


async def test_a_cancelled_run_leaves_no_child_behind(tmp_path):
    """The command of a cancelled run dies with the run.

    The run is cancelled while it waits for the answer of the command: the
    command belongs to the run, so it is killed and reaped before the
    cancellation travels on.
    """
    pid_file = tmp_path / "pid"
    with anyio.move_on_after(1.0):
        await process.run([sys.executable, "-c", SLEEPER, str(pid_file)])
    pid = await wait_for_the_pid_file(pid_file)
    assert not is_alive(pid)


async def test_a_cancelled_run_keeps_its_failure(tmp_path):
    """The cleanup of the command does not hide the cancellation."""
    pid_file = tmp_path / "pid"
    with pytest.raises(TimeoutError):
        with anyio.fail_after(1.0):
            await process.run([sys.executable, "-c", SLEEPER, str(pid_file)])
    pid = await wait_for_the_pid_file(pid_file)
    assert not is_alive(pid)


async def test_a_failure_of_the_run_leaves_no_child_behind(tmp_path):
    """The child of the command dies with the run that failed.

    The run of the proof fails while it waits for the answer of the
    command: the command belongs to the run, so it is killed and reaped
    before the failure travels on.
    """
    pid_file = tmp_path / "pid"
    with pytest.raises(BaseExceptionGroup):
        async with anyio.create_task_group() as group:
            group.start_soon(process.run,
                             [sys.executable, "-c", SLEEPER, str(pid_file)])
            # The child is running before the run fails.
            await wait_for_the_pid_file(pid_file)
            raise RuntimeError("the run of the proof failed")
    pid = int(pid_file.read_text())
    assert not is_alive(pid)
