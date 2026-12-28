---
title: Introduction
description: CubeSandbox is an open-source, hardware-isolated MicroVM sandbox infrastructure built for AI Agents with RustVMM + KVM — offering sub-60ms cold starts, DAMON memory reclaim, Cubestor cross-node storage, dynamic scale-up, drop-in E2B SDK compatibility, and HA deployments.
---

# Introduction

CubeSandbox is an **open-source sandbox infrastructure purpose-built for AI Agents** — a production-hardened runtime that executes untrusted code, hosts long-running Agent processes, and runs stateful services. Built on RustVMM + KVM, each sandbox runs inside a hardware-isolated MicroVM with its own dedicated kernel, booting in under 60ms with less than 5MB of additional VMM memory overhead, and natively supporting both `x86_64` and `ARM64`. The core system was validated at scale in Tencent Cloud production environments before open-sourcing and is listed in the CNCF Landscape.

## Key Advantages

### Instant Boot, High Density & Hardware Isolation

* **⚡ Sub-60ms Cold Start · High Concurrency**: Powered by pre-warmed snapshot pooling and CubeCoW copy-on-write, single-concurrency cold starts average **41ms**, while 50 concurrent creations average **92.4ms** (P95 **121.9ms**) at **512 sandboxes/s** throughput on bare metal ([CubeBench v0.7.3](../blog/posts/2026-10-28-cubebench-073.md)). See [Performance Benchmark](./performance-benchmark.md).

* **🧠 Ultra-Low Footprint & Proactive Memory Reclaim**: Per-instance VMM overhead is **< 5MB** (~18–25 MiB amortized host memory per idle VM). Demand paging, CoW read-only page sharing across same-template instances, default-on Free Page Reporting, and optional Linux **DAMON cold-page reclaim** automatically return idle post-peak RAM to the host — enabling hundreds to thousands of instances per node, with optional NUMA affinity binding for multi-core workloads. See [Sandbox Memory Optimization & Reclaim](./memory-reclaim.md).

* **🔒 Dedicated-Kernel Hardware Isolation**: Every sandbox gets its own Guest OS kernel — eliminating shared-kernel container escape surfaces. KVM + eBPF enforce hardware and kernel-level boundaries so you can run untrusted LLM-generated code safely.

* **⚙️ Native x86_64 & ARM64 Pipeline**: Full-stack native support across `x86_64` and `aarch64 (ARM64)` — from the hypervisor and guest kernel to base images and automated deployment.

### Agent-Native Lifecycle, Elastic Scale-Up & State Primitives

* **🤖 Agent Hosting, Not Just Code Execution**: The same lifecycle primitives cover one-shot code execution, full stateful service stacks (Redis, MySQL, browsers, desktops, dev environments), and long-running Agent processes (including hosting OpenClaw assistants via [AgentHub (Preview)](./digital-assistant.md)).

* **⏸️ Auto-Pause & Resume, Hooks & Lifecycle Webhooks**: Idle sandboxes are automatically snapshot-suspended locally on compute nodes to free compute resources and transparently restored on the next request in hundreds of milliseconds; includes configurable [auto-restart policies](./lifecycle.md), template-level `postStart` / `preStop` container hooks, and cluster-level [Lifecycle Webhooks](./webhooks.md) for async event notifications.

* **📸 Snapshot · Clone · Rollback**: Hundred-millisecond checkpoints powered by CubeCoW and incremental dirty-page tracking — with zero-page and unmapped-page skipping for smaller, faster full-memory snapshots — let you roll back to any saved state, fork parallel exploration branches, take lower-cost filesystem-only (FS-only) snapshots, and set snapshot TTL auto-expiration. See [Snapshot, Rollback & Clone](./snapshot-rollback-clone.md).

* **📐 Dynamic CPU, Memory & RootFS Scale-Up**: No need to maintain separate templates for every compute or disk tier — scale up CPU and memory via hotplug and expand writable RootFS online at sandbox creation from a single warm snapshot. See [Dynamic CPU, Memory & Rootfs Resize](./dynamic-cpu-memory-resize.md).

* **🧱 Cubestor Storage Engine & Cross-Node Migration (Preview)**: Powered by the new [Cubestor](./cross-node-snapshot/cubestor.md) layered storage engine ([Architecture](../architecture/cubestor-storage.md)) alongside [JuiceFS](./cross-node-snapshot/juicefs.md) — Cubestor handles hot runtime I/O on node-local XFS (189ms template start and 175ms local resume in [multi-node benchmarks](../blog/posts/2026-12-04-cubesandbox-cubestor-perf-benchmark.md)) while using on-demand shared fetching, compact block mapping, and block-level incremental sync for fast cross-node pause/resume, cross-node snapshot boot, and [pluggable shared storage backends](./cross-node-snapshot/cubestor-plugins.md). See [Cross-Node Migration](./cross-node-snapshot/requirements.md).

### Zero-Trust Networking, Decoupled Storage & E2B Compatibility

