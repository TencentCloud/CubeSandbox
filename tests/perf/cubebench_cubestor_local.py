#!/usr/bin/env python3
# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
"""Measure Cubestor local or cross-node lifecycle latency on CubeSandbox (ms).

Run directly on CUBE_CONTROL_NODE (for example c1). Control-plane readiness
queries use the local Docker MySQL container, and cross-node resume isolation
uses the local cubeopscli binary; no SSH access to compute nodes is required.

Local profile measures:
  - template: start sandbox from a cubestor template on origin
  - snapshot: create snapshots concurrently on origin and wait for remote_status=ready
  - fromsnap-local: start sandbox from a local snapshot on origin
  - pause-local: pause on origin, wait for remote_status=ready, and resume on origin

Cross-node profile (via cubebench_cubestor_cross_node.py) measures:
  - fromsnap-cold: create a fresh snapshot on origin, wait for remote_status=ready,
    and cold-start on target (warmups forced to 0)
  - pause-cross: pause on origin, wait for remote_status=ready, isolate non-target
    nodes temporarily via cubeopscli, and resume on target
"""

from __future__ import annotations

import argparse
from concurrent.futures import ThreadPoolExecutor
from contextlib import contextmanager, nullcontext
import ipaddress
import json
import math
import os
from pathlib import Path
import re
import shlex
import statistics
import subprocess
import time
import uuid


CONCURRENCY = (1, 5, 10)
SETTLE_LIMIT_S = 300
POLL_S = 0.3

SECTION_LABELS = {
    "template": "Template start",
    "snapshot": "Create snapshot",
    "fromsnap-local": "Local snapshot start",
    "pause-local": "Local pause and resume",
    "fromsnap-cold": "Cross-node cold start",
    "pause-cross": "Cross-node pause and resume",
}

SECTIONS_LOCAL = ("template", "snapshot", "fromsnap-local", "pause-local")
SECTIONS_CROSS = ("fromsnap-cold", "pause-cross")
DEFAULT_LOCAL_SECTION_WARMUPS = {"template": 1, "fromsnap-local": 1}

METRIC_LABELS = {
    "create_ms": "Create/start",
    "snapshot_ms": "Snapshot creation",
    "snapshot_share_ms": "Snapshot data ready",
    "snapshot_total_ready_ms": "Snapshot total ready",
    "pause_ms": "Pause",
    "pause_share_ms": "Paused data ready",
    "pause_total_ready_ms": "Pause total ready",
    "resume_ms": "Resume",
}


class _SDK:
    def __getattr__(self, name):
        from cubesandbox import Sandbox as cls

        return getattr(cls, name)


Sandbox = _SDK()


def nodes_from_env() -> dict[str, str]:
    """Parse CUBE_NODES (comma/whitespace separated name=ip pairs) into {name: ip}."""
    nodes: dict[str, str] = {}
    for item in re.split(r"[\s,]+", os.environ.get("CUBE_NODES", "").strip()):
        if not item:
            continue
        if "=" not in item:
            raise ValueError(f"Invalid CUBE_NODES entry (expected name=ip): {item!r}")
        name, ip = item.split("=", 1)
        nodes[name] = ip
    return nodes


def is_ip(value: str) -> bool:
    try:
        ipaddress.ip_address(value)
        return True
    except ValueError:
        return False


def resolve_node(node: str, nodes: dict[str, str]) -> tuple[str, str]:
    """Resolve a node name or IP into (display_name, ip)."""
    if node in nodes:
        return node, nodes[node]
    if is_ip(node):
        for name, ip in nodes.items():
            if ip == node:
                return name, ip
        return node, node
    raise ValueError(
        f"Node {node!r} not found in CUBE_NODES and is not a valid IP address"
    )


def identifier(value: str) -> str:
    if not re.fullmatch(r"[A-Za-z0-9_.:-]+", value):
        raise ValueError(f"Invalid resource identifier: {value!r}")
    return value


