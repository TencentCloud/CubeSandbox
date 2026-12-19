"""Compare in-VMM CoW samples against the perf trace for the same 20 Creates."""
import argparse
from collections import Counter, defaultdict
import json
from pathlib import Path
import re

from training_decode import profile_gfn, validate_host_page_size


def overlap(left, right):
    common = len(left & right)
    return {
        "intersection": common,
        "left_pages": len(left),
        "right_pages": len(right),
        "left_coverage": common / len(left) if left else None,
        "right_coverage": common / len(right) if right else None,
        "jaccard": common / len(left | right) if left or right else None,
    }


def profile(samples):
    return {gfn for gfn, count in Counter(gfn for pages in samples for gfn in pages).items()
            if count >= 16}


def read_samples(owners, page_size, shim_log, cubelet_log=None):
    chunks, finished, rpc = defaultdict(dict), {}, {}
    for line in shim_log.splitlines():
        if "COW_TRAINING_PAGEMAP_" not in line:
            continue
        if line.lstrip().startswith("{"):
            line = json.loads(line)["LogContent"]
        chunk = re.search(r"COW_TRAINING_PAGEMAP_RANGE (\S+) (\d+) (\[.*?\])", line)
        done = re.search(r"COW_TRAINING_PAGEMAP_DONE (\S+) (\d+) (\d+) (\d+) (\d+) (\d+)", line)
        if chunk and chunk[1] in owners:
            sid, index, ranges = chunk.groups()
            index = int(index)
            if index in chunks[sid]:
                raise ValueError(f"duplicate pagemap chunk for {sid}")
            chunks[sid][index] = json.loads(ranges)
        if done and done[1] in owners:
            sid, *fields = done.groups()
            if sid in finished:
                raise ValueError(f"duplicate pagemap sample for {sid}")
            finished[sid] = tuple(map(int, fields))
    for line in (cubelet_log or "").splitlines():
        match = re.search(r"COW_TRAINING_PAGEMAP_RPC (\S+) (\d+)", line)
        if match and match[1] in owners:
            if match[1] in rpc:
                raise ValueError(f"duplicate pagemap RPC for {match[1]}")
            rpc[match[1]] = int(match[2])
    samples, timings = {}, {}
    for sid in owners:
        if sid not in finished or (cubelet_log is not None and sid not in rpc):
            raise ValueError(f"missing sample or RPC timing for {sid}")
        host_page, scan_us, scanned, swapped, count = finished[sid]
        if host_page != page_size or swapped or scanned == 0:
            raise ValueError(f"mismatched page size, swapped pages, or empty scan for {sid}")
        parts = chunks[sid]
        if sorted(parts) != list(range((count + 31) // 32)):
            raise ValueError(f"missing pagemap chunks for {sid}")
        ranges = [item for index in sorted(parts) for item in parts[index]]
        if len(ranges) != count:
            raise ValueError(f"incorrect pagemap range count for {sid}")
        pages = set()
        for item in ranges:
            gpa, length = item["gpa"], item["length"]
            if gpa < 0 or length <= 0 or gpa % page_size or length % page_size:
                raise ValueError(f"unaligned pagemap range for {sid}")
            pages.update(profile_gfn(addr // page_size, page_size)
                         for addr in range(gpa, gpa + length, page_size))
        if not pages or len(pages) > scanned:
            raise ValueError(f"invalid pagemap page count for {sid}")
        samples[sid] = pages
        timings[sid] = {"scan_us": scan_us, "rpc_us": rpc.get(sid), "scanned_pages": scanned}

    return samples, timings


def compare(perf, shim_log, cubelet_log):
    traced = {sid: set(pages) for sid, pages in perf["pages_by_vm"].items()}
    if len(traced) != 20 or not all(traced.values()):
        raise ValueError("expected 20 non-empty perf samples")
    page_size = validate_host_page_size(perf["host_page_size"])
    samples, timings = read_samples(traced, page_size, shim_log, cubelet_log)
    pagemap_profile, perf_profile = profile(samples.values()), profile(traced.values())
    return {
        "profiles_16_of_20": overlap(pagemap_profile, perf_profile),
        "samples": {
            sid: {
                **timings[sid],
                "pagemap_vs_perf": overlap(pages, traced[sid]),
                "pagemap_vs_pagemap_profile": overlap(pages, pagemap_profile),
                "pagemap_vs_perf_profile": overlap(pages, perf_profile),
                "perf_vs_perf_profile": overlap(traced[sid], perf_profile),
                "pagemap_vs_other_19_pagemap": overlap(
                    pages, profile(other for owner, other in samples.items() if owner != sid)),
                "perf_vs_other_19_perf": overlap(
                    traced[sid], profile(other for owner, other in traced.items() if owner != sid)),
            }
            for sid, pages in samples.items()
        },
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("perf_summary", type=Path)
    parser.add_argument("shim_log", type=Path)
    parser.add_argument("cubelet_log", type=Path)
    args = parser.parse_args()
    result = compare(json.loads(args.perf_summary.read_text()),
                     args.shim_log.read_text(), args.cubelet_log.read_text())
    print(json.dumps(result, indent=2))


if __name__ == "__main__":
    main()
