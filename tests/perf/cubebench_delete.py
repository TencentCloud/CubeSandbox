# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
"""Measure concurrent SDK deletes with a fixed running population before each wave."""

import argparse
from concurrent.futures import ThreadPoolExecutor, wait
import errno
import json
import math
import os
from pathlib import Path
import signal
import sys
import tempfile
import threading
import time
import uuid


def arguments(argv):
    parser = argparse.ArgumentParser(prog="cubebench.sh delete-bench", description=__doc__)
    parser.add_argument("--population", type=int, required=True,
                        help="running sandboxes per wave (below 50, set --levels to fit the population)")
    parser.add_argument("--levels", default="1,5,10,20,50", help="comma-separated delete counts (default 1,5,10,20,50)")
    parser.add_argument("--rounds", type=int, default=3, help="waves per level (default 3)")
    parser.add_argument("--template", default=os.getenv("CUBE_TEMPLATE_ID"), help="ready template ID or alias")
    parser.add_argument("--create-workers", type=int, default=8, help="parallelism for setup and cleanup")
    parser.add_argument("--ttl", type=int, default=1800, help="sandbox idle timeout in seconds")
    parser.add_argument("--confirm-timeout", type=float, default=30,
                        help="seconds after the last response during which confirmation polls may start (default 30)")
    parser.add_argument("--poll-interval", type=float, default=0.1, help="seconds between confirmation polls")
    parser.add_argument("--output", type=Path, help="new directory for summary.json and report.md")
    parser.add_argument("--preview", action="store_true", help="print the plan without contacting CubeAPI")
    args = parser.parse_args(argv)
    try:
        args.levels = [int(x) for x in args.levels.split(",")]
    except ValueError:
        parser.error("--levels must be a comma-separated list of integers")
    if min(args.population, args.rounds, args.create_workers, args.ttl) < 1:
        parser.error("--population, --rounds, --create-workers and --ttl must be positive")
    if len(set(args.levels)) != len(args.levels) or not all(1 <= c <= args.population for c in args.levels):
        parser.error("--levels must be distinct integers from 1 to --population")
    if not all(math.isfinite(t) and t > 0 for t in (args.confirm_timeout, args.poll_interval)):
        parser.error("--confirm-timeout and --poll-interval must be finite and positive")
    if args.poll_interval >= args.confirm_timeout:
        parser.error("--poll-interval must be less than --confirm-timeout")
    if not args.preview and not args.template:
        parser.error("provide --template or CUBE_TEMPLATE_ID")
    return args


def error_label(exc):
    # Keep response bodies, URLs and local paths out of shareable reports.
    name = type(exc).__name__
    status = getattr(exc, "status_code", None)
    if isinstance(status, int):
        hint = ", no more resource" if "no more resource" in str(exc).lower() else ""
        return f"{name} (HTTP {status}{hint})"

    # The SDK's HTTP client can wrap a socket error in several exceptions.
    seen = set()
    while exc is not None and id(exc) not in seen:
        seen.add(id(exc))
        if isinstance(exc, OSError) and exc.errno in errno.errorcode:
            return f"{name} ({errno.errorcode[exc.errno]}: {os.strerror(exc.errno)})"
        exc = exc.__cause__ or exc.__context__
    return name


def start_workers(pool, count):
    # ThreadPoolExecutor starts threads lazily. Exhausting a thread limit
    # during submission could leave a queued create without a future.
    ready = threading.Event()
    try:
        for _ in range(count):
            pool.submit(ready.wait)
    finally:
        ready.set()


def kill(box):
    start = time.monotonic()
    error = None
    try:
        box.kill()
    except Exception as exc:
        error = error_label(exc)
    end = time.monotonic()
    return {"sandbox_id": box.sandbox_id, "latency_ms": (end - start) * 1000, "error": error}, end


