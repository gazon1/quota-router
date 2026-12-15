"""The helpers of the proof of the overlay.

The proof of the overlay reads the resolved Compose configuration and the
bindings Docker really made. A missing binding, a malformed port or a
runtime binding that does not match the configuration is a failure of the
proof and never a partial success.
"""
import os

import pytest

from conftest import load_module

# The tests of this module are the tests of the event loop of AnyIO.
pytestmark = pytest.mark.anyio

DEPLOY = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
OVERLAY = os.path.join(DEPLOY, "bifrost-rollout", "overlay-check.py")


@pytest.fixture(scope="module")
def overlay():
    return load_module("overlay_check", OVERLAY)


def test_every_normalized_service_port_is_read(overlay):
    document = {"services": {
        "one": {"ports": [{"host_ip": "127.0.0.1", "published": "8080", "target": 8080}]},
        "two": {"ports": [{"host_ip": "::1", "published": 9000, "target": 4000}]},
    }}
    ports = overlay.parse_published_ports(document)
    assert {"one", "two"} == {entry["service"] for entry in ports}
    assert ["127.0.0.1", "::1"] == [entry["host_ip"] for entry in ports]


@pytest.mark.parametrize("document", [
    {},
    {"services": {}},
    {"services": {"one": {"ports": [{"published": "8080", "target": 8080}]}}},
    {"services": {"one": {"ports": [{"host_ip": "127.0.0.1", "target": 8080}]}}},
    {"services": {"one": {"ports": [{"host_ip": "127.0.0.1", "published": "8080"}]}}},
    {"services": {"one": {"ports": "8080"}}},
])
def test_a_missing_binding_is_a_failure_and_not_a_partial_success(overlay, document):
    with pytest.raises(ValueError):
        overlay.parse_published_ports(document)


def test_a_dynamic_publication_is_a_failure_unless_the_caller_allows_it(overlay):
    document = {"services": {"one": {"ports": [{"host_ip": "127.0.0.1", "target": 8080}]}}}
    with pytest.raises(ValueError):
        overlay.parse_published_ports(document)
    ports = overlay.parse_published_ports(document, allow_dynamic=True)
    assert ports == [{"service": "one", "host_ip": "127.0.0.1", "published": "dynamic",
                      "target": 8080}]


def test_runtime_bindings_must_match_every_resolved_publication(overlay):
    expected = [
        {"service": "one", "host_ip": "127.0.0.1", "published": "dynamic", "target": 8080},
        {"service": "two", "host_ip": "::1", "published": "9000", "target": 4000},
    ]
    runtime = [
        {"service": "one", "target": 8080, "host_ip": "127.0.0.1", "host_port": "49100"},
        {"service": "two", "target": 4000, "host_ip": "::1", "host_port": "9000"},
    ]
    assert (True, []) == overlay.Proof.bindings_match(expected, runtime)
    missing = runtime[:1]
    assert not overlay.Proof.bindings_match(expected, missing)[0]
    extra = runtime + [{"service": "three", "target": 5000, "host_ip": "127.0.0.1",
                        "host_port": "49101"}]
    assert not overlay.Proof.bindings_match(expected, extra)[0]


@pytest.mark.parametrize("status,body,expected", [
    (0, b"", "no_answer"),
    (200, b"{}", "served"),
    (429, b"{}", "refused_by_the_provider"),
    (400, b'{"error":{"type":"rate_limit_error"}}', "refused_by_the_provider"),
    (400, b'{"error":{"message":"routing-plugin filtering"}}', "refused_by_the_routing_contract"),
    (400, b'{"error":{"message":"something else"}}', "unknown"),
    (400, b"not json", "unknown"),
])
def test_the_class_of_the_answer_of_the_baseline(overlay, status, body, expected):
    assert overlay.classify_baseline(status, body) == expected


async def test_the_overlay_times_out_waiting_for_a_provider_call(overlay):
    """A provider that never calls back is a timeout, not a stale state."""
    proof = object.__new__(overlay.Proof)

    async def stub_state():
        return {"calls": []}

    proof.stub_state = stub_state
    seen, calls = await proof.wait_for_provider_call(timeout=0.1)
    assert not seen
    assert calls == []


