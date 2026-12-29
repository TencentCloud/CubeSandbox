<p align="center">
  <img src="docs/assets/cube-sandbox-logo.png" alt="Cube Sandbox Logo" width="140" />
</p>

<h1 align="center">CubeSandbox</h1>

<p align="center">
  <strong>Instant, Concurrent, Secure & Lightweight Sandbox Service for AI Agents</strong>
</p>

<p align="center">
  <a href="https://trendshift.io/repositories/26338?utm_source=repository-badge&amp;utm_medium=badge&amp;utm_campaign=badge-repository-26338" target="_blank" rel="noopener noreferrer"><img src="https://trendshift.io/api/badge/repositories/26338" alt="TencentCloud/CubeSandbox | Trendshift" width="250" height="55" /></a>
</p>

<p align="center">
  <a href="https://github.com/tencentcloud/CubeSandbox/stargazers"><img src="https://img.shields.io/github/stars/tencentcloud/cubesandbox?style=social" alt="GitHub Stars" /></a>
  <a href="https://github.com/tencentcloud/CubeSandbox/issues"><img src="https://img.shields.io/github/issues/tencentcloud/cubesandbox" alt="GitHub Issues" /></a>
  <a href="./LICENSE"><img src="https://img.shields.io/badge/License-Apache_2.0-green" alt="Apache 2.0 License" /></a>
  <a href="./CONTRIBUTING.md"><img src="https://img.shields.io/badge/PRs-welcome-brightgreen" alt="PRs Welcome" /></a>
  <a href="https://pypi.org/project/cubesandbox/"><img src="https://img.shields.io/pypi/v/cubesandbox?color=blue" alt="PyPI Version" /></a>
  <a href="https://landscape.cncf.io/?landscape=observability-and-analysis&group=ai-native&item=ai-native-infra--workload-runtime--cubesandbox"><img src="https://img.shields.io/badge/CNCF-Landscape-0C66E4" alt="CNCF Landscape" /></a>
</p>

<p align="center">
  <img src="https://img.shields.io/badge/⚡_Startup-Tens_of_ms-blue" alt="Fast startup" />
  <img src="https://img.shields.io/badge/🔒_Isolation-Hardware_Level-critical" alt="Hardware-level isolation" />
  <img src="https://img.shields.io/badge/🔌_API-E2B_Compatible-blueviolet" alt="E2B compatible" />
  <img src="https://img.shields.io/badge/📦_Deploy-High_Concurrency·High_Density-orange" alt="High concurrency & high density" />
</p>



<p align="center">
  <a href="./README_zh.md"><strong>中文文档</strong></a> ·
  <a href="./docs/guide/quickstart.md"><strong>Quick Start</strong></a> ·
  <a href="./docs/index.md"><strong>Documentation</strong></a> ·
  <a href="./docs/changelog/index.md"><strong>Changelog</strong></a> ·
  <a href="https://x.com/CubeSandbox_AI"><strong>X(Twitter)</strong></a> ·
  <a href="https://github.com/TencentCloud/CubeSandbox/issues/1040"><strong>Top Contributor Program</strong></a> ·
  <a href="https://forms.gle/Wjy53fksUoc3y4388"><strong>Submit Use Case</strong></a>
</p>

---

Cube Sandbox is a high-performance, out-of-the-box secure sandbox service built on RustVMM and KVM. It supports both single-node deployment and easy scaling to multi-node clusters. It is compatible with the E2B SDK and can create a hardware-isolated, fully serviceable sandbox in under 60ms with less than 5MB of memory overhead.


<p align="center">
  <img src="./docs/assets/readme_speed_en_1.png" width="400" />
  <img src="./docs/assets/readme_overhead_en_1.png" width="400" />
</p>

## 📰 News

