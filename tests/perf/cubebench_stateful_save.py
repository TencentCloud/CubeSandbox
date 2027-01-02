#!/usr/bin/env python3
# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
"""Benchmark stateful concurrent Snapshot and Pause batches.

Each sandbox is pinned to one compute node and prepared, outside the measured
interval, with a durable 128 MiB root-disk file and a resident process holding
128 MiB of dirty anonymous memory.  Every worker polls remote readiness as soon
as its own API call returns.
"""

from __future__ import annotations

import argparse
import hashlib
import ipaddress
import json
import math
import os
import re
import shlex
import socket
import statistics
import subprocess
import sys
import tempfile
import threading
import time
import urllib.parse
import urllib.request
import uuid
from concurrent.futures import ThreadPoolExecutor
from decimal import Decimal, InvalidOperation
from pathlib import Path


class _SDK:
    def __getattr__(self, name):
        from cubesandbox import Sandbox as cls

        return getattr(cls, name)


Sandbox = _SDK()


MIB = 1024 * 1024
MAX_METRICS_BYTES = 8 * MIB
DEFAULT_METRICS_URL = "http://127.0.0.1:19092/metrics"
DEFAULT_LOCAL_CAPTURE_TIMING_DIR = Path("/run/cube-local-capture-timings")
UPLOAD_METRIC = "cubestor_backend_written_bytes_total"
UPLOAD_SAMPLE_RE = re.compile(
    rf"^{re.escape(UPLOAD_METRIC)}"
    r'(?:\{(?:[^"\\}]|"(?:\\.|[^"\\])*")*\})?'
    r"\s+(\S+)"
)
BARRIER_TIMEOUT_S = 60.0
MIN_SANDBOX_TTL_S = 3600
SETTLE_CLEANUP_TIMEOUT_S = 60.0


def percentile(values: list[float], percent: float) -> float | None:
    if not values:
        return None
    ordered = sorted(values)
    index = math.ceil(len(ordered) * percent / 100) - 1
    return ordered[max(0, min(len(ordered) - 1, index))]


def command_ok(sb, command: str, timeout: float):
    result = sb.commands.run(command, timeout=timeout)
    exit_code = getattr(result, "exit_code", 0)
    if exit_code not in (None, 0):
        stderr = getattr(result, "stderr", "")
        raise RuntimeError(f"guest command failed ({exit_code}): {stderr}")
    return result


def prepare_state(sb, size_mib: int, state_dir: str, timeout: float) -> None:
    """Write durable disk state and start a process holding anonymous memory."""
    deadline = time.monotonic() + timeout
    prefix = f"{state_dir.rstrip('/')}/cubebench-{uuid.uuid4().hex}"
    memory_bytes = size_mib * MIB
    holder = (
        "import os,pathlib,time; "
        f"b=os.urandom({memory_bytes}); "
        f"pathlib.Path({str(prefix + '.ready')!r}).write_text('ready'); "
        "time.sleep(86400)"
    )
    command = (
        "set -eu; "
        f"mkdir -p {shlex.quote(state_dir)}; "
        f"rm -f {shlex.quote(prefix)}.*; "
        f"dd if=/dev/urandom of={shlex.quote(prefix + '.disk')} "
        f"bs=1M count={size_mib} iflag=fullblock conv=fsync status=none; "
        f"nohup python3 -c {shlex.quote(holder)} </dev/null >/dev/null 2>&1 & "
        f"echo $! >{shlex.quote(prefix + '.pid')}"
    )
    command_ok(sb, command, timeout)

    probe = (
        f'pid="$(cat {shlex.quote(prefix + ".pid")} 2>/dev/null || true)"; '
        f'if test -s {shlex.quote(prefix + ".ready")} '
        '&& [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null; then '
        "echo ready; "
        'elif [ -n "$pid" ] && ! kill -0 "$pid" 2>/dev/null; then '
        "echo dead; "
        "else echo pending; fi"
    )
    while True:
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            raise TimeoutError(f"state holder did not become ready: {sb.sandbox_id}")
        probe_timeout = min(10.0, max(1.0, remaining))
        try:
            result = command_ok(sb, probe, probe_timeout)
        except Exception:  # noqa: BLE001 - transient SDK command errors are retried
            if time.monotonic() >= deadline:
                raise TimeoutError(
                    f"state holder did not become ready: {sb.sandbox_id}"
                )
            time.sleep(min(0.2, max(0.0, deadline - time.monotonic())))
            continue

        state = getattr(result, "stdout", "").strip()
        if state == "ready":
            return
        if state == "dead":
            raise RuntimeError(
                f"state holder exited before becoming ready: {sb.sandbox_id}"
            )
        now = time.monotonic()
        if now >= deadline:
            raise TimeoutError(f"state holder did not become ready: {sb.sandbox_id}")
        time.sleep(min(0.2, max(0.0, deadline - now)))


