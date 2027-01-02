#!/usr/bin/env python3
# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
"""Run one cold cross-node or explicit same-node pause/resume benchmark tier.

The same-node mode preserves the cross-node workflow: prepare, pause, wait for
remote readiness, constrain scheduling to the target, reconnect, and perform the
same verified first reads. It is a locality baseline, not a migration result.

The program writes one whitespace-separated aggregate row to stdout starting
with numeric concurrency, followed by mode (multi|range), resource
(disk|memory), and numeric benchmark metrics. Diagnostics go to stderr and the
complete result is written atomically to the path supplied with --details.
"""

from __future__ import annotations

import argparse
import json
import math
import os
import re
import shlex
import statistics
import subprocess
import sys
import tempfile
import threading
import time
import urllib.parse
import urllib.request
from concurrent.futures import ThreadPoolExecutor
from contextlib import contextmanager
from decimal import Decimal, InvalidOperation
from pathlib import Path


class _SDK:
    def __getattr__(self, name):
        from cubesandbox import Sandbox as cls

        return getattr(cls, name)


Sandbox = _SDK()


MIB = 1024 * 1024
MAX_METRICS_BYTES = 8 * MIB
DISK_IO_BYTES = 256 * 1024
PAGE_BYTES = 4096
HELPER_PATH = "/usr/local/libexec/cube-resume-workload"
SOCKET_PATH = "/tmp/cube-resume-workload.sock"
DATA_PATH = "/var/tmp/cube-resume-data.bin"
POLL_INTERVAL = 0.25
BARRIER_TIMEOUT_S = 60.0
MIN_SANDBOX_TTL_S = 3600
MAX_UINT64 = (1 << 64) - 1
READ_METRIC = "cubestor_backend_read_bytes_total"
READ_SAMPLE_RE = re.compile(
    rf"^{re.escape(READ_METRIC)}"
    r'(?:\{(?:[^"\\}]|"(?:\\.|[^"\\])*")*\})?'
    r"\s+(\S+)"
)


def log(message: str) -> None:
    print(message, file=sys.stderr, flush=True)


def validate_http_url(url: str, label: str) -> urllib.parse.SplitResult:
    parsed = urllib.parse.urlsplit(url)
    if parsed.scheme not in ("http", "https") or not parsed.hostname:
        raise ValueError(f"{label} must be an HTTP(S) URL with a host")
    return parsed


def nodes_from_env() -> dict[str, str]:
    nodes: dict[str, str] = {}
    for item in re.split(r"[\s,]+", os.environ.get("CUBE_NODES", "").strip()):
        if not item:
            continue
        if "=" not in item:
            raise ValueError(f"invalid CUBE_NODES entry: {item!r}")
        name, ip = item.split("=", 1)
        name = name.strip()
        ip = ip.strip()
        if not name or not ip:
            raise ValueError(f"invalid CUBE_NODES entry: {item!r}")
        nodes[name] = ip
    return nodes


def resolve_node(value: str, nodes: dict[str, str]) -> tuple[str, str]:
    if value in nodes:
        return value, nodes[value]
    if value in nodes.values():
        return next((name, ip) for name, ip in nodes.items() if ip == value)
    raise ValueError(f"node {value!r} is absent from CUBE_NODES")


def control(argv: list[str]) -> str:
    proc = subprocess.run(argv, text=True, capture_output=True, timeout=120, check=False)
    if proc.returncode:
        raise RuntimeError(f"{' '.join(argv)} failed: {proc.stderr.strip()}")
    return proc.stdout


def cubeops_command(*args: str) -> list[str]:
    return [
        "cubeopscli",
        "--address",
        os.environ.get("CUBE_OPS_IP", "127.0.0.1"),
        "--port",
        os.environ.get("CUBE_OPS_PORT", "3010"),
        *args,
    ]


def parse_node_list(out: str) -> list[tuple[str, str, bool]]:
    """Parse `cubeopscli node list` table rows into (node_id, node_ip, isolated)."""
    rows: list[tuple[str, str, bool]] = []
    for line in out.splitlines()[1:]:
        fields = line.split()
        if len(fields) >= 5:
            rows.append((fields[0], fields[1], fields[-2].lower() == "true"))
    return rows