# ---------------------------------------------------------------------------
# #239: secret redaction of the Docker / registry diagnostic output.
# ---------------------------------------------------------------------------

def test_redact_removes_every_credential_format(overlay):
    cases = [
        ("query token", "GET /v2?token=tokQUERY123 HTTP/1.1", "tokQUERY123"),
        ("query sig", "?sig=sigSECRET456&x=1", "sigSECRET456"),
        ("signature param", "signature=sigSECRET789", "sigSECRET789"),
        ("double quoted password", 'password="pwQUOTED000"', "pwQUOTED000"),
        ("single quoted password", "password='pwSINGLE111'", "pwSINGLE111"),
        ("json password", '{"password": "jsonPW222", "other": 1}', "jsonPW222"),
        ("json token", '{"token": "jsonTOK333"}', "jsonTOK333"),
        ("bearer header", "Authorization: Bearer bearerTOK444", "bearerTOK444"),
        ("proxy basic header", "Proxy-Authorization: Basic dXNlcjpwYXNz", "dXNlcjpwYXNz"),
        ("url userinfo password",
         "https://urlUSER555:urlPASS666@example.invalid/v2/", "urlPASS666"),
    ]
    for label, text, secret in cases:
        redacted = overlay.Proof.redact(text)
        assert secret not in redacted, (label, redacted)
        assert "<redacted>" in redacted, (label, redacted)


def test_redact_keeps_the_diagnostic_context(overlay):
    text = (
        'docker compose up -d failed: Image ghcr.io/berriai/litellm:v1.110.0 '
        'pull access denied for the repository; manifest unknown; HTTP 403; '
        'registry answer https://ghcr.io/v2/berriai/litellm/manifests/sha256:abc'
        '?token=secrettok999 and Authorization: Bearer beartok888'
    )
    out = overlay.Proof.redact(text)
    for secret in ("secrettok999", "beartok888"):
        assert secret not in out, out
    for useful in ("ghcr.io", "berriai/litellm", "v1.110.0", "pull access denied",
                   "manifest unknown", "403"):
        assert useful in out, (useful, out)


# ---------------------------------------------------------------------------
# #239: stdout and stderr are both kept; process.Result.output prefers stdout
# and would hide a registry failure written to stderr.
# ---------------------------------------------------------------------------

def test_combined_output_keeps_stderr_when_stdout_is_nonempty(overlay):
    result = overlay.process.Result(
        returncode=1,
        stdout="Image ghcr.io/berriai/litellm:v1.110.0 Pulling\ncompose normal output\n",
        stderr=("Error response from daemon: pull access denied for "
                "ghcr.io/berriai/litellm; manifest unknown"),
    )
    merged = overlay.combined_output(result)
    assert "compose normal output" in merged
    assert "pull access denied" in merged
    assert "manifest unknown" in merged
    assert "---- stderr ----" in merged

    assert overlay.combined_output(
        overlay.process.Result(1, "", "only stderr")).strip() == "only stderr"
    assert overlay.combined_output(
        overlay.process.Result(1, "only stdout", "")).strip() == "only stdout"
    assert overlay.combined_output(
        overlay.process.Result(0, "", "")).strip() == ""
    # Identical streams are not duplicated.
    same = overlay.process.Result(1, "same line", "same line")
    assert overlay.combined_output(same).count("same line") == 1


# ---------------------------------------------------------------------------
# #239: start_project retry / recovery / persistent failure / diagnostics /
# cancellation. No real Docker, no real sleep.
# ---------------------------------------------------------------------------

def _bare_proof(overlay):
    """A Proof without __init__ (no tempdir / http client), as the existing
    overlay tests build it; start_project only needs the methods the test sets."""
    return object.__new__(overlay.Proof)


def _failed_up(overlay, stdout, stderr):
    return overlay.process.Result(returncode=1, stdout=stdout, stderr=stderr)


def _ok_up(overlay):
    return overlay.process.Result(returncode=0, stdout="started", stderr="")