def confirm_absence(box, args, not_found, deadline):
    """The deadline bounds poll starts. Record the actual completion time of an in-flight 404."""
    last = "no lookup started"
    while time.monotonic() < deadline:
        try:
            box.get_info()
            last = "still present"
        except not_found:
            return time.monotonic(), None
        except Exception as exc:
            last = error_label(exc)
        time.sleep(max(0, min(args.poll_interval, deadline - time.monotonic())))
    return None, f"confirmation timed out ({last})"


def measure(pool, boxes, args, not_found, round_number):
    # Release already started workers together. Keep GET traffic out of the timed deletes.
    start = []
    gate = threading.Barrier(len(boxes), action=lambda: start.append(time.monotonic()), timeout=30)

    def delete(box):
        gate.wait()
        return kill(box)

    requests, ends = zip(*pool.map(delete, boxes))
    last_ack = max(ends)

    def poll(box):
        return confirm_absence(box, args, not_found, last_ack + args.confirm_timeout)

    observations = list(pool.map(poll, boxes))
    for request, (seen, error) in zip(requests, observations):
        request["confirmation_error"] = error
        request["absent_ms"] = None if seen is None else (seen - start[0]) * 1000
    errors = sum(bool(r["error"] or r["confirmation_error"]) for r in requests)
    return {
        "round": round_number, "population": args.population, "concurrency": len(boxes),
        "requests": requests, "errors": errors, "ack_ms": (last_ack - start[0]) * 1000,
        "absent_ms": None if errors else max(r["absent_ms"] for r in requests),
    }


def run(args, result, sdk, stop):
    config = sdk.Config()
    owned = {}
    setup_workers = min(args.create_workers, args.population)

    def create():
        return sdk.Sandbox.create(
            args.template, timeout=args.ttl, config=config, metadata={"cubebench_run": result["run_id"]}
        )

    def running(box):
        # Each SDK handle caches an HTTP connection. Release it before
        # checking the next sandbox, even when the population is large.
        try:
            return box.get_info().state == "running"
        finally:
            box.close()

    def cleanup(box):
        try:
            kill(box)
            deadline = time.monotonic() + args.confirm_timeout
            _, error = confirm_absence(box, args, sdk.SandboxNotFoundError, deadline)
            return box.sandbox_id if error else None
        finally:
            box.close()

    def check_stop():
        if stop.is_set():
            raise InterruptedError

    def refill(setup):
        result["phase"] = "create"
        while len(owned) < args.population:
            check_stop()
            count = min(setup_workers, args.population - len(owned))
            # Drain the whole group even when some creates fail.
            futures = [setup.submit(create) for _ in range(count)]
            for future in futures:
                try:
                    box = future.result()
                    sid = box.sandbox_id
                    if not sid or sid in owned:
                        box.close()
                        result["error"] = "missing or duplicate sandbox ID"
                    else:
                        owned[sid] = box
                except Exception as exc:
                    result["error"] = error_label(exc)
            if result["error"]:
                return

    with ThreadPoolExecutor(setup_workers) as setup, ThreadPoolExecutor(max(args.levels)) as workers:
        start_workers(setup, setup_workers)
        start_workers(workers, max(args.levels))
        try:
            for number in range(1, args.rounds + 1):
                for level in args.levels:
                    refill(setup)
                    if result["error"]:
                        return
                    check_stop()
                    result["phase"] = "verify population"
                    checks = [setup.submit(running, box) for box in owned.values()]
                    wait(checks)
                    if not all(check.result() for check in checks):
                        result["error"] = "population contains a sandbox that is not running"
                        return
                    check_stop()
                    result["phase"] = "delete"
                    targets = list(owned.values())[:level]
                    batch = measure(workers, targets, args, sdk.SandboxNotFoundError, number)
                    result["batches"].append(batch)
                    print(f"Round {number} C{level} errors={batch['errors']}", flush=True)
                    for request in batch["requests"]:
                        if request["confirmation_error"] is None:
                            owned.pop(request["sandbox_id"]).close()
                    if batch["errors"]:
                        result["error"] = "delete or confirmation failed"
                        return
            check_stop()
            result["phase"] = "cleanup"
        finally:
            # Never list or reset the cluster. Only successful creates enter this pool.
            for box in owned.values():
                box.close()
            result["cleanup_pending"] = [sid for sid in setup.map(cleanup, owned.values()) if sid]


