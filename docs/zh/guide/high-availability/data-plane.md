---
title: 数据面高可用
lang: zh-CN
---

# 数据面高可用

本文介绍 CubeSandbox 数据面的高可用架构、生产配置方法，以及在代理宕机、进程重启、节点升级和机器故障时的预期表现与操作指南。

::: info 先了解一个核心边界
单个正在运行的 MicroVM 沙箱跑在一台具体的计算节点上，**不支持运行中无感跨机热迁移**。

因此，数据面高可用的目标是：**把单点故障的影响面压到最小、恢复做到最快**——通过「多副本代理 + 多台同机型节点 + 跨机共享存储 + 自动故障恢复/重建」来实现。
:::

---

## 一、高可用架构

### 1.1 总体拓扑

![CubeSandbox 数据面高可用架构图](../../../assets/ha-data-plane-arch-zh.svg)

### 1.2 四层防护怎么配合

1. **流量入口层（多副本 `cube-proxy` + 动态跟 IP）**
   - `cube-proxy` 无状态多副本部署（默认 2 副本），前面挂高可用 LB 或 SSL Passthrough Ingress。
   - 每个 `cube-proxy` 每 5 秒向 Redis 上报自身地址；沙箱重启、换机或重建后，`CubeMaster` 会立刻通知所有副本清掉旧缓存（即使通知失败，缓存也会在 65 秒内自动过期刷新）。
   - 节点重建换 IP 后，路由按稳定的 `node_id` 每 10 秒自动刷新到新 IP，无需人工干预。

2. **计算节点层（多台同机型 + 安全升级隔离）**
   - 生产建议至少 **3 台同 CPU 型号的计算节点**（最少 2 台），留出 N+1 余量，保证任意单台升级或故障时其余节点扛得住。
   - **K8s 计算面**：`cube-node-operator` 会给每台节点的 StatefulSet 自动加 `PodDisruptionBudget`（防误驱逐），并把日常工具链升级拆成独立 Pod，**不用重建跑沙箱的 `cube-node` Big Pod**；需要重建时按批次自动 `pause-resume` 保护。
   - **物理机混合部署**：计算节点用 systemd 管理，不受 K8s 升级影响，通过 `cubeopscli node isolate` 分批蓝绿升级即可做到存量沙箱零中断。

3. **跨机存储层（推荐 `Cubestor`）**
   默认的本地 `xfs` 把数据全存在单台机器上，机器挂了沙箱就彻底没了。**生产高可用必须用跨机共享存储**，首选 **Cubestor**：

| 对比项 | 本地 `xfs`（单机默认） | `Cubestor`（推荐） | `JuiceFS`（`jfs`） |
| --- | --- | --- | --- |
| 运行时读写速度 | 本地盘速度 | **本地 XFS 读写，接近本地盘** | FUSE 直写共享层 + 本地读缓存 |
| 暂停后跨机恢复（保留内存） | 不支持 | **支持**（后台异步同步到共享层） | **支持** |
| 机器宕机后跨机冷重建 | 不支持 | **支持**（默认开启；排除 `Never` 与宿主机挂载） | **支持**（同左） |
| 存储进程重启对沙箱的影响 | 无独立进程 | **`nvme` 模式内核自动重连，沙箱不中断**；`nbd` 会中断 | FUSE 重启会中断活跃沙箱 |
| 生产外部高可用依赖 | 无 | **独立的高可用元数据引擎**（不能和业务 Redis 共用）+ **外部 S3/COS** | 同左 |

4. **沙箱自愈与容灾层（三条恢复路径）**
   - **本机自动拉起**：v0.9.0 起 `Cubelet` 状态持久化在磁盘上。只重启 `Cubelet` 进程时，沙箱照常运行不中断；哪怕宿主机断电重启，沙箱也会按默认的 `OnFailure` 策略自动原地冷重启。
   - **跨机热恢复（Resume）**：暂停且快照已同步到共享层的沙箱，如果原节点离线或满了，会自动挑一台同机型节点**带内存一起恢复**。
   - **宕机冷重建（Evacuate）**：计算节点彻底挂掉后，由运维确认断电并执行驱逐命令，在健康节点上**保留原 `sandboxID` 冷启动重建**（从最新已同步快照或原模板启动）。

