#!/usr/bin/env python3
"""One HTTP request, with the credential out of the process arguments.

The controller's bearer token and the proxy's master key are secrets: a
process listing shows every argument of every process of the machine, so a
token in the arguments of curl is a token in the open. The request therefore
goes through this helper: the token is read from the environment, the header
is built here, and the arguments of the helper name only the *variable* that
holds it.

The helper is bounded twice: the connection has its own timeout and the
answer has its own. A controller that accepts the connection and never
answers must not hold the run forever.

Usage:
    http-request.py --url <url> [--method GET|POST] [--data-file <file>]
                    [--header "Name: value"]... [--token-env <name>]
                    [--connect-timeout <seconds>] [--timeout <seconds>]
                    [--body-out <file>] [--status-out <file>]

Exit codes:
    0  an answer came (the status may be anything the server said)
    2  the helper was used wrongly
    4  no answer came: the connection failed or the answer did not come in time
"""
import argparse
import http.client
import os
import sys
import urllib.parse

DEFAULT_CONNECT_TIMEOUT = 5
DEFAULT_TIMEOUT = 30


def request(url, method, body, headers, connect_timeout, timeout):
    """The status and the body of the answer, or None when there was none.

    http.client and not urllib: the two timeouts are different questions -
    how long the connection may take and how long the answer may take - and
    only here can they be told apart.
    """
    parts = urllib.parse.urlsplit(url)
    if parts.scheme not in ("http", "https"):
        raise ValueError("the url %s names no http scheme" % url)
    host = parts.hostname
    if not host:
        raise ValueError("the url %s names no host" % url)
    path = parts.path or "/"
    if parts.query:
        path = path + "?" + parts.query
    if parts.scheme == "https":
        connection = http.client.HTTPSConnection(
            host, parts.port or 443, timeout=connect_timeout
        )
    else:
        connection = http.client.HTTPConnection(
            host, parts.port or 80, timeout=connect_timeout
        )
    try:
        connection.request(method, path, body=body, headers=headers)
        if connection.sock is not None:
            # The answer may take longer than the connection did.
            connection.sock.settimeout(timeout)
        response = connection.getresponse()
        return response.status, response.read()
    finally:
        connection.close()


def main(argv):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--url", required=True, help="the url to ask")
    parser.add_argument("--method", default="GET", help="the method of the request")
    parser.add_argument("--data-file", help="the file with the body of the request")
    parser.add_argument(
        "--header", action="append", default=[], help="a header of the request"
    )
    parser.add_argument(
        "--token-env",
        help="the environment variable that holds the bearer token",
    )
    parser.add_argument("--connect-timeout", type=float, default=DEFAULT_CONNECT_TIMEOUT)
    parser.add_argument("--timeout", type=float, default=DEFAULT_TIMEOUT)
    parser.add_argument("--body-out", help="the file the body is written to")
    parser.add_argument("--status-out", help="the file the status code is written to")
    arguments = parser.parse_args(argv[1:])

    body = None
    if arguments.data_file:
        try:
            with open(arguments.data_file, "rb") as handle:
                body = handle.read()
        except OSError as error:
            print("the body %s could not be read: %s" % (arguments.data_file, error.strerror),
                  file=sys.stderr)
            return 2

    headers = {}
    for header in arguments.header:
        name, separator, value = header.partition(":")
        if not separator:
            print("the header %s names no value" % header, file=sys.stderr)
            return 2
        headers[name.strip()] = value.strip()

    if arguments.token_env:
        token = os.environ.get(arguments.token_env, "")
        if not token:
            print(
                "the environment variable %s holds no token" % arguments.token_env,
                file=sys.stderr,
            )
            return 2
        headers["Authorization"] = "Bearer " + token

    try:
        answer = request(
            arguments.url,
            arguments.method,
            body,
            headers,
            arguments.connect_timeout,
            arguments.timeout,
        )
    except ValueError as error:
        print(str(error), file=sys.stderr)
        return 2
    except (OSError, http.client.HTTPException) as error:
        # The reason of the failure never holds the token: the token was
        # never in an argument.
        print(
            "the server at %s did not answer: %s" % (arguments.url, error),
            file=sys.stderr,
        )
        return 4

    status, payload = answer
    if arguments.body_out:
        try:
            with open(arguments.body_out, "wb") as handle:
                handle.write(payload)
        except OSError as error:
            print(
                "the body could not be written: %s" % error.strerror, file=sys.stderr
            )
            return 2
    else:
        sys.stdout.buffer.write(payload)
    if arguments.status_out:
        try:
            with open(arguments.status_out, "w", encoding="utf-8") as handle:
                handle.write(str(status))
        except OSError as error:
            print(
                "the status could not be written: %s" % error.strerror, file=sys.stderr
            )
            return 2
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
