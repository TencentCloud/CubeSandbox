#!/usr/bin/env python3
# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
"""Per-operation lifecycle latency sections (5.x) for cubebench.sh.

Every sample is one operation timed on its own, and a sample only counts when
the guest proves the operation worked: a command must pass inside the sandbox,
and data written before the operation must still be there after it. Failed or
suspicious samples are kept in the raw JSON with an exclusion reason and are
left out of every latency statistic.

cubebench.sh drives this file one section at a time:

    python3 cubebench_lifecycle.py --section 5.4 --md out.md --json raw.json

Configuration comes from the environment that cubebench.sh exports
(CUBE_API_URL, CUBE_MASTER_IP, CUBE_TEMPLATE_ID, ...) plus the CUBE_BENCH_*
knobs documented in cubebench.sh.
"""

from __future__ import annotations

import argparse
import json
import math
import os
import re
import shlex
import socket
import statistics
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
import uuid
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime

P95_MIN_SAMPLES = 20
ENVD_PORT = 49983
MARKER_PATH = "/root/cubebench_marker"
VMM_SAVED_RE = re.compile(r"(PagemapAnon|Soft-dirty) snapshot saved:\s+(\d+)\s+\w+ bytes written")
VMM_TOTAL_RE = re.compile(r"(PagemapAnon|Soft-dirty) snapshot\b[^:]*:\s+total=(\d+) bytes")
FULL_BUILD_PHASES = ("UNPACKING", "BUILDING_EXT4")
IMAGE_PHASES = ("", "PENDING", "PULLING")


class GuestTimeout(Exception):
    """The guest never answered the readiness command in time."""


class DataMismatch(Exception):
    """The guest answered, but data written before the operation is gone."""


# ---------------------------------------------------------------------------
# Statistics and reporting
# ---------------------------------------------------------------------------
def percentile(values, p):
    """Nearest-rank percentile; with fewer than 20 values P95 is the maximum."""
    s = sorted(values)
    if not s:
        return None
    k = int(math.ceil(len(s) * p / 100.0)) - 1
    return s[max(0, min(k, len(s) - 1))]


def summarize(values):
    values = [v for v in values if v is not None]
    if not values:
        return {"n": 0, "avg": None, "p50": None, "p95": None, "min": None, "max": None}
    return {
        "n": len(values),
        "avg": statistics.mean(values),
        "p50": percentile(values, 50),
        "p95": percentile(values, 95),
        "min": min(values),
        "max": max(values),
    }


def fmt_value(v, unit):
    if v is None:
        return "-"
    if unit == "x":
        return f"{v:.3f}"
    return f"{v:.1f} {unit}"


def ms_since(t0):
    return (time.monotonic() - t0) * 1000.0


class Report:
    """Samples plus the markdown tables rendered from them for one section."""

    def __init__(self, section, title):
        self.section = section
        self.title = title
        self.samples = []
        self.blocks = []
        self.notes = []
        self.skipped = None
        self._lock = threading.Lock()
        self._p95_note = False

    def sample(self, variant, **fields):
        s = {"variant": variant, "ok": True, "excluded": None}
        s.update(fields)
        with self._lock:
            self.samples.append(s)
        return s

    @staticmethod
    def exclude(s, reason, detail=None):
        # The first reason wins: later failures are consequences of it.
        if s["ok"]:
            s["ok"] = False
            s["excluded"] = reason
            if detail is not None:
                s["detail"] = str(detail)[:300]

    def note(self, text):
        if text not in self.notes:
            self.notes.append(text)

    def skip(self, reason):
        self.skipped = reason

    def values(self, variant, key):
        return [s[key] for s in self.samples
                if s["variant"] == variant and s["ok"] and s.get(key) is not None]

    def stats(self, variant, key):
        return summarize(self.values(variant, key))

    def table(self, title, variants, metrics):
        """variants: [(label, variant)], metrics: [(key, label, unit)]."""
        lines = [
            f"**{title}**",
            "",
            "| Variant | Metric | Samples (ok/total) | avg | p50 | p95 | min | max | Excluded |",
            "|:--|:--|:--:|--:|--:|--:|--:|--:|:--|",
        ]
        for label, variant in variants:
            own = [s for s in self.samples if s["variant"] == variant]
            if not own:
                continue
            excluded = {}
            for s in own:
                if not s["ok"]:
                    excluded[s["excluded"]] = excluded.get(s["excluded"], 0) + 1
            excl = ", ".join(f"{k}: {v}" for k, v in sorted(excluded.items())) or "-"
            for key, mlabel, unit in metrics:
                st = self.stats(variant, key)
                if st["n"] == 0 and not any(s.get(key) is not None for s in own):
                    continue
                p95 = fmt_value(st["p95"], unit)
                if 0 < st["n"] < P95_MIN_SAMPLES:
                    p95 += "*"
                    self._p95_note = True
                lines.append(
                    f"| {label} | {mlabel} | {st['n']}/{len(own)} | "
                    f"{fmt_value(st['avg'], unit)} | {fmt_value(st['p50'], unit)} | {p95} | "
                    f"{fmt_value(st['min'], unit)} | {fmt_value(st['max'], unit)} | {excl} |"
                )
        if len(lines) == 4:
            lines.append("| - | no samples | 0/0 | - | - | - | - | - | - |")
        self.blocks.append("\n".join(lines))

    def raw_table(self, title, header, rows):
        lines = [f"**{title}**", "", "| " + " | ".join(header) + " |",
                 "|" + "|".join([":--"] * len(header)) + "|"]
        lines += ["| " + " | ".join(str(c) for c in row) + " |" for row in rows]
        self.blocks.append("\n".join(lines))

    def markdown(self):
        if self.skipped:
            return f"> Section skipped: {self.skipped}.\n\n"
        parts = list(self.blocks)
        notes = list(self.notes)
        if self._p95_note:
            notes.append(
                f"`*` fewer than {P95_MIN_SAMPLES} samples: P95 is the nearest-rank value "
                "and equals the maximum; raise CUBE_BENCH_SAMPLES for a meaningful tail."
            )
        if notes:
            parts.append("\n".join(f"> {n}" for n in notes))
        return "\n\n".join(parts) + "\n\n"

    def to_json(self):
        return {
            "section": self.section,
            "title": self.title,
            "skipped": self.skipped,
            "notes": self.notes,
            "samples": self.samples,
        }


# ---------------------------------------------------------------------------
# Parsers for node-local evidence
# ---------------------------------------------------------------------------
def parse_vmm_snapshot_lines(text):
    """Return [(mechanism, written, total)] per memory dump, oldest first.

    Both mechanisms write only pages changed since the base file was laid down
    (PagemapAnon: CoW pages since the last restore; Soft-dirty: dirty pages
    since the last dump), so neither name says whether a dump was full: that is
    decided from the bytes. total is the guest memory size the VMM logs just
    before the dump, or None when that line is missing.
    """
    out = []
    total = None
    for line in text.splitlines():
        m = VMM_TOTAL_RE.search(line)
        if m:
            total = int(m.group(2))
            continue
        m = VMM_SAVED_RE.search(line)
        if m:
            out.append((m.group(1), int(m.group(2)), total))
            total = None
    return out


def parse_probe_ms(text, template_id):
    """Sum Cubelet-stat probe costs of the template build sandbox.

    Cubelet traces each create step as a JSON line with Callee "<idx>-probe",
    InstanceId the sandbox id and CostTime in ms. The build sandbox id is
    "<template-or-variant-id>_0", so it starts with the template id. When the
    log holds several build sandboxes for the template, the last one wins.
    """
    per_instance = {}
    order = []
    for line in text.splitlines():
        line = line.strip()
        if not line.startswith("{"):
            continue
        try:
            rec = json.loads(line)
        except ValueError:
            continue
        inst = str(rec.get("InstanceId") or "")
        callee = str(rec.get("Callee") or "")
        if not inst.startswith(template_id) or not callee.endswith("-probe"):
            continue
        try:
            cost = float(rec.get("CostTime"))
        except (TypeError, ValueError):
            continue
        if inst not in per_instance:
            per_instance[inst] = 0.0
            order.append(inst)
        per_instance[inst] += cost
    if not order:
        return None
    return per_instance[order[-1]]


def parse_rfc3339(value):
    """Parse Go's RFC3339Nano (nanoseconds, Z suffix) into an aware datetime."""
    value = value.strip()
    if value.endswith("Z"):
        value = value[:-1] + "+00:00"
    m = re.match(r"^(.*T\d{2}:\d{2}:\d{2})(\.\d+)?([+-]\d{2}:\d{2})$", value)
    if not m:
        raise ValueError(f"bad timestamp: {value!r}")
    frac = (m.group(2) or ".0")[:7].ljust(7, "0")
    return datetime.fromisoformat(m.group(1) + frac + m.group(3))


def pause_interval(timing):
    """(start, end) epoch seconds of a Cubelet pause from its stage timing record."""
    end = parse_rfc3339(timing["recorded_at"]).timestamp()
    return end - float(timing["cubelet_total_ms"]) / 1000.0, end