<table>
  <tr>
    <td align="right" valign="top" width="100">
      <a href="./docs/changelog/v0.9.0.md">
        <img src="https://img.shields.io/badge/v0.9.0-2026.12.11-0ea5e9?style=flat-square" alt="v0.9.0" />
      </a>
    </td>
    <td valign="top">
      <strong>v0.9: Cubestor storage engine, cross-node fault recovery, dynamic resource scale-up, K8s canary upgrades</strong><br/>
      <b>Cubestor storage engine</b> — combines local disk I/O speed with cross-node pause/resume and pluggable shared backends<br/>
      <b>Cross-node fault recovery</b> — one-click evacuation &amp; rebuild on node failure and automatic recovery after host reboots<br/>
      <b>Dynamic resource scale-up</b> — expand CPU, memory, and disk capacity at sandbox creation without rebuilding templates<br/>
      <b>K8s canary upgrades</b> — batched blue-green compute upgrades &amp; rollback with automatic sandbox protection; plus DAMON memory reclaim, live Volume mount, OTel tracing, and more<br/>
      <a href="./docs/changelog/v0.9.0.md">Changelog →</a> ·
      <a href="./docs/guide/cross-node-snapshot/cubestor.md">Cubestor →</a> ·
      <a href="./docs/blog/posts/2026-12-04-cubesandbox-cubestor-perf-benchmark.md">Benchmark →</a> ·
      <a href="./docs/guide/dynamic-cpu-memory-resize.md">Dynamic scale-up →</a> ·
      <a href="./docs/guide/kubernetes/upgrade.md">K8s upgrade →</a>
    </td>
  </tr>
  <tr>
    <td align="right" valign="top" width="100">
      <a href="./docs/changelog/v0.8.0.md">
        <img src="https://img.shields.io/badge/v0.8.0-2026.11.12-d63384?style=flat-square" alt="v0.8.0" />
      </a>
    </td>
    <td valign="top">
      <strong>v0.8: JuiceFS storage backend, scheduler plugins, sandbox observability</strong><br/>
      <b>JuiceFS COW storage backend</b> — share templates across nodes, and resume a paused sandbox or boot from a snapshot on a different node (preview)<br/>
      <b>Scheduler plugin system</b> — customize scheduling via built-in plugins, CEL expressions, or external gRPC plugins<br/>
      <b>Sandbox observability</b> — sandbox metrics &amp; logs in Prometheus/Grafana; plus FS-only snapshots, auto-restart policies, and more<br/>
      <a href="./docs/changelog/v0.8.0.md">Changelog →</a> ·
      <a href="./docs/guide/cross-node-snapshot/juicefs.md">JuiceFS →</a> ·
      <a href="./docs/guide/scheduler-plugin.md">Scheduler plugin →</a> ·
      <a href="./docs/guide/observability.md">Observability →</a>
    </td>
  </tr>
  <tr>
    <td align="right" valign="top" width="100">
      <a href="./docs/changelog/v0.7.0.md">
        <img src="https://img.shields.io/badge/v0.7.0-2026.08.28-20c997?style=flat-square" alt="v0.7.0" />
      </a>
    </td>
    <td valign="top">
      <strong>v0.7: Cross-node pause/resume, control plane &amp; ops separation, faster sandbox networking</strong><br/>
      <b>Cross-node pause/resume</b> — with an S3 backend, suspend a sandbox on one node and resume it on another, or create sandboxes from snapshots (preview)<br/>
      <b>Control plane &amp; operations separation</b> — node management moves into CubeOps with multi-replica deployment and the new cubeopscli<br/>
      <a href="./docs/changelog/v0.7.0.md">Changelog →</a>
    </td>
  </tr>
  <tr>
    <td align="right" valign="top" width="100">
      <a href="./docs/changelog/v0.6.0.md">
        <img src="https://img.shields.io/badge/v0.6.0-2026.07.24-fd7e14?style=flat-square" alt="v0.6.0" />
      </a>
    </td>
    <td valign="top">
      <strong>v0.6: K8s deploy, Volume framework, template aliases</strong><br/>
      <b>K8s deploy</b> — Deploy Cube control-plane components and compute nodes on Kubernetes<br/>
      <b>Volume framework</b> — E2B-compatible Volume framework that lets users plug in custom backend storage<br/>
      <b>Template aliases</b> — Set an alias when creating a template, and create sandboxes by specifying that alias.<br/>
      <a href="./docs/changelog/v0.6.0.md">Changelog →</a> ·
      <a href="./docs/guide/kubernetes/">K8s deploy →</a> ·
      <a href="./docs/guide/volume-plugin.md">Volume plugin →</a>
    </td>
  </tr>
  <tr>
    <td align="right" valign="top" width="100">
      <a href="./docs/changelog/v0.5.0.md">
        <img src="https://img.shields.io/badge/v0.5.0-2026.07.03-dc3545?style=flat-square" alt="v0.5.0" />
      </a>
    </td>
    <td valign="top">
      <strong>v0.5: AutoPause, Terraform deployer, ARM64 &amp; network policy hardening</strong><br/>
      <b>AutoPause/AutoResume</b> — idle sandboxes auto-suspend and wake on the next request. <b>Terraform one-click cluster deploy</b> <b>ARM64</b> native full-stack support <b>network policy hardening</b> — per-sandbox traffic tokens, policy-routing egress.<br/>
      <a href="./docs/changelog/v0.5.0.md">Changelog →</a>
    </td>
  </tr>
  <tr>
    <td align="right" valign="top" width="100">
      <a href="./docs/changelog/v0.4.0.md">
        <img src="https://img.shields.io/badge/v0.4.0-2026.06.14-6f42c1?style=flat-square" alt="v0.4.0" />
      </a>
    </td>
    <td valign="top">
      <strong>v0.4: Safer egress, easier ops</strong><br/>
      <b>Credential vault</b> — Agents call external APIs as usual; keys never enter the sandbox. <b>Dashboard</b> — version matrix and template health checks; see at a glance whether templates need rebuilding after upgrades.<br/>
      <a href="./docs/changelog/v0.4.0.md">Changelog →</a> ·
      <a href="./docs/guide/security-proxy.md">Security proxy guide →</a> ·
      <a href="./docs/guide/webui.md">WebUI guide →</a>
    </td>
  </tr>
  <tr>
    <td align="right" valign="top" width="100">
      <a href="./docs/changelog/v0.3.0.md">
        <img src="https://img.shields.io/badge/v0.3.0-2026.06.02-007bff?style=flat-square" alt="v0.3.0" />
      </a>
    </td>
    <td valign="top">
      <strong>Snapshot, Clone &amp; Rollback at hundred-millisecond granularity</strong><br/>
      CubeSandbox 0.3.0 introduces the <b>CubeCoW</b> Copy-on-Write snapshot engine, enabling event-level snapshots, instant cloning, and rollback to any saved state.
      <a href="./docs/changelog/v0.3.0.md">Changelog →</a>
    </td>
  </tr>
  <tr>
    <td align="right" valign="top" width="100">
      <a href="./docs/changelog/v0.1.0.md">
        <img src="https://img.shields.io/badge/v0.1.0-2026.04.20-28a745?style=flat-square" alt="v0.1.0" />
      </a>
    </td>
    <td valign="top">
      <strong>🎉 Initial open-source release</strong><br/>
      Cube Sandbox is now open source! Millisecond boot, hardware-level isolation, E2B-compatible sandbox for AI Agents.
      <a href="./docs/changelog/v0.1.0.md">Changelog →</a>
    </td>
  </tr>
