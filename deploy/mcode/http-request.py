#!/usr/bin/env python3
"""One HTTP request, with the credential out of the process arguments.

The controller's bearer token and the proxy's master key are secrets: a
process listing shows every argument of every process of the machine, so a
token in the arguments of curl is a token in the open. The request therefore
goes through this helper: the token is read from the environment, the header
is built here, and the arguments of the helper name only the *variable* that
holds it.

The helper is bounded three times. The connection has its own timeout and the
answer has its own, and both share one deadline: a socket timeout bounds a
single read, so a server that dribbles its answer out faster than the timeout
would keep a caller waiting for as long as it likes. The answer is also read
in pieces and no longer than the limit, so a server that streams forever
cannot fill the memory of the caller.

The url is refused when it carries a user name, a password, a query or a
fragment. The url is in the arguments of the helper, so a process listing
shows it, and the messages of the helper end up in the diagnostics of a run:
only the server is named there, never the url.

Usage:
    http-request.py --url <url> [--method GET|POST] [--data-file <file>]
                    [--header "Name: value"]... [--token-env <name>]
                    [--connect-timeout <seconds>] [--timeout <seconds>]
                    [--max-body <bytes>] [--body-out <file>] [--status-out <file>]

Exit codes:
    0  an answer came (the status may be anything the server said)
    2  the helper was used wrongly
    4  no answer came: the connection failed, the deadline expired or the
       answer was too large
"""
import argparse
import http.client
import os
import sys
import time
import urllib.parse

DEFAULT_CONNECT_TIMEOUT = 5
DEFAULT_TIMEOUT = 30
# The answers this helper asks for are small: a status, a decision, a model
# listing. The limit is there to keep a server that streams forever from
# filling the memory of the caller, not to carry a large document.
DEFAULT_MAX_BODY = 1 << 20
# How much of the answer is read at a time. The body is read in pieces so the
# deadline is checked between them.
CHUNK = 64 * 1024


class NoAnswer(Exception):
    """The answer did not come: the deadline expired or the answer was too big."""


def safe_endpoint(url):
    """The server the url names, and nothing else.

    The url is in the arguments of this helper, so a process listing shows it.
    A url that names a user name, a password or a secret in its query would
    show that secret to everybody on the machine, and the messages of the
    helper end up in the diagnostics of a run. So only the server is named:
    the scheme, the host and the port.
    """
    try:
        parts = urllib.parse.urlsplit(url)
        port = parts.port
    except ValueError:
        return "the server"
    if not parts.scheme or not parts.hostname:
        return "the server"
    return "%s://%s%s" % (
        parts.scheme,
        parts.hostname,
        ":%d" % port if port else "",
    )


def check_url(url):
    """The parts of the url, if the url may be asked.

    The helper is for the endpoints of the router, and those are named by a
    path. A url that carries a user name, a password, a query or a fragment
    is refused: the first two are credentials that a process listing would
    show, and the last two are not part of any endpoint this helper asks.
    """
    try:
        parts = urllib.parse.urlsplit(url)
        parts.port
    except ValueError:
        raise ValueError("the url cannot be read")
    if parts.scheme not in ("http", "https"):
        raise ValueError("the url names no http scheme")
    if parts.username or parts.password or "@" in parts.netloc:
        raise ValueError("the url carries a user name and a password")
    if parts.query:
        raise ValueError("the url carries a query string")
    if parts.fragment:
        raise ValueError("the url carries a fragment")
    if not parts.hostname:
        raise ValueError("the url names no host")
    return parts


def request(url, method, body, headers, connect_timeout, timeout, max_body):
    """The status and the body of the answer.

    One deadline covers the connection, the headers and the body: every
    operation gets the time that is left, so the total is bounded by the
    connect timeout and the answer timeout together, whatever the server does.

    http.client and not urllib: the two timeouts are different questions -
    how long the connection may take and how long the answer may take - and
    only here can they be told apart.
    """
    parts = check_url(url)
    host = parts.hostname
    path = parts.path or "/"
    endpoint = safe_endpoint(url)
    deadline = time.monotonic() + connect_timeout + timeout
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
        # The connection took part of the deadline, and the rest of the answer
        # shares what is left of it.
        if connection.sock is not None:
            connection.sock.settimeout(_left(deadline, endpoint))
        response = connection.getresponse()
        pieces = []
        size = 0
        while True:
            if connection.sock is not None:
                connection.sock.settimeout(_left(deadline, endpoint))
            chunk = response.read1(CHUNK)
            if not chunk:
                break
            pieces.append(chunk)
            size += len(chunk)
            if size > max_body:
                raise NoAnswer(
                    "the answer of %s is larger than the allowed %d bytes"
                    % (endpoint, max_body)
                )
        return response.status, b"".join(pieces)
    finally:
        connection.close()


def _left(deadline, endpoint):
    """The time that is left, or the failure that says there is none."""
    left = deadline - time.monotonic()
    if left <= 0:
        raise NoAnswer("the server at %s did not answer in time" % endpoint)
    return left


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
    parser.add_argument(
        "--max-body", type=int, default=DEFAULT_MAX_BODY, help="the largest answer"
    )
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
            arguments.max_body,
        )
    except ValueError as error:
        print(str(error), file=sys.stderr)
        return 2
    except NoAnswer as error:
        # The reason of the failure never holds the token: the token was
        # never in an argument.
        print(str(error), file=sys.stderr)
        return 4
    except (OSError, http.client.HTTPException) as error:
        # The reason of the failure never holds the token: the token was
        # never in an argument. Nor does it hold the url: only the server is
        # named, so a url that names a secret cannot leak it here.
        print(
            "the server at %s did not answer: %s" % (safe_endpoint(arguments.url), error),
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
