#!/usr/bin/env python3
# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
"""Offline unit tests for the cold cross-node resume read benchmark."""

import importlib.util
import io
import json
import os
import shutil
import subprocess
import sys
import tempfile
import threading
import time
import types
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path
from unittest.mock import patch

_spec = importlib.util.spec_from_file_location(
    "bench_cross_node_resume", Path(__file__).with_name("bench_cross_node_resume.py")
)
bench = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(bench)
# Keep these offline unit tests independent of optional SDK dependencies.
bench.Sandbox = types.SimpleNamespace()


class FakeResponse:
    def __init__(self, text: str):
        self.text = text

    def __enter__(self):
        return self

    def __exit__(self, *args):
        return False

    def read(self, _size=-1) -> bytes:
        return self.text.encode()


class FakeCommands:
    def __init__(self, handler):
        self._handler = handler
        self.seen: list[tuple[str, float | None]] = []

    def run(self, cmd: str, timeout: float | None = None):
        self.seen.append((cmd, timeout))
        return self._handler(cmd, timeout)


class FakeSandbox:
    def __init__(self, sandbox_id: str, events: list, commands=None, kill_exc=None):
        self.sandbox_id = sandbox_id
        self._events = events
        self.commands = commands
        self._kill_exc = kill_exc
        self.killed = False

    def pause(self, timeout=900, interval=0.1):
        self._events.append(("pause", self.sandbox_id, timeout, interval))

    def wait_pause_remote_ready(self, timeout=1800, interval=0.25):
        self._events.append(("wait_remote", self.sandbox_id, timeout, interval))

    def kill(self):
        self._events.append(("kill", self.sandbox_id))
        if self._kill_exc is not None:
            raise self._kill_exc
        self.killed = True


