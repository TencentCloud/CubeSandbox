# 架构概览

Cube Sandbox 是一套**面向 AI Agent 场景专门构建的基础设施**，可在数十毫秒内启动具备硬件隔离的 MicroVM。本页介绍系统的整体架构、核心组件及其交互方式。

## 设计原则

| 原则 | 具体体现 |
|------|---------|
| **Agent 优先** | 不局限于经典的"LLM 调用工具 → 沙箱执行 → 返回结果"闭环；生命周期语义、SDK 形态、自动暂停/恢复以及极速克隆/回滚等特性，同样支持在沙箱内直接托管长时运行的 Agent 与有状态服务（如常驻开发环境、Web 服务、数据库等）。 |
| **硬件隔离** | 每个沙箱在 KVM MicroVM 中运行独立的 Linux 内核，不存在共享内核的逃逸面。 |
| **毫秒级启动** | 预快照模板 + RustVMM 恢复路径，实现 100ms 以内的冷启动。 |
| **出网策略** | CubeVS 执行 IP 策略，并将选定的 TCP 流量牵引到 CubeEgress 做域名过滤及按需 HTTPS 检查。 |
| **无状态控制面** | CubeAPI 与 CubeMaster 不保存本地状态，所有协调通过 Redis 完成，可轻松横向扩容。 |
| **高效存储** | CubeCoW 借助内核 `FICLONE` ioctl 实现 O(1) 快照与克隆，零数据拷贝。 |

## 整体架构

![Cube Sandbox 架构图](../../assets/cube-sandbox-arch.png)

```mermaid
flowchart TB
    Client["客户端 / SDK"] -->|兼容 E2B 的 REST| API["CubeAPI"]
    API -->|gRPC| Master["CubeMaster"]
    Master -->|gRPC| Cubelet["Cubelet"]
    Cubelet -->|containerd Shim v2| Shim["CubeShim"]
    Shim -->|KVM API| Hyp["CubeHypervisor<br/>(RustVMM)"]
    Hyp --> VM["MicroVM<br/>(沙箱)"]

    Master -.->|生命周期事件| Redis["Redis"]
    Proxy["CubeProxy"] -.->|元数据查询| Redis
    Client -->|访问沙箱服务| Proxy
    Proxy -->|路由到沙箱| VM

    Cubelet -->|卷操作| CoW["CubeCoW<br/>(xfs-reflink)"]
    VM -->|出站流量| VS["CubeVS<br/>(eBPF)"]
    VS -->|TPROXY| Egress["CubeEgress<br/>(OpenResty)"]
    VS -->|SNAT| Internet["互联网"]
```

## 控制面 vs 数据面

| 层 | 组件 | 职责 |
|----|------|------|
| **控制面** | CubeAPI、CubeMaster、WebUI、Redis | API 网关、调度、状态协调、运维控制台 |
| **数据面** | Cubelet、CubeShim、CubeHypervisor、CubeCoW、CubeVS、CubeEgress、CubeProxy | VM 生命周期、存储、网络、安全策略执行、请求路由 |

控制面是**无状态**的——Redis 是沙箱元数据与生命周期事件的唯一可信源，任意 CubeAPI 或 CubeMaster 实例都可处理任意请求。

数据面是**节点本地**的——每个计算节点运行 Cubelet、CubeShim、CubeHypervisor、CubeVS、CubeEgress，管理驻留在该主机上的沙箱。

## 核心组件

### CubeAPI

基于 **Rust**（Axum）实现的兼容 E2B 的 REST API 网关。将 E2B SDK 调用转换为内部 gRPC，处理鉴权回调并转发至 CubeMaster。只需替换 API URL 等环境变量，即可从 E2B 云无缝切换到 Cube Sandbox。

### CubeMaster

基于 **Go** 实现的集群级编排调度器。接收沙箱创建/销毁/暂停/恢复请求，依据资源可用性选择目标节点，将工作分发给 Cubelet，并将生命周期事件发布到 Redis。

### CubeProxy

基于 **OpenResty**（nginx + Lua）实现的反向代理与请求路由组件。支持两种路由模式，共享同一份 Redis 沙箱元数据：

