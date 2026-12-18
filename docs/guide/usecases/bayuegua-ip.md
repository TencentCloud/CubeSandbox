---
title: "Bayuegua: First-Token Latency Optimization for a Pi Agent on CubeSandbox"
author: Guo Xueshi, Qiu Tian
date: 2026-12-18
tags:
  - agent
  - first-token-latency
  - template
  - pause-resume
lang: en-US
---

# Bayuegua: First-Token Latency Optimization for a Pi Agent on CubeSandbox

## Business Background

Workmate is Beijing Bayuegua Technology's in-house AI work assistant for developers and knowledge workers (~500 registered users, ~1,000 sessions/day). The AI runs bash, generates PPT/PDF, and calls intranet tools via MCP inside an isolated sandbox. The platform delegates the full ReAct loop to a pi --mode rpc process inside the sandbox, keeps session.jsonl as the single source of truth for history, and uses CubeSandbox for the secure execution boundary, fast cold start, and stateful reuse.

## Pain Points

- **A 20-second stall before a new task's first response**: segmented timing showed 15~20 seconds went to the in-sandbox Node/pi cold start — not the control plane (create was only 1~2 seconds) and not COS mount cold reads.
- **No runtime dependency installs under the egress whitelist**: a backend extension added without rebuilding the template caused pi to retry npm install forever in production.
- **Self-healing for a strongly stateful runtime across replicas**: seven production pitfalls including the COS "faux-empty" mount window, cross-replica stdin, and synchronous SDK calls blocking the event loop.

## Solution on CubeSandbox

- **Probe gate + post-initialization snapshot**: the template's --probe parameter acts as the snapshot-timing gate; the ENTRYPOINT first warms pi (running its full startup path so the V8 compile cache lands), then starts envd — the snapshot captures the "hot" state.
- **A resident pi RPC process**: standard streams detach/attach between turns; a cold start happens only when the config fingerprint changes (provider params / platform prompt / models.json).
- **Fingerprint short-circuit for per-turn fixed actions**: sha256 the config-sync inputs with markers stored in COS, compressing 2139~2509ms to 35~42ms; thinking level is sticky within the RPC session and is never re-sent.
- **The scheduling philosophy "what stays resident is the snapshot, not the VM"**: pause (wait=True) at turn end, reclaim after 1,800 idle seconds; all data lives in the three COS volumes — the sandbox is disposable compute.

## Results

- Hot-path first token compressed from 9.0~9.9 seconds to 7.3 seconds (−22%); a cumulative −63% against the original 20 seconds.
- The remaining 7.3 seconds are clearly attributed: e2b connect ~1.8s, model-gateway TTFT 5~6.6s (not on the sandbox side), orchestration headroom ~2s — with the judgment that "sandbox-side gains are exhausted".
- Every "sandbox gone" failure degrades to "one slow turn"; the seven pitfalls became a reusable self-healing checklist (push-and-validate at the faux-empty window, a cross-replica mailbox table, funneling synchronous calls into a thread pool, and more).

## References

- Full case article: [From a 20s Cold Start to a 7.3s Hot Path: First-Token Latency Optimization with Pi × CubeSandbox](/blog/posts/2026-12-18-bayuegua-ip)
- Cube Sandbox source: [TencentCloud/CubeSandbox](https://github.com/TencentCloud/CubeSandbox)
