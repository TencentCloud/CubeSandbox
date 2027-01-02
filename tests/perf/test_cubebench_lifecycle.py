"""Offline checks for cubebench_lifecycle: parsers, adapters, security, statistics
and every section driven end to end against an in-memory fake cluster."""

import dataclasses
import enum
import io
import json
import os
import re
import stat
import subprocess
import tempfile
import threading
import unittest
import urllib.error
from contextlib import redirect_stderr, redirect_stdout
from datetime import datetime, timedelta, timezone
from pathlib import Path
from unittest.mock import MagicMock, patch

import cubebench_lifecycle as lc

NODE_A, NODE_B = "10.0.0.1", "10.0.0.2"


class FakeClock:
    """Thread-safe virtual monotonic clock so timeout tests run in milliseconds."""

    def __init__(self, start=1000.0):
        self._now = float(start)
        self._lock = threading.Lock()

    def monotonic(self):
        with self._lock:
            return self._now

    def sleep(self, seconds):
        if seconds and seconds > 0:
            with self._lock:
                self._now += float(seconds)

    def advance(self, seconds):
        with self._lock:
            self._now += float(seconds)


class Handle:
    def __init__(self, sid):
        self.sandbox_id = sid
        self.direct = False
        self.closed = False

    def close(self):
        self.closed = True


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
        self.lifecycle = lifecycle
        self.volumes = set()


class FakeCube:
    """Just enough of the SDK facade for the sections to run their real logic."""

    def __init__(self, cluster, clock=None):
        self.c = cluster
        self.clock = clock

    def _sb(self, h):
        return self.c.sandboxes[h.sandbox_id]

    def create(self, template, node=None, timeout=3600, lifecycle=None):
        if self.c.create_fails:
            raise RuntimeError("no more resource")
        with self.c.lock:
            self.c.seq += 1
            sid = f"sb-{self.c.seq}"
            actual_node = self.c.force_placement or node or NODE_A
            sb = FakeSandbox(sid, actual_node, template, lifecycle)
            snap = self.c.snapshots.get(template)
            if snap:
                sb.files = dict(snap)
            self.c.sandboxes[sid] = sb
            self.c.lifecycles.append(lifecycle)
            if self.c.create_fails_after is not None and self.c.seq > self.c.create_fails_after:
                del self.c.sandboxes[sid]
                raise RuntimeError("create quota exhausted")
        return Handle(sid)

    def connect(self, sandbox_id, node=None):
        with self.c.lock:
            self.c.connect_calls.append((sandbox_id, node))
        sb = self.c.sandboxes[sandbox_id]
        if self.c.resume_connect_fails_round == sb.pauses or self.c.resume_fails:
            raise RuntimeError("HTTP 500 resume failed")
        if self.c.force_resume_node:
            sb.node = self.c.force_resume_node
        elif node:
            sb.node = node
        sb.state = "running"
        sb.autopause = False
        return Handle(sandbox_id)

    @staticmethod
    def sid(h):
        return h.sandbox_id

    def close(self, h):
        h.close()
        with self.c.lock:
            self.c.closed_handles += 1

    def run(self, h, cmd, timeout=30):
        sb = self._sb(h)
        if self.c.guest_timeout:
            return 1, "booting"
        if h.direct and self.c.direct_fails:
            raise RuntimeError(f"connect {self.c.direct_endpoint} refused")
        if cmd == "true":
            if not h.direct and self.c.proxy_cmd_fails_after is not None:
                with self.c.lock:
                    self.c.proxy_true_calls += 1
                    if self.c.proxy_true_calls > self.c.proxy_cmd_fails_after:
                        return 1, "boom"
            if self.clock:
                delay = self.c.direct_delay_ms if h.direct else self.c.proxy_delay_ms
                if delay:
                    self.clock.advance(delay / 1000.0)
            return 0, ""
        if sb.state == "paused":
            if not sb.autopause:
                raise RuntimeError("sandbox paused")
            sb.state = "running"
            sb.autopause = False
        if "dd if=/dev/urandom of=/root/cubebench_fill" in cmd:
            return (1, "No space left on device") if self.c.dd_fails else (0, "")
        m = re.match(r"echo (\w+) > (\S+) && (?:\(sync -f \S+ 2>/dev/null \|\| sync\)|sync) && cat \S+$", cmd)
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
            if self.c.mountpoint_fails:
                return 127, "mountpoint: not found\n"
            return 0, ("mounted\n" if self.c.unclean_rollback else "clean\n")
        if "head -c" in cmd and "df -Pk" in cmd:
            if self.c.stage_fails:
                return 1, "no space in /dev/shm"
            return 0, f"{self.c.guest_free_kb}\n"
        if "cubebench_fw" in cmd:
            if self.c.write_fails:
                return 1, "write io error"
            self.c.write_chunks.append(int(re.search(r'-lt (\d+) \]', cmd).group(1)))
            writers = int(re.search(r"seq 1 (\d+)", cmd).group(1))
            if self.c.write_nonpositive_ns:
                return 0, "oflag=direct 0\n"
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
        if self.c.resume_name_error_round == sb.pauses:
            return "NameError: name '_cb_view' is not defined", ""
        if self.c.resume_timeout_round == sb.pauses:
            raise RuntimeError("kernel unreachable")
        return None, sb.digest + "\n"

    def pause_nowait(self, h):
        sb = self._sb(h)
        if self.c.pause_fails_round and sb.pauses + 1 == self.c.pause_fails_round:
            raise RuntimeError("pause failed")
        if self.c.pause_fails:
            raise RuntimeError("pause RPC failed")
        with self.c.lock:
            self.c.active_pauses += 1
            self.c.max_active_pauses = max(self.c.max_active_pauses, self.c.active_pauses)
        try:
            if self.clock and self.c.pause_delay_ms:
                self.clock.advance(self.c.pause_delay_ms / 1000.0)
            sb.pauses += 1
            sb.state = "paused"
            snap = f"snap-{sb.sid}-{sb.pauses}"
            sb.pause_snapshot_id = snap
            full = sb.pauses == 1 or self.c.always_full
            written = self.c.force_r2_written if (sb.pauses == 2 and self.c.force_r2_written is not None) else (
                (1 << 30) if full else (64 << 20))
            total = self.c.guest_mem_bytes
            with self.c.lock:
                self.c.vmm_lines.append(
                    f"{sb.sid} --- INFO --- PagemapAnon snapshot: total={total} bytes (524288 pages), "
                    f"anon={written} bytes (1 pages), savings=50.0%")
                self.c.vmm_lines.append(
                    f"{sb.sid} --- INFO --- PagemapAnon snapshot saved: {written} anon bytes written to /x")
                if self.c.serial_pause:
                    start = self.c.clock
                    self.c.clock += 1.0
                else:
                    start = 0.0
                    self.c.clock = 1.0
                end = datetime(2026, 1, 1, tzinfo=timezone.utc) + timedelta(seconds=start + 1.0)
                if not self.c.omit_timings:
                    self.c.timings[snap] = {
                        "cubelet_total_ms": self.c.cubelet_total_ms,
                        "vmm_pause_write_sync_ms": self.c.vmm_ms,
                        "memory_clone_ms": 4.0 if sb.pauses == 1 else 350.0,
                        "recorded_at": end.strftime("%Y-%m-%dT%H:%M:%S.%f") + "123Z",
                    }
        finally:
            with self.c.lock:
                self.c.active_pauses -= 1

    def info(self, h):
        if self.c.autopause_info_flaky > 0:
            self.c.autopause_info_flaky -= 1
            raise RuntimeError("transient info error")
        sb = self._sb(h)
        if sb.autopause and not self.c.autopause_never and sb.state == "running" and sb.files.get(lc.MARKER_PATH):
            sb.state = "paused"
        return {"state": sb.state, "backend": self.c.backend,
                "pause_snapshot_id": getattr(sb, "pause_snapshot_id", None),
                "pause_remote_status": self.c.pause_remote_status}

    def kill(self, h):
        if self.c.destroy_fails:
            raise RuntimeError("kill failed")
        with self.c.lock:
            if not self.c.still_listed:
                self.c.sandboxes.pop(h.sandbox_id, None)
            self.c.killed += 1

    def snapshot(self, h):
        sb = self._sb(h)
        with self.c.lock:
            sid = f"snap-{len(self.c.snapshots) + 1}"
            self.c.snapshots[sid] = dict(sb.files)
        return sid

    def snapshot_remote_status(self, snapshot_id):
        return self.c.snapshot_remote_status

    def delete_snapshot(self, snapshot_id):
        with self.c.lock:
            self.c.snapshots.pop(snapshot_id, None)

    def volume_create(self, name, driver=None):
        if self.c.volume_create_fails:
            raise RuntimeError("POST http://10.0.0.5:3000/volumes failed: plugin not configured")
        vol_id = "vol-" + name
        with self.c.lock:
            self.c.volumes.add(vol_id)
        return vol_id

    def attach_volume(self, h, volume_id, path):
        if self.c.attach_fails:
            raise RuntimeError("shim cannot hot-plug")
        self._sb(h).volumes.add(path)

    def volume_destroy(self, volume_id):
        with self.c.lock:
            if self.c.volume_destroy_409_once > 0:
                self.c.volume_destroy_409_once -= 1
                raise RuntimeError("HTTP 409 volume still in use")
            self.c.volumes.discard(volume_id)

    def direct(self, h, host, port):
        d = Handle(h.sandbox_id)
        d.direct = True
        return d

    def reset_connection(self, h):
        with self.c.lock:
            self.c.reset_calls.append(h.direct)