def preflight(origin: str, target: str | None, require_nodes: bool) -> dict[str, str]:
    if not os.environ.get("CUBE_API_URL"):
        raise ValueError("Set CUBE_API_URL; see tests/perf/README.md")
    nodes = nodes_from_env()
    if require_nodes and not nodes:
        raise ValueError(
            "Set CUBE_NODES (name=ip list) for cross-node scheduling isolation"
        )
    resolve_node(origin, nodes)
    if target is not None:
        resolve_node(target, nodes)
    # Fail before creating any resources if the Python SDK is missing.
    __import__("cubesandbox")
    return nodes


def control(cmd: str, stdin: str | None = None) -> str:
    """Run a control-plane command locally on CUBE_CONTROL_NODE."""
    proc = subprocess.run(
        cmd, shell=True, capture_output=True, text=True, timeout=120, input=stdin
    )
    if proc.returncode != 0:
        raise RuntimeError(f"control command {cmd!r}: {proc.stderr.strip()}")
    return proc.stdout.strip()


def mysql(sql: str) -> list[list[str]]:
    """Query the local CubeSandbox MySQL container without leaking password args."""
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
    )
    if proc.returncode != 0:
        raise RuntimeError(f"mysql query failed: {proc.stderr.strip()}")
    return [line.split("\t") for line in proc.stdout.splitlines() if line]


def snap_row(snapshot_id: str) -> dict[str, str]:
    rows = mysql(
        "SELECT status, backend, remote_status FROM t_cube_snapshot "
        f"WHERE snapshot_id='{identifier(snapshot_id)}' LIMIT 1"
    )
    if not rows:
        return {}
    row = rows[0] + [""] * 3
    return {
        "status": row[0].strip().lower(),
        "backend": row[1].strip().lower(),
        "remote_status": row[2].strip().lower(),
    }


def pause_row(sandbox_id: str) -> dict[str, str]:
    rows = mysql(
        "SELECT snapshot_id, node_ip, remote_status FROM t_cube_pause_snapshot "
        f"WHERE sandbox_id='{identifier(sandbox_id)}' ORDER BY id DESC LIMIT 1"
    )
    if not rows:
        return {}
    row = rows[0] + [""] * 3
    return {
        "snapshot_id": row[0].strip(),
        "node_ip": row[1].strip(),
        "remote_status": row[2].strip().lower(),
    }


def wait_snapshot_remote_ready(snapshot_id: str, row: dict) -> None:
    """Wait until a Cubestor snapshot finishes asynchronous publish to shared storage."""
    started = time.monotonic()
    deadline = started + SETTLE_LIMIT_S
    while True:
        info = snap_row(snapshot_id)
        status = info.get("remote_status", "")
        if status == "ready":
            row["snapshot_share_ms"] = round((time.monotonic() - started) * 1000, 1)
            row["snapshot_total_ready_ms"] = round(
                row["snapshot_ms"] + row["snapshot_share_ms"], 1
            )
            return
        if not info:
            raise RuntimeError(f"snapshot vanished before ready: {snapshot_id}")
        if status == "failed":
            raise RuntimeError(f"snapshot publish failed: {snapshot_id}")
        if time.monotonic() >= deadline:
            raise TimeoutError(f"snapshot not ready: {snapshot_id} ({status})")
        time.sleep(POLL_S)


def wait_pause_remote_ready(sandbox_id: str, row: dict) -> None:
    """Wait until a Cubestor pause package finishes publish to shared storage."""
    started = time.monotonic()
    deadline = started + SETTLE_LIMIT_S
    while True:
        info = pause_row(sandbox_id)
        snapshot_id = info.get("snapshot_id", "")
        status = info.get("remote_status", "")
        if status == "ready":
            row["pause_snapshot_id"] = snapshot_id
            row["pause_remote_status"] = status
            row["pause_share_ms"] = round((time.monotonic() - started) * 1000, 1)
            row["pause_total_ready_ms"] = round(
                row["pause_ms"] + row["pause_share_ms"], 1
            )
            return
        if status == "failed":
            raise RuntimeError(f"pause package publication failed: {snapshot_id}")
        if time.monotonic() >= deadline:
            raise TimeoutError(
                f"pause package not ready: {sandbox_id}, {snapshot_id}, {status}"
            )
        time.sleep(POLL_S)