- **Host 模式**：解析 `Host` 头中的 `<port>-<sandbox_id>.<domain>`。
- **路径模式**：解析 URL 中的 `/sandbox/<sandbox_id>/<port>/...`（在不便配置泛解析 DNS 与 TLS 时尤其方便，详见 [HTTPS 与域名指南](../guide/https-and-domain.md)）。

CubeProxy 按已发布的路由转发流量。已鉴权的请求没有可拨路由时，它可以请求 CubeMaster 唤醒沙箱；CubeMaster 核对暂停快照和 `auto_resume` 策略。空闲检测不经过 CubeProxy：Cubelet 在节点本地观测映射端口入站 TCP 流量并上报到期候选，由 CubeMaster 决定暂停或删除。详见[沙箱生命周期](../guide/lifecycle.md)。

### Cubelet

基于 **Go** 实现的节点本地调度组件。管理单节点上所有沙箱实例的完整生命周期（创建 → 运行 → 暂停 → 恢复 → 快照 → 销毁）。与 containerd 集成完成镜像拉取，与 CubeCoW 集成完成卷管理。

### CubeShim

基于 **Rust** 实现 **containerd Shim v2** 接口，作为容器运行时抽象与实际 MicroVM 之间的桥梁。负责沙箱资源准备（rootfs、内存文件、内核）、VM 启动/恢复、vsock 通信，以及用于自动暂停的原地快照。

### CubeHypervisor

基于 **RustVMM** + **KVM** 构建的轻量级 VMM（虚拟机监视器）。管理 MicroVM 生命周期：vCPU 配置、内存区域、virtio 设备（block、net/vsock、fs）、启动、暂停、快照与恢复。经过 seccomp 加固，系统调用面最小化。

### CubeVS（网络虚拟化）

基于 eBPF 的内核态网络数据面。三个挂载在关键位置的 BPF 程序提供：

- **按沙箱粒度的 SNAT/DNAT**，无 iptables 规则膨胀。
- **有状态连接追踪**，支持协议感知的超时（TCP 11 状态机、UDP、ICMP）。
- **LPM-trie 网络策略**，线速执行。
- **ARP 代理**，用于点对点 TAP 链路。

详见 [CubeVS 网络模型](./network.md)。

### CubeCoW（存储引擎）

基于 **Rust** 实现的精简配置卷管理库，通过内核 `FICLONE` ioctl 在 XFS (reflink) 上实现 O(1) 快照与克隆。核心特性：

- 快照仅为元数据操作（共享 extent，零字节拷贝）。
- 扁平快照模型——删除任一快照不影响其他快照。
- **增量脏页追踪**：快照仅持久化自上次快照以来发生变更的匿名（脏）内存页，未变更页通过 reflink 继续共享，从而最小化写放大和快照体积。
- Cubelet 通过 CubeCoW 完成所有 rootfs 与内存卷操作（创建、克隆、快照、删除）。

### CubeEgress（出网安全代理）

CubeEgress（OpenResty + Lua）通过 TPROXY 接收选定的 HTTP 和 HTTPS 连接：

- **域名过滤**——按 SNI、host、method、scheme 或 path 放行/拒绝。
- **凭据注入**——追加 `Authorization` 头，使密钥永不进入沙箱。
- **访问审计**——可将代理判定记录到每台主机的 JSONL 审计日志。

