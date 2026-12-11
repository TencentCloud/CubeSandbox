#!/usr/bin/env python3
# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
"""Render Cubestor local and cross-node benchmark JSON as Markdown tables."""

from __future__ import annotations

import argparse
import json
from pathlib import Path


CONCURRENCIES = (1, 5, 10)
ALLOWED_SUITES = {"cubestor-lifecycle", "hybrid-lifecycle", "hybrid-cross-lifecycle"}


def load_result(path: str) -> dict:
    try:
        result = json.loads(Path(path).read_text())
    except (OSError, json.JSONDecodeError) as exc:
        raise ValueError(f"cannot read result {path!r}: {exc}") from exc
    if result.get("suite") not in ALLOWED_SUITES or not isinstance(
        result.get("cells"), dict
    ):
        raise ValueError(f"{path!r} is not a Cubestor lifecycle benchmark result")
    return result


def average(result: dict, section: str, concurrency: int, metric: str) -> float:
    cell = result["cells"].get(f"{section}_c{concurrency}")
    if not cell or not cell.get("summary", {}).get("valid"):
        raise ValueError(f"missing or invalid cell: {section}_c{concurrency}")
    value = cell["summary"].get("metrics", {}).get(metric, {}).get("avg")
    if not isinstance(value, (int, float)):
        raise ValueError(f"missing average for {section}_c{concurrency}.{metric}")
    return value


def has_metric(result: dict, section: str, metric: str) -> bool:
    for c in CONCURRENCIES:
        cell = result["cells"].get(f"{section}_c{c}")
        if not cell or not cell.get("summary", {}).get("valid"):
            return False
        value = cell["summary"].get("metrics", {}).get(metric, {}).get("avg")
        if not isinstance(value, (int, float)):
            return False
    return True


def table(rows: list[tuple[str, dict, str, str]]) -> list[str]:
    lines = ["| 指标 | 1 并发 | 5 并发 | 10 并发 |", "|---|---:|---:|---:|"]
    for label, result, section, metric in rows:
        values = [average(result, section, c, metric) for c in CONCURRENCIES]
        lines.append(
            "| " + label + " | " + " | ".join(f"{v:.1f} ms" for v in values) + " |"
        )
    return lines


def render(
    local: dict,
    cross: dict,
    section_prefix: str = "4",
    heading: str = "## 四、测试结果",
) -> str:
    cross_config = cross.get("config", {})
    origin = cross_config.get("origin", "c2")
    target = cross_config.get("target", "c3")

    # Prefer snapshot upload readiness from the local snapshot section; fall back
    # to cross fromsnap-cold when rendering legacy JSON files that omit it locally.
    snap_source = (
        (local, "snapshot")
        if has_metric(local, "snapshot", "snapshot_share_ms")
        else (cross, "fromsnap-cold")
    )

    sections = [
        (
            f"{section_prefix}.1 从模板启动",
            [
                ("从模板启动", local, "template", "create_ms"),
            ],
        ),
        (
            f"{section_prefix}.2 制作快照",
            [
                ("快照制作（API 返回）", snap_source[0], snap_source[1], "snapshot_ms"),
                (
                    "快照上传就绪（`remote_status=ready`）",
                    snap_source[0],
                    snap_source[1],
                    "snapshot_share_ms",
                ),
                (
                    "快照制作到上传就绪总耗时",
                    snap_source[0],
                    snap_source[1],
                    "snapshot_total_ready_ms",
                ),
            ],
        ),
        (
            f"{section_prefix}.3 从快照启动",
            [
                ("本机从快照启动", local, "fromsnap-local", "create_ms"),
                (
                    f"跨节点从快照启动（{origin} → {target}）",
                    cross,
                    "fromsnap-cold",
                    "create_ms",
                ),
            ],
        ),
        (
            f"{section_prefix}.4 暂停",
            [
                ("暂停（API 返回）", local, "pause-local", "pause_ms"),
                (
                    "暂停包上传就绪（`remote_status=ready`）",
                    local,
                    "pause-local",
                    "pause_share_ms",
                ),
                (
                    "暂停到上传就绪总耗时",
                    local,
                    "pause-local",
                    "pause_total_ready_ms",
                ),
            ],
        ),
        (
            f"{section_prefix}.5 恢复",
            [
                ("本机恢复", local, "pause-local", "resume_ms"),
                (
                    f"跨节点恢复（{origin} → {target}）",
                    cross,
                    "pause-cross",
                    "resume_ms",
                ),
            ],
        ),
    ]

    lines = [heading, "", "表格仅展示平均耗时（Avg），所有数值均以 `ms` 为单位。"]
    for subheading, rows in sections:
        lines.extend(["", f"### {subheading}", "", *table(rows)])
    return "\n".join(lines) + "\n"


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("local_json", help="cubebench_cubestor_local.py output")
    parser.add_argument("cross_json", help="cubebench_cubestor_cross_node.py output")
    parser.add_argument(
        "--section-prefix",
        default="4",
        help="section number prefix for rendered subheadings (default: 4)",
    )
    parser.add_argument(
        "--heading",
        default="## 四、测试结果",
        help="top-level Markdown heading",
    )
    parser.add_argument("--out", required=True, help="Markdown output path")
    args = parser.parse_args(argv)
    try:
        output = render(
            load_result(args.local_json),
            load_result(args.cross_json),
            section_prefix=args.section_prefix,
            heading=args.heading,
        )
    except ValueError as exc:
        parser.error(str(exc))
    Path(args.out).write_text(output)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