def intervals_overlap_ratio(a, b):
    """Overlap of two intervals relative to the shorter one (0 = serial)."""
    overlap = min(a[1], b[1]) - max(a[0], b[0])
    shorter = min(a[1] - a[0], b[1] - b[0])
    if shorter <= 0:
        return 0.0
    return max(0.0, overlap) / shorter


def build_timeline(polls):
    """Reduce template job polls [(t, phase, status, downloaded)] to a timeline.

    Returns first-seen time per phase, the time the image stage ended (first
    phase past PULLING), the ready time and the max downloaded bytes.
    """
    first_seen = {}
    image_done = None
    ready = None
    downloaded = 0
    for t, phase, status, dl in polls:
        phase = (phase or "").upper()
        status = (status or "").upper()
        downloaded = max(downloaded, int(dl or 0))
        if phase not in first_seen:
            first_seen[phase] = t
        if image_done is None and phase not in IMAGE_PHASES:
            image_done = t
        if ready is None and (status == "READY" or phase == "READY"):
            ready = t
            if image_done is None:
                image_done = t
    return {"first_seen": first_seen, "image_done": image_done, "ready": ready,
            "downloaded": downloaded}


def phase_durations(first_seen, ready):
    """Duration of each observed phase, ending where the next one started."""
    seq = sorted(first_seen.items(), key=lambda kv: kv[1])
    out = {}
    for i, (phase, start) in enumerate(seq):
        end = seq[i + 1][1] if i + 1 < len(seq) else ready
        if end is not None:
            out[phase] = (end - start) * 1000.0
    return out


# ---------------------------------------------------------------------------
# Cluster access
# ---------------------------------------------------------------------------
class Node:
    def __init__(self, node_id, ip):
        self.id = node_id
        self.ip = ip
        # Shown in the report instead of addresses; raw samples keep name/ip.
        self.label = "node"

    @property
    def name(self):
        return self.id if self.id and self.id != self.ip else self.ip

    def __repr__(self):
        return f"Node({self.id!r}, {self.ip!r})"


def parse_nodes(data):
    """Healthy schedulable nodes from `cubeopscli node list --json`.

    The CLI prints the legacy host view (InstanceID / IP / Healthy /
    SchedulingDisabled); the snake_case NodeSnapshot names are accepted too.
    """
    def field(n, *names):
        for name in names:
            if name in n:
                return n[name]
        return None

    nodes = []
    for n in data if isinstance(data, list) else []:
        ip = field(n, "host_ip", "IP")
        if ip and field(n, "healthy", "Healthy") and not field(n, "scheduling_disabled", "SchedulingDisabled"):
            nodes.append(Node(field(n, "node_id", "InstanceID") or ip, ip))
    return sorted(nodes, key=lambda n: n.ip)


class Master:
    """CubeMaster HTTP API plus the cubemastercli / cubeopscli binaries."""

    def __init__(self, ip, port, ops_ip, ops_port):
        self.ip, self.port = ip, port
        self.ops_ip, self.ops_port = ops_ip, ops_port

    def _cli(self, binary, address, port, args, timeout=120):
        proc = subprocess.run(
            [binary, "--address", address, "--port", str(port)] + list(args),
            capture_output=True, text=True, timeout=timeout,
        )
        if proc.returncode != 0:
            raise RuntimeError(f"{binary} {' '.join(args)}: {proc.stderr.strip() or proc.stdout.strip()}")
        return proc.stdout

    def mastercli(self, *args, timeout=120):
        return self._cli("cubemastercli", self.ip, self.port, args, timeout)

    def nodes(self):
        out = self._cli("cubeopscli", self.ops_ip, self.ops_port, ["node", "list", "--json"])
        return parse_nodes(json.loads(out))

    def sandbox_info(self, sandbox_id, container_port=None, caller_host_ip=None):
        """Return the CubeMaster record of a sandbox, or None when it is gone."""
        q = {"requestID": str(uuid.uuid4()), "sandbox_id": sandbox_id}
        if container_port:
            q["container_port"] = str(container_port)
        req = urllib.request.Request(
            f"http://{self.ip}:{self.port}/cube/sandbox/info?{urllib.parse.urlencode(q)}",
            headers={"Caller": "cubebench"},
        )
        if caller_host_ip:
            req.add_header("X-Cube-Caller-Host-IP", caller_host_ip)
        try:
            with urllib.request.urlopen(req, timeout=10) as resp:
                body = json.loads(resp.read().decode())
        except urllib.error.HTTPError as exc:
            if exc.code == 404:
                return None
            raise
        ret = body.get("ret") or {}
        data = body.get("data") or []
        if ret.get("ret_code") != 200 or not data:
            return None
        return data[0]

    def host_of(self, sandbox_id):
        info = self.sandbox_info(sandbox_id)
        return (info or {}).get("host_ip")

    def template_info(self, template_id):
        return json.loads(self.mastercli("tpl", "info", "--template-id", template_id, "--json"))

    def template_build(self, image, node_ip, nonce):
        out = self.mastercli(
            "tpl", "create-from-image", "--image", image,
            "--writable-layer-size", "1G", "--expose-port", "49999", "--expose-port", "49983",
            "--probe", "49999", "--with-cube-ca=false", "--node", node_ip,
            "--env", f"CUBEBENCH_NONCE={nonce}", "--json",
        )
        job = json.loads(out).get("job") or {}
        if not job.get("job_id") or not job.get("template_id"):
            raise RuntimeError(f"template create returned no job: {out.strip()[:200]}")
        return job["job_id"], job["template_id"]

    def template_job(self, job_id):
        return json.loads(self.mastercli("tpl", "status", "--job-id", job_id, "--json")).get("job") or {}

    def template_delete(self, template_id):
        self.mastercli("tpl", "delete", "--template-id", template_id, timeout=300)


class NodeAccess:
    """Runs shell snippets on a Cubelet node: locally, or via CUBE_BENCH_NODE_EXEC."""

    def __init__(self, exec_template, local_ips):
        self.exec_template = exec_template.strip()
        self.local_ips = set(local_ips)

    def available(self, ip):
        return bool(ip) and (ip in self.local_ips or bool(self.exec_template))

    def run(self, ip, script, timeout=60):
        if not self.available(ip):
            return None
        prefix = [] if ip in self.local_ips else shlex.split(self.exec_template.format(host=ip))
        # The script goes over stdin so any prefix (ssh, docker exec -i, ...) works unquoted.
        proc = subprocess.run(prefix + ["bash", "-s"], input=script, capture_output=True,
                              text=True, timeout=timeout)
        if proc.returncode != 0:
            return None
        return proc.stdout


def local_ips():
    ips = {"127.0.0.1"}
    try:
        out = subprocess.run(["hostname", "-I"], capture_output=True, text=True, timeout=5).stdout
        ips.update(out.split())
    except (OSError, subprocess.SubprocessError):
        pass
    return ips


def source_ip_towards(ip):
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    try:
        s.connect((ip, 80))
        return s.getsockname()[0]
    except OSError:
        return None
    finally:
        s.close()


class Cube:
    """Thin facade over the cubesandbox SDK, swappable for a fake in tests."""

    def __init__(self):
        import cubesandbox
        self.sdk = cubesandbox

    def create(self, template, node=None, timeout=3600, lifecycle=None):
        kw = {"timeout": timeout}
        if node:
            kw["distribution_scope"] = [node]
        if lifecycle:
            kw["lifecycle"] = lifecycle
        return self.sdk.Sandbox.create(template, **kw)

    def connect(self, sandbox_id, node=None):
        return self.sdk.Sandbox.connect(
            sandbox_id, distribution_scope=[node] if node else None)

    @staticmethod
    def sid(h):
        return h.sandbox_id

    def run(self, h, cmd, timeout=30):
        r = h.commands.run(cmd, timeout=timeout)
        return r.exit_code, r.stdout

    def run_code(self, h, code, timeout=600):
        ex = h.run_code(code, timeout=timeout)
        err = f"{ex.error.name}: {ex.error.value}" if ex.error else None
        return err, "".join(ex.logs.stdout)

    def pause_nowait(self, h):
        h.pause(wait=False)

    def info(self, h):
        i = h.get_info()
        state = getattr(i.state, "value", i.state)
        return {"state": str(state or "").lower(), "backend": i.backend,
                "pause_snapshot_id": i.pause_snapshot_id,
                "pause_remote_status": (i.pause_remote_status or "").lower()}

    def kill(self, h):
        h.kill()

    def snapshot(self, h):
        return h.create_snapshot(name="cubebench-" + uuid.uuid4().hex[:12]).snapshot_id

    def snapshot_remote_status(self, snapshot_id):
        info = self.sdk.Sandbox.get_snapshot(snapshot_id)
        return ((info.remote_status if info else "") or "").lower()

    def delete_snapshot(self, snapshot_id):
        self.sdk.Sandbox.delete_snapshot(snapshot_id)

    def volume_create(self, name, driver=None):
        return self.sdk.Volume.create(name, driver=driver or None).volume_id

    def attach_volume(self, h, volume_id, path):
        h.attach_volume(volume_id, path)

    def volume_destroy(self, volume_id):
        self.sdk.Volume.destroy(volume_id)

    def direct(self, h, host, port):
        """Same sandbox, but data-plane requests go straight to host:port."""
        import dataclasses
        cfg = dataclasses.replace(h._config, proxy_node_ip=host, proxy_port=int(port))
        return self.sdk.Sandbox(dict(h._data), config=cfg)

    @staticmethod
    def reset_connection(h):
        if h._client is not None:
            h._client.close()
            h._client = None


