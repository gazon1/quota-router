#!/usr/bin/env python3
"""Check the generated gateway configuration against the schema of Bifrost.

The schema is the one of the pinned upstream commit, so the check is against
the gateway that is actually built: a document the gateway would refuse never
reaches a deployment.

The check needs the jsonschema module. The proofs run with the python of
the locked environment of deploy/bifrost_proofs, and the CI installs the
module for the python of the system, which carries a pip of its own: the
version of the module is the one of the lock file of the proofs in both
cases.
"""
import json
import sys


def main():
    if len(sys.argv) != 3:
        print("usage: check-config-schema.py <config.json> <config.schema.json>", file=sys.stderr)
        return 2
    try:
        from jsonschema import Draft7Validator
    except ImportError:
        print("the jsonschema module is missing: uv sync --project deploy/bifrost_proofs"
              " or python3 -m pip install jsonschema==4.26.0",
              file=sys.stderr)
        return 2
    with open(sys.argv[1]) as handle:
        document = json.load(handle)
    with open(sys.argv[2]) as handle:
        schema = json.load(handle)
    errors = sorted(Draft7Validator(schema).iter_errors(document), key=lambda error: list(error.path))
    for error in errors:
        print("%s: %s" % ("/".join(str(part) for part in error.path), error.message), file=sys.stderr)
    if errors:
        print("%s does not match the schema of Bifrost: %d errors" % (sys.argv[1], len(errors)), file=sys.stderr)
        return 1
    print("%s matches the schema of Bifrost" % sys.argv[1])
    return 0


if __name__ == "__main__":
    sys.exit(main())
