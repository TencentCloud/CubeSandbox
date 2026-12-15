#!/usr/bin/env python3
"""Reject AI-vendor attribution trailers that create GitHub co-author credit.

Allowed attribution (AGENTS.md):
    Assisted-by: AGENT_NAME:MODEL_VERSION
    Autonomously-by: AGENT_NAME:MODEL_VERSION

Rejected:
    Co-authored-by: Claude <noreply@anthropic.com>
    Co-authored-by: Cursor <cursoragent@cursor.com>
    Made-with: Cursor

Usage:
    check_ai_attribution.py <dir> [<dir> ...]

Every *.txt file in each directory is treated as one message; the file name is
used as the source label in the error output.  Exits 1 when a violation is
found.
"""

from __future__ import annotations

import re
import sys
from pathlib import Path

# Single-word product/vendor/agent names. Matched against the full co-author
# name only, so "Claude Dupont <claude.dupont@example.com>" is not rejected.
_EXACT_AI_NAMES = {
    "aider",
    "anthropic",
    "chatgpt",
    "claude",
    "cline",
    "codeium",
    "codex",
    "copilot",
    "cursor",
    "cursoragent",
    "devin",
    "deepseek",
    "gemini",
    "glm",
    "grok",
    "kimi",
    "llm",
    "openai",
    "qwen",
    "trae",
    "windsurf",
}

# Multi-word product names; matched as substrings of the co-author name.
_AI_PHRASES = (
    "claude code",
    "cursor agent",
    "github copilot",
    "grok build",
    "openai codex",
    "通义千问",
    "文心一言",
    "月之暗面",
)

# Vendor email domains that map to a GitHub account in the contributors graph.
_AI_DOMAINS = (
    "anthropic.com",
    "cursor.com",
    "openai.com",
    "x.ai",
    "deepseek.com",
    "moonshot.ai",
    "moonshot.cn",
    "zhipuai.cn",
    "bigmodel.cn",
    "minimax.io",
    "minimax.chat",
    "trae.ai",
    "codeium.com",
    "windsurf.com",
    "devin.ai",
    "cognition.ai",
    "sourcegraph.com",
    "tabnine.com",
    "augmentcode.com",
    "factory.ai",
    "all-hands.dev",
    "continue.dev",
)

_GPT_RE = re.compile(r"(?i)\bgpt[-\s_]?\d")
_TRAILER_RE = re.compile(r"^\s*([A-Za-z][A-Za-z0-9-]*):\s*(.*?)\s*$")
_EMAIL_RE = re.compile(r"<([^<>]+)>")
_COAUTHOR_KEYS = {"co-authored-by"}
_ALLOWED_KEYS = {"assisted-by", "autonomously-by"}
_OTHER_AI_KEYS = {
    "authored-with",
    "co-author",
    "coauthor",
    "contributed-by",
    "created-by",
    "generated-by",
    "made-with",
    "powered-by",
    "written-by",
}


def _is_ai_name(name: str) -> bool:
    normalized = " ".join(name.split()).lower()
    if not normalized:
        return False
    if normalized in _EXACT_AI_NAMES:
        return True
    if any(phrase in normalized for phrase in _AI_PHRASES):
        return True
    return bool(_GPT_RE.search(normalized))


def _is_ai_email(value: str) -> bool:
    match = _EMAIL_RE.search(value)
    if not match:
        return False
    email = match.group(1).strip().lower()
    domain = email.rsplit("@", 1)[-1]
    if domain in _AI_DOMAINS:
        return True
    # Copilot uses a github.com address; human co-authors use
    # users.noreply.github.com, which is deliberately not matched.
    local = email.rsplit("@", 1)[0]
    return domain == "github.com" and local in _EXACT_AI_NAMES


def _coauthor_identity(value: str) -> str:
    match = _EMAIL_RE.search(value)
    if match:
        return value[: match.start()].strip()
    return value.strip()


def _check_attribution_value(key: str, value: str) -> str | None:
    """Return an error message for a trailer value, or None when allowed."""
    if key in _COAUTHOR_KEYS:
        if _is_ai_name(_coauthor_identity(value)) or _is_ai_email(value):
            return (
                "AI-vendor co-author trailers are not allowed; they create "
                "GitHub co-author attribution. Use 'Assisted-by: AGENT:MODEL' "
                "or 'Autonomously-by: AGENT:MODEL' instead."
            )
        return None

    if key in _ALLOWED_KEYS:
        if "@" in value or "<" in value or ">" in value:
            return (
                "AI attribution trailers must not contain an email address; "
                "use 'AGENT_NAME:MODEL_VERSION'."
            )
        if not re.match(r"^[^:<>]+:\s*\S.*$", value):
            return (
                "AI attribution trailers must follow the "
                "'AGENT_NAME:MODEL_VERSION' format."
            )
        return None

    if key in _OTHER_AI_KEYS and (
        _is_ai_name(_coauthor_identity(value)) or _is_ai_email(value)
    ):
        return (
            "AI-vendor attribution trailers are not allowed; use "
            "'Assisted-by: AGENT:MODEL' or 'Autonomously-by: AGENT:MODEL'."
        )

    return None


def check_text(source: str, text: str) -> list[str]:
    errors: list[str] = []
    for lineno, line in enumerate(text.splitlines(), start=1):
        match = _TRAILER_RE.match(line)
        if not match:
            continue
        key = match.group(1).lower()
        value = match.group(2)
        error = _check_attribution_value(key, value)
        if error:
            errors.append(
                f"::error file={source},line={lineno}::"
                f"{source}:{lineno}: {line.strip()} — {error}"
            )
    return errors


def main(argv: list[str]) -> int:
    if len(argv) < 2:
        print(f"usage: {argv[0]} <dir> [<dir> ...]", file=sys.stderr)
        return 2

    errors: list[str] = []
    files = 0
    for directory in argv[1:]:
        root = Path(directory)
        if not root.is_dir():
            print(f"::error::{directory} is not a directory", file=sys.stderr)
            return 2
        for path in sorted(root.glob("*.txt")):
            files += 1
            errors.extend(
                check_text(path.stem, path.read_text(encoding="utf-8", errors="replace"))
            )

    if errors:
        for error in errors:
            print(error)
        print(
            f"\nAI attribution check failed: {len(errors)} violation(s) in "
            f"{files} message(s).",
            file=sys.stderr,
        )
        print(
            "Remove AI-vendor Co-authored-by trailers. Keep only:\n"
            "  Assisted-by: AGENT_NAME:MODEL_VERSION\n"
            "  Autonomously-by: AGENT_NAME:MODEL_VERSION",
            file=sys.stderr,
        )
        return 1

    print(f"AI attribution check passed ({files} message(s)).")
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv))