# ---------------------------------------------------------------------------
# Shared context and measurement primitives
# ---------------------------------------------------------------------------
def env_int(name, default):
    raw = os.environ.get(name, "").strip()
    return int(raw) if raw else default


def env_float(name, default):
    raw = os.environ.get(name, "").strip()
    return float(raw) if raw else default


class Ctx:
    def __init__(self, cube, master, access, nodes):
        self.cube = cube
        self.master = master
        self.access = access
        self.template = os.environ.get("CUBE_TEMPLATE_ID", "")
        self.image = os.environ.get("CUBE_TEMPLATE_IMAGE", "")
        self.samples = env_int("CUBE_BENCH_SAMPLES", 20)
        self.cross_samples = env_int("CUBE_BENCH_CROSS_SAMPLES", 10)
        self.tpl_samples = env_int("CUBE_BENCH_TPL_SAMPLES", 5)
        self.target_c = env_int("CUBE_BENCH_TARGET_CONCURRENCY", 50)
        self.ready_timeout = env_float("CUBE_BENCH_READY_TIMEOUT", 60.0)
        self.op_timeout = env_float("CUBE_BENCH_OP_TIMEOUT", 300.0)
        self.tpl_timeout = env_float("CUBE_BENCH_TPL_TIMEOUT", 600.0)
        self.poll_s = env_float("CUBE_BENCH_POLL_MS", 20.0) / 1000.0
        self.vmm_log = os.environ.get("VMM_LOG", "/data/log/CubeVmm/vmm.log")
        self.cubelet_log_dir = os.environ.get("CUBE_BENCH_CUBELET_LOG_DIR", "/data/log/Cubelet")
        self.pause_timing_dir = os.environ.get("CUBE_BENCH_PAUSE_TIMING_DIR", "")
        self.pause_mem_mb = env_int("CUBE_BENCH_PAUSE_MEM_MB", 1024)
        self.pause_stride = env_int("CUBE_BENCH_PAUSE_STRIDE_PAGES", 16)
        self.full_redump_ratio = env_float("CUBE_BENCH_FULL_REDUMP_RATIO", 0.8)
        self.pause_parallel = os.environ.get("CUBE_BENCH_PAUSE_PARALLEL", "auto").strip().lower()
        self.pause_tiers = [int(x) for x in os.environ.get("CUBE_BENCH_PAUSE_TIERS", "1 5 10").split()]
        self.residue_grace = env_float("CUBE_BENCH_RESIDUE_GRACE", 30.0)
        self.volume_driver = os.environ.get("CUBE_BENCH_VOLUME_DRIVER", "").strip()
        self.residue_roots = os.environ.get("CUBE_BENCH_RESIDUE_ROOTS", "/data/cubelet")
        self.autopause_timeout = env_int("CUBE_BENCH_AUTOPAUSE_TIMEOUT", 30)
        self.autopause_samples = env_int("CUBE_BENCH_AUTOPAUSE_SAMPLES", 5)
        self.proxy_samples = env_int("CUBE_BENCH_PROXY_SAMPLES", 200)
        self.write_workers = env_int("CUBE_BENCH_WRITE_WORKERS", 4)
        self.write_mb = env_int("CUBE_BENCH_WRITE_MB", 128)
        self.write_rounds = env_int("CUBE_BENCH_WRITE_ROUNDS", 5)
        self.write_min_scaling = env_float("CUBE_BENCH_WRITE_MIN_SCALING", 1.2)
        self.nodes = nodes
        self.node_a, self.node_b = pick_nodes(
            nodes, os.environ.get("CUBE_BENCH_NODE_A", ""),
            os.environ.get("CUBE_BENCH_NODE_B", ""), access.local_ips)
        self.node_a.label = "node A"
        if self.node_b is not None:
            self.node_b.label = "node B"
        # A scoped create also demands snapshot storage on the node (CubeMaster
        # template_locality filter), which some deployments do not report; on a
        # single node pinning buys nothing, so only pin when there is a choice.
        pin = os.environ.get("CUBE_BENCH_PIN_NODES", "auto").strip().lower()
        self.pin_nodes = pin == "yes" or (pin == "auto" and len(nodes) > 1)
        self._shared = None

    def scope(self, node):
        """distribution_scope target for node, or None when placement is not pinned."""
        return node.ip if self.pin_nodes else None

    def shared_template(self):
        """A jfs/cubestor template for cross-node sections, or (None, reason)."""
        if self._shared is None:
            explicit = os.environ.get("CUBE_BENCH_SHARED_TEMPLATE", "").strip()
            if explicit:
                self._shared = (explicit, None)
            else:
                backend = ""
                try:
                    info = self.master.template_info(self.template)
                    backend = (info.get("backend") or info.get("storage_backend") or "").lower()
                except Exception as exc:  # noqa: BLE001
                    backend = f"unknown ({exc})"
                if backend in ("jfs", "cubestor"):
                    self._shared = (self.template, None)
                else:
                    self._shared = (None, (
                        f"the test template backend is {backend or 'xfs'}; cross-node restore "
                        "needs a jfs/cubestor template, set CUBE_BENCH_SHARED_TEMPLATE"))
        return self._shared

    def cross_ready(self, rep, label):
        """Return the shared template when cross-node variants can run, else note why not."""
        if self.node_b is None:
            rep.note(f"{label}: skipped, needs a second healthy schedulable Cubelet node "
                     "(set CUBE_BENCH_NODE_B)")
            return None
        tpl, reason = self.shared_template()
        if tpl is None:
            rep.note(f"{label}: skipped, {reason}")
        return tpl


def pick_nodes(nodes, want_a, want_b, local):
    def resolve(want):
        for n in nodes:
            if want in (n.id, n.ip):
                return n
        raise ValueError(f"node {want!r} is not a healthy schedulable Cubelet node")

    if not nodes:
        raise ValueError("no healthy schedulable Cubelet node found via cubeopscli")
    if want_a:
        a = resolve(want_a)
    else:
        a = next((n for n in nodes if n.ip in local), nodes[0])
    if want_b:
        b = resolve(want_b)
        if b.ip == a.ip:
            raise ValueError("CUBE_BENCH_NODE_A and CUBE_BENCH_NODE_B must differ")
    else:
        b = next((n for n in nodes if n.ip != a.ip), None)
    return a, b


def parallel(n, fn):
    """Run fn(i, barrier) on n threads; the barrier lines up the timed starts."""
    barrier = threading.Barrier(n, timeout=600)
    with ThreadPoolExecutor(max_workers=n) as pool:
        return list(pool.map(lambda i: fn(i, barrier), range(n)))


def wait_guest(ctx, h, t0, cmd="true", expect=None, timeout=None):
    """ms from t0 until cmd exits 0 in the guest (and prints expect, if given)."""
    deadline = t0 + (timeout or ctx.ready_timeout)
    last = None
    while True:
        remaining = deadline - time.monotonic()
        try:
            rc, out = ctx.cube.run(h, cmd, timeout=max(1.0, min(10.0, remaining)))
            if rc == 0 and (expect is None or out.strip() == expect):
                return ms_since(t0)
            last = f"exit={rc} stdout={out.strip()[:80]!r}"
            if rc == 0:
                raise DataMismatch(last)
        except DataMismatch:
            raise
        except Exception as exc:  # noqa: BLE001 - the guest is still coming up
            last = repr(exc)
        if time.monotonic() >= deadline:
            raise GuestTimeout(last)
        time.sleep(ctx.poll_s)


def guest_ready(ctx, rep, s, h, t0, key="ready_ms", cmd="true", expect=None):
    try:
        s[key] = wait_guest(ctx, h, t0, cmd, expect)
        return True
    except DataMismatch as exc:
        rep.exclude(s, "data_lost", exc)
    except GuestTimeout as exc:
        rep.exclude(s, "guest_timeout", exc)
    return False


def wait_state(ctx, h, want, t0, timeout=None, poll=None):
    deadline = t0 + (timeout or ctx.op_timeout)
    poll = poll or ctx.poll_s
    while True:
        try:
            info = ctx.cube.info(h)
            if info["state"] == want:
                return ms_since(t0), info
        except Exception:  # noqa: BLE001 - transient control-plane read
            pass
        if time.monotonic() >= deadline:
            raise TimeoutError(f"sandbox did not reach {want!r}")
        time.sleep(poll)


def wait_until(pred, timeout, poll=0.5):
    deadline = time.monotonic() + timeout
    while True:
        v = pred()
        if v:
            return v
        if time.monotonic() >= deadline:
            return None
        time.sleep(poll)


def write_marker(ctx, h, token):
    rc, out = ctx.cube.run(h, f"echo {token} > {MARKER_PATH} && sync && cat {MARKER_PATH}")
    if rc != 0 or out.strip() != token:
        raise RuntimeError(f"cannot write guest marker: exit={rc} {out.strip()[:80]!r}")


def kill_quiet(ctx, *handles):
    for h in handles:
        if h is None:
            continue
        try:
            ctx.cube.kill(h)
        except Exception:  # noqa: BLE001 - cleanup only
            pass