</table>

## Product Highlights

<table align="center">
  <tr align="center" valign="top">
    <td width="33%">
      <strong>⚡ Ultra-fast Startup</strong><br/><br/>
      Resource pooling and snapshot cloning skip all cold-start overhead. Average &lt;60ms cold start — sandbox creation faster than a blink.<br/><br/>
      <a href="./docs/guide/quickstart.md">Quick start →</a>
    </td>
    <td width="33%">
      <strong>🔒 Hardware Isolation</strong><br/><br/>
      Every sandbox runs a dedicated OS kernel in its own MicroVM.<br/><br/>
      <a href="./docs/architecture/overview.md">Architecture →</a>
    </td>
    <td width="33%">
      <strong>🔌 E2B SDK Compatible</strong><br/><br/>
      Compatible with E2B SDK interface. Switch from E2B Cloud seamlessly by changing one environment variable — zero client code changes.<br/><br/>
      <a href="./docs/guide/tutorials/examples.md">Examples →</a>
    </td>
  </tr>
  <tr align="center" valign="top">
    <td width="33%">
      <strong>📦 High-density &amp; DAMON Reclaim</strong><br/><br/>
      &lt;5MB overhead per sandbox enables thousands of instances per server via CoW and Linux DAMON proactive memory reclaim, plus automatic pause/resume.<br/><br/>
      <a href="./docs/guide/memory-reclaim.md">Memory reclaim →</a>
    </td>
    <td width="33%">
      <strong>🛡️ Network Security</strong><br/><br/>
      eBPF-based inter-sandbox isolation and egress filtering at kernel level; built-in L7 security proxy supports domain/port policies and automatic credential injection.<br/><br/>
      <a href="./docs/guide/security-proxy.md">Security proxy guide →</a>
    </td>
    <td width="33%">
      <strong>📸 Flexible State Management</strong><br/><br/>
      Hundred-millisecond snapshots (full memory or FS-only), rollback to any checkpoint, and parallel state forking for agent exploration and RL.<br/><br/>
      <a href="./docs/guide/snapshot-rollback-clone.md">Snapshot &amp; clone →</a>
    </td>
  </tr>
  <tr align="center" valign="top">
    <td width="33%">
      <strong>🧱 Cubestor Storage Engine</strong><br/><br/>
      Combines node-local XFS hot I/O (189ms template start, 175ms local resume) with on-demand shared fetching and incremental sync for fast cross-node pause/resume.<br/><br/>
      <a href="./docs/architecture/cubestor-storage.md">Cubestor architecture →</a> ·
      <a href="./docs/blog/posts/2026-12-04-cubesandbox-cubestor-perf-benchmark.md">Benchmark →</a>
    </td>
    <td width="33%">
      <strong>🩺 Cross-Node Fault Recovery</strong><br/><br/>
      Evacuate and rebuild sandboxes onto healthy nodes on host failure, auto-recover local sandboxes after reboots, and keep traffic intact via <code>NodeID</code> dynamic routing.<br/><br/>
      <a href="./docs/guide/node-operations.md#handle-a-down-node">Fault recovery →</a>
    </td>
    <td width="33%">
      <strong>📐 Dynamic Resource Scale-Up</strong><br/><br/>
      Scale up CPU and memory via hotplug and expand RootFS online at sandbox creation without rebuilding templates — serve higher tiers from one base template.<br/><br/>
      <a href="./docs/guide/dynamic-cpu-memory-resize.md">Dynamic scale-up →</a>
    </td>
  </tr>
  <tr align="center" valign="top">
    <td width="33%">
      <strong>🚀 K8s Canary &amp; Hybrid Deploy</strong><br/><br/>
      Batched blue-green K8s compute upgrades via Helm (<code>nodeRollout</code>) with <code>pause-resume</code> protection &amp; Pod Network isolation, plus Hybrid deployment for lossless compute upgrades.<br/><br/>
      <a href="./docs/guide/deployment-selection.md">Production selection →</a> ·
      <a href="./docs/guide/kubernetes/upgrade.md">K8s canary upgrade →</a> ·
      <a href="./docs/guide/hybrid-deploy.md">Hybrid deploy →</a>
    </td>
    <td width="33%">
      <strong>💾 Live-Mount Volume Framework</strong><br/><br/>
      E2B-compatible decoupled Volume framework with live hot-attach, S3 presigned direct reads bypassing the control plane, and S3 / JuiceFS / NFS / COS plugins.<br/><br/>
      <a href="./docs/guide/volume.md">Using volumes →</a> ·
      <a href="./docs/guide/volume-plugin.md">Volume plugin →</a>
    </td>
    <td width="33%">
      <strong>💪 ARM Architecture Support</strong><br/><br/>
      Full native ARM64 support across compilation, build, and deployment workflows.<br/><br/>
      <a href="./docs/guide/bare-metal-deploy.md">Bare-metal deploy →</a>
    </td>
  </tr>
