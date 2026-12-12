"""Authorize /owner/repo.git Smart HTTP requests before forwarding.

Accept ASCII branch names and explicit first-command capabilities. Leave
pack contents to Git and rewind the request after inspecting its commands.
"""

import re
from typing import BinaryIO

_CAPABILITY = re.compile(
    r"report-status(?:-v2)?|side-band-64k|quiet|atomic|ofs-delta|"
    r"object-format=sha(?:1|256)|(?:agent|session-id)=[A-Za-z0-9._+/-]{1,256}"
)
_MAX_PACKET = 4096
_MAX_COMMANDS = 128
_MAX_COMMAND_BYTES = 65536


def _check_ref(ref: str) -> None:
    if not ref.startswith("refs/heads/") or ref == "refs/heads/HEAD" or ".." in ref:
        raise ValueError("invalid branch")
    for part in ref.split("/")[2:]:
        if not re.fullmatch(r"[A-Za-z0-9_][A-Za-z0-9_.-]{0,254}", part) or part.lower().endswith(
            (".", ".lock")
        ):
            raise ValueError("unsafe branch component")


def _oid_size(capabilities: str) -> int:
    tokens = capabilities.removeprefix(" ").split(" ")
    names = {token.partition("=")[0].removesuffix("-v2") for token in tokens}
    if len(names) != len(tokens) or not all(map(_CAPABILITY.fullmatch, tokens)):
        raise ValueError("invalid or unsupported capabilities")
    return 64 if "object-format=sha256" in tokens else 40


def _check_commands(body: BinaryIO, exact: set[str], prefixes: tuple[str, ...]) -> None:
    seen = set()
    budget = _MAX_COMMAND_BYTES
    while True:
        header = body.read(4)
        # Git probes authentication with a flush-only POST before streaming a pack.
        if header == b"0000" and (seen or not body.read(1)):
            return
        if not re.fullmatch(rb"[0-9a-fA-F]{4}", header):
            raise ValueError("invalid packet header or missing flush")
        size = int(header, 16)
        budget -= size
        if not 5 <= size <= _MAX_PACKET or budget < 0 or len(seen) >= _MAX_COMMANDS:
            raise ValueError("invalid command list size")
        payload = body.read(size - 4)
        if len(payload) != size - 4:
            raise ValueError("truncated command")
        line, nul, caps = payload.decode("ascii").removesuffix("\n").partition("\0")
        if not seen:
            width = _oid_size(caps)
        elif nul:
            raise ValueError("capabilities after first command")
        old, new, ref = line.split(" ")
        if len(old) != width or len(new) != width or not re.fullmatch(r"[0-9a-fA-F]+", old + new):
            raise ValueError("invalid object id")
        if new == "0" * width:
            raise ValueError("branch deletion forbidden")
        _check_ref(ref)
        if ref in seen or (ref not in exact and not ref.startswith(prefixes)):
            raise ValueError("duplicate or unauthorized branch")
        seen.add(ref)


def authorize(
    repo: str,
    allowed_push_refs: list[str],
    method: str,
    target: str,
    content_type: str,
    body: BinaryIO,
) -> str:
    if not re.fullmatch(r"[A-Za-z0-9_-]+/[A-Za-z0-9_.-]+", repo) or repo.lower().endswith(
        (".", ".git")
    ):
        raise ValueError("invalid repository")
    root = f"/{repo}.git/"

    def matches(service: str) -> bool:
        if method == "GET":
            return target == root + "info/refs?service=" + service
        return (
            method == "POST"
            and target == root + service
            and content_type == f"application/x-{service}-request"
        )

    if matches("git-upload-pack"):
        return "fetch"
    if not allowed_push_refs or not matches("git-receive-pack"):
        raise ValueError("unauthorized Git request")
    exact, prefixes = set(), []
    for pattern in allowed_push_refs:
        if not isinstance(pattern, str):
            raise ValueError("invalid push rule")  # noqa: TRY004 - one error for all malformed rules
        if pattern.endswith("/*"):
            if pattern != "refs/heads/*":
                _check_ref(pattern[:-2])
            prefixes.append(pattern[:-1])
        else:
            _check_ref(pattern)
            exact.add(pattern)
    if method == "POST":
        try:
            body.seek(0)
            _check_commands(body, exact, tuple(prefixes))
        finally:
            body.seek(0)
    return "push"