def delete_snapshot_quiet(ctx, snapshot_id):
    """Snapshot delete is rejected while a remote publish is in flight; retry briefly."""
    if not snapshot_id:
        return
    deadline = time.monotonic() + 300
    while True:
        try:
            ctx.cube.delete_snapshot(snapshot_id)
            return
        except Exception:  # noqa: BLE001 - cleanup only
            if time.monotonic() >= deadline:
                return
            time.sleep(2)


def create_ready(ctx, template, node, **kw):
    t0 = time.monotonic()
    h = ctx.cube.create(template, node=ctx.scope(node), **kw)
    wait_guest(ctx, h, t0)
    return h


def wait_remote_ready(ctx, pred_status, timeout=900):
    def check():
        st = pred_status()
        if st == "failed":
            raise RuntimeError("remote publish failed")
        return st == "ready"
    return wait_until(check, timeout, poll=0.5)


def vmm_snapshot_records(ctx, sandbox_id, host):
    log = shlex.quote(ctx.vmm_log)
    out = ctx.access.run(
        host, f"[ -r {log} ] || exit 1; grep -F -- {shlex.quote(sandbox_id)} {log} || true")
    if out is None:
        return None
    return parse_vmm_snapshot_lines(out)


def pause_timing(ctx, snapshot_id, host):
    if not ctx.pause_timing_dir or not snapshot_id:
        return None

    def read():
        out = ctx.access.run(host, "cat " + shlex.quote(
            os.path.join(ctx.pause_timing_dir, snapshot_id + ".json")))
        try:
            return json.loads(out) if out else None
        except ValueError:
            return None
    return wait_until(read, 5, poll=0.2)


def residue(ctx, sandbox_id, host):
    """List what is left of a sandbox on its node; None when the node is unreachable."""
    q = shlex.quote(sandbox_id)
    script = f"""
for p in /run/vc/sbs/{q} /run/vc/vm/{q} /run/cube-containers/shared/sandboxes/{q}; do
  [ -e "$p" ] && echo "path:$p"
done
ls /dev/mapper 2>/dev/null | grep -F -- sb-{q}- | sed 's/^/dm:/'
grep -F -- {q} /proc/mounts | awk '{{print "mount:" $2}}'
losetup -a 2>/dev/null | grep -F -- {q} | sed 's/^/loop:/'
for r in {ctx.residue_roots}; do
  find "$r" -maxdepth 6 -name '*'{q}'*' 2>/dev/null | head -20 | sed 's/^/file:/'
done
true
"""
    out = ctx.access.run(host, script)
    if out is None:
        return None
    return [line for line in out.splitlines() if line.strip()]


# ---------------------------------------------------------------------------
# 5.1 Template build
# ---------------------------------------------------------------------------
def probe_wait_ms(ctx, node, template_id):
    """Probe wait of the build sandbox from the node's Cubelet-stat trace log."""
    if not ctx.access.available(node.ip):
        return None
    script = (f"grep -h -F -- {shlex.quote(template_id)} "
              f"{shlex.quote(ctx.cubelet_log_dir)}/Cubelet-stat*.log 2>/dev/null || true")

    def read():
        out = ctx.access.run(node.ip, script)
        return parse_probe_ms(out, template_id) if out else None
    # Cubelet writes the trace from a goroutine after the create returns.
    return wait_until(read, 5, poll=0.5)


def section_template_build(ctx, rep):
    if not ctx.image:
        rep.skip("CUBE_TEMPLATE_IMAGE is not set")
        return
    node = ctx.node_a
    probe_seen = False
    valid = 0
    attempts = 0
    # Builds that pulled the image do not count, so allow two spare attempts.
    while valid < ctx.tpl_samples and attempts < ctx.tpl_samples + 2:
        attempts += 1
        s = rep.sample("pending", node=node.name)
        tid = None
        try:
            t_submit = time.monotonic()
            job_id, tid = ctx.master.template_build(ctx.image, node.ip, uuid.uuid4().hex[:12])
            s.update(job_id=job_id, template_id=tid)
            polls = []
            deadline = t_submit + ctx.tpl_timeout
            while True:
                job = ctx.master.template_job(job_id)
                t = time.monotonic()
                polls.append((t, job.get("phase"), job.get("status"), job.get("pull_downloaded_bytes")))
                status = (job.get("status") or "").upper()
                if status == "FAILED":
                    raise RuntimeError(f"build failed: {job.get('error_message', '')}")
                if status == "READY" or (job.get("phase") or "").upper() == "READY":
                    break
                if t >= deadline:
                    raise TimeoutError("template build did not reach READY")
                time.sleep(0.2)
            tl = build_timeline(polls)
            full = any(p in tl["first_seen"] for p in FULL_BUILD_PHASES)
            s["variant"] = "full" if full else "reused"
            s["phases_ms"] = phase_durations(tl["first_seen"], tl["ready"])
            s["image_stage_ms"] = (tl["image_done"] - t_submit) * 1000.0
            s["build_ms"] = (tl["ready"] - tl["image_done"]) * 1000.0
            s["downloaded_bytes"] = tl["downloaded"]
            if tl["downloaded"] > 0:
                rep.exclude(s, "image_pull", f"{tl['downloaded']} bytes downloaded")
            probe = probe_wait_ms(ctx, node, tid)
            if probe is not None:
                probe_seen = True
                s["probe_ms"] = probe
                s["build_excl_probe_ms"] = s["build_ms"] - probe
            if s["ok"]:
                valid += 1
        except Exception as exc:  # noqa: BLE001
            if s["variant"] == "pending":
                s["variant"] = "full"
            rep.exclude(s, "build_failed", exc)
        finally:
            if tid:
                try:
                    ctx.master.template_delete(tid)
                except Exception as exc:  # noqa: BLE001
                    rep.note(f"could not delete benchmark template {tid}: {exc}")
    variants = [("full build (rootfs built)", "full"), ("artifact reused", "reused")]
    rep.table(f"Template build on {node.label} (image already local)", variants, [
        ("build_ms", "Build after image stage", "ms"),
        ("probe_ms", "Probe wait", "ms"),
        ("build_excl_probe_ms", "Build excluding probe wait", "ms"),
        ("image_stage_ms", "Image stage (not part of build)", "ms"),
    ])
    rep.note("Build time runs from the first job phase past PULLING to READY; job status is "
             "polled every 200 ms, so each value carries up to 200 ms of polling error.")
    rep.note("Builds whose job reported downloaded image bytes are excluded (image_pull). Each "
             "build is deleted before the next one so the rootfs artifact is rebuilt; rows marked "
             "\"artifact reused\" never showed UNPACKING/BUILDING_EXT4 and are reported apart.")
    if not probe_seen:
        rep.note(f"Probe wait not measured: no Cubelet-stat probe trace for the build sandbox in "
                 f"{ctx.cubelet_log_dir} on {node.label} (run on the node or set CUBE_BENCH_NODE_EXEC).")


# ---------------------------------------------------------------------------
# 5.2 Create from template
# ---------------------------------------------------------------------------
def section_create_from_template(ctx, rep):
    node = ctx.node_a
    kill_quiet(ctx, ctx.cube.create(ctx.template, node=ctx.scope(node)))
    tiers = [1] + ([ctx.target_c] if ctx.target_c > 1 else [])
    for c in tiers:
        variant = f"c={c}"
        for _ in range(max(1, math.ceil(ctx.samples / c))):
            handles = [None] * c

            def work(i, barrier, variant=variant, handles=handles):
                s = rep.sample(variant, node=node.name)
                barrier.wait()
                t0 = time.monotonic()
                try:
                    handles[i] = ctx.cube.create(ctx.template, node=ctx.scope(node))
                except Exception as exc:  # noqa: BLE001
                    rep.exclude(s, "create_failed", exc)
                    return
                s["sandbox_id"] = ctx.cube.sid(handles[i])
                s["api_ms"] = ms_since(t0)
                guest_ready(ctx, rep, s, handles[i], t0)

            parallel(c, work)
            kill_quiet(ctx, *handles)
    rep.table(f"Create from template on {node.label}", [(f"c={c}", f"c={c}") for c in tiers], [
        ("api_ms", "Control plane returned", "ms"),
        ("ready_ms", "Guest command passes", "ms"),
    ])
    rep.note(f"Target concurrency is CUBE_BENCH_TARGET_CONCURRENCY={ctx.target_c}. Every sample runs "
             f"on {node.label}" + (" (pinned with distribution_scope)" if ctx.pin_nodes else "")
             + " and counts only once `true` runs in the guest.")


# ---------------------------------------------------------------------------
# 5.3 Start from snapshot
# ---------------------------------------------------------------------------
def snapshot_with_marker(ctx, template, node, token, remote):
    base = create_ready(ctx, template, node)
    snap = None
    try:
        if ctx.master.host_of(ctx.cube.sid(base)) != node.ip:
            raise RuntimeError(f"snapshot base was not placed on {node.name}")
        write_marker(ctx, base, token)
        snap = ctx.cube.snapshot(base)
        if remote and not wait_remote_ready(ctx, lambda: ctx.cube.snapshot_remote_status(snap)):
            raise TimeoutError("snapshot remote publish not ready")
        return snap
    except Exception:
        delete_snapshot_quiet(ctx, snap)
        raise
    finally:
        kill_quiet(ctx, base)


