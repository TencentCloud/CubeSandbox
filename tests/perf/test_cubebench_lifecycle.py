"""Offline checks for cubebench_lifecycle: parsers, statistics and every section
driven end to end against an in-memory fake cluster."""

import collections
import io
import json
import os
import re
import tempfile
import threading
import unittest
from contextlib import redirect_stdout
from datetime import datetime, timedelta, timezone
from pathlib import Path
from unittest.mock import patch

import cubebench_lifecycle as lc

NODE_A, NODE_B = "10.0.0.1", "10.0.0.2"


class Handle:
    def __init__(self, sid):
        self.sandbox_id = sid
        self.direct = False


class FakeSandbox:
    def __init__(self, sid, node, template, lifecycle):
        self.sid = sid
        self.node = node
        self.template = template
        self.state = "running"
        self.files = {}
        self.digest = None
        self.pauses = 0
        self.autopause = bool(lifecycle)
        self.volumes = set()


class FakeCube:
    """Just enough of the SDK facade for the sections to run their real logic."""

    def __init__(self, cluster):
        self.c = cluster

    def _sb(self, h):
        return self.c.sandboxes[h.sandbox_id]

    def create(self, template, node=None, timeout=3600, lifecycle=None):
        with self.c.lock:
            self.c.seq += 1
            sid = f"sb-{self.c.seq}"
            sb = FakeSandbox(sid, node or NODE_A, template, lifecycle)
            snap = self.c.snapshots.get(template)
            if snap:
                sb.files = dict(snap)
            self.c.sandboxes[sid] = sb
        return Handle(sid)

    def connect(self, sandbox_id, node=None):
        sb = self.c.sandboxes[sandbox_id]
        if node:
            sb.node = node
        sb.state = "running"
        sb.autopause = False
        return Handle(sandbox_id)

    @staticmethod
    def sid(h):
        return h.sandbox_id

    def run(self, h, cmd, timeout=30):
        sb = self._sb(h)
        if sb.state == "paused":
            if not sb.autopause:
                raise RuntimeError("sandbox paused")
            sb.state = "running"
            sb.autopause = False
        m = re.match(r"echo (\w+) > (\S+) && sync && cat \S+$", cmd)
        if m:
            path = m.group(2)
            if path.startswith("/mnt/") and path.rsplit("/", 1)[0] not in sb.volumes:
                return 1, ""
            sb.files[path] = m.group(1)
            return 0, m.group(1) + "\n"
        m = re.match(r"cat (\S+)$", cmd)
        if m:
            if self.c.lose_data:
                return 0, "garbage\n"
            return 0, sb.files.get(m.group(1), "") + "\n"
        if cmd.startswith("mountpoint"):
            return 0, "clean\n"
        if "head -c" in cmd and "df -Pk" in cmd:
            return 0, f"{self.c.guest_free_kb}\n"
        if "cubebench_fw" in cmd:
            self.c.write_chunks.append(int(re.search(r'-lt (\d+) \]', cmd).group(1)))
            writers = int(re.search(r"seq 1 (\d+)", cmd).group(1))
            secs = 1.0 if self.c.write_scales else float(writers)
            return 0, f"oflag=direct {int(secs * 1e9)}\n"
        return 0, "ok\n"

    def run_code(self, h, code, timeout=600):
        sb = self._sb(h)
        if "os.urandom" in code:
            if self.c.fill_fails:
                return "guest allocation failed", ""
            sb.digest = "d" * 64
            return None, sb.digest + "\n"
        if "_cb_n = 0" in code:
            sb.digest = "e" * 64
            return None, f"16384 {sb.digest}\n"
        return None, sb.digest + "\n"

    def pause_nowait(self, h):
        sb = self._sb(h)
        sb.pauses += 1
        sb.state = "paused"
        snap = f"snap-{sb.sid}-{sb.pauses}"
        sb.pause_snapshot_id = snap
        full = sb.pauses == 1 or self.c.always_full
        written = 1 << 30 if full else 64 << 20
        self.c.vmm[sb.sid].append(
            f"{sb.sid} --- INFO --- PagemapAnon snapshot: total={2 << 30} bytes (524288 pages), "
            f"anon={written} bytes (1 pages), savings=50.0%")
        self.c.vmm[sb.sid].append(
            f"{sb.sid} --- INFO --- PagemapAnon snapshot saved: {written} anon bytes written to /x")
        with self.c.lock:
            if self.c.serial_pause:
                start = self.c.clock
                self.c.clock += 1.0
            else:
                start = 0.0
                self.c.clock = 1.0
        end = datetime(2026, 1, 1, tzinfo=timezone.utc) + timedelta(seconds=start + 1.0)
        self.c.timings[snap] = {
            "cubelet_total_ms": 1000.0, "vmm_pause_write_sync_ms": 600.0,
            "memory_clone_ms": 4.0 if sb.pauses == 1 else 350.0,
            "recorded_at": end.strftime("%Y-%m-%dT%H:%M:%S.%f") + "123Z"}

    def info(self, h):
        sb = self._sb(h)
        if sb.autopause and sb.state == "running" and sb.files.get(lc.MARKER_PATH):
            sb.state = "paused"
        return {"state": sb.state, "backend": "cubestor",
                "pause_snapshot_id": getattr(sb, "pause_snapshot_id", None),
                "pause_remote_status": "ready"}

    def kill(self, h):
        with self.c.lock:
            self.c.sandboxes.pop(h.sandbox_id, None)
            self.c.killed += 1

    def snapshot(self, h):
        sb = self._sb(h)
        sid = f"snap-{len(self.c.snapshots) + 1}"
        self.c.snapshots[sid] = dict(sb.files)
        return sid

    def snapshot_remote_status(self, snapshot_id):
        return "ready"

    def delete_snapshot(self, snapshot_id):
        self.c.snapshots.pop(snapshot_id, None)

    def volume_create(self, name, driver=None):
        return "vol-" + name

    def attach_volume(self, h, volume_id, path):
        if self.c.attach_fails:
            raise RuntimeError("shim cannot hot-plug")
        self._sb(h).volumes.add(path)

    def volume_destroy(self, volume_id):
        pass

    def direct(self, h, host, port):
        d = Handle(h.sandbox_id)
        d.direct = True
        return d

    @staticmethod
    def reset_connection(h):
        pass