* **🔌 Seamless E2B Migration & Official SDKs**: Native E2B SDK compatibility (covering **E2B 1.0.0 – 2.62.0**; see [E2B Compatibility](./e2b-compatibility.md)) — swap an environment variable with zero application code changes. Official [Python](./tutorials/sdk/python.md), [Go](./tutorials/sdk/go.md), and [Node.js](./tutorials/sdk/nodejs.md) SDKs are included, along with an optional community-maintained Rust sandbox daemon (`cube-envd`).

* **🛡️ Credential Vault & Fine-Grained Egress Control**: Secrets stay in the control plane and never enter sandboxes, model context, or logs. [CubeEgress](./security-proxy.md) enforces L7 domain/path/port rules, dynamic credential injection, and full audit logs; [Network Policy](./network-policy.md) adds IP/domain + protocol + port egress rules, complementing [Route-Aware Egress](./route-aware-egress.md) and [Sandbox-to-Sandbox Access](./sandbox-to-sandbox.md).

* **💾 Decoupled Volume & Live Hot-Attach**: An E2B-compatible [Volume framework](./volume.md) decouples storage lifecycles from sandboxes — supporting live hot-attach to running sandboxes, direct S3 presigned URL reads from SDKs bypassing the control plane, dynamic bucket/credential binding, and [pluggable drivers](./volume-plugin.md) for S3, COS, JuiceFS, and NFS.

### Simple Deployment, High Availability & Production Operations

* **🚀 Ready Out of the Box & K8s Canary Upgrades**: A minimal one-click script brings up a complete environment in minutes. Deploy on standard cloud VMs without `/dev/kvm` via [PVM](./pvm-deploy.md), or run on [bare metal](./bare-metal-deploy.md), [multi-node clusters](./multi-node-deploy.md), [air-gapped offline environments](./offline-deploy.md), [Kubernetes (Helm)](./kubernetes/), and [hybrid deployments (K8s control plane + bare-metal/VM data plane)](./hybrid-deploy.md) (see the [Production Deployment Selection Guide](./deployment-selection.md)). Kubernetes compute nodes run in Pod Network isolation and support Helm-driven [batched blue-green canary upgrades and rollbacks](./kubernetes/upgrade.md) with automatic protection for running sandboxes and volume mounts.

* **🩺 Production High Availability & Fault Recovery**: Supports stateless multi-replica [Control Plane HA](./high-availability/control-plane.md) and multi-replica proxy [Data Plane HA](./high-availability/data-plane.md) (2 replicas by default in Helm); on node failure or maintenance, operators can [evacuate and rebuild sandboxes across healthy nodes](./node-operations.md) in one command, local sandboxes auto-recover after host reboots, and `NodeID` dynamic routing plus machine-type grouping preserve service continuity.

* **📦 High-Efficiency Template System**: Convert [OCI images into templates](./tutorials/template-from-image.md) in one step with template aliases, custom CA certificate injection, committing running sandboxes as templates, Template Store presets, minimal rootfs fingerprinting for cross-template cache reuse, and direct S3 presigned distribution to compute nodes. See [Templates Overview](./templates.md).

* **🖥️ Web Console & End-to-End Observability**: Built-in [WebUI Dashboard](./webui.md) (open `:12088` right after install) to manage sandboxes, templates, nodes, and version matrices visually — alongside [OpenTelemetry end-to-end distributed tracing](./tracing.md) across control plane, data plane, and guest agent, turnkey [Prometheus / Grafana metrics and logs](./observability.md), [extensible scheduler plugins](./scheduler-plugin.md) (built-in / CEL / external gRPC), and [per-template QoS](./qos.md).

## Drop-In E2B Compatibility in 5 Lines

Existing E2B workloads require zero application code changes — point the SDK to your CubeSandbox endpoint to switch to self-hosted, hardware-isolated MicroVMs:

```bash
export E2B_API_URL="http://127.0.0.1:3000"
export E2B_API_KEY="e2b_000000"
```

```python
from e2b_code_interpreter import Sandbox  # Use the E2B SDK directly

with Sandbox.create(template="<your-template-id>") as sandbox:
    result = sandbox.run_code("print('Hello from CubeSandbox!')")
    print(result)
```

See [Quick Start](./quickstart.md) for the full end-to-end walkthrough and [E2B Compatibility](./e2b-compatibility.md) for API coverage details.

## Typical Use Cases

* **Code Interpreters & Coding Agents**: Run untrusted generated code and shell workflows safely with integrations for [Claude Code](./integrations/claude-code.md), [LangGraph](./integrations/langgraph.md), [OpenAI Agents SDK](./integrations/openai-agents-sdk.md), [Google ADK](./integrations/google-adk.md), and more (see [Framework & Tool Integrations](./integrations/)).
* **Browser & Desktop Automation (Computer Use)**: Run headless Chromium (Playwright) or a full [Ubuntu Desktop](./integrations/ubuntu-desktop.md) inside isolated MicroVMs with strict per-session boundaries.
* **Persistent Stateful Agents & Cloud Workspaces**: Combine auto-pause/resume, live-attached Volumes, Cubestor cross-node failover, and the L7 egress proxy to host long-lived dev environments, databases, and dedicated Agent instances.
* **High-Concurrency Evaluation & RL Rollout**: Leverage sub-60ms boot, DAMON high-density memory reclaim, dynamic resource scale-up, and fast snapshot clone/rollback for SWE-bench evaluation and reinforcement learning rollouts.