class CrossNodeResumeBenchTests(unittest.TestCase):
    def test_nodes_from_env_and_resolve_node(self):
        with patch.dict(os.environ, {"CUBE_NODES": "c1=10.0.0.1, c2=10.0.0.2 c3=10.0.0.3"}):
            nodes = bench.nodes_from_env()
        self.assertEqual(nodes, {"c1": "10.0.0.1", "c2": "10.0.0.2", "c3": "10.0.0.3"})
        self.assertEqual(bench.resolve_node("c2", nodes), ("c2", "10.0.0.2"))
        self.assertEqual(bench.resolve_node("10.0.0.3", nodes), ("c3", "10.0.0.3"))
        with self.assertRaises(ValueError):
            bench.resolve_node("missing", nodes)

        for bad in ("broken", "c1=", "=10.0.0.1"):
            with patch.dict(os.environ, {"CUBE_NODES": bad}), self.assertRaises(ValueError):
                bench.nodes_from_env()

    def test_public_url_strips_secrets_and_preserves_ipv6(self):
        self.assertEqual(
            bench.public_url("https://user:secret@storage.example.test:8443/obj?X-Amz-Signature=abc#frag"),
            "https://storage.example.test:8443/obj",
        )
        self.assertEqual(
            bench.public_url("http://[2001:db8::1]:19092/metrics?token=xyz"),
            "http://[2001:db8::1]:19092/metrics",
        )

    def test_metric_value_parses_labeled_series_and_rejects_non_http(self):
        body = """# HELP cubestor_backend_read_bytes_total bytes
# TYPE cubestor_backend_read_bytes_total counter
cubestor_backend_read_bytes_total 100
cubestor_backend_read_bytes_total{worker="0",note="a} b"} 50.4 1700000000
cubestor_backend_read_bytes_total{worker="1"} 49.6
cubestor_backend_read_bytes_total{bad="nan"} NaN
cubestor_backend_read_bytes_total_extra 9999
"""
        clock = iter([1_000_000, 2_000_000])
        with (
            patch.object(bench.urllib.request, "urlopen", return_value=FakeResponse(body)),
            patch.object(bench.time, "monotonic_ns", side_effect=lambda: next(clock)),
        ):
            val, start_ns, end_ns = bench.metric_value("http://10.0.0.2:19092/metrics")
        self.assertEqual(val, 200)
        self.assertEqual((start_ns, end_ns), (1_000_000, 2_000_000))

        with (
            patch.object(bench.urllib.request, "urlopen") as mock_open,
            self.assertRaises(ValueError),
        ):
            bench.metric_value("file:///etc/passwd")
        mock_open.assert_not_called()

        with (
            patch.object(bench.urllib.request, "urlopen", return_value=FakeResponse("# empty\n")),
            self.assertRaises(RuntimeError) as ctx,
        ):
            bench.metric_value("http://user:pw@10.0.0.2:19092/metrics?sig=secret")
        self.assertNotIn("secret", str(ctx.exception))
        self.assertNotIn("pw", str(ctx.exception))

        oversized = "x" * (bench.MAX_METRICS_BYTES + 1)
        with (
            patch.object(bench.urllib.request, "urlopen", return_value=FakeResponse(oversized)),
            self.assertRaisesRegex(RuntimeError, "exceeds 8 MiB"),
        ):
            bench.metric_value("http://user:pw@10.0.0.2:19092/metrics?sig=secret")

    def test_target_only_records_before_isolate_uses_node_id_and_restores_on_failure(self):
        node_table = (
            "NODE_ID  NODE_IP   INSTANCE_TYPE  MACHINE_TYPE  ZONE  CPU_TYPE  HEALTHY  SCHEDULING_DISABLED  HOST_STATUS\n"
            "node-1   10.0.0.1  cubebox        -             z1    x86       true     false                online\n"
            "node-2   10.0.0.2  cubebox        -             z1    x86       true     false                online\n"
            "node-3   10.0.0.3  cubebox        -             z1    x86       true     true                 online\n"
        )
        calls: list[list[str]] = []

        def fake_control(argv: list[str]) -> str:
            calls.append(argv)
            if argv[-2:] == ["node", "list"]:
                return node_table
            if argv[-2:] == ["isolate", "node-1"]:
                raise RuntimeError("timed out after server isolated node")
            return "ok"

        nodes = {"c1": "10.0.0.1", "c2": "10.0.0.2", "c3": "10.0.0.3"}
        with (
            patch.object(bench, "control", side_effect=fake_control),
            patch.object(bench.time, "sleep", return_value=None),
            self.assertRaises(RuntimeError),
            bench.target_only("10.0.0.2", nodes, True),
        ):
            pass
        # Even though isolate failed on node-1, node-1 was recorded first and unisolated in finally.
        self.assertEqual(calls[1][-2:], ["isolate", "node-1"])
        self.assertEqual(calls[2][-2:], ["unisolate", "node-1"])

    def test_target_only_preserves_primary_failure_when_restore_fails(self):
        node_table = (
            "NODE_ID NODE_IP TYPE MT ZONE CPU HEALTHY SCHEDULING_DISABLED STATUS\n"
            "node-1 10.0.0.1 cubebox - z x86 true false online\n"
            "node-2 10.0.0.2 cubebox - z x86 true false online\n"
        )

        def fake_control(argv):
            if argv[-2:] == ["node", "list"]:
                return node_table
            if argv[-2:] == ["unisolate", "node-1"]:
                raise RuntimeError("restore failed")
            return "ok"

        stderr = io.StringIO()
        with (
            patch.object(bench, "control", side_effect=fake_control),
            patch.object(bench, "isolated_ips", side_effect=[{"10.0.0.1"}, set()]),
            patch("sys.stderr", stderr),
            self.assertRaisesRegex(RuntimeError, "benchmark failed"),
            bench.target_only(
                "10.0.0.2", {"c1": "10.0.0.1", "c2": "10.0.0.2"}, True
            ),
        ):
            raise RuntimeError("benchmark failed")
        self.assertIn("failed to restore node isolation", stderr.getvalue())

    def test_target_only_isolation_and_restore_convergence_timeouts(self):
        node_table = (
            "NODE_ID NODE_IP TYPE MT ZONE CPU HEALTHY SCHEDULING_DISABLED STATUS\n"
            "node-1 10.0.0.1 cubebox - z x86 true false online\n"
            "node-2 10.0.0.2 cubebox - z x86 true false online\n"
        )
        calls: list[list[str]] = []

        def fake_control(argv):
            calls.append(argv)
            if argv[-2:] == ["node", "list"]:
                return node_table
            return "ok"

        clock = [0.0]

        def sleep(seconds):
            clock[0] += seconds

        # Isolation never converges -> raises and still restores node-1.
        with (
            patch.object(bench, "control", side_effect=fake_control),
            patch.object(bench, "isolated_ips", return_value=set()),
            patch.object(bench.time, "monotonic", side_effect=lambda: clock[0]),
            patch.object(bench.time, "sleep", side_effect=sleep),
            self.assertRaisesRegex(RuntimeError, "node isolation did not converge"),
            bench.target_only("10.0.0.2", {"c1": "10.0.0.1", "c2": "10.0.0.2"}, True),
        ):
            pass
        self.assertIn(["unisolate", "node-1"], [c[-2:] for c in calls])

        # Restore never converges -> raises when primary body succeeded.
        clock[0] = 0.0
        with (
            patch.object(bench, "control", side_effect=fake_control),
            patch.object(bench, "isolated_ips", return_value={"10.0.0.1"}),
            patch.object(bench.time, "monotonic", side_effect=lambda: clock[0]),
            patch.object(bench.time, "sleep", side_effect=sleep),
            self.assertRaisesRegex(RuntimeError, "restored isolation did not converge"),
            bench.target_only(
                "10.0.0.2", {"c1": "10.0.0.1", "c2": "10.0.0.2"}, True
            ),
        ):
            pass

        # Target node absent from cubeopscli node list must fail before isolating anything.
        with (
            patch.object(bench, "control", return_value=node_table),
            self.assertRaisesRegex(ValueError, "absent from cubeopscli node list"),
            bench.target_only("10.0.0.9", {"c1": "10.0.0.1", "c9": "10.0.0.9"}, True),
        ):
            pass

    def test_target_only_rejects_disallowed_already_isolated_and_unlisted_active_nodes(self):
        nodes = {"c1": "10.0.0.1", "c2": "10.0.0.2"}
        with self.assertRaises(ValueError), bench.target_only("10.0.0.2", nodes, False):
            pass

        isolated_target = (
            "NODE_ID NODE_IP TYPE MT ZONE CPU HEALTHY SCHEDULING_DISABLED STATUS\n"
            "10.0.0.1 10.0.0.1 cubebox - z x86 true false online\n"
            "10.0.0.2 10.0.0.2 cubebox - z x86 true true online\n"
        )
        with (
            patch.object(bench, "control", return_value=isolated_target),
            self.assertRaises(ValueError) as ctx,
            bench.target_only("10.0.0.2", nodes, True),
        ):
            pass
        self.assertIn("already isolated", str(ctx.exception))

        unlisted = (
            "NODE_ID NODE_IP TYPE MT ZONE CPU HEALTHY SCHEDULING_DISABLED STATUS\n"
            "10.0.0.1 10.0.0.1 cubebox - z x86 true false online\n"
            "10.0.0.2 10.0.0.2 cubebox - z x86 true false online\n"
            "10.0.0.9 10.0.0.9 cubebox - z x86 true false online\n"
        )
        with (
            patch.object(bench, "control", return_value=unlisted),
            self.assertRaises(ValueError) as ctx2,
            bench.target_only("10.0.0.2", nodes, True),
        ):
            pass
        self.assertIn("10.0.0.9", str(ctx2.exception))

    def test_target_probes_strips_credentials_and_hides_stderr_on_error(self):
        ok_proc = types.SimpleNamespace(
            returncode=0,
            stdout=json.dumps(
                {"bytes": 67108864, "seconds": 0.5, "mib_s": 128.0, "rtt_samples_ms": [1.2, 0.8, 1.0]}
            ),
            stderr="",
        )
        seen = {}

        def fake_run(argv, **kwargs):
            seen["argv"] = argv
            seen["input"] = kwargs.get("input", "")
            return ok_proc

        with patch.object(bench.subprocess, "run", side_effect=fake_run):
            result = bench.target_probes(
                ["ssh", "-o", "BatchMode=yes", "--", "root@10.0.0.2"],
                "https://user:pass@storage.example.test/bucket/obj?X-Amz-Signature=TOPSECRET",
                64 * bench.MIB,
                3,
            )
        self.assertEqual(result["storage"]["url"], "https://storage.example.test/bucket/obj")
        self.assertEqual(result["rtt"]["median_ms"], 1.0)
        self.assertEqual(result["executed_via"], "ssh")
        self.assertEqual(seen["argv"][-2:], ["python3", "-"])
        self.assertIn("json.loads(", seen["input"])
        self.assertIn('got!=cfg["limit"]', seen["input"])

        fail_proc = types.SimpleNamespace(
            returncode=255,
            stdout="",
            stderr="fatal: https://storage.example.test/obj?X-Amz-Signature=LEAKME",
        )
        with (
            patch.object(bench.subprocess, "run", return_value=fail_proc),
            self.assertRaises(RuntimeError) as ctx,
        ):
            bench.target_probes(
                ["ssh", "--", "root@10.0.0.2"],
                "https://storage.example.test/obj?X-Amz-Signature=LEAKME",
                bench.MIB,
                1,
            )
        self.assertNotIn("LEAKME", str(ctx.exception))
        self.assertIn("exit 255", str(ctx.exception))

    def test_target_probes_rejects_short_storage_read(self):
        payload = b"x" * 16

        class Handler(BaseHTTPRequestHandler):
            def do_GET(self):
                self.send_response(200)
                self.send_header("Content-Length", str(len(payload)))
                self.end_headers()
                self.wfile.write(payload)

            def log_message(self, format, *args):
                return

        server = HTTPServer(("127.0.0.1", 0), Handler)
        port = server.server_address[1]
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            url = f"http://127.0.0.1:{port}/obj"
            local_exec = [sys.executable, "-c", "import sys; exec(sys.stdin.read())"]
            # Execute the generated probe locally by stubbing ssh_argv with python3 -c exec.
            # target_probes appends ["python3", "-"], so intercept subprocess.run to run python3 - locally.
            real_run = subprocess.run

            def run_locally(_argv, **kwargs):
                return real_run([sys.executable, "-"], **kwargs)

            with (
                patch.object(bench.subprocess, "run", side_effect=run_locally),
                self.assertRaisesRegex(RuntimeError, "exit 1"),
            ):
                bench.target_probes(local_exec, url, len(payload) + 1, 1)

            with patch.object(bench.subprocess, "run", side_effect=run_locally):
                ok = bench.target_probes(local_exec, url, len(payload), 1)
            self.assertEqual(ok["storage"]["bytes"], len(payload))
        finally:
            server.shutdown()
            server.server_close()

    def test_validate_args_exact_block_alignment_and_rejects_invalid_inputs(self):
        base = [
            "--template", "tpl-1",
            "--source", "c1",
            "--target", "c2",
            "--details", "/tmp/out.json",
            "--metrics-url", "http://10.0.0.2:19092/metrics",
            "--storage-url", "https://storage.example.test/probe",
            "--target-ssh", "root@10.0.0.2",
            "--allow-node-isolation",
        ]
        p = bench.parser()
        a = p.parse_args(["--mode", "multi", "--resource", "disk", "--concurrency", "4", *base])
        dataset_mib, read_bytes, read_mib, style = bench.validate_args(p, a)
        self.assertEqual((dataset_mib, read_bytes, read_mib, style), (512, 128 * bench.MIB, 128.0, "sequential"))

        # Range disk 5%: 512 MiB / 256 KiB = 2048 blocks; round(2048 * 0.05) = 102 blocks.
        a = p.parse_args(["--mode", "range", "--resource", "disk", "--access-percent", "5", *base])
        dataset_mib, read_bytes, read_mib, style = bench.validate_args(p, a)
        self.assertEqual(dataset_mib, 512)
        self.assertEqual(read_bytes, 102 * bench.DISK_IO_BYTES)
        self.assertEqual(read_bytes % bench.DISK_IO_BYTES, 0)
        self.assertEqual(style, "random")

        # Range memory 5%: 1024 MiB / 4 KiB = 262144 pages; round(262144 * 0.05) = 13107 pages.
        a = p.parse_args(["--mode", "range", "--resource", "memory", "--access-percent", "5", *base])
        dataset_mib, read_bytes, read_mib, style = bench.validate_args(p, a)
        self.assertEqual(dataset_mib, 1024)
        self.assertEqual(read_bytes, 13107 * bench.PAGE_BYTES)
        self.assertEqual(read_bytes % bench.PAGE_BYTES, 0)

        for bad_extra in (
            ["--mode", "multi", "--resource", "disk", "--concurrency", "3", *base],
            ["--mode", "multi", "--resource", "disk", "--concurrency", "1", "--access-percent", "10", *base],
            ["--mode", "range", "--resource", "disk", "--concurrency", "2", "--access-percent", "10", *base],
            ["--mode", "range", "--resource", "disk", "--access-percent", "15", *base],
            ["--mode", "multi", "--resource", "disk", "--concurrency", "1", "--remote-ready-timeout", "0", *base],
            ["--mode", "multi", "--resource", "disk", "--concurrency", "1", "--remote-ready-timeout", "nan", *base],
            ["--mode", "multi", "--resource", "disk", "--concurrency", "1", "--seed", "-1", *base],
            ["--mode", "multi", "--resource", "disk", "--concurrency", "2", "--seed", str(bench.MAX_UINT64), *base],
            ["--mode", "multi", "--resource", "disk", "--concurrency", "1", "--metrics-url", "file:///etc/passwd", *base[0:-6], "--storage-url", "https://s/p", "--target-ssh", "root@10.0.0.2", "--allow-node-isolation"],
        ):
            with patch("sys.stderr", io.StringIO()), self.assertRaises(SystemExit) as ctx:
                p2 = bench.parser()
                a2 = p2.parse_args(bad_extra)
                bench.validate_args(p2, a2)
            self.assertEqual(ctx.exception.code, 2)

        # --storage-url defaults to CUBE_BENCH_STORAGE_URL when omitted from argv.
        no_storage_flag = [x for x in base if x not in ("--storage-url", "https://storage.example.test/probe")]
        with patch.dict(os.environ, {"CUBE_BENCH_STORAGE_URL": "https://env.example.test/probe"}):
            p_env = bench.parser()
            a_env = p_env.parse_args(["--mode", "multi", "--resource", "disk", "--concurrency", "1", *no_storage_flag])
            bench.validate_args(p_env, a_env)
            self.assertEqual(a_env.storage_url, "https://env.example.test/probe")

    def test_run_same_node_requires_opt_in_and_accepts_aliases_with_it(self):
        common = [
            "--mode", "multi", "--resource", "disk", "--concurrency", "1",
            "--template", "tpl-1", "--source", "c1", "--target", "local-alias",
            "--details", "/tmp/unused.json",
            "--metrics-url", "http://10.0.0.1:19092/metrics",
            "--storage-url", "https://storage.example.test/obj",
            "--target-ssh", "root@10.0.0.1", "--allow-node-isolation",
        ]
        env = {
            "CUBE_NODES": "c1=10.0.0.1,local-alias=10.0.0.1,c2=10.0.0.2",
            "CUBE_API_URL": "http://127.0.0.1:3000",
        }
        p = bench.parser()
        a = p.parse_args(common)
        values = bench.validate_args(p, a)
        with patch.dict(os.environ, env), self.assertRaisesRegex(ValueError, "allow-same-node"):
            bench.run(a, *values)

        # Reverse mismatch: --allow-same-node with different nodes must fail.
        cross_with_same = [
            "--mode", "multi", "--resource", "disk", "--concurrency", "1",
            "--template", "tpl-1", "--source", "c1", "--target", "c2",
            "--details", "/tmp/unused.json",
            "--metrics-url", "http://10.0.0.2:19092/metrics",
            "--storage-url", "https://storage.example.test/obj",
            "--target-ssh", "root@10.0.0.2", "--allow-node-isolation",
            "--allow-same-node",
        ]
        a = p.parse_args(cross_with_same)
        values = bench.validate_args(p, a)
        with patch.dict(os.environ, env), self.assertRaisesRegex(ValueError, "same node"):
            bench.run(a, *values)

        # With the explicit opt-in, equality validation passes and the normal
        # workflow advances to the same target-node probes used cross-node.
        a = p.parse_args([*common, "--allow-same-node"])
        values = bench.validate_args(p, a)
        with (
            patch.dict(os.environ, env),
            patch.object(bench, "target_probes", side_effect=RuntimeError("probe reached")),
            self.assertRaisesRegex(RuntimeError, "probe reached"),
        ):
            bench.run(a, *values)

    def test_run_end_to_end_multi_mode_and_cleanup(self):
        events: list = []
        created: list[FakeSandbox] = []
        connected: list[FakeSandbox] = []
        lock = threading.Lock()
        create_kwargs_seen: list[dict] = []

        def cmd_handler(cmd: str, timeout):
            if " client " in cmd:
                return types.SimpleNamespace(exit_code=0, stdout="OK 123456789\n", stderr="")
            return types.SimpleNamespace(exit_code=0, stdout="", stderr="")

        def fake_create(template, **kwargs):
            with lock:
                idx = len(created)
                create_kwargs_seen.append(kwargs)
                sb = FakeSandbox(f"sb-{idx}", events, commands=FakeCommands(cmd_handler))
                created.append(sb)
                events.append(("create", sb.sandbox_id, kwargs["distribution_scope"]))
                return sb

        def fake_connect(sandbox_id, **kwargs):
            with lock:
                sb = FakeSandbox(sandbox_id, events, commands=FakeCommands(cmd_handler))
                connected.append(sb)
                events.append(("connect", sandbox_id, kwargs["distribution_scope"]))
                return sb

        node_table = (
            "NODE_ID NODE_IP TYPE MT ZONE CPU HEALTHY SCHEDULING_DISABLED STATUS\n"
            "c1-id 10.0.0.1 cubebox - z x86 true false online\n"
            "c2-id 10.0.0.2 cubebox - z x86 true false online\n"
        )
        control_calls: list[list[str]] = []

        def fake_control(argv: list[str]) -> str:
            control_calls.append(argv)
            if argv[-2:] == ["node", "list"]:
                return node_table
            return "ok"

        probe_result = {
            "storage": {"url": "https://storage.example.test/obj", "bytes": 64 * bench.MIB, "seconds": 0.5, "mib_s": 128.0},
            "rtt": {"host": "storage.example.test", "port": 443, "samples_ms": [1.0, 2.0], "median_ms": 1.5},
            "executed_via": "ssh",
        }

        cases = [
            ("cross-node", "c2", "10.0.0.2", "c1-id", []),
            ("same-node", "c1", "10.0.0.1", "c2-id", ["--allow-same-node"]),
        ]
        for placement, target_name, target_ip, isolated_id, extra_flags in cases:
            with self.subTest(placement=placement):
                events.clear()
                created.clear()
                connected.clear()
                create_kwargs_seen.clear()
                control_calls.clear()
                metric_samples = iter([
                    (10_000, 100_000_000, 101_000_000),
                    (10_000 + 256 * bench.MIB, 200_000_000, 202_000_000),
                ])

                p = bench.parser()
                a = p.parse_args([
                    "--mode", "multi",
                    "--resource", "memory",
                    "--concurrency", "2",
                    "--template", "tpl-1",
                    "--source", "c1",
                    "--target", target_name,
                    "--details", "/tmp/unused.json",
                    "--metrics-url", f"http://{target_ip}:19092/metrics",
                    "--storage-url", "https://storage.example.test/obj?sig=secret",
                    "--target-ssh", f"root@{target_ip}",
                    "--allow-node-isolation",
                    *extra_flags,
                ])
                dataset_mib, read_bytes, read_mib, style = bench.validate_args(p, a)

                with (
                    patch.dict(os.environ, {"CUBE_NODES": "c1=10.0.0.1,c2=10.0.0.2", "CUBE_API_URL": "http://127.0.0.1:3000"}),
                    patch.object(bench.Sandbox, "create", side_effect=fake_create, create=True),
                    patch.object(bench.Sandbox, "connect", side_effect=fake_connect, create=True),
                    patch.object(bench, "control", side_effect=fake_control),
                    patch.object(
                        bench,
                        "isolated_ips",
                        side_effect=[
                            {"10.0.0.1" if target_ip == "10.0.0.2" else "10.0.0.2"},
                            set(),
                        ],
                    ),
                    patch.object(bench, "metric_value", side_effect=lambda _, samples=metric_samples: next(samples)),
                    patch.object(bench, "target_probes", return_value=probe_result),
                    patch.object(bench.time, "sleep", return_value=None),
                    patch("sys.stderr", io.StringIO()),
                ):
                    details = bench.run(a, dataset_mib, read_bytes, read_mib, style)

                # Default create does not force cpu_count/memory_mb/rootfs_size overrides.
                for kw in create_kwargs_seen:
                    self.assertEqual(kw["distribution_scope"], ["10.0.0.1"])
                    self.assertGreaterEqual(kw["timeout"], 4200)
                    self.assertNotIn("cpu_count", kw)
                    self.assertNotIn("memory_mb", kw)
                    self.assertNotIn("rootfs_size", kw)

                # Non-target peer was isolated/restored and resume stayed on target_ip.
                self.assertTrue(all(event[2] == [target_ip] for event in events if event[0] == "connect"))
                self.assertEqual([c[-2:] for c in control_calls], [["node", "list"], ["isolate", isolated_id], ["unisolate", isolated_id]])
                self.assertEqual(details["placement"], placement)
                self.assertEqual(details["source"]["ip"], "10.0.0.1")
                self.assertEqual(details["target"]["ip"], target_ip)
                self.assertEqual(details["cubestor_metric"]["delta_bytes"], 256 * bench.MIB)
                self.assertEqual(len(details["sandboxes"]), 2)
                self.assertTrue(all(r["checksum"] == 123456789 for r in details["sandboxes"]))
                self.assertTrue(all(sb.killed for sb in connected))

                row = bench.aggregate_row(details)
                self.assertEqual(len(row), 13)
                self.assertEqual(row[:6], [2, "multi", "memory", 25, 512, 128])
                formatted = " ".join(bench.numeric(v) for v in row)
                self.assertTrue(formatted.startswith("2 multi memory 25 512 128 "))

    def test_run_rejects_counter_reset_and_still_cleans_up(self):
        events: list = []
        created: list[FakeSandbox] = []

        def cmd_handler(cmd: str, timeout):
            if " client " in cmd:
                return types.SimpleNamespace(exit_code=0, stdout="OK 42\n", stderr="")
            return types.SimpleNamespace(exit_code=0, stdout="", stderr="")

        def fake_create(template, **kwargs):
            sb = FakeSandbox("sb-0", events, commands=FakeCommands(cmd_handler))
            created.append(sb)
            return sb

        def fake_connect(sandbox_id, **kwargs):
            return created[0]

        node_table = (
            "NODE_ID NODE_IP TYPE MT ZONE CPU HEALTHY SCHEDULING_DISABLED STATUS\n"
            "10.0.0.1 10.0.0.1 cubebox - z x86 true false online\n"
            "10.0.0.2 10.0.0.2 cubebox - z x86 true false online\n"
        )
        metric_samples = iter([(5000, 10, 20), (1000, 30, 40)])
        probe_result = {
            "storage": {"url": "https://s/o", "bytes": 1024, "seconds": 0.1, "mib_s": 1.0},
            "rtt": {"host": "s", "port": 443, "samples_ms": [1.0], "median_ms": 1.0},
            "executed_via": "ssh",
        }
        p = bench.parser()
        a = p.parse_args([
            "--mode", "multi", "--resource", "disk", "--concurrency", "1",
            "--template", "tpl-1", "--source", "c1", "--target", "c2",
            "--details", "/tmp/unused.json",
            "--metrics-url", "http://10.0.0.2:19092/metrics",
            "--storage-url", "https://s/o",
            "--target-ssh", "root@10.0.0.2",
            "--allow-node-isolation",
        ])
        dataset_mib, read_bytes, read_mib, style = bench.validate_args(p, a)

        with (
            patch.dict(os.environ, {"CUBE_NODES": "c1=10.0.0.1,c2=10.0.0.2", "CUBE_API_URL": "http://127.0.0.1:3000"}),
            patch.object(bench.Sandbox, "create", side_effect=fake_create, create=True),
            patch.object(bench.Sandbox, "connect", side_effect=fake_connect, create=True),
            patch.object(bench, "control", side_effect=lambda argv: node_table if argv[-2:] == ["node", "list"] else "ok"),
            patch.object(bench, "isolated_ips", side_effect=[{"10.0.0.1"}, set()]),
            patch.object(bench, "metric_value", side_effect=lambda _: next(metric_samples)),
            patch.object(bench, "target_probes", return_value=probe_result),
            patch.object(bench.time, "sleep", return_value=None),
            patch("sys.stderr", io.StringIO()),
            self.assertRaises(RuntimeError) as ctx,
        ):
            bench.run(a, dataset_mib, read_bytes, read_mib, style)
        self.assertIn("decreased", str(ctx.exception))
        self.assertTrue(created[0].killed)

    def test_run_cleanup_failure_invalidates_tier(self):
        events = []
        created = []

        def cmd_handler(cmd: str, timeout):
            if " client " in cmd:
                return types.SimpleNamespace(exit_code=0, stdout="OK 42\n", stderr="")
            return types.SimpleNamespace(exit_code=0, stdout="", stderr="")

        def fake_create(template, **kwargs):
            sb = FakeSandbox(
                "sb-0", events, commands=FakeCommands(cmd_handler),
                kill_exc=RuntimeError("kill failed"),
            )
            created.append(sb)
            return sb

        node_table = (
            "NODE_ID NODE_IP TYPE MT ZONE CPU HEALTHY SCHEDULING_DISABLED STATUS\n"
            "c1-id 10.0.0.1 cubebox - z x86 true false online\n"
            "c2-id 10.0.0.2 cubebox - z x86 true false online\n"
        )
        probe_result = {
            "storage": {"url": "https://s/o", "bytes": 1024, "seconds": 0.1, "mib_s": 1.0},
            "rtt": {"host": "s", "port": 443, "samples_ms": [1.0], "median_ms": 1.0},
            "executed_via": "ssh",
        }
        p = bench.parser()
        a = p.parse_args([
            "--mode", "multi", "--resource", "disk", "--concurrency", "1",
            "--template", "tpl-1", "--source", "c1", "--target", "c2",
            "--details", "/tmp/unused.json", "--metrics-url", "http://10.0.0.2:19092/metrics",
            "--storage-url", "https://s/o", "--target-ssh", "root@10.0.0.2",
            "--allow-node-isolation",
        ])
        values = bench.validate_args(p, a)
        with (
            patch.dict(os.environ, {"CUBE_NODES": "c1=10.0.0.1,c2=10.0.0.2", "CUBE_API_URL": "http://127.0.0.1:3000"}),
            patch.object(bench.Sandbox, "create", side_effect=fake_create, create=True),
            patch.object(bench.Sandbox, "connect", side_effect=lambda sandbox_id, **kwargs: created[0], create=True),
            patch.object(bench, "control", side_effect=lambda argv: node_table if argv[-2:] == ["node", "list"] else "ok"),
            patch.object(bench, "isolated_ips", side_effect=[{"10.0.0.1"}, set()]),
            patch.object(bench, "metric_value", side_effect=[(10, 1, 2), (20, 3, 4)]),
            patch.object(bench, "target_probes", return_value=probe_result),
            patch.object(bench.time, "sleep", return_value=None),
            patch("sys.stderr", io.StringIO()),
            self.assertRaisesRegex(RuntimeError, "cleanup failed"),
        ):
            bench.run(a, *values)

        # Primary failures must not be masked if cleanup also fails.
        stderr = io.StringIO()
        with (
            patch.dict(os.environ, {"CUBE_NODES": "c1=10.0.0.1,c2=10.0.0.2", "CUBE_API_URL": "http://127.0.0.1:3000"}),
            patch.object(bench.Sandbox, "create", side_effect=fake_create, create=True),
            patch.object(bench.Sandbox, "connect", side_effect=lambda sandbox_id, **kwargs: created[-1], create=True),
            patch.object(bench, "control", side_effect=lambda argv: node_table if argv[-2:] == ["node", "list"] else "ok"),
            patch.object(bench, "isolated_ips", side_effect=[{"10.0.0.1"}, set()]),
            patch.object(bench, "metric_value", side_effect=[(20, 1, 2), (10, 3, 4)]),
            patch.object(bench, "target_probes", return_value=probe_result),
            patch.object(bench.time, "sleep", return_value=None),
            patch("sys.stderr", stderr),
            self.assertRaisesRegex(RuntimeError, "decreased"),
        ):
            bench.run(a, *values)
        self.assertIn("WARN: cleanup failed: sb-0: kill failed", stderr.getvalue())

    def test_main_saves_details_atomically_and_prints_row(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            out_path = Path(tmpdir) / "nested" / "tier.json"
            fake_details = {
                "mode": "range",
                "resource": "disk",
                "concurrency": 1,
                "access_percent": 10,
                "dataset_mib": 512,
                "read_mib": 51.25,
                "batch": {"elapsed_ms": 100.0},
                "sandboxes": [
                    {"resume_request_ms": 10.0, "command_ready_ms": 20.0, "verification_return_ms": 100.0}
                ],
                "cubestor_metric": {"delta_bytes": 53739520},
                "probes": {
                    "storage": {"mib_s": 250.5},
                    "rtt": {"median_ms": 1.25},
                },
            }
            stdout = io.StringIO()
            with (
                patch.object(bench, "run", return_value=fake_details),
                patch("sys.stdout", stdout),
                patch("sys.stderr", io.StringIO()),
            ):
                rc = bench.main([
                    "--mode", "range", "--resource", "disk", "--access-percent", "10",
                    "--template", "tpl-1", "--source", "c1", "--target", "c2",
                    "--details", str(out_path),
                    "--metrics-url", "http://10.0.0.2:19092/metrics",
                    "--storage-url", "https://s/o",
                    "--target-ssh", "root@10.0.0.2",
                    "--allow-node-isolation",
                ])
            self.assertEqual(rc, 0)
            self.assertTrue(out_path.exists())
            self.assertFalse(out_path.with_suffix(".json.tmp").exists())
            self.assertEqual(json.loads(out_path.read_text())["access_percent"], 10)
            cols = stdout.getvalue().strip().split()
            self.assertEqual(len(cols), 13)
            self.assertEqual(cols[:4], ["1", "range", "disk", "10"])

    def test_install_helper_requires_prebuilt_and_probes_protocol(self):
        result = types.SimpleNamespace(exit_code=0, stdout="", stderr="")
        commands = FakeCommands(lambda cmd, timeout: result)
        bench.install_helper(types.SimpleNamespace(commands=commands))
        self.assertEqual(len(commands.seen), 1)
        script, timeout = commands.seen[0]
        self.assertEqual(timeout, 30)
        self.assertIn(bench.HELPER_PATH, script)
        self.assertIn('[ "$rc" -eq 2 ]', script)
        self.assertNotIn("command -v cc", script)
        self.assertNotIn("base64", script)

    def test_install_helper_missing_prebuilt_fails(self):
        result = types.SimpleNamespace(exit_code=127, stdout="", stderr="missing")
        commands = FakeCommands(lambda cmd, timeout: result)
        with self.assertRaisesRegex(
            RuntimeError, "prebuilt helper.*missing or protocol-incompatible.*missing"
        ):
            bench.install_helper(types.SimpleNamespace(commands=commands))
        self.assertEqual(len(commands.seen), 1)

    @unittest.skipUnless(shutil.which("cc"), "C compiler not installed")
    def test_c_helper_compiles_cleanly_and_verifies_memory_workload(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            src = Path(__file__).with_name("cube-resume-workload.c")
            binary = Path(tmpdir) / "helper"
            sock = Path(tmpdir) / "workload.sock"
            data_file = Path(tmpdir) / "unused.bin"

            compile_proc = subprocess.run(
                ["cc", "-O2", "-Wall", "-Wextra", "-Werror", "-o", str(binary), str(src)],
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(compile_proc.returncode, 0, compile_proc.stderr)

            # Invalid resource kind and zero dataset size must fail immediately.
            bad_kind = subprocess.run(
                [str(binary), "serve", str(sock), "bogus", "4096", str(data_file), "7"],
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertNotEqual(bad_kind.returncode, 0)

            with subprocess.Popen(
                [str(binary), "serve", str(sock), "memory", str(256 * 1024), str(data_file), "1234"],
                stdout=subprocess.DEVNULL,
                stderr=subprocess.PIPE,
                text=True,
            ) as server:
                try:
                    deadline = time.monotonic() + 5.0
                    while not sock.exists() and time.monotonic() < deadline:
                        self.assertIsNone(server.poll(), "helper exited unexpectedly")
                        time.sleep(0.02)
                    self.assertTrue(sock.exists(), "socket did not appear")
                    self.assertEqual(sock.stat().st_mode & 0o777, 0o600)

                    # No-arg protocol probe must exit 2.
                    probe = subprocess.run([str(binary)], capture_output=True, text=True, check=False)
                    self.assertEqual(probe.returncode, 2)

                    # Sequential and deterministic random reads should succeed with repeatable checksums.
                    seq = subprocess.run(
                        [str(binary), "client", str(sock), "memory", "sequential", str(64 * 1024), str(256 * 1024), "1234"],
                        capture_output=True,
                        text=True,
                        check=False,
                    )
                    self.assertEqual(seq.returncode, 0, seq.stderr)
                    self.assertTrue(seq.stdout.startswith("OK "))

                    rnd1 = subprocess.run(
                        [str(binary), "client", str(sock), "memory", "random", str(64 * 1024), str(256 * 1024), "1234"],
                        capture_output=True,
                        text=True,
                        check=False,
                    )
                    rnd2 = subprocess.run(
                        [str(binary), "client", str(sock), "memory", "random", str(64 * 1024), str(256 * 1024), "1234"],
                        capture_output=True,
                        text=True,
                        check=False,
                    )
                    self.assertEqual(rnd1.returncode, 0)
                    self.assertEqual(rnd1.stdout, rnd2.stdout)

                    # Invalid style and zero-byte request must be rejected.
                    bad_style = subprocess.run(
                        [str(binary), "client", str(sock), "memory", "typo", str(4096), str(256 * 1024), "1234"],
                        capture_output=True,
                        text=True,
                        check=False,
                    )
                    self.assertEqual(bad_style.returncode, 1)
                    self.assertIn("ERROR", bad_style.stdout)

                    zero_req = subprocess.run(
                        [str(binary), "client", str(sock), "memory", "random", "0", str(256 * 1024), "1234"],
                        capture_output=True,
                        text=True,
                        check=False,
                    )
                    self.assertEqual(zero_req.returncode, 1)

                    for bad_seed_style in ("random", "sequential"):
                        bad_seed = subprocess.run(
                            [str(binary), "client", str(sock), "memory", bad_seed_style, str(4096), str(256 * 1024), "9999"],
                            capture_output=True,
                            text=True,
                            check=False,
                        )
                        self.assertEqual(bad_seed.returncode, 1)
                        self.assertIn("ERROR", bad_seed.stdout)
                finally:
                    server.terminate()
                    server.wait(timeout=5)


if __name__ == "__main__":
    unittest.main()
