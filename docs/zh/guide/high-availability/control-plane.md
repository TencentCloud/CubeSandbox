---
title: 控制面高可用
lang: zh-CN
---

# 控制面高可用

本文介绍如何让 CubeSandbox 控制面具备高可用能力：包含整体架构、生产配置，以及故障时的预期表现与常见坑。

核心思路很简单：**控制面服务本身保持无状态、多副本部署，把所有需要持久化的数据放到外部高可用存储中。**

::: tip 先看结论（v0.9.0+）
- **控制面服务已默认多副本**：新装 Helm Chart 时，无状态控制面组件默认 `replicas: 2`，模板制品默认存到 S3（`s3Backed: true`）。
- **内置存储仍是单点**：Chart 自带的 MySQL、Redis、MinIO 都是单副本，只适合测试；**生产环境必须换成外部高可用版本**。
- **推荐部署方式**：生产高可用请使用 **全 Kubernetes 部署** 或 **[混合部署](../hybrid-deploy.md)**（K8s 控制面 + 物理机数据面）。一键部署默认单控制节点，只适合测试或中小规模环境。
:::

---

## 一、高可用架构

### 1.1 总体拓扑

生产环境建议准备至少 **3 台**独立的 K8s 控制面节点（尽量分布在不同宿主机或可用区），让控制面多副本分散运行，并统一对接外部高可用数据库、Redis 和对象存储：

![CubeSandbox 控制面高可用架构图](../../../assets/ha-control-plane-arch-zh.svg)

### 1.2 各组件怎么实现高可用

| 组件 | 推荐副本 | 无状态前提 | 怎么避免多副本冲突 |
| --- | --- | --- | --- |
| `cube-api` | `≥ 2` | 天然无状态 | 直连数据库和 `cube-master`，可直接水平扩容 |
| `cube-webui` | `≥ 2` | 天然无状态 | 静态 Nginx，反向代理到 `cube-ops` |
| `cube-master` | `≥ 2` | 开启 S3 制品存储并关闭本地 PVC（或用 RWX 共享盘） | 状态存 DB/Redis；同一沙箱的并发操作靠 Redis 锁串行化；路由变更实时广播给其他副本和所有 `cube-proxy` |
| `cube-templatecenter` | `≥ 2` | 开启 S3 制品存储，每个 Pod 用独立临时盘（默认 50Gi） | 相同模板的并发构建靠数据库锁去重；内置巡检每 10 分钟自动清理因 Pod 重启中断的残留任务 |
| `cube-ops` | `≥ 2` | 组件仓库使用 S3（默认）；若用本地文件需配 RWX 共享盘 | 节点心跳写 DB 并同步最新 IP 到 Redis；离线导入任务靠数据库租约防并发冲突 |
| `cube-node-operator` | `2`（仅 K8s 计算面） | 状态保存在 K8s StatefulSet 注解中 | 主备双副本，通过 K8s Lease 选主（15 秒超时切换），流量只路由给当前 Leader |
| `cubemastercli` | `1` | 运维命令行 Pod | 仅用于 `kubectl exec` 执行命令，不承接业务流量，无需多副本 |

### 1.3 外部高可用依赖（生产必配）

控制面本身无状态后，高可用的关键就在这三项外部依赖：

1. **高可用数据库（MySQL 8.0+ / PostgreSQL）**
   保存模板、沙箱元数据、节点与配额信息。生产请使用云托管主从版或自建 MGR / Patroni；配置 `mysql.host` 或 `postgres.host` 后，Chart 会自动停用内置单副本 MySQL。
2. **高可用 Redis**
   保存沙箱路由、节点最新 IP、分布式锁和 `cube-proxy` 注册表。支持三种外部高可用接入：
   - **云托管单入口**（填 `redis.host`）；
   - **外部 Sentinel 哨兵**（填 `redis.masterName` + `redis.sentinelNodes`）；
   - **原生 Redis Cluster**（填 `redis.clusterNodes`，强制 `db: 0`，详见 [Redis Cluster 部署与迁移](../redis-cluster.md)）。
3. **高可用对象存储（S3 / COS / 外部高可用 MinIO）**
   统一存放模板制品、CubeOps 组件包和 S3 Volume。生产请关闭内置 MinIO（`minio.enabled: false`）；混合部署中集群外计算节点无法访问 K8s 内置 MinIO，必须使用双方都能直连的外部对象存储。

### 1.4 计算节点如何连到高可用控制面