对于 HTTPS，CubeEgress 在 `:8443` 预读 ClientHello SNI。由 `rules` 管辖的连接转至 `127.0.0.1:18443` 解密检查，客户端必须信任 CubeEgress 根 CA。其他连接若由域名授权或[沙箱 IP 策略](../guide/network-policy.md#default-allow-scope)放行，则透传并保留上游证书。

CubeEgress 将放行的流量转发至沙箱的原目的 IPv4 地址和端口，不自行解析域名。HTTP Host 和透传 SNI 只是客户端声明，不能证明目标归属于该域名。HTTPS MITM 按原始 SNI 校验上游证书。

### WebUI

基于浏览器的管理控制台（`:12088`）。无需 CLI 即可完成沙箱、模板、节点及版本矩阵管理。详见 [WebUI 指南](../guide/webui.md)。

## 请求生命周期

一次典型的 `Sandbox.create()` 调用在系统中的流转如下：

```mermaid
sequenceDiagram
    participant C as 客户端 / SDK
    participant A as CubeAPI
    participant M as CubeMaster
    participant R as Redis
    participant L as Cubelet
    participant S as CubeShim
    participant H as CubeHypervisor
    participant V as CubeVS

    C->>A: POST /sandboxes (兼容 E2B)
    A->>M: gRPC CreateSandbox
    M->>M: 选择目标节点（资源匹配）
    M->>L: gRPC RunCubeSandbox
    L->>L: 准备 rootfs（从模板 CubeCoW 克隆）
    L->>S: containerd Shim v2 → Create + Start
    S->>H: launch_vmm() → create_vm() → restore_vm()
    H-->>S: VM 就绪（vsock 监听中）
    S-->>L: Task 已启动
    L->>V: AddTAPDevice + AttachFilter
    L-->>M: 沙箱运行中
    M->>R: 发布生命周期事件
    M-->>A: 沙箱 ID + 元数据
    A-->>C: 201 { sandbox_id, ... }
```

## 存储层

```
模板（只读基础）
  └── FICLONE ──→ 沙箱 rootfs 卷 (CoW)
                      ├── FICLONE ──→ 快照 A
                      └── FICLONE ──→ 克隆 1、克隆 2、...
```

- **模板创建**：OCI 镜像 → Buildkit → rootfs + 冷启动 → 内存快照 → 注册为模板。
- **沙箱启动**：Cubelet 通过 CubeCoW 克隆模板的 rootfs 与内存卷（O(1)，零数据拷贝），随后 CubeShim 从内存快照恢复 VM。
- **增量快照**：仅写入匿名（脏）页，基础页通过 reflink 与上一次快照共享。

## 网络层

每个沙箱分配一个独立的 TAP 设备。CubeVS 的三个 eBPF 程序在内核态处理全部数据面转发：

| 程序 | 挂载点 | 方向 | 职责 |
|------|--------|------|------|
| `from_cube` | TAP 的 TC ingress | 沙箱 → 主机 | SNAT、策略、ARP 代理 |
| `from_world` | 主机网卡的 TC ingress | 外部 → 主机 | 反向 NAT、端口映射 |
| `from_envoy` | cube-dev 的 TC egress | 代理 → 沙箱 | DNAT、透明代理支持 |

无 iptables 规则、无 Linux Bridge、无 OVS——每个边界均为纯 eBPF。

## 安全层

安全在多个层面得到强制：

1. **硬件隔离**——每个沙箱拥有独立内核的 KVM MicroVM。
2. **网络隔离**——CubeVS 默认拒绝私网/链路本地地址段，支持按沙箱粒度的放行/拒绝策略。
3. **出网控制**——CubeEgress L7 代理 + 域名白名单。
4. **凭据保险库**——通过改写请求头注入密钥，绝不暴露给沙箱或模型上下文。
5. **Seccomp**——CubeHypervisor 以最小系统调用白名单运行。
6. **鉴权**——CubeAPI 支持可插拔的鉴权回调。

## 支撑设施

| 组件 | 职责 |
|------|------|
| **Redis** | 沙箱元数据、生命周期事件流、CubeProxy 路由表，以及自动暂停/恢复协调所需的分布式锁等共享状态。 |
| **containerd** | 各节点上的镜像拉取、存储与 CRI 集成。CubeShim 注册为 Shim v2 运行时。 |
| **Buildkit** | 模板构建引擎——将 OCI 镜像转换为 Cube Sandbox 可用的 rootfs + 快照包。 |

## 下一步

- [CubeVS 网络模型](./network.md) —— 深入了解 CubeVS、流量路径、会话追踪与策略引擎。
- [沙箱生命周期](../guide/lifecycle.md) —— 状态模型、自动暂停与自动恢复。
- [快照、回滚与克隆](../guide/snapshot-rollback-clone.md) —— 基于 CubeCoW 的高级 API。
- [跨机迁移](../guide/cross-node-snapshot/requirements.md) —— 通过 JuiceFS 在其他节点执行 Pause / Resume / FromSnap。
- [出网安全代理（过滤与凭证注入）](../guide/security-proxy.md) —— CubeEgress 域名过滤与凭据注入。
- [性能基准](../guide/performance-benchmark.md) —— 冷启动、快照与密度数据。
- [模板概览](../guide/templates.md) —— 三步式模板生命周期。