def mysql(sql: str) -> list[list[str]]:
    container = os.environ.get("CUBE_MYSQL_CONTAINER", "cube-sandbox-mysql")
    proc = subprocess.run(
        [
            "docker",
            "exec",
            "-i",
            container,
            "sh",
            "-c",
            'MYSQL_PWD="$MYSQL_PASSWORD" exec mysql -u"$MYSQL_USER" "$MYSQL_DATABASE" -N -B',
        ],
        input=sql + ";\n",
        capture_output=True,
        text=True,
        timeout=30,
        check=False,
    )
    if proc.returncode:
        raise RuntimeError(f"mysql query failed: {proc.stderr.strip()}")
    return [line.split("\t") for line in proc.stdout.splitlines() if line]


def safe_id(value: str) -> str:
    if not value or any(
        c not in "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_.:-"
        for c in value
    ):
        raise ValueError(f"invalid identifier: {value!r}")
    return value


def _remote_status_from_rows(rows: list[list[str]], request_id: str) -> str:
    if not rows:
        return ""
    row = rows[0] + ["", ""]
    backend = row[0].strip().lower()
    remote_status = row[1].strip().lower()
    if not remote_status and backend == "xfs":
        raise RuntimeError(
            f"remote publication unavailable for local-only backend {backend!r}: {request_id}"
        )
    return remote_status


def snapshot_remote_status(snapshot_id: str) -> str:
    rows = mysql(
        "SELECT backend, remote_status FROM t_cube_snapshot "
        f"WHERE snapshot_id='{safe_id(snapshot_id)}' LIMIT 1"
    )
    return _remote_status_from_rows(rows, snapshot_id)


def pause_remote_status_by_sandbox(sandbox_id: str) -> str:
    rows = mysql(
        "SELECT backend, remote_status FROM t_cube_pause_snapshot "
        f"WHERE sandbox_id='{safe_id(sandbox_id)}' ORDER BY id DESC LIMIT 1"
    )
    return _remote_status_from_rows(rows, sandbox_id)


def pause_timing_inventory(timing_dir: Path | None, sandbox_id: str) -> set[Path]:
    if timing_dir is None:
        return set()
    digest = hashlib.sha256(sandbox_id.encode()).hexdigest()
    return set(timing_dir.glob(f"pause-sandbox-{digest}-*.json"))


def _validate_local_capture_timing(
    value,
    operation: str,
    path: Path,
    *,
    sandbox_id: str,
    snapshot_id: str = "",
) -> dict:
    if not isinstance(value, dict):
        raise TypeError(f"local capture timing is not a JSON object: {path}")
    if "schema_version" in value and value["schema_version"] != 1:
        raise RuntimeError(
            f"unsupported local capture timing schema_version={value['schema_version']!r}: {path}"
        )
    if value.get("operation") != operation:
        raise RuntimeError(f"local capture timing operation mismatch: {path}")
    recorded_snap = value.get("snapshot_id")
    if not isinstance(recorded_snap, str) or not recorded_snap:
        raise RuntimeError(f"local capture timing missing snapshot_id: {path}")
    safe_id(recorded_snap)
    if snapshot_id and recorded_snap != snapshot_id:
        raise RuntimeError(
            f"local capture timing snapshot correlation mismatch: {path}"
        )
    if value.get("sandbox_id") != sandbox_id:
        raise RuntimeError(
            f"local capture sandbox correlation mismatch for {recorded_snap}: {path}"
        )
    if value.get("success") is not True:
        raise RuntimeError(
            f"local capture failed: {value.get('error', 'unknown error')}"
        )
    duration = value.get("local_capture_ms")
    if (
        isinstance(duration, bool)
        or not isinstance(duration, (int, float))
        or not math.isfinite(duration)
        or duration < 0
    ):
        raise RuntimeError(f"invalid local_capture_ms={duration!r}: {path}")
    return value


def local_capture_timing(
    timing_dir: Path | None, operation: str, snapshot_id: str, *, sandbox_id: str
) -> dict | None:
    if timing_dir is None:
        return None
    if operation not in ("snapshot", "pause"):
        raise ValueError(f"unsupported local capture operation: {operation!r}")
    path = timing_dir / f"{operation}-{safe_id(snapshot_id)}.json"
    try:
        raw = path.read_text()
    except FileNotFoundError:
        print(
            f"WARN: local capture timing missing for {operation} {snapshot_id} ({path}); "
            "leaving local_capture_ms blank",
            file=sys.stderr,
        )
        return None
    try:
        value = json.loads(raw)
    except json.JSONDecodeError as exc:
        raise RuntimeError(
            f"invalid local capture timing JSON: {path}: {exc}"
        ) from exc
    return _validate_local_capture_timing(
        value, operation, path, sandbox_id=sandbox_id, snapshot_id=snapshot_id
    )


