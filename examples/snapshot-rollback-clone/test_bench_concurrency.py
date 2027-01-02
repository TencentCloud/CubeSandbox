#!/usr/bin/env python3
# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
"""Offline unit tests for examples/snapshot-rollback-clone/bench_*.py."""

import importlib.util
import io
import sys
import types
import unittest
from pathlib import Path
from unittest.mock import patch

BENCH_DIR = Path(__file__).resolve().parent


def load_bench_module(name: str):
    fake_sdk = types.ModuleType("cubesandbox")
    fake_sdk.Sandbox = types.SimpleNamespace()
    fake_env = types.ModuleType("env")
    fake_env.TEMPLATE_ID = "tpl-test"
    with patch.dict(sys.modules, {"cubesandbox": fake_sdk, "env": fake_env}):
        spec = importlib.util.spec_from_file_location(name, BENCH_DIR / f"{name}.py")
        mod = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(mod)
    return mod


class FakeSandbox:
    def __init__(
        self,
        sandbox_id: str,
        *,
        kill_exc=None,
        clone_result=None,
        clone_exc=None,
        snap_exc=None,
        pause_exc=None,
        resume_exc=None,
        rollback_exc=None,
        events=None,
    ):
        self.sandbox_id = sandbox_id
        self._kill_exc = kill_exc
        self._clone_result = clone_result or []
        self._clone_exc = clone_exc
        self._snap_exc = snap_exc
        self._pause_exc = pause_exc
        self._resume_exc = resume_exc
        self._rollback_exc = rollback_exc
        self._events = events if events is not None else []
        self.killed = False

    def run_code(self, code: str):
        self._events.append(("run_code", self.sandbox_id))
        return types.SimpleNamespace(error=None)

    def create_snapshot(self):
        self._events.append(("snapshot", self.sandbox_id))
        if self._snap_exc is not None:
            raise self._snap_exc
        return types.SimpleNamespace(snapshot_id=f"snap-{self.sandbox_id}")

    def clone(self, *, n: int, concurrency: int):
        self._events.append(("clone", self.sandbox_id, n, concurrency))
        if self._clone_exc is not None:
            raise self._clone_exc
        return self._clone_result

    def pause(self):
        self._events.append(("pause", self.sandbox_id))
        if self._pause_exc is not None:
            raise self._pause_exc

    def resume(self):
        self._events.append(("resume", self.sandbox_id))
        if self._resume_exc is not None:
            raise self._resume_exc

    def rollback(self, checkpoint_id: str):
        self._events.append(("rollback", self.sandbox_id, checkpoint_id))
        if self._rollback_exc is not None:
            raise self._rollback_exc

    def kill(self):
        self._events.append(("kill", self.sandbox_id))
        if self._kill_exc is not None:
            raise self._kill_exc
        self.killed = True


