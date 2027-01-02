"""Compare two local regular-file snapshot mappings on one Linux host."""
import argparse
import json
import os
import re
import stat
from pathlib import Path

HEADER = re.compile(
    r"^([0-9a-fA-F]+)-([0-9a-fA-F]+) [r-][w-][x-][ps] "
    r"([0-9a-fA-F]+) ([0-9a-fA-F]+):([0-9a-fA-F]+) (\d+)(?:\s|$)"
)
FIELDS = ("Rss", "Pss", "Anonymous")


def merge(intervals):
    result = []
    for start, end in sorted(intervals):
        if result and start <= result[-1][1]:
            result[-1] = result[-1][0], max(end, result[-1][1])
        else:
            result.append((start, end))
    return result


def parse(lines, identity):
    """Select by device and inode, never by potentially ambiguous path."""
    if identity[-1] <= 0:
        raise ValueError("a file inode is required")
    ranges, records = [], []
    current = None
    for line in lines:
        match = HEADER.match(line)
        if match:
            current = None
            lo, hi, offset, major, minor = (int(x, 16) for x in match.groups()[:5])
            if hi <= lo:
                raise ValueError("invalid mapping bounds")
            if (major, minor, int(match[6])) == identity:
                ranges.append((offset, offset + hi - lo))
                current = {}
                records.append(current)
        elif re.match(r"^[0-9a-fA-F]+-", line):
            raise ValueError("malformed mapping header")
        elif current is not None:
            name, _, value = line.partition(":")
            if name in FIELDS:
                if name in current or not re.fullmatch(r"\s*\d+\s+kB\s*", value):
                    raise ValueError("invalid smaps counter")
                current[name] = int(value.split()[0])
    if not ranges:
        raise ValueError("snapshot mapping missing; verify PID and file identity")
    if any(records) and not all(len(row) == len(FIELDS) for row in records):
        raise ValueError("incomplete smaps counters")
    if any(records):
        for row in records:
            if max(row["Anonymous"], row["Pss"]) > row["Rss"]:
                raise ValueError("smaps counter exceeds Rss")
    spans = merge(ranges)
    info = {"mapped_unique_bytes": sum(b - a for a, b in spans),
            "vmas": len(records), "smaps_kib": None}
    if any(records):
        info["smaps_kib"] = {k: sum(row[k] for row in records) for k in FIELDS}
    return identity, spans, info


def compare(left, right):
    key, a, first = left
    other, b, second = right
    i = j = overlap = 0
    while i < len(a) and j < len(b):
        overlap += max(0, min(a[i][1], b[j][1]) - max(a[i][0], b[j][0]))
        if a[i][1] <= b[j][1]:
            i += 1
        else:
            j += 1
    common = overlap if key == other else 0
    # For stable regular-file mappings, both processes must have resident
    # non-anonymous bytes for the same offset to contribute. Aliases and
    # unrelated offsets can inflate this cap, never identify shared pages.
    counters = [side.get("smaps_kib") for side in (first, second)]
    cap = None
    if all(row is not None for row in counters):
        cap = min(common, *((row["Rss"] - row["Anonymous"]) * 1024
                            for row in counters))
    return {"left": first, "right": second, "same_file": key == other,
            "offset_overlap_bytes": overlap,
            "same_file_overlap_bytes": common,
            "resident_file_overlap_upper_bytes": cap}


def file_key(path):
    st = path.stat()
    if not stat.S_ISREG(st.st_mode):
        raise ValueError("expected a regular snapshot file")
    return os.major(st.st_dev), os.minor(st.st_dev), st.st_ino


def read_pair(pids, files, counters):
    if min(pids) <= 0 or pids[0] == pids[1]:
        raise ValueError("provide two distinct positive VMM PIDs")
    proc = [Path("/proc") / str(pid) for pid in pids]

    def identities():
        # Field 22 follows the parenthesized comm (which may contain ')').
        return [((p / "stat").read_bytes().rsplit(b")", 1)[1].split()[19],
                 file_key(f)) for p, f in zip(proc, files)]

    before = identities()
    # Linux exposes /proc/<tid> too. Two threads can share one address space.
    for pid, root in zip(pids, proc):
        with (root / "status").open("rb") as status:
            tgid = next((line.split()[1] for line in status
                         if line.startswith(b"Tgid:")), None)
        if tgid is None or int(tgid) != pid:
            raise ValueError("expected a process leader PID, not a thread ID")
    samples = []
    for p, (_, key) in zip(proc, before):
        with (p / ("smaps" if counters else "maps")).open(errors="replace") as stream:
            sample = parse(stream, key)
        if counters and sample[2]["smaps_kib"] is None:
            raise ValueError("smaps counters unavailable")
        samples.append(sample)
    if before != identities():
        raise ValueError("process or snapshot changed during sampling")
    return compare(*samples)


if __name__ == "__main__":
    cli = argparse.ArgumentParser(description=__doc__)
    cli.add_argument("pids", nargs=2, type=int, metavar="PID")
    cli.add_argument("snapshot", type=Path)
    cli.add_argument("--second-snapshot", type=Path)
    cli.add_argument("--smaps", action="store_true", help="also sample resident memory")
    args = cli.parse_args()
    try:
        result = read_pair(args.pids, [args.snapshot, args.second_snapshot or args.snapshot],
                           args.smaps)
    except (OSError, ValueError, IndexError) as error:
        cli.error(str(error))
    print(json.dumps(result, indent=2))