def _local_ips() -> set[str]:
    ips: set[str] = set()
    try:
        proc = subprocess.run(
            ["ip", "-o", "addr", "show"],
            capture_output=True,
            text=True,
            timeout=5,
            check=False,
        )
        if proc.returncode == 0:
            for line in proc.stdout.splitlines():
                parts = line.split()
                for idx, token in enumerate(parts):
                    if token in ("inet", "inet6") and idx + 1 < len(parts):
                        ips.add(parts[idx + 1].split("/", 1)[0])
            if ips:
                return ips
    except OSError:
        pass
    try:
        proc = subprocess.run(
            ["hostname", "-I"],
            capture_output=True,
            text=True,
            timeout=5,
            check=False,
        )
        if proc.returncode == 0:
            ips.update(proc.stdout.split())
    except OSError:
        pass
    return ips


def is_local_node_ip(node_ip: str) -> bool:
    if node_ip.strip().lower() == "localhost":
        return True
    try:
        addr = ipaddress.ip_address(node_ip)
    except ValueError:
        return False
    if addr.is_loopback:
        return True
    local = _local_ips()
    if local:
        return str(addr) in local
    family = socket.AF_INET6 if addr.version == 6 else socket.AF_INET
    try:
        with socket.socket(family, socket.SOCK_DGRAM) as sock:
            sock.bind((str(addr), 0))
        return True
    except OSError:
        return False


def wait_backend_quiet(
    metrics_url: str,
    quiet_seconds: float,
    timeout: float,
    poll_interval: float,
) -> None:
    """Wait until backend writes remain unchanged for a full quiet window."""
    if not metrics_url:
        time.sleep(quiet_seconds)
        return
    deadline = time.monotonic() + timeout
    previous = uploaded_bytes(metrics_url)
    if previous is None:
        raise RuntimeError("Cubestor written-byte metric unavailable during quiet check")
    quiet_since = time.monotonic()
    while True:
        now = time.monotonic()
        if now >= deadline:
            raise TimeoutError(
                f"backend writes did not remain idle for {quiet_seconds:g}s "
                f"within {timeout:g}s"
            )
        sleep_s = max(
            0.0,
            min(poll_interval, deadline - now, quiet_seconds - (now - quiet_since)),
        )
        time.sleep(sleep_s)
        scrape_started = time.monotonic()
        current = uploaded_bytes(metrics_url)
        if current is None:
            raise RuntimeError("Cubestor written-byte metric unavailable during quiet check")
        sampled_at = time.monotonic()
        if current != previous:
            previous = current
            quiet_since = sampled_at
        elif scrape_started - quiet_since >= quiet_seconds:
            return


def resolve_metrics_url(metrics_url: str | None, node_ip: str) -> str:
    """Resolve the Cubestor Prometheus endpoint safely for single- and multi-node runs.

    When --metrics-url is omitted, only default to local 127.0.0.1:19092 if the
    pinned node IP belongs to this host; otherwise leave upload bytes unavailable
    so a control-node daemon is not mistaken for the remote compute node.
    """
    if metrics_url is not None:
        return metrics_url
    if is_local_node_ip(node_ip):
        return DEFAULT_METRICS_URL
    print(
        f"WARN: pinned node {node_ip} is not local and --metrics-url was not set; "
        "uploaded bytes will be left blank (set CUBE_BENCH_CUBESTOR_METRICS_URL "
        "to the compute node's Cubestor /metrics endpoint to record them)",
        file=sys.stderr,
    )
    return ""


