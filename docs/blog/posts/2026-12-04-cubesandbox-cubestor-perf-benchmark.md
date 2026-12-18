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

This report evaluates CubeSandbox lifecycle performance using the **Cubestor** cross-node storage backend, covering local template start, snapshot creation, local snapshot start, pause and resume, as well as cross-node cold snapshot start and cross-node pause and resume. Full benchmarks were executed on the same three-node cluster for both Cubestor data-plane frontends: **NVMe** and **NBD**.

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
| Kernel | `6.6.69-opencloudos9.cubesandbox.pvm.host-g0de43d6b3bcd` |
| CPU topology | 1 Socket × 16 Cores × 1 Thread, 1 NUMA node |
| CubeSandbox component version | `v0.9.0` |
| Cubestor version | `v0.9.0` |

### 2.2 Deployment Topology

`c1` ran the CubeSandbox control plane, Cubestor-dedicated Redis, MinIO, and one compute node Cubelet; `c2` and `c3` served as compute nodes connected to `c1`. Each node ran `cubestord` locally, exposing block devices upward to the kernel via loopback **NVMe** or **NBD**, and managing the local XFS directory (`local`) and shared-tier mount point (`share`) downward in overlay mode.

```mermaid
flowchart TB
    subgraph C1["c1 · Control Node + Compute Node + Storage Services"]
        API["CubeAPI :3000"]
        CONTROL["CubeMaster / CubeOps / CubeProxy"]
        C1LET["Cubelet"] --> D1["cubestord (NVMe or NBD)"]
        D1 --> L1["local (XFS)"]
        D1 --> R1["share (JuiceFS)"]
        CUBE_STORE["MySQL / Cube Redis"]
        META["Cubestor Redis :6381"]
        OBJECT["MinIO :9000<br/>bucket: cubestor"]

        API --> CONTROL
        CONTROL --> CUBE_STORE
    end

    subgraph C2["c2 · Compute Node / Test Source"]
        C2LET["Cubelet"] --> D2["cubestord<br/>NVMe / NBD"]
        D2 --> L2["local (XFS)"]
        D2 --> R2["share (JuiceFS)"]
    end

    subgraph C3["c3 · Compute Node / Cross-Node Target"]
        C3LET["Cubelet"] --> D3["cubestord<br/>NVMe / NBD"]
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

Both test rounds (NVMe and NBD) used the exact same automated benchmark flow and parameters:

- **Concurrency and sample count**: Each scenario was tested at **concurrency 1, 5, and 10**, retaining **10 valid samples** per cell (all 36 test cells across both rounds achieved 10/10 valid samples with 0 errors).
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
| Template start | 189.4 ms | 205.6 ms | 243.1 ms |

Latency increased by only about 54 ms from concurrency 1 to 10 (189.4 → 243.1 ms), showing smooth concurrency scaling.

### 4.2 Snapshot Creation

| Metric | Concurrency 1 | Concurrency 5 | Concurrency 10 |
|---|---:|---:|---:|
| Snapshot creation (API return) | 206.5 ms | 282.2 ms | 331.6 ms |
| Snapshot upload ready (`remote_status=ready`) | 1580.3 ms | 1763.2 ms | 2323.0 ms |
| Total time from snapshot creation to upload ready | 1786.8 ms | 2045.4 ms | 2654.6 ms |

Snapshot creation is split into two phases: local commit and background asynchronous upload. API return averaged 331.6 ms at concurrency 10.

> When the snapshot creation API returns, the snapshot can already be used locally; attempting to use it across nodes before upload finishes will return an error.
>
> Cross-node snapshot usage requires waiting until snapshot upload is ready (`remote_status=ready`).

### 4.3 Snapshot Start

| Metric | Concurrency 1 | Concurrency 5 | Concurrency 10 |
|---|---:|---:|---:|
| Local snapshot start | 183.9 ms | 209.8 ms | 249.5 ms |
| Cross-node snapshot start (c2 → c3) | 874.3 ms | 1054.5 ms | 1408.6 ms |

Local snapshot start latency is essentially on par with template start.

In the cross-node scenario, each sample created a unique new snapshot on `c2`, waited for upload readiness, and then performed its first cold start on `c3`.

### 4.4 Pause

| Metric | Concurrency 1 | Concurrency 5 | Concurrency 10 |
|---|---:|---:|---:|
| Pause (API return) | 265.6 ms | 332.9 ms | 412.0 ms |
| Paused package upload ready (`remote_status=ready`) | 1784.7 ms | 1790.1 ms | 2266.3 ms |
| Total time from pause to upload ready | 2050.4 ms | 2123.0 ms | 2678.3 ms |

> When the pause API returns, the sandbox can already be resumed locally; attempting to resume it across nodes before upload finishes will return an error.
>
> Cross-node resume requires waiting until the paused package upload is ready (`remote_status=ready`).

### 4.5 Resume

| Metric | Concurrency 1 | Concurrency 5 | Concurrency 10 |
|---|---:|---:|---:|
| Local resume | 175.4 ms | 244.9 ms | 315.6 ms |
| Cross-node resume (c2 → c3) | 767.7 ms | 1294.1 ms | 1908.9 ms |

**Cubestor's local resume performance is very strong**, thanks to `FOLLOW`-based optimization during local restore: when resuming, unmodified child blocks read directly from the parent volume, leveraging the parent volume's OS Page Cache to significantly boost performance.

## 5. NBD Frontend Results

> The NVMe frontend is recommended for production deployments; the NBD frontend cannot automatically reconnect after `cubestord` crashes and restarts.

Testing the NBD frontend requires updating the one-click environment configuration and restarting the `cubestor` and `cubelet` services on all three nodes (`c1`, `c2`, `c3`):

```bash
sed -i 's/^CUBE_CUBESTOR_FRONTEND=.*/CUBE_CUBESTOR_FRONTEND=nbd/' /usr/local/services/cubetoolbox/.one-click.env
```

```bash
systemctl restart cube-sandbox-cubestor cube-sandbox-cubelet
```

### 5.1 Template Start

| Metric | Concurrency 1 | Concurrency 5 | Concurrency 10 |
|---|---:|---:|---:|
| Template start | 185.8 ms | 193.4 ms | 232.0 ms |

Template start in NBD mode is essentially at the same level as NVMe, averaging 232.0 ms at concurrency 10.

### 5.2 Snapshot Creation

| Metric | Concurrency 1 | Concurrency 5 | Concurrency 10 |
|---|---:|---:|---:|
| Snapshot creation (API return) | 214.2 ms | 274.9 ms | 318.3 ms |
| Snapshot upload ready (`remote_status=ready`) | 1165.3 ms | 1546.6 ms | 1889.1 ms |
| Total time from snapshot creation to upload ready | 1379.5 ms | 1821.5 ms | 2207.4 ms |

> When the snapshot creation API returns, the snapshot can already be used locally; attempting to use it across nodes before upload finishes will return an error.
>
> Cross-node snapshot usage requires waiting until snapshot upload is ready (`remote_status=ready`).

### 5.3 Snapshot Start

| Metric | Concurrency 1 | Concurrency 5 | Concurrency 10 |
|---|---:|---:|---:|
| Local snapshot start | 192.6 ms | 206.1 ms | 212.1 ms |
| Cross-node snapshot start (c2 → c3) | 1082.8 ms | 1207.7 ms | 1494.2 ms |

Local snapshot start latency is essentially on par with template start.

### 5.4 Pause

| Metric | Concurrency 1 | Concurrency 5 | Concurrency 10 |
|---|---:|---:|---:|
| Pause (API return) | 280.8 ms | 304.0 ms | 417.9 ms |
| Paused package upload ready (`remote_status=ready`) | 1215.9 ms | 1609.8 ms | 1879.8 ms |
| Total time from pause to upload ready | 1496.7 ms | 1913.8 ms | 2297.7 ms |

> When the pause API returns, the sandbox can already be resumed locally; attempting to resume it across nodes before upload finishes will return an error.
>
> Cross-node resume requires waiting until the paused package upload is ready (`remote_status=ready`).

### 5.5 Resume

| Metric | Concurrency 1 | Concurrency 5 | Concurrency 10 |
|---|---:|---:|---:|
| Local resume | 183.8 ms | 237.5 ms | 297.5 ms |
| Cross-node resume (c2 → c3) | 821.9 ms | 1141.9 ms | 2506.1 ms |

Local resume reads directly from the full warm image retained in the `local` tier.

## 6. Conclusions and Recommendations

- **The local tiered architecture ensures low latency and high concurrency scalability.** Under both frontends, local template start (185–243 ms), local snapshot start (184–250 ms), snapshot API (207–332 ms), pause API (266–418 ms), and local resume (175–316 ms) all scaled smoothly across concurrency 1 → 10.
- **Cross-node capabilities passed full verification.** Snapshots created on `c2` cold-started cleanly on `c3`, and sandboxes paused on `c2` were scheduled and resumed on `c3`. All 36 test cells achieved 10/10 valid samples with zero scheduling or device leftovers.
- **`NVMe` is recommended as the default frontend.**
  - On the local lifecycle path, NVMe and NBD perform virtually identically;
  - Operationally, NVMe supports automatic kernel reconnection after an unexpected `cubestord` restart and does not require pre-configuring NBD's `nbds_max` device count limit.
- **Asynchronous upload readiness constraint.** Synchronous API returns for snapshot and pause only indicate that local commit has completed; cross-node consumption must wait for `remote_status=ready`.

For full Cubestor deployment, local quota reclamation, and troubleshooting instructions, see [Cubestor service configuration](/guide/cross-node-snapshot/cubestor).
