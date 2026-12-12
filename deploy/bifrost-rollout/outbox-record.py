#!/usr/bin/env python3
"""Create and inspect one durable outbox record for the canary.

The record is a valid armed reservation written in the same shape as the Go
spool. It is not a normal file with a canary marker: the filename carries the
same identity hash the gateway verifies at recovery, and the payload is what
recovery turns into an AMBIGUOUS usage event.
"""

import argparse
import datetime
import hashlib
import json
import re
import sys
from pathlib import Path


def sanitize(value):
    return re.sub(r"[^A-Za-z0-9_-]", "_", value)[:64]


def identity_hash(request_id):
    return hashlib.sha256(request_id.encode()).hexdigest()[:8]


def record_name(prefix, request_id, attempt):
    return f"{prefix}-{sanitize(request_id)}-{attempt}-{identity_hash(request_id)}.json"


def create(args):
    name = record_name("resv", args.request_id, args.attempt)
    payload = {
        "request_id": args.request_id,
        "attempt": args.attempt,
        "attempt_id": args.attempt_id,
        "decision_id": args.decision_id,
        "provider": args.provider,
        "model": args.model,
        "reserved_at": datetime.datetime.now(datetime.timezone.utc).isoformat(),
        "state": "armed",
    }
    directory = Path(args.dir)
    directory.mkdir(parents=True, exist_ok=True)
    path = directory / name
    path.write_text(json.dumps(payload, separators=(",", ":"), sort_keys=True) + "\n")
    print(name)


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
    make = sub.add_parser("create")
    make.add_argument("--dir", required=True)
    make.add_argument("--request-id", required=True)
    make.add_argument("--attempt", type=int, default=1)
    make.add_argument("--attempt-id", required=True)
    make.add_argument("--decision-id", required=True)
    make.add_argument("--provider", default="commandcode-account-a")
    make.add_argument("--model", default="stealth/glyph-cluster:free")
    make.set_defaults(func=create)
    show = sub.add_parser("inspect")
    show.add_argument("path")
    show.add_argument("--name", default="")
    show.set_defaults(func=inspect)
    args = parser.parse_args()
    args.func(args)
    return 0


if __name__ == "__main__":
    sys.exit(main())