def resolve_local_capture_timing_dir(
    timing_dir: str | None, node_ip: str
) -> Path | None:
    """Resolve Cubelet local capture timing directory safely for single- and multi-node runs.

    When --local-capture-timing-dir is omitted, only inspect the local host when
    --node-ip belongs to this host so a control-node directory is never mistaken
    for a remote compute node. Pass empty string to disable explicitly.
    """
    if timing_dir is not None:
        stripped = timing_dir.strip()
        if not stripped:
            return None
        path = Path(stripped)
        if not path.is_absolute():
            raise ValueError("--local-capture-timing-dir must be an absolute path")
        return path
    if is_local_node_ip(node_ip):
        env_dir = os.environ.get("CUBE_LOCAL_CAPTURE_TIMING_DIR", "").strip()
        if env_dir:
            path = Path(env_dir)
            if path.is_absolute():
                return path
            print(
                f"WARN: ignoring relative CUBE_LOCAL_CAPTURE_TIMING_DIR={env_dir!r}; "
                "local capture will be left blank",
                file=sys.stderr,
            )
            return None
        return DEFAULT_LOCAL_CAPTURE_TIMING_DIR
    print(
        f"WARN: pinned node {node_ip} is not local and --local-capture-timing-dir was not set; "
        "local capture will be left blank (configure CUBE_LOCAL_CAPTURE_TIMING_DIR on the "
        "compute node and pass CUBE_BENCH_LOCAL_CAPTURE_TIMING_DIR if accessible locally)",
        file=sys.stderr,
    )
    return None


def public_url(url: str) -> str:
    parsed = urllib.parse.urlsplit(url)
    host = parsed.hostname or ""
    if ":" in host and not host.startswith("["):
        host = f"[{host}]"
    if parsed.port:
        host += f":{parsed.port}"
    return urllib.parse.urlunsplit((parsed.scheme, host, parsed.path, "", ""))


def uploaded_bytes(url: str) -> int | None:
    if not url:
        return None
    parsed = urllib.parse.urlsplit(url)
    if parsed.scheme not in ("http", "https") or not parsed.hostname:
        print(
            f"WARN: unsupported metrics URL {public_url(url)!r}; only http/https endpoints are allowed",
            file=sys.stderr,
        )
        return None
    try:
        with urllib.request.urlopen(url, timeout=5) as response:
            raw = response.read(MAX_METRICS_BYTES + 1)
        if len(raw) > MAX_METRICS_BYTES:
            raise RuntimeError("metrics response exceeds 8 MiB")
        body = raw.decode("utf-8", "replace")
        total = Decimal(0)
        found = False
        for line in body.splitlines():
            match = UPLOAD_SAMPLE_RE.match(line)
            if not match:
                continue
            try:
                value = Decimal(match.group(1))
            except InvalidOperation:
                continue
            if not value.is_finite():
                continue
            total += value
            found = True
        return int(total.to_integral_value()) if found else None
    except Exception as exc:  # noqa: BLE001 - metric failures degrade to unavailable
        print(
            f"WARN: cannot read upload metric from {public_url(url)}: {type(exc).__name__}",
            file=sys.stderr,
        )
        return None


def wait_remote_ready(
    status_fn, request_id: str, row: dict, deadline: float, poll_s: float
) -> None:
    intervals: list[float] = []
    previous = time.monotonic()
    try:
        while True:
            status = status_fn(request_id)
            now = time.monotonic()
            if status == "ready":
                row["remote_ready_s"] = now
                row["remote_ready_at_ms"] = now * 1000
                row["remote_ready_ms"] = (now - row["call_started_s"]) * 1000
                row["post_return_wait_ms"] = (now - row["api_returned_s"]) * 1000
                return
            if status == "failed":
                raise RuntimeError(f"remote publication failed: {request_id}")
            if now >= deadline:
                raise TimeoutError(
                    f"remote publication timed out: {request_id} ({status})"
                )
            time.sleep(min(poll_s, max(0.0, deadline - now)))
            current = time.monotonic()
            intervals.append((current - previous) * 1000)
            previous = current
    finally:
        row["poll_intervals_ms"] = intervals


def wait_remote_settled(snapshot_id: str, timeout: float, poll_s: float) -> None:
    """Wait briefly for async remote publish to settle before deleting a snapshot.

    CubeMaster rejects DeleteSnapshot with 130409 Conflict while remote_status
    is still pending or inprogress.
    """
    deadline = time.monotonic() + timeout
    while True:
        try:
            status = snapshot_remote_status(snapshot_id)
        except Exception:  # noqa: BLE001 - cleanup must still attempt delete
            return
        if status in ("", "ready", "failed"):
            return
        now = time.monotonic()
        if now >= deadline:
            print(
                f"WARN: snapshot {snapshot_id} remote_status={status!r} did not settle before delete",
                file=sys.stderr,
            )
            return
        time.sleep(min(poll_s, max(0.0, deadline - now)))


def is_timeout_error(exc: Exception) -> bool:
    if isinstance(exc, TimeoutError):
        return True
    text = repr(exc).lower()
    return any(
        needle in text
        for needle in ("timeout", "timed out", "http 408", "deadline exceeded")
    )


def summarize(values: list[float]) -> dict:
    return {
        "avg": statistics.mean(values) if values else None,
        "p95": percentile(values, 95),
        "max": max(values) if values else None,
    }


