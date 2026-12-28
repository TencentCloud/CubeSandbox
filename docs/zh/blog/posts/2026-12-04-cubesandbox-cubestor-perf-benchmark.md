---
title: "CubeSandbox Cubestor 多节点性能基准测试报告"
date: 2026-12-04
author: kamilu
description: 本文公布 CubeSandbox 在三台 PVM 云服务器上使用 Cubestor 方案的性能基准数据
featured: false
weight: 0
---

# CubeSandbox Cubestor 多节点性能基准测试报告

## 一、前言

本文测试 CubeSandbox 使用 **Cubestor** 跨机存储后端的生命周期性能，覆盖本机模板启动、快照制作、本机快照启动、暂停与恢复，以及跨节点快照冷启动和跨节点暂停恢复。测试在同一三节点集群上分别对 Cubestor 的 **NVMe**、**ublk** 与 **NBD** 三种数据面前端执行完整基准。

**重要说明：性能结果与硬件、网络、模板内容、本地盘性能、共享层对象存储与 Redis 延迟、缓存状态和沙箱负载高度相关。** 本文数据仅用于描述本次部署环境下的实测结果，不应直接视为其他环境的性能承诺。

## 二、测试环境

### 2.1 三节点硬件与软件

三台节点均为腾讯云 PVM 云服务器，CPU 和数据盘规格一致，系统盘容量存在差异：

| 节点 | 角色 | CPU | 内存 | 系统盘 | 数据盘 |
|---|---|---|---|---|---|
| c1 | 控制节点 + 计算节点 + 存储服务 | 16 vCPU，AMD EPYC 9754 | 32 GiB（系统显示约 30 GiB） | 500 GiB XFS | 1 TiB XFS，挂载到 `/data` |
| c2 | 计算节点，测试源节点 | 16 vCPU，AMD EPYC 9754 | 32 GiB（系统显示约 30 GiB） | 500 GiB XFS | 1 TiB XFS，挂载到 `/data` |
| c3 | 计算节点，跨节点目标 | 16 vCPU，AMD EPYC 9754 | 32 GiB（系统显示约 30 GiB） | 100 GiB XFS | 1 TiB XFS，挂载到 `/data` |

三台节点的软件环境如下：

| 项目 | 配置 |
|---|---|
| OS | TencentOS Server 4.4 |
| 内核 | `v0.9.1` PVM 宿主机内核（支持 `ublk_drv` 与 `io_uring`） |
| CPU 拓扑 | 1 Socket × 16 Core × 1 Thread，1 个 NUMA 节点 |
| CubeSandbox 组件版本 | `v0.9.1` |
| Cubestor 版本 | `v0.9.1` |

### 2.2 部署拓扑

`c1` 运行 CubeSandbox 控制面、Cubestor 专用 Redis、MinIO 以及一个计算节点 Cubelet；`c2` 与 `c3` 作为计算节点连接 `c1`。每台节点本地运行 `cubestord`，向上通过回环 **NVMe**、**ublk** 或 **NBD** 向内核暴露块设备，向下以 overlay 方式管理本地 XFS 目录（`local`）与共享层挂载点（`share`）。

```mermaid
flowchart TB
    subgraph C1["c1 · 控制节点 + 计算节点 + 存储服务"]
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

    subgraph C2["c2 · 计算节点 / 测试源节点"]
        C2LET["Cubelet"] --> D2["cubestord<br/>NVMe / ublk / NBD"]
        D2 --> L2["local (XFS)"]
        D2 --> R2["share (JuiceFS)"]
    end

    subgraph C3["c3 · 计算节点 / 跨节点目标"]
        C3LET["Cubelet"] --> D3["cubestord<br/>NVMe / ublk / NBD"]
        D3 --> L3["local (XFS)"]
        D3 --> R3["share (JuiceFS)"]
    end

    VOLUME[("共享层 JuiceFS volume<br/>cubestor")]

    C2LET -.->|"注册 / 调度"| CONTROL
    C3LET -.->|"注册 / 调度"| CONTROL
    R1 -->|"挂载"| VOLUME
    R2 -->|"挂载"| VOLUME
    R3 -->|"挂载"| VOLUME
    VOLUME -->|"元数据"| META
    VOLUME -->|"数据块"| OBJECT
```

