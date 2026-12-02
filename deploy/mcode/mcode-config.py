#!/usr/bin/env python3
"""The MCode configuration of a run, and the decision a run is routed by.

One place owns the rules: which alias the launcher accepts, and what the
configuration file looks like. The launcher and its --config-only mode both
go through this script, so the two modes cannot drift apart and no alias ever
reaches the configuration unchecked.

An alias is a name the proxy serves: letters, digits and the punctuation the
catalogue uses. Nothing else - no space, no quote, no newline - so an alias
cannot break the configuration file and cannot add a field of its own.

Usage:
    mcode-config.py write --alias <alias> --path <file> --base-url <url>
                           [--decision-id <id>]
    mcode-config.py decision --path <file>

Exit codes:
    0  the file was written / the answer is a usable decision
    2  the alias is not a usable one (write)
    5  the answer is not a usable decision (decision)
"""
import argparse
import json
import os
import re
import sys

# An alias the proxy serves. The catalogue uses letters, digits, dots,
# dashes, underscores and slashes; nothing else is accepted. The pattern is
# matched whole: an anchored match would accept a trailing newline, because
# "$" may match before the last character of the string.
ALIAS = re.compile(r"[A-Za-z0-9._/-]{1,128}")
# The decision id is the hex string the controller minted.
DECISION_ID = re.compile(r"[0-9a-f]{16,64}")


def fail(message, code):
    print(message, file=sys.stderr)
    raise SystemExit(code)


def check_alias(alias, code):
    """The alias, or nothing: an unusable alias never reaches the file."""
    if not isinstance(alias, str) or not ALIAS.fullmatch(alias):
        fail("the alias %r is not a usable alias" % (alias,), code)
    return alias


def check_decision_id(decision_id, code):
    if not isinstance(decision_id, str) or not DECISION_ID.fullmatch(decision_id):
        fail("the decision id %r is not a usable decision id" % (decision_id,), code)
    return decision_id


def render_config(alias, base_url, decision_id=""):
    """The configuration file of one run.

    Every value that comes from outside is written as a JSON string, which is
    a double-quoted YAML scalar: a value with a quote or a newline in it
    stays one value instead of breaking the file. The proxy key stays an
    environment reference, so the file holds no credential.
    """
    header = ""
    if decision_id:
        header = "      headers:\n        x-quota-router-decision-id: %s\n" % json.dumps(decision_id)
    return (
        "# Written by run-mcode-route.sh. The model below was chosen for this run only;\n"
        "# MCode is pointed at the LiteLLM proxy, not at the controller.\n"
        "defaultModel: %s\n"
        "custom_provider:\n"
        "  litellm:\n"
        "    name: LiteLLM (quota-router)\n"
        "    kind: custom\n"
        "    enabled: true\n"
        "    api: openai-completions\n"
        "    options:\n"
        "      baseURL: %s\n"
        "      authMode: api-key\n"
        "      apiKey: ${LITELLM_MASTER_KEY}\n"
        "%s"
        "    models:\n"
        "      %s:\n"
        "        name: %s\n"
        "        tool_call: true\n"
        "        temperature: true\n"
        "        modalities:\n"
        "          input:\n"
        "            - text\n"
        "          output:\n"
        "            - text\n"
    ) % (
        json.dumps("custom_provider:litellm/" + alias),
        json.dumps(base_url),
        header,
        json.dumps(alias),
        json.dumps(alias),
    )


def write_config(alias, path, base_url, decision_id=""):
    check_alias(alias, 2)
    if decision_id:
        check_decision_id(decision_id, 2)
    with open(path, "w", encoding="utf-8") as handle:
        handle.write(render_config(alias, base_url, decision_id))
    # The file names a model and a decision; it holds no credential, but it is
    # the operator's own configuration, so it stays private.
    os.chmod(path, 0o600)


def read_decision(path):
    """The alias and the decision id of a controller answer."""
    try:
        with open(path, encoding="utf-8") as handle:
            body = json.load(handle)
    except Exception:
        fail("the answer is not JSON", 5)
    if not isinstance(body, dict):
        fail("the answer is not an object", 5)
    decision = body.get("decision")
    if not isinstance(decision, dict):
        fail("the answer carries no decision", 5)
    alias = decision.get("selected_alias")
    if not isinstance(alias, str) or not ALIAS.fullmatch(alias):
        fail("the decision names no usable alias", 5)
    decision_id = decision.get("decision_id")
    if not isinstance(decision_id, str) or not DECISION_ID.fullmatch(decision_id):
        fail("the decision names no usable decision id", 5)
    print(alias)
    print(decision_id)


def main(argv):
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)

    write = commands.add_parser("write", help="write the configuration of one run")
    write.add_argument("--alias", required=True)
    write.add_argument("--path", required=True)
    write.add_argument("--base-url", required=True)
    write.add_argument("--decision-id", default="")

    decision = commands.add_parser("decision", help="read the decision of an answer")
    decision.add_argument("--path", required=True)

    arguments = parser.parse_args(argv[1:])
    if arguments.command == "write":
        write_config(
            arguments.alias,
            arguments.path,
            arguments.base_url,
            arguments.decision_id,
        )
        return 0
    read_decision(arguments.path)
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
