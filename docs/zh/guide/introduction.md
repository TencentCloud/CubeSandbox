---
title: 产品简介
description: CubeSandbox 是专为 AI Agent 打造的开源 MicroVM 沙箱基础设施，基于 RustVMM + KVM，具备亚 60ms 冷启动、硬件级强隔离、DAMON 主动内存回收、Cubestor 跨机存储、动态规格扩容、E2B SDK 无缝兼容，以及高可用多形态部署能力。
---

# 产品简介

CubeSandbox 是一款**专为 AI Agent 打造的开源沙箱基础设施** —— 既能安全执行不可信代码，也能托管长驻 Agent 进程与有状态服务。基于 RustVMM + KVM 构建，每个沙箱都是具备独立内核的硬件隔离 MicroVM，冷启动不到 60ms，单实例 VMM 额外内存消耗不足 5MB，并同时原生支持 `x86_64` 与 `ARM64` 双架构。核心系统开源前已在腾讯云生产环境规模化验证，并已入选 CNCF Landscape。

## 核心优势

### 极速启动、超高密度与硬件级隔离

* **⚡ 亚 60ms 冷启动 · 高并发交付**：基于预快照池化与 CubeCoW 写时复制，单并发冷启动平均 **41ms**；50 并发创建平均 **92.4ms**、P95 **121.9ms**，吞吐达 **512 个/秒**（裸金属 [CubeBench v0.7.3](../blog/posts/2026-10-28-cubebench-073.md) 实测）。详见[性能基准](./performance-benchmark.md)。

* **🧠 超低底噪与主动内存回收**：单实例 VMM 额外内存开销 **< 5MB**（空载完整沙箱单 VM 均摊开销约 18–25 MiB），配合内存按需分配、同模板 CoW 只读页共享、默认开启的 Free Page Reporting 与可选的 Linux **DAMON 主动冷页回收**，峰值后闲置内存可自动归还宿主机，单节点可稳定承载数百至数千实例；多核高负载场景还可开启 NUMA 亲和性绑定。详见[沙箱内存节省与回收](./memory-reclaim.md)。

* **🔒 独立内核硬件隔离**：每个沙箱拥有独立的 Guest OS 内核，彻底消除共享内核带来的容器逃逸风险。KVM + eBPF 构成硬件与内核级双重安全边界，可安全执行不可信的 LLM 生成代码。

* **⚙️ x86_64 与 ARM64 全栈原生支持**：从底层 VMM、Guest 内核、基础镜像到自动化部署链路，全栈原生支持 `x86_64` 与 `aarch64（ARM64）` 架构。

### 面向 Agent 的生命周期、弹性规格与状态原语

* **🤖 不只是代码执行，更能托管 Agent 与有状态服务**：同一套生命周期原语同时覆盖一次性代码执行、完整有状态服务栈（Redis、MySQL、浏览器、桌面、开发环境），以及长期运行的 Agent 进程（支持通过 [AgentHub（Preview）](./digital-assistant.md) 托管 OpenClaw 等数字助手）。

* **⏸️ 自动暂停恢复、Hooks 与生命周期 Webhook**：空闲沙箱由计算节点本地自动快照挂起以释放计算资源，下次请求到达时百毫秒级透明恢复；支持进程异常时的[自动重启策略](./lifecycle.md)、模板级 `postStart` / `preStop` 容器钩子，以及集群级[生命周期 Webhook](./webhooks.md) 异步事件通知。

* **📸 快照 · 克隆 · 回滚**：基于 CubeCoW Copy-on-Write 引擎与增量脏页追踪实现百毫秒级检查点，全量内存快照自动跳过零页与未映射页以大幅瘦身提速；支持回滚到任意保存状态、从同一检查点分叉多条探索分支、低存储成本的仅文件系统（FS-only）快照，以及快照 TTL 到期自动清理。详见[快照、回滚与克隆](./snapshot-rollback-clone.md)。

* **📐 免重建模板的动态规格扩容**：无需为不同算力与磁盘档位维护多份模板 —— 基于同一份预热快照创建沙箱时，即可按需热插拔扩展 CPU 与内存并在线扩大可写 RootFS 容量，弹性交付多档计算规格。详见[动态调整 CPU、内存与 Rootfs](./dynamic-cpu-memory-resize.md)。

* **🧱 分层存储引擎 Cubestor 与跨机迁移（Preview）**：提供全新分层存储引擎 [Cubestor](./cross-node-snapshot/cubestor.md)（[架构说明](../architecture/cubestor-storage.md)）与 [JuiceFS](./cross-node-snapshot/juicefs.md) 共享后端 —— Cubestor 由本地 XFS 承接运行时热读写（[基准实测](../blog/posts/2026-12-04-cubesandbox-cubestor-perf-benchmark.md)模板启动 189ms、本机恢复 175ms），共享层按需拉取并采用紧凑块映射与块级增量同步，支持跨节点暂停恢复、跨机从快照启动及[可插拔共享存储后端](./cross-node-snapshot/cubestor-plugins.md)。详见[跨机迁移说明](./cross-node-snapshot/requirements.md)。