def cluster_nodes() -> list[tuple[str, str, bool]]:
    return parse_node_list(control(cubeops_command("node", "list")))


def isolated_ips() -> set[str]:
    return {ip for _, ip, is_isolated in cluster_nodes() if is_isolated}


@contextmanager
def target_only(target_ip: str, nodes: dict[str, str], allowed: bool):
    if not allowed:
        raise ValueError("cross-node resume requires explicit --allow-node-isolation")
    listed = cluster_nodes()
    before = {ip for _, ip, is_isolated in listed if is_isolated}
    id_by_ip = {ip: node_id for node_id, ip, _ in listed}
    if target_ip not in id_by_ip:
        raise ValueError(f"target node {target_ip} is absent from cubeopscli node list")
    if target_ip in before:
        raise ValueError(f"target node {target_ip} is already isolated")
    known_ips = set(nodes.values())
    unlisted_active = sorted(
        ip
        for _, ip, is_isolated in listed
        if not is_isolated and ip != target_ip and ip not in known_ips
    )
    if unlisted_active:
        raise ValueError(
            "CUBE_NODES is missing unisolated cluster node(s): "
            + ", ".join(unlisted_active)
        )
    changed: list[str] = []
    try:
        for ip in sorted(known_ips):
            if ip != target_ip and ip not in before:
                node_id = id_by_ip.get(ip, ip)
                # Record before issuing isolate so partial/timed-out calls are restored too.
                changed.append(node_id)
                control(cubeops_command("node", "isolate", node_id))
        expected = before | (known_ips - {target_ip})
        deadline = time.monotonic() + 30
        while True:
            observed = isolated_ips()
            if observed == expected:
                break
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise RuntimeError(
                    "node isolation did not converge: "
                    f"expected={sorted(expected)}, observed={sorted(observed)}"
                )
            time.sleep(min(1.0, remaining))
        yield
    finally:
        primary_failed = sys.exc_info()[0] is not None
        errors = []
        for node_id in changed:
            try:
                control(cubeops_command("node", "unisolate", node_id))
            except Exception as exc:  # noqa: BLE001 - restoration must attempt every node
                errors.append(f"{node_id}: {exc}")
        if not errors and changed:
            deadline = time.monotonic() + 30
            while True:
                try:
                    observed = isolated_ips()
                except Exception as exc:  # noqa: BLE001 - restoration verification must fail visibly
                    errors.append(f"could not verify restored isolation: {exc}")
                    break
                if observed == before:
                    break
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    errors.append(
                        "restored isolation did not converge: "
                        f"expected={sorted(before)}, observed={sorted(observed)}"
                    )
                    break
                time.sleep(min(1.0, remaining))
        if errors:
            message = "failed to restore node isolation: " + "; ".join(errors)
            if primary_failed:
                log(f"WARN: {message}")
            else:
                raise RuntimeError(message)


def parallel(count: int, function):
    with ThreadPoolExecutor(max_workers=count) as pool:
        futures = [pool.submit(function, i) for i in range(count)]
        results = []
        first_error: BaseException | None = None
        for i, future in enumerate(futures):
            try:
                results.append(future.result())
            except Exception as exc:  # noqa: BLE001 - wait for all workers before raising
                if first_error is None:
                    first_error = exc
                else:
                    log(f"additional worker {i} failure: {type(exc).__name__}: {exc}")
        if first_error is not None:
            raise first_error
        return results


def command(sb, cmd: str, timeout: float = 900):
    result = sb.commands.run(cmd, timeout=timeout)
    if result.exit_code:
        raise RuntimeError(
            f"guest command failed ({result.exit_code}): {cmd!r}: {result.stderr.strip()}"
        )
    return result


def install_helper(sb) -> None:
    helper = shlex.quote(HELPER_PATH)
    # This protocol revision has no version subcommand. A no-argument call must
    # exit 2, which probes the command dispatcher before the helper is used.
    script = (
        f"test -x {helper} || "
        f'{{ echo "prebuilt cube resume helper is missing: {helper}" >&2; exit 127; }}; '
        f"{helper} >/dev/null 2>&1; rc=$?; "
        '[ "$rc" -eq 2 ] || '
        '{ echo "prebuilt cube resume helper failed protocol probe (exit $rc)" >&2; exit 1; }'
    )
    result = sb.commands.run(script, timeout=30)
    if result.exit_code:
        detail = result.stderr.strip()
        suffix = f": {detail}" if detail else ""
        raise RuntimeError(
            f"prebuilt helper {HELPER_PATH} is missing or protocol-incompatible{suffix}"
        )