</table>

## Demos

<table align="center">
  <tr align="center" valign="middle">
    <td width="25%" valign="middle">
      <video src="https://github.com/user-attachments/assets/f87c409e-29fc-4e86-9eac-dbeaff2aca18" controls="controls" muted="muted" style="max-width: 100%;"></video>
    </td>
    <td width="25%" valign="middle">
      <video src="https://github.com/user-attachments/assets/50e7126e-bb73-4abc-aa85-677fdf2e8c67" controls="controls" muted="muted" style="max-width: 100%;"></video>
    </td>
    <td width="25%" valign="middle">
      <video src="https://github.com/user-attachments/assets/052e0e77-e2d9-409e-90b8-d13c28b80495" controls="controls" muted="muted" style="max-width: 100%;"></video>
    </td>
    <td width="25%" valign="middle">
      <video src="https://github.com/user-attachments/assets/c8845a84-5792-4062-ae9d-4787c24f5a58" controls="controls" muted="muted" style="max-width: 100%;"></video>
    </td>
  </tr>
  <tr align="center" valign="top">
    <td>
      <em>Installation & Demo</em>
    </td>
    <td>
      <em>Performance Test</em>
    </td>
    <td>
      <em>RL (SWE-Bench)</em>
    </td>
    <td>
      <em>Snapshot · Clone · Rollback</em>
    </td>
  </tr>
