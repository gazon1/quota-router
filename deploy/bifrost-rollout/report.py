#!/usr/bin/env python3
"""The report of the canary and the rollback demonstration (issue #182).

The measurements come from the environment: the demonstration script exports
what it saw. The report stores the statuses, the counts and the digests, and
nothing else: no prompt, no provider answer, no credential.
"""

import json
import os


def main():
    report = os.environ["CANARY_REPORT"]
    try:
        spool = json.loads(os.environ.get("CANARY_SPOOL") or "{}")
    except ValueError:
        spool = {}

    def number(name):
        try:
            return int(os.environ.get(name) or 0)
        except ValueError:
            return 0

    document = {
        "issue": 182,
        "date": os.environ.get("BENCH_DATE", ""),
        "status": "measured",
        "gate": "the overlay starts, the managed path works, and the rollback to LiteLLM costs one stop",
        "image": os.environ.get("CANARY_IMAGE", ""),
        "digest": os.environ.get("CANARY_DIGEST", ""),
        "canary": {
            "decision_id": os.environ.get("CANARY_DECISION_ID", ""),
            "inference_without_the_virtual_key": number("CANARY_UNAUTHENTICATED"),
            "inference_with_the_virtual_key": number("CANARY_MANAGED"),
            "outcome_of_the_managed_request": os.environ.get("CANARY_OUTCOME", ""),
            "usage_rows_of_the_controller": number("CANARY_USAGE_ROWS"),
            "spool": spool,
        },
        "rollback": {
            "gateway_after_the_stop": number("CANARY_GATEWAY_AFTER"),
            "litellm_after_the_stop": number("CANARY_LITELLM_AFTER"),
            "litellm_request_after_the_stop": number("CANARY_LITELLM_REQUEST"),
            "controller_after_the_stop": number("CANARY_CONTROLLER_AFTER"),
            "files_of_the_spool_on_the_volume": number("CANARY_VOLUME_FILES"),
        },
        "content_policy": "No prompt, provider response, tool payload or credential is stored.",
    }
    with open(report, "w") as handle:
        handle.write(json.dumps(document, indent=2, sort_keys=True) + "\n")
    print("wrote", report)


if __name__ == "__main__":
    main()