class BenchConcurrencyTests(unittest.TestCase):
    def test_clone_cleanup_error_raises_and_preserves_primary(self):
        mod = load_bench_module("bench_clone_concurrency")
        clone_sb = FakeSandbox("sb-clone", kill_exc=RuntimeError("kill clone failed"))
        src_sb = FakeSandbox("sb-src", clone_result=[clone_sb])
        with (
            patch.object(mod.Sandbox, "create", return_value=src_sb, create=True),
            self.assertRaisesRegex(RuntimeError, "cleanup failed: kill sb-clone"),
        ):
            mod.run_round(1, 1, 0)

        src_fail = FakeSandbox(
            "sb-src",
            clone_exc=RuntimeError("clone boom"),
            kill_exc=RuntimeError("kill src failed"),
        )
        stderr = io.StringIO()
        with (
            patch.object(mod.Sandbox, "create", return_value=src_fail, create=True),
            patch("sys.stderr", stderr),
            self.assertRaisesRegex(RuntimeError, "clone boom"),
        ):
            mod.run_round(1, 1, 0)
        self.assertIn("WARN: cleanup failed: kill sb-src", stderr.getvalue())

    def test_create_prepare_snapshot_and_warmup_do_not_swallow_cleanup(self):
        mod = load_bench_module("bench_create_concurrency")
        deleted = []
        src_sb = FakeSandbox("sb-prep", kill_exc=RuntimeError("prep kill failed"))
        with (
            patch.object(mod.Sandbox, "create", return_value=src_sb, create=True),
            patch.object(mod.Sandbox, "delete_snapshot", side_effect=deleted.append, create=True),
            self.assertRaisesRegex(RuntimeError, "cleanup failed: kill sb-prep"),
        ):
            mod.prepare_snapshot()
        self.assertEqual(deleted, ["snap-sb-prep"])

        # Warm-up kill failure must abort before measured rounds and still delete the snapshot.
        deleted.clear()
        warmup_sb = FakeSandbox("sb-warm", kill_exc=RuntimeError("warmup kill failed"))
        args = types.SimpleNamespace(concurrency=1, rounds=2, settle_secs=0.0, no_header=True)
        with (
            patch.object(mod, "parse_args", return_value=args),
            patch.object(mod, "prepare_snapshot", return_value="snap-1"),
            patch.object(mod.Sandbox, "create", return_value=warmup_sb, create=True),
            patch.object(mod.Sandbox, "delete_snapshot", side_effect=deleted.append, create=True),
            patch.object(mod, "run_round", side_effect=AssertionError("measured rounds must not run")),
            self.assertRaisesRegex(RuntimeError, "warmup kill failed"),
        ):
            mod.main()
        self.assertEqual(deleted, ["snap-1"])

        # Round cleanup error fails the round.
        sb = FakeSandbox("sb-0", kill_exc=RuntimeError("round kill failed"))
        with (
            patch.object(mod.Sandbox, "create", return_value=sb, create=True),
            self.assertRaisesRegex(RuntimeError, "cleanup failed: kill sb-0"),
        ):
            mod.run_round("snap-1", 1)

    def test_pause_resume_cleanup_raises_and_preserves_primary(self):
        mod = load_bench_module("bench_pause_resume_concurrency")
        sb = FakeSandbox("sb-pr", kill_exc=RuntimeError("direct kill failed"))
        with (
            patch.object(mod.Sandbox, "create", return_value=sb, create=True),
            patch.object(
                mod.Sandbox,
                "connect",
                side_effect=RuntimeError("connect failed"),
                create=True,
            ),
            self.assertRaisesRegex(RuntimeError, "cleanup failed: sb-pr"),
        ):
            mod.run_round(1)

        sb_primary = FakeSandbox(
            "sb-pr2",
            pause_exc=RuntimeError("pause boom"),
            kill_exc=RuntimeError("direct kill failed"),
        )
        stderr = io.StringIO()
        with (
            patch.object(mod.Sandbox, "create", return_value=sb_primary, create=True),
            patch.object(
                mod.Sandbox,
                "connect",
                side_effect=RuntimeError("connect failed"),
                create=True,
            ),
            patch("sys.stderr", stderr),
            self.assertRaisesRegex(RuntimeError, "pause boom"),
        ):
            mod.run_round(1)
        self.assertIn("WARN: cleanup also failed:", stderr.getvalue())

    def test_rollback_dirties_outside_measured_window_and_checks_cleanup(self):
        mod = load_bench_module("bench_rollback_concurrency")
        events = []
        sb = FakeSandbox("sb-rb", events=events)
        clocks = iter([10.0, 10.5])

        def fake_monotonic():
            val = next(clocks)
            events.append(("clock", val))
            return val

        with (
            patch.object(mod.Sandbox, "create", return_value=sb, create=True),
            patch.object(mod.Sandbox, "delete_snapshot", return_value=None, create=True),
            patch.object(mod.time, "monotonic", side_effect=fake_monotonic),
        ):
            res = mod.run_round(1, 16)
        self.assertAlmostEqual(res["wall_ms"], 500.0)
        run_code_idx = next(i for i, e in enumerate(events) if e[0] == "run_code")
        start_clock_idx = next(i for i, e in enumerate(events) if e == ("clock", 10.0))
        rollback_idx = next(i for i, e in enumerate(events) if e[0] == "rollback")
        self.assertLess(run_code_idx, start_clock_idx)
        self.assertLess(start_clock_idx, rollback_idx)

        sb_leak = FakeSandbox("sb-rb-leak", kill_exc=RuntimeError("kill failed"))
        with (
            patch.object(mod.Sandbox, "create", return_value=sb_leak, create=True),
            patch.object(mod.Sandbox, "delete_snapshot", return_value=None, create=True),
            self.assertRaisesRegex(RuntimeError, "cleanup failed: kill sb-rb-leak"),
        ):
            mod.run_round(1, 0)

    def test_snapshot_concurrency_cleanup_failure_raises(self):
        mod = load_bench_module("bench_snapshot_concurrency")
        sb = FakeSandbox("sb-sc")
        with (
            patch.object(mod.Sandbox, "create", return_value=sb, create=True),
            patch.object(
                mod.Sandbox,
                "delete_snapshot",
                side_effect=RuntimeError("delete snap failed"),
                create=True,
            ),
            self.assertRaisesRegex(RuntimeError, "cleanup failed: delete snapshot snap-sb-sc"),
        ):
            mod.run_round(1)

    def test_snapshot_dirty_partial_and_empty_dirty_bytes_and_cleanup(self):
        mod = load_bench_module("bench_snapshot_dirty")
        args = types.SimpleNamespace(dirty_mb=10, rounds=3, settle_secs=0.0, no_header=True)
        # Partial availability averages only valid (>= 0) rounds.
        stdout = io.StringIO()
        stderr = io.StringIO()
        rounds = iter([
            {"snap_ms": 10.0, "create_ms": 5.0, "dirty_bytes": -1},
            {"snap_ms": 12.0, "create_ms": 6.0, "dirty_bytes": 10 * 1024 * 1024},
            {"snap_ms": 14.0, "create_ms": 7.0, "dirty_bytes": 20 * 1024 * 1024},
        ])
        with (
            patch.object(mod, "parse_args", return_value=args),
            patch.object(mod, "run_round", side_effect=lambda _: next(rounds)),
            patch.object(mod.time, "sleep", return_value=None),
            patch("sys.stdout", stdout),
            patch("sys.stderr", stderr),
        ):
            mod.main()
        cols = stdout.getvalue().strip().split()
        self.assertEqual(cols[1], "15.0")
        self.assertIn("2/3 rounds; averaging valid samples only", stderr.getvalue())

        # Complete unavailability reports -1.0 without claiming to average valid samples.
        stdout = io.StringIO()
        stderr = io.StringIO()
        empty_rounds = iter([
            {"snap_ms": 10.0, "create_ms": 5.0, "dirty_bytes": -1},
            {"snap_ms": 12.0, "create_ms": 6.0, "dirty_bytes": -1},
            {"snap_ms": 14.0, "create_ms": 7.0, "dirty_bytes": -1},
        ])
        with (
            patch.object(mod, "parse_args", return_value=args),
            patch.object(mod, "run_round", side_effect=lambda _: next(empty_rounds)),
            patch.object(mod.time, "sleep", return_value=None),
            patch("sys.stdout", stdout),
            patch("sys.stderr", stderr),
        ):
            mod.main()
        cols = stdout.getvalue().strip().split()
        self.assertEqual(cols[1], "-1.0")
        self.assertIn("unavailable for all 3 rounds", stderr.getvalue())
        self.assertNotIn("averaging valid samples", stderr.getvalue())

        # Snapshot delete cleanup failure in run_round raises RuntimeError.
        created = iter([
            FakeSandbox("sb-1"),
            FakeSandbox("sb-a"),
            FakeSandbox("sb-2"),
        ])
        with (
            patch.object(mod.Sandbox, "create", side_effect=lambda **_: next(created), create=True),
            patch.object(
                mod.Sandbox,
                "delete_snapshot",
                side_effect=RuntimeError("snap delete failed"),
                create=True,
            ),
            patch.object(mod, "grep_snapshot_bytes", return_value=-1),
            self.assertRaisesRegex(RuntimeError, "cleanup failed: delete snapshot snap-sb-1"),
        ):
            mod.run_round(0)


if __name__ == "__main__":
    unittest.main()
