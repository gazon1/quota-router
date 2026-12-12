#!/usr/bin/env python3
"""Check the generated gateway configuration against the schema of Bifrost.

The schema is the one of the pinned upstream commit, so the check is against
the gateway that is actually built: a document the gateway would refuse never
reaches a deployment.

The check needs the jsonschema module:
    python3 -m pip install jsonschema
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
        print("the jsonschema module is missing: python3 -m pip install jsonschema", file=sys.stderr)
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