async def test_start_project_succeeds_on_the_first_attempt(overlay, monkeypatch):
    proof = _bare_proof(overlay)
    up_calls, dump_calls, sleeps = [], [], []

    async def fake_sleep(seconds):
        sleeps.append(seconds)

    async def fake_compose_run(*args, **kwargs):
        up_calls.append((args, kwargs))
        return _ok_up(overlay)

    async def fake_dump():
        dump_calls.append(1)

    monkeypatch.setattr(overlay.anyio, "sleep", fake_sleep)
    proof.compose_run = fake_compose_run
    proof.dump_pull_diagnostics = fake_dump

    await proof.start_project()

    assert len(up_calls) == 1
    assert up_calls[0][0] == ("up", "-d")
    assert up_calls[0][1].get("check") is False
    assert up_calls[0][1].get("timeout") == 900.0
    assert dump_calls == []
    assert sleeps == []


async def test_start_project_retries_twice_then_succeeds(overlay, monkeypatch):
    proof = _bare_proof(overlay)
    up_calls, dump_calls, sleeps = [], [], []

    async def fake_sleep(seconds):
        sleeps.append(seconds)

    async def fake_compose_run(*args, **kwargs):
        up_calls.append(1)
        if len(up_calls) < 3:
            return _failed_up(overlay, "Pulling image\n", "transient registry error")
        return _ok_up(overlay)

    async def fake_dump():
        dump_calls.append(1)

    monkeypatch.setattr(overlay.anyio, "sleep", fake_sleep)
    proof.compose_run = fake_compose_run
    proof.dump_pull_diagnostics = fake_dump

    await proof.start_project()

    assert len(up_calls) == 3
    assert dump_calls == []
    assert sleeps == [10, 20]


async def test_start_project_persistent_failure_raises_with_redacted_cause(
        overlay, monkeypatch, capsys):
    proof = _bare_proof(overlay)
    up_calls, dump_calls, sleeps = [], [], []
    bearer_secret = "PERSISTBEARER999"
    pw_secret = "urlPWPERSIST777"

    async def fake_sleep(seconds):
        sleeps.append(seconds)

    async def fake_compose_run(*args, **kwargs):
        up_calls.append(1)
        # stdout is non-empty Compose progress; the registry cause and secrets
        # are in stderr. Losing stderr would lose the root cause.
        return _failed_up(
            overlay,
            "Image ghcr.io/berriai/litellm:v1.110.0 Pulling\n",
            ("Error response from daemon: pull access denied for "
             "ghcr.io/berriai/litellm; manifest unknown; "
             "Authorization: Bearer " + bearer_secret +
             "; registry: https://u:" + pw_secret + "@ghcr.io/v2/"),
        )

    async def fake_dump():
        dump_calls.append(1)

    monkeypatch.setattr(overlay.anyio, "sleep", fake_sleep)
    proof.compose_run = fake_compose_run
    proof.dump_pull_diagnostics = fake_dump

    with pytest.raises(RuntimeError) as excinfo:
        await proof.start_project()

    assert len(up_calls) == 3
    assert dump_calls == [1]
    assert sleeps == [10, 20]

    err = str(excinfo.value)
    logged = capsys.readouterr().out + capsys.readouterr().err
    assert bearer_secret not in err
    assert bearer_secret not in logged
    assert pw_secret not in err
    assert pw_secret not in logged
    # The stderr registry root cause survives, despite a non-empty stdout.
    assert "pull access denied" in (err + logged)
    assert "manifest unknown" in (err + logged)
    assert "---- stderr ----" in logged


