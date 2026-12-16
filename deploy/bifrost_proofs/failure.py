"""The output of a failed command of a proof (issue #251).

A proof that fails has to say why. The answer of a command is two streams,
and the stream that carries the reason is not the stream that carries the
progress: a Docker Compose that fails writes the reason to stderr and the
progress to stdout, and a proof that keeps stdout only loses the reason.

So the output of a failed command is read here, once, for every proof:

  * both streams are kept and labelled, so the reason of a failure is
    never hidden by a progress line;
  * the text is redacted, always: a registry answer can carry a token and
    the log of a run must not publish a credential;
  * the complete redacted text reaches the log of the run, so the next
    person does not have to reconstruct the failure from a truncated
    detail;
  * the report of the proof keeps a bounded detail, so a report stays
    small and readable;
  * a run on GitHub Actions gets an annotation that names the proof that
    failed, the file of the proof and the command that reproduces it
    locally.
"""
import os
import re
import sys
from typing import Any, List, Optional, Tuple

# The number of characters of the output of a failed command that reach the
# log of the run. The log keeps the tail of the output: the reason of a
# failure of Docker is at the end of it, and the beginning of a long build
# log is of no use to the next person.
LOG_LIMIT = 10000

# The number of characters of the output of a failed command that reach the
# report of the proof. The report is the evidence of a run and stays small:
# the whole output is in the log of the run.
DETAIL_LIMIT = 400

# The number of characters of a URL that are read around the host of it, to
# find the userinfo of the URL. A userinfo of a private registry is short,
# and the window keeps the redaction of a long output linear.
USERINFO_WINDOW = 4096

# The words of a credential in the name of a variable, of a field or of a
# query parameter. The name of a credential is a compound name: a real
# variable is COMMANDCODE_API_KEY, MINIMAX_TOKEN_PLAN_KEY, GH_TOKEN or
# AWS_SECRET_ACCESS_KEY, and a signed URL carries X-Amz-Signature. A word
# boundary is therefore not the boundary of a credential name: an
# underscore is a word character, so \b never matches before the API_KEY
# of COMMANDCODE_API_KEY, and the name is looked for as a whole instead.
#
# The words are the segments of a name: a name that carries one of them
# names a credential. A word of a segment is bounded by a character that is
# not a letter and not a digit, so the AUTH of an author is not a
# credential, and the underscore of a compound name is a boundary. A name
# that ends with a credential word is a credential name too, even when it
# is written as one word: the rule is generous on purpose, because a secret
# must never be published because of a spelling.
CREDENTIAL_WORD = (
    r"API[_-]?KEY|ACCESS[_-]?KEY|SECRET[_-]?ACCESS[_-]?KEY|PRIVATE[_-]?KEY|"
    r"AUTHORIZATION|PASSWORD|PASSWD|PASS[_-]?WORD|PASSPHRASE|CREDENTIALS?|"
    r"TOKEN|SECRET|SIGNATURE|AUTH|PWD|KEY|SIG|PAT"
)

# A word that is bounded on both sides: the word of a segment of a name.
CREDENTIAL_WORD_SEGMENT = (
    r"(?<![A-Za-z0-9])(?:" + CREDENTIAL_WORD + r")(?![A-Za-z0-9])"
)

# A word at the end of a name, even when it is written as one word:
# MYTOKEN and GITHUBTOKEN are credentials too.
CREDENTIAL_WORD_TAIL = (
    r"(?:" + CREDENTIAL_WORD + r")(?![A-Za-z0-9])"
)

# The characters of the name of a variable, of a field or of a parameter.
NAME_CHARACTER = re.compile(r"[A-Za-z0-9_.-]")

# A credential word in the text of a command. The word is not followed by
# a letter and not by a digit, so the KEY of a monkey is not a credential
# word, and the word may be preceded by a letter, so the TOKEN of a
# MYTOKEN is one.
CREDENTIAL_WORD_IN_TEXT = re.compile(CREDENTIAL_WORD_TAIL, re.IGNORECASE)

# The schemes of an Authorization header. The scheme names the kind of the
# credential and not the credential itself, so it stays visible.
CREDENTIAL_SCHEMES = frozenset({
    "bearer", "basic", "digest", "negotiate", "apikey", "token",
})

def is_credential_name(name: str) -> bool:
    """Whether the name of a field, of a variable or of a parameter names a
    credential.

    The name is read as a whole and split on the separators of a compound
    name, so COMMANDCODE_API_KEY, MINIMAX_TOKEN_PLAN_KEY and X-Amz-Signature
    are recognized, and a word that only ends with a credential word
    (MYTOKEN) is recognized as well.
    """
    return bool(re.search(CREDENTIAL_WORD_SEGMENT, name, re.IGNORECASE)
                or re.search(CREDENTIAL_WORD_TAIL, name, re.IGNORECASE))


