# Cubestor 服务配置

Cubestor 是一个专为沙箱设计的跨机存储后端服务，通过分层的设计兼顾运行时性能与存储容量，它把读写拆成两层：

- **本地读写层（`local`）**：位于宿主机本地数据盘，承接沙箱运行时的所有写入和热数据读取，保证接近本地盘的 I/O 性能。
- **共享基线层（`share`）**：通过 JuiceFS 实现模板/快照的跨节点共享，对接远端共享存储；
  > Cubestor 支持各种类型的存储后端，包括文件系统/对象存储/块存储等等，可以通过 **C ABI `.so` 插件**或 **gRPC** 对接其他文件系统以及非文件系统的共享存储。

**请注意**，如需使用 Cubestor 请在安装完成后详细阅读[配置说明](#配置说明)了解相关概念，以便针对系统存储情况进行配置。

> - 性能基准见 [Cubestor 多节点性能基准测试报告](https://cubesandbox.com/zh/blog/posts/2026-12-04-cubesandbox-cubestor-perf-benchmark)。
> - Cubestor 跨机存储架构设计见 [Cubestor 跨机存储架构](../../architecture/cubestor-storage.md)。

## 前置条件

- 内核要求：
  - 依赖 `nvme-tcp`、`nbd` 或 `ublk_drv` 内核模块（取决于所选前端模式）；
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

全新安装默认已开启 Cubestor，安装完成后即可直接进行[节点检查与验证](#节点检查与验证)并使用 `--backend cubestor`（如需关闭，在安装前于 `.env` 设置 `ONE_CLICK_ENABLE_CUBESTOR=0`）。

从 v0.8 升级默认保持关闭；如需开启，先在控制节点、再在每台计算节点执行：

```bash
sudo /usr/local/services/cubetoolbox/scripts/cubestor/enable.sh
```

> 全新安装和 `enable.sh` 均会自动完成初始化与挂载；仅在需要手工分步操作或切换外部元数据/对象存储时参考下方步骤（先控制节点，再计算节点）。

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

> Cubestor 使用的 JuiceFS 客户端与独立的 JuiceFS 存储后端是两个独立客户端。如果两者的元数据和数据需要相互独立，请勿将 `CUBE_CUBESTOR_META_URL` 与 `CUBE_JFS_META_URL` 配置为相同的元数据 URL；应分别使用不同的元数据库（或 Redis DB 编号）以及对象存储桶或前缀。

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

请按 [Kubernetes Helm 安装](../kubernetes/install.md) 准备集群与 `runtime-values.yaml`。

### 默认配置与开关

新部署默认已开启 Cubestor，会自动创建专用元数据 Redis、格式化 Job 和各计算节点上的 `cube-cubestor`。如需关闭，在 `runtime-values.yaml` 中设置：

```yaml
cubeCubestor:
  enabled: false
```

> 若从原本关闭 Cubestor 的旧集群升级，保持关闭请显式设置 `cubeCubestor.enabled: false`；如需开启，见[Kubernetes 升级 · 修改独立存储开关或配置](../kubernetes/upgrade.md#修改独立存储开关或配置)。

### 验证部署

1. 确认格式化 Job、元数据 Redis 以及逐节点 `cube-cubestor` / `cube-node` 均已就绪：

```bash
kubectl get job,statefulset,pod -n cube-system \
  -l 'app.kubernetes.io/component in (cube-cubestor-format,cube-cubestor-redis,cube-cubestor,cube-node)'
```

2. 确认共享层已挂载且 `cubelet` 能连通 `cubestord`：

```bash
kubectl exec -n cube-system <cube-node-pod> -c cubelet -- \
  sh -ec 'findmnt -T /data/cubelet/storage/cubestor/share && cubestorcli -c /etc/cubestor/cubestor.conf devices'
```

`findmnt` 应显示 `fuse.juicefs`。随后通过 `cubemastercli` 创建模板时指定 `--backend cubestor` 即可使用：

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

默认使用内置的专用 Redis（`cube-cubestor-redis`）与内置 MinIO 的 `cubestor` 桶，适合体验。生产环境建议替换为外部高可用服务（两者可独立替换）。

#### 使用外部对象存储

```bash
kubectl -n cube-system create secret generic cube-cubestor-object \
  --from-literal=access-key='<access-key>' \
  --from-literal=secret-key='<secret-key>'
```

```yaml
cubeCubestor:
  enabled: true
  storage:
    type: s3
    bucket: https://<bucket>-<appid>.cos.<region>.myqcloud.com/cubestor
    existingSecret: cube-cubestor-object
```

#### 使用外部元数据引擎

```bash
kubectl -n cube-system create secret generic cube-cubestor-meta \
  --from-literal=meta-password='<meta-password>'
```

```yaml
cubeCubestor:
  enabled: true
  metadata:
    url: redis://redis.example.com:6379/0 # 设置 url 后自动跳过内置 Redis
    existingSecret: cube-cubestor-meta
    secretRevision: initial               # 轮换 Secret 后更新此值以滚动 cube-cubestor
```

> Cubestor 使用的 JuiceFS 客户端与独立的 `cubeJuiceFS` 客户端是两个独立客户端。如果两者的元数据和数据需要相互独立，请勿配置相同的 `metadata.url`；应分别使用不同的元数据库（或 Redis DB 编号）、对象存储桶或前缀以及宿主机目录，不可共用同一个 JuiceFS 卷。

### 生产注意事项与排障

- **本地盘配额**：默认 `cubeCubestor.localQuota: "1024G"`，要求宿主机 `/data/cubelet` 所在 XFS 文件系统以 `prjquota` 挂载（未挂载时自动跳过配额并打印告警，不影响启动；设为 `"0"` 可显式关闭）。
- **文件描述符上限**：`cubestord` 与同 Pod 的 JuiceFS 客户端继承容器运行时的 `RLIMIT_NOFILE`。高密度节点请将 containerd / kubelet 默认 nofile 设为不少于 `524288`，避免打开大量 overlay 时报 `EMFILE`。
- **前端与端口**：生产保持默认 `cubeCubestor.frontend.type: nvme`，或选用 `ublk`（基于 Linux `ublk_drv` + `io_uring` 与 `USER_RECOVERY`；注意 `ublk` 模式下 `cubestord` 需要 `privileged`/`SYS_ADMIN` 与宿主机 `/dev` 挂载）；`nbd` 不会在重启后自动重连。
- **内存设备空闲缓存 TTL**：默认 `cubeCubestor.daemon.memoryDeviceIdleTTL: 60`（秒，`0` 等价于 `60`），控制无沙箱引用后 Cubelet 保留 Cubestor 内存块设备及只读 fd 的时长；同一热点快照存在超过 60 秒的间歇性重复恢复且节点资源充裕时，可适当调大以提高页缓存复用概率、减少重复挂载与冷读（详见下文[其他配置参数](#其他配置参数)）。
- **修改内置 Redis 密码**：变更 `cubeCubestor.metadata.password` 会立即滚动专用 Redis，请在维护窗口排空计算节点后操作。
- **首次格式化 Job 失败**：凭据或桶地址填错时，修正配置后删除失败的 Job 再重新执行 `helm upgrade`：
  ```bash
  kubectl -n cube-system delete job -l app.kubernetes.io/component=cube-cubestor-format
  ```
- **`prepare-cubestor` 预检失败**：确认计算节点具备 `nvme-tcp`（或 `nbd` / `ublk_drv`）内核模块，且 `hostPaths.dataCubelet`（默认 `/data/cubelet`）为 XFS 文件系统。

更多可选调优项（回收水位、同步限速、日志目录等）见 Chart `values.yaml` 中的 `cubeCubestor` 注释。

## 配置说明

以下概念（目录分工、回收水位、限速与前端选择）同时适用于 one-click 与 Kubernetes 部署：

- **one-click 部署**：在 `/usr/local/services/cubetoolbox/.one-click.env` 中修改 `CUBE_CUBESTOR_*`，执行 `sudo systemctl restart cube-sandbox-cubestor cube-sandbox-cubelet` 生效。
- **Kubernetes 部署**：在 Helm `runtime-values.yaml` 的 `cubeCubestor.*` 下配置对应字段，执行 `helm upgrade` 滚动生效。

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

默认情况下，local 目录的配额为 1024G，回收水位默认留空，使用 Cubestor 内置的按本地文件系统容量计算的默认水位（`low` 为本地文件系统容量的 10%，最低 1 GiB，小于 4 GiB 时上限为 25%；`high = 2 * low`）。仅配置其中一个水位时，Cubestor 会自动推导另一个水位；启用级别 2 回收时，必须满足 `0 < low < high < 本地文件系统容量`，否则服务启动失败。

其中“本地文件系统容量”取自 `statvfs(local-dir)`：仅当底层 XFS 以 `prjquota` 挂载且 `CUBE_CUBESTOR_LOCAL_QUOTA` 小于底层文件系统容量时，才按该目录配额计算；未启用 `prjquota` 或配额大于磁盘容量时，仍按底层文件系统实际容量计算。

| 变量 | 默认值 | 说明 |
|---|---|---|
| `CUBE_CUBESTOR_LOCAL_QUOTA` | `1024G` | local 目录本地层硬上限（XFS 目录配额）|
| `CUBE_CUBESTOR_RECLAIM_LOW` | 未设置（默认本地文件系统容量的 `10%`，最低 1 GiB） | **剩余空间**水位线下限，空闲空间降到此处开始级别 2 回收 |
| `CUBE_CUBESTOR_RECLAIM_HIGH` | 未设置（按 `low` 与容量自动推导，通常为 `2 * low`） | **剩余空间**水位线上限，空闲空间恢复到此处停止回收 |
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
| `CUBE_CUBESTOR_FRONTEND` | `nvme` | 本地读写层的前端类型，支持 `nvme` / `nbd` / `ublk` |
| `CUBE_CUBESTOR_NBDS_MAX` | `1000` | NBD 模式下的最大 `/dev/nbdN` 设备数量（首次加载 `nbd` 内核模块时生效） |
| `CUBE_CUBESTOR_UBLK_PORT` | `10810` | `ublk` 模式下的本地回环控制端口 |
| `CUBE_CUBESTOR_UBLKS_MAX` | `10240` | `ublk` 模式下的最大 `/dev/ublkbN` 设备数量（首次加载 `ublk_drv` 内核模块时生效） |
| `CUBE_CUBESTOR_SYNC_IOPS` / `CUBE_CUBESTOR_SYNC_BANDWIDTH` | 不限 | 限制模板快照上传时的 IOPS 与带宽（如 `200M`） |
| `CUBE_CUBESTOR_MAX_OPEN_FILES` | 不设置（沿用 `524288`） | `cubestord` 及其 JuiceFS 子进程的 fd soft limit，可设到内核上限 |
| `CUBE_CUBESTOR_COMMAND_TIMEOUT_MS` | `30000`（30秒） | Cubelet 调用 `cubestorcli` 的超时（元数据类命令）|
| `CUBE_CUBESTOR_SYNC_TIMEOUT_MS` | `300000`（5分钟） | 数据上传到共享层的超时时间 |
| `CUBE_CUBESTOR_MEMORY_DEVICE_IDLE_TTL` | `60`（60秒） | 内存快照设备在无沙箱引用后的空闲保留时间（秒，`0` 表示使用默认值 `60`） |

> 关于 `CUBE_CUBESTOR_MEMORY_DEVICE_IDLE_TTL`（Kubernetes 对应 `cubeCubestor.daemon.memoryDeviceIdleTTL`）：
>
> - **作用**：基于 Cubestor 的内存快照在恢复/回滚时以块设备形式挂载。最后一个沙箱释放后，Cubelet 不会立即关闭设备，而是持有一个只读 fd（pin fd），避免因关闭最后一个句柄而立即丢弃设备页缓存；在超过该空闲时长仍无新沙箱复用时，才关闭 fd 并执行 `detach`，以便 `cubestord` 回收其本地文件。
> - **何时适合调大**：如果同一热点模板/快照的恢复或回滚间隔经常超过 60 秒（例如几分钟触发一次的批任务或 Agent 会话），可在节点资源充足时适当调大（如 `300`～`1800`），以提高仍驻留内存的页缓存复用概率，减少重复 `attach` 和冷读（注：宿主机存在内存压力时，内核仍可能回收缓存页）。较长的 TTL 会延后本地文件回收，并让空闲设备更久地占用文件描述符和设备槽位；若节点模板种类多、本地盘空间紧张或 NBD 设备余量有限，建议保持默认或适当调小，调整时同步观察恢复延迟、本地磁盘余量、打开的 fd 数量与可用设备数。

> cubestor 提供了三种前端模式：`nvme`、`nbd` 与 `ublk`。
>
> - `nvme` 模式（默认），支持 `cubestord` 崩溃重启后自动重连；
> - `ublk` 模式，支持 `cubestord` 崩溃重启后自动重连，要求内核版本 >= 6.6 且加载 ublk 模块和 io_uring 模块，性能最好。
> - `nbd` 模式，需要配置节点上限，不支持崩溃重启后自动重连。

## 节点变更

### 新增节点

新安装的计算节点默认会自动开启并挂载 Cubestor。在运行 `install-compute.sh` 前，将控制节点 `.one-click.env` 中的 `CUBE_CUBESTOR_META_PASSWORD`（以及集群使用的外部 `CUBE_CUBESTOR_*` 配置）写入新节点的 `.env` 即可。

若该节点安装时关闭了 Cubestor，执行一次开启脚本即可（**不要再次执行 `init.sh`**）：

```bash
sudo /usr/local/services/cubetoolbox/scripts/cubestor/enable.sh
```

### 升级 Cubestor

执行 `./install.sh --mode=upgrade`（或计算节点 `./install-compute.sh --mode=upgrade`）时，若节点已启用 Cubestor，安装脚本会同步升级 `cubestorcli`、重新生成 `cubestor.conf`，并重启 `cube-sandbox-cubestor.service` 以切换到新版本 `cubestord` 容器镜像。

- **NVMe 模式（`nvme`，默认）**：支持安全在线升级。`cubestord` 重启期间 Linux `nvme-tcp` 内核驱动会自动重连已有块设备，运行中的沙箱无需驱逐。
- **ublk 模式（`ublk`）**：支持基于 `USER_RECOVERY` 的在线恢复。`cubestord` 重启期间活跃的 `/dev/ublkbN` 设备进入静默等待，新进程接管后自动恢复 I/O。
- **NBD 模式（`nbd`）**：重启 `cubestord` 会断开当前活跃的 NBD 连接并中断运行中的沙箱，**升级前必须先按[节点相关操作](../node-operations.md)隔离节点并驱逐所有运行中的沙箱**。

### 停用 / 删除节点

先按[节点相关操作](../node-operations.md)隔离节点并清空该节点上的所有 Cubestor 沙箱，然后在待下线节点执行：

```bash
sudo /usr/local/services/cubetoolbox/scripts/cubestor/mount.sh unmount
```

该命令会关闭 Cubelet 的 Cubestor 开关、重启 Cubelet 并停止 `cube-sandbox-cubestor.service`，**不会删除本地或共享层中已有的数据**。确认节点清空后，再在控制节点执行 `cubeopscli node delete <node-id>`。

### 节点故障与驱逐

计算节点失联时，基于 Cubestor 且配置了自动重启的沙箱支持通过控制面驱逐到其他健康节点冷启动重建，详见[节点宕机处置](../node-operations.md#节点宕机处置)。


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

- **`modprobe nvme-tcp` / `modprobe nbd` / `modprobe ublk_drv` 失败**：宿主机内核缺少所选前端所需的内核模块。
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