async def test_a_diagnostic_command_error_does_not_mask_the_compose_failure(
        overlay, monkeypatch, capsys):
    proof = _bare_proof(overlay)
    # The real dump_pull_diagnostics builds a compose argv for `config --images`;
    # compose() only needs the project and override path to build that list.
    proof.project = "overlay-unit-test"
    proof.override = "/tmp/overlay-unit-test-override.yaml"
    up_calls, sleeps = [], []
    diag_secret = "diagnostic secret BOOM"

    async def fake_sleep(seconds):
        sleeps.append(seconds)

    async def fake_compose_run(*args, **kwargs):
        up_calls.append(1)
        return _failed_up(overlay, "Pulling\n", "pull access denied; manifest unknown")

    async def raising_run(*args, **kwargs):
        raise RuntimeError(diag_secret)

    monkeypatch.setattr(overlay.anyio, "sleep", fake_sleep)
    monkeypatch.setattr(overlay.process, "run", raising_run)
    proof.compose_run = fake_compose_run
    # proof.dump_pull_diagnostics is the real best-effort method.

    with pytest.raises(RuntimeError) as excinfo:
        await proof.start_project()

    # Exactly three up attempts; diagnostics ran (and failed) but the compose
    # failure is what propagated.
    assert len(up_calls) == 3
    message = str(excinfo.value)
    assert "up -d failed" in message
    assert "pull access denied" in message
    # The diagnostic exception's own message is never printed or raised.
    captured = capsys.readouterr()
    logged = captured.out + captured.err
    assert diag_secret not in message
    assert diag_secret not in logged
    assert "diagnostic disk failed" in logged or "skipped" in logged


async def test_start_project_cancellation_is_not_retried_or_swallowed(
        overlay, monkeypatch):
    proof = _bare_proof(overlay)
    up_calls, dump_calls, sleeps = [], [], []
    cancelled = overlay.anyio.get_cancelled_exc_class()

    async def fake_sleep(seconds):
        sleeps.append(seconds)

    async def fake_compose_run(*args, **kwargs):
        up_calls.append(1)
        raise cancelled()

    async def fake_dump():
        dump_calls.append(1)

    monkeypatch.setattr(overlay.anyio, "sleep", fake_sleep)
    proof.compose_run = fake_compose_run
    proof.dump_pull_diagnostics = fake_dump

    with pytest.raises(cancelled):
        await proof.start_project()

    # A cancellation interrupts immediately: no retry, no sleep, no diagnostics.
    assert len(up_calls) == 1
    assert sleeps == []
    assert dump_calls == []


# ---------------------------------------------------------------------------
# #239 (P1): the redaction of a compound name of a credential. A name of a
# credential is not a word of the dictionary of the redaction: it is the
# whole name of the variable, of the field or of the parameter.
# ---------------------------------------------------------------------------

@pytest.mark.parametrize("text,secret", [
    ("COMMANDCODE_API_KEY=secret-value", "secret-value"),
    ("MINIMAX_TOKEN_PLAN_KEY=secret-value", "secret-value"),
    ("GH_TOKEN=secret-value", "secret-value"),
    ("GITHUB_TOKEN=secret-value", "secret-value"),
    ("AWS_ACCESS_KEY_ID=secret-value", "secret-value"),
    ("AWS_SECRET_ACCESS_KEY=secret-value", "secret-value"),
    ("LITELLM_MASTER_KEY=secret-value", "secret-value"),
    ("BIFROST_VIRTUAL_KEY=secret-value", "secret-value"),
    ("QUOTA_ROUTER_AUTH__TOKEN=secret-value", "secret-value"),
    ("GOOGLE_APPLICATION_CREDENTIALS=secret-value", "secret-value"),
    ("MYTOKEN=secret-value", "secret-value"),
    ("ACCESS_TOKEN=secret-value", "secret-value"),
    ("REFRESH_TOKEN=secret-value", "secret-value"),
    ("ID_TOKEN=secret-value", "secret-value"),
    ("CLIENT_SECRET=secret-value", "secret-value"),
    ("AWS_SESSION_TOKEN=secret-value", "secret-value"),
    ("api_key=secret-value", "secret-value"),
    ("client-secret=secret-value", "secret-value"),
    ('{"COMMANDCODE_API_KEY": "secret-value"}', "secret-value"),
    ("COMMANDCODE_API_KEY: secret-value", "secret-value"),
    ("X-Amz-Signature=secret-value", "secret-value"),
    ("X-Amz-Credential=secret-value", "secret-value"),
    ("X-Amz-Security-Token=secret-value", "secret-value"),
    ("https://ghcr.io/v2/berriai/litellm?token=secret-value", "secret-value"),
])
def test_redact_removes_the_credential_of_a_compound_name(overlay, text, secret):
    redacted = overlay.Proof.redact(text)
    assert secret not in redacted, redacted
    assert "<redacted>" in redacted, redacted