def save_result(path: Path, result: dict) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    fd, tmp_name = tempfile.mkstemp(
        prefix=f".{path.name}.", suffix=".tmp", dir=path.parent
    )
    tmp = Path(tmp_name)
    try:
        with os.fdopen(fd, "w") as stream:
            json.dump(result, stream, indent=2)
            stream.write("\n")
        os.replace(tmp, path)
    finally:
        tmp.unlink(missing_ok=True)


def run_batch(args, operation: str, concurrency: int) -> dict:
    rows = [
        {"index": i, "poll_interval_ms": args.poll_interval * 1000}
        for i in range(concurrency)
    ]
    sandboxes: list = [None] * concurrency
    sandbox_ttl = max(
        MIN_SANDBOX_TTL_S,
        math.ceil(args.setup_timeout + args.ready_timeout + 300),
    )

    def setup(i: int) -> None:
        sb = Sandbox.create(
            args.template,
            timeout=sandbox_ttl,
            distribution_scope=[args.node_ip],
        )
        sandboxes[i] = sb
        rows[i]["sandbox_id"] = sb.sandbox_id
        prepare_state(sb, args.state_mib, args.state_dir, args.setup_timeout)

    def cleanup_one(row: dict, sb) -> None:
        if sb is None:
            return
        try:
            sb.kill()
        except Exception as exc:  # noqa: BLE001 - SDK/cleanup failures must be recorded
            row.setdefault("cleanup_errors", []).append(f"kill {sb.sandbox_id}: {exc}")
            print(
                f"WARN: cleanup kill failed for {sb.sandbox_id}: {exc}",
                file=sys.stderr,
            )
        snapshot_id = row.get("snapshot_id")
        if snapshot_id:
            if row.get("status") != "success":
                try:
                    wait_remote_settled(
                        snapshot_id,
                        min(args.ready_timeout, SETTLE_CLEANUP_TIMEOUT_S),
                        args.poll_interval,
                    )
                except Exception as exc:  # noqa: BLE001 - deletion must still be attempted
                    row.setdefault("cleanup_errors", []).append(
                        f"snapshot settle {snapshot_id}: {exc}"
                    )
                    print(
                        f"WARN: cleanup snapshot settle failed for {snapshot_id}: {exc}",
                        file=sys.stderr,
                    )
            try:
                Sandbox.delete_snapshot(snapshot_id)
            except Exception as exc:  # noqa: BLE001 - SDK/cleanup failures must be recorded
                row.setdefault("cleanup_errors", []).append(
                    f"snapshot delete {snapshot_id}: {exc}"
                )
                print(
                    f"WARN: cleanup snapshot delete failed for {snapshot_id}: {exc}",
                    file=sys.stderr,
                )

    # Neither sandbox creation nor state preparation is part of save timing.
    try:
        with ThreadPoolExecutor(max_workers=concurrency) as pool:
            futures = [pool.submit(setup, i) for i in range(concurrency)]
            for i, future in enumerate(futures):
                try:
                    future.result()
                except Exception as exc:  # noqa: BLE001 - SDK/setup failures must be recorded
                    rows[i]["status"] = "failed"
                    rows[i]["failure_kind"] = "failed"
                    rows[i]["failure_stage"] = "setup"
                    rows[i]["error"] = repr(exc)
                    print(
                        f"WARN: {operation} c={concurrency} req={i} setup failed: {exc}",
                        file=sys.stderr,
                    )

        if any(row.get("error") for row in rows):
            for row in rows:
                if not row.get("error"):
                    row["status"] = "failed"
                    row["failure_kind"] = "failed"
                    row["failure_stage"] = "setup"
                    row["error"] = "batch cancelled because peer setup failed"
            return finish_batch(args, operation, concurrency, rows, None, None)

        # State preparation performs durable writes. Establish a fresh quiet
        # window after setup so delayed writeback cannot enter the save delta.
        wait_backend_quiet(
            args.metrics_url,
            args.quiet_seconds,
            args.quiet_timeout,
            args.quiet_poll_interval,
        )
        barrier = threading.Barrier(concurrency + 1)
        metric_started_s = time.monotonic()
        metric_before = uploaded_bytes(args.metrics_url)
        if args.metrics_url and metric_before is None:
            raise RuntimeError("Cubestor written-byte metric unavailable before save batch")

        def save(i: int) -> None:
            row, sb = rows[i], sandboxes[i]
            timing_before: set[Path] = set()
            if operation == "pause":
                # Snapshot existing pause timing files outside the measured window.
                timing_before = pause_timing_inventory(
                    args.local_capture_timing_dir, sb.sandbox_id
                )
            try:
                barrier.wait(timeout=BARRIER_TIMEOUT_S)
            except threading.BrokenBarrierError as exc:
                row["status"] = "failed"
                row["failure_kind"] = "failed"
                row["failure_stage"] = "barrier"
                row["error"] = repr(exc)
                return

            started = time.monotonic()
            row["call_started_s"] = started
            row["call_started_at_ms"] = started * 1000
            try:
                timing: dict | None = None
                if operation == "snapshot":
                    result = sb.create_snapshot(
                        name="stateful-" + uuid.uuid4().hex[:12]
                    )
                    returned = time.monotonic()
                    request_id = result.snapshot_id
                    row["snapshot_id"] = request_id
                    status_fn = snapshot_remote_status
                else:
                    # Measure the POST boundary, matching create_snapshot(). The
                    # paused-state and remote-publication waits belong to readiness,
                    # not API-return latency.
                    sb.pause(wait=False)
                    returned = time.monotonic()
                    request_id = sb.sandbox_id
                    status_fn = pause_remote_status_by_sandbox
                row["api_returned_s"] = returned
                row["api_returned_at_ms"] = returned * 1000
                row["api_latency_ms"] = (returned - started) * 1000
                wait_remote_ready(
                    status_fn,
                    request_id,
                    row,
                    started + args.ready_timeout,
                    args.poll_interval,
                )
                if operation == "snapshot":
                    timing = local_capture_timing(
                        args.local_capture_timing_dir,
                        operation,
                        request_id,
                        sandbox_id=sb.sandbox_id,
                    )
                elif args.local_capture_timing_dir is not None:
                    created = (
                        pause_timing_inventory(
                            args.local_capture_timing_dir, sb.sandbox_id
                        )
                        - timing_before
                    )
                    if len(created) == 1:
                        timing_path = created.pop()
                        try:
                            raw_timing = json.loads(timing_path.read_text())
                        except json.JSONDecodeError as exc:
                            raise RuntimeError(
                                f"invalid local capture timing JSON: {timing_path}: {exc}"
                            ) from exc
                        timing = _validate_local_capture_timing(
                            raw_timing,
                            "pause",
                            timing_path,
                            sandbox_id=sb.sandbox_id,
                        )
                    elif len(created) > 1:
                        raise RuntimeError(
                            f"pause timing correlation expected one immutable record for "
                            f"{sb.sandbox_id}, got {len(created)}"
                        )
                    else:
                        print(
                            f"WARN: local capture timing missing for pause {sb.sandbox_id}; "
                            "leaving local_capture_ms blank",
                            file=sys.stderr,
                        )
                if timing is not None:
                    row["local_capture_ms"] = float(timing["local_capture_ms"])
                    row["local_capture_request_id"] = timing.get("request_id", "")
                    row["local_capture_snapshot_id"] = timing["snapshot_id"]
                else:
                    row["local_capture_ms"] = None
                row["status"] = "success"
            except Exception as exc:  # noqa: BLE001 - SDK/save failures must be recorded
                kind = "timeout" if is_timeout_error(exc) else "failed"
                row["status"] = kind
                row["failure_kind"] = kind
                row["failure_stage"] = "save"
                row["error"] = repr(exc)
                print(
                    f"WARN: {operation} c={concurrency} req={i} {kind}: {exc}",
                    file=sys.stderr,
                )

        with ThreadPoolExecutor(max_workers=concurrency) as pool:
            futures = [pool.submit(save, i) for i in range(concurrency)]
            try:
                barrier.wait(timeout=BARRIER_TIMEOUT_S)
            except BaseException:
                barrier.abort()
                raise
            for future in futures:
                future.result()

        metric_after = uploaded_bytes(args.metrics_url)
        metric_finished_s = time.monotonic()
        if args.metrics_url and metric_after is None:
            raise RuntimeError("Cubestor written-byte metric unavailable after save batch")
        if (
            metric_before is not None
            and metric_after is not None
            and metric_after < metric_before
        ):
            raise RuntimeError(
                f"{UPLOAD_METRIC} decreased during save batch "
                f"({metric_before} -> {metric_after}; counter reset)"
            )
        return finish_batch(
            args,
            operation,
            concurrency,
            rows,
            metric_before,
            metric_after,
            metric_started_s,
            metric_finished_s,
        )
    finally:
        primary_failed = sys.exc_info()[0] is not None
        # Cleanup happens after all measured timestamps and metric reads.
        with ThreadPoolExecutor(max_workers=concurrency) as pool:
            cleanup_futures = [
                pool.submit(cleanup_one, row, sb) for row, sb in zip(rows, sandboxes)
            ]
            for future in cleanup_futures:
                future.result()
        cleanup_errors = [
            error
            for row in rows
            for error in row.get("cleanup_errors", [])
        ]
        if cleanup_errors:
            msg = "cleanup failed: " + "; ".join(cleanup_errors)
            if not primary_failed:
                raise RuntimeError(msg)
            print(f"WARN: {msg}", file=sys.stderr)


