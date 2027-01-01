# 沙箱可观测性部署（CubeObservability）

CubeObservability 为 CubeSandbox 提供开箱即用的**指标**（宿主机、集群、节点、沙箱、网络与组件）、可选**日志**（沙箱与组件）与可选**链路追踪**（沙箱全生命周期）可观测性方案。在 one-click（CVM / 裸金属）和 Kubernetes Helm 安装流程中，**可观测性总开关默认关闭（按需开启）**；开启总开关后，**默认启用指标采集与展示**，**日志与链路追踪仍默认关闭（按需开启）**；既支持内置 Prometheus + Grafana（及可选 Loki / Elasticsearch、Tempo）全栈，也支持直接对接团队已有的外部观测平台。

::: tip 能力定位
本文聚焦**指标、日志与链路追踪**栈的部署、配置与运维：
- 详细指标口径见 [沙箱资源指标](./resource-metrics.md) 与 [网络指标](./network-metrics.md)；
- 单机日志读取工具见 [沙箱日志](./sandbox-logs.md)；
- 链路追踪用法、采样、看板与 TraceQL 检索见 [分布式链路追踪](./tracing.md)。
:::

---

## 总体架构

CubeObservability 采用**节点侧轻量采集 + 中心侧集中存储与展示**的三层架构，不改动 Cubelet 自身逻辑，并保持后端可替换：

```mermaid
flowchart LR
  subgraph Node["计算节点（每台节点部署）"]
    direction TB
    Cubelet["Cubelet<br/>Pod IP:9998/v1/metrics/{resource,network}"]
    LogsDir["沙箱日志目录<br/>/data/cubelet/log/&lt;sandbox-id&gt;/{stdout,stderr}"]
    Components["组件<br/>/metrics、可选日志与 OTLP 追踪"]
    OTel["OTel Collector Contrib<br/>prometheus + filelog + 可选 otlp<br/>（含本地游标与发送队列）"]
    Cubelet --> OTel
    LogsDir --> OTel
    Components -.->|"one-click：同一 Collector；Helm：组件 Collector"| OTel
  end

  subgraph Backend["存储与展示层（内置部署或外部平台）"]
    direction TB
    Prom["Prometheus (:9092)<br/>指标与 span 指标存储"]
    LogStore["Loki (:3100，默认)<br/>或 Elasticsearch (:9200)<br/>日志存储（按需开启，二选一）"]
    Tempo["Tempo (:4417 / :3200)<br/>链路追踪存储（按需开启）"]
    Grafana["Grafana (:3001)<br/>5 张指标 + 可选日志与追踪看板"]
    Prom --> Grafana
    LogStore -.-> Grafana
    Tempo -.-> Grafana
  end

  OTel -->|"OTLP/HTTP 或 Remote Write"| Prom
  OTel -.->|"OTLP/HTTP（Loki）或 Bulk API（ES）"| LogStore
  OTel -.->|"OTLP/gRPC（按需开启）"| Tempo
```

### 采集范围与数据流

| 数据类型 | 数据源 | 采集方式 | 关键特性 |
| --- | --- | --- | --- |
| **沙箱资源指标** | 同节点 Cubelet Pod IP 的 `/v1/metrics/resource` | `prometheus` receiver 定时抓取 | 沙箱 CPU、内存与节点沙箱计数，附带 `cluster` / `node` 标签 |
| **节点网络指标** | 同节点 Cubelet 的 `/v1/metrics/network` | 同一 `prometheus` receiver 中独立的 `cubesandbox-network` 抓取任务 | SNAT 端口压力、各沙箱流量与丢包，以及 `cubesandbox_network_exporter_up`；该端点基数更高且最多同时处理两个抓取请求，固定每 `30s` 抓取一次（超时 `10s`） |
| **沙箱标准日志** | `/data/cubelet/log/<sandbox-id>/{stdout,stderr}` | `filelog` receiver 实时 tail | 从路径自动解析 `sandbox_id` 和 `stdout`/`stderr`；沙箱销毁会删除本地目录，因此需在存活期间持续上报 |
| **组件指标** | CubeMaster（`:8089`）、CubeTemplateCenter（`:8090`）、CubeAPI（`:13000`）、CubeOps（`:3010`）、CubeProxy（`:18082`）、CubeEgress（`:9091`，Helm Pod 网络下为 `:19091`）、Cubestor（`:19092`，启用时）、Cubelet（`:9998/v1/metrics`）、宿主机指标（`hostmetrics`）及 OTel Collector 自身指标（`:8888/metrics`） | one-click：节点 Collector；Helm：控制面由 `component-otelcol` DaemonSet 抓取，计算节点由 `node-otelcol` 抓取节点侧/宿主机/自身指标 | 默认开启；附带 `component`、`node`、`cluster` 标签写入 Prometheus |
| **组件日志** | one-click：`/data/log/<组件>/*.log`（含 CubeShim、CubeVmm、CubeEgress、Cubestor、cubecow、rcow、template）；Helm：`/var/log/pods` 中允许列表内的容器与节点侧 `/data/log/*` 日志文件 | one-click：节点 Collector；Helm：`component-otelcol`（控制面节点）与 `node-otelcol`（计算节点） | 默认关闭（需同时开启日志与 `observability.logs.components.enabled=true` / `CUBE_LOGS_COMPONENTS_ENABLED=1`）；从文件末尾开始采集，不回放历史日志。Helm 下控制面组件默认将业务日志输出到 stdout/stderr，开启即可采集完整业务日志。开启前请确认组件日志不含明文密钥 |
| **组件链路追踪** | CubeAPI、CubeMaster、CubeTemplateCenter、CubeProxy、Cubelet 与 CubeShim 的沙箱生命周期 span（开启 guest 追踪时含 `cube-agent`） | 节点 / 控制面 Collector 的 OTLP 接收端（`4317` gRPC，CubeProxy 使用 `4318` HTTP） | 默认关闭；导出到内置 Tempo 或外部 OTLP/gRPC 接收端，并在 Prometheus 生成 span 指标。详见[分布式链路追踪](./tracing.md) |

采集器侧的可观测性开关只影响 Collector；各组件自身的 `/metrics` 监听地址及控制面控制台日志（`controlPlane.logs.console.enabled`）由对应组件配置或 Helm values 单独控制。链路追踪是例外：由于进程只在启动时读取追踪端点，开关追踪会重启一次（Helm 下为滚动更新）CubeAPI、CubeMaster、CubeTemplateCenter、CubeProxy 和 Cubelet。

每个计算节点上的 OTel Collector 通过独立管道分别上报指标和日志，并将文件读取游标与 OTLP 发送队列持久化到本机磁盘（systemd 为 `/var/lib/cube-sandbox/otelcol/storage`，Helm 为 `/var/lib/cube-sandbox/otelcol-k8s`），进程重启或后端短暂抖动时可续传。

### 部署拓扑一览

| 部署方式 | 节点采集器（Collector） | 监控后端（Prometheus + 日志后端 + Grafana） | 说明 |
| --- | --- | --- | --- |
| **one-click 第一台节点**（默认 all-in-one） | 本机 systemd 服务 | 同机部署（无需另建监控控制面） | 设置 `ONE_CLICK_ENABLE_OBSERVABILITY=1` 自动安装全栈 |
| **one-click 后续计算节点** | 本机 systemd 服务 | 自动推送到第一台节点 | 填写第一台节点内网 IP，仅安装采集器 |
| **Kubernetes Helm** | Operator 管理的每节点 `node-otelcol` StatefulSet，以及控制面节点上采集组件指标与日志的 `component-otelcol` DaemonSet | 控制面部署内置后端（默认）或对接外部平台 | 通过 `--set observability.enabled=true` 开启 |
| **独立安装**（不依赖 one-click/Helm） | 本机 systemd 服务 | 支持全栈（`all`）、纯后端（`backend`）或纯采集器（`cvm`） | 通过 `deploy/one-click/observability/install.sh` 直接管理 |