本机生命周期操作固定调度在 `c2`，跨节点操作固定为 `c2 → c3`，均位于计算节点执行。

### 2.3 Cubestor 与共享层参数

完整部署与参数说明见 [Cubestor 服务配置](/zh/guide/cross-node-snapshot/cubestor)。

### 2.4 沙箱与模板

| 项目 | 配置 |
|---|---|
| 后端 | `cubestor` |
| 镜像 | `cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/sandbox-code:latest` |
| 沙箱规格 | 2 vCPU / 2000 MiB |
| 可写层 | 1 GiB |
| 暴露端口 | 49999、49983 |
| 健康检查 | HTTP 49999 |

## 三、测试脚本与执行方法

该测试脚本期望有三台机器（控制节点1台，计算节点2台），两台计算节点可跨机（cpuid/内核版本一致）。

### 3.1 测试脚本与环境配置

本次基准脚本位于仓库的 `tests/perf/` 目录，**均直接在控制节点 `c1` 执行**

- `tests/perf/cubebench_cubestor_local.py`：执行本机相关测试（模板启动、快照制作与上传就绪、本机快照启动、本机暂停与恢复）。
- `tests/perf/cubebench_cubestor_cross_node.py`：执行跨节点相关测试（跨节点快照冷启动、跨节点暂停与恢复）。
- `tests/perf/cubebench_cubestor_report.py`：将本机与跨节点 JSON 结果渲染为本文对应的 Markdown 表格。

> c1 （控制节点）仅作为脚本的执行节点，实际的本机生命周期操作与跨节点操作均在计算节点 `c2` 与 `c3` 上执行。

在 `c1` 仓库根目录安装本地 Python SDK：

```bash
python3 -m venv /tmp/cube-perf-venv
source /tmp/cube-perf-venv/bin/activate
pip install -e ./sdk/python
```

配置集群环境变量（也可参考 `tests/perf/env.example`）：

```bash
export CUBE_API_URL=http://<cubeapi-host>:3000
export CUBE_PROXY_NODE_IP=<cubeproxy-ip>
export CUBE_CONTROL_NODE=c1
export CUBE_NODES="c1=<c1-ip>,c2=<c2-ip>,c3=<c3-ip>"
# 若集群启用了鉴权，再额外设置：
# export CUBE_API_KEY=<api-key>
```

### 3.2 运行命令

先创建一个模板并记录模板 ID：

```bash
cubemastercli tpl create-from-image \
  --image cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/sandbox-code:latest \
  --writable-layer-size 1G \
  --expose-port 49999 \
  --expose-port 49983 \
  --probe 49999 \
  --backend cubestor
```

再在 `c1` 执行本机生命周期测试：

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

再在 `c1` 执行 `c2 → c3` 跨节点测试：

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

将两份 JSON 渲染为 Markdown 表格：

```bash
python3 tests/perf/cubebench_cubestor_report.py \
  /tmp/cubestor-local-perf.json \
  /tmp/cubestor-cross-perf.json \
  --out /tmp/cubestor-perf-tables.md
```

### 3.3 执行与采样口径

三轮测试（NVMe、ublk 与 NBD）采用完全一致的自动化基准流程与参数：

- **并发度与样本数**：每个场景测试 **1、5、10 并发**，每格保留 **10 个有效样本**
- **Warmup 策略**：`从模板启动` 与 `本机从快照启动` 各执行 **1 批 warmup**，其余场景不执行 warmup（`warmups = 0`）；相邻批次间隔 `round_gap = 3s`。
- **缓存初始化**：每轮测试开始前清空所有历史沙箱，并安全重置三台节点的 `/data/cubelet/cubestor-jfs-cache` 与内核页缓存；同一轮内不同测试格与批次之间不再重复清缓存。
- **统计口径**：记录每个 worker 的 API 返回耗时与异步数据就绪等待耗时，不含测试脚本清理资源或临时隔离节点的时间。表格仅展示每组 10 个有效样本的平均耗时（Avg），单位均为 `ms`。

### 3.4 场景与指标定义