class FakeMaster:
    def __init__(self, cluster):
        self.c = cluster
        self.jobs = {}

    def nodes(self):
        return [lc.Node("node-a", NODE_A), lc.Node("node-b", NODE_B)]

    def sandbox_info(self, sandbox_id, container_port=None, caller_host_ip=None):
        sb = self.c.sandboxes.get(sandbox_id)
        if sb is None:
            return None
        return {"host_ip": sb.node, "exposed_port_endpoint": "192.168.0.9:49983"}

    def host_of(self, sandbox_id):
        return (self.sandbox_info(sandbox_id) or {}).get("host_ip")

    def template_info(self, template_id):
        return {"backend": self.c.backend}

    def template_build(self, image, node_ip, nonce):
        n = len(self.jobs) + 1
        downloaded = 123 if n == 1 else 0
        phases = ["PULLING", "PULLING", "UNPACKING", "BUILDING_EXT4", "CREATING_TEMPLATE",
                  "SNAPSHOTTING", "READY"]
        if self.c.reuse_artifact and n > 1:
            phases = ["PULLING", "DISTRIBUTING", "CREATING_TEMPLATE", "READY"]
        self.jobs[f"job-{n}"] = {"phases": phases, "downloaded": downloaded, "i": 0,
                                 "tid": f"tpl-{n}"}
        return f"job-{n}", f"tpl-{n}"

    def template_job(self, job_id):
        j = self.jobs[job_id]
        phase = j["phases"][min(j["i"], len(j["phases"]) - 1)]
        j["i"] += 1
        return {"phase": phase, "status": "READY" if phase == "READY" else "RUNNING",
                "pull_downloaded_bytes": j["downloaded"]}

    def template_delete(self, template_id):
        self.c.deleted_templates.append(template_id)