::: info 说明
- 源码目录职责：Grafana 镜像与看板源文件位于 `CubeObservability/`；one-click/systemd 安装器位于 `deploy/one-click/observability/`；Helm 模板与配置位于 `deploy/kubernetes/chart/`。
:::

---

## 依赖与前置条件

在启用安装前，请先确认以下组件版本、运行环境与网络条件。

### 组件版本与选型

#### 组件版本与外部兼容基线

安装器为内置部署锁定了经过验证的组件版本；如需对接自建或托管的外部平台，请满足下表的兼容基线：

| 组件 | 内置锁定版本 | 外部自建兼容基线 | 默认端口 | 角色说明 |
| --- | --- | --- | --- | --- |
| **OTel Collector Contrib** | `0.162.0` | 建议 `0.162.x`（升级后需执行 `otelcol validate`） | `127.0.0.1:13133` | 节点采集器（健康检查端口） |
| **Prometheus** | `3.13.4` | `3.7+`（需启用 OTLP receiver、Remote Write，以及用于 span 指标的 `created-timestamp-zero-ingestion`） | `9092` | 指标后端（注意 `9090` 被 `cube-proxy` 占用） |
| **Loki**（默认日志后端） | `3.7.9` | `3.x`（需启用原生 OTLP `/otlp` 与 structured metadata） | `3100` | 默认日志后端，Grafana 使用 LogQL 查询 |
| **Elasticsearch**（可选日志后端） | `8.17.3` | `8.x` | `9200` | 可选日志后端，使用 `raw` mapping 和 Bulk API |
| **Tempo**（链路追踪，可选） | `2.10.10` | `2.x`（支持 OTLP/gRPC 接收与 TraceQL 检索） | OTLP/gRPC `4417`（one-click）或 `4317`（Helm）；查询 `3200` | 追踪后端，仅在开启追踪且未配置外部接收端时部署 |
| **Grafana OSS** | `10.4.18` | `>= 10.4`（兼容 dashboard schema `39`） | `3001` | 指标、日志与链路追踪可视化看板 |

#### 日志后端二选一：Loki 还是 Elasticsearch？

同一部署**只启用一个日志后端，不会双写**：

- **Loki（默认推荐）**：资源占用低、部署轻量，适合快速落地以及按集群、节点、沙箱 ID 和正则筛选日志。
- **Elasticsearch（可选）**：适合已有 ES 运维体系或需要全文检索（Lucene / Query DSL）的团队。
- 生产环境建议优先对接团队已有的托管监控/日志平台。

### 系统与平台依赖

| 维度 | one-click / systemd（CVM / 裸金属） | Kubernetes / Helm |
| --- | --- | --- |
| **宿主机环境** | 64 位 Linux（`amd64` / `arm64`）、`systemd` | 无需宿主机预装监控相关二进制 |
| **基础命令工具** | `curl`、`tar`、`python3`（用于安全解包并校验 Loki 安装包） | `helm`、`kubectl` |
| **Cubelet 要求** | Cubelet Pod Ready 并暴露 `9998/v1/metrics/resource` | Collector 自动发现同节点的 Cubelet Pod |
| **持久化存储** | 宿主机本地磁盘（`/var/lib/cube-sandbox/*`） | 内置后端默认启用 PVC，需集群具备可用 `StorageClass`（仅临时验证可设 `persistence.enabled=false`） |
| **Grafana 密码** | `CUBE_GRAFANA_ADMIN_PASSWORD` 留空时自动生成 32 位随机密码；手工指定时需**至少 16 个字符**且首尾不含空白 | 留空时自动生成 release 级随机 Secret；手工指定内联密码同样需至少 16 个字符 |

### 网络与端口要求

| 访问方向 | 端口（TCP） | 用途 |
| --- | --- | --- |
| 计算节点 → 后端节点 | `9092` | Collector 上报指标到 Prometheus |
| 计算节点 → 后端节点 | `3100`（Loki）或 `9200`（Elasticsearch） | Collector 上报日志到所选日志后端 |
| 计算节点 → 后端节点 | `4417` | Collector 上报链路追踪到内置 Tempo（one-click，开启追踪时） |
| 管理员 → 后端节点 | `3001` | 访问 Grafana Web 界面 |
| 节点本机回环（`127.0.0.1`） | `9998`、`13133`、`8888`、`9091`、`19092`、`4317` / `4318`（one-click）、`3200`（one-click） | Collector 抓取本机 Cubelet（`/v1/metrics*`）、健康检查（`13133`）、Collector 自身指标（`8888`）、CubeEgress（one-click 与 Helm `cubeNode.hostNetwork=true` 下抓取 `127.0.0.1:9091`；Helm `cubeNode.hostNetwork=false` 下通过同节点 Pod 发现抓取绑定在 `status.podIP` 上的独立 `egress-metrics` 端口 `19091`，`:9091` 管理端口保持仅回环）、Cubestor（`19092`，启用时）、组件导出 span（one-click：`4317` OTLP/gRPC 与 CubeProxy 使用的 `4318` OTLP/HTTP）以及 Grafana 查询 Tempo（`3200`，one-click） |
| 计算节点 IP（Helm `hostNetwork`） | `4317` | Helm `node-otelcol` 开启追踪时的 OTLP/gRPC 接收端口，用于接收 Cubelet/CubeShim span（无鉴权；若宿主机已有进程占用 4317，将连带导致该节点指标与日志采集无法启动） |
| Collector → 同节点组件 | `8089`、`8090`、`13000`、`3010`、`18082` | 控制面组件指标：CubeMaster、CubeTemplateCenter、CubeAPI、CubeOps 以及开启指标时的 CubeProxy（one-click：控制节点上访问 `127.0.0.1`；Helm：`component-otelcol` 访问 Pod IP） |

::: warning 安全提醒
内置部署的 Prometheus、Loki、Elasticsearch 和 Tempo **默认不自带服务端鉴权**。one-click 下 Prometheus 已禁用 `--web.enable-lifecycle`，当控制面 `CUBE_SANDBOX_NODE_IP` 为私网 IPv4 时默认监听 `<CUBE_SANDBOX_NODE_IP>:9092`（未设置或为公网 IP 时自动回退 `127.0.0.1:9092`，可通过 `CUBE_PROMETHEUS_LISTEN_ADDRESS` 显式覆盖，本机 Grafana 与 OTel Collector 自动跟随）。请在防火墙/安全组中仅对集群/计算节点内网放通 `9092`、`3100`、`9200`、`4417`、Helm Tempo `3200` 及 Helm 开启追踪时的计算节点 `4317`，并可选通过 `CUBE_PROMETHEUS_WEB_CONFIG_FILE` + `CUBE_METRICS_AUTHORIZATION` 启用 Prometheus Basic Auth。**切勿直接暴露到公网**；如需公网或跨网段访问，请前置认证网关/反向代理，或直接对接带鉴权的外部托管平台。
:::

### 安装前自检（已有 Cubelet 节点）