### 零信任网络、解耦存储与生态兼容

* **🔌 无缝 E2B 迁移与多语言 SDK**：原生兼容 E2B SDK（覆盖 **E2B 1.0.0 – 2.62.0**，详见[E2B 兼容性与差异](./e2b-compatibility.md)），替换环境变量即可切换、业务代码零改动；同时提供官方 [Python](./tutorials/sdk/python.md)、[Go](./tutorials/sdk/go.md)、[Node.js](./tutorials/sdk/nodejs.md) SDK 及可选的自研 Rust 版沙箱守护进程 `cube-envd`。

* **🛡️ 凭据保险箱与细粒度出口管控**：敏感密钥始终留在控制面，永不进入沙箱、模型上下文或日志。[CubeEgress](./security-proxy.md) 提供 L7 域名/路径/端口过滤、凭据动态注入与完整审计日志；[网络策略](./network-policy.md)支持 IP/域名 + 协议 + 端口级出网规则，配合[路由感知出网](./route-aware-egress.md)与[沙箱间互访](./sandbox-to-sandbox.md)满足企业级零信任隔离需求。

* **💾 解耦式 Volume 与运行中热挂载**：提供兼容 E2B 标准的 [Volume 框架](./volume.md)，存储与沙箱生命周期完全解耦，支持向运行中的沙箱动态热挂载卷、SDK 经 S3 预签名 URL 直接读取卷内容绕开控制面，并支持通过[插件](./volume-plugin.md)接入 S3、COS、JuiceFS、NFS 等存储后端与动态凭证绑定。

### 极简部署、高可用与生产级运维

* **🚀 全场景开箱即用与 K8s 灰度升级**：一键脚本几分钟即可拉起完整环境，支持无 `/dev/kvm` 云服务器的 [PVM 部署](./pvm-deploy.md)、[裸金属部署](./bare-metal-deploy.md)、[多机集群部署](./multi-node-deploy.md)、[离线部署](./offline-deploy.md)、[Kubernetes（Helm）部署](./kubernetes/)与[混合部署（K8s 控制面 + 物理机/虚拟机数据面）](./hybrid-deploy.md)（详见[生产部署选型指南](./deployment-selection.md)）。K8s 计算面采用 Pod Network 隔离，并支持基于 Helm 的[分批蓝绿灰度升级与回滚](./kubernetes/upgrade.md)，升级期间自动保护存量沙箱与卷挂载。

* **🩺 生产高可用与故障恢复**：支持无状态多副本[控制面高可用](./high-availability/control-plane.md)与多副本代理[数据面高可用](./high-availability/data-plane.md)（Helm 默认双副本）；计算节点故障或维护下线时支持一键[跨节点驱逐与重建](./node-operations.md)，宿主机重启后自动拉起本地沙箱，并配合 `NodeID` 动态路由跟随与机型分组保障业务连续性。

* **📦 高效模板系统**：一步将 [OCI 镜像转化为模板](./tutorials/template-from-image.md)，支持模板别名、自定义 CA 证书注入、将运行中沙箱提交为模板、从模板商店安装预设，以及基于极简制品指纹的跨模板缓存复用与 S3 预签名高速直连分发。详见[模板概览](./templates.md)。

* **🖥️ Web 管理控制台与端到端可观测性**：内置 [WebUI 控制台](./webui.md)（安装后直接访问 `:12088`），可视化管理沙箱、模板、节点与版本矩阵；提供 [OpenTelemetry 全生命周期分布式追踪](./tracing.md)（贯通控制面、数据面与沙箱内 Agent）以及开箱即用的 [Prometheus / Grafana 指标与日志采集](./observability.md)，并支持[可扩展调度插件](./scheduler-plugin.md)（内置 / CEL / 外部 gRPC）与[模板级 QoS](./qos.md)。

## 5 行代码无缝接入

已有 E2B 项目无需修改业务代码，只需将请求指向你的 CubeSandbox 服务即可切换到私有化硬件隔离沙箱：

```bash
export E2B_API_URL="http://127.0.0.1:3000"
export E2B_API_KEY="e2b_000000"
```

```python
from e2b_code_interpreter import Sandbox  # 直接沿用 E2B SDK

with Sandbox.create(template="<你的模板ID>") as sandbox:
    result = sandbox.run_code("print('Hello from CubeSandbox!')")
    print(result)
```

完整部署与运行步骤见[快速开始](./quickstart.md)，API 兼容范围见[E2B 兼容性与差异](./e2b-compatibility.md)。

## 典型适用场景

* **代码解释器与 Coding Agent**：为模型生成的代码、Shell 命令与研发工具提供强隔离执行环境，已支持 [Claude Code](./integrations/claude-code.md)、[LangGraph](./integrations/langgraph.md)、[OpenAI Agents SDK](./integrations/openai-agents-sdk.md)、[Google ADK](./integrations/google-adk.md) 等主流生态（详见[框架与工具集成](./integrations/)）。
* **浏览器与桌面自动化（Computer Use）**：在独立 MicroVM 中运行无头 Chromium（Playwright）或完整 [Ubuntu 桌面](./integrations/ubuntu-desktop.md)，会话之间彻底隔离。
* **常驻有状态 Agent 与云端工作空间**：借助自动暂停/恢复、运行中热挂载 Volume、Cubestor 跨机容灾与安全出口代理，长期托管开发环境、数据库与专属 Agent 实例。
* **大规模并发评测与 RL Rollout**：利用亚 60ms 启动、DAMON 高密度内存回收、动态规格扩容与快照克隆/回滚，高效支撑 SWE-bench 自动化评测与强化学习并行采样。

