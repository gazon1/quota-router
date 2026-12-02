#!/usr/bin/env python3
"""The catalogue of the controller, and what an acceptance run may spend.

The matrix must not spend the operator's subscription quota without being told
to. Only the catalogue knows which model an alias reaches, so the catalogue is
the guard: a run happens only when the catalogue was read and it says that the
model behind the route is on the free tier.

The guard fails closed. A catalogue that could not be read, that names no
catalogue or that is empty says nothing about what a run would spend, and
"nothing is known" is not "nothing is paid": such a run is refused. A catalogue
that is damaged is refused as well - one broken record hides what the models
behind it are, so the whole catalogue is unknown. The opt-in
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

    A record that is broken makes the whole catalogue unknown. The records are
    not filtered: one record that says nothing about its model hides what the
    models behind the other records are, and a run that may reach one of them
    would spend quota nobody knows the price of.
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
    aliases = set()
    for number, entry in enumerate(models, start=1):
        if not isinstance(entry, dict):
            return [], damaged("the entry %d is not a record of a model" % number)
        record = {}
        for field in ("alias", "provider", "model"):
            value = entry.get(field)
            if not isinstance(value, str):
                return [], damaged(
                    "the entry %d has a %s that is not a name" % (number, field)
                )
            value = value.strip()
            if not value:
                return [], damaged("the entry %d has an empty %s" % (number, field))
            record[field] = value
        if record["alias"] in aliases:
            return [], damaged("the alias %s is named twice" % record["alias"])
        aliases.add(record["alias"])
        entries.append(record)
    return entries, ""


def damaged(detail):
    """The reason a catalogue that is broken is unknown."""
    return (
        "the controller's catalogue is damaged (%s), so the model it would pick "
        "is unknown" % detail
    )


def is_paid(entry):
    """Whether the entry reaches a model on the paid tier of that provider.

    The free tier is the provider's own marker: a Command Code model id ends
    with ":free" when it is on the free tier, and every other model of that
    provider is on the paid tier.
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
            return PAID, (
                "the catalogue holds the paid model %s, which the alias %s reaches"
                % (entry["model"], entry["alias"])
            )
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