def wait_remote_settled(snapshot_id: str) -> None:
    """Wait for background publish to settle before deleting a Cubestor snapshot.

    CubeMaster rejects DeleteSnapshot with error 130409 while remote_status is
    still inprogress. Cleanup runs outside measured intervals, so waiting here
    keeps resource deletion reliable without affecting recorded metrics.
    """
    deadline = time.monotonic() + SETTLE_LIMIT_S
    while True:
        try:
            info = snap_row(snapshot_id)
        except Exception:
            return
        status = info.get("remote_status", "")
        if not info or not status or status in ("ready", "failed"):
            return
        if time.monotonic() >= deadline:
            print(
                f"warning: snapshot {snapshot_id} publish settle timed out "
                f"after {SETTLE_LIMIT_S}s; proceeding with delete",
                flush=True,
            )
            return
        time.sleep(POLL_S)


def isolated_ips() -> set[str]:
    """Return node IPs with SCHEDULING_DISABLED=true from cubeopscli node list."""
    out = control("cubeopscli node list")
    return {
        line.split()[1]
        for line in out.splitlines()[1:]
        if len(line.split()) > 4 and line.split()[-2].lower() == "true"
    }


def isolate_ip(ip: str, on: bool) -> None:
    verb = "isolate" if on else "unisolate"
    control(f"cubeopscli node {verb} {shlex.quote(ip)}")


@contextmanager
def target_only(target_ip: str, allowed: bool, nodes: dict[str, str]):
    """Temporarily isolate all nodes except target_ip during cross-node resume."""
    if not allowed:
        raise ValueError(
            "Cross-node resume requires --allow-node-isolation on a dedicated test cluster"
        )
    before = isolated_ips()
    if target_ip in before:
        raise ValueError(f"Target {target_ip} is already isolated")
    changed: list[str] = []
    try:
        for ip in sorted(set(nodes.values())):
            if ip != target_ip and ip not in before:
                # Record before issuing the command so partial failure is restored too.
                changed.append(ip)
                isolate_ip(ip, True)
        time.sleep(3)
        yield
    finally:
        errors = []
        for ip in changed:
            try:
                isolate_ip(ip, False)
            except Exception as exc:
                errors.append(f"{ip}: {exc}")
        if errors:
            raise RuntimeError(
                "Failed to restore node scheduling: " + "; ".join(errors)
            )


def parallel(count: int, fn):
    with ThreadPoolExecutor(max_workers=count) as pool:
        return list(pool.map(fn, range(count)))


def elapsed(start: float) -> float:
    return round((time.monotonic() - start) * 1000, 1)


def save_result(path: str | Path, result: dict) -> None:
    path = Path(path)
    path.parent.mkdir(parents=True, exist_ok=True)
    tmp = path.with_suffix(path.suffix + ".tmp")
    tmp.write_text(json.dumps(result, ensure_ascii=False, indent=2) + "\n")
    tmp.replace(path)


def parse_section_warmups(values: list[str]) -> dict[str, int]:
    """Parse ['template=1', 'fromsnap-local=1'] into {'template': 1, ...}."""
    parsed: dict[str, int] = {}
    for value in values:
        if "=" not in value:
            raise ValueError(f"--section-warmups expects section=count: {value!r}")
        name, count = value.split("=", 1)
        if name not in SECTION_LABELS or not count.isdigit() or int(count) < 0:
            raise ValueError(f"Invalid --section-warmups entry: {value!r}")
        parsed[name] = int(count)
    return parsed


def summarize(rows: list[dict], expected: int) -> dict:
    errors = [r for r in rows if r.get("error") or r.get("cleanup_errors")]
    valid = len(rows) == expected and not errors
    metrics = {}
    for key in sorted({k for r in rows for k in r if k.endswith("_ms")}):
        values = [
            r[key]
            for r in rows
            if key in r and not r.get("error") and not r.get("cleanup_errors")
        ]
        metrics[key] = {
            "n": len(values),
            "avg": statistics.mean(values)
            if valid and len(values) == expected
            else None,
            "p95": sorted(values)[math.ceil(0.95 * len(values)) - 1]
            if valid and len(values) == expected
            else None,
        }
    return {
        "valid": valid,
        "expected": expected,
        "n": len(rows),
        "errors": len(errors),
        "metrics": metrics,
    }


