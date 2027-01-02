# 混合部署（K8s 控制面 + 物理机 / 虚拟机数据面）

本指南介绍如何采用**混合部署**架构运行 CubeSandbox：**控制面**通过 Helm Chart 部署在 Kubernetes 集群中，**数据面**（计算节点）以独立宿主机模式部署在物理机、裸金属服务器或普通虚拟机（支持原生 KVM 或 PVM）上，并接入 K8s 控制面接受统一编排与代理。

**生命周期升级：** 从含独立生命周期服务的版本升级时，请遵守[生命周期交接与回退要求](./lifecycle.md)，不能直接套用下文的常规滚动更新步骤。

::: tip 为什么选择混合部署？
- **控制面云原生运维**：`cube-master`、`cube-templatecenter`、`cube-api`、`cube-ops`、`cube-proxy`、`cube-webui` 等控制面与入口组件运行在 Kubernetes 中，天然获得多副本、滚动升级、自愈、监控与标准 Ingress/LB 接入能力。
- **数据面零 K8s 耦合**：计算节点直接运行在物理机或虚拟机上，无需向 K8s 引入特权 `cube-node` StatefulSet，避免宿主机网络与 CNI（如 Cilium eBPF）或 Pod Security Admission 的冲突，也不受 kubelet 驱逐或 Pod 重建影响存量沙箱。

如果更看重打标签自动部署，见[生产部署选型指南](./deployment-selection.md)与[Kubernetes 部署](./kubernetes/)。
:::

::: warning 生产环境注意
在将集群暴露到不可信网络前，请参阅[网络加固](./network-hardening.md)与[API 鉴权](./authentication.md)。`CubeMaster`（8089）、`CubeOps`（3010）、`Cubelet` gRPC（9999）与 `ops-agent`（8890）属于内部控制链路，**切勿暴露到公网**，仅允许集群内网互通。
:::

## 1. 架构概览

![CubeSandbox 混合部署架构图](../../assets/hybrid-deploy-arch-zh.svg)

### 组件分工

| 层级 | 部署载体 | 包含组件 | 职责说明 |
| --- | --- | --- | --- |
| **控制面与入口** | Kubernetes（Helm Chart，`cubeNode.enabled=false`） | `cube-master`、`cube-templatecenter`、`cube-api`、`cube-ops`、`cube-proxy`、`cube-webui`、`cubemastercli`；可选内置可观测性（`prometheus`、`loki`/`elasticsearch`、`grafana`、`component-otelcol`） | 集群调度、模板构建与分发、E2B API、节点管理、沙箱流量反代、自动暂停/恢复、控制台、可选集中监控与看板 |
| **依赖存储** | K8s 内置 StatefulSet 或外部托管服务 | MySQL / PostgreSQL、Redis、S3 / COS / MinIO | 元数据存储、路由与超时策略、Volume / 模板制品 / 组件仓库存储 |
| **数据面（计算节点）** | 物理机 / 裸金属 / 虚拟机（`install-compute.sh` + systemd） | `Cubelet`（内置 network runtime / CubeVS）、`CubeShim`、`CubeEgress`、`ops-agent`；可选 `cube-sandbox-otelcol` | 启动与管理 MicroVM 沙箱、节点状态上报、出站透明代理与策略执行、动态配额同步、可选沙箱指标与日志采集 |

## 2. 部署前置要求

### 2.1 控制面要求（Kubernetes 集群）