def prepare_workload(sb, resource: str, dataset_bytes: int, data_seed: int) -> None:
    install_helper(sb)
    data_dir = str(Path(DATA_PATH).parent)
    log_path = "/tmp/cube-resume-workload.log"
    cmd = (
        f"mkdir -p {shlex.quote(data_dir)} && "
        f"rm -f {shlex.quote(SOCKET_PATH)}; "
        f"nohup {shlex.quote(HELPER_PATH)} serve {shlex.quote(SOCKET_PATH)} "
        f"{shlex.quote(resource)} {dataset_bytes} {shlex.quote(DATA_PATH)} {data_seed} "
        f"</dev/null >{shlex.quote(log_path)} 2>&1 & "
        "pid=$!; "
        f"for i in $(seq 1 900); do "
        f'[ -S {shlex.quote(SOCKET_PATH)} ] && kill -0 "$pid" 2>/dev/null && exit 0; '
        f'kill -0 "$pid" 2>/dev/null || {{ cat {shlex.quote(log_path)} >&2; exit 1; }}; '
        "sleep 1; done; "
        f"cat {shlex.quote(log_path)} >&2; exit 1"
    )
    command(sb, cmd, timeout=1000)


def public_url(url: str) -> str:
    parsed = urllib.parse.urlsplit(url)
    host = parsed.hostname or ""
    if ":" in host and not host.startswith("["):
        host = f"[{host}]"
    if parsed.port:
        host += f":{parsed.port}"
    return urllib.parse.urlunsplit((parsed.scheme, host, parsed.path, "", ""))


def metric_value(url: str) -> tuple[int, int, int]:
    validate_http_url(url, "--metrics-url")
    started = time.monotonic_ns()
    try:
        with urllib.request.urlopen(url, timeout=15) as response:
            raw = response.read(MAX_METRICS_BYTES + 1)
    except Exception as exc:  # noqa: BLE001 - sanitize URL credentials in scrape errors
        raise RuntimeError(
            f"failed to scrape {READ_METRIC} from {public_url(url)}: {type(exc).__name__}"
        ) from None
    if len(raw) > MAX_METRICS_BYTES:
        raise RuntimeError(f"metrics response from {public_url(url)} exceeds 8 MiB")
    text = raw.decode("utf-8", "replace")
    finished = time.monotonic_ns()
    total = Decimal(0)
    found = False
    for line in text.splitlines():
        match = READ_SAMPLE_RE.match(line)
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
    if not found:
        raise RuntimeError(f"{READ_METRIC} absent from metrics endpoint {public_url(url)}")
    return int(total.to_integral_value()), started, finished