| 操作 | 指标 | 测量方式 |
|---|---|---|
| 从模板启动 | 从模板启动 | 从 `cubestor` 模板在 `c2` 创建沙箱，到 SDK 创建调用返回 |
| 制作快照 | 快照制作（API 返回） | 在 `c2` 对运行中沙箱调用 `create_snapshot` 到 API 返回 |
| 制作快照 | 快照上传就绪（`remote_status=ready`） | `create_snapshot` 返回后，后台上传至共享层并标记 `remote_status=ready` 的等待耗时 |
| 制作快照 | 快照制作到上传就绪总耗时 | 从调用 `create_snapshot` 到控制面记录 `remote_status=ready` 的总耗时 |
| 从快照启动 | 本机从快照启动 | 复用同一个已就绪快照，在 `c2` 创建沙箱到返回 |
| 从快照启动 | 跨节点从快照启动（c2 → c3） | 每个样本在 `c2` 创建唯一新快照并等上传就绪，随后在 `c3` 首次冷启动 |
| 暂停 | 暂停（API 返回） | 在 `c2` 调用 `pause` 到沙箱进入 paused 状态 |
| 暂停 | 暂停包上传就绪（`remote_status=ready`） | `pause` API 返回后，后台上传暂停包至共享层并标记 `remote_status=ready` 的等待耗时 |
| 暂停 | 暂停到上传就绪总耗时 | 从调用 `pause` 到暂停包记录 `remote_status=ready` 的总耗时 |
| 恢复 | 本机恢复 | 在 `c2` 待暂停包 `remote_status=ready` 后，调用 `connect` 到恢复完成 |
| 恢复 | 跨节点恢复（c2 → c3） | 在 `c2` 暂停并等待 `remote_status=ready`，随后调度恢复到 `c3` 完成 |

## 四、NVMe 前端测试结果

### 4.1 从模板启动

| 指标 | 1 并发 | 5 并发 | 10 并发 |
|---|---:|---:|---:|
| 从模板启动 | 128.9 ms | 164.4 ms | 191.6 ms |

从 1 并发到 10 并发仅增加约 63 ms（128.9 → 191.6 ms），并发扩展平稳。

### 4.2 制作快照

| 指标 | 1 并发 | 5 并发 | 10 并发 |
|---|---:|---:|---:|
| 快照制作（API 返回） | 193.7 ms | 259.4 ms | 330.4 ms |
| 快照上传就绪（`remote_status=ready`） | 1170.2 ms | 1614.1 ms | 2116.8 ms |
| 快照制作到上传就绪总耗时 | 1391.7 ms | 1861.4 ms | 2415.0 ms |

快照制作分为本地提交与后台异步上传两阶段：本机 API 返回在 10 并发下平均为 330.4 ms（上传就绪与总耗时取自跨节点测试节实测值）。

> 快照制作 API 返回意味着可以在本地使用该快照，跨机使用该快照会返回错误。
>
> 跨机使用快照需要等待快照上传就绪。

### 4.3 从快照启动

| 指标 | 1 并发 | 5 并发 | 10 并发 |
|---|---:|---:|---:|
| 本机从快照启动 | 151.6 ms | 167.0 ms | 200.5 ms |
| 跨节点从快照启动（c2 → c3） | 892.4 ms | 1221.0 ms | 1590.7 ms |

本机从快照启动与从模板启动基本一致。

跨节点场景下，每个样本均在 `c2` 制作唯一新快照并上传就绪后首次在 `c3` 冷启动。

### 4.4 暂停

| 指标 | 1 并发 | 5 并发 | 10 并发 |
|---|---:|---:|---:|
| 暂停（API 返回） | 236.1 ms | 291.0 ms | 429.9 ms |
| 暂停包上传就绪（`remote_status=ready`） | 1216.7 ms | 1680.1 ms | 2383.1 ms |
| 暂停到上传就绪总耗时 | 1452.8 ms | 1971.1 ms | 2813.0 ms |

> 暂停 API 返回意味着可以在本地恢复，跨机恢复会返回错误。
>
> 跨机恢复需要等待暂停包上传就绪。

### 4.5 恢复

| 指标 | 1 并发 | 5 并发 | 10 并发 |
|---|---:|---:|---:|
| 本机恢复 | 197.3 ms | 244.0 ms | 589.9 ms |
| 跨节点恢复（c2 → c3） | 963.1 ms | 1172.4 ms | 1885.5 ms |

