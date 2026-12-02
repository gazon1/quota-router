#!/usr/bin/env python3
"""Write one line of the acceptance matrix's results.

The detail of a leg carries the output of other processes - a provider's
message, MCode's error, the controller's answer - so the line is written by a
JSON encoder and never by shell string formatting: a quote, a backslash or a
newline in the detail must not turn one result into an unparsable file.

Usage:
    record-result.py <file> <leg> <status> <detail>
"""
import json
import sys


def main(argv):
    if len(argv) != 5:
        print("usage: record-result.py <file> <leg> <status> <detail>", file=sys.stderr)
        return 2
    path, leg, status, detail = argv[1:5]
    with open(path, "a", encoding="utf-8") as handle:
        handle.write(json.dumps({"leg": leg, "status": status, "detail": detail}, ensure_ascii=False))
        handle.write("\n")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