def print_run_header(args, profile: str, nodes: dict[str, str]) -> None:
    kind = "Local lifecycle" if profile == "local" else "Cross-node lifecycle"
    control_node = os.environ.get("CUBE_CONTROL_NODE", "c1")
    node_list = ", ".join(f"{name}={ip}" for name, ip in nodes.items()) or "-"
    origin_label = (
        f"{args.origin} ({args.origin_ip})"
        if args.origin != args.origin_ip
        else args.origin_ip
    )
    if profile == "local":
        scope = origin_label
    else:
        target_label = (
            f"{args.target} ({args.target_ip})"
            if args.target != args.target_ip
            else args.target_ip
        )
        scope = f"{origin_label} -> {target_label}"
    print(f"\n=== CubeBench Cubestor · {kind} ===", flush=True)
    print(f"{'Control node:':<16} {control_node}", flush=True)
    print(f"{'Cluster nodes:':<16} {node_list}", flush=True)
    print(f"{'Test scope:':<16} {scope}", flush=True)
    if args.frontend:
        print(f"{'Frontend:':<16} {args.frontend}", flush=True)
    print(f"{'Template:':<16} {args.template}", flush=True)
    warmup_note = f"{args.warmups}"
    if args.section_warmups:
        overrides = ", ".join(
            f"{name}={count}" for name, count in args.section_warmups.items()
        )
        warmup_note = f"{args.warmups} ({overrides})"
    print(
        f"{'Samples:':<16} {args.samples} | "
        f"Concurrency: {', '.join(map(str, args.concurrency))} | "
        f"Warmup batches: {warmup_note} | Gap: {args.round_gap:g}s",
        flush=True,
    )
    print(f"{'Result file:':<16} {args.out}\n", flush=True)


def print_cell_summary(section: str, concurrency: int, summary: dict) -> None:
    label = SECTION_LABELS[section]
    if not summary["valid"]:
        print(
            f"FAIL  {label:<26} concurrency {concurrency:>2} | "
            f"samples {summary['n']:>2}/{summary['expected']:<2} | "
            f"errors {summary['errors']}",
            flush=True,
        )
        return
    print(
        f"PASS  {label:<26} concurrency {concurrency:>2} | "
        f"samples {summary['n']:>2}/{summary['expected']:<2}",
        flush=True,
    )
    for metric, values in summary["metrics"].items():
        print(
            f"      {METRIC_LABELS.get(metric, metric):<26} "
            f"Avg {values['avg']:>9.1f} ms | P95 {values['p95']:>9.1f} ms",
            flush=True,
        )


