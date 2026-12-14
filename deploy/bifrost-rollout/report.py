#!/usr/bin/env python3
"""The report of the canary and the rollback demonstration (issue #182).

The measurements come from the environment: the demonstration script exports
what it saw. The report stores the statuses, the counts and the digests, and
nothing else: no prompt, no provider answer, no credential.

The report is the verdict of the demonstration: every condition of the gate
is checked, and a condition that does not hold fails the report and the run.
A report that only records what happened proves nothing.
"""

import hashlib
import json
import os
import re
import sys
import time


def number(name):
    try:
        return int(os.environ.get(name) or 0)
    except ValueError:
        return 0


def document_of(name):
    try:
        return json.loads(os.environ.get(name) or "{}")
    except ValueError:
        return {}


def names_of(name):
    """Read a list of names from the environment.

    The demonstration exports the state of the volume of the gateway as the
    names of its files, one per line. A state that cannot be read is an empty
    list, and an empty list is not evidence of anything.
    """
    raw = os.environ.get(name) or ""
    return [line.strip() for line in raw.splitlines() if line.strip()]


def sanitize(value):
    return re.sub(r"[^A-Za-z0-9_-]", "_", value)[:64]


def record_identity_ok(record):
    """Check that a record name carries the identity of its payload.

    The gateway verifies this hash during recovery. A canary record with the
    right bytes under a foreign name proves only that a file survived, not
    that the outbox can recover it.
    """
    if not isinstance(record, dict):
        return False
    name = record.get("name")
    request_id = record.get("request_id")
    attempt = record.get("attempt")
    digest = record.get("sha256")
    if not isinstance(name, str) or not isinstance(request_id, str) or not request_id:
        return False
    if isinstance(attempt, bool) or not isinstance(attempt, int) or attempt <= 0:
        return False
    if not isinstance(digest, str) or len(digest) != 64:
        return False
    try:
        int(digest, 16)
    except ValueError:
        return False
    hash_value = hashlib.sha256(request_id.encode()).hexdigest()[:8]
    action = name.split("-", 1)[0]
    if action not in ("event", "resv"):
        return False
    return name == f"{action}-{sanitize(request_id)}-{attempt}-{hash_value}.json"


# The outcomes of a managed request that prove the request was dispatched and
# the provider answered it: the request was served, or the provider refused
# it in a way the deployment knows. Every other outcome is a NO-GO: an
# unknown answer is not evidence of a working path.
ALLOWED_MANAGED_OUTCOMES = ("served", "refused_by_the_provider")

# The outcomes of the baseline of the rollback that the deployment knows:
# the request was served, the provider refused it in the way the deployment
# knows, or the baseline refused it by its own routing contract (the alias
# slice plugin of issue #146 lets a request through only with a published
# decision whose deployment names a deployment of LiteLLM). A proxy error - an
# unknown model, a rejected key, a server error of the proxy - is a fault of
# the deployment, not a refusal, and it fails the demonstration.
ALLOWED_BASELINE_OUTCOMES = (
    "served",
    "refused_by_the_provider",
    "refused_by_the_routing_contract",
)

# The state of the spool is written by the background cycle of the spool. A
# state file that is older than this is the state of a gateway that stopped
# reporting, and it is not the state of the spool: a backlog that appeared
# after the last write would be invisible.
MAX_SPOOL_AGE_SECONDS = 120

# The name of the state file of the spool on the volume of the gateway. It is
# the state of the spool, not a record of the usage events.
statusName = "status.json"


def spool_is_fresh(spool, now=None):
    """Tell whether the state of the spool was written recently.

    The state carries the moment of its write in seconds, so the report and
    the health check of the container read the same fact. A state without the
    moment is not a state: it cannot be told apart from the state of an
    earlier moment, and a broken state is not a fresh one either.
    """
    updated = spool.get("updated_at_unix")
    if isinstance(updated, bool) or not isinstance(updated, (int, float)) or updated <= 0:
        return False
    moment = time.time() if now is None else now
    age = moment - updated
    # A clock that is a little ahead of the gateway is not a stale state.
    return -60 <= age <= MAX_SPOOL_AGE_SECONDS


def litellm_served(status):
    """Tell whether the baseline answered the request of the alias.

    A successful answer proves the baseline works. A rate limit is the
    documented refusal of the provider of the free tier, so it proves the
    proxy works too. Every other answer - an authentication error, an
    unknown model, a server error of the proxy - is a fault of the
    deployment, not a refusal of the provider.
    """
    return (200 <= status < 300) or status == 429