---

## 二、生产配置

### 2.1 数据面代理（`cube-proxy`）高可用

在 Helm `values.yaml` 中配置多副本、正式证书与路由注册表（外部高可用 Redis 见[控制面高可用](./control-plane.md#_2-2-helm-高可用配置-推荐-外部-s3-多副本)）：

```yaml
cubeProxy:
  enabled: true
  replicas: 2                       # 生产建议 >= 2，前置高可用 LB / Ingress
  domain: "sandbox.example.com"     # 须与 controlPlane.api.sandboxDomain 一致

  # 生产请使用正式证书或 certManager，不要用默认自签证书
  tls:
    mode: existingSecret
    existingSecret: "cube-proxy-tls-prod"

  # 保持开启，让 CubeMaster 能在沙箱换机/重启后立刻清理所有副本的路由缓存
  registry:
    enabled: true
    heartbeatIntervalMs: 5000

  # 路由缓存兜底过期时间（秒）
  timeout:
    min: 55
    max: 65

  # 暴露方式 1：Ingress（SSL Passthrough，TLS 直接在 cube-proxy 终结）
  service:
    type: ClusterIP
  ingress:
    enabled: true
    annotations:
      nginx.ingress.kubernetes.io/ssl-passthrough: "true"
      nginx.ingress.kubernetes.io/backend-protocol: "HTTPS"

  # 暴露方式 2：直接挂云厂商 LoadBalancer（关闭上方 ingress）
  # service:
  #   type: LoadBalancer
  # ingress:
  #   enabled: false
```

### 2.2 跨机共享存储（`Cubestor`）高可用

Chart 自带的 `cube-cubestor-redis` 和 MinIO 都是单副本。生产请替换为**专用的外部高可用元数据引擎**（外部 HA Redis / MySQL / TiKV，**切勿和 Cube 业务 Redis 共用**）和**外部高可用 S3/COS**。

#### Kubernetes（Helm）配置

先建好外部元数据和对象存储的密钥 Secret：

```bash
kubectl -n cube-system create secret generic cube-cubestor-meta \
  --from-literal=meta-password='<ha-meta-password>'

kubectl -n cube-system create secret generic cube-cubestor-object \
  --from-literal=access-key='<s3-access-key>' \
  --from-literal=secret-key='<s3-secret-key>'
```

再配置 `cubeCubestor`：

```yaml
cubeCubestor:
  enabled: true
  volumeName: cubestor

  # 生产务必用 nvme，cubestord 重启时内核自动重连，不打断沙箱
  frontend:
    type: nvme
    ioQueues: 4

  # 必须保持 --writeback=false，确保数据真正落到对象存储后再标记可跨机恢复
  mountOptions:
    - --writeback=false
    - --prefetch
    - "16"
    - --max-fuse-io
    - 1M
    - --cache-large-write

  # 本地 XFS 盘配额与自动回收水位（宿主机 /data/cubelet 需启用 prjquota）
  # 留空默认采用 Cubestor 内置水位（本地文件系统容量的 10% / 20%）；按需取消注释显式覆盖
  localQuota: "1024G"
  daemon:
    # reclaimLowMB: 10240           # 剩余低于 10 GiB 开始回收
    # reclaimHighMB: 102400         # 回收到 100 GiB 停止
    reclaimInterval: 60

  # 专用外部高可用元数据引擎（填 url 后自动停用内置单副本 Redis）
  metadata:
    url: "redis://<ha-cubestor-redis-host>:6379/0"   # 也支持 mysql://... / tikv://...
    existingSecret: cube-cubestor-meta
    secretRevision: "v1"            # 轮换密码后改这个版本号触发滚动

  # 外部高可用对象存储（以 COS/S3 为例）
  storage:
    type: s3
    bucket: "https://<bucket>-<appid>.cos.<region>.myqcloud.com/cubestor"
    existingSecret: cube-cubestor-object
```

::: details 混合部署 / 物理机计算节点的 Cubestor 高可用配置
在控制节点（运行 `init.sh` 初始化一次）和所有计算节点的 `.env` 中填入一致的高可用配置（详见 [Cubestor 服务配置](../cross-node-snapshot/cubestor.md)）：

```bash
ONE_CLICK_ENABLE_CUBESTOR=1
CUBE_CUBESTOR_FRONTEND=nvme
CUBE_CUBESTOR_MOUNT_OPTS=--writeback=false

# 专用外部高可用元数据引擎（所有节点保持一致）
CUBE_CUBESTOR_META_URL="redis://<ha-cubestor-redis-host>:6379/0"
CUBE_CUBESTOR_META_PASSWORD="<ha-meta-password>"

# 外部高可用对象存储
CUBE_CUBESTOR_STORAGE="cos"
CUBE_CUBESTOR_BUCKET="https://<bucket>-<appid>.cos.<region>.myqcloud.com"
CUBE_CUBESTOR_ACCESS_KEY="<COS-SecretId>"
CUBE_CUBESTOR_SECRET_KEY="<COS-SecretKey>"

CUBE_CUBESTOR_LOCAL_QUOTA=1024G
CUBE_CUBESTOR_MAX_OPEN_FILES=1048576
```

同时确保每台计算节点：
- `/data/cubelet` 挂在独立 XFS 数据盘上并开启 `prjquota`（如 `mount -t xfs -o prjquota /dev/sdb1 /data/cubelet`）；
- 容器运行时默认 `RLIMIT_NOFILE >= 524288`，防止高密度沙箱报打开文件数超限（`EMFILE`）。
:::

#### 建共享存储模板并提前预热节点

只有创建时指定了 `--backend cubestor`（或 `jfs`）的模板，才能跨机恢复和宕机重建（建好后无法原地改后端）：

```bash
# 1. 创建 Cubestor 模板
cubemastercli tpl create-from-image \
  --image cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/sandbox-code:latest \
  --writable-layer-size 2G \
  --expose-port 49999 \
  --expose-port 49983 \
  --probe 49999 \
  --backend cubestor

# 2. 可选：同构 Cubestor 新节点可直接复用共享镜像与模板，无需逐个 redo；
#    仅在引入新 CPU/内核兼容组，或希望 jfs/xfs 节点不等自动 backfill 立即预热时执行：
cubemastercli tpl redo --template-id <template-id> --node <new-node-id>
```

### 2.3 K8s 计算面安全滚动升级

```yaml
nodeRollout:
  enabled: true
  maxUnavailable: 1                 # 每次只升 1 台，控制影响面
  prepullTimeoutSeconds: 300
  rolloutTimeoutSeconds: 1800       # 需大于 drainTimeoutSeconds + uploadTimeoutSeconds
  upgradeStrategy:
    type: pause-resume
    pauseResume:
      drainTimeoutSeconds: 600
      pauseConcurrency: 8
      resumeConcurrency: 8
      # local（默认）：只换存储 Pod 时才等快照上传
      # upload（高可用推荐）：每次升级都等快照传完再重建，万一原节点起不来也能直接跨机恢复
      uploadPolicy: upload
      uploadTimeoutSeconds: 600

# 共享存储新集群默认会自动把已暂停沙箱的配额释放比例设为 1.0，原节点满载时允许自然跨机恢复
cubeOps:
  defaultPausedReleaseRatio: ""
```

> 生产升级建议参考 [Kubernetes 分批蓝绿升级](../kubernetes/upgrade.md#计算节点蓝绿-分批滚动升级-推荐) 或 [混合部署蓝绿升级](../hybrid-deploy.md#option-a-in-cluster-blue-green)，先小批灰度再铺开。

### 2.4 同机型分组与沙箱自愈配置

1. **把同 CPU 机器绑成一个机型（`machine-type`）**
   跨机带内存恢复默认要求源、目标机器的 CPU 和宿主内核版本**完全一致**。为了不让宿主机小版本内核升级导致无法跨机恢复，建议把同款 CPU 的节点绑到同一机型（豁免内核小版本校验，仍校验 CPU 一致）：

```bash
# 查看当前节点的硬件兼容分组
cubeopscli node groups

# 把同 CPU 节点绑定为同一机型
cubeopscli machine-type create intel-prod-pool \
  --display-name "Intel Production Pool" \
  --nodes node-1,node-2,node-3
```

2. **配置自动暂停恢复与按需探活**
   - 异常自动重启默认已开启（`restartPolicy: "OnFailure"`）：沙箱崩溃、宿主机重启时会自动拉起，机器永久宕机时也可通过 `evacuate` 跨机冷重建。如需检测业务进程卡死，可按需添加 `livenessProbe`。
   - 配 `lifecycle: {"on_timeout": "pause", "auto_resume": true}`：空闲自动保存快照，新请求进来时自动唤醒（原节点不可用则跨机唤醒）。

```python
from cubesandbox import Sandbox

sbx = Sandbox.create(
    template="<cubestor-template-id>",
    timeout=600,
    lifecycle={
        "on_timeout": "pause",
        "auto_resume": True,
    },
    # 默认已开启 OnFailure 自动重启；可按需调整退避或添加业务存活探针：
    # restartBackoff={"initialIntervalSecond": 10, "multiplier": 2, "maxIntervalSecond": 300, "maxRestarts": 5},
    # livenessProbe={"httpGet": {"path": "/health", "port": 8080}, "initialDelaySecond": 30, "periodSecond": 10, "failureThreshold": 3},
)

# 如果接下来要做节点维护或跨机恢复，请先等快照同步到共享层完成
sbx.pause()
info = sbx.wait_pause_remote_ready(timeout=300)
assert info.is_pause_remote_ready
```

---

## 三、故障预期与常见问题

### 3.1 出故障或维护时会发生什么？

| 场景 | 沙箱状态与数据 | 网络连接 | 怎么恢复 |
| --- | --- | --- | --- |
| **单个 `cube-proxy` 挂掉或重启** | **不受影响** | 经过该副本的已有长连接（WS/SSE/gRPC）断开 | 客户端重连自动切到存活副本；新请求无感 |
| **物理机只重启 `Cubelet` 进程** | **沙箱持续运行不中断**；暂停沙箱保留 | **已有连接不断** | `Cubelet` 起来后自动重新接管原有沙箱；仅重启几秒内不能新建/暂停 |
| **K8s `cube-node` Pod 重建** | 内存和磁盘通过 `pause-resume` 保留 | **现有连接会断**，需重连 | Operator 自动隔离 → 暂停 → 重建 Pod → 恢复沙箱 → 取消隔离；新 IP 自动同步给 `cube-proxy` |
| **`cubestord` 崩溃或在线升级** | **`nvme` / `ublk` 模式沙箱不中断**；`nbd` 模式会中断 | `nvme` / `ublk` 仅短暂 I/O 停顿 | 内核 `nvme-tcp` 自动重连、`ublk` 通过 `USER_RECOVERY` 自动恢复；用 `nbd` 时升级前必须先隔离排空 |
| **`cube-juicefs` FUSE 重启** | 运行中的 `jfs` 沙箱报 I/O 错误中断 | 连接断开 | K8s 下 Operator 会先暂停并等上传完成再换 Pod；物理机升级前须先排空 |
| **`cube-egress` 重启** | 沙箱存活 | **正在进行的对外出站连接会断** | 恢复后自动重新拉取策略，新出站连接恢复正常 |
| **计算节点宿主机断电/重启** | 内存丢失；持久化磁盘和已暂停沙箱保留 | 连接全部断开 | 开机后，配了 `OnFailure`/`Always` 的沙箱自动在本机**冷重启**（保留原 ID 和磁盘），路由自动刷新；已暂停沙箱仍可恢复 |
| **计算节点永久硬件宕机** | 15 秒心跳超时后标为 `(down)`，停止新调度；**不会自动跨机驱逐** | 连接全部断开 | 运维确认故障机已断电后手工执行 `mark-down` + `evacuate`：符合条件的共享存储沙箱在健康节点**冷启动重建**（保留 ID，不要求 CPU/内核一致）；已暂停且同步完的沙箱可直接跨机热恢复 |

### 3.2 节点彻底宕机怎么处理？

为防止故障机还在后台写共享存储导致“脑裂”，跨机驱逐**必须由运维确认断电后手动触发**（详见[节点相关操作 · 节点宕机处置](../node-operations.md#节点宕机处置)）：

```bash
# 1. 标记故障机下线（停止调度，不会去连故障机）
cubeopscli node mark-down <failed-node-id>

# 2. 先演练，看哪些沙箱会被冷重建、哪些会被跳过
cubeopscli node evacuate <failed-node-id> --dry-run

# 3. 务必确认故障机已物理断电或断网隔离，再正式执行驱逐（可重复执行）
cubeopscli node evacuate <failed-node-id> --confirm-host-down

# 4. 清理被跳过的沙箱（如本地 xfs / Never 策略 / host-mount）
cubeopscli node destroy-sandboxes <failed-node-id>

# 5. 机器修好上线后恢复调度；报废则直接移除
cubeopscli node recover <failed-node-id>
cubeopscli node unisolate <failed-node-id>
```

### 3.3 常见问题与避坑

1. **没确认故障机断电就执行 `evacuate`（脑裂风险）**
   如果机器只是网络抖动、其实还在写共享存储，强行 `--confirm-host-down` 会导致两台机器同时写同一个沙箱，直接损坏数据。执行前**必须物理断电、关机或彻底断网隔离**。

2. **刚 `pause()` 完立刻跨机恢复失败（`remote_status: inprogress`）**
   `pause()` 和 `create_snapshot()` 返回时只保证本地写完，上传到共享层是后台异步进行的。需要跨机恢复前，请调用 `wait_pause_remote_ready()` 确认已就绪；K8s 升级时把 `uploadPolicy` 设为 `upload`。

3. **跨机热恢复报错“节点不兼容”**
   跨机带内存恢复要求两台机器 CPU 一致，未绑机型时还要求宿主内核版本一致。如果宿主机做过内核小版本升级，先用 `cubeopscli node groups` 检查，再把同 CPU 机器绑到同一个 `machine-type`。注意：宕机 `evacuate` 是冷重启，不要求 CPU 和内核一致。

4. **挂载了 Volume 的沙箱能否跨机？**
   - **`host-mount`（宿主机目录）**：绑死在单机上，**既不能跨机 Resume，也不能 `evacuate`**。
   - **S3 / COS / NFS 插件卷**：支持跨机，但平台不会自动检查目标节点装没装驱动，需运维确保所有计算节点的卷插件和权限一致。

5. **K8s 计算节点别直接 `kubectl drain` 或 `--force` 删 Pod**
   `kubectl drain` 会被 Operator 建的 PDB 拦住，正确下线方式是先 `cubeopscli node isolate` 排空再摘掉节点标签。手动重启单个计算 Pod 时也**千万别加 `--force --grace-period=0`**，否则会跳过暂停保护直接丢数据。

6. **物理机别在还有活跃沙箱时直接跑 `install-compute.sh --mode=upgrade`**
   升级脚本会重启 `cube-egress` 和 `juicefs`，打断现有沙箱流量。请先 `cubeopscli node isolate`，等至少 **60 秒**让在途调度结束、存量排空后再升级。

7. **恢复时偶发 `HTTP 409` 或并发操作报 `HTTP 503`**
   - **`409`**：原节点配额已满且集群里找不到其他兼容且有余量的节点（本地 `xfs` 只能回原节点）。扩容或清理闲置沙箱即可。
   - **`503`（带 `Retry-After: 2`）**：沙箱正在暂停/恢复中，客户端按退避重试即可。

8. **Cubestor 写入报 `EDQUOT` 或高密度报 `EMFILE`**
   - 磁盘明明还有空间却报 `EDQUOT`，说明命中了 `localQuota` 目录配额，请调大 `localQuota` 或执行 `cubestorcli reclaim --level 2`。

---

## 相关文档

- [控制面高可用](./control-plane.md)
- [跨机迁移说明](../cross-node-snapshot/requirements.md)
- [Cubestor 服务配置](../cross-node-snapshot/cubestor.md)
- [节点相关操作（宕机处置与机型配置）](../node-operations.md)
- [沙箱生命周期（自动暂停、恢复与自动重启）](../lifecycle.md)
- [Kubernetes 升级（分批蓝绿与暂停快照上传策略）](../kubernetes/upgrade.md)