**Cubestor 的本机恢复的性能非常好**，这得益于 Cubestor 的本地恢复通过 follow 的方式做了优化，恢复启动时如果子块未修改则直接读父块的数据，利用父块的 Page Cache 大大提高性能。

## 五、ublk 前端测试结果（v0.9.1）

> 本节为 **`v0.9.1`** 新增 `ublk` 前端实测数据（基于 Linux `ublk_drv` + `io_uring`，要求宿主机内核 >= 6.6 并开启 `ublk_drv` 与 `io_uring`）。与 NVMe 一样，`ublk` 前端也通过 `USER_RECOVERY` 支持 `cubestord` 崩溃重启后的自动恢复，且性能表现更优。

测试 `ublk` 前端需要修改 one-click env 的配置并重启 cubestor 和 cubelet 服务，c1/2/3 均需执行：

```bash
sed -i 's/^CUBE_CUBESTOR_FRONTEND=.*/CUBE_CUBESTOR_FRONTEND=ublk/' /usr/local/services/cubetoolbox/.one-click.env
```

```bash
systemctl restart cube-sandbox-cubestor cube-sandbox-cubelet
```

### 5.1 从模板启动

| 指标 | 1 并发 | 5 并发 | 10 并发 |
|---|---:|---:|---:|
| 从模板启动 | 125.0 ms | 140.8 ms | 185.6 ms |

各并发度下均优于 NVMe，5 并发下较 NVMe 降低 **14.4%**（140.8 ms vs 164.4 ms），10 并发降至 185.6 ms。

### 5.2 制作快照

| 指标 | 1 并发 | 5 并发 | 10 并发 |
|---|---:|---:|---:|
| 快照制作（API 返回） | 180.8 ms | 233.9 ms | 257.4 ms |
| 快照上传就绪（`remote_status=ready`） | 1479.7 ms | 1604.4 ms | 2051.8 ms |
| 快照制作到上传就绪总耗时 | 1694.0 ms | 1836.1 ms | 2294.9 ms |

### 5.3 从快照启动

| 指标 | 1 并发 | 5 并发 | 10 并发 |
|---|---:|---:|---:|
| 本机从快照启动 | 112.6 ms | 140.9 ms | 185.5 ms |
| 跨节点从快照启动（c2 → c3） | 848.4 ms | 1266.7 ms | 1564.8 ms |

### 5.4 暂停

| 指标 | 1 并发 | 5 并发 | 10 并发 |
|---|---:|---:|---:|
| 暂停（API 返回） | 246.0 ms | 287.7 ms | 328.6 ms |
| 暂停包上传就绪（`remote_status=ready`） | 1215.0 ms | 1798.0 ms | 2391.9 ms |
| 暂停到上传就绪总耗时 | 1461.0 ms | 2085.7 ms | 2720.5 ms |

### 5.5 恢复

| 指标 | 1 并发 | 5 并发 | 10 并发 |
|---|---:|---:|---:|
| 本机恢复 | 149.1 ms | 184.5 ms | 222.6 ms |
| 跨节点恢复（c2 → c3） | 863.2 ms | 1207.6 ms | 1787.7 ms |

## 六、NBD 前端测试结果

> 实际部署时推荐使用 ublk 或 NVMe 前端，NBD 前端无法做到 Cubestord 崩溃重启后自动重连。

测试 nbd 前端需要修改 one click env 的配置并重启 cubestor 和 cubelet 服务，c1/2/3 均需执行。

```bash
sed -i 's/^CUBE_CUBESTOR_FRONTEND=.*/CUBE_CUBESTOR_FRONTEND=nbd/' /usr/local/services/cubetoolbox/.one-click.env
```

```bash
systemctl restart cube-sandbox-cubestor cube-sandbox-cubelet
```

### 6.1 从模板启动

| 指标 | 1 并发 | 5 并发 | 10 并发 |
|---|---:|---:|---:|
| 从模板启动 | 142.6 ms | 167.8 ms | 201.6 ms |

### 6.2 制作快照