- **全 K8s 部署**：通过集群内 `ClusterIP` Service 自动负载均衡到所有健康副本。
- **混合部署（物理机/虚拟机）**：为 `cube-master:8089` 和 `cube-ops:3010` 暴露**高可用内网 LB**；同时计算节点客户端也支持填写逗号分隔的多个地址，遇到网络错误会自动切换下一个。

---

## 二、生产配置

### 2.1 部署前准备

1. **准备至少 3 台控制面节点**（建议 ≥ 4C8G），打上控制面标签（生产可加污点防止业务 Pod 混部）：

```bash
for node in control-01 control-02 control-03; do
  kubectl label nodes "$node" cube.tencent.com/cube-control=true --overwrite
  # 可选：禁止无关 Pod 调度到控制面节点
  kubectl taint nodes "$node" cube.tencent.com/control=true:NoSchedule --overwrite
done
```

2. **做好时钟同步**：所有控制面和计算节点开启 `chrony` / `ntpd`，时间偏差**远小于 15 秒**（节点心跳过期时间为 15 秒）。
3. **打通网络**：确认控制面节点（及需要拉模板的计算节点）都能访问外部 DB、Redis 和 S3/COS。

### 2.2 Helm 高可用配置（推荐：外部 S3 + 多副本）

将以下配置合并到您的 `values.yaml` 中：

```yaml
# --- 1. 外部高可用数据库（填 host 后自动停用内置单副本 MySQL） ---
database:
  driver: mysql                   # 用 PostgreSQL 时改为 postgres 并改填下方 postgres 段
mysql:
  host: "<ha-mysql-vip-or-fqdn>"
  port: 3306
  database: "cube_mvp"
  user: "cube"
  password: "<strong-mysql-password>"

# 如使用外部高可用 PostgreSQL：
# postgres:
#   host: "<ha-pg-vip-or-fqdn>"
#   port: 5432
#   database: "cube_mvp"
#   user: "cube"
#   password: "<strong-pg-password>"

# --- 2. 外部高可用 Redis（三选一，配好后自动停用内置单副本 Redis） ---
redis:
  # 方式 A：托管高可用 Redis 单入口（需填域名或 IP）
  host: "<ha-redis-vip-or-fqdn>"
  port: 6379
  password: "<strong-redis-password>"
  db: 0

  # 方式 B：外部 Redis Sentinel（需把上方 host 留空）
  # host: ""
  # masterName: "mymaster"
  # sentinelNodes: "10.0.0.11:26379,10.0.0.12:26379,10.0.0.13:26379"
  # sentinelPassword: ""

  # 方式 C：外部原生 Redis Cluster（host 与 masterName 留空，db 必须为 0）
  # host: ""
  # clusterNodes: "10.0.0.21:6379,10.0.0.22:6379,10.0.0.23:6379"
  # db: 0

# --- 3. 外部高可用对象存储（关闭内置单副本 MinIO） ---
minio:
  enabled: false

volumeS3:
  endpoint: "https://<ha-s3-or-cos-endpoint>"
  accessKeyId: "<s3-access-key>"
  secretAccessKey: "<s3-secret-key>"
  bucket: "cube-volumes"
  region: "ap-guangzhou"
  # path-style S3 或独立高可用 MinIO 可取消下方注释
  # extraOpts: "-ouse_path_request_style"

# --- 4. 控制面多副本 ---
controlPlane:
  enabled: true
  deploymentStrategy:
    type: RollingUpdate
    rollingUpdate:
      maxUnavailable: 0
      maxSurge: 1

  artifactStore:
    s3Backed: true                # 模板存外部 S3，Master 与 TemplateCenter 才能跨节点多副本
    # COS / OBS 要求 virtual-hosted 风格时改为 "virtual"
    s3AddressingStyle: ""         # 可选："" / "auto" / "path" / "virtual"

  master:
    replicas: 2                   # 生产建议 2~3
    persistence:
      enabled: false              # 开启 s3Backed 时必须关闭本地 PVC

  templateCenter:
    replicas: 2                   # 生产建议 >= 2
    colocateWithMaster: false
    scratch:
      enabled: true               # 每个 Pod 独立临时盘，Pod 重建自动回收
      size: 50Gi                  # 需大于「最大镜像解压体积 + 可写层大小」
      storageClassName: ""        # 多可用区云 K8s 建议用 WaitForFirstConsumer 类型的 SC

  api:
    replicas: 2                   # 生产建议 2~3
    sandboxDomain: "sandbox.example.com"

cubeOps:
  enabled: true
  replicas: 2
  s3:
    bucket: "cube-ops"            # 复用 volumeS3 的端点和密钥，单独一个 bucket
    addressingStyle: ""           # COS/OBS 需 virtual-hosted 时同步改为 "virtual"

webui:
  enabled: true
  replicas: 2

# 仅全 K8s 计算面（cubeNode.enabled=true）生效：Operator 主备双副本
nodeRollout:
  operator:
    replicas: 2
```