def combined_output(result: Any) -> str:
    """Both streams of a command, labelled, so a registry error in stderr
    is not hidden by a non-empty stdout.

    process.Result.output returns stdout when both streams are set, which
    would drop a failure reason Docker Compose writes to stderr. This keeps
    both streams without changing process.Result for the rest of the proofs.
    Empty streams yield the other one; when the two are identical the text
    is not duplicated.
    """
    stdout = (getattr(result, "stdout", "") or "").strip()
    stderr = (getattr(result, "stderr", "") or "").strip()
    if stdout and stderr:
        if stdout == stderr:
            return stdout
        return stdout + "\n---- stderr ----\n" + stderr
    return stdout or stderr or ""


def redact(text: str) -> str:
    """Remove the credentials from the answer of a command before it is
    logged or reported.

    A pull failure can carry a short-lived signed blob URL or a token query
    parameter. The report stores no credential, so the diagnostic log does
    not either. The host, path, status and error class stay visible, which
    is what distinguishes auth, rate limit, network and disk.

    The name of a credential is a compound name, and it is matched as a
    whole: the name of a variable of the environment, of a field of a
    document or of a parameter of a URL is looked for in the text, and
    the value that follows it is removed. A word boundary is not used:
    an underscore is a word character, so a boundary is absent before the
    API_KEY of COMMANDCODE_API_KEY, and the credential of a compound name
    would survive the redaction.
    """
    if not text:
        return ""
    redacted = text
    # 1. Credentials in URL userinfo: scheme://user:password@host keeps the
    #    scheme, user, host and path, but the password is removed.
    redacted = redact_userinfo(redacted)
    # 2. Authorization / Proxy-Authorization header, inline or at line
    #    start, including a quoted JSON field and Bearer/Basic/token
    #    credentials: keep the name and scheme, redact the credential.
    redacted = re.sub(
        r'(?i)((?:proxy-)?authorization"?\s*:\s*"?\s*'
        r'(?:bearer|basic|token|digest|negotiate|apikey)?\s*)'
        r'[^\s"\',;}&\]]+',
        r"\1<redacted>", redacted)
    # 3. A credential that is written as a token after the word that names
    #    it: Bearer, Basic, Digest or Negotiate.
    redacted = re.sub(
        r'(?i)\b(bearer|basic|digest|negotiate)\s+([A-Za-z0-9._~+/=\-]{8,})',
        r"\1 <redacted>", redacted)
    # 4. The tokens that are recognized by their own shape: the access key
    #    id of AWS, the tokens of GitHub.
    redacted = re.sub(
        r'\b(?:AKIA|ASIA|ABIA|ACCA|AIDA|AROA|AIPA|ANPA|ANVA|APKA)[A-Z0-9]{16}\b',
        "<redacted>", redacted)
    redacted = re.sub(r'\bgh[pousr]_[A-Za-z0-9]{16,}\b', "<redacted>", redacted)
    redacted = re.sub(r'\bgithub_pat_[A-Za-z0-9_]{20,}\b', "<redacted>", redacted)
    # 5. The fields of a document, the variables of the environment and the
    #    parameters of a URL that carry a credential.
    redacted = redact_fields(redacted)
    return redacted


def redact_userinfo(text: str) -> str:
    """Remove the password of a URL that carries one in its userinfo.

    A URL of a private registry carries the name of the user and its
    password before the host: scheme://user:password@host. The scheme, the
    user, the host and the path stay visible, and the password does not.

    The URL is found by its host and its userinfo and not by a pattern
    that matches a URL of an unknown length: a pattern of that kind
    backtracks on every position of a long output, and the redaction of
    the log of a failed Docker command would take minutes instead of
    milliseconds.
    """
    if not text:
        return text
    out = []
    index = 0
    for match in re.finditer(r"@", text):
        start = match.start()
        colon = text.rfind(":", max(0, start - USERINFO_WINDOW), start)
        if colon < 0:
            continue
        password = text[colon + 1:start]
        if not password or re.search(r"[/\\\s\"'@]", password):
            continue
        scheme = text.rfind("://", max(0, colon - USERINFO_WINDOW), colon)
        if scheme < 0:
            continue
        if not re.match(r"[A-Za-z]", text[scheme - 1] if scheme else ""):
            continue
        out.append(text[index:colon + 1])
        out.append("<redacted>")
        index = start
    out.append(text[index:])
    return "".join(out)