def test_redact_keeps_the_context_of_a_compound_name(overlay):
    text = ("Error response from daemon: pull access denied for "
            "ghcr.io/berriai/litellm:v1.110.0; manifest unknown; HTTP 403; "
            "COMMANDCODE_API_KEY=secret-value")
    out = overlay.Proof.redact(text)
    assert "secret-value" not in out, out
    for useful in ("ghcr.io", "berriai/litellm", "v1.110.0", "pull access denied",
                   "manifest unknown", "403", "COMMANDCODE_API_KEY"):
        assert useful in out, (useful, out)


def test_redact_does_not_touch_a_field_that_is_not_a_credential(overlay):
    text = ('{"model": "MiniMax-M2.7", "deployment": "openai/MiniMax-M2.7", '
            '"other": 1}')
    assert overlay.Proof.redact(text) == text


def test_redact_keeps_the_shape_of_the_tokens_it_recognizes(overlay):
    assert "AKIAIOSFODNN7EXAMPLE" not in overlay.Proof.redact(
        "the access key id AKIAIOSFODNN7EXAMPLE was refused")
    assert "ghp_0123456789abcdefghij" not in overlay.Proof.redact(
        "the token ghp_0123456789abcdefghij was refused")


def test_the_detail_of_a_check_does_not_publish_a_credential(overlay, capsys):
    proof = _bare_proof(overlay)
    proof.checks = []
    proof.check("a check", False, "COMMANDCODE_API_KEY=secret-value")
    captured = capsys.readouterr()
    assert "secret-value" not in (captured.out + captured.err)
    assert "secret-value" not in proof.checks[0]["detail"]


def test_the_failure_of_the_proof_does_not_publish_a_credential(overlay):
    """The text of an error is redacted where the proof reports it."""
    proof = _bare_proof(overlay)
    error = RuntimeError("docker compose config failed: COMMANDCODE_API_KEY=secret-value")
    detail = overlay.Proof.redact(str(error))
    assert "secret-value" not in detail
    assert "COMMANDCODE_API_KEY" in detail


# ---------------------------------------------------------------------------
# #239 (P2): the start of the project has one budget. A failure that is not
# transient does not spend the time of the run three times over.
# ---------------------------------------------------------------------------


class _Clock:
    """The clock of the test: the attempts of the pull spend their timeout."""

    def __init__(self, start: float = 1000.0):
        self.now = start

    def monotonic(self) -> float:
        return self.now

    def spend(self, seconds: float) -> None:
        self.now += seconds


def _start_with_a_clock(overlay, monkeypatch, clock, up_calls, sleeps, dump_calls):
    """The proof of a start whose attempts fail and whose clock is driven."""

    async def fake_sleep(seconds):
        sleeps.append(seconds)
        clock.spend(seconds)

    async def fake_compose_run(*args, **kwargs):
        up_calls.append(kwargs)
        clock.spend(kwargs.get("timeout") or 0.0)
        return _failed_up(overlay, "Pulling\n", "pull access denied; manifest unknown")

    async def fake_dump():
        dump_calls.append(1)

    monkeypatch.setattr(overlay.anyio, "sleep", fake_sleep)
    monkeypatch.setattr(overlay.time, "monotonic", clock.monotonic)
    return fake_compose_run, fake_dump


async def test_the_budget_of_the_start_of_the_project_is_thirty_minutes(overlay):
    assert overlay.START_BUDGET == 30 * 60
    assert overlay.ATTEMPT_TIMEOUT <= overlay.START_BUDGET
    assert overlay.MIN_ATTEMPT_BUDGET < overlay.START_BUDGET


async def test_start_project_stops_when_the_budget_is_spent(overlay, monkeypatch):
    proof = _bare_proof(overlay)
    clock = _Clock()
    up_calls, sleeps, dump_calls = [], [], []
    fake_compose_run, fake_dump = _start_with_a_clock(
        overlay, monkeypatch, clock, up_calls, sleeps, dump_calls)
    proof.compose_run = fake_compose_run
    proof.dump_pull_diagnostics = fake_dump

    with pytest.raises(RuntimeError):
        await proof.start_project()

    # The budget is spent: a third attempt is not started, the diagnostics
    # run anyway and the proof fails.
    assert len(up_calls) == 2
    assert dump_calls == [1]
    assert sleeps == [10]