::: details 没有外部 S3 时怎么办？（使用 ReadWriteMany 共享文件存储）
如果环境没有外部 S3/COS，但有支持 `ReadWriteMany` 的共享文件系统（如 CFS / NFS），也可以部署多副本控制面：

```yaml
minio:
  enabled: false

controlPlane:
  artifactStore:
    backend: fs
    s3Backed: false               # fs 模式必须关闭 s3Backed
  master:
    replicas: 2
    persistence:
      enabled: true
      storageClassName: "<rwx-storage-class>"
      accessModes:
        - ReadWriteMany
  templateCenter:
    replicas: 2
    colocateWithMaster: false

cubeOps:
  replicas: 2
  store:
    backend: fs
    fs:
      publicURL: "http://<计算节点可访问的-CubeOps-地址>:3010"
      signingKey: ""              # 留空会自动生成并写入 Secret，多副本共用
      persistence:
        enabled: true
        storageClassName: "<rwx-storage-class>"
        accessModes:
          - ReadWriteMany
```

注意：`fs` 模式下如果使用单节点挂载的 `ReadWriteOnce` PVC，Helm 会直接报错拦截 `replicas > 1`，防止第二副本卡死在 `Pending`。
:::

### 2.3 生产加固：防止多副本落到同一台机器

目前 Chart 的 `placement.controlPlane` 只配了节点选择和容忍，**没有默认加反亲和（`topologySpreadConstraints`）和 `PodDisruptionBudget`（PDB）**。节点重启后，多个副本仍可能挤在同一台机器上。

生产环境建议补两项配置：
1. **给核心控制面加上 PDB**，避免运维维护节点时把所有副本一次全赶走：

```yaml
apiVersion: policy/v1
kind: PodDisruptionBudget
metadata:
  name: cube-control-plane-pdb
  namespace: cube-system
spec:
  minAvailable: 1
  selector:
    matchLabels:
      app.kubernetes.io/instance: cube
      app.kubernetes.io/component: master
# 同理为 api、ops、templatecenter、cube-node-operator 各建一个 minAvailable: 1 的 PDB
```

2. **通过 Helm `--post-renderer`（如 Kustomize）或集群调度策略补充跨节点/跨可用区打散**（`topologySpreadConstraints`，按 `kubernetes.io/hostname` 或 `topology.kubernetes.io/zone`）。

### 2.4 从旧版单副本本地 PVC 升级到高可用 S3

如果老集群之前把模板存在本地 PVC（`master.persistence.enabled: true`），直接升级到 v0.9.0 的 S3 模式会被 Helm 自动拦截，避免旧模板突然丢失报 404。

按以下 3 步安全切换：
1. 确认外部 S3/COS 已通，并确认老模板已迁移或允许升级后重新构建；
2. 升级时显式带上确认参数 `storageMigrationAck=true`：

```bash
helm upgrade cube ./deploy/kubernetes/chart \
  -n cube-system \
  -f ha-control-plane-values.yaml \
  --set controlPlane.artifactStore.storageMigrationAck=true \
  --wait --timeout 30m
```

3. 升级完成后去掉 `storageMigrationAck`，确认各控制面组件均有 2 个以上副本且分散在不同节点。

### 2.5 上线验收

```bash
# 1. 看副本数是否 >= 2，且不在同一台控制面节点上
kubectl get pods -n cube-system -o wide \
  -l 'app.kubernetes.io/component in (master,templatecenter,api,ops,webui,cube-node-operator)'

# 2. 看 Operator 是否已选出唯一 Leader（仅全 K8s 部署需要看）
kubectl get pods -n cube-system \
  -l app.kubernetes.io/component=cube-node-operator \
  -L cube.tencent.com/operator-leader

# 3. 确认内置单副本 MySQL / Redis / MinIO 已全部关闭（输出应为空）
kubectl get statefulset -n cube-system \
  -l 'app.kubernetes.io/component in (mysql,redis,minio)'

# 4. 跑一遍 Helm 健康检查
helm test cube -n cube-system --timeout 10m --logs
```

---

## 三、故障预期与常见问题

### 3.1 出故障时会发生什么？

