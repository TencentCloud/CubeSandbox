#!/usr/bin/env python3
"""Render Cubestor HTML/JSON report from results.jsonl with per-test purposes."""
from __future__ import print_function

import argparse
import html
import json
import os
import sys
from collections import OrderedDict

import extract_test_docs as tdocs


def esc(s):
    return html.escape("" if s is None else str(s))


def status_badge(st):
    color = {"pass": "#067d3e", "fail": "#b00020", "skip": "#6b7280"}.get(st, "#333")
    return '<span class="badge" style="background:%s">%s</span>' % (color, esc(st.upper()))


def enrich(rows, root):
    docs_index = tdocs.scan_tree(root)
    for r in rows:
        if r.get("kind") != "cargo":
            continue
        meta = tdocs.lookup(docs_index, r.get("title") or r.get("id", ""), root=root)
        if meta.get("purpose"):
            r["purpose"] = meta["purpose"]
            r["description"] = meta.get("description") or meta["purpose"]
            r["source_file"] = meta.get("file", "")
            r["doc_synthesized"] = bool(meta.get("synthesized"))
            r["doc_source"] = meta.get("source", "")
    return rows


def render(rows, meta, html_path, json_path):
    rows = enrich(rows, meta["root"])
    leaf = [r for r in rows if r.get("kind") != "cargo_suite"]
    pass_n = sum(1 for r in leaf if r["status"] == "pass")
    fail_n = sum(1 for r in leaf if r["status"] == "fail")
    skip_n = sum(1 for r in leaf if r["status"] == "skip")
    total = len(leaf)
    overall = "PASS" if fail_n == 0 else "FAIL"
    cargo_n = sum(1 for r in leaf if r.get("kind") == "cargo")
    e2e_n = sum(1 for r in leaf if r.get("kind", "e2e") == "e2e")

    payload = {
        "stamp": meta["stamp"],
        "generated_at": meta["end_ts"],
        "started_at": meta["start_ts"],
        "elapsed_sec": int(meta["elapsed"]),
        "profile": meta["profile"],
        "root": meta["root"],
        "git": {
            "branch": meta["git_branch"],
            "commit": meta["git_commit"],
            "commit_short": meta["git_short"],
            "describe": meta["git_describe"],
            "dirty": bool(meta.get("git_dirty")),
        },
        "summary": {
            "overall": overall,
            "total": total,
            "pass": pass_n,
            "fail": fail_n,
            "skip": skip_n,
            "cargo": cargo_n,
            "e2e": e2e_n,
        },
        "cases": rows,
    }
    with open(json_path, "w", encoding="utf-8") as f:
        json.dump(payload, f, ensure_ascii=False, indent=2)

    dirty_note = (
        ' <span class="badge" style="background:#b45309">DIRTY</span>'
        if meta.get("git_dirty")
        else ""
    )
    git_line = (
        "branch=<b>%s</b> · commit=<code>%s</code> (<code>%s</code>) · describe=<code>%s</code>%s"
        % (
            esc(meta["git_branch"]),
            esc(meta["git_short"]),
            esc(meta["git_commit"]),
            esc(meta["git_describe"]),
            dirty_note,
        )
    )

    suites = OrderedDict()
    e2e_rows = []
    suite_meta = {}
    for r in rows:
        kind = r.get("kind", "e2e")
        if kind == "cargo_suite":
            suite_meta[r["suite"]] = r
        elif kind == "cargo":
            suites.setdefault(r["suite"], []).append(r)
        else:
            e2e_rows.append(r)

    sections = []
    toc_items = []

    for sid, tests in suites.items():
        sm = suite_meta.get(sid, {})
        sp = sum(1 for t in tests if t["status"] == "pass")
        sf = sum(1 for t in tests if t["status"] == "fail")
        ss = sum(1 for t in tests if t["status"] == "skip")
        st = "fail" if sf else ("pass" if sp else "skip")
        log_link = ""
        tail = ""
        logp = sm.get("log_path") or (tests[0].get("log_path") if tests else "")
        if logp and os.path.isfile(logp):
            rel = os.path.relpath(logp, os.path.dirname(html_path))
            log_link = '<a href="%s">查看日志</a>' % esc(rel)
            with open(logp, encoding="utf-8", errors="replace") as lf:
                tail = "".join(lf.readlines()[-30:])

        def short_name(full):
            return full.rsplit("::", 1)[-1]

        def row_cells(t):
            full = t.get("title") or ""
            short = short_name(full)
            purpose = (t.get("purpose") or "").strip()
            src = t.get("source_file") or ""
            tip = full if full != short else src
            name_html = '<code title="%s">%s</code>' % (esc(tip), esc(short))
            if src and t.get("doc_source") == "rustdoc":
                purpose_html = '%s <span class="src" title="%s">rustdoc</span>' % (
                    esc(purpose),
                    esc(src),
                )
            else:
                purpose_html = esc(purpose)
            return (
                '<tr class="%s"><td class="st">%s</td>'
                '<td class="name">%s</td><td class="purpose">%s</td></tr>'
                % (esc(t["status"]), status_badge(t["status"]), name_html, purpose_html)
            )

        rows_html = "".join(row_cells(t) for t in tests)
        title = sm.get("title") or sid
        purpose = sm.get("purpose") or ""
        desc = sm.get("description") or ""
        dur = float(sm.get("duration_sec") or 0)
        sections.append(
            """
<section class="case %s" id="%s">
  <h2>%s %s <small>(%s · %d tests)</small></h2>
  <div class="meta">耗时 <b>%.3fs</b> · pass=%d fail=%d skip=%d · %s</div>
  <h3>套件目的</h3>
  <p>%s</p>
  <p class="meta">%s</p>
  <details open>
    <summary>逐项说明与结果（%d）</summary>
    <table class="tests">
      <colgroup><col class="c-st"/><col class="c-name"/><col class="c-purpose"/></colgroup>
      <thead><tr><th>状态</th><th>测试</th><th>目的</th></tr></thead>
      <tbody>%s</tbody>
    </table>
  </details>
  <details><summary>日志尾部</summary><pre>%s</pre></details>
</section>
"""
            % (
                esc(st),
                esc(sid),
                status_badge(st),
                esc(title),
                esc(sid),
                len(tests),
                dur,
                sp,
                sf,
                ss,
                log_link,
                esc(purpose),
                esc(desc),
                len(tests),
                rows_html,
                esc(tail),
            )
        )
        toc_items.append(
            '<li><a href="#%s">%s %s <small>(%d)</small></a></li>'
            % (esc(sid), status_badge(st), esc(title), len(tests))
        )

    for r in e2e_rows:
        log_link = ""
        tail = ""
        if r.get("log_path") and os.path.isfile(r["log_path"]):
            rel = os.path.relpath(r["log_path"], os.path.dirname(html_path))
            log_link = '<a href="%s">查看日志</a>' % esc(rel)
            with open(r["log_path"], encoding="utf-8", errors="replace") as lf:
                tail = "".join(lf.readlines()[-40:])
        sections.append(
            """
<section class="case %s" id="%s">
  <h2>%s %s <small>(%s)</small></h2>
  <div class="meta">耗时 <b>%.3fs</b> · %s</div>
  <h3>目的</h3>
  <p>%s</p>
  <h3>说明 / 做法</h3>
  <p>%s</p>
  <h3>结果细节</h3>
  <pre>%s</pre>
  <details><summary>日志尾部</summary><pre>%s</pre></details>
</section>
"""
            % (
                esc(r["status"]),
                esc(r["id"]),
                status_badge(r["status"]),
                esc(r["title"]),
                esc(r["id"]),
                float(r["duration_sec"]),
                log_link,
                esc(r["purpose"]),
                esc(r["description"]),
                esc(r.get("detail", "")),
                esc(tail),
            )
        )
        toc_items.append(
            '<li><a href="#%s">%s %s</a></li>'
            % (esc(r["id"]), status_badge(r["status"]), esc(r["title"]))
        )

    fail_list = (
        "".join(
            '<li><a href="#%s">%s</a></li>'
            % (
                esc(r["suite"] if r.get("kind") == "cargo" else r["id"]),
                esc(r["title"]),
            )
            for r in leaf
            if r["status"] == "fail"
        )
        or "<li>无</li>"
    )

    doc = """<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8"/>
<title>Cubestor 测试报告 %s — %s</title>
<style>
:root { --bg:#f6f7f9; --card:#fff; --ink:#1f2937; --muted:#6b7280; --line:#e5e7eb; --pass:#067d3e; --fail:#b00020; }
* { box-sizing: border-box; }
body { margin:0; font-family:"IBM Plex Sans","Noto Sans SC",sans-serif; color:var(--ink);
  background: linear-gradient(180deg,#e8eef7 0%%, var(--bg) 220px); line-height:1.55; }
main { max-width:1080px; margin:0 auto; padding:32px 20px 64px; }
h1 { font-size:1.8rem; margin:0 0 8px; }
h2 { font-size:1.2rem; margin:0 0 8px; }
h3 { font-size:0.95rem; margin:14px 0 6px; color:#374151; }
.summary { background:var(--card); border:1px solid var(--line); border-radius:14px; padding:20px 22px; margin:18px 0 28px; }
.summary.PASS { border-left:6px solid var(--pass); }
.summary.FAIL { border-left:6px solid var(--fail); }
.kpis { display:flex; gap:18px; flex-wrap:wrap; margin-top:10px; }
.kpi { min-width:100px; } .kpi b { display:block; font-size:1.4rem; }
.badge { display:inline-block; color:#fff; border-radius:999px; padding:1px 8px; font-size:0.72rem; font-weight:700; vertical-align:middle; line-height:1.4; }
.case { background:var(--card); border:1px solid var(--line); border-radius:12px; padding:16px 18px; margin:0 0 16px; }
.case.fail { border-color:#f1b0b7; background:#fff8f8; }
.meta { color:var(--muted); font-size:0.9rem; margin-bottom:6px; }
pre { background:#0b1020; color:#e5e7eb; padding:12px; border-radius:8px; overflow:auto; font-size:0.8rem; white-space:pre-wrap; }
small { color:var(--muted); font-weight:500; }
a { color:#1d4ed8; } .toc a { text-decoration:none; } footer { color:var(--muted); margin-top:28px; font-size:0.85rem; }
.gitbox { font-family:ui-monospace,SFMono-Regular,Menlo,Consolas,monospace; font-size:0.9rem; background:#f8fafc; border:1px solid var(--line); border-radius:10px; padding:10px 14px; margin:10px 0 0; }
table.tests { width:100%%; border-collapse:collapse; table-layout:fixed; font-size:0.84rem; margin-top:6px; }
table.tests col.c-st { width:4.2rem; }
table.tests col.c-name { width:38%%; }
table.tests col.c-purpose { width:auto; }
table.tests th, table.tests td { text-align:left; padding:5px 8px; border-bottom:1px solid var(--line); vertical-align:middle; }
table.tests th { color:var(--muted); font-weight:600; font-size:0.78rem; }
table.tests tr.fail { background:#fff5f5; }
table.tests td.st { white-space:nowrap; }
table.tests td.name { overflow:hidden; }
table.tests td.name code { display:inline-block; max-width:100%%; overflow:hidden; text-overflow:ellipsis; white-space:nowrap; vertical-align:bottom; }
table.tests td.purpose { color:#111827; line-height:1.35; }
.syn,.src { display:inline-block; margin-left:6px; padding:0 6px; border-radius:999px; font-size:0.7rem; font-weight:600; }
.syn { background:#fef3c7; color:#92400e; }
.src { background:#ecfdf5; color:#065f46; }
code { font-size:0.85em; }
</style>
</head>
<body>
<main>
  <h1>Cubestor 测试报告</h1>
  <p>stamp=<b>%s</b> · profile=<b>%s</b> · 仓库 <code>%s</code><br/>
  %s → %s · 总耗时 %ss</p>
  <div class="gitbox">%s</div>
  <section class="summary %s">
    <h2>整体结果：%s</h2>
    <div class="kpis">
      <div class="kpi"><b>%d</b>总计</div>
      <div class="kpi"><b style="color:var(--pass)">%d</b>通过</div>
      <div class="kpi"><b style="color:var(--fail)">%d</b>失败</div>
      <div class="kpi"><b>%d</b>跳过</div>
      <div class="kpi"><b>%d</b>cargo</div>
      <div class="kpi"><b>%d</b>e2e</div>
    </div>
    <h3>失败项</h3><ul>%s</ul>
    <h3>目录</h3>
    <ol class="toc">%s</ol>
  </section>
  %s
  <footer>由 tests/run_all_report.sh 生成 · 逐项目的来自 test_purposes.zh.json / rustdoc · 文件 %s</footer>
</main>
</body>
</html>
""" % (
        esc(meta["stamp"]),
        esc(overall),
        esc(meta["stamp"]),
        esc(meta["profile"]),
        esc(meta["root"]),
        esc(meta["start_ts"]),
        esc(meta["end_ts"]),
        esc(meta["elapsed"]),
        git_line,
        esc(overall),
        esc(overall),
        total,
        pass_n,
        fail_n,
        skip_n,
        cargo_n,
        e2e_n,
        fail_list,
        "".join(toc_items),
        "".join(sections),
        esc(os.path.basename(html_path)),
    )
    with open(html_path, "w", encoding="utf-8") as f:
        f.write(doc)
    print(html_path)
    print(
        "SUMMARY overall=%s pass=%d fail=%d skip=%d cargo=%d e2e=%d elapsed=%ss stamp=%s branch=%s commit=%s"
        % (
            overall,
            pass_n,
            fail_n,
            skip_n,
            cargo_n,
            e2e_n,
            meta["elapsed"],
            meta["stamp"],
            meta["git_branch"],
            meta["git_short"],
        )
    )
    return 1 if fail_n else 0


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--jsonl", required=True)
    ap.add_argument("--html", required=True)
    ap.add_argument("--json-out", required=True)
    ap.add_argument("--root", required=True)
    ap.add_argument("--stamp", required=True)
    ap.add_argument("--start-ts", required=True)
    ap.add_argument("--end-ts", required=True)
    ap.add_argument("--elapsed", required=True)
    ap.add_argument("--profile", required=True)
    ap.add_argument("--git-branch", required=True)
    ap.add_argument("--git-commit", required=True)
    ap.add_argument("--git-short", required=True)
    ap.add_argument("--git-describe", required=True)
    ap.add_argument("--git-dirty", default="")
    args = ap.parse_args()
    rows = []
    with open(args.jsonl, encoding="utf-8") as f:
        for line in f:
            line = line.strip()
            if line:
                rows.append(json.loads(line))
    meta = {
        "root": args.root,
        "stamp": args.stamp,
        "start_ts": args.start_ts,
        "end_ts": args.end_ts,
        "elapsed": args.elapsed,
        "profile": args.profile,
        "git_branch": args.git_branch,
        "git_commit": args.git_commit,
        "git_short": args.git_short,
        "git_describe": args.git_describe,
        "git_dirty": args.git_dirty,
    }
    sys.exit(render(rows, meta, args.html, args.json_out))


if __name__ == "__main__":
    main()
