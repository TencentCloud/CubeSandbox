#!/usr/bin/env python3
# Copyright (c) 2027 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
"""Wait until Cubestor backend traffic remains idle for a quiet window."""

from __future__ import annotations

import argparse
import math
import re
import sys
import time
import urllib.parse
import urllib.request
from decimal import Decimal, InvalidOperation

MAX_METRICS_BYTES = 8 * 1024 * 1024
DEFAULT_METRICS = (
    "cubestor_backend_read_bytes_total",
    "cubestor_backend_written_bytes_total",
)


def public_url(url: str) -> str:
    parsed = urllib.parse.urlsplit(url)
    host = parsed.hostname or ""
    if ":" in host and not host.startswith("["):
        host = f"[{host}]"
    if parsed.port:
        host += f":{parsed.port}"
    return urllib.parse.urlunsplit((parsed.scheme, host, parsed.path, "", ""))


def _compile_patterns(names: tuple[str, ...]) -> tuple[tuple[str, re.Pattern[str]], ...]:
    return tuple(
        (
            name,
            re.compile(
                rf"^{re.escape(name)}"
                r'(?:\{(?:[^"\\}]|"(?:\\.|[^"\\])*")*\})?'
                r"\s+(\S+)(?:\s+\S+)?\s*$"
            ),
        )
        for name in names
    )


def metric_values(url: str, names: tuple[str, ...]) -> tuple[Decimal, ...]:
    parsed = urllib.parse.urlsplit(url)
    if parsed.scheme not in ("http", "https") or not parsed.hostname:
        raise ValueError("metrics URL must be HTTP(S) with a host")
    try:
        with urllib.request.urlopen(url, timeout=10) as response:
            raw = response.read(MAX_METRICS_BYTES + 1)
    except Exception as exc:  # noqa: BLE001 - sanitize URL credentials in scrape errors
        raise RuntimeError(
            f"failed to scrape metrics from {public_url(url)}: {type(exc).__name__}"
        ) from None
    if len(raw) > MAX_METRICS_BYTES:
        raise RuntimeError(f"metrics response from {public_url(url)} exceeds 8 MiB")
    text = raw.decode("utf-8", "replace")
    patterns = _compile_patterns(names)
    totals = {name: Decimal(0) for name in names}
    found = {name: False for name in names}
    for line in text.splitlines():
        if not line or line.startswith("#"):
            continue
        for name, pattern in patterns:
            match = pattern.match(line)
            if match:
                try:
                    value = Decimal(match.group(1))
                except InvalidOperation as exc:
                    raise ValueError(f"invalid metric value for {name}") from exc
                if not value.is_finite():
                    raise ValueError(f"non-finite metric value for {name}")
                totals[name] += value
                found[name] = True
                break
    missing = [name for name in names if not found[name]]
    if missing:
        raise RuntimeError("metrics missing: " + ", ".join(missing))
    return tuple(totals[name] for name in names)


def wait_quiet(
    url: str | None,
    quiet_seconds: float,
    timeout: float,
    poll_interval: float,
    names: tuple[str, ...] = DEFAULT_METRICS,
) -> None:
    """Require unchanged counters for quiet_seconds, or sleep when URL is absent."""
    if not url:
        time.sleep(quiet_seconds)
        return
    deadline = time.monotonic() + timeout
    previous = metric_values(url, names)
    quiet_since = time.monotonic()
    while True:
        now = time.monotonic()
        if now >= deadline:
            raise TimeoutError(
                f"Cubestor traffic did not remain idle for {quiet_seconds:g}s "
                f"within {timeout:g}s"
            )
        sleep_s = max(
            0.0,
            min(poll_interval, deadline - now, quiet_seconds - (now - quiet_since)),
        )
        time.sleep(sleep_s)
        scrape_started = time.monotonic()
        current = metric_values(url, names)
        sampled_at = time.monotonic()
        if current != previous:
            previous = current
            quiet_since = sampled_at
        elif scrape_started - quiet_since >= quiet_seconds:
            return


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--metrics-url", default="")
    parser.add_argument("--quiet-seconds", type=float, default=5.0)
    parser.add_argument("--timeout", type=float, default=60.0)
    parser.add_argument("--poll-interval", type=float, default=1.0)
    parser.add_argument("--metric", action="append", dest="metrics")
    args = parser.parse_args(argv)
    if any(
        not math.isfinite(value) or value <= 0
        for value in (args.quiet_seconds, args.timeout, args.poll_interval)
    ):
        parser.error("quiet seconds, timeout, and poll interval must be finite and positive")
    if args.timeout < args.quiet_seconds:
        parser.error("timeout must be at least quiet seconds")
    names = tuple(args.metrics or DEFAULT_METRICS)
    if any(not name or any(ch.isspace() for ch in name) for name in names):
        parser.error("metric names must be non-empty without whitespace")
    try:
        wait_quiet(
            args.metrics_url,
            args.quiet_seconds,
            args.timeout,
            args.poll_interval,
            names,
        )
    except Exception as exc:  # noqa: BLE001 - CLI reports all scrape/timeout failures
        print(f"ERROR: performance quiescence check failed: {exc}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