class FakeAccess:
    def __init__(self, cluster, exec_template=""):
        self.c = cluster
        self.local_ips = {NODE_A, "127.0.0.1"}
        self.exec_template = exec_template

    def available(self, ip):
        return ip in self.local_ips or bool(self.exec_template)

    def run(self, ip, script, timeout=60):
        if not self.available(ip):
            return None
        m = re.search(r"grep -F -- (\S+) \S*vmm\.log", script)
        if m:
            return "\n".join(self.c.vmm[m.group(1).strip("'")]) + "\n"
        m = re.search(r"cat \S*/(snap-\S+)\.json", script)
        if m:
            t = self.c.timings.get(m.group(1).strip("'"))
            return json.dumps(t) if t else None
        m = re.search(r"grep -h -F -- (\S+) .*Cubelet-stat", script)
        if m:
            tid = m.group(1).strip("'")
            return (json.dumps({"InstanceId": tid + "_0", "Callee": "container-1-probe",
                                "CostTime": 420.5}) + "\n"
                    + json.dumps({"InstanceId": tid + "_0", "Callee": "cubebox-service",
                                  "CostTime": 999}) + "\n")
        if "/run/vc/sbs" in script:
            if self.c.residue_read_fails:
                return None
            return "dm:sb-x-rootfs\n" if self.c.leave_residue else ""
        return ""


class FakeCluster:
    def __init__(self, **flags):
        self.lock = threading.Lock()
        self.sandboxes = {}
        self.snapshots = {}
        self.timings = {}
        self.vmm = collections.defaultdict(list)
        self.seq = 0
        self.clock = 0.0
        self.killed = 0
        self.deleted_templates = []
        self.backend = "cubestor"
        self.lose_data = False
        self.always_full = False
        self.serial_pause = False
        self.write_scales = True
        self.attach_fails = False
        self.fill_fails = False
        self.leave_residue = False
        self.residue_read_fails = False
        self.reuse_artifact = False
        self.guest_free_kb = 960000
        self.write_chunks = []
        for k, v in flags.items():
            setattr(self, k, v)


FAST_ENV = {
    "CUBE_TEMPLATE_ID": "tpl-main",
    "CUBE_TEMPLATE_IMAGE": "example/image:latest",
    "CUBE_BENCH_SAMPLES": "3",
    "CUBE_BENCH_CROSS_SAMPLES": "2",
    "CUBE_BENCH_TPL_SAMPLES": "2",
    "CUBE_BENCH_TARGET_CONCURRENCY": "4",
    "CUBE_BENCH_POLL_MS": "1",
    "CUBE_BENCH_READY_TIMEOUT": "1",
    "CUBE_BENCH_PAUSE_TIMING_DIR": "/var/cubebench/pause",
    "CUBE_BENCH_PAUSE_TIERS": "1 3",
    "CUBE_BENCH_AUTOPAUSE_SAMPLES": "2",
    "CUBE_BENCH_PROXY_SAMPLES": "5",
    "CUBE_BENCH_WRITE_ROUNDS": "2",
    "CUBE_BENCH_RESIDUE_GRACE": "0.2",
}


def run(section, cluster=None, env=None, exec_template=""):
    cluster = cluster or FakeCluster()
    with patch.dict(os.environ, dict(FAST_ENV, **(env or {}))), \
            patch.object(lc.time, "sleep", lambda s: None):
        ctx = lc.Ctx(FakeCube(cluster), FakeMaster(cluster),
                     FakeAccess(cluster, exec_template), FakeMaster(cluster).nodes())
        rep = lc.run_section(section, ctx)
    return rep, cluster


def ok(rep, variant, key):
    return rep.values(variant, key)


def excluded(rep, variant):
    return [s["excluded"] for s in rep.samples if s["variant"] == variant and not s["ok"]]