class FakeMaster:
    def __init__(self, cluster):
        self.c = cluster
        self.jobs = {}

    def nodes(self):
        return list(self.c.nodes)

    def sandbox_info(self, sandbox_id, container_port=None, caller_host_ip=None):
        sb = self.c.sandboxes.get(sandbox_id)
        if sb is None:
            return None
        return {"host_ip": sb.node, "exposed_port_endpoint": self.c.direct_endpoint}

    def host_of(self, sandbox_id):
        return (self.sandbox_info(sandbox_id) or {}).get("host_ip")

    def template_info(self, template_id):
        if self.c.template_info_fails:
            raise RuntimeError("cubemastercli --address 10.0.0.5 failed")
        return {"backend": self.c.backend}

    def template_build(self, image, node_ip, nonce):
        n = len(self.jobs) + 1
        downloaded = 123 if (n == 1 and not self.c.tpl_status_failed) else 0
        phases = ["PULLING", "PULLING", "UNPACKING", "BUILDING_EXT4", "CREATING_TEMPLATE",
                  "SNAPSHOTTING", "READY"]
        if self.c.reuse_artifact and n > 1:
            phases = ["PULLING", "DISTRIBUTING", "CREATING_TEMPLATE", "READY"]
        self.jobs[f"job-{n}"] = {"phases": phases, "downloaded": downloaded, "i": 0,
                                 "tid": f"tpl-{n}"}
        return f"job-{n}", f"tpl-{n}"

    def template_job(self, job_id):
        j = self.jobs[job_id]
        if self.c.tpl_status_failed:
            return {"phase": "BUILDING_EXT4", "status": "FAILED", "error_message": "disk full"}
        phase = j["phases"][min(j["i"], len(j["phases"]) - 1)]
        j["i"] += 1
        return {"phase": phase, "status": "READY" if phase == "READY" else "RUNNING",
                "pull_downloaded_bytes": j["downloaded"]}

    def template_delete(self, template_id, force=False):
        if self.c.tpl_delete_fails:
            raise RuntimeError(f"delete {template_id} on 10.0.0.5 failed")
        self.c.deleted_templates.append(template_id)
        if force:
            self.c.forced_deletes.append(template_id)


class FakeAccess:
    def __init__(self, cluster, exec_template="", local_ips=None):
        self.c = cluster
        self.local_ips = set(local_ips) if local_ips is not None else {NODE_A, "127.0.0.1"}
        self.exec_template = exec_template

    def available(self, ip):
        return ip in self.local_ips or bool(self.exec_template)

    def run(self, ip, script, timeout=60):
        if not self.available(ip):
            return None
        if "stat -c %s" in script and "vmm.log" in script and "tail -c" not in script:
            if self.c.vmm_unreadable:
                return None
            text = "\n".join(self.c.vmm_lines) + ("\n" if self.c.vmm_lines else "")
            return f"{len(text)}\n"
        if "vmm.log" in script:
            if self.c.vmm_unreadable:
                return None
            text = "\n".join(self.c.vmm_lines) + ("\n" if self.c.vmm_lines else "")
            m_off = re.search(r"tail -c \+(\d+)", script)
            if m_off:
                text = text[int(m_off.group(1)) - 1:]
            m_sid = re.search(r"grep -F -- (\S+)", script)
            sid = m_sid.group(1).strip("'") if m_sid else ""
            return "\n".join(ln for ln in text.splitlines() if sid in ln) + "\n"
        if script.startswith("[ -d "):
            return None if self.c.timing_dir_missing else ""
        m = re.search(r"cat \S*/(snap-\S+)\.json", script)
        if m:
            t = self.c.timings.get(m.group(1).strip("'"))
            return json.dumps(t) if t else None
        if "Cubelet-stat" in script:
            if self.c.probe_missing:
                return ""
            m = re.search(r"grep -h -F -- (\S+)", script)
            tid = m.group(1).strip("'") if m else ""
            return (json.dumps({"InstanceId": tid + "_0", "Callee": "container-1-probe",
                                "CostTime": 420.5}) + "\n"
                    + json.dumps({"InstanceId": tid + "_0", "Callee": "cubebox-service",
                                  "CostTime": 999}) + "\n")
        if "/run/vc/sbs" in script:
            if self.c.residue_sequence is not None:
                with self.c.lock:
                    val = self.c.residue_sequence.pop(0) if self.c.residue_sequence else self.c.residue_last
                    self.c.residue_last = val
                if val is None:
                    return None
                return "\n".join(val) + ("\n" if val else "")
            if self.c.residue_read_fails:
                return None
            return "dm:sb-x-rootfs\n" if self.c.leave_residue else ""
        return ""