def timed_start(ctx, rep, s, source, target, token):
    t0 = time.monotonic()
    try:
        h = ctx.cube.create(source, node=ctx.scope(target))
    except Exception as exc:  # noqa: BLE001
        rep.exclude(s, "create_failed", exc)
        return None
    s["sandbox_id"] = ctx.cube.sid(h)
    s["api_ms"] = ms_since(t0)
    guest_ready(ctx, rep, s, h, t0, cmd=f"cat {MARKER_PATH}", expect=token)
    if s["ok"] and ctx.master.host_of(s["sandbox_id"]) != target.ip:
        rep.exclude(s, "wrong_node")
    return h


def section_start_from_snapshot(ctx, rep):
    a = ctx.node_a
    token = uuid.uuid4().hex
    snap = snapshot_with_marker(ctx, ctx.template, a, token, remote=False)
    try:
        kill_quiet(ctx, ctx.cube.create(snap, node=ctx.scope(a)))
        for _ in range(ctx.samples):
            s = rep.sample("same", node=a.name)
            kill_quiet(ctx, timed_start(ctx, rep, s, snap, a, token))
    finally:
        delete_snapshot_quiet(ctx, snap)

    shared = ctx.cross_ready(rep, "cross-node")
    if shared:
        b = ctx.node_b
        for _ in range(ctx.cross_samples):
            s = rep.sample("cross", node=f"{a.name}->{b.name}")
            snap = None
            h = None
            try:
                snap = snapshot_with_marker(ctx, shared, a, token, remote=True)
                h = timed_start(ctx, rep, s, snap, b, token)
                if h is not None and ctx.master.host_of(ctx.cube.sid(h)) != b.ip:
                    rep.exclude(s, "not_cross_node")
            except Exception as exc:  # noqa: BLE001
                rep.exclude(s, "setup_failed", exc)
            finally:
                kill_quiet(ctx, h)
                delete_snapshot_quiet(ctx, snap)
    rep.table("Start from snapshot", [
        ("same node (node A)", "same"),
        ("cross node (node A -> node B, cold)", "cross"),
    ], [
        ("api_ms", "Control plane returned", "ms"),
        ("ready_ms", "Guest command passes and marker present", "ms"),
    ])
    rep.note("Each cross-node sample uses a fresh snapshot published to shared storage before "
             "the timer starts, so every cross-node start is a cold first start on the target.")


# ---------------------------------------------------------------------------
# 5.4 Pause
# ---------------------------------------------------------------------------
FILL_CODE = """
import hashlib, os
_cb_size = {mb} * 1024 * 1024
_cb_buf = bytearray(_cb_size)
_cb_view = memoryview(_cb_buf)
for _cb_off in range(0, _cb_size, 1 << 20):
    _cb_view[_cb_off:_cb_off + (1 << 20)] = os.urandom(min(1 << 20, _cb_size - _cb_off))
print(hashlib.sha256(_cb_view).hexdigest())
"""

FRAGMENT_CODE = """
_cb_n = 0
for _cb_off in range(0, _cb_size, {stride} * 4096):
    _cb_buf[_cb_off] = (_cb_buf[_cb_off] + 1) & 0xFF
    _cb_n += 1
print(_cb_n, hashlib.sha256(_cb_view).hexdigest())
"""

VERIFY_CODE = "print(hashlib.sha256(_cb_view).hexdigest())"


def run_code_checked(ctx, h, code, timeout=600):
    err, out = ctx.cube.run_code(h, code, timeout=timeout)
    if err:
        raise RuntimeError(f"guest code failed: {err}")
    return out.strip()


def wait_code(ctx, h, code, expect, timeout=None):
    """Retry guest code until the kernel answers after a resume; check its output."""
    deadline = time.monotonic() + (timeout or ctx.ready_timeout)
    while True:
        try:
            out = run_code_checked(ctx, h, code, timeout=60)
            if out != expect:
                raise DataMismatch(f"guest memory checksum {out[:16]} != {expect[:16]}")
            return
        except DataMismatch:
            raise
        except Exception:  # noqa: BLE001 - kernel still coming back
            if time.monotonic() >= deadline:
                raise GuestTimeout("guest kernel did not answer after resume")
            time.sleep(ctx.poll_s * 5)


def measure_pause(ctx, s, h, host):
    """Pause h and fill s with client time, Cubelet stage times and VMM bytes."""
    sid = ctx.cube.sid(h)
    before = vmm_snapshot_records(ctx, sid, host)
    t0 = time.monotonic()
    ctx.cube.pause_nowait(h)
    s["client_ms"], info = wait_state(ctx, h, "paused", t0)
    s["pause_snapshot_id"] = info.get("pause_snapshot_id")
    timing = pause_timing(ctx, s["pause_snapshot_id"], host)
    if timing:
        s["cubelet_ms"] = float(timing.get("cubelet_total_ms") or 0) or None
        s["vmm_ms"] = float(timing.get("vmm_pause_write_sync_ms") or 0) or None
        if timing.get("memory_clone_ms") is not None:
            s["memory_clone_ms"] = float(timing["memory_clone_ms"])
    if before is not None:
        def new_record():
            records = vmm_snapshot_records(ctx, sid, host)
            return records if records is not None and len(records) > len(before) else None
        after = wait_until(new_record, 5, poll=0.2)
        if after:
            mechanism, written, total = after[-1]
            s["dump_mechanism"] = mechanism
            s["written_bytes"] = written
            s["written_mib"] = written / 1048576.0
            if total:
                s["guest_mem_bytes"] = total
                s["ratio_mem"] = written / float(total)


def pause_sample(ctx, rep, r1, r2, node, mb, expected_bytes):
    """Round 1 and round 2 on one sandbox; returns the handle left to destroy."""
    h = None
    try:
        h = create_ready(ctx, ctx.template, node)
        r1["sandbox_id"] = r2["sandbox_id"] = ctx.cube.sid(h)
        digest = run_code_checked(ctx, h, FILL_CODE.format(mb=mb))
    except Exception as exc:  # noqa: BLE001
        rep.exclude(r1, "setup_failed", exc)
        rep.exclude(r2, "setup_failed", exc)
        return h
    try:
        measure_pause(ctx, r1, h, node.ip)
    except Exception as exc:  # noqa: BLE001
        rep.exclude(r1, "pause_failed", exc)
        rep.exclude(r2, "setup_failed", "round 1 pause failed")
        return h
    try:
        h = ctx.cube.connect(r1["sandbox_id"], node=ctx.scope(node))
        wait_code(ctx, h, VERIFY_CODE, digest)
    except (DataMismatch, GuestTimeout) as exc:
        rep.exclude(r1, "data_lost", exc)
        rep.exclude(r2, "setup_failed", "resume after round 1 lost data")
        return h
    except Exception as exc:  # noqa: BLE001
        rep.exclude(r2, "setup_failed", exc)
        return h
    try:
        out = run_code_checked(ctx, h, FRAGMENT_CODE.format(stride=ctx.pause_stride)).split()
        r2["dirty_pages"] = int(out[0])
        digest = out[1]
        measure_pause(ctx, r2, h, node.ip)
    except Exception as exc:  # noqa: BLE001
        rep.exclude(r2, "pause_failed", exc)
        return h
    try:
        h = ctx.cube.connect(r2["sandbox_id"], node=ctx.scope(node))
        wait_code(ctx, h, VERIFY_CODE, digest)
    except (DataMismatch, GuestTimeout) as exc:
        rep.exclude(r2, "data_lost", exc)
        return h
    except Exception as exc:  # noqa: BLE001
        rep.exclude(r2, "resume_failed", exc)
        return h
    if r2.get("written_bytes") is not None:
        r2["ratio_expected"] = r2["written_bytes"] / float(expected_bytes)
        if r1.get("written_bytes"):
            r2["ratio_prev"] = r2["written_bytes"] / float(r1["written_bytes"])
        if r2.get("ratio_prev", 0) >= ctx.full_redump_ratio:
            rep.exclude(r2, "full_redump", f"wrote {r2['ratio_prev']:.2f} of the round-1 bytes")
        elif r2.get("ratio_mem", 0) >= ctx.full_redump_ratio:
            rep.exclude(r2, "full_redump", f"wrote {r2['ratio_mem']:.2f} of guest memory")
    return h