class ParserTests(unittest.TestCase):
    def test_percentile_nearest_rank(self):
        self.assertEqual(lc.percentile(list(range(1, 101)), 95), 95)
        self.assertEqual(lc.percentile([3, 1, 2], 95), 3)
        self.assertIsNone(lc.percentile([], 95))

    def test_summarize_ignores_none(self):
        st = lc.summarize([1.0, None, 3.0])
        self.assertEqual((st["n"], st["avg"], st["min"], st["max"]), (2, 2.0, 1.0, 3.0))

    def test_vmm_lines(self):
        # Captured from a real round-1 / round-2 pause pair.
        sid = "7a4eb1f9d265482191e5c2b49a207cef --- 5822 --- INFO --- <vmm> memory_manager.rs:2415 -- "
        text = (
            sid + "PagemapAnon snapshot: total=2097152000 bytes (512000 pages), anon=574623744 bytes "
            "(140289 pages), savings=72.6%\n"
            + sid + "PagemapAnon snapshot saved: 574623744 anon bytes written to \"/a\"\n"
            "noise\n"
            + sid + "Soft-dirty snapshot (anon ∩ soft-dirty): total=2097152000 bytes (512000 pages), "
            "dirty=4096 bytes (1 pages), savings=99.9%\n"
            + sid + "Soft-dirty snapshot saved: 4096 dirty bytes written to \"/b\"\n"
            + sid + "PagemapAnon snapshot saved: 8192 anon bytes written to \"/c\"\n")
        self.assertEqual(lc.parse_vmm_snapshot_lines(text), [
            ("PagemapAnon", 574623744, 2097152000),
            ("Soft-dirty", 4096, 2097152000),
            ("PagemapAnon", 8192, None),
        ])

    def test_probe_sums_last_build_sandbox(self):
        lines = [
            {"InstanceId": "tpl-1-v1-old_0", "Callee": "container-1-probe", "CostTime": 9},
            {"InstanceId": "tpl-1_0", "Callee": "sandbox-probe", "CostTime": 10.5},
            {"InstanceId": "tpl-1_0", "Callee": "container-1-probe", "CostTime": 300},
            {"InstanceId": "tpl-1_0", "Callee": "cubebox-service", "CostTime": 5000},
            {"InstanceId": "other_0", "Callee": "container-1-probe", "CostTime": 1},
        ]
        text = "garbage\n" + "\n".join(json.dumps(x) for x in lines)
        self.assertEqual(lc.parse_probe_ms(text, "tpl-1"), 310.5)
        self.assertIsNone(lc.parse_probe_ms("{}", "tpl-1"))

    def test_rfc3339_nano(self):
        dt = lc.parse_rfc3339("2026-12-14T03:04:05.123456789Z")
        self.assertEqual(dt, datetime(2026, 12, 14, 3, 4, 5, 123456, tzinfo=timezone.utc))
        self.assertEqual(lc.parse_rfc3339("2026-12-14T03:04:05Z").microsecond, 0)

    def test_overlap(self):
        self.assertEqual(lc.intervals_overlap_ratio((0, 1), (1, 2)), 0.0)
        self.assertEqual(lc.intervals_overlap_ratio((0, 2), (0.5, 1.5)), 1.0)
        start, end = lc.pause_interval({"recorded_at": "2026-01-01T00:00:10Z",
                                        "cubelet_total_ms": 2500})
        self.assertAlmostEqual(end - start, 2.5)

    def test_timeline_starts_build_after_pull(self):
        polls = [(0.0, "PULLING", "RUNNING", 0), (1.0, "PULLING", "RUNNING", 0),
                 (2.0, "UNPACKING", "RUNNING", 0), (5.0, "CREATING_TEMPLATE", "RUNNING", 0),
                 (7.0, "READY", "READY", 0)]
        tl = lc.build_timeline(polls)
        self.assertEqual((tl["image_done"], tl["ready"]), (2.0, 7.0))
        self.assertEqual(lc.phase_durations(tl["first_seen"], tl["ready"]),
                         {"PULLING": 2000.0, "UNPACKING": 3000.0,
                          "CREATING_TEMPLATE": 2000.0, "READY": 0.0})

    def test_parse_nodes_accepts_cli_and_snapshot_shapes(self):
        cli = [{"InstanceID": "9.1.1.2", "IP": "9.1.1.2", "Healthy": True, "SchedulingDisabled": False},
               {"InstanceID": "n-down", "IP": "9.1.1.3", "Healthy": False, "SchedulingDisabled": False},
               {"InstanceID": "n-off", "IP": "9.1.1.4", "Healthy": True, "SchedulingDisabled": True}]
        snap = [{"node_id": "n-1", "host_ip": "9.1.1.1", "healthy": True, "scheduling_disabled": False}]
        self.assertEqual([(n.id, n.ip) for n in lc.parse_nodes(cli + snap)],
                         [("n-1", "9.1.1.1"), ("9.1.1.2", "9.1.1.2")])
        self.assertEqual(lc.parse_nodes({"data": []}), [])

    def test_pick_nodes(self):
        nodes = [lc.Node("a", "1.1.1.1"), lc.Node("b", "2.2.2.2")]
        a, b = lc.pick_nodes(nodes, "", "", {"2.2.2.2"})
        self.assertEqual((a.ip, b.ip), ("2.2.2.2", "1.1.1.1"))
        a, b = lc.pick_nodes(nodes[:1], "a", "", set())
        self.assertIsNone(b)
        with self.assertRaises(ValueError):
            lc.pick_nodes(nodes, "a", "1.1.1.1", set())

    def test_report_marks_small_p95_and_counts_exclusions(self):
        rep = lc.Report("5.x", "t")
        rep.sample("v", ms=1.0)
        bad = rep.sample("v", ms=99.0)
        rep.exclude(bad, "guest_timeout")
        rep.exclude(bad, "later_reason")
        rep.table("T", [("label", "v")], [("ms", "Metric", "ms")])
        md = rep.markdown()
        self.assertIn("| label | Metric | 1/2 | 1.0 ms | 1.0 ms | 1.0 ms* | 1.0 ms | 1.0 ms | guest_timeout: 1 |", md)
        self.assertIn("fewer than 20 samples", md)