class FakeCluster:
    def __init__(self, **flags):
        self.lock = threading.Lock()
        self.nodes = [lc.Node("node-a", NODE_A), lc.Node("node-b", NODE_B)]
        self.sandboxes = {}
        self.snapshots = {}
        self.volumes = set()
        self.timings = {}
        self.vmm_lines = []
        self.seq = 0
        self.clock = 0.0
        self.killed = 0
        self.closed_handles = 0
        self.deleted_templates = []
        self.forced_deletes = []
        self.reset_calls = []
        self.connect_calls = []
        self.lifecycles = []
        self.active_pauses = 0
        self.max_active_pauses = 0
        self.backend = "cubestor"
        self.lose_data = False
        self.always_full = False
        self.force_r2_written = None
        self.guest_mem_bytes = 2 << 30
        self.cubelet_total_ms = 1000.0
        self.vmm_ms = 600.0
        self.serial_pause = False
        self.omit_timings = False
        self.pause_delay_ms = 0.0
        self.write_scales = True
        self.write_fails = False
        self.write_nonpositive_ns = False
        self.stage_fails = False
        self.attach_fails = False
        self.unclean_rollback = False
        self.mountpoint_fails = False
        self.volume_create_fails = False
        self.volume_destroy_409_once = 0
        self.fill_fails = False
        self.create_fails = False
        self.create_fails_after = None
        self.guest_timeout = False
        self.force_placement = None
        self.force_resume_node = None
        self.pause_fails = False
        self.pause_fails_round = None
        self.resume_fails = False
        self.resume_connect_fails_round = None
        self.resume_name_error_round = None
        self.resume_timeout_round = None
        self.snapshot_remote_status = "ready"
        self.pause_remote_status = "ready"
        self.destroy_fails = False
        self.still_listed = False
        self.dd_fails = False
        self.leave_residue = False
        self.residue_read_fails = False
        self.residue_sequence = None
        self.residue_last = []
        self.reuse_artifact = False
        self.tpl_status_failed = False
        self.tpl_delete_fails = False
        self.template_info_fails = False
        self.probe_missing = False
        self.vmm_unreadable = False
        self.timing_dir_missing = False
        self.autopause_never = False
        self.autopause_info_flaky = 0
        self.direct_endpoint = "192.168.0.9:49983"
        self.direct_fails = False
        self.proxy_cmd_fails_after = None
        self.proxy_true_calls = 0
        self.proxy_delay_ms = 0.0
        self.direct_delay_ms = 0.0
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
    "CUBE_BENCH_OP_TIMEOUT": "2",
    "CUBE_BENCH_PAUSE_TIMING_DIR": "/var/cubebench/pause",
    "CUBE_BENCH_PAUSE_TIERS": "1 3",
    "CUBE_BENCH_AUTOPAUSE_SAMPLES": "2",
    "CUBE_BENCH_PROXY_SAMPLES": "5",
    "CUBE_BENCH_WRITE_ROUNDS": "2",
    "CUBE_BENCH_RESIDUE_GRACE": "2.0",
}


def run(section, cluster=None, env=None, exec_template="", local_ips=None):
    cluster = cluster or FakeCluster()
    clock = FakeClock()
    merged = dict(FAST_ENV)
    if env:
        for k, v in env.items():
            if v is None:
                merged.pop(k, None)
            else:
                merged[k] = v
    with patch.dict(os.environ, merged, clear=False), \
            patch.object(lc.time, "monotonic", clock.monotonic), \
            patch.object(lc.time, "sleep", clock.sleep):
        ctx = lc.Ctx(FakeCube(cluster, clock), FakeMaster(cluster),
                     FakeAccess(cluster, exec_template, local_ips=local_ips),
                     FakeMaster(cluster).nodes())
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
        with self.assertRaises(ValueError):
            lc.parse_rfc3339("not-a-timestamp")

    def test_overlap(self):
        self.assertEqual(lc.intervals_overlap_ratio((0, 1), (1, 2)), 0.0)
        self.assertEqual(lc.intervals_overlap_ratio((0, 2), (0.5, 1.5)), 1.0)
        self.assertEqual(lc.intervals_overlap_ratio((1, 1), (0, 2)), 0.0)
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
        # Immediate READY with no prior phase sets both image_done and ready.
        tl2 = lc.build_timeline([(3.0, "", "READY", 0)])
        self.assertEqual((tl2["image_done"], tl2["ready"]), (3.0, 3.0))

    def test_parse_nodes_accepts_cli_and_snapshot_shapes_and_drops_bad_ips(self):
        cli = [{"InstanceID": "9.1.1.2", "IP": "9.1.1.2", "Healthy": True, "SchedulingDisabled": False},
               {"InstanceID": "n-down", "IP": "9.1.1.3", "Healthy": False, "SchedulingDisabled": False},
               {"InstanceID": "n-off", "IP": "9.1.1.4", "Healthy": True, "SchedulingDisabled": True},
               {"InstanceID": "n-evil", "IP": "10.0.0.1 -o ProxyCommand=id",
                "Healthy": True, "SchedulingDisabled": False}]
        snap = [{"node_id": "n-1", "host_ip": "9.1.1.1", "healthy": True, "scheduling_disabled": False},
                {"node_id": "n-v6", "host_ip": "fd00::1", "healthy": True, "scheduling_disabled": False}]
        self.assertEqual([(n.id, n.ip) for n in lc.parse_nodes(cli + snap)],
                         [("n-1", "9.1.1.1"), ("9.1.1.2", "9.1.1.2"), ("n-v6", "fd00::1")])
        self.assertEqual(lc.parse_nodes({"data": []}), [])

    def test_pick_nodes(self):
        nodes = [lc.Node("a", "1.1.1.1"), lc.Node("b", "2.2.2.2")]
        a, b = lc.pick_nodes(nodes, "", "", {"2.2.2.2"})
        self.assertEqual((a.ip, b.ip), ("2.2.2.2", "1.1.1.1"))
        a, b = lc.pick_nodes(nodes[:1], "a", "", set())
        self.assertIsNone(b)
        with self.assertRaises(ValueError):
            lc.pick_nodes(nodes, "a", "1.1.1.1", set())
        with self.assertRaises(ValueError):
            lc.pick_nodes([], "", "", set())
        with self.assertRaises(ValueError):
            lc.pick_nodes(nodes, "missing", "", set())

    def test_report_marks_small_p95_and_counts_exclusions(self):
        rep = lc.Report("5.1", "t", sample_env="CUBE_BENCH_TPL_SAMPLES")
        rep.sample("v", ms=1.0)
        bad = rep.sample("v", ms=99.0)
        rep.exclude(bad, "guest_timeout")
        rep.exclude(bad, "later_reason")
        rep.table("T", [("label", "v")], [("ms", "Metric", "ms")])
        md = rep.markdown()
        self.assertIn("| label | Metric | 1/2 | 1.0 ms | 1.0 ms | 1.0 ms* | 1.0 ms | 1.0 ms | guest_timeout: 1 |", md)
        self.assertIn("raise CUBE_BENCH_TPL_SAMPLES", md)

    def test_report_preserves_all_failed_variant_and_large_n_drops_star(self):
        rep = lc.Report("5.7", "t")
        for _ in range(3):
            s = rep.sample("attach")
            rep.exclude(s, "attach_failed", "boom")
        rep.table("T", [("attach", "attach")], [("api_ms", "Attach API returned", "ms")])
        md = rep.markdown()
        self.assertIn("| attach | Attach API returned | 0/3 | - | - | - | - | - | attach_failed: 3 |", md)
        self.assertNotIn("no samples", md)

        rep20 = lc.Report("5.2", "t")
        for i in range(20):
            rep20.sample("c=1", api_ms=float(i + 1))
        rep20.table("T", [("c=1", "c=1")], [("api_ms", "API", "ms")])
        self.assertNotIn("fewer than 20", rep20.markdown())

        empty = lc.Report("5.2", "t")
        empty.table("T", [("c=1", "c=1")], [("api_ms", "API", "ms")])
        self.assertIn("| - | no samples | 0/0 |", empty.markdown())

    def test_is_safe_id_and_safe_residue_roots(self):
        self.assertTrue(lc.is_safe_id("sb-123_abc.0"))
        for bad in ("", "../etc/passwd", "/abs/path", "sb*1", "sb?1", "sb[0]", "a b", "x..y"):
            self.assertFalse(lc.is_safe_id(bad), bad)
        self.assertEqual(lc._safe_residue_roots("/data/cubelet relative /var/lib/cube"),
                         ["/data/cubelet", "/var/lib/cube"])


