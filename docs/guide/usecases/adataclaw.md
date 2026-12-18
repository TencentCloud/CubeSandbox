---
title: "Tencent Advertising AdataClaw: From a Process-Level Sandbox to a Private CubeSandbox Deployment"
author: Yu Peng
date: 2026-12-18
tags:
  - agent
  - private-deployment
  - security
  - production
lang: en-US
---

# Tencent Advertising AdataClaw: From a Process-Level Sandbox to a Private CubeSandbox Deployment

## Business Background

AdataClaw is the secure code-execution backend that Tencent's ad-platform AData team provides for LLM agents and data-analysis tasks. It must deliver strong isolation, session continuity, observability/governance, and multi-tenant sharing at once. The original v1 process-level sandbox (FastAPI + multiprocessing.Pool; whitelist + dangerous-code scanning + privilege downgrading) hit its ceiling on three dimensions — isolation strength, blast radius, and operational complexity — and v2 moved to CubeSandbox + host-mount.

## Pain Points

- **The cost of soft-isolation interception was long underestimated**: 8,094 intercepted executions in one week, with date banned 2,243 times; the model kept retrying in new ways, and a session built around a for command was still unresolved after 3 minutes.
- **A chain of private-deployment pitfalls**: glibc preflight, the /data/cubelet XFS requirement, the default CIDR colliding with existing routes, intranet DNS, host-mount prefix whitelisting, and more — nine issues in total.
- **Sensitive-data boundaries**: JWT keys and API keys must never land inside the sandbox.

## Solution on CubeSandbox

- **The architecture principle "the execution environment is stateless; state lives on the host VFS"**: files are downloaded to a host directory first, mounted into the sandbox for execution, then diffed and uploaded by the host; credentials are injected on egress by CubeEgress and never touch the sandbox.
- **Defensive code removed wholesale**: about half of the original bash.py (whitelist audit, dangerous-code scanning, the user pool, the concurrency gate, privilege patching); bash_executor.py shrank from 339 lines to ~135, and every command was unblocked.
- **Deployment lessons distilled into a checklist**: run ldd --version first; XFS (reflink=1,crc=1) before PVM-izing; pick a CIDR clear of existing routes; point default_dns_servers at intranet DNS and rebuild templates after the change; the mount whitelist lives in CubeMaster's extra_conf.allowed_host_mount_prefixes; keep custom-image PYTHONPATH lean.

## Results

- The same task's session dropped from 3 minutes (blocked-and-retrying) to 16 seconds; intercepted executions went to zero.
- 60–70K instances created per workday (peaking at 200 creates per minute), 1-core/2-GiB instances living under 3 minutes, used and destroyed immediately.
- Four consecutive months of operation with no sandbox-caused incident, and a near-100% creation success rate; the only two historical incidents were both caused by CFS mounts and never recurred after switching to local disk.

## References

- Full case article: [AdataClaw's Sandbox Evolution: From a Process-Level Sandbox to a Private CubeSandbox Deployment in Production](/blog/posts/2026-12-18-adataclaw)
- Cube Sandbox source: [TencentCloud/CubeSandbox](https://github.com/TencentCloud/CubeSandbox)