</table>


## Benchmarks

In the context of AI Agent code execution, CubeSandbox achieves the perfect balance of security and performance:

| Metric | Docker Container | Traditional VM | CubeSandbox |
|---|---|---|---|
| **Isolation Level** | Low (Shared Kernel Namespaces) | High (Dedicated Kernel) | **Extreme (Dedicated Kernel + eBPF)** |
| **Boot Speed** <br>*Full-OS boot duration | 200ms | Seconds | **Sub-millisecond (<60ms)** |
| **Memory Overhead** | Low (Shared Kernel) | High (Full OS) | **Ultra-low (Aggressively stripped, <5MB)** |
| **Deployment Density** | High | Low | **Extreme (Thousands per node)** |
| **E2B SDK Compatible** | / | / | **✅ Drop-in** |

*   *Cold start benchmarked on bare-metal. 60ms at single concurrency; under 50 concurrent creations, avg 67ms, P95 90ms, P99 137ms — consistently sub-150ms.*
*   *Memory overhead measured with sandbox specs ≤ 32GB. Larger configurations may see a marginal increase.*

For detailed metrics on startup latency, resource overhead, and multi-node cross-host performance, see the [Core Operations Performance Benchmark Report](./docs/blog/posts/2026-06-01-cubesandbox-perf-benchmark.md) (bare metal), the [PVM Cloud Server Benchmark Report](./docs/blog/posts/2026-06-03-cubesandbox-perf-benchmark-pvm.md), and the [Cubestor Multi-Node Performance Benchmark Report](./docs/blog/posts/2026-12-04-cubesandbox-cubestor-perf-benchmark.md).

<table align="center">
  <tr align="center" valign="middle">
    <td width="33%" valign="middle">
      <img src="./docs/assets/1-concurrency-create.png" />
    </td>
    <td width="33%" valign="middle">
      <img src="./docs/assets/50-concurrency-create.png" />
    </td>
    <td width="33%" valign="middle">
      <img src="./docs/assets/cube-sandbox-mem-overhead.png" />
    </td>
  </tr>
  <tr align="center" valign="top">
    <td colspan="2">
      <em>Sub-150ms sandbox delivery under both single and high-concurrency workloads</em>
    </td>
    <td>
      <em>CubeSandbox base memory footprint across various instance sizes</em><br>
      <sup>(*Blue: Sandbox specifications; Orange: Base memory overhead). Note that memory consumption increases only marginally as instance sizes scale up.
