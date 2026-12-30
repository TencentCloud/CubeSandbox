---
title: "CubeSandbox Cubestor Multi-Node Performance Benchmark"
date: 2026-12-04
author: kamilu
description: This report presents CubeSandbox lifecycle performance benchmarks on three PVM cloud instances using the Cubestor storage backend.
featured: false
weight: 0
---

# CubeSandbox Cubestor Multi-Node Performance Benchmark

## 1. Introduction

This report evaluates CubeSandbox lifecycle performance using the **Cubestor** cross-node storage backend, covering local template start, snapshot creation, local snapshot start, pause and resume, as well as cross-node cold snapshot start and cross-node pause and resume. Full benchmarks were executed on the same three-node cluster across Cubestor's three data-plane frontends: **NVMe**, **ublk**, and **NBD**.

**Important:** Performance results are highly dependent on hardware, network, template contents, local disk performance, shared-tier object storage and Redis latency, cache state, and sandbox workload. The data in this report describes the measured results in this deployment environment and should not be taken directly as performance guarantees for other environments.

## 2. Test Environment

### 2.1 Three-Node Hardware and Software

All three nodes were Tencent Cloud PVM cloud instances with identical CPU and data-disk specifications. Their system-disk capacities differed:

| Node | Role | CPU | Memory | System Disk | Data Disk |
|---|---|---|---|---|---|
| c1 | Control node + compute node + storage services | 16 vCPU, AMD EPYC 9754 | 32 GiB (about 30 GiB visible to the OS) | 500 GiB XFS | 1 TiB XFS mounted at `/data` |
| c2 | Compute node, test source | 16 vCPU, AMD EPYC 9754 | 32 GiB (about 30 GiB visible to the OS) | 500 GiB XFS | 1 TiB XFS mounted at `/data` |
| c3 | Compute node, cross-node target | 16 vCPU, AMD EPYC 9754 | 32 GiB (about 30 GiB visible to the OS) | 100 GiB XFS | 1 TiB XFS mounted at `/data` |

All three nodes ran the following software environment:

| Item | Configuration |
|---|---|
| OS | TencentOS Server 4.4 |
| Kernel | `v0.9.1` PVM host kernel with `ublk_drv` and `io_uring` enabled |
| CPU topology | 1 Socket × 16 Cores × 1 Thread, 1 NUMA node |
| CubeSandbox component version | `v0.9.1` |
| Cubestor version | `v0.9.1` |

### 2.2 Deployment Topology

`c1` ran the CubeSandbox control plane, Cubestor-dedicated Redis, MinIO, and one compute node Cubelet; `c2` and `c3` served as compute nodes connected to `c1`. Each node ran `cubestord` locally, exposing block devices upward to the kernel via loopback **NVMe**, **ublk**, or **NBD**, and managing the local XFS directory (`local`) and shared-tier mount point (`share`) downward in overlay mode.

```mermaid
flowchart TB
    subgraph C1["c1 · Control Node + Compute Node + Storage Services"]
        API["CubeAPI :3000"]
        CONTROL["CubeMaster / CubeOps / CubeProxy"]
        C1LET["Cubelet"] --> D1["cubestord (NVMe / ublk / NBD)"]
        D1 --> L1["local (XFS)"]
        D1 --> R1["share (JuiceFS)"]
        CUBE_STORE["MySQL / Cube Redis"]
        META["Cubestor Redis :6381"]
        OBJECT["MinIO :9000<br/>bucket: cubestor"]

        API --> CONTROL
        CONTROL --> CUBE_STORE
    end

    subgraph C2["c2 · Compute Node / Test Source"]
        C2LET["Cubelet"] --> D2["cubestord<br/>NVMe / ublk / NBD"]
        D2 --> L2["local (XFS)"]
        D2 --> R2["share (JuiceFS)"]
    end

    subgraph C3["c3 · Compute Node / Cross-Node Target"]
        C3LET["Cubelet"] --> D3["cubestord<br/>NVMe / ublk / NBD"]
        D3 --> L3["local (XFS)"]
        D3 --> R3["share (JuiceFS)"]
    end

    VOLUME[("Shared tier JuiceFS volume<br/>cubestor")]

    C2LET -.->|"registration / scheduling"| CONTROL
    C3LET -.->|"registration / scheduling"| CONTROL
    R1 -->|"mount"| VOLUME
    R2 -->|"mount"| VOLUME
    R3 -->|"mount"| VOLUME
    VOLUME -->|"metadata"| META
    VOLUME -->|"data blocks"| OBJECT
```

Local lifecycle operations were pinned to `c2`, and cross-node operations were pinned to `c2 → c3`; all ran on compute nodes.