| 项目 | 要求 | 说明 |
| --- | --- | --- |
| Kubernetes 版本 | **≥ v1.24** | 托管集群（TKE / EKS / ACK 等）或自建 K8s 均可 |
| 客户端工具 | `kubectl`、**Helm ≥ v3.10** | 能够操作目标集群并执行 `helm upgrade --install` |
| 控制面节点规格 | ≥ 1 台（生产建议 ≥ 3 台）；每台 ≥ 4C8G | 仅需为控制面节点打标签 `cube.tencent.com/cube-control=true`，**不要**打 `cube-node=true` |
| 持久化存储与依赖服务 | **建议使用外部高可用 MySQL（或 PostgreSQL）、Redis、S3 服务** | 配合 `controlPlane.artifactStore.s3Backed: true` 可让控制面完全无状态，无需依赖 K8s 侧 StorageClass / PVC；仅在测试环境使用 Chart 内置 MySQL / Redis 或 `fs` 模式时，才需要集群提供可用的 `StorageClass`（可通过 `persistence.storageClassName` 指定） |
| Service 暴露能力 | 内网 `LoadBalancer`（推荐）或 `NodePort` | 计算节点需从集群外访问 `cube-master`（8089）和 `cube-ops`（3010）；客户端需访问 `cube-api`、`cube-proxy`、`cube-webui` |
| 镜像拉取 | 节点可连通官方镜像库，或将所需镜像导入私有镜像仓库 | 官方境外库为 `cube-sandbox-int.tencentcloudcr.com`，中国大陆环境可追加 `-f deploy/kubernetes/chart/values-cn.yaml` 切换至 `cube-sandbox-cn.tencentcloudcr.com`；无公网或使用私有镜像仓库时，详见[第 5 节：离线与私有镜像仓库部署](#offline-deployment) |

### 2.2 数据面要求（物理机 / 虚拟机）

每台作为数据面的物理机或虚拟机需满足以下条件：

- **虚拟化能力（二选一）**：
  - **物理机 / 裸金属 / 支持嵌套虚拟化的虚拟机**：`x86_64` 或 `aarch64`（ARM64）Linux 主机，`/dev/kvm` 存在且可用（`ls -la /dev/kvm`）。
  - **无 `/dev/kvm` 的普通云服务器 / 虚拟机**：仅支持 **`x86_64`**；需先安装 **PVM 宿主机内核** 并重启（推荐操作系统 **OpenCloudOS 9**，也支持 Ubuntu / Debian / RHEL / CentOS），安装数据面时启用 `CUBE_PVM_ENABLE=1`。
- **硬件规格**：单节点最低 **4C8G**、系统盘 ≥ 50 GB；生产环境建议 **16C32G+** 并挂载独立数据盘。
- **文件系统（硬性要求）**：`/data/cubelet` 必须位于 **XFS** 文件系统上（`df -T /data/cubelet` 输出为 `xfs`），否则 `install-compute.sh` 预检会直接中止。生产环境建议为每台计算节点挂载独立数据盘并格式化为 XFS。
- **容器运行时（必需）**：已安装并运行 **Docker**（**不支持 Snap 版 Docker**）。即使计算节点不跑控制面容器，`cube-egress` 仍以宿主机网络 Docker 容器形态运行。
- **cgroup 与内核**：Linux 内核版本 **≥ 5.4**（`uname -r`），cgroup v2 需启用 `cpu` 控制器（或使用 cgroup v1），且需要 **root** 权限执行安装。CubeEgress 要求计算节点内核 **≥ 5.4.259**。见[出网安全代理 · 宿主机内核](./security-proxy.md#宿主机内核)。
- **版本一致**：物理机 / 虚拟机使用的发布包（`cube-sandbox-one-click-<version>-<arch>.tar.gz`）应与 Kubernetes Helm Chart 使用的组件镜像版本保持一致。

### 2.3 网络连通性与端口矩阵

混合部署最关键的前置条件是 **Kubernetes 控制面 Pod 与物理机 / 虚拟机计算节点之间的三层网络双向互通**：

1. **K8s Pod → 计算节点可直连**：`cube-master`、`cube-ops`、`cube-proxy` 等 Pod 必须能够直接路由到每台计算节点的 `CUBE_SANDBOX_NODE_IP`（无需 NAT 回环或跨网段阻断）。通常建议 K8s 节点与物理机 / 虚拟机处于同一 VPC / 内网路由域，且计算节点安全组/防火墙对 K8s Pod CIDR 与 Node CIDR 放行必要端口。
2. **计算节点 → K8s 控制面可达**：计算节点必须能够访问 Kubernetes 暴露出来的 `cube-master`（8089 或对应 NodePort）与 `cube-ops`（3010 或对应 NodePort）地址。
3. **网段不冲突**：计算节点本地 CubeVS 沙箱网段 `CUBE_SANDBOX_NETWORK_CIDR`（默认 `192.168.0.0/18`，掩码范围 `/16`～`/24`）**不得**与宿主机网卡网段、VPC CIDR、Kubernetes Pod CIDR 或 Service CIDR 重叠。

| 方向 | 源端 | 目标端 | 端口 / 协议 | 用途 | 暴露范围建议 |
| --- | --- | --- | --- | --- | --- |
| 数据面 → 控制面 | 计算节点（Cubelet / ops-agent） | K8s `cube-ops` Service | `3010/tcp`（或 NodePort） | 节点注册、心跳上报、ops-agent 拉取配额、`fs` 模式组件下载 | **仅内网** |
| 数据面 → 控制面 | 计算节点（Cubelet / CubeEgress） | K8s `cube-master` Service | `8089/tcp`（或 NodePort） | 拉取 CubeEgress MITM 根 CA（`/cube/ca/*`）、下载模板 rootfs 制品、健康探活 | **仅内网** |
| 数据面 → 对象存储 | 计算节点（Cubelet / s3fs） | 外部 S3 / COS / MinIO | `443/tcp` 或 `9000/tcp` | S3 Volume 挂载、S3 组件仓库预签名下载（可选 JuiceFS / Cubestor） | **仅内网**（或云对象存储端点） |
| 控制面 → 数据面 | K8s `cube-master` Pod | 计算节点（Cubelet gRPC） | `9999/tcp` | 沙箱创建/销毁/暂停/恢复、模板分发、快照操作 | **仅 K8s Pod/Node 网段** |
| 控制面 → 数据面 | K8s `cube-proxy` Pod | 计算节点（CubeVS 端口映射） | `20000-29999/tcp` | 代理转发沙箱 HTTP / HTTPS / WebSocket / gRPC 流量 | **仅 K8s Pod/Node 网段** |
| 控制面 → 数据面 | K8s `cube-ops` Pod | 计算节点（`ops-agent`） | `8890/tcp` | 动态配额配置实时推送（若未放通则退化为 300s 定时拉取） | **仅 K8s Pod/Node 网段** |
| 客户端 → 入口 | SDK / 业务后端 | K8s `cube-api` Service | `3000/tcp`（或 LB/NodePort） | E2B 兼容沙箱控制 API | 按需内网或公网（公网须配[鉴权](./authentication.md)） |
| 客户端 → 入口 | SDK / 浏览器 | K8s `cube-proxy` Service / Ingress | `80/tcp`、`443/tcp`、`9090/tcp` | 沙箱数据面访问入口（`*.domain` / `/sandbox/...`） | 按需内网或公网 |
| 运维 → 入口 | 管理员浏览器 | K8s `cube-webui` Service | `12088/tcp`（或 `port-forward`） | WebUI 管理控制台 | **仅内网 / 办公网白名单** |
| 数据面 → 可观测性（可选） | 计算节点（`cube-sandbox-otelcol`） | 外部或 K8s 暴露的 Prometheus | `9092/tcp`（或外部指标端口） | OTLP/HTTP（`/api/v1/otlp`）或 Remote Write 上报沙箱指标 | **仅内网** |
| 数据面 → 可观测性（可选） | 计算节点（`cube-sandbox-otelcol`） | 外部或 K8s 暴露的 Loki / Elasticsearch | `3100/tcp`（Loki）或 `9200/tcp`（ES） | OTLP/HTTP（`/otlp`）或 ES Bulk 上报沙箱日志 | **仅内网** |
| 运维 → 可观测性（可选） | 管理员浏览器 | 外部或 K8s `cube-grafana` Service | `3001/tcp`（或 `port-forward`） | 查看预置集群 / 节点 / 沙箱指标与日志看板 | **仅内网 / 办公网白名单** |

### 2.4 时钟同步（必需）

Kubernetes 控制面所在的所有节点，以及全部物理机 / 虚拟机计算节点，都必须启用统一的时间同步服务（如 `chrony`、`ntpd`、`systemd-timesyncd` 或 PTP）。

::: warning 保持时钟偏差远小于 15 秒
如果计算节点时间落后于控制面，其上报的心跳可能超过 15 秒的过期窗口，导致 `CubeOps` / `CubeMaster` 将该节点判定为不健康并拒绝调度与模板分发。
:::

### 2.5 持久化存储、外部依赖与可观测性规划

生产环境**强烈建议使用外部高可用 MySQL（或 PostgreSQL）、高可用 Redis（托管主从 / Sentinel / Redis Cluster）以及外部共享 S3 / COS / MinIO**，让 Kubernetes 控制面保持无状态且易于水平扩展：

- **外部数据库（MySQL / PostgreSQL）**：填写 `mysql.host`（或设置 `database.driver: postgres` 并填写 `postgres.host`）后，Chart 会自动跳过内置 MySQL StatefulSet。
- **外部高可用 Redis**：支持单入口高可用（`redis.host`）、Redis Sentinel（`redis.masterName` + `redis.sentinelNodes`）以及原生 Redis Cluster（`redis.clusterNodes`），配置任一外部模式均会自动跳过内置 Redis StatefulSet。
- **对象存储（必须规避内置 MinIO 跨集群不可达问题）**：Helm Chart 默认内置的 MinIO 使用的是 **Headless Service（`clusterIP: None`）**，仅在 Kubernetes 集群内部 DNS 可达，**集群外的物理机 / 虚拟机计算节点无法直接访问**。请在安装前选定以下两种对象存储方案之一：
  - **方案 A：使用外部高可用 S3 / COS / MinIO（推荐，支持完整功能与控制面多副本）**
    - 准备一个 K8s 集群与物理机 / 虚拟机**都能访问**的 S3 兼容对象存储（例如腾讯云 COS、AWS S3、或独立高可用 MinIO）。
    - Helm 侧关闭内置 MinIO（`minio.enabled: false`），配置 `volumeS3.*` 并开启 `controlPlane.artifactStore.s3Backed: true`（CubeOps 组件仓库、S3 Volume 与模板制品存储自动复用该 S3 配置；控制面多副本时还可设置 `controlPlane.master.persistence.enabled: false` 与 `controlPlane.templateCenter.colocateWithMaster: false`，彻底摆脱 K8s PVC 依赖）。
    - 计算节点 `.env` 中填写相同的 `CUBE_S3_*` 配置，即可正常使用 S3 Volume 插件与组件多版本仓库。
  - **方案 B：无外部 S3（文件系统 / PVC 模式，适合快速验证）**
    - Helm 侧关闭内置 MinIO（`minio.enabled: false`）与 S3 制品模式（`controlPlane.artifactStore.s3Backed: false`），将模板制品与组件仓库切换为文件系统后端：`controlPlane.artifactStore.backend: fs`、`cubeOps.store.backend: fs`，开启 `controlPlane.master.persistence.enabled: true` 并保持 `controlPlane.templateCenter.colocateWithMaster: true`，同时将 `cubeOps.store.fs.publicURL` 设为计算节点可达的 `http://<K8s-CubeOps-外部地址>`（此模式需要集群提供可用 StorageClass）。使用默认 `ReadWriteOnce` PVC 时，`master`、`templateCenter`、`cubeOps` 均须设为单副本（`replicas: 1`）；如需多副本，请提供支持 `ReadWriteMany` 的共享存储（如 CFS / NFS）。
    - 此模式下模板构建、分发和组件仓库均可经 HTTP 正常工作，但 S3 Volume 插件不可用（计算节点安装时仅会打印黄色告警并继续）。
- **可观测性规划（可选：指标、日志与看板）**：混合部署不会创建 `node-otelcol` StatefulSet。沙箱资源指标与 `stdout`/`stderr` 日志由每台计算节点本地的 systemd 服务 `cube-sandbox-otelcol.service` 采集并上报。如需启用可观测性，可在以下两种后端方案中二选一（完整指标口径与查询模板详见[沙箱可观测性部署](./observability.md)，链路追踪详见[分布式链路追踪](./tracing.md)）：
  - **外部可观测性平台（生产推荐）**：复用团队已有的 Prometheus（或 VictoriaMetrics）+ Loki / Elasticsearch + Grafana。计算节点直接推送至外部端点，K8s 侧无需部署内置监控组件（如还需采集 K8s 控制面容器日志，可按需开启 `observability.logs.components.enabled: true`）。
  - **K8s 内置可观测性栈（开箱即用）**：在控制面 Helm 中开启 `observability.enabled: true`，自动部署 Prometheus（`9092`）+ Loki（`3100`）或 Elasticsearch（`9200`）+ Grafana（`3001`，内置 5 张看板，依赖集群 `StorageClass`）。由于 Chart 默认创建的是 `ClusterIP` Service，需额外创建内网 `LoadBalancer` / `NodePort` 伴生 Service，让集群外计算节点能够推送指标与日志。

## 3. 部署步骤

整体部署流程如下：

```text
① K8s 准备控制面节点（打标签 / 可选污点）
    ↓
② 编写混合部署控制面 values（cubeNode.enabled=false + Service 暴露 + 存储 + 可选可观测性）
    ↓
③ Helm 安装 K8s 控制面，并记录暴露出的 CubeMaster / CubeOps（及可选 Prometheus / Loki）地址
    ↓
④ 准备物理机 / 虚拟机（KVM 或 PVM 内核、XFS 数据盘、Docker、时钟同步）
    ↓
⑤ 在物理机 / 虚拟机配置 .env（含可选可观测性 Collector）并执行 install-compute.sh 接入控制面
    ↓
⑥ 多节点调度评分与客户端接入配置
```

### 第一步：部署 Kubernetes 控制面

#### 1.1 确认集群就绪并给控制面节点打标签

```bash
kubectl get nodes -o wide
kubectl get storageclass
helm version --short
```

为承载 CubeSandbox 控制面的 K8s 节点打上 `cube-control=true` 标签（如有多台控制面节点，可逐台执行）：

```bash
kubectl label nodes <control-node-1> cube.tencent.com/cube-control=true --overwrite

# 可选：添加污点防止无关业务 Pod 调度到控制面节点
# kubectl taint nodes <control-node-1> cube.tencent.com/control=true:NoSchedule --overwrite
```

::: tip 无需在 K8s 侧标记计算节点
由于数据面运行在集群外的物理机 / 虚拟机上，本步骤**不要**给 K8s 节点打 `cube.tencent.com/cube-node=true` 或 `cube.tencent.com/allow-pvm-bootstrap=true` 标签。
:::

#### 1.2 准备控制面 Helm 配置文件

在独立的本地部署工作目录（例如 `~/cube-deploy/`，建议与代码仓库分离并妥善保管其中的数据库、Redis 与 S3 凭据）中创建 `hybrid-control-plane-values.yaml`。以下示例采用生产推荐的**外部高可用 MySQL + 外部高可用 Redis + 外部 S3**配置（若使用私有镜像仓库，可将[第 5 节：离线与私有镜像仓库部署](#offline-deployment)中的字段合并到此文件中）：

```yaml
# 禁用 K8s 侧计算面工作负载
cubeNode:
  enabled: false

# --- 外部高可用数据库（推荐；填写 host 后自动跳过内置 MySQL StatefulSet） ---
database:
  driver: mysql              # 如使用外部 PostgreSQL，改为 postgres 并配置下方 postgres.*
mysql:
  host: "<ha-mysql-host>"
  port: 3306
  database: "cube_mvp"
  user: "cube"
  password: "<mysql-password>"

# 如使用外部 PostgreSQL：
# postgres:
#   host: "<ha-postgres-host>"
#   port: 5432
#   database: "cube_mvp"
#   user: "cube"
#   password: "<postgres-password>"

# --- 外部高可用 Redis（推荐；自动跳过内置 Redis StatefulSet） ---
# 方式 1：托管高可用 Redis 单入口（host 需填 FQDN 或 IP）
redis:
  host: "<ha-redis-host>"
  port: 6379
  password: "<redis-password>"
  db: 0
# 方式 2：Redis Sentinel（留空 redis.host）
#   masterName: "mymaster"
#   sentinelNodes: "10.0.0.11:26379,10.0.0.12:26379,10.0.0.13:26379"
#   sentinelPassword: ""
# 方式 3：Redis Cluster（留空 redis.host 与 masterName，且 db 必须为 0）
#   clusterNodes: "10.0.0.21:6379,10.0.0.22:6379,10.0.0.23:6379"

# --- 暴露控制面服务供外部物理机/虚拟机计算节点访问 ---
controlPlane:
  artifactStore:
    s3Backed: true           # 模板制品存入外部 S3，支持控制面无状态与多副本高可用
  master:
    replicas: 2              # 生产建议 ≥ 2；单副本测试可设为 1
    persistence:
      enabled: false         # s3Backed=true 时无需 RWO PVC，支持多副本跨节点调度
    service:
      # 推荐使用内网 LoadBalancer（如云厂商内网 LB / MetalLB），
      # 无 LB 环境可改为 NodePort（部署后通过 kubectl get svc 查询分配端口）
      type: LoadBalancer
      port: 8089
  templateCenter:
    replicas: 2              # s3Backed=true 时支持多副本；单副本测试可设为 1
    colocateWithMaster: false
  api:
    replicas: 2
    sandboxDomain: "cube.app"
    service:
      type: LoadBalancer     # 或 NodePort（支持设置 nodePort: 30030）
      port: 3000

cubeOps:
  enabled: true
  replicas: 2
  service:
    type: LoadBalancer       # 或 NodePort
    port: 3010

# --- 数据面代理与 WebUI 入口 ---
cubeProxy:
  enabled: true
  domain: "cube.app"
  advertiseIP: ""            # 可选：填写对外访问 IP 供提示
  # 混合部署中如不希望修改 kube-system/coredns，可设为 false
  configureClusterDNS: true
  service:
    type: LoadBalancer       # 或 NodePort + nodePorts.{http,https,grpc}
  ingress:
    enabled: false           # 若通过 Ingress Controller 暴露，则改为 true 并保持 service.type: ClusterIP
  tls:
    mode: selfSigned         # 试用；生产环境建议使用 existingSecret 或 certManager

webui:
  enabled: true
  service:
    type: ClusterIP          # 默认建议 ClusterIP 配合 port-forward，或改用内网 LB

# --- 外部高可用共享 S3 / COS / MinIO（推荐） ---
minio:
  enabled: false

volumeS3:
  endpoint: "https://<s3-endpoint>"         # 必须同时被 K8s Pod 与物理机/虚拟机访问（MinIO 示例：http://<s3-endpoint>:9000）
  accessKeyId: "<s3-access-key>"
  secretAccessKey: "<s3-secret-key>"
  bucket: "cube-volumes"
  region: "us-east-1"
  pathStyle: false                          # MinIO 或 path-style S3 请设为 true
  extraOpts: ""                             # MinIO 或 path-style S3 请填 "-ouse_path_request_style"
```

::: details 仅测试/PoC 场景：使用 K8s 内置 MySQL / Redis（依赖集群 StorageClass）
如果仅做临时验证、暂无外部数据库与 Redis，可将上方 `mysql` 与 `redis` 段改为留空 `host`（Chart 会自动创建单副本内置 StatefulSet 并申请 PVC，同时必须替换默认 `CHANGE_ME_*` 密码）：

```yaml
mysql:
  host: ""
  password: "replace-me-mysql-password"
  rootPassword: "replace-me-mysql-root-password"

redis:
  host: ""
  password: "replace-me-redis-password"
```
:::

::: details 方案 B：无外部 S3 时的配置片段
如果没有外部 S3 / COS，请删除（或留空）上方的 `volumeS3` 段，并将 `minio`、`controlPlane` 与 `cubeOps` 中的对应字段调整为以下配置（满足 Chart 模板强校验；`cubeOps.store.fs.publicURL` 需设为计算节点可达的 CubeOps 地址，若使用 NodePort 可在首次获取端口后回填并再次 `helm upgrade`）：

```yaml
minio:
  enabled: false

controlPlane:
  artifactStore:
    backend: fs
    s3Backed: false            # 必须关闭 s3Backed（fs 模式与 s3Backed=true 互斥）
  master:
    replicas: 1                # fs 模式使用默认 RWO PVC 时仅支持单副本；多副本需改用 ReadWriteMany PVC（如 CFS/NFS）
    persistence:
      enabled: true            # fs 模式必须开启持久化 PVC
  templateCenter:
    replicas: 1
    colocateWithMaster: true   # 默认 RWO PVC 下必须与 master 同节点调度以共享制品卷

cubeOps:
  replicas: 1                  # fs 模式多副本需配置 cubeOps.store.fs.persistence 为 ReadWriteMany
  store:
    backend: fs
    fs:
      publicURL: "http://<K8s-CubeOps-外部可达IP>:<端口>"
      # 仅测试/PoC 且集群无 StorageClass 时，可额外关闭 PVC（否则 cube-ops 会因无法绑定 PVC 而 Pending）：
      # persistence:
      #   enabled: false
```
:::

::: details 云托管 K8s（如 TKE / ACK / EKS）需要为内网 LB 添加注解或固定 NodePort？
当前 Chart 模板中 `controlPlane.master.service` 与 `cubeOps.service` 仅暴露 `type` 和 `port` 字段。如果云厂商默认把 `LoadBalancer` 创建为**公网**负载均衡，建议将上述两项保持 `type: ClusterIP`，并额外 apply 一个带内网 LB 注解（或固定 NodePort）的伴生 `Service` 指向相同的 Selector，避免把 8089 / 3010 暴露到公网：

```yaml
apiVersion: v1
kind: Service
metadata:
  name: cube-master-internal
  namespace: cube-system
  annotations:
    # 按所用云厂商替换为内网 LB 注解，例如 TKE:
    # service.kubernetes.io/qcloud-loadbalancer-internal-subnetid: subnet-xxxxxxxx
spec:
  type: LoadBalancer
  selector:
    app.kubernetes.io/name: cube
    app.kubernetes.io/instance: cube
    app.kubernetes.io/component: master
  ports:
    - name: cubemaster
      port: 8089
      targetPort: cubemaster
---
apiVersion: v1
kind: Service
metadata:
  name: cube-ops-internal
  namespace: cube-system
  annotations:
    # 按所用云厂商替换为内网 LB 注解
spec:
  type: LoadBalancer
  selector:
    app.kubernetes.io/name: cube
    app.kubernetes.io/instance: cube
    app.kubernetes.io/component: ops
  ports:
    - name: http
      port: 3010
      targetPort: http
```
:::

::: details 可选：在 K8s 控制面启用 Chart 内置可观测性栈（Prometheus + Loki / ES + Grafana）
如不使用外部监控平台、希望直接在 K8s 控制面部署内置可观测性后端（依赖集群提供可用 `StorageClass`），可在 `hybrid-control-plane-values.yaml` 中追加以下片段（或单独保存为 `observability-values.yaml` 通过额外 `-f` 传入）：

```yaml
observability:
  enabled: true
  # 写入指标与日志的集群标签，需与物理机/虚拟机 .env 中的 CUBE_OBSERVABILITY_CLUSTER_ID 保持一致
  clusterId: "cube-hybrid-prod"
  backend:
    enabled: true
    # 仅测试/PoC 且集群无可用 StorageClass 时，需将 prometheus、loki（或 elasticsearch）、grafana 的
    # persistence.enabled 均显式设为 false（默认均为 true），避免 Pod 因 PVC Pending：
    # prometheus:
    #   persistence:
    #     enabled: false
    # loki:
    #   persistence:
    #     enabled: false
    grafana:
      serviceType: ClusterIP        # 默认通过 port-forward 访问，也可改用内网 LB
      # persistence:
      #   enabled: false
      # 生产环境建议提前创建 Secret 并配置 existingSecret 管理管理员密码
      # existingSecret: "cube-grafana-admin-custom"
  logs:
    enabled: true
    backend: loki                   # 默认 loki；如需使用 Elasticsearch 改为 elasticsearch
    components:
      enabled: true                 # 可选：同时采集 K8s 控制面组件容器日志
```

**关键步骤（暴露给集群外计算节点）**：Chart 默认创建 `ClusterIP` 类型的 `cube-prometheus`（`9092`），以及 `cube-loki`（`3100`）**或** `cube-elasticsearch`（`9200`）Service（按 `observability.logs.backend` 创建其一），集群外的物理机 / 虚拟机无法直接访问。Helm 安装完成后，需额外 apply 以下内网 `LoadBalancer`（或 `NodePort`）伴生 Service 将接收端口暴露到内网：

```yaml
apiVersion: v1
kind: Service
metadata:
  name: cube-prometheus-internal
  namespace: cube-system
  annotations:
    # 按所用云厂商替换为内网 LB 注解，切勿暴露到公网
spec:
  type: LoadBalancer                # 无内网 LB 时可改为 NodePort
  selector:
    app.kubernetes.io/name: cube
    app.kubernetes.io/instance: cube
    app.kubernetes.io/component: prometheus
  ports:
    - name: http
      port: 9092
      targetPort: 9092
---
apiVersion: v1
kind: Service
metadata:
  name: cube-loki-internal
  namespace: cube-system
  annotations:
    # 按所用云厂商替换为内网 LB 注解，切勿暴露到公网
spec:
  type: LoadBalancer                # 无内网 LB 时可改为 NodePort
  selector:
    app.kubernetes.io/name: cube
    app.kubernetes.io/instance: cube
    app.kubernetes.io/component: loki
    # 若日志后端选用 elasticsearch，将上方 component 改为 elasticsearch，并将下方端口改为 9200
  ports:
    - name: http
      port: 3100
      targetPort: 3100
```
:::

::: details 可选：对接外部可观测性平台时同时采集 K8s 控制面组件容器日志
如果团队已有外部 Prometheus + Loki / Elasticsearch + Grafana，且仅采集计算节点沙箱数据，**K8s 侧无需开启 `observability.enabled`**（直接跳到步骤 3.2 配置计算节点即可；如需将预置 Grafana 看板导入已有 Grafana，可参考[沙箱可观测性部署](./observability.md)执行 `./observability/install.sh dashboards`）。

若希望一并采集 K8s 控制面组件（`cube-master`、`cube-api`、`cube-ops`、`cube-templatecenter`、`cube-proxy`）的容器日志并推送至外部后端，可追加以下配置（注意：关闭内置后端 `backend.enabled: false` 时，Chart 校验要求同时提供 `observability.metrics.otlpEndpoint` 或 `remoteWriteUrl`）：

```yaml
observability:
  enabled: true
  clusterId: "cube-hybrid-prod"
  backend:
    enabled: false
  metrics:
    otlpEndpoint: "https://prometheus.example.com/api/v1/otlp"
    # 如外部后端需要鉴权，先在 cube-system 创建 Secret 并引用：
    # auth:
    #   existingSecret: cube-observability-auth
    #   authorizationKey: metrics-authorization
    #   tenantIdKey: metrics-tenant-id
  logs:
    enabled: true
    backend: loki                                # 或 elasticsearch
    otlpEndpoint: "https://loki.example.com/otlp"
    # esEndpoint: "https://es.example.com:9200"  # backend=elasticsearch 时使用
    # auth:
    #   existingSecret: cube-observability-auth
    #   authorizationKey: logs-authorization
    #   tenantIdKey: logs-tenant-id
    components:
      enabled: true
```
:::

#### 1.3 使用 Helm 安装控制面

::: tip 中国大陆用户
在下方命令中追加 `-f <chart-dir>/values-cn.yaml`，即可从国内镜像源拉取 Cube 自研镜像。注意：`values-cn.yaml` 目前未覆写 `observability.*` 与 `helmTest.*` 辅助镜像（仍指向 DockerHub），在无法直连 DockerHub 的环境中若开启内置可观测性或执行 `helm test`，请结合[第 5.1 节](#offline-deployment)一并覆写这些镜像。
:::

将 `<chart-dir>` 替换为本地 Helm Chart 目录（例如 `CubeSandbox/deploy/kubernetes/chart`）或离线打包后的 Chart `.tgz` 路径，并指定步骤 1.2 创建的配置文件路径：

```bash
helm upgrade --install cube <chart-dir> \
  -n cube-system \
  --create-namespace \
  -f ~/cube-deploy/hybrid-control-plane-values.yaml \
  --wait \
  --timeout 30m
```

#### 1.4 获取并记录控制面访问地址

```bash
kubectl get svc -n cube-system -o wide
```

记录以下地址（后续物理机 / 虚拟机接入会用到）：

- **`MASTER_ADDR`**：`cube-master` 对外可达的 `<内网LB-IP>:8089` 或 `<K8s节点IP>:<master-NodePort>`
- **`OPS_ADDR`**：`cube-ops` 对外可达的 `<内网LB-IP>:3010` 或 `<K8s节点IP>:<ops-NodePort>`
- **（可选，启用 K8s 内置可观测性时）`PROM_ADDR` 与 `LOKI_ADDR` / `ES_ADDR`**：`cube-prometheus-internal`（`9092`）与 `cube-loki-internal`（`3100`，Elasticsearch 场景为 `9200`）对外可达的内网 LB 或 NodePort 地址；同时读取 Grafana 初始管理员密码（用户名为 `admin`）：

```bash
kubectl get secret -n cube-system \
  -l app.kubernetes.io/component=grafana-admin \
  -o jsonpath='{.items[0].data.admin-password}' | base64 --decode; echo
```

同时记下 `cube-api`（`3000`）与 `cube-proxy`（`80`/`443`/`9090`）的访问入口供客户端和验收阶段使用。

---

### 第二步：准备物理机 / 虚拟机数据面节点

以下命令均需在每台计算节点上以 **root** 身份执行（`sudo su root`）。

#### 2.1 确认虚拟化环境（原生 KVM 或 PVM）

- **场景 A：物理机 / 裸金属 / 已开启嵌套虚拟化的虚拟机（x86_64 或 aarch64）**

  直接检查 KVM 设备是否存在且可读写：

  ```bash
  ls -la /dev/kvm
  lsmod | grep kvm
  ```

  确认输出包含 `/dev/kvm` 与 `kvm_intel` / `kvm_amd`（或 ARM64 内核内置 KVM）即可继续下一步。

- **场景 B：无 `/dev/kvm` 的普通云服务器 / 虚拟机（仅 x86_64）**

  按 [PVM 部署](./pvm-deploy.md#第一步安装-pvm-宿主机内核) 为宿主机安装 PVM 内核并重启：

  1. 前往 [GitHub Releases](https://github.com/TencentCloud/CubeSandbox/releases) 或 [CNB Releases（国内）](https://cnb.cool/CubeSandbox/CubeSandbox/-/releases) 筛选 `kernel-release`，按发行版下载对应的 PVM 宿主机内核包（RPM 或 DEB）。
  2. 安装内核、设为默认启动项并应用 GRUB 启动参数（`host_grub_config.sh`），然后执行 `reboot`。
  3. 重启后加载并持久化 `kvm_pvm` 模块：

  ```bash
  uname -r               # 期望包含 cubesandbox
  modprobe kvm_pvm
  echo 'kvm_pvm' > /etc/modules-load.d/kvm-pvm.conf
  ls -la /dev/kvm
  lsmod | grep kvm_pvm
  ```

#### 2.2 准备 `/data/cubelet` 的 XFS 文件系统

检查 `/data/cubelet` 所在挂载点是否已为 XFS：

```bash
mkdir -p /data/cubelet
df -T /data/cubelet
```

如果文件系统类型**不是 `xfs`**，请挂载一块独立数据盘（或独立分区）并格式化为 XFS（将 `/dev/vdb` 替换为实际未使用的块设备）：

```bash
mkfs.xfs /dev/vdb
mkdir -p /data/cubelet
mount /dev/vdb /data/cubelet

# 写入 /etc/fstab 确保持久化挂载
UUID="$(blkid -s UUID -o value /dev/vdb)"
echo "UUID=${UUID} /data/cubelet xfs defaults 0 0" >> /etc/fstab

df -T /data/cubelet
```

#### 2.3 检查 Docker、时钟同步与到 K8s 控制面的网络连通性

```bash
# 1) 确认非 Snap 版 Docker 正常运行
docker info >/dev/null && which docker

# 2) 确认时钟同步正常
timedatectl status || chronyc tracking

# 3) 验证到 K8s 控制面的连通性（替换为步骤 1.4 记录的地址）
curl -fsS "http://<MASTER_ADDR>/notify/health"
curl -fsS "http://<OPS_ADDR>/health"
```

确认上述两个健康检查接口均返回成功后再执行安装。

---

### 第三步：在物理机 / 虚拟机上部署数据面

#### 3.1 下载并解压发布包

从 [GitHub Releases](https://github.com/TencentCloud/CubeSandbox/releases) 或 [CNB Releases（国内）](https://cnb.cool/CubeSandbox/CubeSandbox/-/releases) 下载与 Kubernetes Helm Chart **相同版本** 且匹配节点架构（`amd64` / `arm64`）的发布包：

```bash
tar -xzf cube-sandbox-one-click-<version>-<arch>.tar.gz
cd cube-sandbox-one-click-<version>-<arch>
```

#### 3.2 配置 `.env`

```bash
cp env.example .env
```

编辑 `.env`，填写以下关键配置：

```bash
# 部署角色：计算节点固定为 compute
ONE_CLICK_DEPLOY_ROLE=compute

# 当前物理机/虚拟机的主网卡内网 IP（必须能被 K8s 控制面 Pod 直接路由到达）
CUBE_SANDBOX_NODE_IP=<当前计算节点内网IP>

# 关键：K8s 控制面中 cube-master 与 cube-ops 往往拥有不同的 LB IP 或 NodePort。
# 请保持 ONE_CLICK_CONTROL_PLANE_IP 为空，改为分别显式指定以下两个地址！
ONE_CLICK_CONTROL_PLANE_IP=
ONE_CLICK_CONTROL_PLANE_CUBEMASTER_ADDR=<MASTER_ADDR>   # 例如 10.0.1.20:8089 或 10.0.1.10:31889
ONE_CLICK_CONTROL_PLANE_CUBEOPS_ADDR=<OPS_ADDR>         # 例如 10.0.1.21:3010 或 10.0.1.10:31010

# 虚拟化模式：物理机 / 原生 KVM 填 0；PVM 虚拟机必须填 1
CUBE_PVM_ENABLE=0

# 如默认 192.168.0.0/18 与 VPC 或 K8s Pod/Service CIDR 冲突，请指定无冲突私网段（/16~/24）
# CUBE_SANDBOX_NETWORK_CIDR=10.100.0.0/18

# 中国大陆环境建议取消注释，从国内源拉取 cube-egress 镜像
# MIRROR=cn
# 若使用私有镜像仓库，可直接显式指定 cube-egress 镜像地址：
# CUBE_SANDBOX_CUBE_EGRESS_IMAGE=registry.internal.example.com/cube-sandbox/cube-egress:<version>

# 若 K8s 侧采用方案 A（外部 S3），填写与 Helm volumeS3 完全一致的 S3 配置
# （协议 http/https、端口与 path-style 选项必须与控制面 Helm 配置保持一致）
CUBE_S3_ENDPOINT=https://<s3-endpoint>      # MinIO 示例：http://<s3-endpoint>:9000
CUBE_S3_ACCESS_KEY_ID=<s3-access-key>
CUBE_S3_SECRET_ACCESS_KEY=<s3-secret-key>
CUBE_S3_BUCKET=cube-volumes
CUBE_S3_REGION=us-east-1
CUBE_S3_S3FS_EXTRA_OPTS=                    # MinIO 或 path-style S3 请填 -ouse_path_request_style

# --- 可选：启用计算节点可观测性 Collector（采集本机 Cubelet 指标与沙箱日志） ---
# 混合部署中若留空指标/日志端点，脚本会自动回退推导为 CubeMaster 地址（:9092 / :3100），
# 该地址通常未暴露可观测性采集端口，因此必须显式填写可达端点；
# OTLP 仅填基础路径，不要附加 /v1/metrics 或 /v1/logs；clusterId 需与 K8s 侧保持一致。
# ONE_CLICK_ENABLE_OBSERVABILITY=1
# ONE_CLICK_OBSERVABILITY_ROLE=cvm
# CUBE_OBSERVABILITY_CLUSTER_ID=cube-hybrid-prod
# CUBE_LOGS_BACKEND=loki                                      # 如使用 Elasticsearch 改为 elasticsearch
# CUBE_METRICS_OTLP_HTTP_ENDPOINT=http://<PROM_ADDR>/api/v1/otlp
# # 若外部 Prometheus 仅支持 Remote Write，改用下项（与 OTLP 互斥）：
# # CUBE_METRICS_REMOTE_WRITE_URL=https://prometheus.example.com/api/v1/write
# CUBE_LOGS_OTLP_HTTP_ENDPOINT=http://<LOKI_ADDR>/otlp
# # 若日志后端使用 Elasticsearch，改用下项（与 Loki OTLP 互斥）：
# # CUBE_LOGS_ES_ENDPOINT=http://<ES_ADDR>
# # 外部后端需要鉴权时按需开启：
# # CUBE_METRICS_AUTHORIZATION='Bearer <metrics-token>'
# # CUBE_METRICS_TENANT_ID=cube-hybrid-prod
# # CUBE_LOGS_AUTHORIZATION='Bearer <logs-token>'
# # CUBE_LOGS_TENANT_ID=cube-hybrid-prod
# # 外部 Elasticsearch 鉴权使用 CUBE_LOGS_ES_API_KEY 或成对的 CUBE_LOGS_ES_USER / CUBE_LOGS_ES_PASSWORD
# # 可选：开启链路追踪（混合模式下启用 CUBE_TRACES_ENABLED=1 时必须显式填写 CUBE_TRACES_OTLP_ENDPOINT）：
# # CUBE_TRACES_ENABLED=1
# # CUBE_TRACES_OTLP_ENDPOINT=http://<TEMPO_GRPC_ADDR>
```

::: warning 三个常见配置陷阱
1. **不要同时混填 `ONE_CLICK_CONTROL_PLANE_IP` 与不同端口/IP 的 `ONE_CLICK_CONTROL_PLANE_CUBEMASTER_ADDR`**：安装脚本预检会严格比对两者，若不一致将直接报错退出。在 K8s 混合部署中，最稳妥的做法是**将 `ONE_CLICK_CONTROL_PLANE_IP` 留空**，显式填写 `ONE_CLICK_CONTROL_PLANE_CUBEMASTER_ADDR` 和 `ONE_CLICK_CONTROL_PLANE_CUBEOPS_ADDR`。
2. **PVM 虚拟机必须在 `.env` 中修改 `CUBE_PVM_ENABLE=1`**：由于安装脚本会加载同目录 `.env`，仅在命令行前置传入环境变量会被 `.env` 中的 `CUBE_PVM_ENABLE=0` 覆盖。
3. **开启可观测性时必须显式指定指标与日志端点**：当 `ONE_CLICK_CONTROL_PLANE_IP` 留空且未填指标/日志端点时，安装脚本会自动回退到 `ONE_CLICK_CONTROL_PLANE_CUBEMASTER_ADDR` / `CUBEOPS_ADDR` 主机（拼出 `:9092` / `:3100`），而 CubeMaster 入口通常并未暴露采集端口，导致数据静默推送失败。同时 OTLP 端点需填基础路径（如 `.../api/v1/otlp` 与 `.../otlp`），不要附加 `/v1/metrics` 或 `/v1/logs`。
:::

#### 3.3 执行计算节点安装脚本

```bash
sudo ./install-compute.sh
```

`install-compute.sh` 在混合模式下会自动完成以下操作：

1. 安装 `Cubelet`（内嵌 network runtime 与 CubeVS）、`CubeShim`、guest 内核（按 `CUBE_PVM_ENABLE` 选择普通版或 PVM 版）、guest 镜像、`cube-agent.ext4`、`ops-agent` 及 `CubeEgress` 运行时脚本。
2. 将 `Cubelet/dynamicconf/conf.yaml` 中的 `meta_server_endpoint` 指向 K8s `CubeOps`（`OPS_ADDR`），将 `cubemaster_http_addr` 指向 K8s `CubeMaster`（`MASTER_ADDR`）——后续 CubeMaster 下发模板制品下载 URL 时，Cubelet 会自动将域名重写为 `cubemaster_http_addr`，无需计算节点解析 K8s 集群内 DNS。模板制品存放在 S3 时，CubeMaster 还会下发基于其自身 `CUBE_S3_ENDPOINT` 签名的预签名 URL；只有计算节点能访问该地址（HTTPS 时还需信任其证书）才会使用，否则回退到 `cubemaster_http_addr`。若希望始终通过 CubeMaster 下载，在 Helm `global.env` 中设置 `CUBE_MASTER_ARTIFACT_DIRECT_DOWNLOAD_DISABLED=true`。
3. 将 `ops-agent` 指向 K8s `CubeOps`，并监听 `0.0.0.0:8890`。
4. 通过 `cube-egress-prepare.sh` 自动从 K8s `CubeMaster`（`http://<MASTER_ADDR>/cube/ca/...`）拉取与控制面完全一致的 CubeEgress MITM 根 CA，确保 K8s 中构建的模板与计算节点上运行的 `CubeEgress` 信任链一致。
5. 若在 `.env` 中开启了 `ONE_CLICK_ENABLE_OBSERVABILITY=1`，自动安装并启动本机 OpenTelemetry Collector（`cube-sandbox-otelcol.service`），采集 Cubelet 指标与沙箱 `stdout`/`stderr` 日志并推送至指定后端。
6. 启动 `cube-sandbox-compute.target` 下的计算面服务，并自动运行 `quickcheck.sh` 完成基础自检。

新计算节点默认开启全局黑名单。允许调度前核对 `Cubelet/dynamicconf/conf.yaml`：沙箱要访问黑名单网段内的服务时，把对应网段、单 IP（写成 `IP/32`）或 `IP+协议+端口` 写入全局白名单 `common.operator_allow_out`；计算节点或管控服务使用公网 IP 时，把这些地址写成 `IP/32` 或网段加入黑名单。详见[平台全局出网策略](./network-policy.md#平台全局出网策略)。

::: details 可选：为已运行的计算节点增量启用可观测性（不影响存量沙箱）
如果计算节点已经完成部署、事后想补装可观测性 Collector，无需重跑 `install-compute.sh`，直接在计算节点以 root 执行独立脚本即可（离线或无法直连 GitHub 的节点即使配置了 `MIRROR=cn`，安装脚本仍会尝试从 `github.com` 下载 `otelcol-contrib`，请提前准备二进制并通过 `CUBE_OTELCOL_BIN=/tmp/otelcol-contrib` 传入，**切勿直接指向目标安装路径 `/usr/local/bin/otelcol-contrib`**）：

```bash
# 示例：推送至 Loki + Prometheus OTLP（带鉴权时一并传入 *_AUTHORIZATION / *_TENANT_ID）
sudo env \
  CUBE_OBSERVABILITY_CLUSTER_ID=cube-hybrid-prod \
  CUBE_LOGS_BACKEND=loki \
  CUBE_METRICS_OTLP_HTTP_ENDPOINT="http://<PROM_ADDR>/api/v1/otlp" \
  CUBE_LOGS_OTLP_HTTP_ENDPOINT="http://<LOKI_ADDR>/otlp" \
  /usr/local/services/cubetoolbox/observability/install.sh cvm

# 如日志后端使用 Elasticsearch，将上方两项日志变量替换为：
#   CUBE_LOGS_BACKEND=elasticsearch \
#   CUBE_LOGS_ES_ENDPOINT="http://<ES_ADDR>"
```

**升级持久化提示**：直接运行独立脚本不会将 `ONE_CLICK_ENABLE_OBSERVABILITY=1` 写入 `.one-click.env`。若后续通过 `install-compute.sh` 升级计算节点且 `.env` 中仍保留默认 `ONE_CLICK_ENABLE_OBSERVABILITY=0`，升级脚本会自动执行 `observability/install.sh uninstall all` 卸载 Collector。建议同时按步骤 3.2 在 `.env` 中配置 `ONE_CLICK_ENABLE_OBSERVABILITY=1` 及对应端点，确保后续升级持续保留。
:::

#### 3.4 扩容多台计算节点与客户端接入

- **扩容更多计算节点**：在每台新增的物理机或虚拟机上重复**第二步**与**第三步**即可自动注册入集群。多节点集群建议配置 CubeMaster 调度评分，并在扩容后按需执行 `template redo`，详见 [CubeMaster 调度器配置参考](./cubemaster-scheduler-config.md)。
- **客户端连接集群**：通过 K8s 暴露的 `cube-api` 与 `cube-proxy` 接入客户端（支持泛域名 DNS、CubeSandbox SDK 直连、路径模式或 E2B Header 模式），详见[从客户端连接集群](./multi-node-deploy.md#从客户端连接集群)与[HTTPS 证书与域名解析](./https-and-domain.md)。

---

## 4. 部署后的检查

建议按**控制面 → 数据面 → 跨平面注册与连通 → 端到端业务闭环**四个层次逐项验收。

### 4.1 控制面检查（Kubernetes 侧）

1. **确认控制面 Pod 全部 Ready，且未部署任何 K8s 计算面 StatefulSet**：

```bash
kubectl get pods -n cube-system -o wide
kubectl -n cube-system get statefulsets -l app.kubernetes.io/instance=cube,cube.tencent.com/managed-by=cube-node-operator
```

期望结果：
- `cube-master`、`cube-templatecenter`、`cube-api`、`cube-ops`、`cube-proxy`、`cube-webui`、`cube-cubemastercli`（以及启用的内置 MySQL / Redis / Prometheus / Loki 或 ES / Grafana / `component-otelcol`）均为 `Running` 且 `READY`。
- 计算面 StatefulSet 查询应返回空结果。

2. **确认各 Service 暴露正常**：

```bash
kubectl get svc -n cube-system
```

3. **运行 Helm 内置健康测试**：

```bash
helm test cube -n cube-system --timeout 10m
```

期望结果：测试通过（在 `cubeNode.enabled=false` 下，`health-test` 会验证 CubeMaster / CubeOps / CubeAPI / WebUI / CubeProxy 以及内置 DB / Redis / DNS，并自动跳过 K8s 集群内 `cube-node` 检查；测试成功时 Hook Pod 会自动清理，失败时会保留以便执行 `kubectl logs` 排查）。

### 4.2 数据面检查（每台物理机 / 虚拟机）

1. **执行一键冒烟检查（`smoke.sh`）**：

```bash
cd cube-sandbox-one-click-<version>-<arch>
sudo ./smoke.sh
```

`smoke.sh` 会调用 `quickcheck.sh`，逐项验证：
- `cube-sandbox-cubelet.service`、`cube-sandbox-cube-egress-net.service`、`cube-sandbox-ops-agent.service` 处于 `active`
- `ops-agent` 本地健康接口 `http://127.0.0.1:8890/health` 正常
- `Cubelet` 内嵌 network runtime `http://127.0.0.1:9998/v1/policies/dump` 正常
- 远端 K8s `CubeMaster` `/notify/health` 可达
- 当前节点已成功注册至远端 K8s `CubeOps`（`/internal/v1/nodes/<node_id>` 返回包含本机 IP）
- `/data/cubelet/cubelet.sock` 与核心运行时资产文件就绪

2. **检查所有计算面 systemd 服务与 CubeEgress 健康状态**：

```bash
systemctl status \
  cube-sandbox-cubelet \
  cube-sandbox-cube-egress-net \
  cube-sandbox-cube-egress \
  cube-sandbox-ops-agent \
  --no-pager

# 检查 CubeEgress 进程健康
curl -fsS http://127.0.0.1:9091/admin/v1/health
```

3. **核对 CubeEgress CA 与 K8s 控制面一致**：

```bash
# 在计算节点查看 CA 证书指纹
sha256sum /etc/cube/ca/cube-root-ca.crt

# 在 K8s 侧对比 Secret 中的 CA 证书指纹（两者必须完全一致）
kubectl get secret -n cube-system cube-egress-ca \
  -o jsonpath='{.data.cube-root-ca\.crt}' | base64 -d | sha256sum
```

4. **检查虚拟化与磁盘（PVM 虚拟机额外核对）**：

```bash
df -T /data/cubelet            # 期望文件系统为 xfs
ls -la /dev/kvm                # 期望存在且可读写

# 仅 PVM 虚拟机需要核对以下三项：
uname -r                       # 期望包含 cubesandbox
lsmod | grep kvm_pvm           # 期望已加载 kvm_pvm
grep CUBE_PVM_ENABLE /usr/local/services/cubetoolbox/.one-click.env   # 期望 =1
```

5. **检查可观测性 Collector（如已启用）**：

```bash
# 确认 Collector 服务正常且本地健康端点与 Cubelet 指标接口可达
sudo systemctl --no-pager --full status cube-sandbox-otelcol.service
curl -fsS http://127.0.0.1:13133/
curl -fsS http://127.0.0.1:9998/v1/metrics/resource | head -n 20

# 检查最近日志确认无远端推送报错（连接拒绝、401/403、路径错误等）
sudo journalctl -u cube-sandbox-otelcol.service -n 50 --no-pager
```

6. **核对全局黑名单和全局白名单**：

新计算节点默认开启全局黑名单。允许调度前，在各新节点执行 `sudo cubevsmapdump --map global_egress`，并核对 `Cubelet/dynamicconf/conf.yaml` 中的 `common.global_egress_policy` 与 `common.operator_allow_out`。黑名单网段内需要访问的服务按网段、`IP/32` 或 `IP+协议+端口` 写入白名单；公网 IP 的计算节点或管控服务按 `IP/32` 或网段加入黑名单。

### 4.3 跨平面注册与连通性检查

1. **从 K8s 控制面查询已注册的计算节点列表与分组**：

```bash
kubectl exec -n cube-system deploy/cube-cubemastercli -- \
  sh -lc 'cubeopscli --address "$CUBEOPSCLI_ADDRESS" --port "$CUBEOPSCLI_PORT" node list'

kubectl exec -n cube-system deploy/cube-cubemastercli -- \
  sh -lc 'cubeopscli --address "$CUBEOPSCLI_ADDRESS" --port "$CUBEOPSCLI_PORT" node groups'
```

期望结果：每一台物理机 / 虚拟机计算节点均出现在列表中，IP 与 `CUBE_SANDBOX_NODE_IP` 一致，且健康状态为正常（不带 `(down)` 标记）。

2. **验证 K8s 控制面 Pod 可主动访问计算节点端口**：

```bash
# 从 cubemastercli Pod 探测计算节点 Cubelet gRPC (9999) 与 ops-agent (8890)
# （cubemastercli 镜像未预装 nc，使用 bash 内置 /dev/tcp 配合 timeout 探测）
kubectl exec -n cube-system deploy/cube-cubemastercli -- \
  bash -c 'timeout 3 bash -c "exec 3<>/dev/tcp/<计算节点IP>/9999" && timeout 3 bash -c "exec 3<>/dev/tcp/<计算节点IP>/8890" && echo "OK"'
```

3. **确认 WebUI 控制台可见所有计算节点**：

```bash
kubectl -n cube-system port-forward svc/cube-webui 12088:12088
# 浏览器打开 http://127.0.0.1:12088，进入「节点管理」查看节点状态与版本矩阵
```

### 4.4 端到端业务闭环验收

完整验证**模板构建（K8s）→ 制品分发（K8s → 物理机/虚拟机）→ 沙箱调度与启动（物理机/虚拟机）→ 代理数据面访问（K8s CubeProxy → 物理机/虚拟机）**：

1. **构建并分发测试模板**：

```bash
# 国内优先使用 cube-sandbox-cn.tencentcloudcr.com，境外使用 cube-sandbox-int.tencentcloudcr.com
kubectl exec -n cube-system deploy/cube-cubemastercli -- \
  sh -lc 'cubemastercli --address "$CUBEMASTERCLI_ADDRESS" --port "$CUBEMASTERCLI_PORT" \
    tpl create-from-image \
    --image cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/sandbox-code:latest \
    --writable-layer-size 1G \
    --expose-port 49999 \
    --expose-port 49983 \
    --probe 49999'
```

该命令默认会阻塞跟踪构建与分发进度直至状态变为 `READY`（记下输出中的 `<template_id>`）。若使用了 `--detach` 异步提交或终端意外断开，可通过以下命令继续跟踪进度：

```bash
kubectl exec -n cube-system deploy/cube-cubemastercli -- \
  sh -lc 'cubemastercli --address "$CUBEMASTERCLI_ADDRESS" --port "$CUBEMASTERCLI_PORT" \
    tpl watch --job-id <job_id>'
```

2. **创建沙箱并通过 CubeProxy 访问**：

通过 CubeAPI 创建沙箱并使用 CubeProxy 路径模式（无需配置泛域名 DNS）快速验证数据面链路：

```bash
# 创建沙箱（将 <API_ADDR> 替换为 K8s cube-api 地址，<PROXY_HTTP_ADDR> 替换为 K8s cube-proxy HTTP 地址）
SANDBOX_ID="$(curl -fsS -X POST "http://<API_ADDR>/sandboxes" \
  -H 'Content-Type: application/json' \
  -d '{"templateID":"<template_id>"}' | jq -r '.sandboxID')"
echo "Created sandbox: ${SANDBOX_ID}"

# 经 K8s CubeProxy 访问运行在物理机/虚拟机上的沙箱端口 49999
curl -fsS "http://<PROXY_HTTP_ADDR>/sandbox/${SANDBOX_ID}/49999/health"

# 清理测试沙箱
curl -fsS -X DELETE "http://<API_ADDR>/sandboxes/${SANDBOX_ID}"
```

3. **（可选）验证可观测性看板数据**：

如果启用了 K8s 内置可观测性栈，在清理测试沙箱前（或短时间内）可通过端口转发打开 Grafana 核验监控与日志数据：

```bash
kubectl -n cube-system port-forward svc/cube-grafana 3001:3001
```

浏览器打开 `http://127.0.0.1:3001`（用户名 `admin`，密码见步骤 1.4），依次确认预置看板中出现集群（`cluster`）、各物理机 / 虚拟机节点（`node`）与沙箱数据：`cubesandbox-cluster`（集群汇总）、`cubesandbox-node`（节点汇总）、`cubesandbox-sandbox`（单沙箱明细）、`cubesandbox-components`（组件进程指标）、`cubesandbox-network`（CubeVS 流量与 SNAT）以及 `cubesandbox-logs`（沙箱 `stdout`/`stderr` 日志及 **Component logs** 分组）。

上述步骤全部成功，即表明 Kubernetes 控制面与物理机 / 虚拟机数据面的全链路已完全打通。

---

<a id="offline-deployment"></a>

## 5. 离线与私有镜像仓库部署

当目标环境无公网访问（内网机房、隔离网段）或要求所有容器镜像统一走私有镜像仓库（如 Harbor）时，需同时对 **Kubernetes 控制面** 和 **物理机 / 虚拟机计算节点** 做好镜像与离线产物准备，其余安装与验收步骤与第 3、4 节一致。

### 5.1 Kubernetes 控制面（私有镜像仓库与 Helm 字段改写）

1. **导入控制面镜像与 Chart**：
   - 在有公网的环境中，拉取所需版本的控制面组件镜像并推送至私有镜像仓库（保留 `/cube-sandbox/<镜像名>:<tag>` 路径最省心），同时将 `deploy/kubernetes/chart` 目录（或 `helm package` 打包后的 `.tgz`）拷贝到内网操作机。
   - 若私有仓库需要认证，先在 `cube-system` 命名空间创建 `docker-registry` Secret：

   ```bash
   kubectl create namespace cube-system --dry-run=client -o yaml | kubectl apply -f -
   kubectl create secret docker-registry regcred -n cube-system \
     --docker-server=registry.internal.example.com \
     --docker-username=<user> \
     --docker-password=<password>
   ```

2. **需要改写的 Helm 字段一览**：

| 镜像 / 配置类别 | 需要改写的 Helm 字段 | 说明 |
| --- | --- | --- |
| **Cube 自研控制面镜像**（保留 `/cube-sandbox/<镜像名>` 路径） | `global.imageRegistry` | **仅填写仓库主机名（含可选端口）**，如 `registry.internal.example.com`（不要加路径或末尾 `/`）。Chart 会自动把 `cube-master`、`cube-templatecenter`、`cube-api`、`cube-ops`、`cube-proxy`、`cube-webui`、`cubemastercli` 的官方域名替换为该主机 |
| **Cube 自研控制面镜像**（自定义项目路径） | `images.<组件>.repository`（及 `tag`） | 若私有仓库路径不是 `/cube-sandbox/`，需逐项覆盖：`images.master`、`images.templateCenter`、`images.api`、`images.ops`、`images.proxy`、`images.webui`、`images.cubemastercli` |
| **非自研辅助镜像**（**不受 `global.imageRegistry` 改写**，须单独指定） | `images.kubectl.repository`<br/>`helmTest.image.repository`<br/>`helmTest.dnsImage.repository` | `images.kubectl` 用于 `cubeProxy.configureClusterDNS: true` 时的 CoreDNS 配置 Job；`helmTest.*` 用于 `helm test` 验收。若测试环境启用内置数据库 / Redis StatefulSet，还需改写 `mysql.image.repository`、`redis.image.repository`；只要开启 `observability.enabled: true`（无论是否启用内置后端）就必须改写 `observability.otelCollector.image`，仅在 `observability.backend.enabled: true` 时还需额外改写 `observability.backend.{prometheus,loki,elasticsearch,tempo,grafana}.image` |
| **私有仓库拉取凭据** | `imagePullSecrets` | 顶层字段（非 `global` 下），引用已创建的 `docker-registry` Secret，如 `imagePullSecrets: [{ name: regcred }]` |
| **私有仓库自签 / 内部 CA**（可选） | `trustedCACerts.enabled`<br/>`trustedCACerts.certs` 或 `existingConfigMap` | 当 `cube-templatecenter` 从自签证书的私有仓库拉取业务 OCI 镜像构建模板时启用 |

3. **私有镜像仓库 Helm values 示例**（可单独保存为 `private-registry-values.yaml`，安装时与 `hybrid-control-plane-values.yaml` 一起通过多个 `-f` 传入）：

```yaml
# 1. 统一改写所有 Cube 自研镜像的 Registry 主机（保留 /cube-sandbox/<name>:<tag>）
global:
  imageRegistry: "registry.internal.example.com"

# 2. 私有仓库认证凭据（需先在 cube-system 中创建同名 docker-registry Secret）
imagePullSecrets:
  - name: regcred

# 3. 单独改写不受 global.imageRegistry 影响的辅助镜像
images:
  kubectl:
    repository: "registry.internal.example.com/cube-sandbox/alpine-k8s"
    tag: "1.28.15"
  # 若私有仓库项目路径不是 /cube-sandbox/，还需逐项覆盖：
  # master / templateCenter / api / ops / proxy / webui / cubemastercli 的 repository

helmTest:
  image:
    repository: "registry.internal.example.com/cube-sandbox/curl"
    tag: "8.10.1"
  dnsImage:
    repository: "registry.internal.example.com/cube-sandbox/busybox"
    tag: "1.36"

# 若未使用外部托管 MySQL / Redis（仅测试环境启用内置 StatefulSet 时需要）：
# 注意：当前内置 mysql / redis StatefulSet 模板未注入顶层 imagePullSecrets，
# 若私有仓库需要认证，请先将该 Secret 绑定到 cube-system 的 default ServiceAccount：
#   kubectl patch serviceaccount default -n cube-system -p '{"imagePullSecrets":[{"name":"regcred"}]}'
# mysql:
#   image:
#     repository: "registry.internal.example.com/cube-sandbox/mysql"
#     tag: "8.0"
# redis:
#   image:
#     repository: "registry.internal.example.com/cube-sandbox/redis"
#     tag: "7-alpine"

# 只要在 K8s 开启 observability.enabled=true（含仅采集控制面日志到外部后端），就需覆写 otelCollector.image；
# 仅在 observability.backend.enabled=true 时需额外覆写下方 backend.* 镜像：
# observability:
#   otelCollector:
#     image: "registry.internal.example.com/cube-sandbox/opentelemetry-collector-contrib:0.162.0"
#   backend:
#     prometheus:
#       image: "registry.internal.example.com/cube-sandbox/prometheus:v3.13.4"
#     loki:
#       image: "registry.internal.example.com/cube-sandbox/loki:3.7.9"
#     tempo:
#       image: "registry.internal.example.com/cube-sandbox/tempo:2.10.10"
#     grafana:
#       image: "registry.internal.example.com/cube-sandbox/grafana-oss:10.4.18"

# 若私有仓库使用自签/企业根 CA（供 cube-templatecenter 拉取业务 OCI 镜像构建模板）：
# trustedCACerts:
#   enabled: true
#   existingConfigMap: "private-registry-ca"
```

### 5.2 物理机 / 虚拟机数据面（计算节点离线部署）

一键部署包（`cube-sandbox-one-click-<version>-<arch>.tar.gz`）已内置计算节点的全部版本锁定二进制与镜像产物（`Cubelet`、`CubeShim`、`vmlinux`、guest 镜像、`cube-agent.ext4`、`ops-agent`、`mkcert` 等），离线部署计算节点只需提前准备以下三类内容（若同时启用可观测性 Collector，另需准备同架构 `otelcol-contrib` 二进制并通过 `CUBE_OTELCOL_BIN=/tmp/otelcol-contrib` 指定，切勿直接放在目标路径 `/usr/local/bin/otelcol-contrib`）：

1. **离线安装包（与控制面版本一致）**：
   - 在有公网的机器下载对应架构（`amd64` / `arm64`）的一键部署包 `cube-sandbox-one-click-<version>-<arch>.tar.gz` 并拷贝至计算节点。
   - 若计算节点为无 `/dev/kvm` 的 x86_64 虚拟机，额外下载对应发行版的 PVM 宿主内核包（RPM / DEB），离线安装并重启（详见 [PVM 部署](./pvm-deploy.md#第一步安装-pvm-宿主机内核)）。

2. **宿主机系统软件包（无内网 apt / dnf 源时提前安装）**：
   - 若内网已有软件源且包含 Docker Engine（非 Snap 版），可跳过本项。
   - 若完全无软件源，需提前离线安装 **Docker Engine（非 Snap）**、`e2fsprogs`、`util-linux`、`s3fs`、`jq`，以及在宿主机无 `systemd-resolved` 时安装 `dnsmasq`（完整清单见[离线部署指南](./offline-deploy.md)第 1.3 节）。

3. **计算节点容器镜像（`cube-egress` 必需）**：

| 镜像 | 默认引用 | `.env` 覆盖变量 | 说明 |
| --- | --- | --- | --- |
| `cube-egress` | `cube-sandbox-int.tencentcloudcr.com/cube-sandbox/cube-egress:<tag>` | `CUBE_SANDBOX_CUBE_EGRESS_IMAGE` | **必需**（每台计算节点运行透明出站代理）；可在解压后的发布包根目录执行 `jq -r '.components["cube-egress"].version' release-manifest.json`（或 `grep -A2 '"cube-egress"' release-manifest.json`）查看精确 `<tag>` |
| `juicefs` | `cube-sandbox-int.tencentcloudcr.com/cube-sandbox/juicefs:ce-v1.4.2` | 仅在开启 `ONE_CLICK_ENABLE_JFS=1` 时需要 | 启用 JuiceFS 跨机快照时才需准备 |

提供计算节点镜像有两种方式，任选其一：

- **方式 A：使用内网私有镜像仓库（多计算节点推荐）**
  - 将 `cube-egress` 镜像推送至私有仓库；若仓库需要认证，在计算节点执行一次 `docker login registry.internal.example.com`。
  - 在计算节点 `.env` 中显式指定：

  ```bash
  CUBE_SANDBOX_CUBE_EGRESS_IMAGE=registry.internal.example.com/cube-sandbox/cube-egress:<version>
  ```

- **方式 B：纯离线 `docker save` / `docker load`（无内网仓库时）**
  - 在有公网且与目标节点同架构（`amd64` / `arm64`）的机器上拉取并打包：

  ```bash
  # 在有公网的机器上（按实际版本替换 <tag>）
  docker pull cube-sandbox-int.tencentcloudcr.com/cube-sandbox/cube-egress:<tag>
  docker save -o cube-egress.tar cube-sandbox-int.tencentcloudcr.com/cube-sandbox/cube-egress:<tag>
  ```

  - 将 `cube-egress.tar` 拷贝到每台计算节点并导入本地 Docker：

  ```bash
  docker load -i cube-egress.tar
  docker images   # 确认镜像名称与 tag 与 .env 中的引用完全一致
  ```

  - `cube-egress` 启动脚本会优先检查本地 Docker 是否已存在目标镜像；只要本地镜像名与 tag 完全一致（未设 `MIRROR=cn` 对应 `-int`，设 `MIRROR=cn` 对应 `-cn`，或与 `CUBE_SANDBOX_CUBE_EGRESS_IMAGE` 一致），`sudo ./install-compute.sh` 会直接使用本地缓存而不尝试联网拉取。

更多计算节点离线细节与排障可参阅[离线部署指南](./offline-deploy.md)。

### 5.3 离线模板源镜像

在无公网环境中构建沙箱模板时，将所需的业务基础镜像（例如 `sandbox-code:latest`）提前推送至私有镜像仓库；构建模板时直接指定私有仓库镜像地址即可：

```bash
kubectl exec -n cube-system deploy/cube-cubemastercli -- \
  sh -lc 'cubemastercli --address "$CUBEMASTERCLI_ADDRESS" --port "$CUBEMASTERCLI_PORT" \
    tpl create-from-image \
    --image registry.internal.example.com/cube-sandbox/sandbox-code:latest \
    --writable-layer-size 1G \
    --expose-port 49999 \
    --expose-port 49983 \
    --probe 49999'
```

如果私有仓库使用自签 / 企业内部 CA，确保在控制面 Helm values 中开启 5.1 节的 `trustedCACerts` 配置，否则 `cube-templatecenter` 拉取镜像时会报 TLS 证书校验失败。

---

## 6. 常见故障排查

| 现象 | 可能原因 | 排查与处理方式 |
| --- | --- | --- |
| `install-compute.sh` 报错 `ONE_CLICK_CONTROL_PLANE_IP ... conflict` | 同时填写了 `ONE_CLICK_CONTROL_PLANE_IP` 与不同 IP/端口的 `ONE_CLICK_CONTROL_PLANE_CUBEMASTER_ADDR` | 在 `.env` 中清空 `ONE_CLICK_CONTROL_PLANE_IP=`，仅使用 `ONE_CLICK_CONTROL_PLANE_CUBEMASTER_ADDR` 和 `ONE_CLICK_CONTROL_PLANE_CUBEOPS_ADDR` |
| `cubeopscli node list` 能看到节点，但模板分发或创建沙箱超时 | K8s `cube-master` Pod 无法路由到计算节点 `CUBE_SANDBOX_NODE_IP:9999` | 检查 K8s Pod CIDR 到计算节点的路由表、安全组及计算节点本机防火墙是否放通 TCP `9999` |
| 沙箱创建成功，但经 `CubeProxy` 访问返回 `502` / `504` | K8s `cube-proxy` Pod 无法访问计算节点动态映射端口 `20000-29999` | 检查 `cube-proxy` Pod 到计算节点 TCP `20000-29999` 的路由与防火墙放行规则 |
| `cube-sandbox-cube-egress` 启动失败，日志提示 `fetch .../cube/ca/cube-root-ca.crt failed` | 计算节点无法访问 `ONE_CLICK_CONTROL_PLANE_CUBEMASTER_ADDR`，或 K8s `cube-master` 尚未就绪 | 在计算节点测试 `curl -fsS http://<MASTER_ADDR>/cube/ca/cube-root-ca.crt`，并检查 `kubectl logs -n cube-system deploy/cube-master` |
| 节点健康状态反复在健康与 `(down)` 之间抖动 | K8s 控制面节点与计算节点系统时间不同步（偏差接近或超过 15 秒） | 在两侧节点检查并修复 `chrony` / NTP 同步，恢复后可按需执行 `template redo` |
| S3 Volume 挂载失败或组件仓库下载失败 | 计算节点无法访问 S3 端点（例如误用 K8s 内置 MinIO 的 Headless Service 地址），或 `fs` 模式未配置 `cubeOps.store.fs.publicURL` | 确认外部 S3 地址可同时被 K8s Pod 与计算节点访问，且两侧凭据一致；`fs` 模式确认 `cubeOps.store.fs.publicURL` 为计算节点可达地址 |
| 安装预检报 `/data/cubelet ... is not XFS` 或拒绝 Snap Docker | 计算节点磁盘非 XFS，或 Docker 通过 Snap 安装 | 按 2.2 / 2.3 节挂载 XFS 分区至 `/data/cubelet`，并改用官方 apt/dnf 源安装标准 Docker |
| 计算节点开启可观测性后推送地址误指向 CubeMaster IP，或安装报错提示去掉 `/v1/metrics` / `/v1/logs` | 混合部署中未显式填写接收端点时，脚本会回退推导为 `ONE_CLICK_CONTROL_PLANE_CUBEMASTER_ADDR` / `CUBEOPS_ADDR` 主机（通常未暴露 `9092`/`3100`）；或 OTLP 地址多写了路径后缀 | 在 `.env` 中显式配置 `CUBE_METRICS_OTLP_HTTP_ENDPOINT`（或 `CUBE_METRICS_REMOTE_WRITE_URL`）和 `CUBE_LOGS_OTLP_HTTP_ENDPOINT`（或 `CUBE_LOGS_ES_ENDPOINT`），且 OTLP 仅填基础路径 |
| Grafana 看板查不到物理机 / 虚拟机数据，或 `cube-sandbox-otelcol` 日志报连接拒绝 / 超时 | K8s 内置 Prometheus（`9092`）/ Loki（`3100`）/ ES（`9200`）仍为 `ClusterIP` 未对外暴露，或防火墙未放通，或 `clusterId` 不一致 | 按步骤 1.2 中内置可观测性折叠块通过内网 LB / NodePort 暴露接收端口，检查安全组放行，并确认 `CUBE_OBSERVABILITY_CLUSTER_ID` 与 Helm `observability.clusterId` 一致 |

更多日志路径与通用排障手段请参阅[组件日志位置](./troubleshooting/component-log-locations.md)与[部署问题排查](./troubleshooting/deployment.md)。

---

<a id="in-place-upgrade"></a>

## 7. 原地升级

混合部署升级只抓一句话：**控制面走 Kubernetes（Helm），计算节点按蓝绿思路分批排空后再升级，尽量不惊动正在运行的沙箱。**

升级前，先对照目标版本的 Release Notes 选择合适的升级路径：

| 你的情况 | 推荐方案 | 存量沙箱是否中断 | 回滚速度 |
| --- | --- | --- | --- |
| 新版控制面与旧版计算节点**兼容**（绝大多数常规升级） | **[方案 A：同集群蓝绿升级（推荐）](#option-a-in-cluster-blue-green)** | 不中断 | 秒级切回旧节点 |
| 新版控制面与旧版计算节点**不兼容**，且业务**不能停服** | **[方案 B：同 K8s 双控制面蓝绿迁移](#option-b-dual-control-plane-blue-green)** | 不中断 | 秒级切回旧集群 |
| 新版控制面与旧版计算节点**不兼容**，且**允许短时间停服** | **[方案 C：维护窗口停机原地升级](#option-c-maintenance-window-upgrade)** | 维护窗内停服 | 分钟级恢复 |

::: warning 为什么不能直接对在线计算节点重跑 `install-compute.sh`？
`install-compute.sh --mode=upgrade` 虽然会自动保留原配置，但会依次重启 `cubelet`、`cube-egress`、`cube-egress-net` 与 `juicefs` 服务：
- 重启期间，该节点无法响应新建、暂停、恢复或销毁请求；
- `cube-egress` 重启与 TPROXY 规则拆装会打断正在进行的 L7 出站连接；
- 若启用了 JuiceFS，挂载重启会导致该节点上的 JFS 沙箱发生 IO 失败。

因此，**生产环境不要在仍有活跃沙箱的计算节点上直接执行升级**，务必先隔离并排空，再升级。
:::

### 7.1 升级前通用准备（所有方案必做）

动手之前，先确认以下 6 件事已完成：

1. **查看 Release Notes**：确认目标版本是否支持「新版控制面 + 旧版计算节点」混跑，以及是否包含需要停写迁移的数据库变更（例如 PostgreSQL 从 `<= v0.8.0` 升级且涉及 `ADD COLUMN`，见 [Kubernetes 升级指南](./kubernetes/upgrade.md)）。
2. **备份数据库与当前配置**：
   - 备份 MySQL / PostgreSQL 数据库；
   - 保留当前 Helm 使用的 `values.yaml`，并记录当前 release 版本号：
     ```bash
     helm history cube -n cube-system
     ```
3. **准备同版本安装包与镜像**：
   - 控制面 Helm Chart / 镜像版本必须与计算节点 `cube-sandbox-one-click-<新版本>-<架构>.tar.gz` 保持一致；
   - 离线或私有镜像仓库环境，提前同步新版控制面镜像及计算节点 `cube-egress` 镜像。
4. **导入新版组件到 CubeOps 仓库（建议）**：
   - 在 WebUI「组件仓库」导入新版 `one-click` 安装包，使新旧版本的 `cube-shim`、`cube-image`、`cube-agent`、`cube-kernel-scf` 能够共存，避免升级后老模板与老快照失效。
5. **规划宿主机内核变更（仅涉及升级宿主机内核时需要）**：
   - 如果本次同步升级物理机/虚拟机内核（包括 PVM 宿主内核），先通过 `cubeopscli machine-type` 将同 CPU 的计算节点绑定到同一机型，防止跨机恢复因内核小版本不同被拦截。
6. **从 `v0.9.0` 及之前版本升级时核对节点本地全局黑名单 `global_egress_policy` 与全局白名单 `operator_allow_out`**：
   - 计算节点 `--mode=upgrade` 会保留节点本地 `conf.yaml` 网络配置，含 `common.dns_learn_server_ip_check_enabled`（缺键写入 `false`）。升级后节点继续按旧路径学习，直到运维把该键改成 `true`。新加入的计算节点默认开启全局黑名单。沙箱要访问黑名单网段内的服务时，把对应网段、单 IP（写成 `IP/32`）或 `IP+协议+端口` 写入全局白名单。计算节点或管控服务使用公网 IP 时，把这些地址写成 `IP/32` 或网段加入黑名单。详见[平台全局出网策略](./network-policy.md#平台全局出网策略)和[从 v0.9.0 及之前版本升级](./network-policy.md#upgrade-from-v0-9-0)。

<a id="option-a-in-cluster-blue-green"></a>

### 7.2 方案 A：同集群蓝绿升级（推荐）

核心思路：**先升级 K8s 控制面，再把物理机/虚拟机划分为「蓝池（旧版在线）」和「绿池（新版升级）」，逐批执行隔离 → 排空 → 原地升级 → 验收 → 切流。**

#### 前提条件

- 新版控制面兼容旧版计算节点（允许过渡期混跑）；
- 集群至少有 **2 台及以上**计算节点（或少量临时缓冲节点），保证隔离一部分机器时，剩余节点仍能承接线上流量；
- 控制面建议已接入外部高可用 MySQL/PostgreSQL、Redis 与 S3（开启 `controlPlane.artifactStore.s3Backed: true`），确保控制面滚动升级无单点中断。

#### 第 1 步：升级 K8s 控制面

1. 更新本地 `hybrid-control-plane-values.yaml` 中的目标镜像版本（或切换到新版 Chart），保持 `cubeNode.enabled: false` 与原外部依赖配置不变。
2. 执行 Helm 升级（若涉及 PostgreSQL 旧版本 `ADD COLUMN` 迁移，请先按 [Kubernetes 升级指南](./kubernetes/upgrade.md) 摘流并停止旧控制面后再执行）：

```bash
helm upgrade cube <new-chart-dir> \
  -n cube-system \
  -f ~/cube-deploy/hybrid-control-plane-values.yaml \
  --wait \
  --timeout 30m
```

3. 确认控制面 Pod 全部 Ready 并通过健康检查：

```bash
kubectl get pods -n cube-system
helm test cube -n cube-system --timeout 10m
```

> **多副本滚动提示**：在所有 `cube-master` 副本完成升级前，请避免发起跨节点 Resume。

#### 第 2 步：分批蓝绿升级计算节点

将计算节点分为多批（例如先选 **1 台做金丝雀**，验证通过后再按 30%～50% 分批推进）。每一批（绿池）严格按下面 5 步操作：

1. **隔离并排空该批节点**（在 K8s 侧执行；隔离只阻止新调度，不影响存量沙箱）：

```bash
kubectl exec -n cube-system deploy/cube-cubemastercli -- \
  sh -lc 'cubeopscli --address "$CUBEOPSCLI_ADDRESS" --port "$CUBEOPSCLI_PORT" \
    node isolate <node-1> <node-2>'
```

- 等待 **至少 60 秒**，让正在进行的调度请求结束；
- 等待节点上的存量沙箱自然结束（长周期沙箱若启用跨机快照，可先 Pause，在蓝池节点 Resume 承接），确认节点上无活跃沙箱再继续。

2. **在节点上执行原地升级**（以 `root` 身份登录目标物理机/虚拟机）：

```bash
tar -xzf cube-sandbox-one-click-<新版本>-<架构>.tar.gz
cd cube-sandbox-one-click-<新版本>-<架构>

# 注意：不要用新包的 env.example 全量覆盖原配置！
# 仅在需要新增或调整参数时，将变更项写入 .env；否则安装器会自动合并线上 .one-click.env
sudo ./install-compute.sh --mode=upgrade --yes
```

- 升级前，安装器会自动把原配置快照备份到 `/usr/local/services/cubetoolbox/.backup/upgrade-<时间戳>/`。
- `Cubelet/config/config.toml` 会用新包替换而非合并。如果安装后改过该文件，升级会先暂停以防静默覆盖；按提示中的 `diff` 命令确认后通过 `ONE_CLICK_CONFIRM_CONFIG_RESET=1` 继续，升级完成后可参照备份目录中的 `config-changes.diff` 补回自定义修改。详见 [one-click README](https://github.com/TencentCloud/CubeSandbox/blob/master/deploy/one-click/README_zh.md#升级与组件配置文件)。

3. **单节点验收**（在升级后的计算节点执行）：

```bash
# 运行一键冒烟检查
sudo ./smoke.sh

# 核对本机已安装版本
cat /usr/local/services/cubetoolbox/VERSION.txt

# 核对 CubeEgress CA 与 K8s 控制面一致
sha256sum /etc/cube/ca/cube-root-ca.crt
```

同时在控制面通过 `cubeopscli node list` 确认节点健康在线，并通过 `cubeopscli node list --json`（或 WebUI「节点管理」）核对上报的组件版本已更新。

4. **模板预热（消除切流冷启动）**：

在节点仍处于隔离状态时，把线上常用模板提前分发到新升级的节点：

```bash
kubectl exec -n cube-system deploy/cube-cubemastercli -- \
  sh -lc 'cubemastercli --address "$CUBEMASTERCLI_ADDRESS" --port "$CUBEMASTERCLI_PORT" \
    tpl redo --template-id <template-id> --node <node-ip>'
```

5. **放开绿池接流，并观察验证**：

```bash
kubectl exec -n cube-system deploy/cube-cubemastercli -- \
  sh -lc 'cubeopscli --address "$CUBEOPSCLI_ADDRESS" --port "$CUBEOPSCLI_PORT" \
    node unisolate <node-1> <node-2>'
```

- 放开后等待数秒让 `CubeMaster` 调度缓存刷新，再发起创建验收请求（立即请求可能短暂遇到 `no more resource`）；
- 若绿池容量足以承接全量新流量（整池蓝绿），此时可直接 `isolate` 剩余蓝池节点，让旧流量自然排空；
- 观察创建成功率、延迟、`CubeProxy` 错误率、出站访问与监控指标稳定后，对剩余蓝池节点重复第 1～5 步，直至全部节点升级完成。

#### 快速回滚

- **数据面秒级止损（最优先）**：立刻隔离新版节点、放开旧版节点，新流量立刻全部回到旧版本：
  ```bash
  # 在 cubemastercli Pod 中执行
  cubeopscli --address "$CUBEOPSCLI_ADDRESS" --port "$CUBEOPSCLI_PORT" node isolate <新版节点...>
  cubeopscli --address "$CUBEOPSCLI_ADDRESS" --port "$CUBEOPSCLI_PORT" node unisolate <旧版节点...>
  ```
  如需将已升级节点降回旧版软件，切换到**旧版发布包目录**执行：
  ```bash
  sudo ./install-compute.sh --mode=upgrade --allow-downgrade --yes
  ```
- **控制面回滚**：常规场景直接执行 `helm rollback cube <上一版本号> -n cube-system`。

::: warning 涉及动态节点 IP（`HostID`）变更时的回滚顺序
单条 `helm rollback` 会同时回滚所有 Deployment，无法保证 `cube-proxy` 先于 `cube-master` 完成回滚（详见[节点相关操作](./node-operations.md#控制面与数据面如何跟随节点-ip-变更)）。遇到该类变更时，请先回滚 `cube-proxy` 并等其就绪，再回滚 release：

```bash
kubectl rollout undo deploy/cube-proxy -n cube-system
kubectl rollout status deploy/cube-proxy -n cube-system
helm rollback cube <上一版本号> -n cube-system
```

若数据库已执行不可逆迁移，需结合数据库备份评估回档。
:::

<a id="option-b-dual-control-plane-blue-green"></a>

### 7.3 方案 B：同 K8s 双控制面蓝绿迁移

适用场景：**新版控制面与旧版计算节点不兼容（无法混跑），且业务要求零停服。**

核心思路：**在同一个 K8s 集群里新起一套绿色控制面（独立 Namespace、独立 DB 和 Redis），用独立域名隔离数据面流量，然后把物理机分批从蓝集群迁入绿集群（“腾笼换鸟”），无需新建第二个 K8s 集群，也不需要准备双倍物理机。**

#### 前提条件

- **独立的控制面存储**：为绿集群准备独立的数据库（至少独立 database/schema，生产建议独立实例）和独立 Redis，避免新旧控制面互相污染表结构、节点状态和租约；
- **独立的代理域名**：例如蓝集群继续使用 `cube.app`，绿集群使用 `green.cube.app`（同时配置 `cubeProxy.domain` 与 `controlPlane.api.sandboxDomain`）。`CubeAPI` 创建沙箱时会自动返回所属集群的 `domain`，SDK 访问旧沙箱走蓝 `CubeProxy`，访问新沙箱走绿 `CubeProxy`，数据面流量天然隔离；
- **具备 API 入口分流能力**（三选一）：
  1. **业务中台记录归属（推荐）**：新建沙箱按比例打到蓝/绿 `CubeAPI`，业务侧记录 `sandboxID` 归属集群，后续查询/暂停/销毁按归属路由；
  2. **按租户/业务线切流**：按租户整体切换 `CubeAPI` 地址；
  3. **前置 L7 网关分流**：在 Nginx / Envoy / APISIX 层按 `sandboxID` 维护蓝绿路由映射。
- **可腾挪的计算节点**：至少能先空出 1～2 台计算节点（或临时扩容 1～2 台缓冲机）作为绿集群初始算力。

#### 操作步骤

1. **在同 K8s 集群部署绿色控制面**：
   - 安装到新命名空间（如 `cube-system-green`），配置独立 DB、Redis、S3 制品前缀（或独立 bucket）；
   - **同时设置 `cubeProxy.domain: "green.cube.app"` 与 `controlPlane.api.sandboxDomain: "green.cube.app"`**（Chart 不会自动推导后者；若只改前者，绿 `CubeAPI` 仍会返回 `cube.app` 并将新沙箱导向蓝 `CubeProxy`）；
   - **务必设置 `cubeProxy.configureClusterDNS: false`**，避免覆写蓝集群正在使用的 CoreDNS 配置；
   - 记录绿控制面暴露的内网 `MASTER_ADDR_GREEN`、`OPS_ADDR_GREEN` 与 `API_ADDR_GREEN`。

2. **将首批排空的物理机迁入绿集群**：
   - 在**蓝控制面**（通过蓝侧 `cubemastercli` Pod）隔离目标节点并等待存量沙箱排空：
     ```bash
     kubectl exec -n cube-system deploy/cube-cubemastercli -- \
       sh -lc 'cubeopscli --address "$CUBEOPSCLI_ADDRESS" --port "$CUBEOPSCLI_PORT" \
         node isolate <node-id>'
     # 等待 >= 60s 并确认无活跃沙箱
     ```
   - 在该物理机上停止并彻底清理旧集群运行态与旧配置目录（**保留 `/data/cubelet` XFS 挂载、Docker 和宿主机内核**）：
     ```bash
     sudo systemctl stop cube-sandbox-compute.target
     # uninstall.sh 需要交互式确认（暂不支持 --yes）；
     # 卸载中若提示 /data/cube-shim/snapshot 权限受限或 LEFTOVER data /data/cube-shim 属于正常残留提示，不影响后续重装接入绿集群
     sudo /usr/local/services/cubetoolbox/scripts/one-click/uninstall.sh
     # uninstall.sh 会保留旧的 .one-click.env；删掉工具目录避免重装时误入 upgrade 合并回蓝集群地址
     sudo rm -rf /usr/local/services/cubetoolbox
     ```
   - 在**蓝控制面**（通过蓝侧 `cubemastercli` Pod）删除该节点记录，避免蓝集群持续告警（节点已停服无法回查沙箱清单，需加 `--force`，仍要求节点处于已隔离状态）：
     ```bash
     kubectl exec -n cube-system deploy/cube-cubemastercli -- \
       sh -lc 'cubeopscli --address "$CUBEOPSCLI_ADDRESS" --port "$CUBEOPSCLI_PORT" \
         node rm --force <node-id>'
     ```
   - 用新版发布包配置 `.env`，将控制面地址改为绿集群地址后以全新安装模式接入：
     ```bash
     ONE_CLICK_DEPLOY_ROLE=compute
     ONE_CLICK_CONTROL_PLANE_IP=
     ONE_CLICK_CONTROL_PLANE_CUBEMASTER_ADDR=<MASTER_ADDR_GREEN>
     ONE_CLICK_CONTROL_PLANE_CUBEOPS_ADDR=<OPS_ADDR_GREEN>
     ```
     执行 `sudo ./install-compute.sh --mode=install` 与 `sudo ./smoke.sh`。
     > 计算节点启动时会自动从 `MASTER_ADDR_GREEN` 拉取绿色控制面的 `CubeEgress` 根 CA，无需手工替换证书。

3. **绿集群构建模板并做端到端验收**：
   - 在绿控制面重新构建/注册业务所需模板，向绿池节点执行 `tpl redo`，并验证创建、代理访问、出站、Volume 挂载全链路正常。

4. **灰度切流与分批迁入剩余节点**：
   - 入口将新建沙箱流量按 `5% → 20% → 50% → 100%` 逐步切向绿集群（旧沙箱的后续操作与访问继续留在蓝集群）；
   - 随着蓝集群负载下降，将空闲出来的蓝池物理机分批重复第 2 步迁入绿集群，直到全部机器迁移完成；
   - 若使用持久化 S3 Volume，确认该 Volume 在蓝集群已完全解绑且无沙箱使用后再由绿集群挂载，**严禁蓝绿两套集群同时挂载同一个 Volume**。

5. **异常回滚与蓝集群下线**：
   - **秒级回滚**：灰度期间绿集群出现任何异常，直接将入口新建流量 100% 切回蓝集群即可止损，不影响存量业务；
   - **回收旧集群**：待蓝集群全部存量沙箱自然结束且无残留节点后，卸载蓝控制面：
     ```bash
     helm uninstall cube -n cube-system
     ```

<a id="option-c-maintenance-window-upgrade"></a>

### 7.4 方案 C：维护窗口停机原地升级

适用场景：**新旧版本不兼容、集群规模较小（如 1～2 台计算节点）或允许短时间停服维护。**

#### 前提条件

- 已公告维护窗口，允许窗口内暂停新建与访问沙箱；
- 已完成数据库与配置备份。

#### 操作步骤

1. 在控制面隔离全部计算节点（`cubeopscli node isolate ...`），等待 ≥ 60 秒并排空或销毁全部存量沙箱；
2. 在全部计算节点停止服务：`sudo systemctl stop cube-sandbox-compute.target`；
3. 在 K8s 侧执行 `helm upgrade cube <new-chart-dir> -n cube-system -f ~/cube-deploy/hybrid-control-plane-values.yaml --wait --timeout 30m`，确认控制面全部 Ready；
4. 在全部计算节点执行新版 `sudo ./install-compute.sh --mode=upgrade --yes` 与 `sudo ./smoke.sh`；
5. 核对 `cubeopscli node list` 全部健康，按需对模板执行 `tpl redo`，最后执行 `cubeopscli node unisolate ...` 恢复业务。

### 7.5 升级常见避坑清单

1. **不要直接 `cp env.example .env` 覆盖线上配置**：新版模板里部分开关的默认值（如 `CUBE_PVM_ENABLE=0`、`ONE_CLICK_ENABLE_JFS=0`）只要出现在 `.env` 中，就会被视为显式意图覆盖掉线上配置。升级时只需把本次要改的参数写入 `.env`，其余交给 `--mode=upgrade` 自动保留。
2. **之前单独补装过可观测性 Collector 的节点**：升级前在 `.env` 中写上 `ONE_CLICK_ENABLE_OBSERVABILITY=1` 及对应指标/日志端点，否则升级器看到默认 `0` 会卸载 `cube-sandbox-otelcol.service`。
3. **PVM 节点不要只靠命令行传参**：`CUBE_PVM_ENABLE=1` 必须落在 `.env`（或已保存在 `.one-click.env` 中），避免被 `.env` 中的默认值覆盖。
4. **放开节点前先做 `tpl redo`**：未预热模板的节点直接 `unisolate`，容易因 `template_locality` 过滤或首次拉取超时导致创建失败。
5. **配置改坏了可随时对照还原**：每次 `--mode=upgrade` 都会在 `/usr/local/services/cubetoolbox/.backup/upgrade-<时间戳>/` 下留存旧配置快照、`env-diff.txt` 以及本地修改的 `config-changes.diff`；若计算节点的 `Cubelet/config/config.toml` 做过手工调优，升级后可据此快速补回。

---

## 8. 运维与卸载

### 下线或卸载单个计算节点

1. 先按[节点相关操作](./node-operations.md)在控制面隔离并清理该节点上的存量沙箱。
2. 在该物理机 / 虚拟机上执行卸载脚本（如启用了可观测性 Collector，一并卸载）：

```bash
# 如本节点安装了可观测性 Collector，先卸载该服务
sudo /usr/local/services/cubetoolbox/observability/install.sh uninstall cvm || true

sudo /usr/local/services/cubetoolbox/scripts/one-click/uninstall.sh
sudo /usr/local/services/cubetoolbox/scripts/one-click/uninstall.sh check
# 确认无残留且不再需要工具目录后手动删除
sudo rm -rf /usr/local/services/cubetoolbox
```

### 卸载 Kubernetes 控制面

确认所有计算节点已下线且无需保留集群数据后，在 K8s 侧执行：

```bash
helm uninstall cube -n cube-system
kubectl delete namespace cube-system
```

## 下一步

- [网络加固](./network-hardening.md) — 收紧控制面与计算面端口访问边界
- [CubeMaster 调度器配置参考](./cubemaster-scheduler-config.md) — 多计算节点调度评分与扩容后 `template redo`
- [节点相关操作](./node-operations.md) — 节点隔离、分组、机型绑定与日常运维
- [从客户端连接集群](./multi-node-deploy.md#从客户端连接集群) — SDK 直连、路径模式、泛域名 DNS 接入方式
- [HTTPS 证书与域名解析](./https-and-domain.md) — 生产环境 TLS 与泛域名配置
- [API 鉴权](./authentication.md) — 配置 `AUTH_CALLBACK_URL` 保护 CubeAPI
- [沙箱可观测性部署](./observability.md) — 指标口径、PromQL / LogQL 查询模板与数据保留调优
- [分布式链路追踪](./tracing.md) — 开启全链路追踪并在 Grafana 查看各阶段耗时
