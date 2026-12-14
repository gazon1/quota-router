#!/usr/bin/env python3
"""Wait for a gateway and read its answers.

The proof of the image asks the gateway two things: does it become healthy,
and does it serve the dashboard of the operator. The client of the proof is
HTTPX and the wait is bounded: a gateway that does not answer in time is a
failed proof and not a wait that never ends.

Usage:
  image-check.py <base-url> [--timeout seconds] [--ui]
"""
import argparse
import os
import sys
from typing import List, Optional

import anyio

DEPLOY = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, DEPLOY)

from bifrost_proofs import client as http_client  # noqa: E402
from bifrost_proofs.waiting import wait_for_url  # noqa: E402


async def run(base: str, timeout: float, ui: bool) -> int:
    async with http_client.client() as http:
        if not await wait_for_url(http, base + "/health", timeout=timeout, interval=2.0,
                                 request_timeout=5.0):
            print("the gateway did not become healthy in %gs" % timeout, file=sys.stderr)
            return 1
        response = await http.get(base + "/health", timeout=10.0)
        print(response.text)
        if not ui:
            return 0
        response = await http.get(base + "/", timeout=10.0)
        text = response.text.lower()
        if response.status_code != 200 or "<html" not in text and "<!doctype html" not in text:
            print("the gateway does not serve the dashboard of the operator", file=sys.stderr)
            return 1
    return 0


def main(argv: Optional[List[str]] = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("base", help="the address of the gateway on the loopback")
    parser.add_argument("--timeout", type=float, default=120.0,
                        help="how long the gateway has to become healthy")
    parser.add_argument("--ui", action="store_true",
                        help="the dashboard of the operator has to be served")
    args = parser.parse_args(argv)
    return anyio.run(run, args.base, args.timeout, args.ui)


if __name__ == "__main__":
    sys.exit(main())