### 2.3 Cubestor and Shared-Tier Parameters

See [Cubestor service configuration](/guide/cross-node-snapshot/cubestor) for full deployment and parameter details.

### 2.4 Sandboxes and Templates

| Item | Configuration |
|---|---|
| Backend | `cubestor` |
| Image | `cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/sandbox-code:latest` |
| Sandbox size | 2 vCPU / 2000 MiB |
| Writable layer | 1 GiB |
| Exposed ports | 49999, 49983 |
| Health check | HTTP 49999 |

## 3. Test Scripts and Procedure

The benchmark scripts expect three machines (1 control node and 2 compute nodes), where the two compute nodes support cross-node migration (matching CPUID and kernel version).

### 3.1 Test Scripts and Environment Setup

The benchmark scripts live under `tests/perf/` in the repository and are **all executed directly on control node `c1`**:

- `tests/perf/cubebench_cubestor_local.py`: executes local tests (template start, snapshot creation and upload readiness, local snapshot start, local pause and resume).
- `tests/perf/cubebench_cubestor_cross_node.py`: executes cross-node tests (cross-node cold snapshot start, cross-node pause and resume).
- `tests/perf/cubebench_cubestor_report.py`: renders the local and cross-node JSON results into the Markdown tables shown in this report.

> `c1` (the control node) only serves as the execution node for the scripts; actual local lifecycle operations and cross-node operations are all executed on compute nodes `c2` and `c3`.

Install the local Python SDK from the repository root on `c1`:

```bash
python3 -m venv /tmp/cube-perf-venv
source /tmp/cube-perf-venv/bin/activate
pip install -e ./sdk/python
```

Configure the cluster environment variables (also see `tests/perf/env.example`):

```bash
export CUBE_API_URL=http://<cubeapi-host>:3000
export CUBE_PROXY_NODE_IP=<cubeproxy-ip>
export CUBE_CONTROL_NODE=c1
export CUBE_NODES="c1=<c1-ip>,c2=<c2-ip>,c3=<c3-ip>"
# If authentication is enabled on the cluster, also set:
# export CUBE_API_KEY=<api-key>
```

### 3.2 Commands

First create a template and record the template ID:

```bash
cubemastercli tpl create-from-image \
  --image cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/sandbox-code:latest \
  --writable-layer-size 1G \
  --expose-port 49999 \
  --expose-port 49983 \
  --probe 49999 \
  --backend cubestor
```

Then run the local lifecycle benchmark on `c1`:

```bash
python3 tests/perf/cubebench_cubestor_local.py \
  <tpl-id> \
  --origin c2 \
  --frontend nvme \
  --samples 10 \
  --concurrency 1 5 10 \
  --round-gap 3 \
  --label "$(date +%F), c2 cubestor nvme local" \
  --out /tmp/cubestor-local-perf.json
```

Next, run the `c2 → c3` cross-node benchmark on `c1`:

```bash
python3 tests/perf/cubebench_cubestor_cross_node.py \
  <tpl-id> \
  --origin c2 \
  --target c3 \
  --frontend nvme \
  --samples 10 \
  --concurrency 1 5 10 \
  --round-gap 3 \
  --allow-node-isolation \
  --label "$(date +%F), c2-to-c3 cubestor nvme cross" \
  --out /tmp/cubestor-cross-perf.json
```

Render the two JSON files into Markdown tables:

```bash
python3 tests/perf/cubebench_cubestor_report.py \
  /tmp/cubestor-local-perf.json \
  /tmp/cubestor-cross-perf.json \
  --out /tmp/cubestor-perf-tables.md
```

### 3.3 Execution and Sampling Scope

All three test rounds (NVMe, ublk, and NBD) used the exact same automated benchmark flow and parameters:

- **Concurrency and sample count**: Each scenario was tested at **concurrency 1, 5, and 10**, retaining **10 valid samples** per cell.
- **Warmup strategy**: `Template start` and `Local snapshot start` each executed **1 warmup batch**, while all other scenarios ran without warmup (`warmups = 0`); `round_gap = 3s` between adjacent batches.
- **Cache initialization**: Before each round started, all existing sandboxes were removed, and `/data/cubelet/cubestor-jfs-cache` as well as the Linux kernel page cache were safely reset on all three nodes; caches were not cleared again between test cells or batches within the same round.
- **Measurement scope**: Records each worker's API return latency and asynchronous data-readiness wait time, excluding time spent by the test script cleaning up resources or temporarily isolating nodes. Tables report only the average latency (Avg) across the 10 valid samples in each group, in `ms`.

