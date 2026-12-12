#!/usr/bin/env python3
"""Inspect one durable outbox record for the canary.

Creation belongs to the Go outbox probe. This script only reads the record so
the canary does not keep a second writer for the outbox format.
"""

import argparse
import hashlib
import json
import sys
from pathlib import Path


def inspect(args):
    path = Path(args.path)
    payload = json.loads(path.read_text())
    document = {
        "name": args.name or path.name,
        "request_id": payload.get("request_id", ""),
        "attempt": payload.get("attempt", 0),
        "sha256": hashlib.sha256(path.read_bytes()).hexdigest(),
        "state": payload.get("state", ""),
    }
    print(json.dumps(document, sort_keys=True))


def main():
    parser = argparse.ArgumentParser()
    sub = parser.add_subparsers(dest="command", required=True)
    show = sub.add_parser("inspect")
    show.add_argument("path")
    show.add_argument("--name", default="")
    show.set_defaults(func=inspect)
    args = parser.parse_args()
    args.func(args)
    return 0


if __name__ == "__main__":
    sys.exit(main())
