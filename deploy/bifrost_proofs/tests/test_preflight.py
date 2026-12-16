
"""The preflight of the contract of the reports of the proofs.

The preflight builds the report of every proof with the checks of the
proof itself and compares it with the committed fixture. The fixture is
never the source of the checks of the report, so the comparison is a real
one: a producer that lost a check fails the preflight instead of passing
it, and the failure is found before the first image is built.
"""
import io
import contextlib
import os

import pytest

from conftest import load_module

DEPLOY = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
SPIKE = os.path.join(DEPLOY, "bifrost-spike")

PRODUCERS = (
    ("preflight_conformance", os.path.join(DEPLOY, "bifrost-conformance", "conformance.py")),
    ("preflight_managed_path", os.path.join(DEPLOY, "bifrost-e2e", "managed-path.py")),
)


@pytest.fixture(scope="module")
def preflight():
    return load_module("preflight_of_the_proofs", os.path.join(SPIKE, "preflight.py"))


def run_preflight(preflight):
    """The verdict of the preflight and the problems it found."""
    errors = io.StringIO()
    with contextlib.redirect_stdout(io.StringIO()):
        with contextlib.redirect_stderr(errors):
            code = preflight.main()
    return code, errors.getvalue()


@pytest.mark.parametrize("name, path", PRODUCERS)
def test_a_producer_that_lost_a_check_fails_the_preflight(preflight, name, path):
    # The check is removed from the set of the checks of the producer
    # itself: the report of the proof is built with that set, and the
    # fixture holds a check the proof does not know.
    module = preflight.load_module(name, path)
    original = module.expected_checks
    lost = original()[-1]
    module.expected_checks = lambda: original()[:-1]
    try:
        code, errors = run_preflight(preflight)
    finally:
        module.expected_checks = original
    assert code == 1
    assert lost in errors


@pytest.mark.parametrize("name, path", PRODUCERS)
def test_a_producer_that_lost_an_emission_fails_the_preflight(preflight, name, path, tmp_path):
    # The check is removed from the source of the producer: the producer
    # still declares it, and the preflight reads the declaration against
    # the source of the producer.
    module = preflight.load_module(name, path)
    with open(path, encoding="utf-8") as handle:
        source = handle.read()
    patched, lost = without_one_emission(source, set(module.expected_checks()))
    copy = tmp_path / ("patched-%s.py" % name)
    copy.write_text(patched, encoding="utf-8")
    patched_module = load_module("patched_%s" % name, str(copy))
    for attribute in ("SPIKE", "DEPLOY", "REPO", "BENCH", "CONFIG", "STUB", "HOOK_CLIENT"):
        if hasattr(module, attribute):
            setattr(patched_module, attribute, getattr(module, attribute))
    preflight.MODULES[name] = patched_module
    try:
        code, errors = run_preflight(preflight)
    finally:
        preflight.MODULES[name] = module
    assert code == 1
    assert lost in errors


def without_one_emission(source, declared):
    """The source of a producer without the emission of one of its checks."""
    lines = source.splitlines(keepends=True)
    for index, line in enumerate(lines):
        stripped = line.strip()
        if not stripped.startswith("self.check(") or not stripped.endswith(")"):
            continue
        if stripped.count("(") != stripped.count(")"):
            continue
        name = stripped[len("self.check("):].split("\"")[1]
        if name not in declared:
            continue
        return "".join(lines[:index] + lines[index + 1:]), name
    raise AssertionError("the producer emits no check of its contract")