def main():
    report = os.environ["CANARY_REPORT"]
    spool = document_of("CANARY_SPOOL")
    usage = document_of("CANARY_USAGE_FOR_DECISION")
    outcome = os.environ.get("CANARY_OUTCOME", "")
    unauthenticated = number("CANARY_UNAUTHENTICATED")
    managed = number("CANARY_MANAGED")
    gateway_after = number("CANARY_GATEWAY_AFTER")
    litellm_after = number("CANARY_LITELLM_AFTER")
    litellm_request = number("CANARY_LITELLM_REQUEST")
    litellm_outcome = os.environ.get("CANARY_LITELLM_OUTCOME", "")
    controller_after = number("CANARY_CONTROLLER_AFTER")
    volume_files = number("CANARY_VOLUME_FILES")
    probe = number("CANARY_VOLUME_PROBE")
    probe_after = number("CANARY_VOLUME_PROBE_AFTER")
    volume_before = names_of("CANARY_VOLUME_BEFORE")
    volume_after = names_of("CANARY_VOLUME_AFTER")
    records_before = names_of("CANARY_VOLUME_RECORDS_BEFORE")
    records_after = names_of("CANARY_VOLUME_RECORDS_AFTER")
    record_before = document_of("CANARY_OUTBOX_RECORD_BEFORE")
    record_after = document_of("CANARY_OUTBOX_RECORD_AFTER")
    record_name = os.environ.get("CANARY_OUTBOX_RECORD_NAME", "")
    record_created = number("CANARY_OUTBOX_RECORD_CREATED")
    recovered = number("CANARY_OUTBOX_RECOVERED")
    recovered_spool = document_of("CANARY_RECOVERED_SPOOL")
    recovered_usage = document_of("CANARY_RECOVERED_USAGE_FOR_DECISION")
    spool_marker = number("CANARY_SPOOL_MARKER")
    gateway_health = os.environ.get("CANARY_GATEWAY_HEALTH", "")

    conditions = {
        # The inference endpoint is closed to a caller without the virtual
        # key. A refusal of the gateway and a refusal of the provider look
        # alike from the outside, so the status is the witness.
        "the inference endpoint refuses a caller without the virtual key": unauthenticated == 401,
        # The managed request was dispatched and the provider answered it.
        # The list of the allowed outcomes is closed: an answer the
        # deployment does not know is not evidence of a working path.
        "the managed request was dispatched": outcome in ALLOWED_MANAGED_OUTCOMES,
        # The attempt of the canary is on record once: the check is about the
        # decision of the canary and not about the rows of the deployment.
        "the attempt of the canary is on record once": usage.get("rows") == 1,
        "the attempt of the canary carries its attempt": usage.get("attempts") == ["1"],
        # The spool of the usage events is empty and healthy: no backlog, no
        # dead letter and no error of the file system of the spool.
        "the spool of the usage events is healthy": spool.get("healthy") is True,
        "the spool of the usage events is empty": spool.get("pending") == 0,
        "the spool holds no dead letter": spool.get("dead_letter") == 0,
        "the spool holds no file it could not read": spool.get("corrupt", 0) == 0,
        "the spool holds no reservation": spool.get("reservations", 0) == 0,
        "the file system of the spool works": spool.get("storage_errors") == 0,
        "the recovery of the spool finished": spool.get("recovery_errors", 0) == 0,
        # The spool refuses a record it cannot hold, and the refusal is
        # visible: the count says how many and the code says which bound.
        "the spool refused no record": spool.get("refused", 0) == 0,
        "the state of the spool is the healthy one": spool.get("reason") == "ok",
        # The state of the spool must be the state of the spool: it is
        # written recently and its write did not fail. A state of an earlier
        # moment is not evidence of a healthy spool.
        "the state of the spool is fresh": spool_is_fresh(spool),
        "the state of the spool could be written": spool_marker == 0,
        # The health of the gateway as Docker sees it: the health check of
        # the container reads the state of the spool, so an answer of the
        # health endpoint alone proves nothing about the accounting.
        "the gateway is healthy": gateway_health == "healthy",
        # The rollback: the gateway is gone, the rest of the deployment
        # answers and the data of the gateway stays on the volume.
        "the gateway is gone after the stop": gateway_after == 0,
        "the litellm baseline answers after the stop": litellm_after == 200,
        # The baseline is asked with the metadata of a decision of the
        # Controller, so the answer is the answer of the proxy about a
        # request it knows. The class of the answer decides: an answer the
        # deployment does not know is a fault of the proxy, not a proof that
        # the baseline works.
        "the litellm baseline answers the alias request after the stop": (
            litellm_outcome in ALLOWED_BASELINE_OUTCOMES
            if litellm_outcome
            else litellm_served(litellm_request)
        ),
        "the controller answers after the stop": controller_after == 200,
        # The data of the gateway survives the rollback. The volume is read
        # before the gateway is stopped and read again after it, and the
        # probe of the rollback - a file that was written before the stop -
        # must still be there: a volume that holds nothing but the state file
        # of the spool does not prove that the data of the gateway survived.
        "the volume of the gateway keeps its content after the rollback": (
            probe == 1 and probe_after == 1 and set(volume_before).issubset(set(volume_after))
        ),
        # The records of the spool - the events, the dead letters, the
        # reservations and the quarantined files - are the same before and
        # after the stop. The set cannot be empty: two empty sets prove
        # nothing about the data of the outbox.
        "the records of the spool survive the rollback": bool(records_before) and set(records_before) == set(records_after),
        # The rollback record was written by the production Go outbox path,
        # has a valid identity, and its bytes are identical before and after
        # the stop. A file with the same name but another payload is a
        # different record.
        "the rollback record was created by the production outbox writer": record_created == 1,
        "the rollback record has a valid outbox identity": (
            record_created == 1
            and bool(record_name)
            and record_name in records_before
            and record_identity_ok(record_before)
            and record_before.get("name") == record_name
        ),
        "the content of the rollback record survives the rollback": (
            record_identity_ok(record_after)
            and record_before == record_after
            and record_after.get("name") == record_name
        ),
        # The surviving reservation is useful only if reopening the spool
        # recovers it and the Controller receives exactly one AMBIGUOUS event
        # for the recovery identity.
        "the reopened gateway recovers the outbox record": recovered == 1,
        "the recovered outbox record reaches the controller once": (
            recovered_usage.get("rows") == 1
            and recovered_usage.get("attempts") == ["1"]
            and recovered_usage.get("outcomes") == ["AMBIGUOUS"]
        ),
        "the spool is healthy after the recovered record is delivered": (
            recovered_spool.get("healthy") is True
            and recovered_spool.get("pending") == 0
            and recovered_spool.get("reservations", 0) == 0
            and recovered_spool.get("uncertain", 0) == 0
        ),
        # The state of the spool is on the volume too: the operator reads it
        # after the rollback.
        "the state of the spool survives the rollback": statusName in volume_after,
    }
    failed = [name for name, ok in conditions.items() if not ok]

    document = {
        "issue": 182,
        "date": os.environ.get("BENCH_DATE", ""),
        "status": "passed" if not failed else "failed",
        "verdict": "GO" if not failed else "NO-GO",
        "failed_conditions": failed,
        "conditions": conditions,
        "gate": "the overlay starts, the managed path works, and the rollback to LiteLLM costs one stop",
        "image": os.environ.get("CANARY_IMAGE", ""),
        "digest": os.environ.get("CANARY_DIGEST", ""),
        "canary": {
            "decision_id": os.environ.get("CANARY_DECISION_ID", ""),
            "inference_without_the_virtual_key": unauthenticated,
            "inference_with_the_virtual_key": managed,
            "outcome_of_the_managed_request": outcome,
            "usage_rows_of_the_controller": number("CANARY_USAGE_ROWS"),
            "usage_rows_of_the_canary": usage,
            "spool": spool,
            "marker_of_a_failed_write_of_the_state": spool_marker,
            "health_of_the_gateway": gateway_health,
        },
        "rollback": {
            "gateway_after_the_stop": gateway_after,
            "litellm_after_the_stop": litellm_after,
            "litellm_request_after_the_stop": litellm_request,
            "outcome_of_the_litellm_request": litellm_outcome,
            "controller_after_the_stop": controller_after,
            "files_of_the_spool_on_the_volume": volume_files,
            "probe_of_the_rollback": probe,
            "probe_of_the_rollback_after_the_stop": probe_after,
            "files_of_the_volume_before_the_stop": volume_before,
            "files_of_the_volume_after_the_stop": volume_after,
            "records_of_the_spool_before_the_stop": records_before,
            "records_of_the_spool_after_the_stop": records_after,
            "outbox_record": {
                "name": record_name,
                "created_by_production_writer": record_created,
                "before_the_stop": record_before,
                "after_the_stop": record_after,
                "recovered": recovered,
                "recovered_usage": recovered_usage,
                "spool_after_recovery": recovered_spool,
            },
        },
        "content_policy": "No prompt, provider response, tool payload or credential is stored.",
    }
    with open(report, "w") as handle:
        handle.write(json.dumps(document, indent=2, sort_keys=True) + "\n")
    print("wrote", report)
    if failed:
        for reason in failed:
            print("the canary failed: " + reason, file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
