#!/usr/bin/env python3
"""The report of the canary and the rollback demonstration (issue #182).

The measurements come from the environment: the demonstration script exports
what it saw. The report stores the statuses, the counts and the digests, and
nothing else: no prompt, no provider answer, no credential.

The report is the verdict of the demonstration: every condition of the gate
is checked, and a condition that does not hold fails the report and the run.
A report that only records what happened proves nothing.
"""

import json
import os
import sys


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
    controller_after = number("CANARY_CONTROLLER_AFTER")
    volume_files = number("CANARY_VOLUME_FILES")

    conditions = {
        # The inference endpoint is closed to a caller without the virtual
        # key. A refusal of the gateway and a refusal of the provider look
        # alike from the outside, so the status is the witness.
        "the inference endpoint refuses a caller without the virtual key": unauthenticated == 401,
        # The managed request was dispatched: the gateway refused it neither
        # for a missing decision nor for a missing key. A refusal of the
        # provider is a refusal of the provider.
        "the managed request was dispatched": outcome not in ("", "rejected_by_the_gateway"),
        # The attempt of the canary is on record once: the check is about the
        # decision of the canary and not about the rows of the deployment.
        "the attempt of the canary is on record once": usage.get("rows") == 1,
        "the attempt of the canary carries its attempt": usage.get("attempts") == ["1"],
        # The spool of the usage events is empty and healthy: no backlog, no
        # dead letter and no error of the file system of the spool.
        "the spool of the usage events is healthy": spool.get("healthy") is True,
        "the spool of the usage events is empty": spool.get("pending") == 0,
        "the spool holds no dead letter": spool.get("dead_letter") == 0,
        "the file system of the spool works": spool.get("storage_errors") == 0,
        # The rollback: the gateway is gone, the rest of the deployment
        # answers and the data of the gateway stays on the volume.
        "the gateway is gone after the stop": gateway_after == 0,
        "the litellm baseline answers after the stop": litellm_after == 200,
        "the litellm baseline serves after the stop": litellm_request != 0,
        "the controller answers after the stop": controller_after == 200,
        "the data of the gateway survives the rollback": volume_files >= 1,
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
        },
        "rollback": {
            "gateway_after_the_stop": gateway_after,
            "litellm_after_the_stop": litellm_after,
            "litellm_request_after_the_stop": litellm_request,
            "controller_after_the_stop": controller_after,
            "files_of_the_spool_on_the_volume": volume_files,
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