class AdapterTests(unittest.TestCase):
    def test_master_cli_and_template_ops(self):
        m = lc.Master("10.0.0.5", "8089", "10.0.0.6", "3010")
        ok_proc = MagicMock(returncode=0, stdout='{"job":{"job_id":"j1","template_id":"t1"}}', stderr="")
        with patch.object(lc.subprocess, "run", return_value=ok_proc) as mock_run:
            self.assertEqual(m.template_build("img:1", "10.0.0.1", "abc"), ("j1", "t1"))
            cmd = mock_run.call_args[0][0]
            self.assertIn("--node", cmd)
            self.assertIn("CUBEBENCH_NONCE=abc", cmd)

        bad_proc = MagicMock(returncode=1, stdout="out-err", stderr="stderr-err")
        with patch.object(lc.subprocess, "run", return_value=bad_proc):
            with self.assertRaisesRegex(RuntimeError, "stderr-err"):
                m.template_info("t1")

        empty_job = MagicMock(returncode=0, stdout='{"job":{}}', stderr="")
        with patch.object(lc.subprocess, "run", return_value=empty_job):
            with self.assertRaisesRegex(RuntimeError, "returned no job"):
                m.template_build("img:1", "10.0.0.1", "abc")

        with patch.object(lc.subprocess, "run", return_value=MagicMock(returncode=0, stdout="", stderr="")) as mock_run:
            m.template_delete("t1", force=True)
            self.assertIn("--force", mock_run.call_args[0][0])

    def test_master_sandbox_info_and_template_job_http(self):
        m = lc.Master("10.0.0.5", "8089", "10.0.0.6", "3010")
        sess = MagicMock()
        m._session = sess

        # 200 with data
        sess.get.return_value = MagicMock(
            status_code=200,
            json=lambda: {"ret": {"ret_code": 200}, "data": [{"host_ip": "10.0.0.1"}]},
        )
        self.assertEqual(m.sandbox_info("sb-1", container_port=49983, caller_host_ip="10.0.0.2"),
                         {"host_ip": "10.0.0.1"})
        self.assertEqual(sess.get.call_args[1]["headers"]["X-Cube-Caller-Host-IP"], "10.0.0.2")
        self.assertIn("container_port=49983", sess.get.call_args[0][0])

        # 404 and NotFound codes (130404, 130406) -> None
        sess.get.return_value = MagicMock(status_code=404)
        self.assertIsNone(m.sandbox_info("sb-1"))
        for code in (130404, 130406):
            sess.get.return_value = MagicMock(
                status_code=200,
                json=lambda code=code: {"ret": {"ret_code": code, "ret_msg": "not found"}, "data": []},
            )
            self.assertIsNone(m.sandbox_info("sb-1"))

        # Transient DB error (130594) must raise, NOT masquerade as deleted!
        sess.get.return_value = MagicMock(
            status_code=200,
            json=lambda: {"ret": {"ret_code": 130594, "ret_msg": "db unavailable"}, "data": []},
        )
        with self.assertRaisesRegex(RuntimeError, "130594"):
            m.sandbox_info("sb-1")

        # template_job HTTP route
        sess.get.return_value = MagicMock(
            status_code=200,
            json=lambda: {"ret": {"ret_code": 200}, "job": {"phase": "READY", "status": "READY"}},
        )
        self.assertEqual(m.template_job("j1")["status"], "READY")
        self.assertIn("/cube/template/from-image", sess.get.call_args[0][0])

        # Fallback to urllib when requests is unavailable
        m2 = lc.Master("10.0.0.5", "8089", "10.0.0.6", "3010")
        m2._session = False
        err404 = urllib.error.HTTPError("http://x", 404, "Not Found", {}, None)
        with patch.object(lc.urllib.request, "urlopen", side_effect=err404):
            self.assertIsNone(m2.sandbox_info("sb-1"))

    def test_node_access_security_and_timeouts(self):
        acc = lc.NodeAccess('ssh -o "BatchMode yes" root@{host}', {"10.0.0.1"})
        self.assertTrue(acc.available("10.0.0.1"))
        self.assertTrue(acc.available("10.0.0.2"))
        self.assertFalse(acc.available(""))
        self.assertFalse(acc.available("10.0.0.2 -o ProxyCommand=id"))

        # Local run omits SSH prefix
        with patch.object(lc.subprocess, "run", return_value=MagicMock(returncode=0, stdout="ok\n")) as mock_run:
            self.assertEqual(acc.run("10.0.0.1", "echo ok"), "ok\n")
            self.assertEqual(mock_run.call_args[0][0], ["bash", "-s"])

        # Remote run splits template safely before substituting {host}
        with patch.object(lc.subprocess, "run", return_value=MagicMock(returncode=0, stdout="ok\n")) as mock_run:
            self.assertEqual(acc.run("10.0.0.2", "echo ok"), "ok\n")
            self.assertEqual(mock_run.call_args[0][0],
                             ["ssh", "-o", "BatchMode yes", "root@10.0.0.2", "bash", "-s"])

        # Injection attempt is rejected before subprocess.run
        with patch.object(lc.subprocess, "run") as mock_run:
            self.assertIsNone(acc.run("10.0.0.2 -o ProxyCommand=id", "echo ok"))
            mock_run.assert_not_called()

        # TimeoutExpired and OSError return None instead of crashing
        with patch.object(lc.subprocess, "run", side_effect=subprocess.TimeoutExpired("ssh", 1)):
            self.assertIsNone(acc.run("10.0.0.2", "sleep 99"))
        with patch.object(lc.subprocess, "run", side_effect=FileNotFoundError("no ssh")):
            self.assertIsNone(acc.run("10.0.0.2", "echo hi"))

    def test_cube_adapter_and_reset_connection(self):
        class FakeState(enum.Enum):
            PAUSED = "PAUSED"

        @dataclasses.dataclass
        class FakeCfg:
            request_timeout: float = 30.0
            proxy_node_ip: str = None
            proxy_port: int = 80

        class FakeSdkSandbox:
            def __init__(self, data, config=None):
                self._data = data
                self._config = config
                self._client = MagicMock()
                self.rebuilt = 0

            def _build_data_client(self):
                self.rebuilt += 1
                return MagicMock()

            def get_info(self):
                return MagicMock(state=FakeState.PAUSED, backend="cubestor",
                                 pause_snapshot_id="snap-1", pause_remote_status=None)

            def run_code(self, code, timeout=600):
                return MagicMock(error=MagicMock(name="ValueError", value="bad"),
                                 logs=MagicMock(stdout=["out"]))

        fake_sdk = MagicMock()
        fake_sdk.Config = FakeCfg
        fake_sdk.Sandbox = FakeSdkSandbox
        with patch.dict("sys.modules", {"cubesandbox": fake_sdk}):
            cube = lc.Cube(op_timeout=180.0)
            self.assertEqual(cube.config.request_timeout, 180.0)
            sb = FakeSdkSandbox({"sandbox_id": "sb-1"}, config=FakeCfg())
            self.assertEqual(cube.info(sb), {
                "state": "paused", "backend": "cubestor",
                "pause_snapshot_id": "snap-1", "pause_remote_status": "",
            })
            direct = cube.direct(sb, "192.168.0.9", "49983")
            self.assertEqual((direct._config.proxy_node_ip, direct._config.proxy_port),
                             ("192.168.0.9", 49983))
            old_client = sb._client
            cube.reset_connection(sb)
            old_client.close.assert_called_once()
            self.assertEqual(sb.rebuilt, 1)
            self.assertIsNot(sb._client, old_client)