class Bench:
    resume_policy = "after-remote-ready"

    def __init__(self, args, nodes: dict[str, str]):
        self.a = args
        self.nodes = nodes

    def create_on(self, node_ip: str | None = None):
        return Sandbox.create(
            self.a.template,
            timeout=3600,
            distribution_scope=[node_ip or self.a.origin_ip],
        )

    def cleanup(self, row: dict, sandboxes=(), snapshots=()) -> None:
        # Only resources created by this sample are deleted.
        for obj in sandboxes:
            if obj is not None:
                try:
                    obj.kill()
                except Exception as exc:
                    row.setdefault("cleanup_errors", []).append(
                        f"sandbox {getattr(obj, 'sandbox_id', obj)}: {exc}"
                    )
        for sid in snapshots:
            if sid:
                try:
                    wait_remote_settled(sid)
                    Sandbox.delete_snapshot(sid)
                except Exception as exc:
                    row.setdefault("cleanup_errors", []).append(
                        f"snapshot {sid}: {exc}"
                    )

    def snapshot(self, row: dict, wait_ready: bool = True) -> str:
        """Create a sandbox on origin, snapshot it, and optionally wait for publish."""
        sb, sid = None, None
        try:
            sb = self.create_on()
            started = time.monotonic()
            info = sb.create_snapshot(name="perf-" + uuid.uuid4().hex[:12])
            row["snapshot_ms"] = elapsed(started)
            sid = info.snapshot_id
            row["snapshot_id"] = sid
            if wait_ready:
                wait_snapshot_remote_ready(sid, row)
            return sid
        except Exception:
            self.cleanup(row, snapshots=[sid])
            raise
        finally:
            self.cleanup(row, sandboxes=[sb])

    def start(self, source: str, row: dict, key: str, node_ip: str | None = None):
        started = time.monotonic()
        sb = Sandbox.create(
            source,
            timeout=3600,
            distribution_scope=[node_ip or self.a.origin_ip],
        )
        row[key] = elapsed(started)
        row["_sandbox"] = sb
        row["sandbox_id"] = sb.sandbox_id

    def sample(self, section: str, source: str | None = None) -> dict:
        row: dict = {}
        sid = None
        try:
            if section == "template":
                self.start(self.a.template, row, "create_ms")
            elif section == "fromsnap-cold":
                # Each sample creates a unique snapshot on origin, waits for shared
                # publish to finish, then cold-starts on target.
                sid = self.snapshot(row, wait_ready=True)
                self.start(sid, row, "create_ms", node_ip=self.a.target_ip)
            else:  # fromsnap-local
                self.start(source, row, "create_ms")
        except Exception as exc:
            row["error"] = repr(exc)
        finally:
            row["_snapshot"] = sid
        return row

    def snapshot_batch(self, concurrency: int) -> list[dict]:
        rows = [{} for _ in range(concurrency)]
        sandboxes = [None] * concurrency

        def setup(i: int):
            try:
                sandboxes[i] = self.create_on()
            except Exception as exc:
                rows[i]["error"] = repr(exc)

        # Finish sandbox creation before launching the measured snapshot batch.
        parallel(concurrency, setup)

        def snapshot(i: int):
            row, sid = rows[i], None
            try:
                if row.get("error"):
                    return
                started = time.monotonic()
                sid = (
                    sandboxes[i]
                    .create_snapshot(name="perf-" + uuid.uuid4().hex[:12])
                    .snapshot_id
                )
                row["snapshot_ms"] = elapsed(started)
                row["snapshot_id"] = sid
                wait_snapshot_remote_ready(sid, row)
            except Exception as exc:
                row["error"] = repr(exc)
            finally:
                row["_snapshot"] = sid

        parallel(concurrency, snapshot)
        for i, row in enumerate(rows):
            self.cleanup(
                row,
                sandboxes=[sandboxes[i]],
                snapshots=[row.pop("_snapshot", None)],
            )
        return rows

    def pause_batch(self, concurrency: int, cross: bool = False) -> list[dict]:
        """Create concurrently, pause and wait for remote ready, then resume concurrently."""
        rows = [{} for _ in range(concurrency)]
        sandboxes = [None] * concurrency

        def setup(i: int):
            try:
                sandboxes[i] = self.create_on()
                rows[i]["sandbox_id"] = sandboxes[i].sandbox_id
            except Exception as exc:
                rows[i]["error"] = repr(exc)

        parallel(concurrency, setup)

        def pause(i: int):
            row, sb = rows[i], sandboxes[i]
            if row.get("error"):
                return
            try:
                started = time.monotonic()
                sb.pause(timeout=600, interval=0.05)
                row["pause_ms"] = elapsed(started)
                wait_pause_remote_ready(sb.sandbox_id, row)
            except Exception as exc:
                row["error"] = repr(exc)

        def resume(i: int):
            row, sb = rows[i], sandboxes[i]
            if row.get("error"):
                return
            try:
                started = time.monotonic()
                Sandbox.connect(sb.sandbox_id)
                row["resume_ms"] = elapsed(started)
            except Exception as exc:
                row["error"] = repr(exc)

        try:
            parallel(concurrency, pause)
            if any(row.get("error") for row in rows):
                for row in rows:
                    row.setdefault("error", "resume skipped: pause batch not ready")
            else:
                with (
                    target_only(
                        self.a.target_ip, self.a.allow_node_isolation, self.nodes
                    )
                    if cross
                    else nullcontext()
                ):
                    parallel(concurrency, resume)
        finally:
            for i, sb in enumerate(sandboxes):
                self.cleanup(rows[i], sandboxes=[sb])
        return rows

    def cell(self, section: str, concurrency: int, result: dict) -> None:
        cell = {"rows": [], "warmups": [], "expected": self.a.samples}
        result["cells"][f"{section}_c{concurrency}"] = cell
        source, setup = None, {}
        warmups = self.a.section_warmups.get(section, self.a.warmups)
        if section == "fromsnap-cold":
            warmups = 0  # Cold start must never be warmed up.
        try:
            if section == "fromsnap-local":
                # Local snapshot start can consume the snapshot immediately after
                # API return; cleanup waits for remote publish to settle before delete.
                source = self.snapshot(setup, wait_ready=False)
                cell["setup"] = setup
                if setup.get("cleanup_errors"):
                    raise RuntimeError(f"snapshot setup cleanup failed: {setup}")
            for batch in range(warmups + self.a.samples // concurrency):
                if section.startswith("pause"):
                    rows = self.pause_batch(concurrency, section == "pause-cross")
                elif section == "snapshot":
                    rows = self.snapshot_batch(concurrency)
                else:
                    rows = parallel(concurrency, lambda _: self.sample(section, source))
                # Finish the whole batch before cleanup so early deletion does not
                # perturb later workers' API timings.
                for row in rows:
                    self.cleanup(
                        row,
                        sandboxes=[row.pop("_sandbox", None)],
                        snapshots=[row.pop("_snapshot", None)],
                    )
                cell["warmups" if batch < warmups else "rows"].extend(rows)
                save_result(self.a.out, result)
                if any(r.get("error") or r.get("cleanup_errors") for r in rows):
                    raise RuntimeError(
                        "batch failed; partial cell excluded from summary"
                    )
                time.sleep(self.a.round_gap)
        except Exception as exc:
            cell["error"] = repr(exc)
        finally:
            self.cleanup(cell, snapshots=[source])
            cell["summary"] = summarize(cell["rows"], self.a.samples)
            if cell.get("error") or cell.get("cleanup_errors"):
                cell["summary"]["valid"] = False
                for metric in cell["summary"]["metrics"].values():
                    metric["avg"] = metric["p95"] = None
            save_result(self.a.out, result)
            print_cell_summary(section, concurrency, cell["summary"])
            for index, row in enumerate(cell["rows"]):
                if row.get("error"):
                    print(
                        f"{section} c={concurrency} sample={index + 1} error: "
                        f"{row['error']}",
                        flush=True,
                    )
                for cleanup_error in row.get("cleanup_errors", []):
                    print(
                        f"{section} c={concurrency} sample={index + 1} cleanup: "
                        f"{cleanup_error}",
                        flush=True,
                    )
            if cell.get("error"):
                print(f"{section} c={concurrency} error: {cell['error']}", flush=True)


def main(profile: str = "local", argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(
        description=(
            __doc__
            if profile == "local"
            else "Measure Cubestor lifecycle operations across Cube nodes."
        ),
        formatter_class=argparse.RawDescriptionHelpFormatter,
    )
    parser.add_argument("template", help="READY cubestor template ID")
    parser.add_argument(
        "--section",
        choices=(
            ("local", *SECTIONS_LOCAL)
            if profile == "local"
            else ("all", *SECTIONS_CROSS)
        ),
        default="local" if profile == "local" else "all",
        help="section to run (default: local / all)",
    )
    parser.add_argument(
        "--origin",
        default="c2",
        help="source node name from CUBE_NODES or node IP (default: c2)",
    )
    if profile == "cross":
        parser.add_argument(
            "--target",
            required=True,
            help="target node name from CUBE_NODES or node IP",
        )
    parser.add_argument("--samples", type=int, default=10)
    parser.add_argument("--concurrency", type=int, nargs="+", default=list(CONCURRENCY))
    parser.add_argument(
        "--warmups",
        type=int,
        default=0,
        help="default warmup batches per section (default: 0)",
    )
    parser.add_argument(
        "--section-warmups",
        nargs="*",
        default=None,
        metavar="SECTION=COUNT",
        help=(
            "per-section warmup overrides (default for local: "
            "template=1 fromsnap-local=1)"
        ),
    )
    parser.add_argument(
        "--round-gap",
        type=float,
        default=3.0,
        help="sleep seconds between batches (default: 3)",
    )
    parser.add_argument(
        "--allow-node-isolation",
        action="store_true",
        help="allow temporary node isolation during pause-cross (dedicated clusters only)",
    )
    parser.add_argument(
        "--frontend",
        choices=("nvme", "nbd"),
        default="",
        help="optional Cubestor data-plane frontend tag recorded in JSON metadata",
    )
    parser.add_argument(
        "--label",
        default="",
        help="optional deployment/version note recorded in JSON metadata",
    )
    parser.add_argument("--out", required=True, help="JSON output path")
    a = parser.parse_args(argv)
    if profile == "local":
        a.target = None
    if a.samples <= 0 or any(c <= 0 or a.samples % c for c in a.concurrency):
        parser.error("samples must be positive and divisible by every concurrency")
    if a.warmups < 0 or a.round_gap < 0:
        parser.error("invalid warmup count or interval")
    if profile == "cross" and a.section == "pause-cross" and not a.allow_node_isolation:
        parser.error("pause-cross requires --allow-node-isolation")

    if a.section_warmups is None:
        a.section_warmups = (
            dict(DEFAULT_LOCAL_SECTION_WARMUPS) if profile == "local" else {}
        )
    else:
        try:
            a.section_warmups = parse_section_warmups(a.section_warmups)
        except ValueError as exc:
            parser.error(str(exc))

    require_nodes = profile == "cross" and (
        a.section == "pause-cross" or (a.section == "all" and a.allow_node_isolation)
    )
    try:
        nodes = preflight(a.origin, a.target, require_nodes=require_nodes)
        a.origin, a.origin_ip = resolve_node(a.origin, nodes)
        if profile == "cross":
            a.target, a.target_ip = resolve_node(a.target, nodes)
        else:
            a.target_ip = None
    except ValueError as exc:
        parser.error(str(exc))

    if profile == "cross" and a.origin_ip == a.target_ip:
        parser.error("origin and target must differ")

    sections: list[str] = [a.section]
    skipped: list[str] = []
    if profile == "local" and a.section == "local":
        sections = list(SECTIONS_LOCAL)
    elif profile == "cross" and a.section == "all":
        sections = ["fromsnap-cold"]
        if a.allow_node_isolation:
            sections.append("pause-cross")
        else:
            skipped.append("pause-cross: needs --allow-node-isolation")

    result = {
        "suite": "cubestor-lifecycle",
        "backend": "cubestor",
        "resume_policy": Bench.resume_policy,
        "config": vars(a),
        "started": time.strftime("%FT%T%z"),
        "units": "ms",
        "skipped": skipped,
        "cells": {},
    }
    print_run_header(a, profile, nodes)
    bench = Bench(a, nodes)
    completed = False
    try:
        for section in sections:
            for c in a.concurrency:
                print(
                    f"RUN   {SECTION_LABELS[section]:<26} concurrency {c:>2}",
                    flush=True,
                )
                bench.cell(section, c, result)
                if not result["cells"][f"{section}_c{c}"]["summary"]["valid"]:
                    return 1
        completed = True
    finally:
        result["finished"] = time.strftime("%FT%T%z")
        save_result(a.out, result)
        message = "Completed" if completed else "Stopped; partial result"
        print(f"\n{message}: {a.out}", flush=True)
    return 0


if __name__ == "__main__":
    raise SystemExit(main("local"))
