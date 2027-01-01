#!/usr/bin/env python3
# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
"""Offline tests for the stateful concurrent save benchmark."""

import hashlib
import importlib.util
import io
import json
import os
import tempfile
import threading
import types
import unittest
from pathlib import Path
from unittest.mock import patch

_spec = importlib.util.spec_from_file_location(
    "cubebench_stateful_save", Path(__file__).with_name("cubebench_stateful_save.py")
)
bench = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(bench)
# Keep these offline unit tests independent of optional SDK dependencies.
bench.Sandbox = types.SimpleNamespace()


class FakeResponse:
    def __init__(self, text):
        self.text = text

    def __enter__(self):
        return self

    def __exit__(self, *args):
        return False

    def read(self, _size=-1):
        return self.text.encode()


class FakeSandbox:
    def __init__(
        self,
        sandbox_id,
        *,
        snapshot_id=None,
        pause_exc=None,
        snapshot_exc=None,
        kill_exc=None,
        events=None,
        commands=None,
    ):
        self.sandbox_id = sandbox_id
        self._snapshot_id = snapshot_id or f"snap-{sandbox_id}"
        self._pause_exc = pause_exc
        self._snapshot_exc = snapshot_exc
        self._kill_exc = kill_exc
        self._events = events if events is not None else []
        self.commands = commands
        self.killed = False
        self.paused = False
        self.pause_wait = None

    def create_snapshot(self, name=None):
        self._events.append(("snapshot", self.sandbox_id))
        if self._snapshot_exc is not None:
            raise self._snapshot_exc
        return types.SimpleNamespace(snapshot_id=self._snapshot_id)

    def pause(self, *, wait=True, timeout=600, interval=0.05):
        self._events.append(("pause", self.sandbox_id, wait, timeout, interval))
        if self._pause_exc is not None:
            raise self._pause_exc
        self.pause_wait = wait
        self.paused = True

    def kill(self):
        self._events.append(("kill", self.sandbox_id))
        if self._kill_exc is not None:
            raise self._kill_exc
        self.killed = True


class FakeCommands:
    def __init__(self, results):
        self._results = iter(results)
        self.seen = []

    def run(self, command, timeout=None):
        self.seen.append((command, timeout))
        item = next(self._results)
        if isinstance(item, Exception):
            raise item
        return item