def section_pause(ctx, rep):
    a = ctx.node_a
    mb = ctx.pause_mem_mb
    expected_pages = int(math.ceil(mb * 256 / ctx.pause_stride))
    expected_bytes = expected_pages * 4096
    kill_quiet(ctx, ctx.cube.create(ctx.template, node=ctx.scope(a)))
    for _ in range(ctx.samples):
        r1 = rep.sample("r1", node=a.name)
        r2 = rep.sample("r2", node=a.name, expected_dirty_bytes=expected_bytes)
        kill_quiet(ctx, pause_sample(ctx, rep, r1, r2, a, mb, expected_bytes))
    rep.table(f"Pause on {a.label}", [
        (f"round 1: warm template, {mb} MiB block", "r1"),
        (f"round 2: after resume, 1 page dirty per {ctx.pause_stride}", "r2"),
    ], [
        ("client_ms", "Pause (client, until state=paused)", "ms"),
        ("cubelet_ms", "Cubelet pause total", "ms"),
        ("memory_clone_ms", "Cubelet memory base clone", "ms"),
        ("vmm_ms", "VMM pause + write + sync", "ms"),
        ("written_mib", "Bytes written", "MiB"),
        ("ratio_mem", "Incremental ratio (written / guest memory)", "x"),
        ("ratio_prev", "Written / round-1 written", "x"),
        ("ratio_expected", "Written / expected dirty", "x"),
    ])
    mechanisms = {}
    for s in rep.samples:
        if s["variant"] == "r2" and s.get("dump_mechanism"):
            mechanisms[s["dump_mechanism"]] = mechanisms.get(s["dump_mechanism"], 0) + 1
    rep.note(f"Round 2 dirties {expected_pages} pages ({expected_bytes / 1048576.0:.1f} MiB expected). "
             "Bytes and guest memory size come from the VMM log. A round-2 dump that writes at "
             f"least {ctx.full_redump_ratio:.0%} of the round-1 bytes or of guest memory is "
             "excluded as full_redump rather than counted as an incremental pause; the VMM's "
             "mechanism name is not used for this, since PagemapAnon also writes only pages "
             "changed since the last restore. Round-2 mechanisms: "
             f"{', '.join(f'{k}={v}' for k, v in sorted(mechanisms.items())) or 'not measured'}.")
    if not any(s.get("written_bytes") is not None for s in rep.samples):
        rep.note(f"Bytes written not measured: {ctx.vmm_log} is not readable on {a.label} "
                 "(run on the node, or set CUBE_BENCH_NODE_EXEC / VMM_LOG); the incremental "
                 "check could not run.")
    if not ctx.pause_timing_dir:
        rep.note("Cubelet stage times not measured: set CUBE_PAUSE_TIMING_DIR on Cubelet and "
                 "CUBE_BENCH_PAUSE_TIMING_DIR to the same path.")
    else:
        rep.note("Bytes written only cover the VMM's memory dump. Before it, Cubelet clones the "
                 "memory base file into the new pause package (Cubelet memory base clone); when "
                 "that clone copies the whole file instead of sharing extents, the pause pays a "
                 "full copy even though the dump itself is incremental.")


# ---------------------------------------------------------------------------
# 5.5 Resume
# ---------------------------------------------------------------------------
def resume_sample(ctx, rep, s, template, origin, target, token, remote):
    h = None
    try:
        h = create_ready(ctx, template, origin)
        s["sandbox_id"] = ctx.cube.sid(h)
        if ctx.master.host_of(s["sandbox_id"]) != origin.ip:
            raise RuntimeError(f"sandbox was not placed on {origin.name}")
        write_marker(ctx, h, token)
        ctx.cube.pause_nowait(h)
        wait_state(ctx, h, "paused", time.monotonic(), poll=0.1)
        if remote and not wait_remote_ready(ctx, lambda: ctx.cube.info(h)["pause_remote_status"]):
            raise TimeoutError("pause package not published to shared storage")
    except Exception as exc:  # noqa: BLE001
        rep.exclude(s, "setup_failed", exc)
        return h
    t0 = time.monotonic()
    try:
        h = ctx.cube.connect(s["sandbox_id"], node=ctx.scope(target))
    except Exception as exc:  # noqa: BLE001
        rep.exclude(s, "resume_failed", exc)
        return h
    s["api_ms"] = ms_since(t0)
    guest_ready(ctx, rep, s, h, t0, cmd=f"cat {MARKER_PATH}", expect=token)
    if s["ok"] and ctx.master.host_of(s["sandbox_id"]) != target.ip:
        rep.exclude(s, "wrong_node")
    return h


def section_resume(ctx, rep):
    a = ctx.node_a
    token = uuid.uuid4().hex
    for _ in range(ctx.samples):
        s = rep.sample("same", node=a.name)
        kill_quiet(ctx, resume_sample(ctx, rep, s, ctx.template, a, a, token, remote=False))
    shared = ctx.cross_ready(rep, "cross-node")
    if shared:
        b = ctx.node_b
        for _ in range(ctx.cross_samples):
            s = rep.sample("cross", node=f"{a.name}->{b.name}")
            kill_quiet(ctx, resume_sample(ctx, rep, s, shared, a, b, token, remote=True))
    rep.table("Resume", [
        ("same node (node A)", "same"),
        ("cross node (node A -> node B)", "cross"),
    ], [
        ("api_ms", "connect returned", "ms"),
        ("ready_ms", "Guest command via proxy passes, data intact", "ms"),
    ])
    rep.note("Resume uses connect, with distribution_scope=[target] when placement is pinned "
             "(multi-node clusters). The guest check goes through "
             "CubeProxy and reads a marker written before the pause, so the cross-node value "
             "includes the proxy route update and fails as data_lost if the data is gone.")


# ---------------------------------------------------------------------------
# 5.6 Destroy
# ---------------------------------------------------------------------------
def section_destroy(ctx, rep):
    a = ctx.node_a
    checked = ctx.access.available(a.ip)
    for state in ("running", "paused"):
        for _ in range(ctx.samples):
            s = rep.sample(state, node=a.name)
            h = None
            try:
                h = create_ready(ctx, ctx.template, a)
                sid = s["sandbox_id"] = ctx.cube.sid(h)
                ctx.cube.run(h, "dd if=/dev/urandom of=/root/cubebench_fill bs=1M count=16 && sync")
                if state == "paused":
                    ctx.cube.pause_nowait(h)
                    wait_state(ctx, h, "paused", time.monotonic(), poll=0.1)
            except Exception as exc:  # noqa: BLE001
                rep.exclude(s, "setup_failed", exc)
                kill_quiet(ctx, h)
                continue
            t0 = time.monotonic()
            try:
                ctx.cube.kill(h)
            except Exception as exc:  # noqa: BLE001
                rep.exclude(s, "destroy_failed", exc)
                continue
            s["api_ms"] = ms_since(t0)

            def unlisted(sid=sid):
                try:
                    return ctx.master.sandbox_info(sid) is None
                except Exception:  # noqa: BLE001 - transient read, keep polling
                    return False
            gone = wait_until(unlisted, ctx.op_timeout, poll=0.05)
            if not gone:
                rep.exclude(s, "still_listed")
                continue
            s["gone_ms"] = ms_since(t0)
            if checked:
                left = []
                measured = True

                def clean():
                    nonlocal measured
                    found = residue(ctx, sid, a.ip)
                    if found is None:
                        measured = False
                        return False
                    left[:] = found
                    return not left
                if wait_until(clean, ctx.residue_grace, poll=0.5):
                    s["residue_clear_ms"] = ms_since(t0)
                elif not measured:
                    rep.exclude(s, "residue_unmeasured", "node residue read failed")
                else:
                    rep.exclude(s, "residue", "; ".join(left[:5]))
    rep.table(f"Destroy on {a.label}", [("running", "running"), ("paused", "paused")], [
        ("api_ms", "DELETE returned", "ms"),
        ("gone_ms", "CubeMaster no longer lists it", "ms"),
        ("residue_clear_ms", "No writable disk or mount left on node", "ms"),
    ])
    if checked:
        rep.note(f"A sample whose sandbox still has a device-mapper volume, mount, loop device, "
                 f"runtime dir or file under {ctx.residue_roots} on the node "
                 f"{ctx.residue_grace:.0f} s after deletion is excluded as residue.")
    else:
        rep.note(f"Residue not checked: {a.label} is not this host and CUBE_BENCH_NODE_EXEC is not set.")


# ---------------------------------------------------------------------------
# 5.7 Volume hot-plug
# ---------------------------------------------------------------------------
def section_volume(ctx, rep):
    a = ctx.node_a
    try:
        probe_vol = ctx.cube.volume_create("cubebench-" + uuid.uuid4().hex[:12], ctx.volume_driver)
    except Exception as exc:  # noqa: BLE001
        rep.skip(f"cannot create a volume with driver {ctx.volume_driver or '(default plugin)'} "
                 f"(set CUBE_BENCH_VOLUME_DRIVER to a configured plugin): {exc}")
        return
    try:
        ctx.cube.volume_destroy(probe_vol)
    except Exception:  # noqa: BLE001 - cleanup only
        pass
    unclean = 0
    for i in range(ctx.samples):
        s = rep.sample("attach", node=a.name)
        h = vol = None
        path = f"/mnt/cubebench_vol_{i}"
        try:
            h = create_ready(ctx, ctx.template, a)
            vol = ctx.cube.volume_create("cubebench-" + uuid.uuid4().hex[:12], ctx.volume_driver)
        except Exception as exc:  # noqa: BLE001
            rep.exclude(s, "setup_failed", exc)
            kill_quiet(ctx, h)
            continue
        try:
            t0 = time.monotonic()
            try:
                ctx.cube.attach_volume(h, vol, path)
            except Exception as exc:  # noqa: BLE001
                rep.exclude(s, "attach_failed", exc)
                try:
                    _, out = ctx.cube.run(h, f"mountpoint -q {path} && echo mounted || echo clean")
                    s["rollback_clean"] = out.strip() == "clean"
                except Exception:  # noqa: BLE001 - rollback state unknown
                    s["rollback_clean"] = None
                unclean += 1 if s["rollback_clean"] is False else 0
                continue
            s["api_ms"] = ms_since(t0)
            guest_ready(ctx, rep, s, h, t0, key="writable_ms",
                        cmd=f"echo ok > {path}/.cubebench && sync && cat {path}/.cubebench",
                        expect="ok")
        finally:
            kill_quiet(ctx, h)
            try:
                if vol:
                    ctx.cube.volume_destroy(vol)
            except Exception:  # noqa: BLE001 - cleanup only
                pass
    rep.table(f"Volume hot-plug on {a.label}", [("attach", "attach")], [
        ("api_ms", "Attach API returned", "ms"),
        ("writable_ms", "Guest path writable", "ms"),
    ])
    rep.note("Timing starts when the attach request is sent. Attaches that fail (and are rolled "
             "back) are excluded as attach_failed; their mount point is then checked in the guest"
             + (f", and {unclean} rollback(s) left it mounted." if unclean else "."))