### 3.4 Scenarios and Metric Definitions

| Operation | Metric | Measurement |
|---|---|---|
| Template start | Template start | Create a sandbox from a `cubestor` template on `c2` until the SDK create call returns |
| Snapshot creation | Snapshot creation (API return) | Call `create_snapshot` on a running sandbox on `c2` until the API returns |
| Snapshot creation | Snapshot upload ready (`remote_status=ready`) | Wait time after `create_snapshot` returns until background upload to the shared tier finishes and marks `remote_status=ready` |
| Snapshot creation | Total time from snapshot creation to upload ready | Total time from calling `create_snapshot` until the control plane records `remote_status=ready` |
| Snapshot start | Local snapshot start | Reuse the same ready snapshot to create a sandbox on `c2` until the call returns |
| Snapshot start | Cross-node snapshot start (c2 → c3) | Create a unique new snapshot per sample on `c2` and wait for upload ready, then perform the first cold start on `c3` |
| Pause | Pause (API return) | Call `pause` on `c2` until the sandbox enters the `paused` state |
| Pause | Paused package upload ready (`remote_status=ready`) | Wait time after the `pause` API returns until background upload of the paused package to the shared tier finishes and marks `remote_status=ready` |
| Pause | Total time from pause to upload ready | Total time from calling `pause` until the paused package records `remote_status=ready` |
| Resume | Local resume | Wait until the paused package reaches `remote_status=ready` on `c2`, then call `connect` until resume completes |
| Resume | Cross-node resume (c2 → c3) | Pause on `c2` and wait for `remote_status=ready`, then schedule and complete resume on `c3` |

## 4. NVMe Frontend Results

### 4.1 Template Start

| Metric | Concurrency 1 | Concurrency 5 | Concurrency 10 |
|---|---:|---:|---:|
| Template start | 128.9 ms | 164.4 ms | 191.6 ms |

Latency increased by only about 63 ms from concurrency 1 to 10 (128.9 → 191.6 ms), showing smooth concurrency scaling.

### 4.2 Snapshot Creation

| Metric | Concurrency 1 | Concurrency 5 | Concurrency 10 |
|---|---:|---:|---:|
| Snapshot creation (API return) | 193.7 ms | 259.4 ms | 330.4 ms |
| Snapshot upload ready (`remote_status=ready`) | 1170.2 ms | 1614.1 ms | 2116.8 ms |
| Total time from snapshot creation to upload ready | 1391.7 ms | 1861.4 ms | 2415.0 ms |

Snapshot creation is split into two phases: local commit and background asynchronous upload. Local API return averaged 330.4 ms at concurrency 10 (upload-ready wait and total time are measured in the cross-node snapshot section).

> When the snapshot creation API returns, the snapshot can already be used locally; attempting to use it across nodes before upload finishes will return an error.
>
> Cross-node snapshot usage requires waiting until snapshot upload is ready (`remote_status=ready`).

### 4.3 Snapshot Start

| Metric | Concurrency 1 | Concurrency 5 | Concurrency 10 |
|---|---:|---:|---:|
| Local snapshot start | 151.6 ms | 167.0 ms | 200.5 ms |
| Cross-node snapshot start (c2 → c3) | 892.4 ms | 1221.0 ms | 1590.7 ms |

Local snapshot start latency is essentially on par with template start.

In the cross-node scenario, each sample created a unique new snapshot on `c2`, waited for upload readiness, and then performed its first cold start on `c3`.

### 4.4 Pause

| Metric | Concurrency 1 | Concurrency 5 | Concurrency 10 |
|---|---:|---:|---:|
| Pause (API return) | 236.1 ms | 291.0 ms | 429.9 ms |
| Paused package upload ready (`remote_status=ready`) | 1216.7 ms | 1680.1 ms | 2383.1 ms |
| Total time from pause to upload ready | 1452.8 ms | 1971.1 ms | 2813.0 ms |

> When the pause API returns, the sandbox can already be resumed locally; attempting to resume it across nodes before upload finishes will return an error.
>
> Cross-node resume requires waiting until the paused package upload is ready (`remote_status=ready`).

### 4.5 Resume

| Metric | Concurrency 1 | Concurrency 5 | Concurrency 10 |
|---|---:|---:|---:|
| Local resume | 197.3 ms | 244.0 ms | 589.9 ms |
| Cross-node resume (c2 → c3) | 963.1 ms | 1172.4 ms | 1885.5 ms |

**Cubestor's local resume performance is very strong**, thanks to `FOLLOW`-based optimization during local restore: when resuming, unmodified child blocks read directly from the parent volume, leveraging the parent volume's OS Page Cache to significantly boost performance.