class PrimitiveTests(unittest.TestCase):
    def test_create_ready_kills_on_guest_timeout(self):
        c = FakeCluster(guest_timeout=True)
        clock = FakeClock()
        with patch.dict(os.environ, FAST_ENV), \
                patch.object(lc.time, "monotonic", clock.monotonic), \
                patch.object(lc.time, "sleep", clock.sleep):
            ctx = lc.Ctx(FakeCube(c, clock), FakeMaster(c), FakeAccess(c), FakeMaster(c).nodes())
            with self.assertRaises(lc.GuestTimeout):
                lc.create_ready(ctx, "tpl-main", ctx.node_a)
        self.assertFalse(c.sandboxes)
        self.assertEqual(c.killed, 1)

    def test_wait_guest_deadline_excludes_api_ms(self):
        c = FakeCluster()
        clock = FakeClock()
        with patch.dict(os.environ, FAST_ENV), \
                patch.object(lc.time, "monotonic", clock.monotonic), \
                patch.object(lc.time, "sleep", clock.sleep):
            ctx = lc.Ctx(FakeCube(c, clock), FakeMaster(c), FakeAccess(c), FakeMaster(c).nodes())
            h = ctx.cube.create("tpl-main")
            t0 = clock.monotonic()
            # Simulate a 5s create() call that already exceeded ready_timeout=1s.
            clock.advance(5.0)
            elapsed = lc.wait_guest(ctx, h, t0)
            self.assertGreaterEqual(elapsed, 5000.0)

    def test_delete_snapshot_quiet_retries_409_and_stops_on_404(self):
        c = FakeCluster()
        clock = FakeClock()
        calls = []

        def flaky_delete(sid):
            calls.append(sid)
            if len(calls) == 1:
                raise RuntimeError("HTTP 409 snapshot publish in progress")

        with patch.dict(os.environ, FAST_ENV), \
                patch.object(lc.time, "monotonic", clock.monotonic), \
                patch.object(lc.time, "sleep", clock.sleep):
            cube = FakeCube(c, clock)
            cube.delete_snapshot = flaky_delete
            ctx = lc.Ctx(cube, FakeMaster(c), FakeAccess(c), FakeMaster(c).nodes())
            lc.delete_snapshot_quiet(ctx, "snap-1")
            self.assertEqual(len(calls), 2)

            perm_calls = []
            cube.delete_snapshot = lambda sid: (perm_calls.append(sid), (_ for _ in ()).throw(RuntimeError("HTTP 404 not found")))
            lc.delete_snapshot_quiet(ctx, "snap-2")
            self.assertEqual(len(perm_calls), 1)

    def test_pause_timing_and_residue_reject_unsafe_ids_and_quote_roots(self):
        c = FakeCluster()
        acc = MagicMock()
        acc.available.return_value = True
        acc.local_ips = {NODE_A}
        acc.run.return_value = ""
        with patch.dict(os.environ, dict(FAST_ENV, CUBE_BENCH_RESIDUE_ROOTS="/data/cubelet '/tmp/x;id'")):
            ctx = lc.Ctx(FakeCube(c), FakeMaster(c), acc, FakeMaster(c).nodes())
            self.assertIsNone(lc.pause_timing(ctx, "../../etc/passwd", NODE_A))
            self.assertIsNone(lc.residue(ctx, "../evil", NODE_A))
            self.assertIsNone(lc.residue(ctx, "sb-*", NODE_A))
            acc.run.assert_not_called()

            self.assertEqual(lc.residue(ctx, "sb-1", NODE_A), [])
            script = acc.run.call_args[0][1]
            self.assertIn("'/tmp/x;id'", script)

    def test_invalid_pause_parallel_raises(self):
        with self.assertRaises(ValueError):
            run("5.11", env={"CUBE_BENCH_PAUSE_PARALLEL": "true"})

    def test_ctx_pin_nodes_and_shared_template_override(self):
        c = FakeCluster(backend="xfs", nodes=[lc.Node("node-a", NODE_A)])
        with patch.dict(os.environ, dict(FAST_ENV, CUBE_BENCH_SHARED_TEMPLATE="tpl-shared")):
            ctx = lc.Ctx(FakeCube(c), FakeMaster(c), FakeAccess(c), c.nodes)
            self.assertFalse(ctx.pin_nodes)
            self.assertEqual(ctx.shared_template(), ("tpl-shared", None))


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
        self.assertFalse(c.forced_deletes)
        self.assertIn("Probe wait", rep.markdown())

    def test_template_build_reports_artifact_reuse_apart(self):
        rep, _ = run("5.1", FakeCluster(reuse_artifact=True))
        self.assertEqual(len(ok(rep, "reused", "build_ms")), 2)
        self.assertIn("artifact reused", rep.markdown())

    def test_template_build_skip_failure_force_delete_and_missing_probe(self):
        rep, _ = run("5.1", env={"CUBE_TEMPLATE_IMAGE": ""})
        self.assertIn("CUBE_TEMPLATE_IMAGE is not set", rep.markdown())

        rep, c = run("5.1", FakeCluster(tpl_status_failed=True))
        self.assertEqual(excluded(rep, "full"), ["build_failed"] * 4)
        self.assertEqual(len(c.forced_deletes), 4)
        self.assertIn("build_failed: 4", rep.markdown())

        rep, _ = run("5.1", FakeCluster(probe_missing=True))
        self.assertIn("Probe wait not measured", rep.markdown())

    def test_create_from_template_tiers_and_failures(self):
        rep, c = run("5.2")
        self.assertEqual(len(ok(rep, "c=1", "ready_ms")), 3)
        self.assertEqual(len(ok(rep, "c=4", "ready_ms")), 4)
        self.assertFalse(c.sandboxes)

        rep1, _ = run("5.2", env={"CUBE_BENCH_TARGET_CONCURRENCY": "1"})
        self.assertEqual([s["variant"] for s in rep1.samples], ["c=1"] * 3)

        rep_fail, c_fail = run("5.2", FakeCluster(create_fails_after=1))
        self.assertEqual(excluded(rep_fail, "c=1"), ["create_failed"] * 3)
        self.assertIn("create_failed: 3", rep_fail.markdown())
        self.assertFalse(c_fail.sandboxes)

    def test_snapshot_start_same_and_cross(self):
        rep, c = run("5.3")
        self.assertEqual(len(ok(rep, "same", "ready_ms")), 3)
        self.assertEqual(len(ok(rep, "cross", "api_ms")), 2)
        self.assertEqual(len(ok(rep, "cross", "ready_ms")), 2)
        self.assertFalse(c.snapshots)
        self.assertFalse(c.sandboxes)

    def test_snapshot_cross_needs_shared_backend_and_wrong_node(self):
        rep, _ = run("5.3", FakeCluster(backend="xfs"))
        self.assertFalse([s for s in rep.samples if s["variant"] == "cross"])
        self.assertIn("CUBE_BENCH_SHARED_TEMPLATE", rep.markdown())

        # Wrong placement on cross-node must be reported as not_cross_node (not dead code).
        rep, c = run("5.3", FakeCluster(force_placement=NODE_A))
        self.assertEqual(excluded(rep, "cross"), ["not_cross_node"] * 2)
        self.assertFalse(c.snapshots)
        self.assertFalse(c.sandboxes)

        # Remote publish failure cleans up the created snapshot.
        rep, c = run("5.3", FakeCluster(snapshot_remote_status="failed"))
        self.assertEqual(excluded(rep, "cross"), ["setup_failed"] * 2)
        self.assertFalse(c.snapshots)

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

    def test_pause_zero_ms_timings_preserved(self):
        rep, _ = run("5.4", FakeCluster(cubelet_total_ms=0.0, vmm_ms=0.0))
        self.assertEqual(ok(rep, "r1", "cubelet_ms"), [0.0] * 3)
        self.assertEqual(ok(rep, "r1", "vmm_ms"), [0.0] * 3)

    def test_full_redump_not_counted_as_incremental(self):
        rep, _ = run("5.4", FakeCluster(always_full=True))
        self.assertEqual(excluded(rep, "r2"), ["full_redump"] * 3)
        self.assertIn("full_redump", rep.markdown())

    def test_pause_failure_modes(self):
        rep, c = run("5.4", FakeCluster(fill_fails=True))
        self.assertEqual(excluded(rep, "r1"), ["setup_failed"] * 3)
        self.assertFalse(c.sandboxes)

        # Round-1 connect() failure must exclude r1 as resume_failed too!
        rep, c = run("5.4", FakeCluster(resume_connect_fails_round=1))
        self.assertEqual(excluded(rep, "r1"), ["resume_failed"] * 3)
        self.assertEqual(excluded(rep, "r2"), ["setup_failed"] * 3)
        self.assertFalse(c.sandboxes)

        # NameError after round-1 resume means guest memory is gone -> data_lost.
        rep, _ = run("5.4", FakeCluster(resume_name_error_round=1))
        self.assertEqual(excluded(rep, "r1"), ["data_lost"] * 3)
        self.assertEqual(excluded(rep, "r2"), ["setup_failed"] * 3)

        # GuestTimeout after round-2 resume -> guest_timeout (distinct from data_lost).
        rep, _ = run("5.4", FakeCluster(resume_timeout_round=2))
        self.assertEqual(len(ok(rep, "r1", "client_ms")), 3)
        self.assertEqual(excluded(rep, "r2"), ["guest_timeout"] * 3)

        # Unreadable VMM log and missing timing dir produce explanatory notes.
        rep, _ = run("5.4", FakeCluster(vmm_unreadable=True, timing_dir_missing=True))
        self.assertIn("Bytes written not measured", rep.markdown())
        self.assertIn("Cubelet stage times not measured", rep.markdown())

    def test_resume_same_and_cross_and_errors(self):
        rep, c = run("5.5")
        self.assertEqual(len(ok(rep, "same", "ready_ms")), 3)
        self.assertEqual(len(ok(rep, "cross", "ready_ms")), 2)
        self.assertFalse(c.sandboxes)

        rep, _ = run("5.5", FakeCluster(resume_fails=True))
        self.assertEqual(excluded(rep, "same"), ["resume_failed"] * 3)

        rep, _ = run("5.5", FakeCluster(force_resume_node=NODE_A))
        self.assertEqual(excluded(rep, "cross"), ["wrong_node"] * 2)

    def test_destroy_running_and_paused(self):
        rep, _ = run("5.6")
        for v in ("running", "paused"):
            self.assertEqual(len(ok(rep, v, "residue_clear_ms")), 3)

    def test_destroy_residue_and_recovery_and_failures(self):
        rep, _ = run("5.6", FakeCluster(leave_residue=True))
        self.assertEqual(excluded(rep, "running"), ["residue"] * 3)

        rep, _ = run("5.6", FakeCluster(residue_read_fails=True))
        self.assertEqual(excluded(rep, "running"), ["residue_unmeasured"] * 3)
        self.assertFalse(ok(rep, "running", "residue_clear_ms"))

        # A transient None read followed by real residue must classify as "residue", not unmeasured.
        rep, _ = run("5.6", FakeCluster(residue_sequence=[None, ["dm:sb-1-rootfs"]]))
        self.assertEqual(excluded(rep, "running"), ["residue"] * 3)

        rep, _ = run("5.6", env={"CUBE_BENCH_NODE_A": NODE_B})
        self.assertEqual(len(ok(rep, "paused", "gone_ms")), 3)
        self.assertIn("Residue not checked", rep.markdown())

        rep, _ = run("5.6", FakeCluster(dd_fails=True))
        self.assertEqual(excluded(rep, "running"), ["setup_failed"] * 3)

        rep, _ = run("5.6", FakeCluster(destroy_fails=True))
        self.assertEqual(excluded(rep, "running"), ["destroy_failed"] * 3)

        rep, _ = run("5.6", FakeCluster(still_listed=True))
        self.assertEqual(excluded(rep, "running"), ["still_listed"] * 3)

    def test_volume_success_and_rollback(self):
        rep, c = run("5.7", FakeCluster(volume_destroy_409_once=1))
        self.assertEqual(len(ok(rep, "attach", "writable_ms")), 3)
        self.assertFalse(c.volumes)

        rep, c = run("5.7", FakeCluster(attach_fails=True))
        self.assertEqual(excluded(rep, "attach"), ["attach_failed"] * 3)
        self.assertFalse(ok(rep, "attach", "writable_ms"))
        self.assertTrue(all(s["rollback_clean"] is True for s in rep.samples))
        self.assertIn("attach_failed: 3", rep.markdown())
        self.assertFalse(c.volumes)

        rep, _ = run("5.7", FakeCluster(attach_fails=True, unclean_rollback=True))
        self.assertTrue(all(s["rollback_clean"] is False for s in rep.samples))
        self.assertIn("3 rollback(s) left it mounted", rep.markdown())

        rep, _ = run("5.7", FakeCluster(attach_fails=True, mountpoint_fails=True))
        self.assertTrue(all(s["rollback_clean"] is None for s in rep.samples))

        rep, _ = run("5.7", FakeCluster(volume_create_fails=True))
        self.assertIn("Section skipped:", rep.markdown())

    def test_autopause_data_and_control(self):
        rep, c = run("5.8", FakeCluster(autopause_info_flaky=2))
        self.assertEqual(len(ok(rep, "data", "ready_ms")), 2)
        self.assertEqual(len(ok(rep, "control", "api_ms")), 2)
        self.assertFalse(ok(rep, "data", "api_ms"))
        self.assertFalse(c.sandboxes)
        self.assertTrue(all(lc_spec == {"on_timeout": "pause", "auto_resume": True}
                            for lc_spec in c.lifecycles))
        self.assertEqual(len(c.connect_calls), 2)
        self.assertTrue(all(node == NODE_A for _, node in c.connect_calls))
        # Data-plane wake-ups reset potentially stale connections before timing.
        self.assertEqual(len(c.reset_calls), 2)

        rep_never, _ = run("5.8", FakeCluster(autopause_never=True))
        self.assertEqual(excluded(rep_never, "data"), ["not_auto_paused"] * 2)
        self.assertEqual(excluded(rep_never, "control"), ["not_auto_paused"] * 2)

    def test_proxy_overhead(self):
        rep, c = run("5.9", FakeCluster(proxy_delay_ms=10.0, direct_delay_ms=2.0))
        for v in ("proxy-keepalive", "direct-keepalive", "proxy-newconn", "direct-newconn"):
            self.assertEqual(len(ok(rep, v, "cmd_ms")), 5)
        self.assertIn("Proxy overhead (proxy minus direct)", rep.markdown())
        self.assertIn("| keep-alive | 8.0 ms | 8.0 ms | 8.0 ms |", rep.markdown())
        self.assertIn("| new connection | 8.0 ms | 8.0 ms | 8.0 ms |", rep.markdown())
        # 10 warmup pairs + 5 measured pairs = 30 resets in newconn, 0 in keepalive.
        self.assertEqual(len(c.reset_calls), 30)
        self.assertFalse(c.sandboxes)

        rep_no_ep, c_no_ep = run("5.9", FakeCluster(direct_endpoint=""))
        self.assertIn("no direct endpoint", rep_no_ep.markdown())
        self.assertFalse(c_no_ep.sandboxes)

        rep_unreach, c_unreach = run("5.9", FakeCluster(direct_fails=True))
        self.assertIn("Section skipped:", rep_unreach.markdown())
        self.assertFalse(c_unreach.sandboxes)

        # 1 create_ready probe + 10 warmup calls = 11 before measured keepalive samples.
        rep_cmd, _ = run("5.9", FakeCluster(proxy_cmd_fails_after=11))
        self.assertEqual(excluded(rep_cmd, "proxy-keepalive"), ["command_failed"] * 5)

    def test_concurrent_write_scaling_verdict(self):
        rep, _ = run("5.10")
        self.assertIn("| 4.00x | >= 1.20x | PASS |", rep.markdown())
        self.assertEqual(excluded(rep, "single"), ["warmup"])
        rep, _ = run("5.10", FakeCluster(write_scales=False))
        self.assertIn("FAIL", rep.markdown())

    def test_concurrent_write_fits_guest_disk_and_errors(self):
        # 200 MiB free, 4 writers: 70% / 4 = 35 MiB -> 32 MiB files (2 chunks of 16).
        rep, c = run("5.10", FakeCluster(guest_free_kb=200 * 1024))
        self.assertEqual(set(c.write_chunks), {2})
        self.assertIn("File size lowered from 128 to 32 MiB", rep.markdown())
        rep, _ = run("5.10", FakeCluster(guest_free_kb=50 * 1024))
        self.assertIn("too little for 4 writers", rep.markdown())
        rep, _ = run("5.10", FakeCluster(stage_fails=True))
        self.assertIn("cannot stage", rep.markdown())
        rep, _ = run("5.10", FakeCluster(write_nonpositive_ns=True))
        self.assertEqual(excluded(rep, "single"), ["write_failed"] * 3)

    def test_concurrent_pause_parallel_and_wall_time_fallback(self):
        rep, _ = run("5.11")
        self.assertIn("parallel export", rep.markdown())
        self.assertFalse(any("queue_ms" in s for s in rep.samples))
        self.assertEqual(len(ok(rep, "c=3", "pause_ms")), 3)

        # Without Cubelet timings, falls back to client wall time.
        rep_wt, _ = run("5.11", FakeCluster(omit_timings=True, pause_delay_ms=100.0))
        self.assertIn("client wall time", rep_wt.markdown())

    def test_concurrent_pause_serial_backend_is_queued(self):
        rep, c = run("5.11", FakeCluster(serial_pause=True, pause_delay_ms=100.0))
        md = rep.markdown()
        self.assertIn("UNSUPPORTED PARALLEL EXPORT", md)
        self.assertIn("not a pause performance regression", md)
        q = ok(rep, "c=3", "queue_ms")
        self.assertEqual(len(q), 3)
        self.assertAlmostEqual(q[0], 0.0)
        self.assertGreater(q[1], q[0])
        self.assertGreater(q[2], q[1])
        for s in rep.samples:
            if s["variant"] == "c=3" and s["ok"]:
                self.assertGreaterEqual(s["total_ms"], s["queue_ms"] + s["pause_ms"] - 1e-6)
        self.assertFalse(c.sandboxes)

    def test_forced_serial_and_setup_failure_cleanup(self):
        rep, _ = run("5.11", env={"CUBE_BENCH_PAUSE_PARALLEL": "no"})
        self.assertIn("decided by CUBE_BENCH_PAUSE_PARALLEL", rep.markdown())

        rep, c = run("5.11", FakeCluster(create_fails_after=1), env={"CUBE_BENCH_PAUSE_PARALLEL": "yes"})
        self.assertIn("setup_failed", excluded(rep, "c=3"))
        self.assertFalse(c.sandboxes)