更多真实业务落地实践，请参阅[应用案例](./usecases/)与[示例项目](./tutorials/examples.md)。

## 方案对比

| 指标 | Docker 容器 | 传统虚拟机 | CubeSandbox |
| --- | --- | --- | --- |
| **隔离级别** | 低（共享内核 Namespace） | 高（独立内核） | **硬件级强隔离（独立内核 + eBPF）** |
| **启动速度** | 约 200ms | 秒至分钟级 | **亚 60ms（单并发均值 41ms）** |
| **内存开销** | 低（共享内核） | 高（完整 Guest OS） | **超低（VMM < 5MB，CoW 共享页 + DAMON 回收）** |
| **单机部署密度** | 高 | 低 | **高（单节点可达数百至数千实例）** |
| **动态规格扩容** | 需重建容器或受限 cgroup 调整 | 手动调整，多需重启 | **✅ 创建时按需扩容 CPU / 内存 / RootFS（免重建模板）** |
| **自动暂停 / 恢复** | 需自行编排 | 手动挂起，恢复较慢 | **✅ 平台原生托管（百毫秒级恢复）** |
| **快照 / 克隆 / 回滚** | 仅文件系统层，难留内存态 | 支持（秒至分钟级） | **✅ 百毫秒级（全状态 / FS-only，支持 TTL）** |
| **跨机恢复与故障迁移** | 需自行迁移 | 需共享存储与热迁移方案 | **✅ Cubestor / JuiceFS（Preview）+ 故障驱逐重建** |
| **E2B SDK 兼容** | 无 | 无 | **✅ 即插即用（覆盖 E2B 1.0.0 – 2.62.0，零代码改动）** |
| **Agent 托管** | 需自行搭建 | 需自行搭建 | **✅ 原生支持（AgentHub，Preview）** |

## 下一步

### 快速上手

* [快速开始](./quickstart.md) — 四步从零部署并运行第一个隔离沙箱。
* [E2B 兼容性与差异](./e2b-compatibility.md) — 逐项核对 E2B SDK 兼容版本与扩展能力。
* [示例项目](./tutorials/examples.md) / [框架与工具集成](./integrations/) — 代码执行、浏览器、LangGraph、Claude Code 等端到端示例。

### 选择部署方式

* [PVM 部署](./pvm-deploy.md) — 在无 `/dev/kvm` 的普通云服务器上快速部署。
* [裸金属部署](./bare-metal-deploy.md) / [本地构建部署](./self-build-deploy.md) — 原生 KVM 物理机或源码构建单机部署。
* [多机集群部署](./multi-node-deploy.md) / [离线部署](./offline-deploy.md) — 横向扩展到多节点集群或无公网内网环境部署。
* [生产部署选型指南](./deployment-selection.md) — 对比全 K8s 与混合部署的取舍。
* [混合部署](./hybrid-deploy.md) / [Kubernetes 部署](./kubernetes/) / [K8s 升级](./kubernetes/upgrade.md) — K8s 控制面 + 物理机/虚拟机数据面，或全 K8s Helm 部署与灰度升级。

### 深入了解与运维

* [架构概览](../architecture/overview.md) / [Cubestor 跨机存储架构](../architecture/cubestor-storage.md) — 了解控制面、数据面与分层存储设计。
* [沙箱生命周期](./lifecycle.md) / [生命周期 Webhook](./webhooks.md) / [快照、回滚与克隆](./snapshot-rollback-clone.md) — 掌握核心状态原语与事件联动。
* [动态调整 CPU、内存与 Rootfs](./dynamic-cpu-memory-resize.md) / [沙箱内存节省与回收](./memory-reclaim.md) — 弹性扩容与单机高密度调优。
* [Cubestor 服务配置](./cross-node-snapshot/cubestor.md) / [跨机迁移说明](./cross-node-snapshot/requirements.md) / [Volume 使用](./volume.md) — 跨机存储与运行中热挂载持久化卷。
* [控制面高可用](./high-availability/control-plane.md) / [数据面高可用](./high-availability/data-plane.md) / [节点相关操作](./node-operations.md) — 生产级高可用部署与节点故障处置。
* [出网安全代理（过滤与凭证注入）](./security-proxy.md) / [WebUI 控制台](./webui.md) / [沙箱可观测性部署](./observability.md) / [分布式链路追踪](./tracing.md) — 零信任安全、可视化运维与 OTel 全链路监控。
* [数字助手（AgentHub）](./digital-assistant.md) / [应用案例](./usecases/) — 托管 AI Agent 实例与真实生产实践。