Explore real-world production deployments in [Case Studies](./usecases/) and runnable demos in [Example Projects](./tutorials/examples.md).

## CubeSandbox vs Alternatives

| Metric | Docker Container | Traditional VM | CubeSandbox |
| --- | --- | --- | --- |
| **Isolation Level** | Low (Shared Kernel Namespaces) | High (Dedicated Kernel) | **Hardware-Isolated (Dedicated Kernel + eBPF)** |
| **Boot Speed** | ~200ms | Seconds to minutes | **Sub-60ms (41ms avg at c=1)** |
| **Memory Overhead** | Low (Shared Kernel) | High (Full Guest OS) | **Ultra-low (< 5MB VMM, CoW sharing + DAMON reclaim)** |
| **Single-Node Density** | High | Low | **High (Hundreds to thousands per node)** |
| **Dynamic Resource Scale-Up** | Recreate container or limited cgroup tweaks | Manual, usually requires reboot | **✅ Scale up CPU / RAM / RootFS at creation (no rebuild)** |
| **Auto-Pause / Resume** | Custom orchestration | Manual suspend, slow wake | **✅ Platform-managed (100ms-level resume)** |
| **Snapshot / Clone / Rollback** | Filesystem-only, no RAM state | Supported (seconds to minutes) | **✅ Hundred-millisecond (Full-state / FS-only, TTL)** |
| **Cross-Node Resume & Failover** | Custom migration | Needs shared storage & live migration | **✅ Cubestor / JuiceFS (Preview) + node failover** |
| **E2B SDK Compatible** | No | No | **✅ Drop-in (E2B 1.0.0 – 2.62.0, zero code changes)** |
| **Agent Hosting** | Manual setup | Manual setup | **✅ Native (AgentHub, Preview)** |

## Next Steps

### Get Started

* [Quick Start](./quickstart.md) — go from zero to a running isolated sandbox in four steps.
* [E2B Compatibility](./e2b-compatibility.md) — version-by-version E2B SDK compatibility matrix and CubeSandbox extensions.
* [Example Projects](./tutorials/examples.md) / [Framework & Tool Integrations](./integrations/) — end-to-end demos for code execution, browsers, LangGraph, Claude Code, and more.

### Choose a Deployment Option

* [PVM Deployment](./pvm-deploy.md) — deploy on standard cloud servers without `/dev/kvm`.
* [Bare-Metal Deployment](./bare-metal-deploy.md) / [Self-Build Deployment](./self-build-deploy.md) — deploy on native KVM hosts or build from source.
* [Multi-Node Cluster Deployment](./multi-node-deploy.md) / [Offline Deployment](./offline-deploy.md) — scale out to multi-node clusters or air-gapped environments.
* [Production Deployment Selection Guide](./deployment-selection.md) — compare full Kubernetes and hybrid deployment.
* [Hybrid Deployment](./hybrid-deploy.md) / [Kubernetes Deployment](./kubernetes/) / [K8s Upgrade](./kubernetes/upgrade.md) — K8s control plane + bare-metal/VM data plane, or full Helm deployment and canary upgrades.

### Dive Deeper & Operate

* [Architecture Overview](../architecture/overview.md) / [Cubestor Storage Architecture](../architecture/cubestor-storage.md) — control plane, data plane, and layered storage design.
* [Sandbox Lifecycle](./lifecycle.md) / [Lifecycle Webhooks](./webhooks.md) / [Snapshot, Rollback & Clone](./snapshot-rollback-clone.md) — master core state primitives and event notifications.
* [Dynamic CPU, Memory & Rootfs Resize](./dynamic-cpu-memory-resize.md) / [Sandbox Memory Optimization & Reclaim](./memory-reclaim.md) — elastic scale-up and high-density host tuning.
* [Cubestor Service](./cross-node-snapshot/cubestor.md) / [Cross-Node Migration](./cross-node-snapshot/requirements.md) / [Using Volumes](./volume.md) — cross-node storage and live-attached persistent volumes.
* [Control Plane HA](./high-availability/control-plane.md) / [Data Plane HA](./high-availability/data-plane.md) / [Node Operations](./node-operations.md) — production high availability and node failure handling.
* [Egress Proxy (Filtering & Secrets)](./security-proxy.md) / [WebUI Dashboard](./webui.md) / [Sandbox Observability Deployment](./observability.md) / [Distributed Tracing](./tracing.md) — zero-trust security, visual operations, and end-to-end OTel observability.
* [Digital Assistant (AgentHub)](./digital-assistant.md) / [Case Studies](./usecases/) — hosted AI Agent instances and production stories.
