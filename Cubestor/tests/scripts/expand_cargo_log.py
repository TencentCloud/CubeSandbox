#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""Expand a cargo test log into results.jsonl rows (suite summary + per-test)."""
from __future__ import print_function

import argparse
import json
import os
import re
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import extract_test_docs as tdocs

PAT = re.compile(r"^test\s+(\S+)\s+\.\.\.\s+(ok|FAILED|ignored|bench)", re.M)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--suite", required=True)
    ap.add_argument("--title", required=True)
    ap.add_argument("--purpose", required=True)
    ap.add_argument("--description", required=True)
    ap.add_argument("--log", required=True)
    ap.add_argument("--duration", type=float, required=True)
    ap.add_argument("--rc", type=int, required=True)
    ap.add_argument("--jsonl", required=True)
    ap.add_argument("--root", required=True)
    args = ap.parse_args()

    docs = tdocs.scan_tree(args.root)
    text = open(args.log, encoding="utf-8", errors="replace").read()
    rows = []
    seen = set()
    for m in PAT.finditer(text):
        name, st = m.group(1), m.group(2)
        if name in seen:
            continue
        seen.add(name)
        status = {"ok": "pass", "FAILED": "fail", "ignored": "skip", "bench": "skip"}[st]
        meta = tdocs.lookup(docs, name, root=args.root)
        rows.append(
            {
                "id": "%s/%s" % (args.suite, name),
                "title": name,
                "purpose": meta.get("purpose") or args.purpose,
                "description": meta.get("description") or args.description,
                "status": status,
                "duration_sec": 0.0,
                "log_path": args.log,
                "detail": "cargo status=%s" % st,
                "kind": "cargo",
                "suite": args.suite,
                "source_file": meta.get("file", ""),
                "doc_synthesized": bool(meta.get("synthesized")),
                "doc_source": meta.get("source", ""),
            }
        )
    n = len(rows)
    fail_n = sum(1 for r in rows if r["status"] == "fail")
    skip_n = sum(1 for r in rows if r["status"] == "skip")
    pass_n = sum(1 for r in rows if r["status"] == "pass")
    summary_status = "pass" if args.rc == 0 else "fail"
    rows.insert(
        0,
        {
            "id": args.suite,
            "title": args.title,
            "purpose": args.purpose,
            "description": args.description,
            "status": summary_status,
            "duration_sec": args.duration,
            "log_path": args.log,
            "detail": "exit=%d; expanded=%d tests; pass=%d fail=%d skip=%d"
            % (args.rc, n, pass_n, fail_n, skip_n),
            "kind": "cargo_suite",
            "suite": args.suite,
        },
    )
    with open(args.jsonl, "a", encoding="utf-8") as f:
        for obj in rows:
            f.write(json.dumps(obj, ensure_ascii=False) + "\n")
    print(
        "expanded suite=%s tests=%d fail=%d dur=%ss rc=%d"
        % (args.suite, n, fail_n, args.duration, args.rc)
    )
    return 1 if fail_n or args.rc else 0


if __name__ == "__main__":
    sys.exit(main())