def target_probes(ssh_argv: list[str], url: str, probe_bytes: int, samples: int) -> dict:
    parsed = validate_http_url(url, "--storage-url")
    if probe_bytes <= 0 or samples <= 0:
        raise ValueError("probe_bytes and samples must be positive")
    port = parsed.port or (443 if parsed.scheme == "https" else 80)
    # Pass probe parameters as JSON over stdin to a remote python3 interpreter.
    # Chunked reads cap memory use at 1 MiB and stop after probe_bytes even if
    # the storage backend ignores Range; TCP connects measure RTT without ping.
    config_json = json.dumps(
        {
            "url": url,
            "host": parsed.hostname,
            "port": port,
            "limit": probe_bytes,
            "samples": samples,
        }
    )
    remote = f"""import json,socket,sys,time,urllib.request
cfg=json.loads({config_json!r})
r=[]
for _ in range(cfg["samples"]):
    t=time.monotonic_ns()
    with socket.create_connection((cfg["host"],cfg["port"]),timeout=10):
        pass
    r.append((time.monotonic_ns()-t)/1e6)
req=urllib.request.Request(cfg["url"],headers={{"Range":f"bytes=0-{{cfg['limit']-1}}"}})
t=time.monotonic()
got=0
with urllib.request.urlopen(req,timeout=180) as response:
    status=getattr(response,"status",200)
    if status not in (200,206):
        sys.exit(1)
    rem=cfg["limit"]
    while rem>0:
        chunk=response.read(min(1048576,rem))
        if not chunk:
            break
        got+=len(chunk)
        rem-=len(chunk)
elapsed=time.monotonic()-t
if got!=cfg["limit"] or elapsed<=0:
    sys.exit(1)
print(json.dumps({{"bytes":got,"seconds":elapsed,"mib_s":got/1048576/elapsed,"rtt_samples_ms":r}}))
"""
    proc = subprocess.run(
        [*ssh_argv, "python3", "-"],
        input=remote,
        text=True,
        capture_output=True,
        timeout=240,
        check=False,
    )
    if proc.returncode:
        # Deliberately exclude argv and stderr: either may contain signed URL credentials.
        raise RuntimeError(f"target-node storage probe failed (exit {proc.returncode})")
    result = json.loads(proc.stdout)
    rtt = result.pop("rtt_samples_ms")
    return {
        "storage": {"url": public_url(url), **result},
        "rtt": {
            "host": parsed.hostname,
            "port": port,
            "samples_ms": rtt,
            "median_ms": statistics.median(rtt),
        },
        "executed_via": ssh_argv[0],
    }


def save_details(path: str, details: dict) -> None:
    target = Path(path)
    target.parent.mkdir(parents=True, exist_ok=True)
    fd, temporary_name = tempfile.mkstemp(
        prefix=f".{target.name}.", suffix=".tmp", dir=target.parent
    )
    temporary = Path(temporary_name)
    try:
        with os.fdopen(fd, "w") as stream:
            json.dump(details, stream, indent=2, sort_keys=True)
            stream.write("\n")
        os.replace(temporary, target)
    finally:
        temporary.unlink(missing_ok=True)


def numeric(value) -> str:
    if value is None:
        return "-"
    if isinstance(value, bool):
        return str(int(value))
    if isinstance(value, int):
        return str(value)
    if isinstance(value, float):
        if not math.isfinite(value):
            return "-"
        return f"{value:.3f}"
    return str(value)


def parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--mode", choices=("multi", "range"), required=True)
    p.add_argument("--resource", choices=("disk", "memory"), required=True)
    p.add_argument("--concurrency", type=int)
    p.add_argument("--access-percent", type=int)
    p.add_argument("--template", default=os.environ.get("CUBE_TEMPLATE_ID"))
    p.add_argument("--source", required=True, help="source node name or IP from CUBE_NODES")
    p.add_argument("--target", required=True, help="target node name or IP from CUBE_NODES")
    p.add_argument("--details", required=True)
    p.add_argument("--metrics-url", required=True, help="target Cubestor Prometheus /metrics URL")
    p.add_argument(
        "--storage-url",
        default=os.environ.get("CUBE_BENCH_STORAGE_URL"),
        help="backend object URL for untimed target-node probes; defaults to CUBE_BENCH_STORAGE_URL",
    )
    p.add_argument("--target-ssh", default=os.environ.get("CUBE_BENCH_TARGET_SSH"), help="ssh destination for target node")
    p.add_argument("--storage-probe-mib", type=int, default=64)
    p.add_argument("--rtt-samples", type=int, default=5)
    p.add_argument("--seed", type=int, default=0x43554245)
    p.add_argument("--remote-ready-timeout", type=float, default=1800)
    p.add_argument("--cpu-count", type=int, default=None, help="optional sandbox CPU override in millicores")
    p.add_argument("--memory-mb", type=int, default=None, help="optional sandbox memory override in MiB")
    p.add_argument("--rootfs-size", default=None, help="optional sandbox rootfs size override (e.g. 2Gi)")
    p.add_argument("--allow-node-isolation", action="store_true")
    p.add_argument(
        "--allow-same-node",
        action="store_true",
        help="explicitly allow source and target to resolve to the same node",
    )
    return p