async def test_every_attempt_is_bounded_by_the_time_that_is_left(overlay, monkeypatch):
    proof = _bare_proof(overlay)
    clock = _Clock()
    up_calls, sleeps, dump_calls = [], [], []
    fake_compose_run, fake_dump = _start_with_a_clock(
        overlay, monkeypatch, clock, up_calls, sleeps, dump_calls)
    proof.compose_run = fake_compose_run
    proof.dump_pull_diagnostics = fake_dump

    with pytest.raises(RuntimeError):
        await proof.start_project()

    # The first attempt may spend the whole timeout of an attempt, the
    # second one only the time that is left of the budget.
    assert up_calls[0]["timeout"] == overlay.ATTEMPT_TIMEOUT
    assert up_calls[1]["timeout"] < overlay.ATTEMPT_TIMEOUT
    assert up_calls[1]["timeout"] > 0


async def test_the_delay_of_the_next_attempt_does_not_pass_the_deadline(
        overlay, monkeypatch):
    proof = _bare_proof(overlay)
    monkeypatch.setattr(overlay, "START_BUDGET", 100.0)
    clock = _Clock()
    up_calls, sleeps, dump_calls = [], [], []

    async def fake_sleep(seconds):
        sleeps.append(seconds)
        clock.spend(seconds)

    async def fake_compose_run(*args, **kwargs):
        up_calls.append(kwargs)
        # The attempt leaves five seconds of the budget.
        clock.spend(95.0)
        return _failed_up(overlay, "Pulling\n", "pull access denied")

    async def fake_dump():
        dump_calls.append(1)

    monkeypatch.setattr(overlay.anyio, "sleep", fake_sleep)
    monkeypatch.setattr(overlay.time, "monotonic", clock.monotonic)
    proof.compose_run = fake_compose_run
    proof.dump_pull_diagnostics = fake_dump

    with pytest.raises(RuntimeError):
        await proof.start_project()

    # The delay is cut to the time that is left, and the attempt that could
    # not be given a minute is not started.
    assert sleeps == [5]
    assert len(up_calls) == 1
    assert dump_calls == [1]


async def test_an_attempt_without_a_budget_is_not_started(overlay, monkeypatch):
    proof = _bare_proof(overlay)
    monkeypatch.setattr(overlay, "START_BUDGET", 30.0)
    clock = _Clock()
    up_calls, sleeps, dump_calls = [], [], []
    fake_compose_run, fake_dump = _start_with_a_clock(
        overlay, monkeypatch, clock, up_calls, sleeps, dump_calls)
    proof.compose_run = fake_compose_run
    proof.dump_pull_diagnostics = fake_dump

    with pytest.raises(RuntimeError):
        await proof.start_project()

    # The budget is shorter than the least time an attempt is given: the
    # pull is not attempted at all, and the diagnostics still run.
    assert up_calls == []
    assert dump_calls == [1]


@pytest.mark.parametrize("name", [
    "COMMANDCODE_API_KEY", "MINIMAX_TOKEN_PLAN_KEY", "GH_TOKEN",
    "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "LITELLM_MASTER_KEY",
    "BIFROST_VIRTUAL_KEY", "QUOTA_ROUTER_AUTH__TOKEN", "X-Amz-Signature",
    "X-Amz-Security-Token", "GOOGLE_APPLICATION_CREDENTIALS", "MYTOKEN",
    "token", "sig", "password", "apikey",
])
def test_a_compound_name_of_a_credential_is_a_credential_name(overlay, name):
    assert overlay.is_credential_name(name)


@pytest.mark.parametrize("name", [
    "model", "deployment", "other", "author", "path", "design",
    "manifest", "registry",
])
def test_an_ordinary_name_is_not_a_credential_name(overlay, name):
    assert not overlay.is_credential_name(name)


def test_a_name_that_ends_with_a_credential_word_is_a_credential_name(overlay):
    # The rule is generous on purpose: a name that ends with a credential
    # word names a credential, so a secret is never published by a name
    # that was spelled as one word.
    assert overlay.is_credential_name("monkey")
    assert overlay.is_credential_name("MYKEY")