# ---------------------------------------------------------------------------
# 5.8 Auto-pause to next available
# ---------------------------------------------------------------------------
def section_autopause(ctx, rep):
    a = ctx.node_a
    n = ctx.autopause_samples
    token = uuid.uuid4().hex
    variants = ["data"] * n + ["control"] * n
    handles = [None] * len(variants)
    samples = [rep.sample(v, node=a.name) for v in variants]

    def setup(i, barrier):
        barrier.wait()
        try:
            handles[i] = create_ready(
                ctx, ctx.template, a, timeout=ctx.autopause_timeout,
                lifecycle={"on_timeout": "pause", "auto_resume": True})
            samples[i]["sandbox_id"] = ctx.cube.sid(handles[i])
            write_marker(ctx, handles[i], token)
        except Exception as exc:  # noqa: BLE001
            rep.exclude(samples[i], "setup_failed", exc)

    try:
        parallel(len(variants), setup)
        for i, s in enumerate(samples):
            if not s["ok"]:
                continue
            paused = wait_until(lambda: ctx.cube.info(handles[i])["state"] == "paused",
                                ctx.autopause_timeout + 180, poll=0.5)
            if not paused:
                rep.exclude(s, "not_auto_paused")
        for i, s in enumerate(samples):
            if not s["ok"]:
                continue
            t0 = time.monotonic()
            h = handles[i]
            if s["variant"] == "control":
                try:
                    h = handles[i] = ctx.cube.connect(s["sandbox_id"])
                except Exception as exc:  # noqa: BLE001
                    rep.exclude(s, "resume_failed", exc)
                    continue
                s["api_ms"] = ms_since(t0)
            guest_ready(ctx, rep, s, h, t0, cmd=f"cat {MARKER_PATH}", expect=token)
    finally:
        kill_quiet(ctx, *handles)
    rep.table(f"Auto-pause to next available on {a.label}", [
        ("data plane (request through proxy wakes it)", "data"),
        ("control plane (connect)", "control"),
    ], [
        ("api_ms", "connect returned", "ms"),
        ("ready_ms", "Guest command passes, data intact", "ms"),
    ])
    rep.note(f"Sandboxes are created with timeout={ctx.autopause_timeout}s and "
             "lifecycle on_timeout=pause, auto_resume=true, and left idle until the control plane "
             "reports them paused. The data-plane variant times the first guest command sent "
             "through CubeProxy; the control-plane variant calls connect first.")


# ---------------------------------------------------------------------------
# 5.9 Proxy path overhead
# ---------------------------------------------------------------------------
def section_proxy(ctx, rep):
    local_node = next((n for n in ctx.nodes if n.ip in ctx.access.local_ips), None)
    node = local_node or ctx.node_a
    label = node.label if node.label != "node" else "the local Cubelet node"
    caller = node.ip if local_node else source_ip_towards(node.ip)
    h = create_ready(ctx, ctx.template, node)
    try:
        info = ctx.master.sandbox_info(ctx.cube.sid(h), ENVD_PORT, caller)
        endpoint = (info or {}).get("exposed_port_endpoint") or ""
        if ":" not in endpoint:
            rep.skip(f"CubeMaster returned no direct endpoint for port {ENVD_PORT}")
            return
        host, port = endpoint.rsplit(":", 1)
        direct = ctx.cube.direct(h, host, port)
        try:
            rc, _ = ctx.cube.run(direct, "true", timeout=10)
            if rc != 0:
                raise RuntimeError(f"exit {rc}")
        except Exception as exc:  # noqa: BLE001
            rep.skip(f"the direct guest port is not reachable from this host ({exc}); "
                     "run on a Cubelet node")
            return
        for mode in ("keepalive", "newconn"):
            for _ in range(10):
                ctx.cube.run(h, "true")
                ctx.cube.run(direct, "true")
            for _ in range(ctx.proxy_samples):
                for path, handle in (("proxy", h), ("direct", direct)):
                    s = rep.sample(f"{path}-{mode}")
                    if mode == "newconn":
                        ctx.cube.reset_connection(handle)
                    t0 = time.monotonic()
                    try:
                        rc, _ = ctx.cube.run(handle, "true")
                        if rc != 0:
                            raise RuntimeError(f"exit {rc}")
                        s["cmd_ms"] = ms_since(t0)
                    except Exception as exc:  # noqa: BLE001
                        rep.exclude(s, "command_failed", exc)
    finally:
        kill_quiet(ctx, h)
    rep.table(f"Guest command latency on {label}", [
        ("via CubeProxy, keep-alive", "proxy-keepalive"),
        ("direct guest port, keep-alive", "direct-keepalive"),
        ("via CubeProxy, new connection", "proxy-newconn"),
        ("direct guest port, new connection", "direct-newconn"),
    ], [("cmd_ms", "envd process.Start `true`", "ms")])
    rows = []
    for mode, label in (("keepalive", "keep-alive"), ("newconn", "new connection")):
        p, d = rep.stats(f"proxy-{mode}", "cmd_ms"), rep.stats(f"direct-{mode}", "cmd_ms")
        cells = []
        for k in ("avg", "p50", "p95"):
            cells.append(fmt_value(p[k] - d[k], "ms") if p[k] is not None and d[k] is not None else "-")
        rows.append([label] + cells)
    rep.raw_table("Proxy overhead (proxy minus direct)", ["Connection", "avg", "p50", "p95"], rows)
    rep.note("Both paths send the identical envd request; the direct path dials the endpoint "
             "CubeMaster hands to CubeProxy for this caller, so the difference is the proxy hop.")


# ---------------------------------------------------------------------------
# 5.10 Concurrent file writes
# ---------------------------------------------------------------------------
WRITE_CHUNK_MB = 16
WRITE_DIR = "/var/tmp/cubebench_fw"
WRITE_SRC = "/dev/shm/cubebench_src"

# Each writer lays the staged random chunk down {chunks} times at increasing
# offsets, so a file of any size needs only one small chunk in guest tmpfs.
WRITE_SCRIPT = r"""
set -u
d=__DIR__
rm -rf "$d" && mkdir -p "$d" && sync
echo 3 > /proc/sys/vm/drop_caches 2>/dev/null || true
flag=oflag=direct
dd if=__SRC__ of="$d/probe" bs=1M count=1 $flag status=none 2>/dev/null || flag=conv=fsync
rm -f "$d/probe"
w() {{
  j=0
  while [ "$j" -lt {chunks} ]; do
    dd if=__SRC__ of="$1" bs=1M count={chunk} seek=$((j * {chunk})) conv=notrunc $flag status=none || return 1
    j=$((j + 1))
  done
}}
s=$(date +%s%N)
pids=""
for i in $(seq 1 {n}); do
  w "$d/f$i" & pids="$pids $!"
done
rc=0
for p in $pids; do wait "$p" || rc=1; done
e=$(date +%s%N)
rm -rf "$d"
[ "$rc" -eq 0 ] || exit 1
echo "$flag $((e - s))"
""".replace("__DIR__", WRITE_DIR).replace("__SRC__", WRITE_SRC)


