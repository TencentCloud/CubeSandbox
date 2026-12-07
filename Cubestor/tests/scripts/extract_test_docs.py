#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""Resolve human-readable purpose text for Rust #[test] functions.

Priority:
1. tests/scripts/test_purposes.zh.json (curated Chinese)
2. Preceding /// rustdoc in source
3. Readable English paraphrase of the snake_case name (never token soup)
"""
from __future__ import print_function

import argparse
import json
import os
import re
import sys

TEST_ATTR = re.compile(r"^\s*#\[(?:[^\]]*::)?test[^\]]*\]\s*$")
FN_NAME = re.compile(
    r"^\s*(?:pub(?:\([^)]*\))?\s+)?(?:async\s+)?fn\s+([A-Za-z0-9_]+)\s*[<(]"
)
DOC_LINE = re.compile(r"^\s*///\s?(.*)$")
MOD_START = re.compile(r"^\s*(?:pub\s+)?mod\s+([A-Za-z0-9_]+)\s*\{")

_CATALOG_CACHE = {}


def _catalog_path(root):
    return os.path.join(root, "tests", "scripts", "test_purposes.zh.json")


def load_catalog(root):
    path = _catalog_path(root)
    if path in _CATALOG_CACHE:
        return _CATALOG_CACHE[path]
    data = {}
    if os.path.isfile(path):
        with open(path, encoding="utf-8") as f:
            raw = json.load(f)
        for k, v in raw.items():
            if k.startswith("_") or not isinstance(v, str):
                continue
            data[k] = v.strip()
            short = k.rsplit("::", 1)[-1]
            data.setdefault(short, v.strip())
    _CATALOG_CACHE[path] = data
    return data


def english_phrase(fn_name):
    """Last-resort readable English — spaces, not bullet tokens."""
    name = fn_name[5:] if fn_name.startswith("test_") else fn_name
    return name.replace("_", " ")


def _brace_delta(line):
    code = line.split("//")[0]
    code = re.sub(r'"(?:\\.|[^"\\])*"', '""', code)
    code = re.sub(r"'(?:\\.|[^'\\])*'", "''", code)
    return code.count("{") - code.count("}")


def scan_file(path):
    try:
        lines = open(path, encoding="utf-8", errors="replace").read().splitlines()
    except OSError:
        return {}

    results = {}
    depth = 0
    mod_stack = []
    i = 0
    while i < len(lines):
        line = lines[i]
        ms = MOD_START.match(line)
        if ms:
            mod_stack.append((depth + 1, ms.group(1)))

        if TEST_ATTR.match(line):
            docs = []
            j = i - 1
            while j >= 0:
                prev = lines[j]
                dm = DOC_LINE.match(prev)
                if dm:
                    docs.append(dm.group(1))
                    j -= 1
                    continue
                if prev.strip() == "" or prev.strip().startswith("#["):
                    j -= 1
                    continue
                if prev.strip().startswith("//"):
                    j -= 1
                    continue
                break
            docs = list(reversed(docs))

            fn = None
            for k in range(i + 1, min(i + 10, len(lines))):
                fm = FN_NAME.match(lines[k])
                if fm:
                    fn = fm.group(1)
                    break
                if lines[k].strip().startswith("#[") or lines[k].strip() == "":
                    continue
                break

            if fn:
                active = [name for enter_d, name in mod_stack if enter_d <= depth]
                purpose = " ".join(d.strip() for d in docs if d.strip()).strip()
                entry = {
                    "name": fn,
                    "purpose": purpose,
                    "description": purpose,
                    "file": path,
                    "module": "::".join(active),
                    "synthesized": not bool(purpose),
                    "source": "rustdoc" if purpose else "missing",
                }
                results[fn] = entry
                if active:
                    results["::".join(active + [fn])] = entry
                    results["::".join(active + ["tests", fn])] = entry

        delta = _brace_delta(line)
        new_depth = depth + delta
        if delta < 0:
            mod_stack = [(d, n) for d, n in mod_stack if d <= new_depth]
        depth = max(0, new_depth)
        i += 1
    return results


def scan_tree(root):
    docs = {}
    for base_name in ("src", "tests"):
        base = os.path.join(root, base_name)
        if not os.path.isdir(base):
            continue
        for dirpath, _, files in os.walk(base):
            for fn in files:
                if not fn.endswith(".rs"):
                    continue
                path = os.path.join(dirpath, fn)
                rel = os.path.relpath(path, root)
                for key, entry in scan_file(path).items():
                    e = dict(entry)
                    e["file"] = rel
                    old = docs.get(key)
                    if not old or (old.get("synthesized") and not e.get("synthesized")):
                        docs[key] = e
                    elif (not old.get("synthesized")) and e.get("synthesized"):
                        pass
                    elif len(e.get("purpose") or "") > len(old.get("purpose") or ""):
                        docs[key] = e
    return docs


def lookup(docs, cargo_name, root=None):
    short = cargo_name.rsplit("::", 1)[-1]
    catalog = load_catalog(root) if root else {}

    # 1) curated Chinese catalog (full path then short name)
    for key in (cargo_name, short):
        if key in catalog:
            return {
                "name": short,
                "purpose": catalog[key],
                "description": catalog[key],
                "file": (docs.get(short) or docs.get(cargo_name) or {}).get("file", ""),
                "module": (docs.get(short) or {}).get("module", ""),
                "synthesized": False,
                "source": "catalog",
            }

    # 2) source rustdoc
    if cargo_name in docs and docs[cargo_name].get("purpose"):
        e = dict(docs[cargo_name])
        e["source"] = "rustdoc"
        e["synthesized"] = False
        return e
    if short in docs and docs[short].get("purpose"):
        e = dict(docs[short])
        e["source"] = "rustdoc"
        e["synthesized"] = False
        return e
    parts = cargo_name.split("::")
    for i in range(1, len(parts)):
        key = "::".join(parts[i:])
        if key in docs and docs[key].get("purpose"):
            e = dict(docs[key])
            e["source"] = "rustdoc"
            e["synthesized"] = False
            return e

    # 3) readable English fallback — never Chinese token salad
    purpose = english_phrase(short)
    file_hint = (docs.get(short) or docs.get(cargo_name) or {}).get("file", "")
    return {
        "name": short,
        "purpose": purpose,
        "description": purpose,
        "file": file_hint,
        "module": "::".join(p for p in parts[:-1] if p != "tests"),
        "synthesized": True,
        "source": "english",
    }


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--root", required=True)
    ap.add_argument("--json", action="store_true")
    ap.add_argument("--coverage", action="store_true",
                    help="Print catalog coverage vs scanned tests")
    ap.add_argument("names", nargs="*")
    args = ap.parse_args()
    docs = scan_tree(args.root)
    catalog = load_catalog(args.root)

    if args.coverage:
        shorts = sorted({v["name"] for v in docs.values() if "name" in v})
        # also include catalog-only integration/cli names
        missing = []
        covered = 0
        all_names = set(shorts)
        # from docs keys that look like fn names
        for k, v in docs.items():
            if "::" not in k:
                all_names.add(k)
        for name in sorted(all_names):
            hit = name in catalog or any(
                k.endswith("::" + name) or k == name for k in catalog
            )
            if hit:
                covered += 1
            else:
                missing.append(name)
        print("catalog_entries", len(catalog))
        print("test_fns", len(all_names))
        print("covered", covered)
        print("missing", len(missing))
        for m in missing:
            print("  ", m)
        return

    if args.names:
        out = {n: lookup(docs, n, root=args.root) for n in args.names}
    else:
        out = {k: lookup(docs, k, root=args.root) for k in sorted(docs) if "::" not in k}

    if args.json:
        json.dump(out, sys.stdout, ensure_ascii=False, indent=2)
        sys.stdout.write("\n")
    else:
        for k in sorted(out):
            print("[%s] %s\t%s" % (out[k].get("source"), k, out[k]["purpose"][:160]))


if __name__ == "__main__":
    main()