| 指标 | 1 并发 | 5 并发 | 10 并发 |
|---|---:|---:|---:|
| 快照制作（API 返回） | 205.2 ms | 260.9 ms | 274.3 ms |
| 快照上传就绪（`remote_status=ready`） | 1485.2 ms | 1504.1 ms | 2110.0 ms |
| 快照制作到上传就绪总耗时 | 1747.1 ms | 1769.6 ms | 2396.6 ms |

> 快照制作 API 返回意味着可以在本地使用该快照，跨机使用该快照会返回错误。
>
> 跨机使用快照需要等待快照上传就绪。

### 6.3 从快照启动

| 指标 | 1 并发 | 5 并发 | 10 并发 |
|---|---:|---:|---:|
| 本机从快照启动 | 131.8 ms | 161.2 ms | 186.5 ms |
| 跨节点从快照启动（c2 → c3） | 827.8 ms | 998.4 ms | 1144.2 ms |

本机从快照启动与从模板启动基本一致。

### 6.4 暂停

| 指标 | 1 并发 | 5 并发 | 10 并发 |
|---|---:|---:|---:|
| 暂停（API 返回） | 277.7 ms | 342.1 ms | 383.7 ms |
| 暂停包上传就绪（`remote_status=ready`） | 1223.8 ms | 1687.2 ms | 1934.5 ms |
| 暂停到上传就绪总耗时 | 1501.5 ms | 2029.3 ms | 2318.2 ms |

> 暂停 API 返回意味着可以在本地恢复，跨机恢复会返回错误。
>
> 跨机恢复需要等待暂停包上传就绪。

### 6.5 恢复

| 指标 | 1 并发 | 5 并发 | 10 并发 |
|---|---:|---:|---:|
| 本机恢复 | 205.5 ms | 444.7 ms | 323.8 ms |
| 跨节点恢复（c2 → c3） | 839.2 ms | 1051.7 ms | 1461.3 ms |

本机恢复直接读取保留在 `local` 层的完整热镜像。

## 七、结论与选型建议

- **本地分层架构保证低延迟与高并发扩展性。** 在 `v0.9.1` 的 `ublk` 前端下，本机模板启动（125.0–185.6 ms）、本机快照启动（112.6–185.5 ms）、快照 API（180.8–257.4 ms）、暂停 API（246.0–328.6 ms）以及本机恢复（149.1–222.6 ms）在 1→10 并发范围内均保持平稳增长。
- **`v0.9.1` 下 `ublk` 相比 `NVMe` 具有明显的高并发优势。** 10 并发下 `ublk` 将本机恢复耗时从 589.9 ms 降至 222.6 ms（**-62.3%**），暂停 API 耗时从 429.9 ms 降至 328.6 ms（**-23.6%**），快照制作 API 耗时从 330.4 ms 降至 257.4 ms（**-22.1%**），本机从快照启动降至 185.5 ms（**-7.5%**）。
- **跨节点能力完整验证通过。** 从 `c2` 制作的快照均可在 `c3` 正常冷启动，在 `c2` 暂停的沙箱均可调度恢复至 `c3`，全部测试单元 10/10 有效且无调度或设备残留。
- **前端选型建议**：
  - **优先推荐 `ublk`**：宿主机内核 >= 6.6 且启用 `ublk_drv` 与 `io_uring`（如 `v0.9.1` 默认 PVM 内核）时，推荐启用 `ublk` 前端，性能与高并发扩展性最佳，同时支持基于 `USER_RECOVERY` 的 `cubestord` 异常重启自动恢复；
  - **默认兼容选 `nvme`**：宿主机内核未启用 `ublk_drv`，或在 Kubernetes 环境中希望保持 `cubestord` 非特权运行时，继续使用默认的 `nvme` 前端，同样支持 `cubestord` 重启自动重连且无需预配置 NBD 的 `nbds_max` 上限；
  - **不推荐生产使用 `nbd`**：`cubestord` 异常重启后无法自动重连。
- **异步上传就绪约束。** 快照与暂停的同步 API 返回仅代表本地提交完成，跨节点消费前需等待 `remote_status=ready`。

关于 Cubestor 的完整部署、本地配额回收与排障方法，请参考 [Cubestor 服务配置](/zh/guide/cross-node-snapshot/cubestor)。
