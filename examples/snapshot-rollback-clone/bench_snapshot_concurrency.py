# Copyright (c) 2024 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
"""
bench_snapshot_concurrency.py — Snapshot creation latency benchmark (single tier).

Creates `concurrency` sandboxes, triggers create_snapshot() on all of them
concurrently, and reports wall time + per-snapshot amortized time over N rounds.

This script provides the mechanism for ONE concurrency tier per invocation,
mirroring cube-bench. Sweep multiple tiers by invoking it repeatedly, e.g.:

    python bench_snapshot_concurrency.py -c 1
    python bench_snapshot_concurrency.py -c 5
    python bench_snapshot_concurrency.py -c 10
"""

import argparse
import math
import statistics
import sys
import threading
import time
from concurrent.futures import ThreadPoolExecutor, as_completed

from cubesandbox import Sandbox
from env import TEMPLATE_ID


def parse_args():
    p = argparse.ArgumentParser(description=__doc__,
                                formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("-c", "--concurrency", type=int, default=1,
                   help="number of concurrent snapshot requests (default: 1)")
    p.add_argument("-n", "--rounds", type=int, default=5,
                   help="measured rounds after warm-up (default: 5)")
    p.add_argument("-s", "--settle-secs", type=float, default=1.0,
                   help="sleep seconds between rounds (default: 1.0)")
    p.add_argument("--no-header", action="store_true",
                   help="suppress the table header (useful when sweeping)")
    return p.parse_args()


def run_round(concurrency: int) -> dict:
    sandboxes = []
    snap_ids = []
    lock = threading.Lock()

    def _snap_one(sb):
        sid = sb.create_snapshot().snapshot_id
        with lock:
            snap_ids.append(sid)
        return sid

    try:
        for _ in range(concurrency):
            sandboxes.append(Sandbox.create(template=TEMPLATE_ID))

        t0 = time.monotonic()
        if concurrency == 1:
            _snap_one(sandboxes[0])
        else:
            with ThreadPoolExecutor(max_workers=concurrency) as pool:
                futures = [pool.submit(_snap_one, sb) for sb in sandboxes]
                for fut in as_completed(futures):
                    fut.result()
        wall_ms = (time.monotonic() - t0) * 1000
    finally:
        primary_failed = sys.exc_info()[0] is not None
        cleanup_errors = []
        for sb in sandboxes:
            try:
                sb.kill()
            except Exception as exc:  # noqa: BLE001 - cleanup must attempt every sandbox
                cleanup_errors.append(f"kill {sb.sandbox_id}: {exc}")
        for sid in snap_ids:
            try:
                Sandbox.delete_snapshot(sid)
            except Exception as exc:  # noqa: BLE001 - cleanup must attempt every snapshot
                cleanup_errors.append(f"delete snapshot {sid}: {exc}")
        if cleanup_errors:
            msg = "cleanup failed: " + "; ".join(cleanup_errors)
            if not primary_failed:
                raise RuntimeError(msg)
            print(f"WARN: {msg}", file=sys.stderr)

    return {"wall_ms": wall_ms, "per_ms": wall_ms / concurrency}


def percentile(data: list, p: float) -> float:
    s = sorted(data)
    k = math.ceil(len(s) * p / 100.0) - 1
    return s[max(0, min(k, len(s) - 1))]


def main():
    args = parse_args()

    if not args.no_header:
        print(f"{'concurrency':>11}  {'rounds':>6}  {'wall_avg':>10}  {'wall_min':>10}  "
              f"{'wall_p95':>10}  {'wall_max':>10}  {'per_avg':>10}")
        print("-" * 90)

    # warm-up
    run_round(args.concurrency)
    time.sleep(args.settle_secs)

    walls, pers = [], []
    for _ in range(args.rounds):
        r = run_round(args.concurrency)
        walls.append(r["wall_ms"])
        pers.append(r["per_ms"])
        time.sleep(args.settle_secs)

    print(
        f"{args.concurrency:>11}  {args.rounds:>6}  "
        f"{statistics.mean(walls):>10.1f}  {min(walls):>10.1f}  "
        f"{percentile(walls, 95):>10.1f}  {max(walls):>10.1f}  "
        f"{statistics.mean(pers):>10.1f}"
    )
    sys.stdout.flush()


if __name__ == "__main__":
    main()