def _row_remote_ready_s(row: dict) -> float | None:
    if "remote_ready_s" in row and row["remote_ready_s"] is not None:
        return row["remote_ready_s"]
    if "remote_ready_at_ms" in row and row["remote_ready_at_ms"] is not None:
        return row["remote_ready_at_ms"] / 1000
    return None


def finish_batch(
    args,
    operation: str,
    concurrency: int,
    rows: list[dict],
    before,
    after,
    metric_started_s: float | None = None,
    metric_finished_s: float | None = None,
) -> dict:
    success = [row for row in rows if row.get("status") == "success"]
    failed = sum(row.get("failure_kind") == "failed" for row in rows)
    timed_out = sum(row.get("failure_kind") == "timeout" for row in rows)
    complete = len(success) == concurrency
    first_started = min(
        (r["call_started_s"] for r in rows if "call_started_s" in r), default=None
    )
    last_api = max(
        (r["api_returned_s"] for r in success if "api_returned_s" in r), default=None
    )
    ready_times = [
        ts for r in success if (ts := _row_remote_ready_s(r)) is not None
    ]
    last_ready = max(ready_times, default=None)
    api_batch_ms = (
        (last_api - first_started) * 1000
        if complete and first_started is not None and last_api is not None
        else None
    )
    ready_batch_ms = (
        (last_ready - first_started) * 1000
        if complete and first_started is not None and last_ready is not None
        else None
    )
    delta = (
        after - before
        if complete and before is not None and after is not None and after >= before
        else None
    )
    api_values = [r["api_latency_ms"] for r in success]
    ready_values = [r["remote_ready_ms"] for r in success]
    wait_values = [r["post_return_wait_ms"] for r in success]
    local_values = [
        r["local_capture_ms"]
        for r in success
        if r.get("local_capture_ms") is not None
    ]
    return {
        "operation": operation,
        "concurrency": concurrency,
        "requested": concurrency,
        "success": len(success),
        "failed": failed,
        "timed_out": timed_out,
        "complete": complete,
        "api_batch_ms": api_batch_ms,
        "remote_ready_batch_ms": ready_batch_ms,
        "api_throughput_s": (
            concurrency * 1000 / api_batch_ms
            if api_batch_ms is not None and api_batch_ms > 0
            else None
        ),
        "remote_ready_throughput_s": (
            concurrency * 1000 / ready_batch_ms
            if ready_batch_ms is not None and ready_batch_ms > 0
            else None
        ),
        "upload_metric_before_bytes": before,
        "upload_metric_after_bytes": after,
        "uploaded_bytes": delta,
        "upload_metric_started_at_ms": (
            metric_started_s * 1000 if metric_started_s is not None else None
        ),
        "upload_metric_finished_at_ms": (
            metric_finished_s * 1000 if metric_finished_s is not None else None
        ),
        "api_latency_ms": summarize(api_values),
        "remote_ready_ms": summarize(ready_values),
        "post_return_wait_ms": summarize(wait_values),
        "requests": rows,
        "poll_interval_ms": args.poll_interval * 1000,
        "local_capture_ms": summarize(local_values),
        "local_capture_note": (
            "Cubelet monotonic duration through local package/catalog completion, before remote publish"
            if local_values
            else "unavailable without request-correlated Cubelet local capture timings"
        ),
    }