class SectionTests(unittest.TestCase):
    def test_template_build_drops_pulls_and_splits_probe(self):
        rep, c = run("5.1")
        self.assertEqual(excluded(rep, "full"), ["image_pull"])
        self.assertEqual(len(ok(rep, "full", "build_ms")), 2)
        self.assertEqual(ok(rep, "full", "probe_ms"), [420.5, 420.5])
        for s in rep.samples:
            if s["ok"]:
                self.assertAlmostEqual(s["build_excl_probe_ms"], s["build_ms"] - 420.5)
        self.assertEqual(c.deleted_templates, ["tpl-1", "tpl-2", "tpl-3"])
        self.assertIn("Probe wait", rep.markdown())

    def test_template_build_reports_artifact_reuse_apart(self):
        rep, _ = run("5.1", FakeCluster(reuse_artifact=True))
        self.assertEqual(len(ok(rep, "reused", "build_ms")), 2)
        self.assertIn("artifact reused", rep.markdown())

    def test_create_from_template_tiers(self):
        rep, c = run("5.2")
        self.assertEqual(len(ok(rep, "c=1", "ready_ms")), 3)
        self.assertEqual(len(ok(rep, "c=4", "ready_ms")), 4)
        self.assertFalse(c.sandboxes)

    def test_snapshot_start_same_and_cross(self):
        rep, c = run("5.3")
        self.assertEqual(len(ok(rep, "same", "ready_ms")), 3)
        self.assertEqual(len(ok(rep, "cross", "api_ms")), 2)
        self.assertEqual(len(ok(rep, "cross", "ready_ms")), 2)
        self.assertFalse(c.snapshots)
        self.assertFalse(c.sandboxes)

    def test_snapshot_cross_needs_shared_backend(self):
        rep, _ = run("5.3", FakeCluster(backend="xfs"))
        self.assertFalse([s for s in rep.samples if s["variant"] == "cross"])
        self.assertIn("CUBE_BENCH_SHARED_TEMPLATE", rep.markdown())

    def test_data_loss_is_excluded(self):
        rep, _ = run("5.5", FakeCluster(lose_data=True))
        self.assertEqual(excluded(rep, "same"), ["data_lost"] * 3)
        self.assertFalse(ok(rep, "same", "api_ms"))

    def test_pause_rounds_and_incremental_ratio(self):
        rep, _ = run("5.4")
        self.assertEqual(len(ok(rep, "r1", "client_ms")), 3)
        r2 = [s for s in rep.samples if s["variant"] == "r2"]
        # PagemapAnon after a restore writes only the pages touched since then.
        self.assertTrue(all(s["ok"] and s["dump_mechanism"] == "PagemapAnon" for s in r2))
        self.assertAlmostEqual(r2[0]["ratio_prev"], 64 / 1024)
        self.assertAlmostEqual(r2[0]["ratio_mem"], 64 / 2048)
        self.assertAlmostEqual(r2[0]["ratio_expected"], 1.0)
        self.assertEqual(ok(rep, "r1", "cubelet_ms"), [1000.0] * 3)
        self.assertEqual(ok(rep, "r2", "memory_clone_ms"), [350.0] * 3)
        self.assertIn("Cubelet memory base clone", rep.markdown())

    def test_full_redump_not_counted_as_incremental(self):
        rep, _ = run("5.4", FakeCluster(always_full=True))
        self.assertEqual(excluded(rep, "r2"), ["full_redump"] * 3)
        self.assertIn("full_redump", rep.markdown())

    def test_pause_setup_failure_destroys_sandbox(self):
        rep, c = run("5.4", FakeCluster(fill_fails=True))
        self.assertEqual(excluded(rep, "r1"), ["setup_failed"] * 3)
        self.assertFalse(c.sandboxes)

    def test_resume_same_and_cross(self):
        rep, c = run("5.5")
        self.assertEqual(len(ok(rep, "same", "ready_ms")), 3)
        self.assertEqual(len(ok(rep, "cross", "ready_ms")), 2)
        self.assertFalse(c.sandboxes)

    def test_destroy_running_and_paused(self):
        rep, _ = run("5.6")
        for v in ("running", "paused"):
            self.assertEqual(len(ok(rep, v, "residue_clear_ms")), 3)

    def test_destroy_residue_excluded(self):
        rep, _ = run("5.6", FakeCluster(leave_residue=True))
        self.assertEqual(excluded(rep, "running"), ["residue"] * 3)

    def test_destroy_residue_read_failure_is_unmeasured(self):
        rep, _ = run("5.6", FakeCluster(residue_read_fails=True))
        self.assertEqual(excluded(rep, "running"), ["residue_unmeasured"] * 3)
        self.assertFalse(ok(rep, "running", "residue_clear_ms"))

    def test_destroy_residue_unchecked_off_node(self):
        rep, _ = run("5.6", env={"CUBE_BENCH_NODE_A": NODE_B})
        self.assertEqual(len(ok(rep, "paused", "gone_ms")), 3)
        self.assertIn("Residue not checked", rep.markdown())

    def test_volume_success_and_rollback(self):
        rep, _ = run("5.7")
        self.assertEqual(len(ok(rep, "attach", "writable_ms")), 3)
        rep, _ = run("5.7", FakeCluster(attach_fails=True))
        self.assertEqual(excluded(rep, "attach"), ["attach_failed"] * 3)
        self.assertFalse(ok(rep, "attach", "writable_ms"))

    def test_autopause_data_and_control(self):
        rep, c = run("5.8")
        self.assertEqual(len(ok(rep, "data", "ready_ms")), 2)
        self.assertEqual(len(ok(rep, "control", "api_ms")), 2)
        self.assertFalse(ok(rep, "data", "api_ms"))
        self.assertFalse(c.sandboxes)

    def test_proxy_overhead(self):
        rep, _ = run("5.9")
        for v in ("proxy-keepalive", "direct-keepalive", "proxy-newconn", "direct-newconn"):
            self.assertEqual(len(ok(rep, v, "cmd_ms")), 5)
        self.assertIn("Proxy overhead (proxy minus direct)", rep.markdown())

    def test_concurrent_write_scaling_verdict(self):
        rep, _ = run("5.10")
        self.assertIn("| 4.00x | >= 1.20x | PASS |", rep.markdown())
        self.assertEqual(excluded(rep, "single"), ["warmup"])
        rep, _ = run("5.10", FakeCluster(write_scales=False))
        self.assertIn("FAIL", rep.markdown())

    def test_concurrent_write_fits_guest_disk(self):
        # 200 MiB free, 4 writers: 70% / 4 = 35 MiB -> 32 MiB files (2 chunks of 16).
        rep, c = run("5.10", FakeCluster(guest_free_kb=200 * 1024))
        self.assertEqual(set(c.write_chunks), {2})
        self.assertIn("File size lowered from 128 to 32 MiB", rep.markdown())
        rep, _ = run("5.10", FakeCluster(guest_free_kb=50 * 1024))
        self.assertIn("too little for 4 writers", rep.markdown())

    def test_concurrent_pause_parallel(self):
        rep, _ = run("5.11")
        self.assertIn("parallel export", rep.markdown())
        self.assertFalse(any("queue_ms" in s for s in rep.samples))
        self.assertEqual(len(ok(rep, "c=3", "pause_ms")), 3)

    def test_concurrent_pause_serial_backend_is_queued(self):
        rep, _ = run("5.11", FakeCluster(serial_pause=True))
        md = rep.markdown()
        self.assertIn("UNSUPPORTED PARALLEL EXPORT", md)
        self.assertIn("not a pause performance regression", md)
        q = ok(rep, "c=3", "queue_ms")
        self.assertEqual(len(q), 3)
        self.assertEqual(q[0], min(q))

    def test_forced_serial_skips_detection(self):
        rep, _ = run("5.11", env={"CUBE_BENCH_PAUSE_PARALLEL": "no"})
        self.assertIn("decided by CUBE_BENCH_PAUSE_PARALLEL", rep.markdown())