def markdown(result):
    rows = [
        "# CubeBench concurrent deletion", "",
        f"Run `{result['run_id']}` · {result['population']} running sandboxes before each wave",
        "", "| Round | Concurrency | Errors | SDK P50 (ms) | SDK P95 (ms) | Last response (ms) | All absent (ms) |",
        "|---:|---:|---:|---:|---:|---:|---:|",
    ]
    for batch in result["batches"]:
        c = batch["concurrency"]
        row = f"| {batch['round']} | {c} | {batch['errors']} |"
        if batch["errors"]:
            rows.append(row + " — | — | — | — |")
            continue
        times = sorted(r["latency_ms"] for r in batch["requests"])
        rows.append(row + f" {times[math.ceil(c * 0.5) - 1]:.3f} | {times[math.ceil(c * 0.95) - 1]:.3f} |"
                    f" {batch['ack_ms']:.3f} | {batch['absent_ms']:.3f} |")
    rows += ["", "SDK percentiles use nearest rank within one wave. For C1 both are the single observation.",
             "Each timed kill() opens a fresh connection because population checks close handles to cap fds.",
             "Batch times start at release. All absent includes polling for a 404 on each target."]
    if not result["ok"]:
        rows += ["", f"**Incomplete** — {result['error'] or 'cleanup failed'}. Check summary.json."]
    return "\n".join(rows) + "\n"


def main(argv=None):
    args = arguments(argv)
    if args.preview:
        print(f"Population {args.population}, levels {args.levels}, rounds {args.rounds}, "
              f"timed deletes {sum(args.levels) * args.rounds}")
        return 0
    try:
        import cubesandbox as sdk
    except ImportError:
        print("Install the CubeSandbox Python SDK with python3 -m pip install ./sdk/python", file=sys.stderr)
        return 1
    if args.output is None:
        output = Path(tempfile.mkdtemp(prefix="cubebench-delete-"))
    else:
        output = args.output
        try:
            output.mkdir(mode=0o700, parents=True, exist_ok=False)
        except OSError as exc:
            print(f"Cannot create output directory: {exc}", file=sys.stderr)
            return 1
    result = dict(run_id=uuid.uuid4().hex, population=args.population, levels=args.levels,
                  rounds=args.rounds, template=args.template, ttl=args.ttl, create_workers=args.create_workers,
                  poll_interval=args.poll_interval, confirm_timeout=args.confirm_timeout,
                  batches=[], cleanup_pending=[], phase="setup", error=None)
    print(f"Results: {output} (cubebench_run={result['run_id']})", flush=True)
    stop = threading.Event()
    previous = {s: signal.getsignal(s) for s in (signal.SIGINT, signal.SIGTERM)}

    def request_stop(signum, frame):
        signal.signal(signum, previous[signum])
        stop.set()

    try:
        for sig in previous:
            signal.signal(sig, request_stop)
        run(args, result, sdk, stop)
    except KeyboardInterrupt:
        result["error"] = result["error"] or "interrupted"
        raise
    except Exception as exc:
        result["error"] = error_label(exc)
    finally:
        for sig, handler in previous.items():
            signal.signal(sig, handler)
        if stop.is_set() and not result["error"]:
            result["error"] = "interrupted"
        result["ok"] = not (result["error"] or result["cleanup_pending"])
        if result["ok"]:
            result["phase"] = "complete"
        (output / "summary.json").write_text(json.dumps(result, indent=2) + "\n", encoding="utf-8")
        (output / "report.md").write_text(markdown(result), encoding="utf-8")
    if not result["ok"]:
        print(f"Failed during {result['phase']}: {result['error'] or 'check cleanup'} (see {output})", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