class StatefulSaveBenchTests(unittest.TestCase):
    def _args(self, **overrides):
        defaults = {
            "template": "tpl-1",
            "node_ip": "127.0.0.1",
            "concurrency": [2],
            "state_mib": 128,
            "state_dir": "/var/tmp/cubebench-state",
            "poll_interval": 0.01,
            "ready_timeout": 30.0,
            "setup_timeout": 30.0,
            "quiet_seconds": 0.01,
            "quiet_timeout": 1.0,
            "quiet_poll_interval": 0.01,
            "metrics_url": "http://127.0.0.1:19092/metrics",
            "local_capture_timing_dir": Path("/run/cube-local-capture-timings"),
        }
        defaults.update(overrides)
        return types.SimpleNamespace(**defaults)

    def test_uploaded_bytes_sums_labelled_series_handles_spaces_and_ignores_timestamp(
        self,
    ):
        text = """# HELP ignored comment
cubestor_backend_written_bytes_total 12
cubestor_backend_written_bytes_total{worker="0"} 3.5 123456
cubestor_backend_written_bytes_total{export="a b",note="x}y"} 4.5 987654
cubestor_backend_written_bytes_total{bad="nan"} NaN
cubestor_backend_written_bytes_total_extra 999
"""
        with patch.object(
            bench.urllib.request, "urlopen", return_value=FakeResponse(text)
        ):
            self.assertEqual(bench.uploaded_bytes("http://127.0.0.1:19092/metrics"), 20)
        self.assertIsNone(bench.uploaded_bytes(""))

    def test_uploaded_bytes_redacts_credentials_on_failure(self):
        err = io.StringIO()
        url = "https://user:password@example.test/metrics?token=secret#fragment"
        with (
            patch("sys.stderr", err),
            patch.object(bench.urllib.request, "urlopen", side_effect=OSError("secret detail")),
        ):
            self.assertIsNone(bench.uploaded_bytes(url))
        message = err.getvalue()
        self.assertIn("https://example.test/metrics", message)
        for secret in ("user", "password", "token", "secret", "fragment"):
            self.assertNotIn(secret, message)

    def test_uploaded_bytes_rejects_non_http_scheme(self):
        err = io.StringIO()
        with (
            patch("sys.stderr", err),
            patch.object(bench.urllib.request, "urlopen") as mock_open,
        ):
            self.assertIsNone(bench.uploaded_bytes("file:///etc/passwd"))
        mock_open.assert_not_called()
        self.assertIn("unsupported metrics URL", err.getvalue())

    def test_resolve_metrics_url_guards_remote_compute_node(self):
        self.assertEqual(
            bench.resolve_metrics_url("http://10.0.0.2:19092/metrics", "10.0.0.2"),
            "http://10.0.0.2:19092/metrics",
        )
        self.assertEqual(bench.resolve_metrics_url("", "127.0.0.1"), "")
        with patch.object(bench, "is_local_node_ip", return_value=True):
            self.assertEqual(
                bench.resolve_metrics_url(None, "10.0.0.1"), bench.DEFAULT_METRICS_URL
            )
        err = io.StringIO()
        with (
            patch("sys.stderr", err),
            patch.object(bench, "is_local_node_ip", return_value=False),
        ):
            self.assertEqual(bench.resolve_metrics_url(None, "10.0.0.2"), "")
        self.assertIn("not local", err.getvalue())

    def test_safe_id_rejects_unsafe_characters(self):
        self.assertEqual(bench.safe_id("snap-abc_123.:-Z"), "snap-abc_123.:-Z")
        for bad in ("", "snap' OR '1'='1", "snap id", "snap;drop"):
            with self.assertRaises(ValueError):
                bench.safe_id(bad)

    def test_resolve_local_capture_timing_dir_guards_remote_compute_node(self):
        self.assertEqual(
            bench.resolve_local_capture_timing_dir("/tmp/timings", "10.0.0.2"),
            Path("/tmp/timings"),
        )
        self.assertIsNone(bench.resolve_local_capture_timing_dir("", "127.0.0.1"))
        with self.assertRaises(ValueError):
            bench.resolve_local_capture_timing_dir("relative/dir", "127.0.0.1")
        with (
            patch.object(bench, "is_local_node_ip", return_value=True),
            patch.dict(os.environ, {"CUBE_LOCAL_CAPTURE_TIMING_DIR": "/var/tmp/cap"}, clear=False),
        ):
            self.assertEqual(
                bench.resolve_local_capture_timing_dir(None, "10.0.0.1"),
                Path("/var/tmp/cap"),
            )
        with (
            patch.object(bench, "is_local_node_ip", return_value=True),
            patch.dict(os.environ, {"CUBE_LOCAL_CAPTURE_TIMING_DIR": ""}, clear=False),
        ):
            self.assertEqual(
                bench.resolve_local_capture_timing_dir(None, "10.0.0.1"),
                bench.DEFAULT_LOCAL_CAPTURE_TIMING_DIR,
            )
        err = io.StringIO()
        with (
            patch("sys.stderr", err),
            patch.object(bench, "is_local_node_ip", return_value=False),
        ):
            self.assertIsNone(bench.resolve_local_capture_timing_dir(None, "10.0.0.2"))
        self.assertIn("not local", err.getvalue())

    def test_local_capture_timing_correlates_validates_and_falls_back(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            root = Path(tmpdir)
            snapshot = {
                "schema_version": 1,
                "operation": "snapshot",
                "request_id": "req-1",
                "sandbox_id": "sb-1",
                "snapshot_id": "snap-1",
                "success": True,
                "local_capture_ms": 12.5,
            }
            (root / "snapshot-snap-1.json").write_text(json.dumps(snapshot))
            self.assertEqual(
                bench.local_capture_timing(
                    root, "snapshot", snapshot_id="snap-1", sandbox_id="sb-1"
                ),
                snapshot,
            )

            # Missing timing file (older Cubelet or disabled) degrades to None.
            err = io.StringIO()
            with patch("sys.stderr", err):
                self.assertIsNone(
                    bench.local_capture_timing(
                        root, "snapshot", snapshot_id="snap-missing", sandbox_id="sb-1"
                    )
                )
            self.assertIn("leaving local_capture_ms blank", err.getvalue())
            self.assertIsNone(
                bench.local_capture_timing(
                    None, "snapshot", snapshot_id="snap-1", sandbox_id="sb-1"
                )
            )

            # Corrupt, mismatched, failed, or non-finite records raise RuntimeError.
            bad_cases = [
                ("bad-json", "{broken"),
                ("bad-op", json.dumps({**snapshot, "operation": "pause"})),
                ("bad-snap", json.dumps({**snapshot, "snapshot_id": "snap-other"})),
                ("bad-sb", json.dumps({**snapshot, "sandbox_id": "sb-other"})),
                ("failed", json.dumps({**snapshot, "success": False, "error": "boom"})),
                ("neg-ms", json.dumps({**snapshot, "local_capture_ms": -1.0})),
                ("bool-ms", json.dumps({**snapshot, "local_capture_ms": True})),
                ("bad-ver", json.dumps({**snapshot, "schema_version": 2})),
            ]
            for label, payload in bad_cases:
                with self.subTest(case=label):
                    (root / f"snapshot-{label}.json").write_text(payload)
                    with self.assertRaises(RuntimeError):
                        bench.local_capture_timing(
                            root, "snapshot", snapshot_id=label, sandbox_id="sb-1"
                        )

            pause = {
                "schema_version": 1,
                "operation": "pause",
                "request_id": "req-2",
                "sandbox_id": "sb-2",
                "snapshot_id": "snap-2",
                "success": True,
                "local_capture_ms": 8.0,
            }
            digest = hashlib.sha256(b"sb-2").hexdigest()
            index = root / f"pause-sandbox-{digest}-snap-2.json"
            before = bench.pause_timing_inventory(root, "sb-2")
            index.write_text(json.dumps(pause))
            (root / "pause-snap-2.json").write_text(json.dumps(pause))
            created = bench.pause_timing_inventory(root, "sb-2") - before
            self.assertEqual(created, {index})
            self.assertEqual(
                bench.local_capture_timing(
                    root, "pause", "snap-2", sandbox_id="sb-2"
                ),
                pause,
            )

    def test_remote_status_fails_fast_on_local_only_xfs_backend(self):
        with patch.object(bench, "mysql", return_value=[["xfs", ""]]):
            with self.assertRaises(RuntimeError) as ctx:
                bench.snapshot_remote_status("snap-1")
            self.assertIn("local-only backend", str(ctx.exception))
        with patch.object(bench, "mysql", return_value=[["cubestor", "READY"]]):
            self.assertEqual(bench.pause_remote_status_by_sandbox("sb-1"), "ready")
        with patch.object(bench, "mysql", return_value=[]):
            self.assertEqual(bench.snapshot_remote_status("snap-missing"), "")

    def test_wait_remote_ready_records_request_relative_times_and_polls(self):
        row = {"call_started_s": 10.0, "api_returned_s": 11.0}
        states = iter(["pending", "ready"])
        clock = iter([11.0, 11.0, 11.3, 11.3])
        with (
            patch.object(bench.time, "monotonic", side_effect=lambda: next(clock)),
            patch.object(bench.time, "sleep", return_value=None),
        ):
            bench.wait_remote_ready(lambda _: next(states), "id", row, 20.0, 0.3)
        self.assertAlmostEqual(row["remote_ready_s"], 11.3)
        self.assertAlmostEqual(row["remote_ready_ms"], 1300.0)
        self.assertAlmostEqual(row["post_return_wait_ms"], 300.0)
        self.assertEqual(len(row["poll_intervals_ms"]), 1)
        self.assertAlmostEqual(row["poll_intervals_ms"][0], 300.0)

    def test_wait_remote_ready_records_poll_intervals_on_failure_and_timeout(self):
        row = {"call_started_s": 1.0, "api_returned_s": 2.0}
        states = iter(["inprogress", "failed"])
        clock = iter([2.0, 2.0, 2.3, 2.3])
        with (
            patch.object(bench.time, "monotonic", side_effect=lambda: next(clock)),
            patch.object(bench.time, "sleep", return_value=None),
            self.assertRaises(RuntimeError),
        ):
            bench.wait_remote_ready(lambda _: next(states), "id", row, 20.0, 0.3)
        self.assertEqual(len(row["poll_intervals_ms"]), 1)

        row_to = {"call_started_s": 1.0, "api_returned_s": 2.0}
        sleeps = []
        clock_to = iter([2.0, 2.9, 3.0, 3.0])
        with (
            patch.object(bench.time, "monotonic", side_effect=lambda: next(clock_to)),
            patch.object(bench.time, "sleep", side_effect=sleeps.append),
            self.assertRaises(TimeoutError),
        ):
            bench.wait_remote_ready(lambda _: "pending", "id", row_to, 3.0, 0.5)
        self.assertEqual(len(sleeps), 1)
        self.assertAlmostEqual(sleeps[0], 0.1)
        self.assertEqual(len(row_to["poll_intervals_ms"]), 1)

    def test_prepare_state_ready_and_dead_holder_fail_fast(self):
        cmds = FakeCommands(
            [
                types.SimpleNamespace(exit_code=0, stdout="", stderr=""),
                types.SimpleNamespace(exit_code=0, stdout="pending\n", stderr=""),
                types.SimpleNamespace(exit_code=0, stdout="ready\n", stderr=""),
            ]
        )
        sb = FakeSandbox("sb-ready", commands=cmds)
        with patch.object(bench.time, "sleep", return_value=None):
            bench.prepare_state(sb, 128, "/var/tmp/cubebench-state", 30.0)
        self.assertIn("os.urandom(134217728)", cmds.seen[0][0])
        self.assertIn("iflag=fullblock", cmds.seen[0][0])
        self.assertEqual(len(cmds.seen), 3)

        dead_cmds = FakeCommands(
            [
                types.SimpleNamespace(exit_code=0, stdout="", stderr=""),
                types.SimpleNamespace(exit_code=0, stdout="dead\n", stderr=""),
            ]
        )
        dead_sb = FakeSandbox("sb-dead", commands=dead_cmds)
        with self.assertRaises(RuntimeError) as ctx:
            bench.prepare_state(dead_sb, 128, "/var/tmp/cubebench-state", 30.0)
        self.assertIn("exited before becoming ready", str(ctx.exception))

    def test_run_batch_snapshot_runs_setup_before_saves_and_cleans_up(self):
        events = []
        created = []
        deleted = []
        lock = threading.Lock()

        def fake_create(template, timeout=None, distribution_scope=None):
            with lock:
                idx = len(created)
                self.assertGreaterEqual(timeout, bench.MIN_SANDBOX_TTL_S)
                self.assertEqual(distribution_scope, ["127.0.0.1"])
                sb = FakeSandbox(f"sb-{idx}", events=events)
                created.append(sb)
                return sb

        def fake_prepare(sb, size_mib, state_dir, timeout):
            with lock:
                events.append(("setup", sb.sandbox_id))

        metrics = iter([1000, 2600])
        with (
            patch.object(bench.Sandbox, "create", side_effect=fake_create, create=True),
            patch.object(
                bench.Sandbox,
                "delete_snapshot",
                side_effect=deleted.append,
                create=True,
            ),
            patch.object(bench, "wait_backend_quiet", return_value=None),
            patch.object(bench, "prepare_state", side_effect=fake_prepare),
            patch.object(bench, "snapshot_remote_status", return_value="ready"),
            patch.object(bench, "local_capture_timing", side_effect=lambda _dir, _op, snapshot_id="", **_kw: {"operation": "snapshot", "snapshot_id": snapshot_id, "sandbox_id": snapshot_id.removeprefix("snap-"), "request_id": "req", "success": True, "local_capture_ms": 5.0}),
            patch.object(bench, "uploaded_bytes", side_effect=lambda _: next(metrics)),
        ):
            batch = bench.run_batch(self._args(), "snapshot", 2)

        self.assertTrue(batch["complete"])
        self.assertEqual((batch["success"], batch["failed"], batch["timed_out"]), (2, 0, 0))
        self.assertEqual(batch["uploaded_bytes"], 1600)
        self.assertTrue(all(sb.killed for sb in created))
        self.assertEqual(sorted(deleted), ["snap-sb-0", "snap-sb-1"])
        setup_indices = [i for i, e in enumerate(events) if e[0] == "setup"]
        save_indices = [i for i, e in enumerate(events) if e[0] == "snapshot"]
        self.assertLess(max(setup_indices), min(save_indices))

    def test_run_batch_cleanup_failure_invalidates_batch(self):
        created = []

        def fake_create(template, timeout=None, distribution_scope=None):
            sb = FakeSandbox("sb-0", kill_exc=RuntimeError("kill failed"))
            created.append(sb)
            return sb

        with (
            patch.object(bench.Sandbox, "create", side_effect=fake_create, create=True),
            patch.object(bench.Sandbox, "delete_snapshot", return_value=None, create=True),
            patch.object(bench, "wait_backend_quiet", return_value=None),
            patch.object(bench, "prepare_state", return_value=None),
            patch.object(bench, "snapshot_remote_status", return_value="ready"),
            patch.object(bench, "local_capture_timing", return_value=None),
            patch.object(bench, "uploaded_bytes", return_value=500),
            patch("sys.stderr", io.StringIO()),
            self.assertRaisesRegex(RuntimeError, "cleanup failed: kill sb-0"),
        ):
            bench.run_batch(self._args(), "snapshot", 1)

    def test_run_batch_cleanup_failure_preserves_primary_exception(self):
        def fake_create(template, timeout=None, distribution_scope=None):
            return FakeSandbox("sb-0", kill_exc=RuntimeError("kill failed"))

        stderr = io.StringIO()
        with (
            patch.object(bench.Sandbox, "create", side_effect=fake_create, create=True),
            patch.object(bench, "wait_backend_quiet", return_value=None),
            patch.object(bench, "prepare_state", return_value=None),
            patch.object(bench, "uploaded_bytes", side_effect=RuntimeError("primary boom")),
            patch("sys.stderr", stderr),
            self.assertRaisesRegex(RuntimeError, "primary boom"),
        ):
            bench.run_batch(self._args(), "snapshot", 1)
        self.assertIn("WARN: cleanup failed: kill sb-0: kill failed", stderr.getvalue())

    def test_run_batch_settle_failure_still_deletes_snapshot(self):
        created = []
        deleted = []

        def fake_create(template, timeout=None, distribution_scope=None):
            sb = FakeSandbox("sb-0")
            created.append(sb)
            return sb

        with (
            patch.object(bench.Sandbox, "create", side_effect=fake_create, create=True),
            patch.object(bench.Sandbox, "delete_snapshot", side_effect=deleted.append, create=True),
            patch.object(bench, "wait_backend_quiet", return_value=None),
            patch.object(bench, "prepare_state", return_value=None),
            patch.object(bench, "wait_remote_ready", side_effect=TimeoutError("timed out")),
            patch.object(bench, "wait_remote_settled", side_effect=RuntimeError("settle failed")),
            patch.object(bench, "uploaded_bytes", return_value=500),
            patch("sys.stderr", io.StringIO()),
            self.assertRaisesRegex(RuntimeError, "snapshot settle snap-sb-0"),
        ):
            bench.run_batch(self._args(), "snapshot", 1)
        self.assertEqual(deleted, ["snap-sb-0"])
        self.assertTrue(created[0].killed)

    def test_run_batch_timed_out_snapshot_waits_for_settle_before_delete(self):
        created = []
        deleted = []
        settled = []

        def fake_create(template, timeout=None, distribution_scope=None):
            sb = FakeSandbox("sb-0")
            created.append(sb)
            return sb

        with (
            patch.object(bench.Sandbox, "create", side_effect=fake_create, create=True),
            patch.object(
                bench.Sandbox,
                "delete_snapshot",
                side_effect=deleted.append,
                create=True,
            ),
            patch.object(bench, "wait_backend_quiet", return_value=None),
            patch.object(bench, "prepare_state", return_value=None),
            patch.object(
                bench, "wait_remote_ready", side_effect=TimeoutError("timed out")
            ),
            patch.object(
                bench,
                "wait_remote_settled",
                side_effect=lambda sid, *_: settled.append(sid),
            ),
            patch.object(bench, "uploaded_bytes", return_value=500),
            patch("sys.stderr", io.StringIO()),
        ):
            batch = bench.run_batch(self._args(), "snapshot", 1)

        self.assertFalse(batch["complete"])
        self.assertEqual((batch["success"], batch["failed"], batch["timed_out"]), (0, 0, 1))
        self.assertEqual(settled, ["snap-sb-0"])
        self.assertEqual(deleted, ["snap-sb-0"])
        self.assertTrue(created[0].killed)

    def test_run_batch_pause_kills_directly_without_unpinned_resume(self):
        created = []

        def fake_create(template, timeout=None, distribution_scope=None):
            sb = FakeSandbox(f"sb-{len(created)}")
            created.append(sb)
            return sb

        with tempfile.TemporaryDirectory() as tmpdir:
            timing_dir = Path(tmpdir)

            def fake_pause_status(sandbox_id: str) -> str:
                # Write the pause local-capture record during readiness polling
                # (after pause(wait=False) has already returned) to verify
                # correlation happens after readiness rather than right after POST.
                digest = hashlib.sha256(sandbox_id.encode()).hexdigest()
                payload = {
                    "schema_version": 1,
                    "operation": "pause",
                    "snapshot_id": f"snap-{sandbox_id}",
                    "sandbox_id": sandbox_id,
                    "request_id": "req",
                    "success": True,
                    "local_capture_ms": 6.0,
                }
                (timing_dir / f"pause-sandbox-{digest}-snap-{sandbox_id}.json").write_text(
                    json.dumps(payload)
                )
                return "ready"

            with (
                patch.object(bench.Sandbox, "create", side_effect=fake_create, create=True),
                patch.object(bench.Sandbox, "connect", create=True) as mock_connect,
                patch.object(bench, "wait_backend_quiet", return_value=None),
                patch.object(bench, "prepare_state", return_value=None),
                patch.object(bench, "pause_remote_status_by_sandbox", side_effect=fake_pause_status) as mock_status,
                patch.object(bench, "uploaded_bytes", return_value=500),
            ):
                batch = bench.run_batch(
                    self._args(local_capture_timing_dir=timing_dir), "pause", 1
                )

        self.assertTrue(batch["complete"])
        self.assertEqual(batch["local_capture_ms"]["avg"], 6.0)
        mock_status.assert_called_with("sb-0")
        mock_connect.assert_not_called()
        self.assertTrue(created[0].paused)
        self.assertFalse(created[0].pause_wait)
        self.assertTrue(created[0].killed)

    def test_run_batch_degrades_gracefully_without_local_capture_timings(self):
        # Older Cubelet (empty timing dir) and remote compute node (timing_dir=None)
        # must both succeed with local_capture_ms=None instead of failing batches.
        for op in ("snapshot", "pause"):
            with tempfile.TemporaryDirectory() as tmpdir, self.subTest(operation=op):
                created = []

                def fake_create(template, timeout=None, distribution_scope=None, _created=created):
                    sb = FakeSandbox(f"sb-{len(_created)}")
                    _created.append(sb)
                    return sb

                with (
                    patch.object(bench.Sandbox, "create", side_effect=fake_create, create=True),
                    patch.object(bench.Sandbox, "delete_snapshot", return_value=None, create=True),
                    patch.object(bench, "wait_backend_quiet", return_value=None),
                    patch.object(bench, "prepare_state", return_value=None),
                    patch.object(bench, "snapshot_remote_status", return_value="ready"),
                    patch.object(
                        bench, "pause_remote_status_by_sandbox", return_value="ready"
                    ) as mock_fallback_status,
                    patch.object(bench, "uploaded_bytes", return_value=500),
                    patch("sys.stderr", io.StringIO()),
                ):
                    batch = bench.run_batch(
                        self._args(local_capture_timing_dir=Path(tmpdir)), op, 1
                    )
                self.assertTrue(batch["complete"])
                self.assertIsNone(batch["requests"][0]["local_capture_ms"])
                self.assertIsNone(batch["local_capture_ms"]["avg"])
                self.assertIn("unavailable", batch["local_capture_note"])
                if op == "pause":
                    mock_fallback_status.assert_called_with("sb-0")

    def test_run_batch_peer_setup_failure_cancels_cleanly_and_cleans_sandboxes(self):
        created = []
        lock = threading.Lock()

        def fake_create(template, timeout=None, distribution_scope=None):
            with lock:
                sb = FakeSandbox(f"sb-{len(created)}")
                created.append(sb)
                return sb

        def fake_prepare(sb, size_mib, state_dir, timeout):
            if sb.sandbox_id == "sb-1":
                raise RuntimeError("disk full")

        with (
            patch.object(bench.Sandbox, "create", side_effect=fake_create, create=True),
            patch.object(bench, "wait_backend_quiet", return_value=None),
            patch.object(bench, "prepare_state", side_effect=fake_prepare),
            patch("sys.stderr", io.StringIO()),
        ):
            batch = bench.run_batch(self._args(), "snapshot", 2)

        self.assertFalse(batch["complete"])
        self.assertEqual((batch["success"], batch["failed"], batch["timed_out"]), (0, 2, 0))
        self.assertTrue(all(r["status"] == "failed" for r in batch["requests"]))
        self.assertTrue(all(sb.killed for sb in created))

    def test_is_timeout_error_variants(self):
        self.assertTrue(bench.is_timeout_error(TimeoutError("x")))
        self.assertTrue(bench.is_timeout_error(RuntimeError("ApiError: HTTP 408")))
        self.assertTrue(bench.is_timeout_error(RuntimeError("request timed out")))
        self.assertTrue(
            bench.is_timeout_error(RuntimeError("rpc error: Deadline Exceeded"))
        )
        self.assertFalse(bench.is_timeout_error(RuntimeError("no more resource")))

    def test_finish_batch_complete_timings_throughput_and_upload_delta(self):
        args = types.SimpleNamespace(poll_interval=0.3)
        rows = [
            {
                "status": "success",
                "call_started_s": 10.0,
                "api_returned_s": 11.0,
                "remote_ready_s": 12.0,
                "remote_ready_at_ms": 12000.0,
                "api_latency_ms": 1000.0,
                "remote_ready_ms": 2000.0,
                "post_return_wait_ms": 1000.0,
                "local_capture_ms": 500.0,
            },
            {
                "status": "success",
                "call_started_s": 10.1,
                "api_returned_s": 11.5,
                "remote_ready_s": 13.0,
                "remote_ready_at_ms": 13000.0,
                "api_latency_ms": 1400.0,
                "remote_ready_ms": 2900.0,
                "post_return_wait_ms": 1500.0,
                "local_capture_ms": 700.0,
            },
        ]
        result = bench.finish_batch(args, "snapshot", 2, rows, 100, 400)
        self.assertTrue(result["complete"])
        self.assertEqual(result["api_batch_ms"], 1500.0)
        self.assertEqual(result["remote_ready_batch_ms"], 3000.0)
        self.assertAlmostEqual(result["api_throughput_s"], 4 / 3)
        self.assertAlmostEqual(result["remote_ready_throughput_s"], 2 / 3)
        self.assertEqual(result["uploaded_bytes"], 300)
        self.assertEqual(result["local_capture_ms"]["avg"], 600.0)
        self.assertEqual(result["local_capture_ms"]["p95"], 700.0)
        self.assertEqual(result["local_capture_ms"]["max"], 700.0)

    def test_finish_batch_partial_has_counts_but_no_whole_batch_times(self):
        args = types.SimpleNamespace(poll_interval=0.3)
        rows = [
            {
                "status": "success",
                "call_started_s": 1.0,
                "api_returned_s": 2.0,
                "remote_ready_at_ms": 3000.0,
                "api_latency_ms": 1000.0,
                "remote_ready_ms": 2000.0,
                "post_return_wait_ms": 1000.0,
                "local_capture_ms": 500.0,
            },
            {"status": "failed", "failure_kind": "failed"},
            {"status": "timeout", "failure_kind": "timeout"},
        ]
        for before, after in ((400, 100), (100, 400)):
            result = bench.finish_batch(args, "pause", 3, rows, before, after)
            self.assertFalse(result["complete"])
            self.assertEqual(
                (result["success"], result["failed"], result["timed_out"]), (1, 1, 1)
            )
            self.assertIsNone(result["api_batch_ms"])
            self.assertIsNone(result["remote_ready_batch_ms"])
            self.assertIsNone(result["api_throughput_s"])
            self.assertIsNone(result["uploaded_bytes"])

    def test_print_row_emits_16_columns_starting_with_numeric_concurrency(self):
        summary = {"avg": None, "p95": None, "max": None}
        batch = {
            "operation": "snapshot",
            "concurrency": 4,
            "success": 0,
            "failed": 4,
            "timed_out": 0,
            "api_latency_ms": summary,
            "remote_ready_ms": summary,
            "post_return_wait_ms": summary,
            "api_batch_ms": None,
            "remote_ready_batch_ms": None,
            "api_throughput_s": None,
            "remote_ready_throughput_s": None,
            "uploaded_bytes": None,
            "local_capture_ms": summary,
        }
        out = io.StringIO()
        with patch("sys.stdout", out):
            bench.print_row(batch)
        line = out.getvalue().strip()
        self.assertTrue(line.startswith("4 Snapshot "))
        self.assertEqual(len(line.split()), 16)
        self.assertTrue(line.endswith(" -"))

        batch["local_capture_ms"] = {"avg": 12.34, "p95": 15.0, "max": 15.0}
        out2 = io.StringIO()
        with patch("sys.stdout", out2):
            bench.print_row(batch)
        line2 = out2.getvalue().strip()
        self.assertEqual(len(line2.split()), 16)
        self.assertTrue(line2.endswith(" 12.3ms"))

    def test_main_validates_arguments_and_writes_json_atomically(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            out_path = Path(tmpdir) / "out.json"
            for bad_args in (
                ["tpl", "--node-ip", "127.0.0.1", "--ready-timeout", "0", "--out", str(out_path)],
                ["tpl", "--node-ip", "127.0.0.1", "--setup-timeout", "-1", "--out", str(out_path)],
                ["tpl", "--node-ip", "127.0.0.1", "--poll-interval", "nan", "--out", str(out_path)],
                ["tpl", "--node-ip", "127.0.0.1", "--state-dir", "relative/dir", "--out", str(out_path)],
                ["tpl", "--node-ip", "127.0.0.1", "--local-capture-timing-dir", "relative/dir", "--out", str(out_path)],
                ["tpl", "--node-ip", "127.0.0.1", "--metrics-url", "ftp://bad/metrics", "--out", str(out_path)],
                ["tpl", "--node-ip", "127.0.0.1", "--quiet-seconds", "5", "--quiet-timeout", "2", "--out", str(out_path)],
            ):
                with (
                    patch("sys.stderr", io.StringIO()),
                    self.assertRaises(SystemExit) as ctx,
                ):
                    bench.main(bad_args)
                self.assertEqual(ctx.exception.code, 2)

            summary = {"avg": 10.0, "p95": 10.0, "max": 10.0}
            fake_batch = {
                "operation": "snapshot",
                "concurrency": 1,
                "success": 1,
                "failed": 0,
                "timed_out": 0,
                "complete": True,
                "api_latency_ms": summary,
                "remote_ready_ms": summary,
                "post_return_wait_ms": summary,
                "api_batch_ms": 10.0,
                "remote_ready_batch_ms": 20.0,
                "api_throughput_s": 100.0,
                "remote_ready_throughput_s": 50.0,
                "uploaded_bytes": 128,
                "local_capture_ms": summary,
            }
            stdout = io.StringIO()
            with (
                patch.object(bench, "run_batch", return_value=fake_batch),
                patch.object(bench, "wait_backend_quiet"),
                patch("sys.stdout", stdout),
                patch("sys.stderr", io.StringIO()),
            ):
                rc = bench.main(
                    [
                        "tpl-1",
                        "--node-ip",
                        "127.0.0.1",
                        "--concurrency",
                        "1",
                        "--metrics-url",
                        "",
                        "--out",
                        str(out_path),
                    ]
                )
            self.assertEqual(rc, 0)
            saved = json.loads(out_path.read_text())
            self.assertEqual(saved["config"]["metrics_url"], "")
            self.assertEqual(len(saved["batches"]), 2)
            self.assertIn("finished", saved)
            self.assertFalse(out_path.with_suffix(".json.tmp").exists())

    def test_wait_backend_quiet_resets_window_when_counter_moves(self):
        clock = [0.0]
        samples = iter([10, 20, 20, 20])

        def sleep(seconds):
            clock[0] += seconds

        with (
            patch.object(bench, "uploaded_bytes", side_effect=lambda _: next(samples)),
            patch.object(bench.time, "monotonic", side_effect=lambda: clock[0]),
            patch.object(bench.time, "sleep", side_effect=sleep),
        ):
            bench.wait_backend_quiet("http://node/metrics", 2.0, 10.0, 1.0)
        self.assertEqual(clock[0], 3.0)

    def test_main_waits_between_batches_but_not_after_last(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            out_path = Path(tmpdir) / "out.json"
            summary = {"avg": 1.0, "p95": 1.0, "max": 1.0}
            fake_batch = {
                "operation": "snapshot", "concurrency": 1, "success": 1,
                "failed": 0, "timed_out": 0, "complete": True,
                "api_latency_ms": summary, "remote_ready_ms": summary,
                "post_return_wait_ms": summary, "api_batch_ms": 1.0,
                "remote_ready_batch_ms": 1.0, "api_throughput_s": 1.0,
                "remote_ready_throughput_s": 1.0, "uploaded_bytes": 1,
                "local_capture_ms": summary,
            }
            with (
                patch.object(bench, "run_batch", return_value=fake_batch),
                patch.object(bench, "wait_backend_quiet") as quiet,
                patch("sys.stdout", io.StringIO()),
                patch("sys.stderr", io.StringIO()),
            ):
                rc = bench.main([
                    "tpl", "--node-ip", "127.0.0.1", "--concurrency", "1",
                    "--metrics-url", "", "--quiet-seconds", "0.01",
                    "--quiet-timeout", "1", "--out", str(out_path),
                ])
            self.assertEqual(rc, 0)
            self.assertEqual(quiet.call_count, 1)

    def test_run_batch_rejects_unavailable_or_reset_upload_metric(self):
        for label, side_effect, pattern in (
            ("missing before", [None], "unavailable before save batch"),
            ("missing after", [100, None], "unavailable after save batch"),
            ("counter reset", [500, 100], "decreased during save batch"),
        ):
            with self.subTest(case=label):
                created = []

                def fake_create(template, timeout=None, distribution_scope=None, created=created):
                    sb = FakeSandbox("sb-0")
                    created.append(sb)
                    return sb

                samples = iter(side_effect)
                with (
                    patch.object(bench.Sandbox, "create", side_effect=fake_create, create=True),
                    patch.object(bench.Sandbox, "delete_snapshot", return_value=None, create=True),
                    patch.object(bench, "wait_backend_quiet", return_value=None),
                    patch.object(bench, "prepare_state", return_value=None),
                    patch.object(bench, "snapshot_remote_status", return_value="ready"),
                    patch.object(bench, "local_capture_timing", return_value=None),
                    patch.object(bench, "uploaded_bytes", side_effect=lambda _, samples=samples: next(samples)),
                    patch("sys.stderr", io.StringIO()),
                    self.assertRaisesRegex(RuntimeError, pattern),
                ):
                    bench.run_batch(self._args(), "snapshot", 1)
                self.assertTrue(created[0].killed)

    def test_wait_backend_quiet_fails_fast_on_unavailable_and_times_out(self):
        with (
            patch.object(bench, "uploaded_bytes", return_value=None),
            patch.object(bench.time, "sleep") as sleep,
            self.assertRaisesRegex(RuntimeError, "unavailable during quiet check"),
        ):
            bench.wait_backend_quiet("http://node/metrics", 2.0, 10.0, 1.0)
        sleep.assert_not_called()

        clock = [0.0]
        counter = [0]

        def moving(_):
            counter[0] += 1
            return counter[0]

        def advance(seconds):
            self.assertGreaterEqual(seconds, 0.0)
            clock[0] += seconds

        with (
            patch.object(bench, "uploaded_bytes", side_effect=moving),
            patch.object(bench.time, "monotonic", side_effect=lambda: clock[0]),
            patch.object(bench.time, "sleep", side_effect=advance),
            self.assertRaises(TimeoutError),
        ):
            bench.wait_backend_quiet("http://node/metrics", 2.0, 3.0, 1.0)

        with patch.object(bench.time, "sleep") as fixed_sleep:
            bench.wait_backend_quiet("", 5.0, 60.0, 1.0)
        fixed_sleep.assert_called_once_with(5.0)

    def test_main_redacts_metrics_url_in_saved_config(self):
        with tempfile.TemporaryDirectory() as tmpdir:
            out_path = Path(tmpdir) / "out.json"
            summary = {"avg": 1.0, "p95": 1.0, "max": 1.0}
            fake_batch = {
                "operation": "snapshot", "concurrency": 1, "success": 1,
                "failed": 0, "timed_out": 0, "complete": True,
                "api_latency_ms": summary, "remote_ready_ms": summary,
                "post_return_wait_ms": summary, "api_batch_ms": 1.0,
                "remote_ready_batch_ms": 1.0, "api_throughput_s": 1.0,
                "remote_ready_throughput_s": 1.0, "uploaded_bytes": 1,
                "local_capture_ms": summary,
            }
            with (
                patch.object(bench, "run_batch", return_value=fake_batch),
                patch.object(bench, "wait_backend_quiet"),
                patch("sys.stdout", io.StringIO()),
                patch("sys.stderr", io.StringIO()),
            ):
                rc = bench.main([
                    "tpl", "--node-ip", "127.0.0.1", "--concurrency", "1",
                    "--metrics-url", "https://user:secret@10.0.0.2:19092/metrics?token=xyz",
                    "--quiet-seconds", "0.01", "--quiet-timeout", "1", "--out", str(out_path),
                ])
            self.assertEqual(rc, 0)
            saved = json.loads(out_path.read_text())
            self.assertEqual(saved["config"]["metrics_url"], "https://10.0.0.2:19092/metrics")


if __name__ == "__main__":
    unittest.main()