class AnonymityTests(unittest.TestCase):
    def test_report_shows_no_addresses(self):
        ip = re.compile(r"\b(\d{1,3}\.){3}\d{1,3}\b")
        for section in lc.SECTIONS:
            rep, _ = run(section)
            self.assertIsNone(ip.search(rep.markdown()), f"{section}:\n{rep.markdown()}")
        self.assertIn("same node (node A)", run("5.3")[0].markdown())


class MainTests(unittest.TestCase):
    def test_main_writes_markdown_and_json(self):
        cluster = FakeCluster()

        def factory():
            return lc.Ctx(FakeCube(cluster), FakeMaster(cluster), FakeAccess(cluster),
                          FakeMaster(cluster).nodes())

        with tempfile.TemporaryDirectory() as d, \
                patch.dict(os.environ, FAST_ENV), patch.object(lc.time, "sleep", lambda s: None), \
                redirect_stdout(io.StringIO()):
            md, raw = os.path.join(d, "o.md"), os.path.join(d, "o.json")
            self.assertEqual(lc.main(["--section", "5.2", "--md", md, "--json", raw], factory), 0)
            self.assertIn("Create from template", Path(md).read_text())
            self.assertEqual(json.loads(Path(raw).read_text())["section"], "5.2")

    def test_main_reports_collector_error(self):
        def factory():
            raise ValueError("no healthy schedulable Cubelet node found via cubeopscli")

        with tempfile.TemporaryDirectory() as d, redirect_stdout(io.StringIO()):
            md = os.path.join(d, "o.md")
            self.assertEqual(lc.main(["--section", "5.1", "--md", md], factory), 1)
            self.assertIn("Section skipped: collector error", Path(md).read_text())


if __name__ == "__main__":
    unittest.main()
