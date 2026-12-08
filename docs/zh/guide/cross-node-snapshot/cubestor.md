# Cubestor 服务配置

Cubestor 是一个专为沙箱设计的跨机存储后端服务，通过分层的设计兼顾运行时性能与存储容量，它把读写拆成两层：

- **本地读写层（`local`）**：位于宿主机本地数据盘，承接沙箱运行时的所有写入和热数据读取，保证接近本地盘的 I/O 性能。
- **共享基线层（`share`）**：通过 JuiceFS 实现模板/快照的跨节点共享，对接远端共享存储；
  > Cubestor 支持各种类型的存储后端，包括文件系统/对象存储/块存储等等，可以通过 **C ABI `.so` 插件**或 **gRPC** 对接其他文件系统以及非文件系统的共享存储。

::: warning 预览版
Cubestor 跨机存储方案目前处于 Preview 预览阶段，配置项、部署脚本及插件接口在后续版本中仍可能调整。默认搭配控制节点内置 Redis 与 MinIO 仅适用于快速体验；生产环境请切换到高可用的元数据引擎与对象存储。
:::

**请注意**，如需使用 Cubestor 请在安装完成后详细阅读[配置说明](#配置说明)了解相关概念，以便针对系统存储情况进行配置。

> - 性能基准见 [Cubestor 多节点性能基准测试报告](/zh/blog/posts/2026-12-04-cubesandbox-cubestor-perf-benchmark)。
> - Cubestor 跨机存储架构设计见 [Cubestor 跨机存储架构](/zh/architecture/cubestor-storage)。

## 前置条件

- 内核要求：
  - 依赖 nvme 模块或 nbd 模块；
  - 所有节点内核支持 FUSE；
- 网络要求：所有节点可访问同一个元数据引擎与存储服务；

可以使用如下脚本快速检查内核是否满足要求：

```bash
# 未安装时可在 one-click 安装包目录中执行
sudo ./scripts/cubestor/check.sh dep

# 已安装后可在节点执行
sudo /usr/local/services/cubetoolbox/scripts/cubestor/check.sh dep
```

## one-click 安装部署

默认 one-click 不会启用 Cubestor 存储方案，需要手动开启。

**应先在控制节点完成配置，然后再操作计算节点。**

可以在安装前编辑 one-click 包中的 `.env`，也可以在安装完成后修改全局配置文件：

```bash
# 安装前编辑
cp env.example .env
vim .env

# 或安装完成后编辑全局配置
vim /usr/local/services/cubetoolbox/.one-click.env
```


### 控制节点初始化

Cube 默认使用控制节点上的 Redis 作为 JuiceFS 元数据引擎，使用控制节点上的 MinIO 作为对象存储。

> 默认内置 Redis / MinIO 仅适用于快速体验；生产环境请参考下文[更换元数据/对象存储](#更换元数据-对象存储)接入外部高可用元数据引擎与对象存储。

1. 在控制节点的配置文件中设置 `ONE_CLICK_ENABLE_CUBESTOR=1`：

```bash
ONE_CLICK_ENABLE_CUBESTOR=1
```

2. 在控制节点初始化 Cubestor 专用 JuiceFS 卷（**全集群只需执行一次**）：

> 初始化默认使用控制节点上的 Redis 和 MinIO 作为元数据引擎和对象存储
> 
> 如需生产使用请参考[更换元数据/对象存储](#更换元数据-对象存储)再执行 init.sh

```bash
sudo /usr/local/services/cubetoolbox/scripts/cubestor/init.sh
```

3. 在控制节点挂载共享目录并启动 `cubestord`：

```bash
sudo /usr/local/services/cubetoolbox/scripts/cubestor/mount.sh
```

### 计算节点初始化

1. 编辑计算节点的 `/usr/local/services/cubetoolbox/.one-click.env`，设置 `ONE_CLICK_ENABLE_CUBESTOR=1`：

```bash
ONE_CLICK_ENABLE_CUBESTOR=1
```

2. 在每台计算节点执行挂载与启动：

```bash
sudo /usr/local/services/cubetoolbox/scripts/cubestor/mount.sh
```

### 节点检查与验证

在控制节点上执行检查脚本：

```bash
sudo /usr/local/services/cubetoolbox/scripts/cubestor/check.sh
```

应当输出类似如下内容，说明所有节点均成功挂载 JuiceFS 卷：

```bash
# sudo /usr/local/services/cubetoolbox/scripts/cubestor/check.sh
JuiceFS volume
  Name:           cubestor
  Storage:        s3
  Bucket:         http://<control-node-ip>:9000/cubestor
  Active clients: 3
  Used space:     8.6 TiB

Active client sessions
  SID  CLIENT HOST   REPORTED ADDRESSES  MOUNT PATH                            MOUNT TIME
  ---  ------------  ------------------  ------------------------------------  ------------------------------
  49   ed85d68ceee4  172.17.0.2          /data/cubelet/storage/cubestor/share  2026-12-02T05:15:36.66075283Z
  47   b556a2193863  172.17.0.3          /data/cubelet/storage/cubestor/share  2026-12-02T05:15:23.404114799Z
  48   714102171f00  172.17.0.2          /data/cubelet/storage/cubestor/share  2026-12-02T05:15:30.324340875Z
```

检查通过后，创建模板时指定 `--backend cubestor` 即可使用 Cubestor 后端：

```bash{7}
cubemastercli tpl create-from-image \
  --image cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/sandbox-code:latest \
  --writable-layer-size 1G \
  --expose-port 49999 \
  --expose-port 49983 \
  --probe 49999 \
  --backend cubestor
```

### 更换元数据/对象存储

#### 使用外部元数据引擎

> Cube 默认提供的 Redis 仅适用于快速体验；生产环境建议使用高可用 Redis 集群，或 JuiceFS 支持的 PostgreSQL / TiKV 等元数据引擎。

**控制节点和所有计算节点都要配置同一个 `CUBE_CUBESTOR_META_URL` 与 `CUBE_CUBESTOR_META_PASSWORD`**

```bash
CUBE_CUBESTOR_META_URL="mysql://user:@(10.0.0.20:3306)/cubestor"
CUBE_CUBESTOR_META_PASSWORD="<password>"
```

> 如需迁移已有元数据，请参考 JuiceFS 官方的[元数据备份与迁移文档](https://juicefs.com/docs/zh/community/backup_and_restore/)。

#### 使用外部对象存储

对象存储参数只在 `init.sh` 格式化卷时用到，因此只需要修改控制节点的配置文件即可，计算节点无需修改。

```bash
# 空卷
CUBE_CUBESTOR_META_URL="redis://<redis-host>:6381/0"
CUBE_CUBESTOR_META_PASSWORD="<redis-password>"

# 以腾讯云 COS 为例
CUBE_CUBESTOR_STORAGE="cos"
CUBE_CUBESTOR_BUCKET="https://<bucket>-<appid>.cos.<region>.myqcloud.com"
CUBE_CUBESTOR_ACCESS_KEY="<COS-SecretId>"
CUBE_CUBESTOR_SECRET_KEY="<COS-SecretKey>"
```

随后按[控制节点初始化](#控制节点初始化)与[计算节点初始化](#计算节点初始化)流程执行 `init.sh`（仅控制节点）与 `mount.sh`（所有节点）。

> 目前不支持将已有数据从对象存储 A 直接热切换到对象存储 B，建议在初始化集群时就确定目标对象存储。

## K8s 安装部署

请先参考 [Kubernetes Helm 安装](/zh/guide/kubernetes/install) 完成 Helm 安装与 Kubernetes 集群初始化。启用后 Chart 会额外部署专用的元数据 Redis（使用外部元数据引擎时跳过）、首次格式化 Job，以及每个计算节点上的 `cube-cubestor`（架构细节见 [Kubernetes 架构说明](/zh/guide/kubernetes/architecture)）。

### 安装与启用

```bash
cp deploy/kubernetes/chart/runtime-values.example.yaml runtime-values.yaml
```

默认不会启用 Cubestor，在 `runtime-values.yaml` 中开启：

```yaml
cubeCubestor:
  enabled: true
```

然后参考 [Helm 安装](/zh/guide/kubernetes/install#_5-helm-安装) 执行安装（国内镜像源额外追加 `-f deploy/kubernetes/chart/values-cn.yaml`，腾讯云 TKE 额外追加 `-f deploy/kubernetes/chart/values-tke.yaml`）：

```bash
helm upgrade --install cube ./deploy/kubernetes/chart \
  -n cube-system \
  --create-namespace \
  -f runtime-values.yaml \
  --wait \
  --timeout 90m
```

如果 Cube 已在集群中运行、之前未启用 Cubestor，现在需要升级开启（或关闭）Cubestor，须先排空所有计算节点上的存量沙箱，使用全量 `nodeRollout`（不加节点过滤条件），并临时设置 `lifecycleChangeAck: true`：

```yaml
cubeCubestor:
  enabled: true
  lifecycleChangeAck: true
```

第一次 `helm upgrade` 成功后，把 `lifecycleChangeAck` 改回 `false`（或删除该行）再执行一次相同的 `helm upgrade` 清除一次性确认，第二次升级不会重建 `cube-node`、`cube-cubestor` 或 Redis。

### 验证 Kubernetes 部署

1. 查看格式化 Job、元数据 Redis 以及逐节点 `cube-cubestor` / `cube-node` StatefulSet 与 Pod：

```bash
kubectl get job,statefulset,pod -n cube-system \
  -l 'app.kubernetes.io/component in (cube-cubestor-format,cube-cubestor-redis,cube-cubestor,cube-node)'
```

2. 确认 `cube-cubestor` Pod 与 `cube-node` Big Pod 均能看到 JuiceFS 共享挂载以及 `cubestord` 控制套接字：

```bash
# 检查 cube-cubestor Pod 中的共享层挂载与控制套接字
kubectl exec -n cube-system <cube-cubestor-pod> -c cubestord -- \
  sh -ec 'findmnt -T /data/cubelet/storage/cubestor/share && test -S /run/cubestor/cubestord.ctl'

# 检查 cube-node Big Pod 中 cubelet 的视角以及 cubestorcli 连通性
kubectl exec -n cube-system <cube-node-pod> -c cubelet -- \
  sh -ec 'findmnt -T /data/cubelet/storage/cubestor/share && cubestorcli -c /etc/cubestor/cubestor.conf devices'
```

两次 `findmnt` 均应显示 `fuse.juicefs`。随后通过 `cubemastercli` 创建模板时指定 `--backend cubestor` 即可使用：

```bash
kubectl exec -n cube-system deploy/cube-cubemastercli -- sh -lc '
  cubemastercli --address "$CUBEMASTERCLI_ADDRESS" --port "$CUBEMASTERCLI_PORT" \
    tpl create-from-image \
    --image cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/sandbox-code:latest \
    --writable-layer-size 1G \
    --expose-port 49999 \
    --expose-port 49983 \
    --probe 49999 \
    --backend cubestor
'
```

### 更换元数据引擎与对象存储（Kubernetes）

Chart 默认创建独立的 `cube-cubestor-redis` StatefulSet，并使用内置 MinIO 的 `cubestor` 桶。生产环境建议替换为外部高可用元数据引擎与对象存储（两者可独立替换）。

#### 使用外部对象存储

先创建对象存储凭据 Secret：

```bash
kubectl -n cube-system create secret generic cube-cubestor-object \
  --from-literal=access-key='<access-key>' \
  --from-literal=secret-key='<secret-key>'
```

在 `runtime-values.yaml` 中配置 `cubeCubestor.storage`：

```yaml
cubeCubestor:
  enabled: true
  storage:
    type: s3
    bucket: https://<bucket>-<appid>.cos.<region>.myqcloud.com/cubestor
    existingSecret: cube-cubestor-object
```

#### 使用外部元数据引擎

先创建元数据引擎密码 Secret：

```bash
kubectl -n cube-system create secret generic cube-cubestor-meta \
  --from-literal=meta-password='<meta-password>'
```

在 `runtime-values.yaml` 中配置 `cubeCubestor.metadata`（留空则部署内置 Redis；设置 `url` 后自动跳过内置 Redis StatefulSet）：

```yaml
cubeCubestor:
  enabled: true
  metadata:
    url: redis://redis.example.com:6379/0
    existingSecret: cube-cubestor-meta
    secretRevision: initial # 轮换 Secret 后更新此值，触发 cube-node-operator 滚动 cube-cubestor
```

> 若同时启用 `cubeJuiceFS` 与 `cubeCubestor`，两者的 `metadata.url`（或 Redis DB 编号）以及本地/共享目录均须保持独立，不可共用同一个 JuiceFS 卷。

### Kubernetes 常用 Helm 参数

| Helm Values 键 | 默认值 | 说明 |
| --- | --- | --- |
| `cubeCubestor.enabled` | `false` | 启用 Cubestor 跨机存储后端 |
| `cubeCubestor.lifecycleChangeAck` | `false` | 已有 release 开关 Cubestor 时，排空计算节点后的一次性确认 |
| `cubeCubestor.volumeName` | `cubestor` | Cubestor 专用 JuiceFS 卷名 |
| `cubeCubestor.localDir` | `/data/cubelet/storage/cubestor/local` | 本地 XFS 读写层目录（须位于 `hostPaths.dataCubelet` 下） |
| `cubeCubestor.shareDir` | `/data/cubelet/storage/cubestor/share` | 共享层 JuiceFS 挂载点（须位于 `hostPaths.dataCubelet` 下） |
| `cubeCubestor.cacheDir` / `cacheSizeMB` | `/data/cubelet/cubestor-jfs-cache` / `102400` | Cubestor 专用 JuiceFS 读缓存目录与上限（MiB） |
| `cubeCubestor.localQuota` / `localQuotaProjectID` | `"1024G"` / `4242` | `localDir` 的 XFS 目录配额（宿主机数据盘需以 `prjquota` 挂载；设为 `"0"` 关闭） |
| `cubeCubestor.frontend.type` / `port` | `nvme` / `4420`（`nbd` 为 `10809`） | 本地块前端类型与宿主机回环监听端口；若同时启用 `cubeS3lvol`，须设置不同端口 |
| `cubeCubestor.daemon.reclaimLowMB` / `reclaimHighMB` | `10240` / `102400` | 本地层剩余空间回收低/高水位（MiB） |
| `cubeCubestor.daemon.syncIops` / `syncBandwidth` | `""`（不限） | 模板/快照上传到共享层的 IOPS 与带宽限速（如 `"200M"`） |
| `images.cubestord` | `cube-sandbox-int.tencentcloudcr.com/cube-sandbox/cubestord` | `cubestord` 与 `cubestorcli` 镜像（`values-cn.yaml` 自动切到 CN 源） |

> 升级 `images.cubestord` 或调整 `cubeCubestor.*` 守护进程参数时，可通过 `nodeRollout` 按节点灰度滚动；Operator 会在替换 `cube-cubestor` 前自动等待该节点上 Cubestor 暂停快照上传完成。详见 [Kubernetes 升级说明](/zh/guide/kubernetes/upgrade)。

生产部署还需要注意：

- **文件描述符上限**。`cubestord` 与同 Pod 的 JuiceFS 客户端继承容器运行时的 `RLIMIT_NOFILE`，Chart 不能在 PodSpec 里单独提高它。高密度节点请把 containerd/kubelet 的默认 nofile 设为不少于 `524288`，否则大量沙箱同时打开 overlay 时会返回 `EMFILE`。
- **元数据密码**。修改 `cubeCubestor.metadata.password` 会立刻滚动专用 Redis。请在维护窗口操作，并先排空计算节点；否则正在把暂停快照上传到共享层的 `cube-cubestor` 会因旧密码被拒绝而卡住本次 `pause-resume`。
- **前端选择**。生产环境保持默认 `frontend.type: nvme`。`nvme-tcp` 能在 `cubestord` 重启后自动重连；`nbd` 没有这层恢复，进程退出后本机已挂载的块设备会断开。

### Kubernetes 常见排障

- **首次安装格式化 Job 失败**：凭据或对象存储地址填错时，格式化 Job 重试耗尽后失败，`cube-cubestor` Pod 会停在 `Init` 阶段等待 `wait-volume-format`。修正配置后删除失败的 Job 并重新执行 `helm upgrade`：
  ```bash
  kubectl -n cube-system delete job -l app.kubernetes.io/component=cube-cubestor-format
  ```
- **切勿删除 Chart 创建的元数据 Secret（`<release>-cubestor-meta`）**：Helm 升级会通过 `lookup` 保留既有 Redis 密码；误删后 Chart 会生成新随机密码导致新建 `cube-cubestor` Pod 认证失败。
- **`prepare-cubestor` 报内核模块或 XFS 校验失败**：确认计算节点宿主机内核具备 `nvme-tcp`（或 `nbd`）模块，且 `hostPaths.dataCubelet`（默认 `/data/cubelet`）为 XFS 文件系统。

## 配置说明

cubestor 的所有配置位于 `/usr/local/services/cubetoolbox/.one-click.env`，修改之后重启 cubestor 和 cubelet 服务即可生效

```bash
sudo systemctl restart cube-sandbox-cubestor cube-sandbox-cubelet
```

`CUBE_CUBESTOR_*` 配置参数众多，但大部分参数无需修改，只需关注以下几个关键配置

### 存储空间管理

| 变量 | 默认值 | 说明 |
|---|---|---|
| `CUBE_CUBESTOR_LOCAL_DIR` | `/data/cubelet/storage/cubestor/local` | 本地读写层目录 |
| `CUBE_CUBESTOR_SHARE_DIR` | `/data/cubelet/storage/cubestor/share` | 共享层 JuiceFS 挂载目录 |
| `CUBE_CUBESTOR_CACHE_DIR` | `/data/cubelet/cubestor-jfs-cache` | Cubestor 专用 JuiceFS 读缓存目录 |
| `CUBE_CUBESTOR_CACHE_SIZE_MB` | `102400`（100 GiB） | 读缓存大小上限 |

cubestor 的存储相关目录有三个

```bash
/data/cubelet/storage/cubestor/
├── local/                    # 本地可写层
│   └── tpl-xxx-rootfs/memory # 模板基线（rootfs/memory）
├── share/                    # 共享层 JuiceFS 挂载点
│   └── tpl-xxx-rootfs/memory # 卷镜像基线（rootfs/memory）

/data/cubelet/cubestor-jfs-cache/  # Cubestor 专用 JuiceFS 读缓存目录
│   └── chunk
```

- local 目录为本地读写层，作为远端存储的本地缓存
- share 目录挂载为 JuiceFS，对接远端存储，不实际存储数据
- cubestor-jfs-cache 目录为 juicefs 读缓存目录，默认限额 100 GiB

其中 **local 目录决定了沙箱运行时的性能**，沙箱运行时所有写入与热数据读取都发生在 local 目录。**建议将 local 目录放在大容量高性能的 XFS 数据盘上**。

> juicefs 读缓存目录大小默认的 100 GiB 是一个**上限而不是预留空间**，缓存按需增长。磁盘可用空间不足 100 GiB 时挂载不会失败，读缓存只会增长到实际可用的大小；

### local 磁盘回收策略

local 目录用于远程存储的本地缓存，随着 cube 沙箱的日常使用，local 目录会逐渐累积文件，需要定期回收以释放空间。

默认情况下，local 目录的配额为 1024G，当 local 目录的剩余空间低于 10G 时，开始回收，当剩余空间恢复到 100G 时，停止回收。

| 变量 | 默认值 | 说明 |
|---|---|---|
| `CUBE_CUBESTOR_LOCAL_QUOTA` | `1024G` | local 目录本地层硬上限（XFS 目录配额）|
| `CUBE_CUBESTOR_RECLAIM_LOW` | `10G` | **剩余空间**水位线下限，空闲空间降到此处开始级别 2 回收 |
| `CUBE_CUBESTOR_RECLAIM_HIGH` | `100G` | **剩余空间**水位线上限，空闲空间恢复到此处停止回收 |
| `CUBE_CUBESTOR_RECLAIM_INTERVAL` | `60` | 守护进程回收线程的巡检周期（秒，必须 `> 0`） |

**local 目录配额依赖 xfs 的能力**（`xfs_quota`），需要文件系统以 `prjquota` 挂载。可以通过如下方式检查目录是否带了 `prjquota` 挂载选项

```bash
findmnt -T /data/cubelet/storage/cubestor/local -o TARGET,SOURCE,FSTYPE,OPTIONS
```

如果没有看到 `prjquota` 挂载选项，则需要手动挂载：

先检查占用情况，并停掉相关进程

```bash
sudo fuser -vm /data/cubelet/storage/cubestor/local
```

先卸载，再重新挂载

```bash
sudo umount /data
sudo mount -t xfs -o prjquota /dev/sdb1 /data
```

> 如果回收启动后相关资源都在使用无法被回收到 `CUBE_CUBESTOR_RECLAIM_HIGH` 水位线则会停止本轮回收直到下一轮回收启动。

### 其他配置参数

| 变量 | 默认值 | 说明 |
|---|---|---|
| `CUBE_CUBESTOR_FRONTEND` | `nvme` | 本地读写层的前端类型，支持 `nvme` / `nbd` |
| `CUBE_CUBESTOR_NBDS_MAX` | `1000` | NBD 模式下的最大 `/dev/nbdN` 设备数量（首次加载 `nbd` 内核模块时生效） |
| `CUBE_CUBESTOR_SYNC_IOPS` / `CUBE_CUBESTOR_SYNC_BANDWIDTH` | 不限 | 限制模板快照上传时的 IOPS 与带宽（如 `200M`） |
| `CUBE_CUBESTOR_MAX_OPEN_FILES` | 不设置（沿用 `524288`） | `cubestord` 及其 JuiceFS 子进程的 fd soft limit，可设到内核上限 |
| `CUBE_CUBESTOR_COMMAND_TIMEOUT_MS` | `30000`（30秒） | Cubelet 调用 `cubestorcli` 的超时（元数据类命令）|
| `CUBE_CUBESTOR_SYNC_TIMEOUT_MS` | `300000`（5分钟） | 数据上传到共享层的超时时间 |

> cubestor 提供了两种前端模式：`nvme` 与 `nbd`，默认（推荐）使用 `nvme` 模式，因为 `nvme` 模式可以支持 cubestord 崩溃重启后自动重连，且无需配置数量上限。
>
> nbd 模式需要手动配置 `CUBE_CUBESTOR_NBDS_MAX` 最大 `/dev/nbdN` 设备数量。

## 节点变更

### 新增节点

1. 按正常流程安装并加入新的 Cube 计算节点；
2. 在新节点的 `.one-click.env` 中写入 `ONE_CLICK_ENABLE_CUBESTOR=1`
3. 如果修改了元数据/后端存储等配置，需要同步集群一致的 `CUBE_CUBESTOR_*` 参数；
4. 在新节点执行：

```bash
sudo /usr/local/services/cubetoolbox/scripts/cubestor/mount.sh
```

> 新增节点只需执行 `mount.sh`，**不要再次执行 `init.sh`**。

### 升级 Cubestor

执行 `./install.sh --mode=upgrade`（或计算节点 `./install-compute.sh --mode=upgrade`）时，若节点已启用 Cubestor，安装脚本会同步升级 `cubestorcli`、重新生成 `cubestor.conf`，并重启 `cube-sandbox-cubestor.service` 以切换到新版本 `cubestord` 容器镜像。

- **NVMe 模式（`nvme`，默认）**：支持安全在线升级。`cubestord` 重启期间 Linux `nvme-tcp` 内核驱动会自动重连已有块设备，运行中的沙箱无需驱逐。
- **NBD 模式（`nbd`）**：重启 `cubestord` 会断开当前活跃的 NBD 连接并中断运行中的沙箱，**升级前必须先按[节点相关操作](/zh/guide/node-operations)隔离节点并驱逐所有运行中的沙箱**。

### 停用 / 删除节点

先按[节点相关操作](/zh/guide/node-operations)隔离节点并清空该节点上的所有 Cubestor 沙箱，然后在待下线节点执行：

```bash
sudo /usr/local/services/cubetoolbox/scripts/cubestor/mount.sh unmount
```

该命令会关闭 Cubelet 的 Cubestor 开关、重启 Cubelet 并停止 `cube-sandbox-cubestor.service`，**不会删除本地或共享层中已有的数据**。确认节点清空后，再在控制节点执行 `cubeopscli node delete <node-id>`。


## 常见排障

### 服务无法启动

先查看 systemd 与容器/进程日志：

```bash
journalctl -u cube-sandbox-cubestor.service -n 200 --no-pager
tail -n 100 /data/log/cubestor/cubestord.log
docker logs cube-sandbox-cubestord
docker logs cube-sandbox-cubestor-jfs
docker logs cube-sandbox-cubestor-redis
```

常见原因：

- **`modprobe nvme-tcp` / `modprobe nbd` 失败**：宿主机内核缺少 `nvme-tcp` 或 `nbd` 模块。
- **`Cubestor requires JuiceFS writeback disabled`**：`CUBE_CUBESTOR_MOUNT_OPTS` 误开了 `--writeback`，需保持 `--writeback=false`。
- **JuiceFS 挂载失败**：检查 `/dev/fuse`、Docker 服务状态、以及各节点的 `CUBE_CUBESTOR_META_URL` / `CUBE_CUBESTOR_META_PASSWORD` / 对象存储凭证是否一致。
- **`... is not a JuiceFS mount`**：`CUBE_CUBESTOR_SHARE_DIR` 已存在但已被占用或挂载点被覆盖，先 `mount.sh unmount` 再重试。

### Cubelet 报 `cubestor storage is not configured`

确认 `.one-click.env` 中 `ONE_CLICK_ENABLE_CUBESTOR=1`，然后重新执行 `mount.sh` 或重启 Cubelet（`cubelet-start.sh` 每次启动都会依据 `.one-click.env` 同步 `[cow.cubestor]` 配置）：

```bash
sudo systemctl restart cube-sandbox-cubelet.service
```

### 挂载块设备报无可用 `/dev/nbdN`（NBD 模式）

使用 NBD 前端时，可检查当前占用情况与内核 `nbds_max` 上限：

```bash
cat /sys/module/nbd/parameters/nbds_max
cubestorcli --config /usr/local/services/cubetoolbox/Cubelet/config/cubestor.conf devices
```

如存在残留的僵死 NBD 绑定，可执行脚本清理空闲残留设备：

```bash
sudo /usr/local/services/cubetoolbox/scripts/systemd/cubestor-mount.sh cleanup-stale-nbd
```

若确属业务并发超出默认 1000 块设备上限，请在 `.one-click.env` 中调大 `CUBE_CUBESTOR_NBDS_MAX` 后重新加载 `nbd` 模块并重启服务。

### `remote_status` 长时间停在 `inprogress`

快照或暂停创建成功后，Cubelet 会在后台执行 `cubestorcli sync` 将本地增量合并进共享层，完成后 `remote_status` 才会变为 `ready`。可排查：
- 查看源节点 Cubelet 日志中 `cubestor publish` 相关报错；
- 检查共享层挂载状态（`findmnt /data/cubelet/storage/cubestor/share`）与对象存储带宽/连通性；
- 检查是否配置了过低的 `CUBE_CUBESTOR_SYNC_BANDWIDTH` / `CUBE_CUBESTOR_SYNC_IOPS` 限速。

### 模板/快照远端只有 2 MiB

本地 overlay 未发布：`cubestorcli sync` 未在提交或关闭时执行成功。检查 `remote_status` 与 Cubelet 日志中 `cubestor publish` 的结果，并核对共享层镜像文件大小是否与本地一致。

### 沙箱写入报 `EDQUOT` / `No space left on device`，但磁盘还有空间

本地层撞上了目录配额，不是磁盘写满。定位与处理：

```bash
# 看配额用量与上限（project ID 见下一行输出）
sudo xfs_quota -x -c 'report -p -h -b' "$(findmnt -rn -T /data/cubelet/storage/cubestor/local -o TARGET)"
sudo xfs_io -c stat /data/cubelet/storage/cubestor/local | grep projid
```

- 用量接近 hard limit：调大 `CUBE_CUBESTOR_LOCAL_QUOTA` 后重启 `cube-sandbox-cubestor.service`，或先执行 `cubestorcli reclaim --level 2` 腾出本地空间。
- 完全没看到 `Local quota` / project 号是 `0`：文件系统未以 `prjquota` 挂载，按 [local 磁盘回收策略](#local-磁盘回收策略) 改 `fstab` 后重挂。
- 想临时解除上限：设 `CUBE_CUBESTOR_LOCAL_QUOTA=0` 并重启服务（已有配额条目会保留但不再调整，需要彻底移除时用 `xfs_quota -x -c 'limit -p bhard=0 4242' "$(findmnt -rn -T /data/cubelet/storage/cubestor/local -o TARGET)"`）。