## 5. ublk Frontend Results (v0.9.1)

> This section reports measurements for the **`ublk`** frontend newly introduced in **`v0.9.1`** (built on Linux `ublk_drv` + `io_uring`, requiring host kernel >= 6.6 with `ublk_drv` and `io_uring` enabled). Like NVMe, `ublk` supports automatic recovery after a `cubestord` crash/restart via `USER_RECOVERY` while delivering stronger overall performance.

Testing the `ublk` frontend requires updating the one-click environment configuration and restarting the `cubestor` and `cubelet` services on all three nodes (`c1`, `c2`, `c3`):

```bash
sed -i 's/^CUBE_CUBESTOR_FRONTEND=.*/CUBE_CUBESTOR_FRONTEND=ublk/' /usr/local/services/cubetoolbox/.one-click.env
```

```bash
systemctl restart cube-sandbox-cubestor cube-sandbox-cubelet
```

### 5.1 Template Start

| Metric | Concurrency 1 | Concurrency 5 | Concurrency 10 |
|---|---:|---:|---:|
| Template start | 125.0 ms | 140.8 ms | 185.6 ms |

`ublk` beats NVMe across every concurrency level, cutting latency by **14.4%** at concurrency 5 (140.8 ms vs 164.4 ms) and reaching 185.6 ms at concurrency 10.

### 5.2 Snapshot Creation

| Metric | Concurrency 1 | Concurrency 5 | Concurrency 10 |
|---|---:|---:|---:|
| Snapshot creation (API return) | 180.8 ms | 233.9 ms | 257.4 ms |
| Snapshot upload ready (`remote_status=ready`) | 1479.7 ms | 1604.4 ms | 2051.8 ms |
| Total time from snapshot creation to upload ready | 1694.0 ms | 1836.1 ms | 2294.9 ms |

Snapshot creation API return outperforms NVMe at every concurrency level, dropping by **22.1%** at concurrency 10 (257.4 ms vs 330.4 ms), while total upload-ready time drops by **5.0%** (2294.9 ms vs 2415.0 ms).

### 5.3 Snapshot Start

| Metric | Concurrency 1 | Concurrency 5 | Concurrency 10 |
|---|---:|---:|---:|
| Local snapshot start | 112.6 ms | 140.9 ms | 185.5 ms |
| Cross-node snapshot start (c2 → c3) | 848.4 ms | 1266.7 ms | 1564.8 ms |

Local snapshot start under `ublk` is **25.7% / 15.6% / 7.5%** faster than NVMe at concurrency 1 / 5 / 10; cross-node cold start is broadly comparable to NVMe (-4.9% at concurrency 1, -1.6% at concurrency 10).

### 5.4 Pause

| Metric | Concurrency 1 | Concurrency 5 | Concurrency 10 |
|---|---:|---:|---:|
| Pause (API return) | 246.0 ms | 287.7 ms | 328.6 ms |
| Paused package upload ready (`remote_status=ready`) | 1215.0 ms | 1798.0 ms | 2391.9 ms |
| Total time from pause to upload ready | 1461.0 ms | 2085.7 ms | 2720.5 ms |

While close at low concurrency, `ublk` cuts pause API return by **23.6%** at concurrency 10 (328.6 ms vs 429.9 ms) and total pause-to-upload-ready time by **3.3%** (2720.5 ms vs 2813.0 ms).

### 5.5 Resume

| Metric | Concurrency 1 | Concurrency 5 | Concurrency 10 |
|---|---:|---:|---:|
| Local resume | 149.1 ms | 184.5 ms | 222.6 ms |
| Cross-node resume (c2 → c3) | 863.2 ms | 1207.6 ms | 1787.7 ms |

Local resume shows the largest gain for `ublk` over NVMe: latency drops by **24.4% / 24.4% / 62.3%** at concurrency 1 / 5 / 10, remaining at 222.6 ms even at concurrency 10; cross-node resume is also 10.4% and 5.2% faster at concurrency 1 and 10, respectively.

## 6. NBD Frontend Results

> The `ublk` or `NVMe` frontend is recommended for production deployments; the NBD frontend cannot automatically reconnect after `cubestord` crashes and restarts.

Testing the NBD frontend requires updating the one-click environment configuration and restarting the `cubestor` and `cubelet` services on all three nodes (`c1`, `c2`, `c3`):

```bash
sed -i 's/^CUBE_CUBESTOR_FRONTEND=.*/CUBE_CUBESTOR_FRONTEND=nbd/' /usr/local/services/cubetoolbox/.one-click.env
```