def validate_args(p: argparse.ArgumentParser, a: argparse.Namespace) -> tuple[int, int, float, str]:
    if not a.template:
        p.error("--template or CUBE_TEMPLATE_ID is required")
    if not a.allow_node_isolation:
        p.error("--allow-node-isolation is required")
    if not a.target_ssh or any(ch.isspace() or ord(ch) < 32 for ch in a.target_ssh):
        p.error("--target-ssh or CUBE_BENCH_TARGET_SSH must be a valid ssh destination")
    if not a.storage_url:
        p.error("--storage-url or CUBE_BENCH_STORAGE_URL is required")
    try:
        validate_http_url(a.metrics_url, "--metrics-url")
        validate_http_url(a.storage_url, "--storage-url")
    except ValueError as exc:
        p.error(str(exc))
    if a.mode == "multi":
        if a.concurrency not in (1, 2, 4, 8, 16):
            p.error("multi --concurrency must be one of 1,2,4,8,16")
        if a.access_percent is not None:
            p.error("multi does not accept --access-percent")
        dataset_mib = 512
        read_bytes = 128 * MIB
        read_mib = 128.0
        style = "sequential"
    else:
        if a.concurrency not in (None, 1):
            p.error("range has fixed concurrency 1")
        if a.access_percent not in (5, 10, 20, 40, 80):
            p.error("range --access-percent must be one of 5,10,20,40,80")
        a.concurrency = 1
        dataset_mib = 512 if a.resource == "disk" else 1024
        dataset_bytes = dataset_mib * MIB
        unit_bytes = DISK_IO_BYTES if a.resource == "disk" else PAGE_BYTES
        total_blocks = dataset_bytes // unit_bytes
        read_blocks = round(total_blocks * a.access_percent / 100)
        read_bytes = read_blocks * unit_bytes
        read_mib = read_bytes / MIB
        style = "random"
    if a.storage_probe_mib <= 0 or a.rtt_samples <= 0:
        p.error("probe sizes and sample counts must be positive")
    if not (a.remote_ready_timeout > 0 and math.isfinite(a.remote_ready_timeout)):
        p.error("--remote-ready-timeout must be finite and positive")
    if not (0 <= a.seed <= MAX_UINT64):
        p.error("--seed must be a 64-bit unsigned integer")
    if a.mode == "multi" and a.seed > MAX_UINT64 - (a.concurrency - 1):
        p.error("--seed plus the multi concurrency index must fit a 64-bit unsigned integer")
    if a.cpu_count is not None and a.cpu_count <= 0:
        p.error("--cpu-count must be positive")
    if a.memory_mb is not None and a.memory_mb <= 0:
        p.error("--memory-mb must be positive")
    if a.rootfs_size is not None and not a.rootfs_size.strip():
        p.error("--rootfs-size must not be empty")
    return dataset_mib, read_bytes, read_mib, style