def fmt(value, suffix: str = "") -> str:
    return "-" if value is None else f"{value:.1f}{suffix}"


def print_row(batch: dict) -> None:
    api = batch["api_latency_ms"]
    ready = batch["remote_ready_ms"]
    wait = batch["post_return_wait_ms"]
    local = batch["local_capture_ms"]
    fields = [
        str(batch["concurrency"]),
        batch["operation"].title(),
        str(batch["success"]),
        str(batch["failed"]),
        str(batch["timed_out"]),
        fmt(api["avg"], "ms"),
        fmt(api["p95"], "ms"),
        fmt(ready["avg"], "ms"),
        fmt(ready["p95"], "ms"),
        fmt(wait["avg"], "ms"),
        fmt(batch["api_batch_ms"], "ms"),
        fmt(batch["remote_ready_batch_ms"], "ms"),
        fmt(batch["api_throughput_s"], "/s"),
        fmt(batch["remote_ready_throughput_s"], "/s"),
        str(batch["uploaded_bytes"]) if batch["uploaded_bytes"] is not None else "-",
        fmt(local["avg"], "ms")
    ]
    print(" ".join(fields), flush=True)


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("template")
    parser.add_argument("--node-ip", required=True)
    parser.add_argument("--concurrency", type=int, nargs="+", default=[1, 2, 4, 8, 16])
    parser.add_argument("--state-mib", type=int, default=128)
    parser.add_argument("--state-dir", default="/var/tmp/cubebench-state")
    parser.add_argument("--poll-interval", type=float, default=0.3)
    parser.add_argument("--ready-timeout", type=float, default=600)
    parser.add_argument("--setup-timeout", type=float, default=600)
    parser.add_argument("--quiet-seconds", type=float, default=5.0)
    parser.add_argument("--quiet-timeout", type=float, default=60.0)
    parser.add_argument("--quiet-poll-interval", type=float, default=1.0)
    parser.add_argument(
        "--local-capture-timing-dir",
        default=None,
        help=(
            "Cubelet request-correlated local capture timing directory on the pinned compute node. "
            f"Defaults to CUBE_LOCAL_CAPTURE_TIMING_DIR or {DEFAULT_LOCAL_CAPTURE_TIMING_DIR} "
            "only when --node-ip is local; pass empty string to disable."
        ),
    )
    parser.add_argument(
        "--metrics-url",
        default=None,
        help=(
            "Cubestor Prometheus /metrics endpoint on the pinned compute node. "
            f"Defaults to {DEFAULT_METRICS_URL} when --node-ip is local; "
            "pass empty string to disable."
        ),
    )
    parser.add_argument("--out", required=True)
    args = parser.parse_args(argv)
    if (
        args.state_mib <= 0
        or not (args.poll_interval > 0 and math.isfinite(args.poll_interval))
        or not (args.ready_timeout > 0 and math.isfinite(args.ready_timeout))
        or not (args.setup_timeout > 0 and math.isfinite(args.setup_timeout))
        or not (args.quiet_seconds > 0 and math.isfinite(args.quiet_seconds))
        or not (args.quiet_timeout >= args.quiet_seconds and math.isfinite(args.quiet_timeout))
        or not (args.quiet_poll_interval > 0 and math.isfinite(args.quiet_poll_interval))
        or any(c <= 0 for c in args.concurrency)
    ):
        parser.error(
            "state size, polling/quiet intervals, timeouts, and concurrency must be finite and positive; quiet timeout must cover the quiet interval"
        )
    if not args.state_dir or not args.state_dir.startswith("/"):
        parser.error("--state-dir must be a non-empty absolute path")

    args.metrics_url = resolve_metrics_url(args.metrics_url, args.node_ip)
    if args.metrics_url:
        parsed_metrics = urllib.parse.urlsplit(args.metrics_url)
        if parsed_metrics.scheme not in ("http", "https") or not parsed_metrics.hostname:
            parser.error("--metrics-url must be an HTTP(S) URL with a host or empty")
    try:
        args.local_capture_timing_dir = resolve_local_capture_timing_dir(
            args.local_capture_timing_dir, args.node_ip
        )
    except ValueError as exc:
        parser.error(str(exc))

    config = {k: str(v) if isinstance(v, Path) else v for k, v in vars(args).items()}
    if config.get("metrics_url"):
        config["metrics_url"] = public_url(config["metrics_url"])
    result = {
        "suite": "stateful-concurrent-save",
        "started": time.strftime("%FT%T%z"),
        "config": config,
        "batches": [],
    }
    out = Path(args.out)
    rc = 0
    plans = [
        (operation, concurrency)
        for operation in ("snapshot", "pause")
        for concurrency in args.concurrency
    ]
    try:
        for index, (operation, concurrency) in enumerate(plans):
            print(f"RUN: {operation} concurrency={concurrency}", file=sys.stderr)
            batch = run_batch(args, operation, concurrency)
            result["batches"].append(batch)
            save_result(out, result)
            print_row(batch)
            if not batch["complete"]:
                rc = 1
            if index + 1 < len(plans):
                print("WAIT: establishing backend performance-idle window", file=sys.stderr)
                wait_backend_quiet(
                    args.metrics_url,
                    args.quiet_seconds,
                    args.quiet_timeout,
                    args.quiet_poll_interval,
                )
    finally:
        result["finished"] = time.strftime("%FT%T%z")
        save_result(out, result)
    return rc


if __name__ == "__main__":
    raise SystemExit(main())