```bash
systemctl restart cube-sandbox-cubestor cube-sandbox-cubelet
```

### 6.1 Template Start

| Metric | Concurrency 1 | Concurrency 5 | Concurrency 10 |
|---|---:|---:|---:|
| Template start | 142.6 ms | 167.8 ms | 201.6 ms |

### 6.2 Snapshot Creation

| Metric | Concurrency 1 | Concurrency 5 | Concurrency 10 |
|---|---:|---:|---:|
| Snapshot creation (API return) | 205.2 ms | 260.9 ms | 274.3 ms |
| Snapshot upload ready (`remote_status=ready`) | 1485.2 ms | 1504.1 ms | 2110.0 ms |
| Total time from snapshot creation to upload ready | 1747.1 ms | 1769.6 ms | 2396.6 ms |

> When the snapshot creation API returns, the snapshot can already be used locally; attempting to use it across nodes before upload finishes will return an error.
>
> Cross-node snapshot usage requires waiting until snapshot upload is ready (`remote_status=ready`).

### 6.3 Snapshot Start

| Metric | Concurrency 1 | Concurrency 5 | Concurrency 10 |
|---|---:|---:|---:|
| Local snapshot start | 131.8 ms | 161.2 ms | 186.5 ms |
| Cross-node snapshot start (c2 → c3) | 827.8 ms | 998.4 ms | 1144.2 ms |

Local snapshot start latency is essentially on par with template start.

### 6.4 Pause

| Metric | Concurrency 1 | Concurrency 5 | Concurrency 10 |
|---|---:|---:|---:|
| Pause (API return) | 277.7 ms | 342.1 ms | 383.7 ms |
| Paused package upload ready (`remote_status=ready`) | 1223.8 ms | 1687.2 ms | 1934.5 ms |
| Total time from pause to upload ready | 1501.5 ms | 2029.3 ms | 2318.2 ms |

> When the pause API returns, the sandbox can already be resumed locally; attempting to resume it across nodes before upload finishes will return an error.
>
> Cross-node resume requires waiting until the paused package upload is ready (`remote_status=ready`).

### 6.5 Resume

| Metric | Concurrency 1 | Concurrency 5 | Concurrency 10 |
|---|---:|---:|---:|
| Local resume | 205.5 ms | 444.7 ms | 323.8 ms |
| Cross-node resume (c2 → c3) | 839.2 ms | 1051.7 ms | 1461.3 ms |

Local resume reads directly from the full warm image retained in the `local` tier.

## 7. Conclusions and Recommendations

- **The local tiered architecture ensures low latency and high concurrency scalability.** Under `v0.9.1` with the `ublk` frontend, local template start (125.0–185.6 ms), local snapshot start (112.6–185.5 ms), snapshot API (180.8–257.4 ms), pause API (246.0–328.6 ms), and local resume (149.1–222.6 ms) all scale smoothly across concurrency 1 → 10.
- **In `v0.9.1`, `ublk` shows a clear high-concurrency advantage over `NVMe`.** At concurrency 10, `ublk` cuts local resume from 589.9 ms to 222.6 ms (**-62.3%**), pause API latency from 429.9 ms to 328.6 ms (**-23.6%**), snapshot creation API latency from 330.4 ms to 257.4 ms (**-22.1%**), and local snapshot start to 185.5 ms (**-7.5%**).
- **Cross-node capabilities passed full verification.** Snapshots created on `c2` cold-started cleanly on `c3`, and sandboxes paused on `c2` were scheduled and resumed on `c3`. All test cells achieved 10/10 valid samples with zero scheduling or device leftovers.
- **Frontend selection**:
  - **Prefer `ublk`**: On hosts running Linux 6.6+ with `ublk_drv` and `io_uring` enabled (such as the default `v0.9.1` PVM kernel), `ublk` provides the best latency and high-concurrency scalability while supporting automatic recovery after `cubestord` restarts via `USER_RECOVERY`;
  - **Keep default `nvme` for broader compatibility**: If the host kernel lacks `ublk_drv`, or if you prefer unprivileged `cubestord` pods in Kubernetes deployments, stay with the default `nvme` frontend, which also reconnects automatically after `cubestord` restarts without requiring pre-configured `nbds_max` limits;
  - **Avoid `nbd` in production**: It does not automatically reconnect after an unexpected `cubestord` restart.
- **Asynchronous upload readiness constraint.** Synchronous API returns for snapshot and pause only indicate that local commit has completed; cross-node consumption must wait for `remote_status=ready`.

For full Cubestor deployment, local quota reclamation, and troubleshooting instructions, see [Cubestor service configuration](/guide/cross-node-snapshot/cubestor).
