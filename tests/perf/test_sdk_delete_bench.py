# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
"""Offline checks for SDK deletion measurements and cleanup."""

import contextlib
import errno
import io
import json
from pathlib import Path
import signal
import sys
import tempfile
import threading
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import cubebench_delete as bench


class NotFound(Exception):
    pass


class FakeCluster:
    def __init__(self):
        self.lock = threading.Lock()
        self.live = {"foreign"}
        self.attempts = 0
        self.populations = []
        self.created_since_kill = False
        self.barrier = None
        self.fail_create = None
        self.kill_missing = False
        self.delay_polls = 0
        self.pending = {}
        self.duplicate = False
        self.state = "running"
        self.transient = False
        self.absent_checks = 0

    def create(self, template, *, timeout, metadata, config):
        with self.lock:
            self.attempts += 1
            if self.attempts == self.fail_create:
                raise RuntimeError("create failed")
            sid = "owned-1" if self.duplicate else f"owned-{self.attempts}"
            self.live.add(sid)
            self.created_since_kill = True
            return SimpleNamespace(
                sandbox_id=sid,
                get_info=lambda: self.info(sid),
                kill=lambda: self.kill(sid),
                close=lambda: None,
            )

    def info(self, sid):
        with self.lock:
            if sid in self.pending:
                if self.pending[sid] == 0:
                    self.live.remove(sid)
                    del self.pending[sid]
                else:
                    self.pending[sid] -= 1
            if sid not in self.live:
                self.absent_checks += 1
                if self.transient and self.absent_checks == 1:
                    raise ConnectionError("temporary lookup failure")
                raise NotFound(sid)
            return SimpleNamespace(state=self.state)

    def kill(self, sid):
        if self.barrier:
            self.barrier.wait(timeout=2)
        with self.lock:
            if self.created_since_kill:
                self.populations.append(len(self.live) - 1)
                self.created_since_kill = False
            if sid not in self.live:
                raise NotFound(sid)
            if self.delay_polls:
                self.pending.setdefault(sid, self.delay_polls)
            else:
                self.live.remove(sid)
            if self.kill_missing:
                raise NotFound(sid)


class DeleteBenchTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.output = Path(tmp.name) / "result"
        self.cluster = FakeCluster()
        sdk = SimpleNamespace(Config=SimpleNamespace, Sandbox=self.cluster,
                              SandboxNotFoundError=NotFound)
        module = patch.dict(sys.modules, cubesandbox=sdk)
        module.start()
        self.addCleanup(module.stop)

    def invoke(self, population, levels, *extra, rounds="1", confirm_timeout="2"):
        args = [
            "--population", str(population), "--levels", levels,
            "--rounds", rounds, "--create-workers", "2", "--template", "tpl",
            "--poll-interval", "0.01", "--confirm-timeout", confirm_timeout,
            "--output", str(self.output), *extra,
        ]
        with contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(io.StringIO()):
            return bench.main(args)

    def summary(self):
        return json.loads((self.output / "summary.json").read_text())

    def test_interrupt_requests_cleanup_then_restores_handler(self):
        previous = signal.getsignal(signal.SIGINT)

        def interrupt(args, result, sdk, stop):
            signal.getsignal(signal.SIGINT)(signal.SIGINT, None)
            self.assertTrue(stop.is_set())
            self.assertIs(signal.getsignal(signal.SIGINT), previous)

        with patch.object(bench, "run", side_effect=interrupt):
            self.assertEqual(self.invoke(1, "1"), 1)
        self.assertEqual(self.summary()["error"], "interrupted")

    def test_keyboard_interrupt_writes_partial_report(self):
        def abort(args, result, sdk, stop):
            result["batches"].append({
                "round": 1, "population": 1, "concurrency": 1,
                "requests": [{"sandbox_id": "owned-1", "latency_ms": 1.0,
                              "absent_ms": 2.0, "error": None, "confirmation_error": None}],
                "errors": 0, "ack_ms": 1.0, "absent_ms": 2.0,
            })
            raise KeyboardInterrupt

        with patch.object(bench, "run", side_effect=abort):
            with self.assertRaises(KeyboardInterrupt):
                self.invoke(1, "1")
        summary = self.summary()
        self.assertFalse(summary["ok"])
        self.assertEqual(summary["error"], "interrupted")
        self.assertEqual(len(summary["batches"]), 1)
        self.assertTrue((self.output / "report.md").is_file())

    def test_multiple_rounds_refill_population_before_each_wave(self):
        self.assertEqual(self.invoke(3, "1,2", rounds="2"), 0)
        summary = self.summary()
        self.assertTrue(summary["ok"])
        self.assertEqual(self.cluster.populations, [3, 3, 3, 3])
        self.assertEqual([b["round"] for b in summary["batches"]], [1, 1, 2, 2])
        self.assertEqual([b["concurrency"] for b in summary["batches"]], [1, 2, 1, 2])
        self.assertEqual(self.cluster.live, {"foreign"})

    def test_fixed_population_excludes_cleanup_from_samples(self):
        self.assertEqual(self.invoke(3, "1,2"), 0)
        summary = self.summary()
        self.assertTrue(summary["ok"])
        self.assertTrue((self.output / "report.md").is_file())
        self.assertEqual(self.cluster.populations, [3, 3])
        self.assertEqual(self.cluster.live, {"foreign"})
        self.assertEqual([b["concurrency"] for b in summary["batches"]], [1, 2])
        for batch in summary["batches"]:
            self.assertEqual(batch["round"], 1)
            self.assertEqual(batch["population"], 3)
            self.assertEqual(len(batch["requests"]), batch["concurrency"])
            ids = {r["sandbox_id"] for r in batch["requests"]}
            self.assertEqual(len(ids), batch["concurrency"])
            self.assertNotIn("foreign", ids)
            for request in batch["requests"]:
                self.assertIsNone(request["error"])
                self.assertGreaterEqual(request["latency_ms"], 0)
            self.assertEqual(batch["errors"], 0)
            self.assertGreaterEqual(batch["ack_ms"], 0)
            self.assertGreaterEqual(batch["absent_ms"], batch["ack_ms"])

    def test_concurrent_dispatch_waits_for_actual_absence(self):
        self.cluster.barrier = threading.Barrier(2)
        self.cluster.delay_polls = 2
        self.assertEqual(self.invoke(2, "2"), 0)
        batch, = self.summary()["batches"]
        self.assertGreater(batch["absent_ms"], batch["ack_ms"])
        self.assertEqual(self.cluster.live, {"foreign"})

    def test_missing_during_kill_is_an_error_even_if_absent_afterwards(self):
        self.cluster.kill_missing = True
        self.assertEqual(self.invoke(1, "1"), 1)
        summary = self.summary()
        self.assertFalse(summary["ok"])
        batch, = summary["batches"]
        self.assertEqual(batch["errors"], 1)

    def test_unconfirmed_deletion_has_no_absence_time(self):
        self.cluster.delay_polls = 1000000
        self.assertEqual(self.invoke(1, "1", confirm_timeout="0.2"), 1)
        summary = self.summary()
        self.assertFalse(summary["ok"])
        batch, = summary["batches"]
        self.assertIsNone(batch["absent_ms"])
        self.assertEqual(batch["errors"], 1)
        self.assertIn("still present", batch["requests"][0]["confirmation_error"])
        self.assertEqual(summary["cleanup_pending"], ["owned-1"])

    def test_in_flight_lookup_can_confirm_absence_after_deadline(self):
        with patch.object(bench, "time") as clock:
            clock.monotonic.side_effect = [9.9, 10.1]
            box = SimpleNamespace(get_info=lambda: self.cluster.info("gone"))
            seen, error = bench.confirm_absence(box, SimpleNamespace(poll_interval=0.1), NotFound, 10)
        self.assertIsNone(error)
        self.assertEqual(seen, 10.1)
        self.assertEqual(self.cluster.absent_checks, 1)

    def test_expired_budget_starts_no_lookup(self):
        with patch.object(bench, "time") as clock:
            clock.monotonic.return_value = 10
            box = SimpleNamespace(get_info=lambda: self.fail("unexpected lookup"))
            seen, error = bench.confirm_absence(box, SimpleNamespace(poll_interval=0.1), NotFound, 10)
        self.assertIsNone(seen)
        self.assertIn("no lookup started", error)

    def test_wrapped_file_limit_error_keeps_errno_without_paths(self):
        cause = OSError(errno.EMFILE, "private error", "/private/file")
        error = ConnectionError("private URL")
        error.__cause__ = cause
        with patch.object(self.cluster, "create", side_effect=error):
            self.assertEqual(self.invoke(1, "1"), 1)
        label = self.summary()["error"]
        self.assertIn("EMFILE", label)
        self.assertNotIn("private", label)

    def test_quota_error_keeps_hint_without_response_body(self):
        error = RuntimeError("NO MORE RESOURCE for private tenant")
        error.status_code = 400
        with patch.object(self.cluster, "create", side_effect=error):
            self.assertEqual(self.invoke(1, "1"), 1)
        self.assertIn("HTTP 400", self.summary()["error"])
        self.assertIn("no more resource", self.summary()["error"])
        for name in ("summary.json", "report.md"):
            self.assertNotIn("private tenant", (self.output / name).read_text())

    def test_partial_setup_failure_cleans_up_successful_creates(self):
        self.cluster.fail_create = 2
        self.assertEqual(self.invoke(3, "1"), 1)
        self.assertGreaterEqual(self.cluster.attempts, 2)
        self.assertEqual(self.cluster.live, {"foreign"})

    def test_duplicate_id_aborts_before_refill(self):
        self.cluster.duplicate = True
        self.cluster.fail_create = 3  # Bound retries even when the duplicate goes unnoticed.
        self.assertEqual(self.invoke(2, "1"), 1)
        self.assertEqual(self.cluster.attempts, 2)
        self.assertEqual(self.summary()["batches"], [])
        self.assertEqual(self.cluster.live, {"foreign"})

    def test_paused_population_is_cleaned_up_without_sampling(self):
        self.cluster.state = "paused"
        self.assertEqual(self.invoke(2, "1"), 1)
        self.assertEqual(self.summary()["batches"], [])
        self.assertEqual(self.cluster.live, {"foreign"})

    def test_lookup_error_requires_retry_until_not_found(self):
        self.cluster.transient = True
        self.assertEqual(self.invoke(1, "1"), 0)
        self.assertEqual(self.cluster.absent_checks, 2)
        self.assertIsNotNone(self.summary()["batches"][0]["absent_ms"])

    def test_worker_start_failure_precedes_any_create(self):
        start = threading.Thread.start
        started = []

        def limited(thread):
            if started:
                raise RuntimeError("worker limit")
            started.append(thread)
            start(thread)

        with patch.object(threading.Thread, "start", limited):
            self.assertEqual(self.invoke(4, "2"), 1)
        self.assertEqual(self.cluster.attempts, 0)
        self.assertEqual(self.cluster.live, {"foreign"})

    def test_preview_does_not_create(self):
        self.assertEqual(self.invoke(3, "1,2", "--preview"), 0)
        self.assertEqual(self.cluster.attempts, 0)

    def test_invalid_workloads_rejected_before_creation(self):
        cases = [
            (0, "1", ()),
            (2, "3", ()),
            (2, "0", ()),
            (2, "1,x", ()),
            (2, "1", ("--poll-interval", "0.2", "--confirm-timeout", "0.2")),
            (2, "1", ("--poll-interval", "0.3", "--confirm-timeout", "0.2")),
        ]
        for population, levels, extra in cases:
            with self.subTest(population=population, levels=levels, extra=extra):
                with self.assertRaises(SystemExit) as exc:
                    self.invoke(population, levels, *extra)
                self.assertEqual(exc.exception.code, 2)
        self.assertEqual(self.cluster.attempts, 0)


if __name__ == "__main__":
    unittest.main()
