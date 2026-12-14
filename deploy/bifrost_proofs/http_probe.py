#!/usr/bin/env python3
"""The HTTP probe of the shell harnesses.

Some harnesses of the repository are shell scripts that read the
endpoints of their own containers. The HTTP logic of the proofs lives in
Python and in one place, so the shell scripts ask this probe instead of
carrying a second HTTP client of their own: a harness that waits with
curl and a proof that waits with HTTPX are two waits that can disagree.

Usage:
  http_probe.py wait <url> [--timeout 180]
  http_probe.py get <url> [--method POST] [--header 'name: value']
                   [--data BODY] [--timeout 30] [--out FILE] [--status]

The probe is a client of HTTPX with the timeouts of the proofs. The wait
is bounded: an endpoint that does not answer is a failure of the harness,
not a wait that never ends.
"""
import argparse
import os
import sys
from typing import List, Optional, Tuple

import anyio
import httpx

DEPLOY = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, DEPLOY)

from bifrost_proofs import client as http_client  # noqa: E402
from bifrost_proofs.waiting import wait_for  # noqa: E402


def parse_header(raw: str) -> Tuple[str, str]:
    """The name and the value of a header of the command line."""
    name, _, value = raw.partition(":")
    return name.strip(), value.strip()


async def wait_for_endpoint(http: httpx.AsyncClient, url: str, timeout: float) -> bool:
    """Wait for an endpoint that answers with a status below 400."""

    async def answers() -> bool:
        try:
            response = await http.get(url, timeout=10.0)
        except httpx.HTTPError:
            return False
        return response.status_code < 400

    ready, _value = await wait_for(answers, timeout=timeout, interval=2.0)
    return ready


async def get(args: argparse.Namespace) -> int:
    """One request of the harness and its answer."""
    headers = dict(parse_header(raw) for raw in (args.header or []))
    timeout = http_client.timeouts(connect=10.0, read=args.timeout, write=30.0, pool=10.0)
    body = args.data.encode() if args.data else None
    async with http_client.client(timeout=timeout) as http:
        try:
            response = await http.request(args.method, args.url, headers=headers, content=body)
        except httpx.HTTPError as error:
            if args.status:
                print("000")
                return 0
            print("the request failed: %s" % error, file=sys.stderr)
            return 1
        if args.out:
            with open(args.out, "wb") as handle:
                handle.write(response.content)
        if args.status:
            print(response.status_code)
            return 0
        if response.status_code >= 400:
            print("the endpoint answered %d" % response.status_code, file=sys.stderr)
            return 1
        if not args.out:
            sys.stdout.write(response.content.decode("utf-8", "replace"))
    return 0


async def run(args: argparse.Namespace) -> int:
    """The command of the harness."""
    if args.command == "wait":
        async with http_client.client() as http:
            if not await wait_for_endpoint(http, args.url, args.timeout):
                print("the endpoint did not answer in %gs: %s" % (args.timeout, args.url),
                      file=sys.stderr)
                return 1
        return 0
    return await get(args)


def main(argv: Optional[List[str]] = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)

    waiter = commands.add_parser("wait", help="wait for an endpoint that answers")
    waiter.add_argument("url")
    waiter.add_argument("--timeout", type=float, default=180.0)

    getter = commands.add_parser("get", help="one request and its answer")
    getter.add_argument("url")
    getter.add_argument("--method", default="GET")
    getter.add_argument("--header", action="append", default=[])
    getter.add_argument("--data", default="")
    getter.add_argument("--timeout", type=float, default=30.0)
    getter.add_argument("--out", default="")
    getter.add_argument("--status", action="store_true",
                        help="print the status of the answer instead of its body")

    args = parser.parse_args(argv)
    return anyio.run(run, args)


if __name__ == "__main__":
    sys.exit(main())