def section_concurrent_write(ctx, rep):
    a = ctx.node_a
    n, chunk = ctx.write_workers, WRITE_CHUNK_MB
    h = create_ready(ctx, ctx.template, a)
    flag = "-"
    try:
        rc, out = ctx.cube.run(h, (
            f"mkdir -p {WRITE_DIR} && head -c {chunk}M /dev/urandom > {WRITE_SRC} && "
            f"df -Pk {WRITE_DIR} | awk 'NR==2 {{print $4}}'"), timeout=300)
        if rc != 0 or not out.strip().isdigit():
            rep.skip(f"cannot stage a {chunk} MiB random chunk in guest {WRITE_SRC}: {out.strip()[:80]}")
            return
        # All writers' files must fit in the guest's writable layer at once.
        fit = int(out.strip()) // 1024 * 7 // 10 // n
        mb = min(ctx.write_mb, fit) // chunk * chunk
        if mb < chunk:
            rep.skip(f"guest has {int(out.strip()) // 1024} MiB free, too little for {n} writers")
            return
        if mb < ctx.write_mb:
            rep.note(f"File size lowered from {ctx.write_mb} to {mb} MiB so {n} files fit in 70% of "
                     f"the guest's {int(out.strip()) // 1024} MiB free writable space.")
        plan = [("single", 1), ("multi", n)]
        for _ in range(ctx.write_rounds + 1):
            for variant, writers in plan:
                s = rep.sample(variant, writers=writers)
                try:
                    script = WRITE_SCRIPT.format(n=writers, chunk=chunk, chunks=mb // chunk)
                    rc, out = ctx.cube.run(h, script, timeout=1800)
                    if rc != 0:
                        raise RuntimeError(f"exit {rc}: {out.strip()[:80]}")
                    flag, ns = out.split()[-2:]
                    s["mbps"] = writers * mb / (int(ns) / 1e9)
                except Exception as exc:  # noqa: BLE001
                    rep.exclude(s, "write_failed", exc)
        warm = {"single": False, "multi": False}
        for s in rep.samples:
            if not warm[s["variant"]]:
                warm[s["variant"]] = True
                rep.exclude(s, "warmup")
    finally:
        kill_quiet(ctx, h)
    rep.table(f"Guest write throughput on {a.label} ({mb} MiB per file, {flag})", [
        ("1 writer, 1 file", "single"),
        (f"{n} writers, {n} separate files", "multi"),
    ], [("mbps", "Aggregate throughput", "MiB/s")])
    single, multi = rep.stats("single", "mbps"), rep.stats("multi", "mbps")
    if single["avg"] and multi["avg"]:
        ratio = multi["avg"] / single["avg"]
        verdict = "PASS" if ratio >= ctx.write_min_scaling else "FAIL"
        rep.raw_table("Scaling", ["Multi / single throughput", "Required", "Verdict"],
                      [[f"{ratio:.2f}x", f">= {ctx.write_min_scaling:.2f}x", verdict]])
        if verdict == "FAIL":
            rep.note(f"FAIL: {n} writers to unrelated files reached only {ratio:.2f}x the "
                     "single-writer throughput, i.e. concurrent writes collapsed to single-thread speed.")
    rep.note(f"Writes copy a {chunk} MiB random chunk staged in guest tmpfs before timing, so no "
             "image pull or data generation is in the samples; the first round of each mode is a "
             "discarded warm-up and page cache is dropped before every round.")


# ---------------------------------------------------------------------------
# 5.11 Concurrent pause
# ---------------------------------------------------------------------------
def detect_parallel_pause(ctx, rep, node):
    """Decide whether this backend exports concurrent pauses in parallel."""
    if ctx.pause_parallel in ("yes", "no"):
        return ctx.pause_parallel == "yes", "CUBE_BENCH_PAUSE_PARALLEL", None
    handles = []
    try:
        handles = [create_ready(ctx, ctx.template, node) for _ in range(3)]
        backend = ctx.cube.info(handles[0]).get("backend") or "default (xfs)"
        t0 = time.monotonic()
        ctx.cube.pause_nowait(handles[0])
        single, _ = wait_state(ctx, handles[0], "paused", t0)
        results = [None, None]

        def pause(i, barrier):
            barrier.wait()
            t = time.monotonic()
            ctx.cube.pause_nowait(handles[i + 1])
            _, info = wait_state(ctx, handles[i + 1], "paused", t, poll=0.05)
            results[i] = info.get("pause_snapshot_id")

        t1 = time.monotonic()
        parallel(2, pause)
        wall = ms_since(t1)
        timings = [pause_timing(ctx, snap, node.ip) for snap in results]
        if all(timings):
            ratio = intervals_overlap_ratio(pause_interval(timings[0]), pause_interval(timings[1]))
            return ratio >= 0.3, f"Cubelet pause timings (overlap {ratio:.2f})", backend
        return wall < 1.6 * single, (
            f"client wall time (2 concurrent {wall:.0f} ms vs 1 alone {single:.0f} ms)"), backend
    finally:
        kill_quiet(ctx, *handles)


def section_concurrent_pause(ctx, rep):
    a = ctx.node_a
    parallel_ok, method, backend = detect_parallel_pause(ctx, rep, a)
    for c in ctx.pause_tiers:
        variant = f"c={c}"
        for _ in range(max(1, math.ceil(ctx.samples / c))):
            handles = [None] * c
            try:
                for i in range(c):
                    handles[i] = create_ready(ctx, ctx.template, a)
                if parallel_ok:
                    def work(i, barrier, handles=handles, variant=variant):
                        s = rep.sample(variant)
                        barrier.wait()
                        t0 = time.monotonic()
                        try:
                            ctx.cube.pause_nowait(handles[i])
                            s["pause_ms"], _ = wait_state(ctx, handles[i], "paused", t0, poll=0.05)
                        except Exception as exc:  # noqa: BLE001
                            rep.exclude(s, "pause_failed", exc)
                    parallel(c, work)
                else:
                    submitted = time.monotonic()
                    for h in handles:
                        s = rep.sample(variant)
                        start = time.monotonic()
                        s["queue_ms"] = (start - submitted) * 1000.0
                        try:
                            ctx.cube.pause_nowait(h)
                            s["pause_ms"], _ = wait_state(ctx, h, "paused", start)
                            s["total_ms"] = ms_since(submitted)
                        except Exception as exc:  # noqa: BLE001
                            rep.exclude(s, "pause_failed", exc)
            except Exception as exc:  # noqa: BLE001
                rep.exclude(rep.sample(variant), "setup_failed", exc)
            finally:
                kill_quiet(ctx, *handles)
    tiers = [(f"c={c}", f"c={c}") for c in ctx.pause_tiers]
    if parallel_ok:
        rep.table(f"Concurrent pause on {a.label} (backend {backend or 'n/a'}: parallel export)",
                  tiers, [("pause_ms", "Pause per sandbox (concurrent)", "ms")])
        rep.note(f"Parallel export detected by {method}; all pauses of a tier start together.")
    else:
        rep.table(f"Concurrent pause on {a.label} (backend {backend or 'n/a'}: "
                  "UNSUPPORTED PARALLEL EXPORT, queued)", tiers, [
                      ("pause_ms", "Pause service time (one at a time)", "ms"),
                      ("queue_ms", "Queued: unsupported parallel export", "ms"),
                      ("total_ms", "Queued + service", "ms"),
                  ])
        rep.note(f"This backend does not export pauses in parallel (decided by {method}), so no "
                 "concurrent export was issued: each tier's pauses were queued and run one at a "
                 "time. Queue time is the cost of the unsupported parallel export, not a pause "
                 "performance regression.")


# ---------------------------------------------------------------------------
# Entry point
# ---------------------------------------------------------------------------
SECTIONS = {
    "5.1": ("Template Build", section_template_build),
    "5.2": ("Create from Template", section_create_from_template),
    "5.3": ("Start from Snapshot", section_start_from_snapshot),
    "5.4": ("Pause", section_pause),
    "5.5": ("Resume", section_resume),
    "5.6": ("Destroy", section_destroy),
    "5.7": ("Volume Hot-Plug", section_volume),
    "5.8": ("Auto-Pause to Next Available", section_autopause),
    "5.9": ("Proxy Path Overhead", section_proxy),
    "5.10": ("Concurrent File Writes", section_concurrent_write),
    "5.11": ("Concurrent Pause", section_concurrent_pause),
}


def run_section(section, ctx):
    title, fn = SECTIONS[section]
    rep = Report(section, title)
    rep.note("Node A hosts the same-node samples" + (
        "; node B is the cross-node target." if ctx.node_b else "; no node B (single-node cluster)."))
    fn(ctx, rep)
    return rep


def build_ctx():
    master = Master(
        os.environ.get("CUBE_MASTER_IP", "127.0.0.1"), os.environ.get("CUBE_MASTER_PORT", "8089"),
        os.environ.get("CUBE_OPS_IP") or os.environ.get("CUBE_MASTER_IP", "127.0.0.1"),
        os.environ.get("CUBE_OPS_PORT", "3010"))
    access = NodeAccess(os.environ.get("CUBE_BENCH_NODE_EXEC", ""), local_ips())
    return Ctx(Cube(), master, access, master.nodes())


def main(argv=None, ctx_factory=build_ctx):
    p = argparse.ArgumentParser(description=__doc__,
                                formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--section", required=True, choices=sorted(SECTIONS, key=lambda s: int(s.split(".")[1])))
    p.add_argument("--md", required=True, help="markdown fragment output path")
    p.add_argument("--json", help="raw samples output path")
    a = p.parse_args(argv)
    rep = Report(a.section, SECTIONS[a.section][0])
    rc = 0
    try:
        rep = run_section(a.section, ctx_factory())
    except Exception as exc:  # noqa: BLE001 - always leave a readable report line
        rep.skip(f"collector error: {exc!r}")
        rc = 1
    with open(a.md, "w") as f:
        f.write(rep.markdown())
    if a.json:
        with open(a.json, "w") as f:
            json.dump(rep.to_json(), f, indent=2, default=str)
    sys.stdout.write(rep.markdown())
    return rc


if __name__ == "__main__":
    raise SystemExit(main())