def run(
    a: argparse.Namespace,
    dataset_mib: int,
    read_bytes: int,
    read_mib: float,
    style: str,
) -> dict:
    nodes = nodes_from_env()
    if not nodes:
        raise ValueError("CUBE_NODES must contain the complete cluster name=ip list")
    source_name, source_ip = resolve_node(a.source, nodes)
    target_name, target_ip = resolve_node(a.target, nodes)
    same_node = source_ip == target_ip
    if same_node and not a.allow_same_node:
        raise ValueError(
            "source and target resolve to the same node; pass --allow-same-node "
            "for an explicit same-node baseline"
        )
    if a.allow_same_node and not same_node:
        raise ValueError("--allow-same-node requires source and target to resolve to the same node")
    if not os.environ.get("CUBE_API_URL"):
        raise ValueError("CUBE_API_URL is required")

    started_iso = time.strftime("%FT%T%z")
    details = {
        "schema_version": 1,
        "started": started_iso,
        "mode": a.mode,
        "resource": a.resource,
        "concurrency": a.concurrency,
        "access_percent": a.access_percent if a.mode == "range" else 25,
        "dataset_mib": dataset_mib,
        "read_mib": read_mib,
        "read_bytes": read_bytes,
        "access": style,
        "seed": a.seed,
        "source": {"name": source_name, "ip": source_ip},
        "target": {"name": target_name, "ip": target_ip},
        "placement": "same-node" if same_node else "cross-node",
        "probes": {},
        "sandboxes": [],
    }
    # Both probes run from the target node and complete before checkpoint preparation.
    details["probes"] = target_probes(
        ["ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=15", "--", a.target_ssh],
        a.storage_url,
        a.storage_probe_mib * MIB,
        a.rtt_samples,
    )

    sandboxes: list = [None] * a.concurrency
    connected: list = [None] * a.concurrency
    rows = [{"index": i} for i in range(a.concurrency)]
    dataset_bytes = dataset_mib * MIB
    sandbox_ttl = max(MIN_SANDBOX_TTL_S, math.ceil(a.remote_ready_timeout + 2400))
    create_overrides: dict = {}
    if a.cpu_count is not None:
        create_overrides["cpu_count"] = a.cpu_count
    if a.memory_mb is not None:
        create_overrides["memory_mb"] = a.memory_mb
    if a.rootfs_size is not None:
        create_overrides["rootfs_size"] = a.rootfs_size

    try:
        def create(i: int) -> None:
            sb = Sandbox.create(
                a.template,
                timeout=sandbox_ttl,
                distribution_scope=[source_ip],
                **create_overrides,
            )
            sandboxes[i] = sb
            rows[i]["sandbox_id"] = sb.sandbox_id
            rows[i]["data_seed"] = a.seed + i if a.mode == "multi" else a.seed
            prepare_workload(sb, a.resource, dataset_bytes, rows[i]["data_seed"])

        log(f"creating and preparing {a.concurrency} fresh sandbox(es) on {source_ip}")
        parallel(a.concurrency, create)

        log("pausing checkpoint batch")

        def pause(i: int) -> None:
            started = time.monotonic_ns()
            sandboxes[i].pause(timeout=900, interval=0.1)
            rows[i]["pause_request_ns"] = started
            rows[i]["paused_ns"] = time.monotonic_ns()

        parallel(a.concurrency, pause)

        log("waiting for every pause package to become remote-ready")

        def wait_remote(i: int) -> None:
            sandboxes[i].wait_pause_remote_ready(
                timeout=a.remote_ready_timeout, interval=POLL_INTERVAL
            )
            rows[i]["remote_ready_ns"] = time.monotonic_ns()

        parallel(a.concurrency, wait_remote)

        with target_only(target_ip, nodes, a.allow_node_isolation):
            barrier = threading.Barrier(a.concurrency + 1)

            def resume_verify(i: int) -> None:
                barrier.wait(timeout=BARRIER_TIMEOUT_S)
                rows[i]["resume_request_ns"] = time.monotonic_ns()
                sb = Sandbox.connect(
                    sandboxes[i].sandbox_id,
                    timeout=sandbox_ttl,
                    distribution_scope=[target_ip],
                )
                connected[i] = sb
                rows[i]["resume_return_ns"] = time.monotonic_ns()
                command(sb, "true", timeout=120)
                rows[i]["command_ready_ns"] = time.monotonic_ns()
                verify_cmd = (
                    f"{shlex.quote(HELPER_PATH)} client {shlex.quote(SOCKET_PATH)} "
                    f"{shlex.quote(a.resource)} {shlex.quote(style)} "
                    f"{read_bytes} {dataset_bytes} {rows[i]['data_seed']}"
                )
                result = command(sb, verify_cmd, timeout=1800)
                if not result.stdout.startswith("OK "):
                    raise RuntimeError(f"unexpected verifier output: {result.stdout!r}")
                rows[i]["checksum"] = int(result.stdout.split()[1])
                rows[i]["verify_return_ns"] = time.monotonic_ns()

            with ThreadPoolExecutor(max_workers=a.concurrency) as pool:
                futures = [pool.submit(resume_verify, i) for i in range(a.concurrency)]
                try:
                    before_bytes, before_sample_start_ns, before_sample_end_ns = metric_value(
                        a.metrics_url
                    )
                    barrier.wait(timeout=BARRIER_TIMEOUT_S)
                except BaseException:
                    barrier.abort()
                    raise
                first_error: BaseException | None = None
                for i, future in enumerate(futures):
                    try:
                        future.result()
                    except Exception as exc:  # noqa: BLE001 - collect all workers before raising
                        if first_error is None:
                            first_error = exc
                        else:
                            log(f"additional resume worker {i} failure: {type(exc).__name__}: {exc}")
                if first_error is not None:
                    raise first_error
            after_bytes, after_sample_start_ns, after_sample_end_ns = metric_value(a.metrics_url)

        if after_bytes < before_bytes:
            raise RuntimeError(
                f"{READ_METRIC} decreased during benchmark window "
                f"({before_bytes} -> {after_bytes}; counter reset)"
            )

        first_request = min(row["resume_request_ns"] for row in rows)
        last_verify = max(row["verify_return_ns"] for row in rows)
        for row in rows:
            row["resume_request_ms"] = (row["resume_return_ns"] - row["resume_request_ns"]) / 1e6
            row["command_ready_ms"] = (row["command_ready_ns"] - row["resume_request_ns"]) / 1e6
            row["verification_return_ms"] = (row["verify_return_ns"] - row["resume_request_ns"]) / 1e6
        details["sandboxes"] = rows
        details["batch"] = {
            "first_resume_request_ns": first_request,
            "last_verification_return_ns": last_verify,
            "elapsed_ms": (last_verify - first_request) / 1e6,
        }
        details["cubestor_metric"] = {
            "name": READ_METRIC,
            "url": public_url(a.metrics_url),
            "before": before_bytes,
            "after": after_bytes,
            "delta_bytes": after_bytes - before_bytes,
            "before_scrape_start_ns": before_sample_start_ns,
            "before_scrape_end_ns": before_sample_end_ns,
            "after_scrape_start_ns": after_sample_start_ns,
            "after_scrape_end_ns": after_sample_end_ns,
            "counter_window_ms": (after_sample_end_ns - before_sample_start_ns) / 1e6,
            "leading_scrape_overhead_ms": (first_request - before_sample_start_ns) / 1e6,
            "trailing_scrape_overhead_ms": (after_sample_end_ns - last_verify) / 1e6,
            "window_note": "counter bounds are nearest possible monotonic scrapes bracketing first request through last verify",
        }
        details["finished"] = time.strftime("%FT%T%z")
        return details
    finally:
        primary_failed = sys.exc_info()[0] is not None
        cleanup_errors: list[str] = []
        cleanup_lock = threading.Lock()

        def cleanup_one(i: int) -> None:
            sb = sandboxes[i]
            if sb is None:
                return
            try:
                (connected[i] or sb).kill()
            except Exception as exc:  # noqa: BLE001 - cleanup must attempt every sandbox
                with cleanup_lock:
                    cleanup_errors.append(f"{getattr(sb, 'sandbox_id', i)}: {exc}")

        with ThreadPoolExecutor(max_workers=max(1, a.concurrency)) as pool:
            cleanup_futures = [pool.submit(cleanup_one, i) for i in range(a.concurrency)]
            for future in cleanup_futures:
                future.result()
        if cleanup_errors:
            msg = "cleanup failed: " + "; ".join(cleanup_errors)
            if not primary_failed:
                raise RuntimeError(msg)
            log(f"WARN: {msg}")