</sup>
    </td>
  </tr>
</table>

## Quick Start

</br>

<p align="center">
  <img src="docs/assets/fast-start.gif" alt="Cube Sandbox fast start walkthrough" width="720" />
</p>

<p align="center">
  <em>⚡ Millisecond-level startup — watch the fast-start flow above.</em>
</p>

Cube Sandbox requires an **x86_64 Linux** environment with **KVM** support.

The quick start covers provisioning a server, installing Cube Sandbox, creating a template and running your first agent code. Sandboxes never time out by default unless a positive `timeout` is set or `default_timeout_insec` is configured.

<p align="center">
  <b>Choose your deployment path:</b>
</p>

<table align="center">
  <tr align="center">
    <td align="center">
      <a href="./docs/guide/pvm-deploy.md" style="
        display: inline-block;
        background: #28a745;
        color: white;
        padding: 12px 28px;
        border-radius: 8px;
        font-size: 15px;
        font-weight: bold;
        text-decoration: none;
        white-space: nowrap;
        font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Helvetica, Arial, sans-serif;
      ">
        🖥 PVM · Cloud VM →
      </a>
      <br/>
      <sup><b>🏆 Recommended</b></sup>
    </td>
    <td align="center">
      <a href="./docs/guide/bare-metal-deploy.md" style="
        display: inline-block;
        background: #007bff;
        color: white;
        padding: 12px 28px;
        border-radius: 8px;
        font-size: 15px;
        font-weight: bold;
        text-decoration: none;
        white-space: nowrap;
        font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Helvetica, Arial, sans-serif;
      ">
        🏗 Bare Metal →
      </a>
    </td>
    <td align="center">
      <a href="./docs/guide/dev-environment.md" style="
        display: inline-block;
        background: #6c757d;
        color: white;
        padding: 12px 28px;
        border-radius: 8px;
        font-size: 15px;
        font-weight: bold;
        text-decoration: none;
        white-space: nowrap;
        font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Helvetica, Arial, sans-serif;
      ">
        💻 Dev-Env →
      </a>
      <br/>
      <sup>⚠️ <b>Not recommended — poor performance</b></sup>
    </td>
  </tr>
</table>

### First thing after install: open the Web console

<p align="center">
  <img src="docs/assets/webui-demo.gif" alt="WebUI console walkthrough" width="720" />
</p>

<p align="center">
  <em>🖥️ Visual management — from overview to creating a sandbox and streaming logs, all in your browser.</em>
</p>

After one-click deployment, open in your browser:

```
http://<control-node IP>:12088
```

**Recommended three steps:**

1. **Check overview** — Open **Overview**, confirm nodes are Ready and capacity looks healthy
2. **Prepare a template** — Install an official preset from **Template Store**; skip if you already have a `READY` template under **Templates**
3. **Create a sandbox** — **Sandboxes → + New sandbox**, pick a `READY` template, and view live logs on the detail page within seconds

See the full [WebUI console guide](./docs/guide/webui.md).

## Deep Dive

