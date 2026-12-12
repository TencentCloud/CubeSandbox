# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
"""Offline checks for Cubestor benchmark measurement, cleanup, and reporting."""

import json
from pathlib import Path
import tempfile
import types
import unittest
from unittest.mock import patch

import cubebench_cubestor_local as bench
import cubebench_cubestor_report as report


class CubestorBenchTests(unittest.TestCase):
    def test_report_renders_all_five_sections(self):
        def result(prefix, origin="c2", target="c3"):
            cells = {}
            metrics = {
                "template": ["create_ms"],
                "snapshot": [
                    "snapshot_ms",
                    "snapshot_share_ms",
                    "snapshot_total_ready_ms",
                ],
                "fromsnap-local": ["create_ms"],
                "pause-local": [
                    "pause_ms",
                    "pause_share_ms",
                    "pause_total_ready_ms",
                    "resume_ms",
                ],
                "fromsnap-cold": [
                    "snapshot_ms",
                    "snapshot_share_ms",
                    "snapshot_total_ready_ms",
                    "create_ms",
                ],
                "pause-cross": [
                    "pause_ms",
                    "pause_share_ms",
                    "pause_total_ready_ms",
                    "resume_ms",
                ],
            }
            local_sections = {"template", "snapshot", "fromsnap-local", "pause-local"}
            for section, names in metrics.items():
                if (prefix == "local") != (section in local_sections):
                    continue
                for c in (1, 5, 10):
                    cells[f"{section}_c{c}"] = {
                        "summary": {
                            "valid": True,
                            "metrics": {n: {"avg": c} for n in names},
                        }
                    }
            return {
                "suite": "cubestor-lifecycle",
                "config": {"origin": origin, "target": target},
                "cells": cells,
            }

        rendered = report.render(result("local"), result("cross", "c2", "c3"))
        self.assertIn("### 4.1 从模板启动", rendered)
        self.assertIn("### 4.2 制作快照", rendered)
        self.assertIn("### 4.3 从快照启动", rendered)
        self.assertIn("### 4.4 暂停", rendered)
        self.assertIn("### 4.5 恢复", rendered)
        self.assertIn("| 跨节点从快照启动（c2 → c3） | 1.0 ms | 5.0 ms | 10.0 ms |", rendered)
        self.assertIn("| 跨节点恢复（c2 → c3） | 1.0 ms | 5.0 ms | 10.0 ms |", rendered)

    def test_report_falls_back_to_fromsnap_cold_for_legacy_snapshot_share(self):
        local = {
            "suite": "hybrid-lifecycle",
            "config": {"origin": "c2"},
            "cells": {
                f"{sec}_c{c}": {
                    "summary": {
                        "valid": True,
                        "metrics": {m: {"avg": float(c)} for m in ms},
                    }
                }
                for sec, ms in (
                    ("template", ["create_ms"]),
                    ("snapshot", ["snapshot_ms"]),
                    ("fromsnap-local", ["create_ms"]),
                    (
                        "pause-local",
                        [
                            "pause_ms",
                            "pause_share_ms",
                            "pause_total_ready_ms",
                            "resume_ms",
                        ],
                    ),
                )
                for c in (1, 5, 10)
            },
        }
        cross = {
            "suite": "hybrid-cross-lifecycle",
            "config": {"origin": "c2", "target": "c3"},
            "cells": {
                f"{sec}_c{c}": {
                    "summary": {
                        "valid": True,
                        "metrics": {m: {"avg": float(c * 10)} for m in ms},
                    }
                }
                for sec, ms in (
                    (
                        "fromsnap-cold",
                        [
                            "snapshot_ms",
                            "snapshot_share_ms",
                            "snapshot_total_ready_ms",
                            "create_ms",
                        ],
                    ),
                    ("pause-cross", ["resume_ms"]),
                )
                for c in (1, 5, 10)
            },
        }
        rendered = report.render(local, cross, section_prefix="5", heading="## 五、NBD")
        self.assertIn("### 5.2 制作快照", rendered)
        self.assertIn(
            "| 快照上传就绪（`remote_status=ready`） | 10.0 ms | 50.0 ms | 100.0 ms |",
            rendered,
        )

    def test_resolve_node_by_name_and_ip(self):
        nodes = {"c1": "10.0.0.1", "c2": "10.0.0.2", "c3": "10.0.0.3"}
        self.assertEqual(bench.resolve_node("c2", nodes), ("c2", "10.0.0.2"))
        self.assertEqual(bench.resolve_node("10.0.0.3", nodes), ("c3", "10.0.0.3"))
        self.assertEqual(bench.resolve_node("10.0.0.9", {}), ("10.0.0.9", "10.0.0.9"))
        with self.assertRaises(ValueError):
            bench.resolve_node("missing", nodes)

    def test_parse_section_warmups(self):
        self.assertEqual(
            bench.parse_section_warmups(["template=1", "fromsnap-local=2"]),
            {"template": 1, "fromsnap-local": 2},
        )
        with self.assertRaises(ValueError):
            bench.parse_section_warmups(["unknown=1"])
        with self.assertRaises(ValueError):
            bench.parse_section_warmups(["template=-1"])

    def test_summarize_valid_and_invalid_cells(self):
        rows = [{"create_ms": n} for n in range(1, 11)]
        summary = bench.summarize(rows, 10)
        self.assertTrue(summary["valid"])
        self.assertEqual(summary["metrics"]["create_ms"]["avg"], 5.5)
        self.assertEqual(summary["metrics"]["create_ms"]["p95"], 10)
        self.assertFalse(bench.summarize(rows[:5], 10)["valid"])
        rows[-1]["cleanup_errors"] = ["delete failed"]
        self.assertIsNone(bench.summarize(rows, 10)["metrics"]["create_ms"]["avg"])

    def test_restore_only_changed_nodes_on_partial_failure(self):
        calls = []

        def isolate(ip, on):
            calls.append((ip, on))
            if ip == "10.0.0.2" and on:
                raise RuntimeError("isolate failed")

        nodes = {
            "a": "10.0.0.1",
            "b": "10.0.0.2",
            "c": "10.0.0.3",
            "d": "10.0.0.4",
        }
        with (
            patch.object(bench, "isolated_ips", return_value={"10.0.0.4"}),
            patch.object(bench, "isolate_ip", side_effect=isolate),
        ):
            with self.assertRaises(RuntimeError):
                with bench.target_only("10.0.0.3", True, nodes):
                    self.fail("partial failure should not enter body")
        self.assertEqual(
            calls,
            [
                ("10.0.0.1", True),
                ("10.0.0.2", True),
                ("10.0.0.1", False),
                ("10.0.0.2", False),
            ],
        )

    def test_cleanup_waits_for_remote_settled_before_delete_snapshot(self):
        events = []
        sdk = types.SimpleNamespace(
            delete_snapshot=lambda sid: events.append(("delete", sid))
        )
        b = bench.Bench(
            types.SimpleNamespace(template="tpl", origin_ip="10.0.0.2"), {}
        )
        row = {}
        with (
            patch.object(
                bench,
                "wait_remote_settled",
                side_effect=lambda sid: events.append(("settle", sid)),
            ),
            patch.object(bench, "Sandbox", sdk),
        ):
            b.cleanup(row, snapshots=["snap-1"])
        self.assertEqual(events, [("settle", "snap-1"), ("delete", "snap-1")])
        self.assertNotIn("cleanup_errors", row)

    def test_wait_snapshot_ready_and_failure(self):
        row = {"snapshot_ms": 200.0}
        states = iter(
            [
                {"status": "ready", "backend": "cubestor", "remote_status": "inprogress"},
                {"status": "ready", "backend": "cubestor", "remote_status": "ready"},
            ]
        )
        with (
            patch.object(bench, "snap_row", side_effect=lambda _: next(states)),
            patch.object(bench.time, "sleep", return_value=None),
        ):
            bench.wait_snapshot_remote_ready("snap-1", row)
        self.assertIn("snapshot_share_ms", row)
        self.assertIn("snapshot_total_ready_ms", row)

        with patch.object(
            bench,
            "snap_row",
            return_value={"status": "ready", "backend": "cubestor", "remote_status": "failed"},
        ):
            with self.assertRaises(RuntimeError):
                bench.wait_snapshot_remote_ready("snap-2", {"snapshot_ms": 100.0})

    def test_snapshot_batch_completes_setup_before_snapshots_and_records_share(self):
        created, killed, deleted = [], [], []

        def create_on(node_ip=None):
            idx = len(created)
            created.append(idx)

            def snap(**kwargs):
                self.assertEqual(len(created), 5)
                return types.SimpleNamespace(snapshot_id=f"s{idx}")

            return types.SimpleNamespace(
                sandbox_id=f"sb{idx}",
                create_snapshot=snap,
                kill=lambda: killed.append(idx),
            )

        def fake_wait(sid, row):
            row["snapshot_share_ms"] = 100.0
            row["snapshot_total_ready_ms"] = round(row["snapshot_ms"] + 100.0, 1)

        b = bench.Bench(
            types.SimpleNamespace(template="tpl", origin_ip="10.0.0.2"), {}
        )
        with (
            patch.object(b, "create_on", side_effect=create_on),
            patch.object(bench, "wait_snapshot_remote_ready", side_effect=fake_wait),
            patch.object(bench, "wait_remote_settled", return_value=None),
            patch.object(
                bench,
                "Sandbox",
                types.SimpleNamespace(delete_snapshot=lambda sid: deleted.append(sid)),
            ),
        ):
            rows = b.snapshot_batch(5)
        self.assertEqual(len(rows), 5)
        self.assertTrue(all("snapshot_share_ms" in r for r in rows))
        self.assertEqual(sorted(killed), [0, 1, 2, 3, 4])
        self.assertEqual(sorted(deleted), ["s0", "s1", "s2", "s3", "s4"])

    def test_pause_batch_skips_resume_when_pause_fails(self):
        connect_calls = []

        def make_sb(idx):
            def pause(**kwargs):
                if idx == 1:
                    raise RuntimeError("pause error")

            return types.SimpleNamespace(
                sandbox_id=f"sb{idx}",
                pause=pause,
                kill=lambda: None,
            )

        idx_iter = iter([0, 1])
        b = bench.Bench(
            types.SimpleNamespace(
                template="tpl",
                origin_ip="10.0.0.2",
                target_ip="10.0.0.3",
                allow_node_isolation=True,
            ),
            {"c2": "10.0.0.2", "c3": "10.0.0.3"},
        )
        with (
            patch.object(b, "create_on", side_effect=lambda: make_sb(next(idx_iter))),
            patch.object(bench, "wait_pause_remote_ready", return_value=None),
            patch.object(
                bench,
                "Sandbox",
                types.SimpleNamespace(
                    connect=lambda sid: connect_calls.append(sid)
                ),
            ),
        ):
            rows = b.pause_batch(2, cross=True)
        self.assertEqual(connect_calls, [])
        self.assertTrue(all(r.get("error") for r in rows))

    def test_fromsnap_cold_forces_zero_warmups(self):
        with tempfile.TemporaryDirectory() as tmp:
            out = Path(tmp) / "out.json"
            args = types.SimpleNamespace(
                template="tpl",
                origin="c2",
                origin_ip="10.0.0.2",
                target="c3",
                target_ip="10.0.0.3",
                samples=2,
                warmups=3,
                section_warmups={"fromsnap-cold": 2},
                round_gap=0,
                allow_node_isolation=False,
                out=str(out),
            )
            b = bench.Bench(args, {"c2": "10.0.0.2", "c3": "10.0.0.3"})
            result = {"cells": {}}
            with patch.object(
                b,
                "sample",
                side_effect=lambda section, source: {
                    "create_ms": 10.0,
                    "snapshot_ms": 5.0,
                    "snapshot_share_ms": 20.0,
                    "snapshot_total_ready_ms": 25.0,
                },
            ):
                b.cell("fromsnap-cold", 1, result)
            cell = result["cells"]["fromsnap-cold_c1"]
            self.assertEqual(cell["warmups"], [])
            self.assertEqual(len(cell["rows"]), 2)
            self.assertTrue(cell["summary"]["valid"])
            saved = json.loads(out.read_text())
            self.assertIn("fromsnap-cold_c1", saved["cells"])


if __name__ == "__main__":
    unittest.main()