def aggregate_row(details: dict) -> list:
    rows = details["sandboxes"]
    storage = details["probes"]["storage"]
    rtt = details["probes"]["rtt"]
    read_mib = details["read_mib"]
    read_mib_val: int | float = int(read_mib) if float(read_mib).is_integer() else read_mib
    return [
        details["concurrency"],
        details["mode"],
        details["resource"],
        details["access_percent"],
        details["dataset_mib"],
        read_mib_val,
        details["batch"]["elapsed_ms"],
        statistics.mean(row["resume_request_ms"] for row in rows),
        statistics.mean(row["command_ready_ms"] for row in rows),
        statistics.mean(row["verification_return_ms"] for row in rows),
        details["cubestor_metric"]["delta_bytes"],
        storage["mib_s"],
        rtt["median_ms"],
    ]


def main(argv: list[str] | None = None) -> int:
    p = parser()
    a = p.parse_args(argv)
    dataset_mib, read_bytes, read_mib, style = validate_args(p, a)
    try:
        details = run(a, dataset_mib, read_bytes, read_mib, style)
        save_details(a.details, details)
        print(" ".join(numeric(value) for value in aggregate_row(details)), flush=True)
        return 0
    except Exception as exc:  # noqa: BLE001 - CLI top-level error boundary
        log(f"ERROR: {type(exc).__name__}: {exc}")
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