| 故障场景 | 正在运行的沙箱 | 控制面接口 / 运维 | 自动恢复时间与做法 |
| --- | --- | --- | --- |
| **单个 `master` / `api` / `ops` / `webui` 挂掉** | **不受影响** | 打到该 Pod 的在途请求报错，重试即可 | 秒级自动切到存活副本（readiness 探活 10 秒） |
| **单个 `templatecenter` 构建中途挂掉** | **不受影响** | **该 Pod 上正在跑的构建会失败**；其他副本仍可接新构建 | 新构建秒级走其他副本；中断任务由后台巡检超时标记为 `FAILED` 后重试即可 |
| **`cube-node-operator` 主节点挂掉** | **不受影响** | 切主期间节点升级回调短暂报 `503` 并自动重试 | 备副本约 15 秒接管 Leader，自动续跑未完成的节点升级 |
| **外部 Redis 切主（Sentinel / Cluster）** | 已缓存路由的存量流量不受影响 | 切主瞬间新建/暂停/恢复可能短暂报错 | 组件自动刷新拓扑重试一次；网络断开需调用方重试 |
| **外部数据库切主或短暂抖动** | **不受影响**（运行中沙箱不查库） | 依赖数据库的创建/查询/模板接口短暂报错 | 数据库恢复后连接池自动重连 |
| **外部对象存储（S3 / COS）短暂不可用** | 未读写 S3 Volume 的沙箱不受影响 | 模板构建上传、新节点拉模板、组件包与 S3 卷报错 | 恢复后重试即可；计算节点拉模板支持断点续传 |

### 3.2 常见问题与避坑

1. **多副本滚动升级 `CubeMaster` 时，先别做跨机恢复**
   跨版本升级期间如果新老副本混跑，老副本不认识新路由事件，可能缓存旧地址。等所有 `cube-master` 副本都升完再做跨机恢复；如果需要回滚，**先回滚 `cube-proxy`，再回滚 `cube-master`**（详见[节点相关操作](../node-operations.md#控制面与数据面如何跟随节点-ip-变更)）。

2. **节点状态反复在正常和 `(down)` 之间抖动**
   多半是机器时间没同步。节点心跳过期只有 **15 秒**，请检查所有控制面和计算节点的 NTP/Chrony 时间差。

3. **外部 PostgreSQL 从 `<= v0.8.0` 升级时报错 `SQLSTATE 0A000`**
   含 `ADD COLUMN` 的表结构变更会让旧连接缓存报错。升级时先停掉读库的老控制面副本，建表迁移完成后再起新副本（详见[Kubernetes 升级](../kubernetes/upgrade.md#数据库与版本迁移注意事项)）。

4. **接入原生 Redis Cluster 的 3 个限制**
   必须用 `db: 0`；仅支持 IPv4 + 密码（不支持 TLS 和 ACL 用户名）；控制面和 `cube-proxy` 必须能**直连 Cluster 里的每一个节点 IP**，不能只经一个 LB 代理（详见 [Redis Cluster 部署与迁移](../redis-cluster.md)）。

5. **构建大镜像报磁盘不足，或 `templatecenter` Pod 挂载卷卡死**
   `templatecenter` 每个 Pod 默认配 50Gi 临时盘，构建超大镜像请调大 `scratch.size`。在多可用区云 K8s 上，务必给 `scratch.storageClassName` 配 `WaitForFirstConsumer` 的存储类，否则云盘和 Pod 可能分到不同可用区导致挂载失败。

6. **使用 COS / OBS 或 `volumeS3.existingSecret` 时的配置细节**
   - COS / OBS 要求 virtual-hosted 域名风格时，把 `controlPlane.artifactStore.s3AddressingStyle` 和 `cubeOps.s3.addressingStyle` 都设为 `"virtual"`。
   - 如果用 `volumeS3.existingSecret` 挂配置文件，Helm 无法自动提取密钥给 `master` 和 `templatecenter`，需在 `global.env` 中显式补全 `CUBE_S3_ENDPOINT` / `BUCKET` / `ACCESS_KEY_ID` / `SECRET_ACCESS_KEY`。

7. **手动改了 `cubeProxy.adminToken` 后，路由刷新变慢**
   通过 Helm 修改该 token 会自动触发 `cube-master` 和 `cube-proxy` 联动重启；如果是直接 `kubectl edit secret` 改的，请手动重启两边 Deployment，否则缓存失效请求会报 `403`，路由要等最多 65 秒才会自然过期。

---

## 相关文档

- [数据面高可用](./data-plane.md)
- [混合部署（K8s 控制面 + 物理机 / 虚拟机数据面）](../hybrid-deploy.md)
- [Kubernetes 架构说明](../kubernetes/architecture.md)
- [Kubernetes 升级](../kubernetes/upgrade.md)
- [Redis Cluster 部署与迁移](../redis-cluster.md)