def redact_fields(text: str) -> str:
    """Remove the value of every field whose name names a credential.

    The name is matched as a whole and read with is_credential_name, so
    a compound name (COMMANDCODE_API_KEY, MINIMAX_TOKEN_PLAN_KEY,
    AWS_ACCESS_KEY_ID, X-Amz-Signature) is recognized and an ordinary
    name is not touched.

    The names are found by their credential word and are read around it,
    and not by a pattern that matches a name of an unknown length: a
    pattern of that kind backtracks on every position of a long output,
    and the redaction of the log of a failed Docker command would take
    minutes instead of milliseconds. The output of a failed command is
    long, and the proof has to answer while the operator waits.
    """
    if not text:
        return text
    out = []
    index = 0
    for start, end in _credential_names(text):
        if start < index:
            continue
        out.append(text[index:end])
        after = text[end:]
        separator = re.match(r"(\s*[\"']?\s*[:=]\s*)", after)
        if separator is None:
            index = end
            continue
        rest = after[separator.end(1):]
        quoted = re.match(r"([\"'])(.*?)\1", rest, re.DOTALL)
        if quoted is not None:
            length = quoted.end(0)
            scheme = ""
        else:
            bare = re.match(r"([^\s\"',;}&\]\[<>]+)", rest)
            if bare is None:
                index = end
                continue
            length = bare.end(0)
            scheme = bare.group(0).lower()
        # The scheme of a header is not a credential: the rule of the
        # header has already redacted the credential that follows it.
        if scheme in CREDENTIAL_SCHEMES:
            index = end
            continue
        out.append(separator.group(1))
        out.append("<redacted>")
        index = end + separator.end(1) + length
    out.append(text[index:])
    return "".join(out)


def _credential_names(text: str) -> List[Tuple[int, int]]:
    """The spans of the names of the text that name a credential.

    The name of a field is the run of the characters of a name around the
    credential word it carries, and the spans that touch are merged, so a
    name with two credential words is read once.
    """
    spans: List[Tuple[int, int]] = []
    for match in CREDENTIAL_WORD_IN_TEXT.finditer(text):
        start = match.start()
        while start > 0 and NAME_CHARACTER.match(text[start - 1]):
            start -= 1
        end = match.end()
        while end < len(text) and NAME_CHARACTER.match(text[end]):
            end += 1
        if not is_credential_name(text[start:end]):
            continue
        if spans and start <= spans[-1][1]:
            spans[-1] = (spans[-1][0], max(spans[-1][1], end))
        else:
            spans.append((start, end))
    return spans


def annotate(title: str, message: str, file: Optional[str] = None) -> None:
    """Mark the failure in the summary of a run of GitHub Actions.

    The annotation is the failure a reader of the run sees first, so it
    names the proof that failed and the command that reproduces it. It is
    written only on Actions: a proof that runs by hand writes the same
    text to its log and the annotation of Actions would be noise there.
    """
    if os.environ.get("GITHUB_ACTIONS") != "true":
        return
    # The message of an annotation is one line: the newlines of the text
    # are escaped, and a percent sign is escaped as well, because a
    # percent of the message would end the command of the workflow.
    text = message.replace("%", "%25").replace("\r", "%0D").replace("\n", "%0A")
    line = "::error title=%s" % title
    if file:
        line += ",file=%s" % file
    print(line + "::" + text, flush=True)


def caller_file(depth: int = 2) -> Optional[str]:
    """The path of the file that called the proof that failed.

    The annotation of a failure names the file of the proof, so the reader
    of the run lands on the place that failed. The path is relative to the
    directory the run works in, which is the root of the repository, so
    the annotation points at a file of the repository and not at a path of
    the machine of the runner.
    """
    try:
        frame = sys._getframe(depth)
    except ValueError:
        return None
    path = frame.f_code.co_filename
    try:
        return os.path.relpath(path)
    except ValueError:
        return path


def failure(proof: str, command: str, result: Any = None, detail: str = "",
            reproduce: str = "", file: Optional[str] = None) -> str:
    """The output of a failed command, and the detail the report keeps.

    The complete redacted output of the command reaches the log of the
    run, so the reason of the failure is never a truncated tail of the
    progress of a command. The answer of this call is the bounded detail
    the report of the proof keeps.
    """
    text = redact(combined_output(result) if result is not None else detail)
    print("---- %s failed: %s ----" % (proof, command), file=sys.stderr, flush=True)
    print(text[-LOG_LIMIT:], file=sys.stderr, flush=True)
    print("---- end of the output of %s ----" % proof, file=sys.stderr, flush=True)
    message = "%s failed: %s" % (proof, command)
    if text:
        message += "\n" + text[-2000:]
    if reproduce:
        message += "\nreproduce it with: %s" % reproduce
    annotate(proof, message, file if file is not None else caller_file())
    return text[-DETAIL_LIMIT:]