class AnonymityTests(unittest.TestCase):
    IPV4_RE = re.compile(r"\b(?:\d{1,3}\.){3}\d{1,3}\b")
    IPV6_RE = re.compile(r"\bfd00:[0-9a-f:]+\b", re.IGNORECASE)

    def _assert_clean_markdown(self, md, forbidden, context):
        self.assertIsNone(self.IPV4_RE.search(md), f"{context} leaked IPv4:\n{md}")
        self.assertIsNone(self.IPV6_RE.search(md), f"{context} leaked IPv6:\n{md}")
        for tok in forbidden:
            self.assertNotIn(tok, md, f"{context} leaked {tok!r}:\n{md}")

    def test_report_shows_no_addresses_or_hostnames_and_json_retains_metadata(self):
        nodes = [lc.Node("gz-gpu-01.internal", "10.9.8.7"),
                 lc.Node("gz-gpu-02.internal", "10.9.8.8")]
        endpoint = "192.168.0.9:49983"
        forbidden = ["gz-gpu-01.internal", "gz-gpu-02.internal", "10.9.8.7", "10.9.8.8",
                     "192.168.0.9", endpoint]
        for section in lc.SECTIONS:
            rep, _ = run(section, FakeCluster(nodes=nodes, direct_endpoint=endpoint),
                         local_ips={"10.9.8.7", "127.0.0.1"})
            self._assert_clean_markdown(rep.markdown(), forbidden, section)
            raw = rep.to_json()
            self.assertEqual(raw["metadata"]["nodes"]["node_a"],
                             {"id": "gz-gpu-01.internal", "ip": "10.9.8.7"})
            self.assertEqual(raw["metadata"]["nodes"]["node_b"],
                             {"id": "gz-gpu-02.internal", "ip": "10.9.8.8"})
            self.assertTrue(all("node_ip" in s for s in raw["samples"]), section)
        rep53, _ = run("5.3", FakeCluster(nodes=nodes), local_ips={"10.9.8.7", "127.0.0.1"})
        self.assertIn("same node (node A)", rep53.markdown())
        rep59, _ = run("5.9", FakeCluster(nodes=nodes, direct_endpoint=endpoint),
                       local_ips={"10.9.8.7", "127.0.0.1"})
        self.assertEqual(rep59.to_json()["metadata"]["direct_endpoint"], endpoint)
        self.assertEqual(rep59.to_json()["samples"][0]["endpoint"], endpoint)

    def test_ipv6_and_custom_endpoint_anonymized(self):
        nodes = [lc.Node("v6-node-a.corp", "fd00:1::10"),
                 lc.Node("v6-node-b.corp", "fd00:1::11")]
        endpoint = "direct.corp.local:49983"
        forbidden = ["v6-node-a.corp", "v6-node-b.corp", "fd00:1::10", "fd00:1::11",
                     "direct.corp.local", endpoint]
        for section in ("5.2", "5.3", "5.5", "5.9"):
            rep, _ = run(section, FakeCluster(nodes=nodes, direct_endpoint=endpoint),
                         local_ips={"fd00:1::10", "127.0.0.1"})
            self._assert_clean_markdown(rep.markdown(), forbidden, section)

    def test_error_skip_note_and_custom_path_paths_anonymized(self):
        nodes = [lc.Node("gz-gpu-01.internal", "10.9.8.7"),
                 lc.Node("gz-gpu-02.internal", "10.9.8.8")]
        custom_env = {
            "CUBE_BENCH_CUBELET_LOG_DIR": "/secret/cubelet/logs",
            "VMM_LOG": "/secret/vmm/vmm.log",
            "CUBE_BENCH_RESIDUE_ROOTS": "/secret/cubelet/data",
        }
        forbidden = ["gz-gpu-01.internal", "gz-gpu-02.internal", "10.9.8.7", "10.9.8.8",
                     "192.168.0.9", "10.0.0.5", "/secret/cubelet/logs",
                     "/secret/vmm/vmm.log", "/secret/cubelet/data"]

        # 5.9 unreachable direct guest port (exception contains endpoint IP:port)
        rep, _ = run("5.9", FakeCluster(nodes=nodes, direct_fails=True),
                     local_ips={"10.9.8.7", "127.0.0.1"})
        self._assert_clean_markdown(rep.markdown(), forbidden, "5.9 direct_fails")
        self.assertIn("192.168.0.9:49983", rep.to_json()["skipped_detail"])

        # 5.7 volume_create failure (exception contains CubeAPI URL/IP)
        rep, _ = run("5.7", FakeCluster(nodes=nodes, volume_create_fails=True),
                     local_ips={"10.9.8.7", "127.0.0.1"})
        self._assert_clean_markdown(rep.markdown(), forbidden, "5.7 volume_create_fails")
        self.assertIn("10.0.0.5", rep.to_json()["skipped_detail"])

        # 5.1 template_delete failure + unreadable probe log with custom dir
        with redirect_stderr(io.StringIO()):
            rep, _ = run("5.1", FakeCluster(nodes=nodes, tpl_delete_fails=True, probe_missing=True),
                         env=custom_env, local_ips={"10.9.8.7", "127.0.0.1"})
        self._assert_clean_markdown(rep.markdown(), forbidden, "5.1 delete+probe")

        # 5.3 template_info failure (exception contains cubemastercli IP)
        with redirect_stderr(io.StringIO()):
            rep, _ = run("5.3", FakeCluster(nodes=nodes, template_info_fails=True),
                         local_ips={"10.9.8.7", "127.0.0.1"})
        self._assert_clean_markdown(rep.markdown(), forbidden, "5.3 template_info_fails")

        # 5.4 unreadable custom VMM_LOG
        rep, _ = run("5.4", FakeCluster(nodes=nodes, vmm_unreadable=True),
                     env=custom_env, local_ips={"10.9.8.7", "127.0.0.1"})
        self._assert_clean_markdown(rep.markdown(), forbidden, "5.4 vmm_unreadable")

        # 5.6 custom residue roots and off-node note
        rep, _ = run("5.6", FakeCluster(nodes=nodes),
                     env=custom_env, local_ips={"10.9.8.7", "127.0.0.1"})
        self._assert_clean_markdown(rep.markdown(), forbidden, "5.6 custom roots")
        rep, _ = run("5.6", FakeCluster(nodes=nodes),
                     env=dict(custom_env, CUBE_BENCH_NODE_A="10.9.8.8"),
                     local_ips={"10.9.8.7", "127.0.0.1"})
        self._assert_clean_markdown(rep.markdown(), forbidden, "5.6 off-node")

        # main() uncaught collector error containing IP/URL must stay out of markdown
        with tempfile.TemporaryDirectory() as d, \
                redirect_stdout(io.StringIO()), redirect_stderr(io.StringIO()):
            md, raw = os.path.join(d, "o.md"), os.path.join(d, "o.json")
            rc = lc.main(["--section", "5.1", "--md", md, "--json", raw],
                         lambda: (_ for _ in ()).throw(RuntimeError("connect http://10.9.8.7:8089 failed")))
            self.assertEqual(rc, 1)
            self._assert_clean_markdown(Path(md).read_text(), forbidden, "main collector error")
            self.assertIn("10.9.8.7:8089", json.loads(Path(raw).read_text())["skipped_detail"])

    def test_third_local_node_and_single_node_cluster_labels(self):
        nodes3 = [lc.Node("n1", "10.0.0.1"), lc.Node("n2", "10.0.0.2"), lc.Node("n3", "10.0.0.3")]
        rep, _ = run("5.9", FakeCluster(nodes=nodes3),
                     env={"CUBE_BENCH_NODE_A": "10.0.0.1", "CUBE_BENCH_NODE_B": "10.0.0.2"},
                     local_ips={"10.0.0.3", "127.0.0.1"})
        self.assertIn("Guest command latency on the local Cubelet node", rep.markdown())
        self._assert_clean_markdown(rep.markdown(), ["n1", "n2", "n3", "10.0.0.3"], "5.9 3rd node")

        single = [lc.Node("only-node", "10.0.0.1")]
        for section in ("5.3", "5.5"):
            rep, _ = run(section, FakeCluster(nodes=single), local_ips={"10.0.0.1", "127.0.0.1"})
            self.assertIn("no node B (single-node cluster)", rep.markdown())
            self._assert_clean_markdown(rep.markdown(), ["only-node", "10.0.0.1"], f"{section} single")


