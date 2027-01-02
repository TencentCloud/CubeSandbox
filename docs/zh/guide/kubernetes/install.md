# Helm 安装

在现有 K8s 集群上完成 CubeSandbox 的 Helm 安装。


## 安装流程

```text
① 集群就绪
    ↓
② 给节点打标签（以及角色污点）
    ↓
③ 准备 values 配置
    ↓
④ helm upgrade --install
    ↓
⑤ 验证
```


## 1. 前置条件

节点侧空闲检测、升级和回退要求见[沙箱生命周期](../lifecycle.md)。

| 项目 | 要求 |
| --- | --- |
| Kubernetes | **≥ v1.24+** |
| 工具 | `kubectl`、Helm v3.10+ |
| 存储 | 集群有可用 StorageClass |
| 镜像拉取 | 节点能联网拉取镜像 |
| 计算节点内核 | CubeEgress 要求计算节点 Linux 内核 **≥ 5.4.259**。见[出网安全代理 · 宿主机内核](../security-proxy.md#宿主机内核)。 |

### 节点角色

CubeSandbox 用 **标签** 区分两类节点：

| 角色 | 建议规格 | 用途 |
| --- | --- | --- |
| **控制面节点** | ≥ 1 台；生产建议 3+；≥ 4C8G | 跑Cube的控制面组件 |
| **计算节点** | ≥ 1 台；建议 16C32G+ | 跑沙箱 |

::: tip 建议
使用独立的机器作为计算节点。
:::

::: details 什么是 PVM？（技术原理）
PVM（Pagetable-based Virtual Machine）是一种**基于页表的嵌套虚拟化框架**，构建于 KVM 之上。与传统嵌套虚拟化不同，PVM 不依赖宿主 hypervisor 向 guest 暴露 Intel VT-x / AMD-V 等硬件虚拟化扩展，而是在 guest 内核层通过共享内存区域和影子页表（shadow page table）来完成特权级切换与内存虚拟化，对宿主 hypervisor 完全透明。

PVM 最初由论文 [《PVM: Efficient Shadow Paging for Deploying Secure Containers in Cloud-native Environment》](https://dl.acm.org/doi/10.1145/3600006.3613158) 提出。腾讯云在此基础上进行了大量功能与性能改进、bugfix，并将相关工作开源至 [OpenCloudOS 内核](https://gitee.com/OpenCloudOS/OpenCloudOS-Kernel.git)，供社区使用。数年来，我们已在腾讯云生产环境部署了大量 PVM 实例，其可靠性已经过生产验证。
:::


## 2. 确认集群就绪

```bash
kubectl get nodes -o wide
kubectl get storageclass # 非空
helm version --short # ≥ v3.10
```

记下稍后要用的节点名。确认至少有一台节点用于跑控制面、另一台跑计算面。


## 3. 给节点打标签、角色

### 3.1 多节点（推荐，控制面 / 计算面分离）

正常情况下，请为 K8s 添加至少 2 台机器，采用控制面、计算面分离的方式进行部署：

请执行命令为相关节点打标签：

```bash
# 控制面节点
kubectl label nodes <control-node> cube.tencent.com/cube-control=true --overwrite

# 裸金属计算节点（保持宿主机内核）
kubectl label nodes <compute-node> cube.tencent.com/cube-node=true --overwrite

# PVM 计算节点（同时打全两个标签，自动安装 PVM）
kubectl label nodes <pvm-compute-node> \
  cube.tencent.com/cube-node=true \
  cube.tencent.com/allow-pvm-bootstrap=true \
  --overwrite
```

请在加入新 PVM 节点时同时打上这两个标签。已运行的普通计算节点不支持直接补打标签切为 PVM（模板所用内核不同），如需切换请先迁移走节点上的沙箱并按[升级指南 · 下线计算节点](./upgrade.md#下线计算节点)流程下线，重装系统后再以这两个标签重新加入集群。

打角色污点（避免无关负载落到这些节点上）：

```bash
# 可选
# kubectl taint nodes <control-node> cube.tencent.com/control=true:NoSchedule --overwrite

# 计算节点必打
kubectl taint nodes <compute-node> cube.tencent.com/compute=true:NoSchedule --overwrite
```

### 3.2 单节点（不推荐）

::: tip 提示

对于单节点的情况，我们更推荐采用 [快速开始](../quickstart.md) 的方式进行部署，而不是使用 K8s。
:::

::: details 单节点标签与污点
若您的 K8s 集群内仅有 1 台机器，可尝试通过以下方式打标签、污点（不推荐）:

```bash
export NODE=<你的节点名>

kubectl label nodes "$NODE" \
  cube.tencent.com/cube-control=true \
  cube.tencent.com/cube-node=true \
  cube.tencent.com/allow-pvm-bootstrap=true \
  --overwrite

kubectl taint nodes "$NODE" cube.tencent.com/control=true:NoSchedule --overwrite
kubectl taint nodes "$NODE" cube.tencent.com/compute=true:NoSchedule --overwrite
```
:::


## 4. 准备配置文件

执行创建配置文件：

```bash
cp deploy/kubernetes/chart/runtime-values.example.yaml runtime-values.yaml
```

根据您的需求对其进行修改，至少填写以下内容：

```yaml
cubeProxy:
  advertiseIP: "10.0.1.10"
  domain: "cube.app"
  tls:
    mode: selfSigned         # 试用；生产建议 existingSecret / certManager

# 必填
mysql:
  host: ""                   # 空 = 使用内置 MySQL
  password: "replace-me-mysql-password"
  rootPassword: "replace-me-mysql-root-password"
redis:
  host: ""
  password: "replace-me-redis-password"
```



### 更多配置

**宿主机目录挂载**

宿主机目录挂载（`metadata["host-mount"]`）默认关闭。如需开启，在 `runtime-values.yaml` 中添加：

```yaml
hostMount:
  enabled: true
```

创建沙箱前，需先在计算节点的 `hostPaths.dataShared`（默认 `/data/shared`）下准备好要挂载的目录。

**控制面 PVC 配置**

请转到 [8.1 控制面 PVC 配置](#_8-1-控制面-pvc-配置)

**计算节点数据盘**

Cube 会在宿主机 `/data/cubelet`下写入数据，且该路径必须是 **XFS**文件系统。 为便于体验，我们默认会帮您创建 一块 25GB 的**loopback 镜像文件** 并挂载。 

若您希望在生产环境部署，或调整相关配置，请转到 [8.2 计算节点数据盘配置](#_8-2-计算节点数据盘配置)。

**计算节点网络**

::: warning 固定 Pod IP 依赖 CNI 支持
Operator 为每个计算节点创建一个 `cube-node` StatefulSet，**默认并推荐使用 Pod 网络**（`cubeNode.hostNetwork: false`）；`pause-resume` 也支持宿主网络。选型与注意事项见[8.3 cube-node 网络与 Pod 重建](#_8-3-cube-node-网络与-pod-重建)。

:::

**平台全局出网策略与全局白名单**

新版本在新节点部署时默认开启全局黑名单。Helm 不下发黑名单。请在每个计算节点的 `Cubelet/dynamicconf/conf.yaml` 中配置 `common.global_egress_policy`。新节点默认启用 `deny_enabled: true`，预填 14 条 IPv4 网段。复用含旧配置文件的 toolbox hostPath 时完整保留策略块，整个块缺失或为 `null` 时保持关闭且无列表，省略的字段不补齐。

沙箱需要访问黑名单网段内的服务时，把该服务的网段、单 IP（写成 `IP/32`），或 `IP+协议+端口` 写入全局白名单。计算节点或管控服务使用公网 IP 时，把这些公网 IP（写成 `IP/32`）或网段加入黑名单。预填的 14 条网段不含普通公网地址。

预填黑名单包含 `10.0.0.0/8`、`172.16.0.0/12` 和 `192.168.0.0/16`，通常覆盖集群 Service CIDR 和 Pod CIDR。新节点启用默认黑名单后，沙箱若要访问集群 Service/Pod 网段或 CubeProxy ClusterIP，把对应 CIDR 或 `IP:port:tcp` 写入 `cubeNode.operatorAllowOut`。节点 IPv4 DNS 只自动写入白名单的 TCP/UDP 53，解析到 ClusterIP 之后的连接仍需白名单条目。Chart 的 Service CIDR preflight 检查沙箱网段与集群 Service CIDR 是否重叠。沙箱访问 Service 或 Pod 网段仍由 `cubeNode.operatorAllowOut` 单独配置。没有这类访问需求时保持空列表；需要时只加入对应 CIDR 或 `IP:port:tcp`。

在 `runtime-values.yaml` 的 `cubeNode` 下配置全局白名单：

- `operatorAllowOut: []` 写入 `common.operator_allow_out`，支持 IPv4 CIDR、`<ip>[/32]:<port>:tcp|udp` 和 `<ip>[/32]:icmp`。全局策略开启时，这些目标和节点显式配置的 IPv4 DNS（TCP/UDP 53）写入全局白名单。黑名单和白名单按最长掩码匹配，键完全相同时黑名单优先。最终命中白名单后仍要经过沙箱策略。安装或更新策略时，全局白名单会合入每个沙箱的 `allow_out_v3`，不绕过 L7。

Helm 在容器启动时写入全局白名单。完整示例见 [Chart README](https://github.com/TencentCloud/CubeSandbox/blob/master/deploy/kubernetes/chart/README.md#platform-global-egress-policy-and-global-allowlist)。

**链路追踪（可选）**

如需导出沙箱生命周期 span，请随可观测栈设置 `observability.traces.enabled=true`——见 [8.4 链路追踪配置](#_8-4-链路追踪配置)。

**跨机存储**

默认已开启 Cubestor（创建模板时指定 `--backend cubestor` 即可支持跨节点快照与迁移）。如需关闭、改用 JuiceFS 或接入外部对象存储，见 [8.5 跨机存储配置](#_8-5-跨机存储配置)。


## 5. Helm 安装

::: tip 中国大陆用户
在以下任一安装命令中额外加上 `-f deploy/kubernetes/chart/values-cn.yaml`，即可从国内镜像源拉取镜像。
:::


在仓库根目录执行以下命令即可完成安装：

由于该过程会下载较多资源、执行初始化动作，根据您的机器性能、网络状况，需要一段时间才能完成部署。

标准多节点部署：

```bash
# 标准多节点
helm upgrade --install cube ./deploy/kubernetes/chart \
  -n cube-system \
  --create-namespace \
  -f runtime-values.yaml \
  --wait \
  --timeout 90m
```

腾讯云 TKE：

```bash
helm upgrade --install cube ./deploy/kubernetes/chart \
  -n cube-system \
  --create-namespace \
  -f deploy/kubernetes/chart/values-tke.yaml \
  -f runtime-values.yaml \
  --wait \
  --timeout 90m
```

单节点试用：

```bash
helm upgrade --install cube ./deploy/kubernetes/chart \
  -n cube-system \
  --create-namespace \
  -f deploy/kubernetes/chart/values-single-node.yaml \
  -f runtime-values.yaml \
  --wait \
  --timeout 90m
```


## 6. 验证部署

```bash
# 1) Pod 是否 Ready
kubectl get pods -n cube-system -o wide

# 2) 计算节点是否已注册到 CubeOps
kubectl exec -n cube-system deploy/cube-cubemastercli -- \
  sh -lc 'cubeopscli --address "$CUBEOPSCLI_ADDRESS" --port "$CUBEOPSCLI_PORT" node list'

# 3) 内置端到端测试（约数分钟）
helm test cube -n cube-system --timeout 20m --logs
```

期望：

- `cube-node` Ready 数量 = 打了 `cube-node=true` 的节点数
- 命名空间 `cube-system` 下的各个服务均为 Ready
- `helm test` 通过
- 各新计算节点上 `sudo cubevsmapdump --map global_egress` 显示默认黑名单，且只有预期的全局白名单条目

**访问Cube 的 WebUI 界面：**

```bash
kubectl -n cube-system port-forward svc/cube-webui 12088:12088
# 浏览器打开 http://127.0.0.1:12088
```



## 7. 卸载

```bash
helm uninstall cube -n cube-system
kubectl delete namespace cube-system
```

卸载**不会**自动清理：

- 节点上的 Cube 标签 / 角色污点
- 计算节点 hostPath 数据
- PVM 宿主机内核改动


## 8. 高级配置

### 8.1 控制面 PVC 配置

- 默认：CubeMaster / MySQL / Redis / MinIO 走集群 **default StorageClass**
- 指定 SC：在 `runtime-values.yaml` 修改 `persistence.storageClassName: <name>`
- 单节点 / 无 CSI：可改用 hostPath（见 `runtime-values.example.yaml` 注释）


### 8.2 计算节点数据盘配置

对于 **生产部署** ，我们建议您通过运维手段，为每台计算节点配置单独的数据盘，格式化为 XFS 文件系统，并挂载在 `/data/cubelet` 下，这样能获得最佳的性能、稳定性。
然后，在 `runtime-values.yaml` 内配置：

```yaml
bootstrap:
  nodeInit:
    dataCubelet:
      loopback:
        enabled: false
```

若您的节点上没有独立数据盘，我们默认会在初次初始化计算节点时，在`/data/cubelet`下为您挂载 1 块 25G 的loop 设备。

::: warning 只影响「第一次」创建
默认仅在 **`/data/cubelet-xfs.img` 不存在** 时自动创建磁盘镜像文件。 后续更改配置**不会**自动扩容。要换更大盘需在维护窗口内手工处理。
::: 

若您希望自定义数据盘配置，可按照以下方法在安装前调整配置：

| values 路径 | 默认 | 说明 |
| --- | --- | --- |
| `bootstrap.nodeInit.dataCubelet.loopback.enabled` | `true` | 为 `true` 时，bootstrap 会在节点上创建并挂载 loopback XFS |
| `bootstrap.nodeInit.dataCubelet.loopback.imagePath` | `/data/cubelet-xfs.img` | 镜像文件路径 |
| `bootstrap.nodeInit.dataCubelet.loopback.size` | `25G` | **首次创建**镜像时的大小（`truncate -s`） |

```yaml
bootstrap:
  nodeInit:
    dataCubelet:
      loopback:
        enabled: true
        size: 200G   # 按容量规划调整；需小于存放 image 的文件系统剩余空间
```


### 8.3 cube-node 网络与 Pod 重建

**新部署推荐使用默认的 Pod 网络（`cubeNode.hostNetwork: false`）：**

- **避免与 CNI 冲突**：`hostNetwork: true` 已知可能与 Cilium、Calico 等 CNI 插件冲突，导致网络不通或 CubeEgress 出站策略失效；Pod 网络隔离更干净稳定。
- **不干扰宿主机服务**：宿主机网络模式下，`cubevs` 的流量拦截与端口使用可能干扰节点上直接运行的其他宿主机服务；Pod 网络不会产生此类干扰。
- **性能开销可控**：在 Flannel 等 overlay 网络下运行小包负载时，Pod 网络的宿主机 CPU 开销约比 `hostNetwork` 高 10%，对绝大多数场景完全可接受。

如确需使用节点 IP（`cubeNode.hostNetwork: true`），启用前请务必验证不会与集群 CNI（如 Cilium / Calico）及宿主机上的其他服务冲突，并确认宿主机端口和沙箱 CIDR 无重叠。已有 release 切换 `hostNetwork` 模式需要排空并**重启计算节点机器**，详见[升级 · 切换 Big Pod 网络模式](./upgrade.md#切换-big-pod-网络模式)。

两种网络模式都用 `pause-resume` 滚动升级。升级不要求固定 Pod IP；沙箱恢复后，客户端需要重连。TKE 配置仅在 Pod 网络模式下请求固定 Pod IP，要求启用共享网卡 VPC-CNI 和固定 Pod IP 支持。

### 8.4 链路追踪配置

链路追踪默认关闭。在 `runtime-values.yaml` 中随可观测栈一并开启，再执行 `helm upgrade --install`：

```yaml
observability:
  enabled: true
  traces:
    enabled: true
    # 可选：按 10% 对新根请求采样（留空为全量采样）
    # sampleRatio: "0.1"
    # 可选：对之后新建的沙箱同时采集 cube-agent span
    # guest:
    #   enabled: true
    # 可选：转发到外部 OTLP/gRPC 接收端（留空则部署集群内 Tempo）
    # otlpEndpoint: "http://10.0.0.10:4317"
```

- **开箱即用**：默认部署集群内 Tempo，并在 Grafana 中预置 `cubesandbox-traces` 看板（配置外部 `otlpEndpoint` 时跳过内置 Tempo 与该看板）。
- **滚动影响**：开关追踪会滚动更新一次 CubeAPI、CubeMaster、CubeTemplateCenter、CubeProxy 与 `cube-node` Pod。运行中的沙箱不受影响，之后新建的沙箱自动生效。已在组件中显式配置的 `OTEL_EXPORTER_OTLP_ENDPOINT`、`OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` 或 `cubeProxy.tracing.endpoint` 会保持直连不被覆盖。
- **关闭方式**：将 `observability.traces.enabled` 设为 `false` 并重新执行 `helm upgrade --install`。

被追踪的工作流、采样策略、外部后端鉴权、直连导出及 Grafana / TraceQL 检索见[分布式链路追踪](../tracing.md)。

### 8.5 跨机存储配置

默认已开启 **Cubestor**（本地 XFS 读写层 + 共享层），会自动部署专用元数据 Redis、初始化 Job 与逐节点存储工作负载，默认使用内置 MinIO（仅适合快速体验；关闭内置 MinIO 时需配置外部对象存储桶与凭据）。

如果只需单机本地存储可关闭 Cubestor，或改用 JuiceFS：

```yaml
# 关闭 Cubestor（回退为仅使用本地 XFS）
cubeCubestor:
  enabled: false

# 或改用 JuiceFS（直接挂载共享文件系统）
# cubeJuiceFS:
#   enabled: true
```

- **替换外部元数据 / 对象存储、验证与生产调优**：见 [Cubestor 服务配置](../cross-node-snapshot/cubestor.md#k8s-安装部署) 或 [JuiceFS 服务配置](../cross-node-snapshot/juicefs.md#kubernetes-helm-部署)（选型对比见[跨机迁移说明](../cross-node-snapshot/requirements.md)）。
- **已有集群开启或关闭**：需要排空计算节点并临时设置 `lifecycleChangeAck: true`，见[升级 · 修改独立存储开关或配置](./upgrade.md#修改独立存储开关或配置)。

---

## 常见问题速查

| 现象 | 怎么处理 |
| --- | --- |
| 控制面 Pod 一直 Pending | 默认需要节点有 `cube-control=true`（或你改过的 nodeSelector）；再查污点 / toleration |
| `cube-node` DESIRED=0 | 计算节点是否打了 `cube-node=true`？ |
| Helm 报 `CHANGE_ME_*` / 校验失败 | 检查 `runtime-values.yaml` 密码与 `placement` 是否完整 |
| 首次安装很久 / 节点重启 | 启用 PVM 时正常；等指纹就绪、门闩清除后再看 bootstrap / Big Pod |

更细的说明见本目录其它文档：

- [架构说明](./architecture.md)
- [升级](./upgrade.md)
- [常见问题](./faq.md)

---

## 下一步

- **核对[平台全局出网策略](../network-policy.md#平台全局出网策略)**：新节点默认开启全局黑名单。允许调度前，在各新节点执行 `sudo cubevsmapdump --map global_egress`，确认宿主机和管控服务受保护且只有预期的全局白名单生效。计算节点或管控服务使用公网 IP 时，把这些地址写成 `IP/32` 或网段加入黑名单。访问私网 hostPort 时，把 `<nodeIP>:<hostPort>:tcp` 写入全局白名单。沙箱若要访问集群 Service/Pod 网段或 CubeProxy ClusterIP，把对应 CIDR 或 `IP:port:tcp` 写入 `cubeNode.operatorAllowOut`。新节点默认 `dns_learn_server_ip_check_enabled: true`。
- [Kubernetes 部署概览](./index.md)
- [架构说明](./architecture.md)
- [升级](./upgrade.md)
- [常见问题](./faq.md)
- [从客户端连接集群](../multi-node-deploy.md#从客户端连接集群)
- [WebUI 控制台](../webui.md)
- [鉴权](../authentication.md)