- [Documentation Home](./docs/index.md) — complete guide navigation
- ☁️ [PVM Deployment](./docs/guide/pvm-deploy.md) — deploy on ordinary cloud VMs without bare metal or nested virtualization
- 🧱 [Cubestor Cross-Node Storage](./docs/guide/cross-node-snapshot/cubestor.md) — node-local XFS hot I/O paired with shared baseline sync ([Architecture](./docs/architecture/cubestor-storage.md))
- 📐 [Dynamic CPU, Memory & Rootfs Scale-Up](./docs/guide/dynamic-cpu-memory-resize.md) — scale up compute and disk specs at sandbox creation without rebuilding templates
- 🚀 [Kubernetes Canary Upgrades](./docs/guide/kubernetes/upgrade.md) — batched blue-green compute rollouts via Helm (`nodeRollout`) & Pod Network
- 🩺 [Node Operations & Fault Recovery](./docs/guide/node-operations.md) — node isolation, failed-node evacuation, and machine-type grouping
- [Template Concepts](./docs/guide/templates.md) — image-to-template concepts and workflows
- [Example Projects](./docs/guide/tutorials/examples.md) — hands-on examples (code execution, browser automation, OpenClaw integration, RL training, and more)
- 🖥️ [WebUI Console](./docs/guide/webui.md) — visual management right after install (`:12088`)
- 🔐 [Security Proxy & Credential Vault](./docs/guide/security-proxy.md) — CubeEgress domain filtering, injection, and auditing
- 🧩 [Scheduler Plugins](./docs/guide/scheduler-plugin.md) — customize sandbox scheduling with built-in plugins, CEL expressions, or external gRPC plugins
- 📊 [Observability & Distributed Tracing](./docs/guide/observability.md) — OpenTelemetry lifecycle tracing, component metrics, and Grafana dashboards
- 🤖 [Digital Assistant AgentHub](./docs/guide/digital-assistant.md) — create and manage OpenClaw assistants (Preview)
- 💻 [Development Environment (QEMU VM)](./docs/guide/dev-environment.md) — no KVM access? Try Cube Sandbox inside a disposable OpenCloudOS 9 VM

## Architecture

<p align="center">
  <img src="docs/assets/cube-sandbox-arch.png" alt="Cube Sandbox Architecture" />
</p>

| Component | Responsibility |
|---|---|
| **CubeAPI** | High-concurrency REST API Gateway (Rust), compatible with E2B. Swap the URL for seamless migration. |
| **CubeMaster** | Cluster orchestrator. Receives API requests and dispatches them to corresponding Cubelets. Manages resource scheduling and cluster state. |
| **CubeProxy** | Reverse proxy, compatible with the E2B protocol, routing requests to the appropriate sandbox instances. |
| **Cubelet** | Compute node local scheduling component. Manages the complete lifecycle of all sandbox instances on the node. |
| **[Cubestor (`cubestord`)](./docs/architecture/cubestor-storage.md)** | Layered cross-node storage engine combining local XFS hot I/O with shared baseline fetching and incremental block sync over NVMe/NBD. |
| **CubeVS** | eBPF-based virtual switch, providing kernel-level network isolation and security policy enforcement. |
| **CubeEgress** | OpenResty-based egress security gateway: L7 domain filtering, credential injection, and access auditing; works with CubeVS kernel policies so sandbox traffic cannot bypass inspection. |
| **[CubeObservability](./docs/guide/observability.md)** | End-to-end observability stack with OpenTelemetry distributed tracing, Cubelet/CubeProxy metrics, and `stdout`/`stderr` log pipelines for Prometheus, Loki/Elasticsearch, and Grafana. |
| **CubeHypervisor & CubeShim** | Virtualization layer — CubeHypervisor manages KVM MicroVMs, CubeShim implements the containerd Shim v2 API to integrate sandboxes into the container runtime. |

👉 For more details, please read the [Architecture Design Document](./docs/architecture/overview.md) and [CubeVS Network Model](./docs/architecture/network.md).

## Agent Skills

The [`plugins/cubesandbox`](plugins/cubesandbox) plugin (build/test, deploy, and
SDK skills) is listed in two marketplace manifests — same plugin, each tool's
own schema:

- [`.agents/plugins/marketplace.json`](.agents/plugins/marketplace.json) —
  OpenAI Codex repo marketplace
  ([docs](https://developers.openai.com/codex/plugins)). Codex discovers it in
  this checkout, or add it with
  `codex plugin marketplace add TencentCloud/CubeSandbox` and install from
  `/plugins`.
- [`.claude-plugin/marketplace.json`](.claude-plugin/marketplace.json) —
  Claude Code marketplace
  ([docs](https://docs.claude.com/en/docs/claude-code/plugin-marketplaces)). Add with
  `/plugin marketplace add TencentCloud/CubeSandbox`, then
  `/plugin install cubesandbox@cubesandbox`.

## Community & Contributing

We welcome contributions of all kinds—whether it's a bug report, feature suggestion, documentation improvement, or code submission!

- 🐞 **Found a Bug or have questions?** Submit an issue on <a href="https://github.com/tencentcloud/CubeSandbox/issues" target="_blank">GitHub Issues</a>.
- 💡 **Have an Idea?** Join the conversation in <a href="https://github.com/tencentcloud/CubeSandbox/discussions" target="_blank">GitHub Discussions</a>.
- 🛠️ **Want to Code?** Check out our <a href="./CONTRIBUTING.md" target="_blank">CONTRIBUTING.md</a> to learn how to submit a Pull Request.
- 📝 **Want to contribute docs?** Submit bilingual PRs to our community doc channels: <a href="./docs/guide/troubleshooting/index.md" target="_blank">Troubleshooting</a>, <a href="./docs/guide/usecases/index.md" target="_blank">Use Cases</a>, and <a href="./docs/guide/integrations/index.md" target="_blank">Integrations</a>. Additionally, the <strong>Cube 100 Program</strong> is now open — we're looking for the first 100 teams running AI agents in production with Cube. Limited to 100 seats. <a href="./docs/guide/cube100.md"><strong>Learn more & apply →</strong></a>
- 💬 **Want to Chat?** Join our <a href="https://discord.gg/kkapzDXShb" target="_blank">Discord</a>.

## Roadmap

**Coming soon** — see the [full roadmap](./docs/guide/roadmap.md) for details.

| Feature | Description |
|---|---|
| **Cross-Node Pause/Resume Performance** | Building on v0.9.0 Cubestor to cut pause/resume latency and snapshot transfer further so cross-node restore approaches same-node speed ([Cubestor Benchmark](./docs/blog/posts/2026-12-04-cubesandbox-cubestor-perf-benchmark.md)) |
| **E2B API Compatibility** | Close remaining gaps with the E2B specification for full drop-in compatibility |
| **GPU Sandboxes** | Attach host GPUs to sandboxes so Agent and inference workloads can run CUDA inside the isolated VM, with GPU-aware scheduling |
| **Automated Failover & Live Rebalancing** | Build on operator-initiated node evacuation to support automatic fault detection, affinity/anti-affinity policies, and live cluster rebalancing |
| **Agent Security & Observability** | Build infrastructure for fine-grained behavioral auditing, runtime observability, and human-in-the-loop controls (approval gates, live takeover, fast rollback) for long-running Agents |

## Contributors

Thanks to all contributors:

<a href="https://github.com/tencentcloud/CubeSandbox/graphs/contributors">
  <img src="https://contrib.rocks/image?repo=tencentcloud/CubeSandbox" alt="Contributors" />
</a>

## License

CubeSandbox is released under the [Apache License 2.0](./LICENSE).

The birth of CubeSandbox stands on the shoulders of open-source giants. Special thanks to [Cloud Hypervisor](https://github.com/cloud-hypervisor/cloud-hypervisor), [Kata Containers](https://github.com/kata-containers/kata-containers), virtiofsd, containerd-shim-rs, ttrpc-rust, and others. We have made tailored modifications to some components to fit the CubeSandbox execution model, and the original in-file copyright notices are preserved.

---

<p align="center">
  <a href="https://landscape.cncf.io/?landscape=observability-and-analysis&group=ai-native&item=ai-native-infra--workload-runtime--cubesandbox">
    <img src="https://raw.githubusercontent.com/cncf/artwork/refs/heads/main/other/cncf-landscape/horizontal/color/cncf-landscape-horizontal-color.svg" width="300" alt="CNCF Landscape" />
  </a>
</p>
<p align="center">
  Cube Sandbox is listed in the <a href="https://landscape.cncf.io/?landscape=observability-and-analysis&group=ai-native&item=ai-native-infra--workload-runtime--cubesandbox">CNCF Landscape</a>.
</p>