class MainTests(unittest.TestCase):
    def test_main_writes_markdown_and_private_json(self):
        cluster = FakeCluster()
        clock = FakeClock()

        def factory():
            return lc.Ctx(FakeCube(cluster, clock), FakeMaster(cluster), FakeAccess(cluster),
                          FakeMaster(cluster).nodes())

        with tempfile.TemporaryDirectory() as d, \
                patch.dict(os.environ, FAST_ENV), \
                patch.object(lc.time, "monotonic", clock.monotonic), \
                patch.object(lc.time, "sleep", clock.sleep), \
                redirect_stdout(io.StringIO()), redirect_stderr(io.StringIO()):
            md, raw = os.path.join(d, "o.md"), os.path.join(d, "o.json")
            self.assertEqual(lc.main(["--section", "5.2", "--md", md, "--json", raw], factory), 0)
            self.assertIn("Create from template", Path(md).read_text())
            self.assertEqual(json.loads(Path(raw).read_text())["section"], "5.2")
            self.assertEqual(stat.S_IMODE(os.stat(raw).st_mode), 0o600)

    def test_main_reports_collector_error_and_logs_exclusions(self):
        def factory():
            raise ValueError("no healthy schedulable Cubelet node found via cubeopscli")

        err_buf = io.StringIO()
        with tempfile.TemporaryDirectory() as d, \
                redirect_stdout(io.StringIO()), redirect_stderr(err_buf):
            md, raw = os.path.join(d, "o.md"), os.path.join(d, "o.json")
            self.assertEqual(lc.main(["--section", "5.1", "--md", md, "--json", raw], factory), 1)
            self.assertIn("Section skipped: collector error", Path(md).read_text())
            self.assertIn("ValueError", err_buf.getvalue())
            self.assertIn("no healthy schedulable", json.loads(Path(raw).read_text())["skipped_detail"])

        cluster = FakeCluster(create_fails_after=1)
        clock = FakeClock()
        err_buf2 = io.StringIO()
        with tempfile.TemporaryDirectory() as d, \
                patch.dict(os.environ, FAST_ENV), \
                patch.object(lc.time, "monotonic", clock.monotonic), \
                patch.object(lc.time, "sleep", clock.sleep), \
                redirect_stdout(io.StringIO()), redirect_stderr(err_buf2):
            md = os.path.join(d, "o.md")
            lc.main(["--section", "5.2", "--md", md],
                    lambda: lc.Ctx(FakeCube(cluster, clock), FakeMaster(cluster),
                                   FakeAccess(cluster), FakeMaster(cluster).nodes()))
            self.assertIn("create quota exhausted", err_buf2.getvalue())


if __name__ == "__main__":
    unittest.main()
