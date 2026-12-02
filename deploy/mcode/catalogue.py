#!/usr/bin/env python3
"""The catalogue of the controller, and what an acceptance run may spend.

The matrix must not spend the operator's subscription quota without being told
to. Only the catalogue knows which model an alias reaches, so the catalogue is
the guard: a run happens only when the catalogue was read and it says that the
model behind the route is on the free tier.

The guard fails closed. A catalogue that could not be read, that holds no
model or that names no model says nothing about what a run would spend, and
"nothing is known" is not "nothing is paid": such a run is refused. The opt-in
(QUOTA_ROUTER_ALLOW_PAID_MODELS) lifts the refusal of a *paid* model and
nothing else - it never turns an unknown model into a verifiably safe one.

Usage:
    catalogue.py alias --status <file> [--allow-paid] <alias>
    catalogue.py default --status <file> [--allow-paid]

Exit codes:
    0  the run may happen
    1  the run may not happen (the reason is printed)
    2  the helper was used wrongly
"""
import argparse
import json
import sys

# The provider whose paid tier is the operator's subscription quota. The free
# tier of that provider is marked by the model id itself.
QUOTA_PROVIDER = "commandcode"
FREE_MARKER = ":free"

# The kinds of refusal. A paid model may be spent when the operator says so;
# an unknown model never may, because nothing says what it costs.
PAID = "paid"
UNKNOWN = "unknown"


def parse_status(text):
    """The catalogue of the controller, or the reason it is unknown.

    Returns (entries, reason). A non-empty reason means the catalogue is
    unknown: nothing says what a run would spend, so the run must not happen.
    """
    if not text.strip():
        return [], (
            "the controller's status could not be read, so the model it would pick is unknown"
        )
    try:
        document = json.loads(text)
    except ValueError:
        return [], (
            "the controller's status is not readable, so the model it would pick is unknown"
        )
    if not isinstance(document, dict):
        return [], (
            "the controller's status is not a status document, so the model it would pick "
            "is unknown"
        )
    models = document.get("models")
    if not isinstance(models, list):
        return [], (
            "the controller's status names no catalogue, so the model it would pick is unknown"
        )
    if not models:
        return [], (
            "the controller's catalogue is empty, so the model it would pick is unknown"
        )
    entries = []
    for entry in models:
        if not isinstance(entry, dict):
            continue
        entries.append(
            {
                "alias": entry.get("alias") or "",
                "provider": entry.get("provider") or "",
                "model": entry.get("model") or "",
            }
        )
    if not any(entry["model"] for entry in entries):
        return [], (
            "the controller's catalogue holds no model, so the model it would pick is unknown"
        )
    return entries, ""


def is_paid(entry):
    """Whether the entry reaches a model on the paid tier of that provider.

    The free tier is the provider's own marker: a Command Code model id ends
    with ":free" when it is on the free tier, and every other model of that
    provider is on the paid tier. A model that is not named at all is not
    known to be free, so it counts as paid.
    """
    return entry["provider"] == QUOTA_PROVIDER and not entry["model"].endswith(FREE_MARKER)


def alias_refusal(entries, alias):
    """Why the alias may not run, or nothing when it may.

    Returns (kind, reason). An alias the catalogue does not hold is refused
    too: the model it reaches is unknown, and an unknown model is not a free
    one.
    """
    for entry in entries:
        if entry["alias"] == alias:
            if is_paid(entry):
                return PAID, "the alias %s reaches the paid model %s" % (alias, entry["model"])
            return "", ""
    return UNKNOWN, (
        "the alias %s is not in the controller's catalogue, so the model it reaches is unknown"
        % alias
    )


def default_refusal(entries):
    """Why a run without a named alias may not run, or nothing when it may.

    The controller chooses the model there, so every model of the catalogue has
    to be one the run may spend.

    Returns (kind, reason).
    """
    for entry in entries:
        if is_paid(entry):
            if entry["alias"]:
                where = "which the alias %s reaches" % entry["alias"]
            else:
                where = "which a route of the catalogue may reach"
            return PAID, "the catalogue holds the paid model %s, %s" % (entry["model"], where)
    return "", ""


def main(argv):
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)

    alias = commands.add_parser("alias", help="may this alias run?")
    alias.add_argument("--status", required=True, help="the file with the controller's status")
    alias.add_argument("--allow-paid", action="store_true")
    alias.add_argument("name", help="the alias of the run")

    default = commands.add_parser("default", help="may a run without a named alias run?")
    default.add_argument("--status", required=True, help="the file with the controller's status")
    default.add_argument("--allow-paid", action="store_true")

    arguments = parser.parse_args(argv[1:])
    try:
        with open(arguments.status, encoding="utf-8") as handle:
            text = handle.read()
    except OSError:
        text = ""

    entries, reason = parse_status(text)
    if reason:
        # A catalogue that is unknown refuses the run, whatever the opt-in
        # says: the opt-in may spend a paid model, not an unknown one.
        print(reason)
        return 1

    if arguments.command == "alias":
        kind, reason = alias_refusal(entries, arguments.name)
    else:
        kind, reason = default_refusal(entries)
    if not reason:
        return 0
    if kind == PAID and arguments.allow_paid:
        return 0
    print(reason)
    return 1


if __name__ == "__main__":
    sys.exit(main(sys.argv))