如果节点已经安装 Cubelet，可先确认指标接口和日志路径就绪（全新 one-click 安装可直接进入 [安装与部署](#安装与部署)）：

```bash
# 1. 检查 Cubelet 版本与运行状态
/usr/local/services/cubetoolbox/Cubelet/bin/cubecli version
sudo systemctl is-active cube-sandbox-cubelet.service

# 2. 检查沙箱资源指标接口
curl -fsS http://127.0.0.1:9998/v1/metrics/resource | \
  grep -E '^cubesandbox_(host_sandbox|guest_workload|node_sandbox_)'

# 3. 检查网络指标接口（各 source 均应为 1）
curl -fsS http://127.0.0.1:9998/v1/metrics/network | \
  grep '^cubesandbox_network_exporter_up'

# 4. 如有运行中的沙箱，检查其 stdout/stderr 日志路径
SANDBOX_ID=<替换为实际沙箱ID>
ls -l "/data/cubelet/log/${SANDBOX_ID}"/{stdout,stderr}
```

> 没有活跃沙箱时，逐沙箱指标与日志可以为空，但 `cubesandbox_node_sandbox_count` 和 `cubesandbox_node_sandbox_available_count` 应返回 `0`。

---

## 安装与部署

按你的部署形态选择对应入口即可，无需额外命令行开关：

| 场景 | 安装入口 | 核心启用方式 |
| --- | --- | --- |
| **one-click 全新 / 存量部署** | `deploy/one-click/install.sh` / `install-compute.sh` | `.env` 设置 `ONE_CLICK_ENABLE_OBSERVABILITY=1` |
| **Kubernetes Helm** | `deploy/kubernetes/chart` | 安装时增加 `--set observability.enabled=true` |
| **对接已有外部平台** | one-click 或 Helm | 填入外部 Prometheus / Loki / ES 地址及凭据 |
| **独立安装（不走主安装器）** | `deploy/one-click/observability/install.sh` | 执行 `all` / `backend` / `cvm` 子命令 |

### one-click 部署（CVM / 裸金属）

one-click 沿用原有的 `.env` 和安装脚本。第一台节点默认安装全栈（控制面 + 计算 + 监控后端 + 采集器），后续计算节点只需指向第一台节点内网 IP。

#### 步骤 1：部署第一台 all-in-one 节点

1. 进入 `deploy/one-click`（或解压后的发布包根目录），首次安装时创建 `.env`：

```bash
cd deploy/one-click
[[ -f .env ]] || cp env.example .env
chmod 600 .env
```

2. 在 `.env` 中填入可被计算节点访问的内网 IP 和可观测性参数（如需 Elasticsearch，将 `CUBE_LOGS_BACKEND` 改为 `elasticsearch`）：

```dotenv
CUBE_SANDBOX_NODE_IP=10.0.0.10
ONE_CLICK_ENABLE_OBSERVABILITY=1
CUBE_OBSERVABILITY_CLUSTER_ID=cube-prod
CUBE_LOGS_BACKEND=loki
CUBE_GRAFANA_ADMIN_PASSWORD='<随机且至少16字符的密码>'
```

3. 执行常规安装命令，并确认最终生效的内网 IP（供后续计算节点使用）：

```bash
sudo ./install.sh
grep '^CUBE_SANDBOX_NODE_IP=' /usr/local/services/cubetoolbox/.one-click.env
```

#### 步骤 2：部署后续计算节点

在每台计算节点准备同版本发布包与 `.env`，填写第一台节点内网 IP（保持集群 ID 和日志后端一致），然后执行 `install-compute.sh`：

```dotenv
# .env
ONE_CLICK_CONTROL_PLANE_IP=10.0.0.10
ONE_CLICK_ENABLE_OBSERVABILITY=1
CUBE_OBSERVABILITY_CLUSTER_ID=cube-prod
CUBE_LOGS_BACKEND=loki
```

```bash
sudo ./install-compute.sh
```

`install-compute.sh` 会自动识别计算节点角色，**仅安装本机 OTel Collector**，并自动推导第一台节点的 Prometheus（`:9092`）与日志后端（`:3100` 或 `:9200`）地址。

#### 步骤 3：在存量 one-click 集群中启用或关闭

保留原安装目录中的 `.env`（**不要**用 `env.example` 覆盖，也不要直接编辑 `/usr/local/services/cubetoolbox/.one-click.env`）：

1. 在第一台节点的 `.env` 中添加上述可观测性变量，执行升级：

```bash
sudo ./install.sh --mode=upgrade --yes
```

2. 第一台节点验收通过后，在各计算节点的 `.env` 中添加对应变量，执行升级：

```bash
sudo ./install-compute.sh --mode=upgrade --yes
```

> 升级时默认配置中的 `ONE_CLICK_ENABLE_OBSERVABILITY=0` 不会误关已启用的监控；如需明确关闭，执行 `sudo env ONE_CLICK_ENABLE_OBSERVABILITY=0 ./install.sh --mode=upgrade --yes`（计算节点使用 `./install-compute.sh`）。

#### 补充：在线一键安装（`online-install.sh`）

如需直接通过在线脚本安装，可通过 `env` 透传相同变量（如涉及外部鉴权 Token 等敏感信息，建议下载 release 包写入 `0600` 权限的 `.env`，避免残留在 shell 历史中）：

```bash
# 第一台 all-in-one 节点
GRAFANA_ADMIN_PASSWORD="$(openssl rand -hex 16)"
echo "Grafana admin password: ${GRAFANA_ADMIN_PASSWORD}"
curl -fsSL https://raw.githubusercontent.com/tencentcloud/CubeSandbox/master/deploy/one-click/online-install.sh \
  | sudo env ONE_CLICK_ENABLE_OBSERVABILITY=1 \
      CUBE_OBSERVABILITY_CLUSTER_ID=cube-prod \
      CUBE_LOGS_BACKEND=loki \
      CUBE_GRAFANA_ADMIN_PASSWORD="${GRAFANA_ADMIN_PASSWORD}" \
      bash

# 后续计算节点
curl -fsSL https://raw.githubusercontent.com/tencentcloud/CubeSandbox/master/deploy/one-click/online-install.sh \
  | sudo env ONE_CLICK_DEPLOY_ROLE=compute \
      ONE_CLICK_CONTROL_PLANE_IP=10.0.0.10 \
      ONE_CLICK_ENABLE_OBSERVABILITY=1 \
      CUBE_OBSERVABILITY_CLUSTER_ID=cube-prod \
      CUBE_LOGS_BACKEND=loki \
      bash
```

---

### Kubernetes Helm 部署

在现有 `runtime-values.yaml`（含数据库、Redis 凭据及节点调度配置）基础上，追加 `observability.*` 参数即可。

#### 使用内置后端（快速部署）

```bash
helm upgrade --install cube ./deploy/kubernetes/chart \
  -n cube-system --create-namespace \
  -f /path/to/runtime-values.yaml \
  --set observability.enabled=true \
  --set observability.clusterId=k8s-prod \
  --set observability.logs.enabled=true \
  --set observability.logs.backend=loki
```

::: warning 从旧版本升级
`observability.logs.enabled` 现已默认关闭（`false`）。已有 Helm Release 若依赖内置 Loki/Elasticsearch 或日志采集，升级时必须显式传入 `--set observability.logs.enabled=true`：若保持 `false`，Loki/ES 的 Deployment 与 Collector 日志管道将被移除，且旧版 Chart 创建的 PVC 尚未带有 `helm.sh/resource-policy: keep` 注解（仅新版渲染的 PVC 会携带该注解），可能导致旧 PVC 被删除。如需关闭日志，请先带 `logs.enabled=true` 升级一次或手动给存量 PVC 打上 `keep` 注解后再关闭。
:::

- **获取 Grafana 密码**：Chart 默认生成 release 级随机密码 Secret 并在升级时复用，通过以下命令读取（生产环境建议提前创建 Secret 并配置 `observability.backend.grafana.existingSecret`）：

```bash
kubectl get secret -n cube-system \
  -l app.kubernetes.io/component=grafana-admin \
  -o jsonpath='{.items[0].data.admin-password}' | base64 --decode; echo
```

- **切换为 Elasticsearch**：将 `--set observability.logs.backend=loki` 改为 `--set observability.logs.backend=elasticsearch`。
- **组件指标（默认开启）**：控制面 `component-otelcol` DaemonSet（`placement.controlPlane`）抓取本节点上 `observability.metrics.components.targets` 中配置的组件 `/metrics`（默认包含 `master`、`templatecenter`、`api`、`ops`；若 `cubeProxy.metrics.enabled=true` 且 `cubeProxy.metrics.listen` 为非回环地址如 `0.0.0.0:18082` 或 `:18082` 时自动加入 CubeProxy）；计算节点 `node-otelcol` 抓取 Cubelet `/v1/metrics`、Cubestor（`127.0.0.1:19092`，启用时）及 CubeEgress（`cubeNode.hostNetwork=true` 时抓取 `127.0.0.1:9091`；`cubeNode.hostNetwork=false` 时通过 Kubernetes Pod 服务发现抓取同节点 `cube-node` Pod 绑定在 `status.podIP` 上的独立 `egress-metrics` 端口 `:19091`）。可用 `--set observability.metrics.components.enabled=false` 关闭。
- **开启组件日志采集（可选）**：追加 `--set observability.logs.enabled=true --set observability.logs.components.enabled=true`。控制面由 `component-otelcol`（按 `placement.controlPlane` 调度）采集 `/var/log/pods` 中控制面容器（`cube-master`、`cube-api`、`cube-ops`、`cube-templatecenter`、`cube-proxy`）；计算节点由 `node-otelcol` 采集 `cubelet` 容器及节点侧组件日志文件（`cubelet`、`cube-egress`、`cubestord`、`CubeShim`、`CubeVmm`、`cubecow`、`rcow`、`template`），均从文件末尾开始。开启前请确认组件日志不含明文密钥。
- **控制面日志输出**：Helm 下控制面组件默认将业务日志输出到 `stdout`/`stderr`（`controlPlane.logs.console.enabled=true`），可通过 `kubectl logs` 查看并由 `/var/log/pods/<namespace>_*_*/<container>/*.log` 采集（受 kubelet CRI 轮转限制）。接入外部日志平台时，建议保持默认 `controlPlane.logs.console.enabled=true`，控制面统一采集 `/var/log/pods`，计算节点除采集 `hostPaths.dataLog`（默认 `/data/log`）下的组件日志文件外，也一并采集计算节点容器（`cubelet`、`cube-egress`、`cubestord`）在 `/var/log/pods` 中的标准输出日志，沙箱业务 stdout/stderr 采集 `<hostPaths.dataCubelet>/log/<sandbox-id>/`（默认 `/data/cubelet/log/<sandbox-id>/`）。共享集群请确认命名空间的 Pod 日志查看权限；若需关闭 `stdout`/`kubectl logs` 输出，将其设为 `false` 会切换为**容器内本地文件日志**（CubeMaster / CubeTemplateCenter 写入 Pod 内 `emptyDir`，CubeAPI / CubeOps 写入容器文件系统，**均不挂载宿主机 `/data/log`**；仅 `cubeProxy.logs.hostPath` 为兼容历史外部采集而保留）。
- **开启链路追踪（可选）**：追加 `--set observability.traces.enabled=true`（未配置 `observability.traces.otlpEndpoint` 时自动部署集群内 Tempo，并滚动一次 CubeAPI、CubeMaster、CubeTemplateCenter、CubeProxy 与 cube-node Pod）。采样、Guest 追踪、外部接收端及直连覆盖见[分布式链路追踪](./tracing.md)。
- 所有内置监控 Pod 均配置了 readiness/liveness probe 用于健康检查和自动重启；内置 Prometheus 默认加载 13 条基础告警规则（`CubeObservability/prometheus/alerts.yml`）并默认部署轻量 Alertmanager（`:9093`，自动挂载为 Grafana Alertmanager 数据源）。配置 `observability.alerts.webhookUrl` 即可开箱发送 Webhook 通知，配置 `observability.alerts.alertmanagerUrl` 可对接外部 Alertmanager（自动跳过内置实例），或开启 `observability.alerts.prometheusRule.enabled=true` 对接 Prometheus Operator（`kube-prometheus-stack`）。

#### 常用 Helm Values 速查

| Value | 默认值 | 说明 |
| --- | --- | --- |
| `observability.enabled` | `false` | 可观测性总开关（默认关闭；设为 `true` 时默认开启指标） |
| `observability.logs.enabled` | `false` | 按需开启日志采集与内置日志后端（Loki / ES） |
| `observability.clusterId` | `cubesandbox` | 写入指标与日志的集群标签 |
| `observability.backend.enabled` | `true` | 是否部署集群内 Prometheus、Grafana 及（`logs.enabled=true` 时的）日志后端 |
| `observability.otelCollector.scrapeInterval` | `15s` | Cubelet 资源指标与组件指标抓取周期（不得小于固定的 `10s` 超时；`cubesandbox-network` 固定为 `30s`） |
| `observability.otelCollector.cubeletMetricsTarget` | `""` | 默认发现同节点 Cubelet Pod；可设置静态目标 |
| `observability.otelCollector.stateHostPath` | `/var/lib/cube-sandbox/otelcol-k8s` | 节点持久状态目录（游标、队列、WAL） |
| `observability.metrics.otlpEndpoint` / `remoteWriteUrl` | `""` | 外部指标 OTLP/HTTP 或 Remote Write 地址（二选一） |
| `observability.logs.backend` | `loki` | 日志后端：`loki` 或 `elasticsearch` |
| `observability.logs.otlpEndpoint` / `esEndpoint` | `""` | 外部日志 OTLP（Loki）或 Elasticsearch 地址（二选一） |
| `observability.metrics.components.enabled` | `true` | 通过 `component-otelcol` DaemonSet（`placement.controlPlane`）抓取组件 `/metrics` |
| `observability.metrics.components.targets` | `master`、`templatecenter`、`api`、`ops` | `component-otelcol` 抓取的控制面 `{component, portName}` Pod 目标列表（开启非回环 `cubeProxy.metrics` 时自动追加 CubeProxy） |
| `observability.logs.components.enabled` | `false` | 采集组件日志（控制面容器由 `component-otelcol`、计算节点 `/data/log/*` 由 `node-otelcol` 采集；需同时开启 `observability.logs.enabled=true`） |
| `controlPlane.logs.console.enabled` | `true` | 将控制面业务日志输出到 `stdout`/`stderr`，供 `kubectl logs` 与 `/var/log/pods` 采集；设为 `false` 仅写入容器内本地文件（`emptyDir`/容器目录，不挂宿主机 `/data/log`；仅 `cubeProxy.logs.hostPath` 为兼容历史外部采集保留） |
| `observability.alerts.enabled` | `true` | 内置 Prometheus 加载 13 条基础告警规则 |
| `observability.alerts.webhookUrl` | `""` | 内置 Alertmanager 可选 Webhook 通知地址（配置 `alertmanagerUrl` 时忽略） |
| `observability.alerts.alertmanagerConfig` | `""` | 内置 Alertmanager 可选的完整 `alertmanager.yml` 自定义配置 |
| `observability.alerts.alertmanagerUrl` | `""` | 可选外部 Alertmanager 地址（`http://` 或 `https://`）；设置后自动跳过内置 Alertmanager |
| `observability.backend.alertmanager.enabled` | `true` | 在未设置 `alertmanagerUrl` 时部署内置 Alertmanager（`:9093`，自动接入 Prometheus 和 Grafana） |
| `observability.alerts.prometheusRule.enabled` | `false` | 渲染 `monitoring.coreos.com/v1` `PrometheusRule` CRD（可配 `prometheusRule.labels`）供外部 Prometheus Operator / `kube-prometheus-stack` 发现 |
| `observability.alerts.extraRules` | `[]` | 追加到内置 Prometheus 与 `PrometheusRule` 的自定义告警规则组 |
| `observability.traces.enabled` | `false` | 通过 Collector 导出组件链路追踪（会滚动一次 CubeAPI、CubeMaster、CubeTemplateCenter、CubeProxy 与 cube-node Pod） |
| `observability.traces.guest.enabled` | `false` | 对之后新建的沙箱拉取 `cube-agent` span，需先开启 `observability.traces.enabled` |
| `observability.traces.proxy.enabled` | `true` | 开启 `observability.traces.enabled` 时自动接入 CubeProxy 数据面追踪（`:4318/v1/traces`）；设为 `false` 可单独关闭 CubeProxy 追踪 |
| `observability.traces.sampleRatio` | `""` | 可选根采样比例（`[0, 1]`，如 `"0.1"`）；留空保持全量采样（`parentbased_always_on`） |
| `observability.traces.otlpEndpoint` | `""` | 外部 OTLP/gRPC 追踪接收端；留空即使用集群内 Tempo（填写后将跳过部署内置 Tempo） |
| `observability.{metrics,logs,traces}.auth.existingSecret` | `""` | 外部后端 `Authorization` 与 `X-Scope-OrgID` 租户头所在 Secret |
| `observability.backend.<component>.persistence.*` | `enabled: true` | 配置内置组件的 PVC（`storageClassName`、`existingClaim`、`size`） |
| `observability.backend.grafana.existingSecret` | `""` | 外部管理的 Grafana 管理员 Secret（`admin-user` / `admin-password`） |

---

### 对接外部监控与日志平台（含鉴权）

如果团队已有 Prometheus / VictoriaMetrics / Loki / Elasticsearch 或托管可观测性平台，可以**只部署节点 Collector**，将数据推送到外部后端。

::: warning 互斥与安全约束
- 指标输出端（OTLP/HTTP 与 Remote Write）只能二选一；日志输出端（Loki OTLP 与 Elasticsearch）同样只能二选一。
- 鉴权配置仅用于 Collector 与 Grafana 客户端请求头，不会给内置后端开启服务端认证。
- HTTPS 端点默认校验证书（使用系统/容器 CA）；私有 CA 场景请挂载信任链，勿长期关闭 TLS 校验。
:::

#### 方式 A：one-click / systemd 对接外部后端

在 `.env` 中显式配置外部地址后，`ONE_CLICK_OBSERVABILITY_ROLE=auto` 会自动跳过本地后端，仅安装节点 Collector：

```dotenv
ONE_CLICK_ENABLE_OBSERVABILITY=1
ONE_CLICK_OBSERVABILITY_ROLE=auto
CUBE_OBSERVABILITY_CLUSTER_ID=cube-prod
CUBE_LOGS_BACKEND=loki

# 外部指标与日志地址（OTLP 填基础路径，不要附加 /v1/metrics 或 /v1/logs）
CUBE_METRICS_OTLP_HTTP_ENDPOINT=https://prometheus.example.com/api/v1/otlp
CUBE_LOGS_OTLP_HTTP_ENDPOINT=https://loki.example.com/otlp

# 外部后端鉴权（可选；*_AUTHORIZATION 填完整 Header，*_TOKEN 填裸 Token，二者不可同时设置）
CUBE_METRICS_AUTHORIZATION='Bearer <metrics-token>'
CUBE_METRICS_TENANT_ID=cube-prod
CUBE_LOGS_AUTHORIZATION='Bearer <logs-token>'
CUBE_LOGS_TENANT_ID=cube-prod
```

- 对接外部 **Elasticsearch** 时，将 `CUBE_LOGS_BACKEND` 改为 `elasticsearch`，改填 `CUBE_LOGS_ES_ENDPOINT=https://es.example.com:9200`（可选 `CUBE_LOGS_ES_INDEX`），并使用 `CUBE_LOGS_ES_API_KEY` 或成对的 `CUBE_LOGS_ES_USER` / `CUBE_LOGS_ES_PASSWORD`。
- 对接 Prometheus **Remote Write** 时，改用 `CUBE_METRICS_REMOTE_WRITE_URL` 替代 `CUBE_METRICS_OTLP_HTTP_ENDPOINT`。

#### 方式 B：Kubernetes Helm 对接外部后端

1. 关闭内置后端并指定外部地址：

```bash
helm upgrade --install cube ./deploy/kubernetes/chart \
  -n cube-system --create-namespace \
  -f /path/to/runtime-values.yaml \
  --set observability.enabled=true \
  --set observability.backend.enabled=false \
  --set observability.clusterId=k8s-prod \
  --set observability.metrics.otlpEndpoint="https://prometheus.example.com/api/v1/otlp" \
  --set observability.logs.enabled=true \
  --set observability.logs.backend=loki \
  --set observability.logs.otlpEndpoint="https://loki.example.com/otlp"
```

2. 如外部后端需要鉴权，通过集群 Secret 管理流程创建 Secret（保存完整 `Authorization` Header，如 `Bearer ...` 或 ES 的 `ApiKey ...`，不要通过 `--set` 明文传入）：

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: cube-observability-auth
  namespace: cube-system
type: Opaque
stringData:
  metrics-authorization: "Bearer <metrics-token>"
  metrics-tenant-id: "cube-prod"
  logs-authorization: "Bearer <logs-token>"
  logs-tenant-id: "cube-prod"
```

并在 `runtime-values.yaml` 中引用（后端无需 `X-Scope-OrgID` 时将 `tenantIdKey` 置空或删除）：

```yaml
observability:
  metrics:
    auth:
      existingSecret: cube-observability-auth
      authorizationKey: metrics-authorization
      tenantIdKey: metrics-tenant-id
  logs:
    auth:
      existingSecret: cube-observability-auth
      authorizationKey: logs-authorization
      tenantIdKey: logs-tenant-id
```

---

### 独立安装（不依赖 one-click / Helm，可选）

如果不想触动现有 CubeMaster / Cubelet 服务，可以直接使用独立脚本管理可观测性组件：

```bash
# 1. 全栈节点（后端 + 本机 Collector）；如节点不运行沙箱，将末尾 all 改为 backend。
#    Prometheus 会在 CUBE_SANDBOX_NODE_IP 为私网 IPv4 时自动监听 <节点IP>:9092（未设置或公网时回退 127.0.0.1:9092），按需可用 CUBE_PROMETHEUS_LISTEN_ADDRESS 覆盖。
sudo env \
  CUBE_OBSERVABILITY_CLUSTER_ID=cube-prod \
  CUBE_LOGS_ENABLED=1 \
  CUBE_LOGS_BACKEND=loki \
  CUBE_GRAFANA_ADMIN_PASSWORD='<随机且至少16字符的密码>' \
  ./deploy/one-click/observability/install.sh all

# 2. 其他 CVM / 裸金属计算节点（仅安装 Collector，Loki 示例）。
#    节点上没有 .one-click.env 时需设置 ONE_CLICK_DEPLOY_ROLE=compute，
#    否则角色默认为 control，节点上的 CubeMaster/CubeTemplateCenter unit 文件会被当作组件抓取目标。
sudo env \
  ONE_CLICK_DEPLOY_ROLE=compute \
  CUBE_OBSERVABILITY_CLUSTER_ID=cube-prod \
  CUBE_METRICS_OTLP_HTTP_ENDPOINT=http://10.0.0.10:9092/api/v1/otlp \
  CUBE_LOGS_OTLP_HTTP_ENDPOINT=http://10.0.0.10:3100/otlp \
  ./deploy/one-click/observability/install.sh cvm

#    如使用 Elasticsearch，将上例中的日志参数替换为：
#    CUBE_LOGS_BACKEND=elasticsearch CUBE_LOGS_ES_ENDPOINT=http://10.0.0.10:9200

# 3. 卸载组件（保留历史数据目录）
sudo ./deploy/one-click/observability/install.sh uninstall all
```

---

## 部署验证与 Grafana 看板

### 服务健康检查

#### one-click / systemd 环境

```bash
# 全栈 / 后端节点一键检查
sudo /usr/local/services/cubetoolbox/observability/install.sh status

# 计算节点检查本机 Collector
sudo systemctl --no-pager --full status cube-sandbox-otelcol.service
sudo journalctl -u cube-sandbox-otelcol.service -n 100 --no-pager

# 手动探活后端接口
curl -fsS http://127.0.0.1:9092/-/ready
curl -fsS http://127.0.0.1:3100/ready
# 组件抓取状态（1 = up）：CubeMaster :8089、CubeTemplateCenter :8090、CubeProxy :18082
curl -fsS -G http://127.0.0.1:9092/api/v1/query --data-urlencode 'query=up{job="cubesandbox-components"}'
# Elasticsearch 场景改为：
# curl -fsS 'http://127.0.0.1:9200/cubesandbox-logs*/_count'
```

#### Kubernetes Helm 环境

```bash
kubectl -n cube-system rollout status statefulset -l app.kubernetes.io/instance=cube,app.kubernetes.io/component=node-otelcol
# 开启 observability.metrics.components、logs.components 或 traces 时存在
kubectl -n cube-system rollout status daemonset/cube-component-otelcol
```

### 内置 Grafana 看板

浏览器访问 `http://<后端节点IP>:3001`（或通过 Kubernetes Service / port-forward 访问），内置 Grafana 自动预置 **5 张指标看板 + 1 张日志看板**，开启追踪时另有链路追踪看板：

| 看板文件 | 用途 | 核心维度 |
| --- | --- | --- |
| `cubesandbox-cluster.json` | 集群配额容量、沙箱创建 QPS/耗时、在线节点、隔离沙箱与沙箱 CPU/内存汇总 | `cluster` |
| `cubesandbox-node.json` | 宿主机 CPU/负载/内存/磁盘、Cubelet 运行/隔离沙箱与节点沙箱 CPU/内存汇总 | `cluster` → `node` |
| `cubesandbox-sandbox.json` | 单沙箱 Host Sandbox 与 Guest Workload 的 CPU、节流、内存与内存限制失败指标 | `cluster` → `node` → `sandbox_id` → `container_id` |
| `cubesandbox-components.json` | 组件存活状态、CubeMaster 调度、Cubelet 运行时/GC/镜像拉取、CubeAPI 请求速率/延迟、CubeOps 节点与仓库任务、TemplateCenter 构建、CubeProxy 流量/延迟/路由缓存、CubeEgress 与 Cubestor 操作，以及 OTel Collector 自身指标 | `cluster` → `node` → `component` |
| `cubesandbox-network.json` | CubeVS 流量、丢包、会话和 SNAT 端口占用 | `cluster` → `node` → `sandbox_ip` / `snat_ip` |
| `cubesandbox-logs.json`（Loki）或 `cubesandbox-logs-elasticsearch.json`（ES） | 沙箱 stdout/stderr 日志趋势与检索，含 **Component logs** 分组（开启日志后自动预置） | 统一 UID `cubesandbox-logs` |
| `cubesandbox-traces.json` | 基于 span 指标按服务展示 span 速率、错误速率与服务端 span 的 P95 耗时；从 Tempo 查询最近的 trace 和指定沙箱 ID 的 trace | `cluster` → `service`，`sandbox_id` 文本框 |

::: tip 看板口径说明
- 指标看板涵盖精简后的集群、沙箱、网络与组件核心面板，下拉按 `cluster → node → sandbox_id → container_id` 逐级联动。
- CPU 速率单位为使用核数；内存限额为已导出有限限额之和，不等同于物理机容量。
- Host Sandbox 与 Guest Workload 记账口径不同，**不可直接相加**；缺样本不等于 `0`。
- 网络指标在 `cubesandbox-network`，维度是 `sandbox_ip`，不是 `sandbox_id`。见 [网络指标](./network-metrics.md)。
- Loki 仅将低基数字段 `service_name`、`cubesandbox_cluster_id`、`host_name` 建为索引 label，`cubesandbox_sandbox_id` 与 `log_iostream` 保留为 structured metadata，避免产生高基数 stream。
:::

### 常用日志查询与告警表达式参考

#### 日志查询示例

- **Loki（LogQL）**：

```text
# 所有沙箱的 stderr
{service_name="cubesandbox-sandbox"} | log_iostream="stderr"

# 单个沙箱中的错误日志
{service_name="cubesandbox-sandbox"}
  | cubesandbox_sandbox_id="<sandbox-id>"
  |~ "(?i)error|fatal|panic"
```

- **Elasticsearch（Lucene）**：

```text
# 所有沙箱的 stderr
service_name:"cubesandbox-sandbox" AND log_iostream:"stderr"

# 单个沙箱日志
cubesandbox_sandbox_id:"<sandbox-id>"
```

#### 内置告警规则与 Alertmanager（开箱即用）

内置 Prometheus 默认加载 13 条基础告警规则（`CubeObservability/prometheus/alerts.yml`），并默认部署轻量 Alertmanager（`:9093`，自动挂载为 Grafana Alertmanager 数据源），覆盖组件/节点存活（含 push 指标断流检测）、CubeAPI/调度/CubeProxy/TemplateCenter 错误率与延迟、SNAT 端口水位与分配失败、宿主机沙箱内存异常以及 OTel Collector 导出失败：

- **查看实时告警与静默管理**：直接登录 Grafana **Alerting** 页面即可查看告警、创建静默（无需单独暴露 Alertmanager 端口），或访问 `http://<prometheus-host>:9092/alerts`。
- **one-click 配置通知或对接外部 Alertmanager**：
  - 在 `.env` 中设置 `CUBE_ALERT_WEBHOOK_URL=https://hooks.example.com/cube`（或通过 `CUBE_ALERTMANAGER_CONFIG_FILE=/path/to/alertmanager.yml` 提供完整自定义路由配置）后重跑安装器即可接收告警通知。
  - 若已有 Alertmanager，设置 `CUBE_ALERTMANAGER_URL=http://<alertmanager-host>:9093` 即可自动跳过内置实例并直接转发。设为 `CUBE_ALERTS_ENABLED=0` 可仅关闭内置规则（`/etc/cube-sandbox/prometheus/rules/*.yml` 自定义规则仍会加载）；设为 `CUBE_ALERTMANAGER_ENABLED=0` 可关闭内置 Alertmanager。
- **Helm 配置 Webhook、对接外部 Alertmanager 或 `kube-prometheus-stack`**：

```bash
# 通过内置 Alertmanager 发送 Webhook 通知
helm upgrade cube ./deploy/kubernetes/chart --reuse-values \
  --set observability.alerts.webhookUrl=https://hooks.example.com/cube

# 或推送到已有外部 Alertmanager（自动跳过内置 Alertmanager）
helm upgrade cube ./deploy/kubernetes/chart --reuse-values \
  --set observability.alerts.alertmanagerUrl=http://alertmanager.monitoring:9093

# 或渲染 PrometheusRule CRD 供外部 Prometheus Operator 发现
helm upgrade cube ./deploy/kubernetes/chart --reuse-values \
  --set observability.alerts.prometheusRule.enabled=true \
  --set observability.alerts.prometheusRule.labels.release=kube-prometheus-stack
```

#### 建议监控告警表达式（PromQL）

内置 Prometheus 默认加载 13 条集群/组件基础告警规则（`CubeObservability/prometheus/alerts.yml`）并推送至 Alertmanager；以下 PromQL 可作为补充的单沙箱粒度告警起点（CPU、节流、内存占比和采样不可用建议加 `for: 5m`；内存限制失败建议立即触发；占比类表达式仅适用于配置了有限配额的沙箱）：

```promql
# 沙箱 CPU 使用率超过 80%
100 * rate(cubesandbox_host_sandbox_cpu_usage_seconds_total[5m])
  / clamp_min(cubesandbox_host_sandbox_cpu_limit_cores, 0.001) > 80

# CPU 节流周期占比超过 20%
100 * rate(cubesandbox_host_sandbox_cpu_throttled_periods_total[5m])
  / clamp_min(rate(cubesandbox_host_sandbox_cpu_periods_total[5m]), 0.001) > 20

# 沙箱不可回收内存（anon）超过有限上限的 85%
# （使用 anon 而非 memory_current_bytes，避免宿主机可回收 page cache 触发误报）
100 * cubesandbox_host_sandbox_memory_anon_bytes
  / clamp_min(cubesandbox_host_sandbox_memory_limit_bytes, 1) > 85

# 最近 5 分钟内出现内存限制失败
increase(cubesandbox_host_sandbox_memory_failures_total[5m]) > 0

# 存在沙箱但当前无可用资源采样
cubesandbox_node_sandbox_count - cubesandbox_node_sandbox_available_count > 0
```

---

## 进阶配置与运维参考

### 核心环境变量速查（one-click / systemd）

one-click 用户可直接在 `deploy/one-click/env.example` 的 `Observability` 配置段中按需取消注释（Helm 使用 `observability.*` Values，不读取以下环境变量）：

| 类别 | 变量 | 默认值 | 说明 |
| --- | --- | --- | --- |
| **基础开关** | `ONE_CLICK_ENABLE_OBSERVABILITY` | `0` | 可观测性总开关（设为 `1` 开启后默认启用指标；日志仍按需开启） |
| | `CUBE_LOGS_ENABLED` | `0` | 按需开启日志采集与内置日志后端（设为 `1` 开启） |
| | `CUBE_PROMETHEUS_LISTEN_ADDRESS` | `<私网节点IP>:9092`（否则 `127.0.0.1:9092`） | Prometheus 监听地址（控制面 `CUBE_SANDBOX_NODE_IP` 为私网 IPv4 时默认监听 `<节点IP>:9092` 以便多节点内网推送，未设置或为公网 IP 时自动回退 `127.0.0.1:9092`；本机 Grafana 与 OTel Collector 自动跟随，请通过安全组仅放行计算节点或配合 `CUBE_PROMETHEUS_WEB_CONFIG_FILE` + `CUBE_METRICS_AUTHORIZATION` 启用 Basic Auth） |
| | `ONE_CLICK_OBSERVABILITY_ROLE` | `auto` | 角色覆盖：`auto` / `all` / `backend` / `cvm` |
| | `CUBE_OBSERVABILITY_CLUSTER_ID` | `cubesandbox` | 写入指标与日志的集群标签 |
| | `CUBE_SANDBOX_NODE_IP` | 自动探测 | 节点标签及第一台节点地址 |
| | `CUBE_LOGS_BACKEND` | `loki` | 日志后端：`loki` 或 `elasticsearch` |
| **指标输出** | `CUBE_METRICS_OTLP_HTTP_ENDPOINT` | 自动推导 | 外部 Prometheus OTLP/HTTP 基础地址（不含 `/v1/metrics`） |
| | `CUBE_METRICS_REMOTE_WRITE_URL` | 空 | 外部 Prometheus Remote Write 地址（与 OTLP 二选一） |
| | `CUBE_METRICS_AUTHORIZATION` / `CUBE_METRICS_REMOTE_WRITE_TOKEN` | 空 | 指标上报鉴权（完整 Header 或裸 Token，二选一） |
| | `CUBE_METRICS_TENANT_ID` | 空 | 指标 `X-Scope-OrgID` 租户头 |
| **日志输出** | `CUBE_LOGS_OTLP_HTTP_ENDPOINT` | 自动推导 | 外部 Loki OTLP/HTTP 基础地址（不含 `/v1/logs`） |
| | `CUBE_LOGS_ES_ENDPOINT` / `CUBE_LOGS_ES_INDEX` | 自动推导 / `cubesandbox-logs` | Elasticsearch 地址与索引名（与 OTLP 二选一） |
| | `CUBE_LOGS_AUTHORIZATION` / `CUBE_LOGS_TOKEN` | 空 | Loki 上报鉴权（完整 Header 或裸 Token，二选一） |
| | `CUBE_LOGS_TENANT_ID` | 空 | 日志 `X-Scope-OrgID` 租户头 |
| | `CUBE_LOGS_ES_API_KEY` | 空 | ES API Key 鉴权（与 Basic Auth 二选一） |
| | `CUBE_LOGS_ES_USER` / `CUBE_LOGS_ES_PASSWORD` | 空 | ES Basic Auth 凭据（必须成对设置） |
| | `CUBE_LOGS_ES_TLS_INSECURE_SKIP_VERIFY` | `false` | 跳过 ES TLS 校验（仅限临时诊断） |
| **采集微调** | `CUBE_LOGS_SANDBOX_ID` | `*` | 仅 systemd：限制采集单个沙箱 ID（排障时使用） |
| | `CUBE_LOGS_FILE_START_AT` | `beginning` | 仅 systemd：首次读取位置，可选 `beginning` 或 `end` |
| **组件** | `CUBE_METRICS_COMPONENTS_ENABLED` | `1` | 在 `control` 节点（`ONE_CLICK_DEPLOY_ROLE=control`）抓取本机已安装控制面组件的 `/metrics`，`compute` 节点自动跳过（`1`/`0`，兼容 `true`/`false`） |
| | `CUBE_LOGS_COMPONENTS_ENABLED` | `0` | 上报 `/data/log/<组件>/*.log` 的新增日志（`1`/`0`，兼容 `true`/`false`） |
| **告警** | `CUBE_ALERTS_ENABLED` | `1` | 内置 Prometheus 加载 13 条基础告警规则至 `/etc/cube-sandbox/prometheus/rules/cubesandbox-alerts.yml`（设为 `0` 时同目录自定义 `*.yml` 仍会加载；`1`/`0`，兼容 `true`/`false`） |
| | `CUBE_ALERTMANAGER_ENABLED` | `1` | 未设置 `CUBE_ALERTMANAGER_URL` 时部署内置 Alertmanager（`127.0.0.1:9093`，自动接入 Prometheus 和 Grafana） |
| | `CUBE_ALERT_WEBHOOK_URL` | 空 | 内置 Alertmanager 可选 HTTP(S) Webhook 通知地址 |
| | `CUBE_ALERTMANAGER_CONFIG_FILE` | 空 | 内置 Alertmanager 可选自定义 `alertmanager.yml` 文件路径 |
| | `CUBE_ALERTMANAGER_URL` | 空 | 可选外部 Alertmanager 地址（`http://` 或 `https://`）；设置后自动跳过内置 Alertmanager |
| **链路追踪** | `CUBE_TRACES_ENABLED` | `0` | 通过本机 Collector 导出组件链路追踪（`1`/`0`）；切换时会重启一次 CubeAPI、CubeMaster、CubeTemplateCenter、CubeProxy 与 Cubelet |
| | `CUBE_TRACES_GUEST_ENABLED` | `0` | 对之后新建的沙箱拉取 `cube-agent` span，需先开启 `CUBE_TRACES_ENABLED=1` |
| | `CUBE_TRACES_PROXY_ENABLED` | `1` | 开启 `CUBE_TRACES_ENABLED=1` 时自动接入 CubeProxy 数据面追踪（`:4318/v1/traces`）；设为 `0` 可单独关闭 CubeProxy 追踪 |
| | `CUBE_TRACES_OTLP_ENDPOINT` | 空 | 外部 OTLP/gRPC 接收端；留空即使用内置 Tempo（填写后将跳过部署内置 Tempo） |
| | `CUBE_TRACES_AUTHORIZATION` / `CUBE_TRACES_TOKEN` | 空 | 外部追踪接收端与 `CUBE_GRAFANA_TEMPO_URL` 的可选 `Authorization` 鉴权头（完整值或 Bearer Token，二选一） |
| | `CUBE_TRACES_TENANT_ID` | 空 | 外部追踪接收端与 `CUBE_GRAFANA_TEMPO_URL` 的可选 `X-Scope-OrgID` 租户头 |
| **存储与容量** | `CUBE_PROMETHEUS_RETENTION_TIME` / `CUBE_PROMETHEUS_RETENTION_SIZE` | `15d` / `40GB` | 内置 Prometheus 数据保留时长与空间上限 |
| | `CUBE_LOKI_RETENTION_PERIOD` | `15d` | 内置 Loki 日志保留时长 |
| | `CUBE_TEMPO_RETENTION_PERIOD` | `15d` | 内置 Tempo 追踪保留时长 |
| | `CUBE_ES_HEAP_SIZE` | `1g` | 内置 Elasticsearch JVM 堆大小（建议不超过可用内存 50%） |
| | `CUBE_GRAFANA_ADMIN_PASSWORD` | 自动生成（32位）；手工指定≥16位 | 内置 Grafana 管理员密码（持久化至 `/etc/cube-sandbox/grafana/admin_password`，升级时复用） |

> 内置 Grafana provisioning 会自动复用上述指标/日志凭证；执行 `grafana/install.sh dashboards` 可向已有 Grafana 按 UID 导入或更新数据源与看板。

### 预览与排查生成的 Collector 配置

**请勿直接手工修改**安装后的 `/etc/cube-sandbox/otelcol/otelcol.yaml` 或 Kubernetes ConfigMap，重新安装/升级会将其覆盖。如需确认当前参数渲染出的完整配置，请使用内置渲染命令：

```bash
# systemd 形态：基于当前环境变量渲染 Collector 配置（不执行安装）
./deploy/one-click/observability/install.sh render cvm

# Kubernetes Helm 形态：预览模板（render-only 占位凭据仅用于本地渲染）
helm template cube ./deploy/kubernetes/chart \
  --set observability.enabled=true \
  --set-string mysql.password=render-only \
  --set-string mysql.rootPassword=render-only \
  --set-string redis.password=render-only \
  -s templates/observability.yaml
```

### 默认运行参数与语义字段

| 项目 | 默认行为与调优建议 |
| --- | --- |
| **抓取周期 / 超时** | 资源、宿主机与组件指标：systemd 与 Helm 均默认 `15s / 10s`（Helm 可通过 `observability.otelCollector.scrapeInterval` 调整，不得小于 `10s`）。网络指标：两者均固定为 `30s / 10s` |
| **内存限制与批处理** | Collector `memory_limiter` 固定 `256MiB`（Helm Pod request/limit `128Mi / 512Mi`）；batch 大小 `1024`，超时 `2s`（systemd）/ `5s`（Helm） |
| **队列与可靠性** | OTLP 使用 `1000` 容量的磁盘队列（`file_storage`）并持续重试；Remote Write 使用 WAL；ES 使用内存队列（`1000`、`10` 消费者、最多重试 `5` 次，持续故障可能丢日志） |
| **数据保留策略** | 内置 Prometheus 与 Loki 默认保留 `15d`；Elasticsearch 需自行配置 ILM 清理策略 |
| **日志标准字段** | 沙箱日志包含 `service_name=cubesandbox-sandbox`、`cubesandbox_log_source=sandbox-init`、`cubesandbox_cluster_id`、`host_name`、`cubesandbox_sandbox_id`、`log_iostream`（`stdout`/`stderr`）、`log_file_path`；组件日志使用 `service_name=cubesandbox-<组件>`、`cubesandbox_log_source=component`、`cubesandbox_component_name=<组件>` |

### 扩展采集其他组件日志与指标

两种安装方式都会采集[采集范围与数据流](#采集范围与数据流)中列出的组件日志和指标。

新增组件 `/metrics` 抓取目标时需更新以下位置：
- Helm：在 `deploy/kubernetes/chart/values.yaml` 的 `observability.metrics.components.targets` 中增加 `{component, portName}` 项（无需修改模板）。`component` 填 Pod 的 `app.kubernetes.io/component` label，`portName` 填具名容器端口；抓取到的序列带 `component="cube-<component>"`（已以 `cube-` 开头的不会重复添加），看板下拉与 PromQL 中应使用该值；
- one-click / systemd：在 `deploy/one-click/observability/otelcol/install.sh` 的 `component_metrics_targets()` 中添加目标；
- Grafana：`cubesandbox-components.json` 的 `component` 下拉框会基于 `up{job="cubesandbox-components"}` 自动发现新组件（仅当组件导出非 Go 业务指标时需在 `CubeObservability/grafana/generate_dashboards.py` 中补充专属面板）。

如需扩展新组件日志，请修改配置生成器而非运行态文件：
- systemd：`deploy/one-click/observability/otelcol/install.sh` 中的 `write_otel_config()`；
- Helm：`deploy/kubernetes/chart/templates/observability.yaml` 中的 Collector ConfigMap 与 volumes，并在 `values.yaml` 暴露默认关闭的开关。

扩展约束：
- 每个组件使用独立 receiver 与 pipeline（如 `filelog/component_cubelet`、`logs/component_cubelet`），以 `start_at: end` 读取，解析失败需保留原始 `Body` 且不得阻断其他管道；
- 同时写入 OTel 资源属性与 Elasticsearch 扁平字段（`service.name`/`service_name`、`cubesandbox.log.source`/`cubesandbox_log_source=component`、`cubesandbox.component.name`/`cubesandbox_component_name`），只索引稳定低基数 label，高基数 ID 保留为 structured metadata；
- 只挂载必需的宿主机只读目录，严禁挂载宿主机根目录；按需使用 `redaction`/`transform` 脱敏凭据与 Header；
- 同步更新生成器、双语文档、Grafana 看板与 `otelcol validate` 测试。

关于 Collector Pipeline 内部实现与数据契约的更多细节，请参阅 [CubeObservability 与 OTel Collector 方案](../dev/sandbox-otel-recommendation.md)。
