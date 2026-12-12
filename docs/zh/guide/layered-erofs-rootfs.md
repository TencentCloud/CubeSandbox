# 模板 rootfs 分层 EROFS

模板可以按**分层 EROFS** 构建，而不是每个模板一份 ext4 镜像：镜像的每一层只转换一次、存储一次，每个节点只下载一次；基于同一个底座镜像的模板在传输和磁盘上都共享这部分数据。工作原理见[分层 EROFS 架构](../architecture/layered-erofs-rootfs.md)。本文介绍如何开启、节点要求、配置项、问题排查、升级回退和已知限制。

- **默认关闭。** 设置 `CUBE_ROOTFS_FORMAT=erofs` 之前，新模板仍按 ext4 构建。
- **仅支持 `x86_64`。** arm64 节点和 PVM guest 内核尚未验证，不运行 EROFS 模板。
- **只影响新构建。** 已有的 ext4 模板、副本和暂停中的沙箱不做转换，照常可用。

## 前提条件

### 控制面

| 条件 | 原因 | 如何确认 |
| --- | --- | --- |
| artifact 对象存储：`CUBE_ARTIFACT_STORE_BACKEND=s3` 且 `CUBE_S3_*`（endpoint、bucket、access key、secret key）完整，或 `CUBE_ARTIFACT_STORE_BACKEND=fs` | 层 blob 以对象形式存储，被多个模板共享 | 没有对象存储时，CubeMaster 日志输出 `CUBE_ROOTFS_FORMAT=erofs needs an artifact object store`，并继续构建 ext4 |
| 本版本的 CubeTemplateCenter，带 erofs-utils **1.9.4** 的 `mkfs.erofs` | 转换固定使用一个 erofs-utils 版本，同一层的转换结果才始终相同 | one-click 安装包和 TC 镜像已内置（`CubeTemplateCenter/bin/mkfs.erofs`）。TC 启动时日志输出 `layered EROFS builds available`，或 `layered EROFS builds are unavailable: <原因>` |
| 镜像源为 `native`（默认）或 `dockerless` | 需要按层读取镜像 | `docker` 镜像源会构建 ext4，日志输出 `cannot be read layer by layer; building ext4` |
| 模板的节点范围内至少有一个具备 erofs 能力的节点 | EROFS 模板只在具备能力的节点上运行 | 否则构建会被拒绝：`no node in scope reports cubelet-rootfs-formats=erofs` |

### 节点

只有当 Cubelet 上报能力 `cubelet-rootfs-formats=ext4,erofs` 时，节点才会运行 EROFS 模板。以下条件全部满足时才会上报；否则上报 `ext4`，照常运行 ext4 模板。

| 条件 | 说明 |
| --- | --- |
| 本版本的 Cubelet | 旧版本 Cubelet 不上报，视为只支持 ext4。 |
| `x86_64` | arm64 尚未验证。运维自行验证后，可设置 `CUBELET_EROFS_ALLOW_ARM64=true`。 |
| 已验证的 guest 内核 | guest 需要能以 DAX 方式挂载 EROFS。内置列表：`kernel-release-261012-1` 的 bare-metal `x86_64` 内核（OpenCloudOS `6.6.119-49.6`，vmlinux 为 `sha256:665d550c5eedb5652259156501032a82f8a7b2d52cfbbfc506cce5dda9f64bdf`），即 CubeSandbox v0.9.0 自带的内核。PVM guest 内核尚未验证，因此 `CUBE_PVM_ENABLE=1` 的节点只上报 `ext4`。见 [Guest 内核](#guest-内核)。 |
| 模板镜像目录所在文件系统支持 reflink | Cubelet 用 reflink 把共享的 blob 拼成每个模板的盘。该目录是 Cubelet 配置中的 `images.image_base_path`，默认为 `/usr/local/services/cubetoolbox/cubebox_os_image`，通常在系统盘上，而不在 `/data/cubelet` 上。XFS 需要 `reflink=1`（xfsprogs 5.1 起 `mkfs.xfs` 默认开启），可用 `xfs_info <挂载点>` 查看。one-click 安装脚本会提示该目录是否支持 reflink，但不会因此中断安装。 |
| 模板镜像目录的磁盘空间 | 共享的 blob 和拼接镜像都放在这里。拼接镜像与 blob 共享数据块，所以如果节点上已有底座，新增一个只多一层的模板，只多占这一层的空间。 |

## 开启方法

1. 先按[升级与回退](#升级与回退)中的顺序升级所有组件。开关关闭时，升级后的集群行为与上一个版本一致。
2. 确认节点已上报能力（见下一节）。
3. 在 CubeMaster 上打开开关：
   - **one-click**：在控制节点的 `.env` 中加入 `CUBE_ROOTFS_FORMAT=erofs`，重新执行 `./install.sh --mode=upgrade`；或者写入 `/usr/local/services/cubetoolbox/.one-click.env`，再执行 `systemctl restart cube-sandbox-cubemaster`。
   - **Helm**：`--set controlPlane.artifactStore.rootfsFormat=erofs`。
   - **其他部署方式**：在每个 CubeMaster 副本的环境变量中设置 `CUBE_ROOTFS_FORMAT=erofs`。
4. 构建一个模板。它在 `t_cube_rootfs_artifact` 中的记录 `rootfs_format = 'erofs'`，`ext4_sha256` 以 `erofs-layout-sha256:` 开头。

### 确认节点能力

- **WebUI**：打开节点详情的**组件版本**，具备能力的节点上 `cubelet-rootfs-formats` 为 `ext4,erofs`。集群版本矩阵不显示这一项，因为它是能力，而不是组件版本。
- **Cubelet 日志**：能力每次变化时，Cubelet 输出以下两条之一：
  - `layered EROFS templates are supported on this node, reporting cubelet-rootfs-formats=ext4,erofs`
  - `layered EROFS templates are not supported on this node, reporting cubelet-rootfs-formats=ext4: <原因>`，原因会指出是架构、guest 内核还是模板镜像目录的问题。

能力在注册和每次心跳时检查（reflink 检查最多每分钟一次），修复节点后不需要重启 Cubelet；只有 `CUBELET_EROFS_*` 配置每个 Cubelet 进程只读取一次。

## 配置项

除开关本身外，所有配置都是可选的。

| 变量 | 组件 | 默认值 | 含义 |
| --- | --- | --- | --- |
| `CUBE_ROOTFS_FORMAT` | CubeMaster | `ext4` | 设为 `erofs` 时，新模板按分层 EROFS 构建。其他值，或 artifact 存储不是对象存储时，构建 ext4。只影响修改之后提交的构建。 |
| `CUBE_MASTER_ROOTFS_BLOB_GC_GRACE` | CubeMaster | `24h` | 不再被任何模板使用的层 blob 在删除前等待的时间。这段时间内有构建需要它，就会把它取回。 |
| `CUBE_MASTER_ARTIFACT_DIRECT_DOWNLOAD_DISABLED` | CubeMaster **和** CubeTemplateCenter | `false` | 设为 `true` 时所有 artifact 都经 CubeMaster 下载。对 EROFS，TC 根据它决定层的下载是重定向到 S3（`307`）还是由 TC 流式返回，所以**两边必须设成相同的值**。one-click 两个组件读取同一个 env 文件；Helm 请放在 `global.env` 中。 |
| `CUBE_TEMPLATE_CENTER_MKFS_EROFS` | CubeTemplateCenter | 内置的 `mkfs.erofs`，否则用 `PATH` 中的 | `mkfs.erofs` 的路径。不是 erofs-utils 1.9.4 时，EROFS 构建不可用。 |
| `CUBE_TEMPLATE_CENTER_EROFS_LAYER_CONCURRENCY` | CubeTemplateCenter | `8` | 一次构建同时下载、转换、上传的层数。 |
| `CUBE_TEMPLATE_CENTER_EROFS_BLOB_CACHE_DIR` | CubeTemplateCenter | TC 工作目录下的 `erofs-blob-cache` | 跨构建保留的层 blob 本地缓存，复用的层不必再次获取。 |
| `CUBE_TEMPLATE_CENTER_EROFS_BLOB_CACHE_MAX_DISK_RATIO` | CubeTemplateCenter | `0.8` | 缓存所在磁盘的占用超过这个比例时，缓存开始释放空间。设为 `0` 关闭缓存。 |
| `CUBE_TEMPLATE_CENTER_EROFS_BLOB_LEASE` | CubeTemplateCenter | `6h` | 构建对复用的已存储层持有租约的时长（CubeMaster 上限 24h）。回报 BUILT 前会续期。 |
| `CUBE_TEMPLATE_CENTER_EROFS_DELETING_BLOB_POLL` | CubeTemplateCenter | `10s` | 构建遇到 blob GC 正在删除的层时，重新领取的间隔。 |
| `CUBE_TEMPLATE_CENTER_EROFS_DELETING_BLOB_WAIT` | CubeTemplateCenter | `10m` | 等待这类层的最长时间，超时后构建失败，稍后重新构建即可。 |
| `CUBELET_EROFS_EXTRA_KERNEL_DIGESTS` | Cubelet | 空 | 追加的已验证 guest 内核，逗号分隔的 `vmlinux` 摘要 `sha256:<64 位十六进制>`，追加到内置列表。格式不对的条目记录日志后忽略。启动时读取。 |
| `CUBELET_EROFS_ALLOW_ARM64` | Cubelet | `false` | 设为 `true` 时，arm64 节点可以上报 erofs（guest 内核仍须已验证）。启动时读取。 |
| `CUBELET_EROFS_PREPARE_STALL_TIMEOUT` | Cubelet | `15s` | 准备 EROFS rootfs 时允许连续多久没有进展。超过后 Cubelet 放弃并返回 `RootfsUnavailable`，由 CubeMaster 换节点。拿到 manifest、收到下载字节、解压和写盘都算进展，所以仍在接收数据的下载不受影响。Go duration 格式；`0` 表示关闭，只保留每个对象的重试次数上限。每个 Cubelet 进程只读取一次。默认值的取舍见表格下方的说明。 |

**`CUBELET_EROFS_PREPARE_STALL_TIMEOUT` 的默认值**是按创建沙箱的 30 秒预算设定的：节点准备不了 rootfs 时，要尽早放弃，让 CubeMaster 在预算内换到其他节点。分发、副本构建、后台恢复这类调用的预算更长，但使用同一个时间窗口，所以当 CubeTemplateCenter 或对象存储响应很慢时（例如首字节超过 15 秒），它们的准备也会提前失败。遇到这种情况可以调大这个值，代价是 create 遇到慢失败时换节点会变慢。

`CUBELET_EROFS_*` 必须配置在 Cubelet 进程自己的环境中：one-click 节点写在 `.one-click.env`（安装前写在 `.env`），Helm 写在 `cubeNode.env`，或者写在 Cubelet 服务的环境变量中。

## Guest 内核

EROFS 模板的沙箱启动时使用模板绑定的 guest 内核（见[组件多版本](./component-multiversion.md)），这个内核必须能以 DAX 方式挂载 EROFS。因此 Cubelet 按 `vmlinux` 的 sha256 检查内核：

- **能力上报**：当前生效的内核已验证，**或者**组件库存中有已验证的内核，节点就上报 erofs。
- **每个沙箱**：创建时，模板绑定的内核必须已验证。模板快照（构建模板、补齐副本）总是使用节点当前生效的内核，所以当前内核必须已验证。拒绝时返回 `RootfsUnavailable`，消息中写明内核，CubeMaster 会换下一个节点。

内核的摘要是 `sha256:` 加上 `vmlinux` 的 `sha256sum`；工具箱中的内核也可以在 `cube-kernel-scf/version.json` 的 `digest_sha256` 中查到。

**能力的含义是“能运行 EROFS 沙箱”，而不是“能构建 EROFS 模板”。** 把节点切换到不在列表中的 guest 内核后，只要组件库存里还保留旧的已验证内核，节点仍会上报 erofs，绑定旧内核的已有 EROFS 模板照常在该节点运行。但构建新的 EROFS 模板或补齐副本时使用的是新的当前内核，在这个节点上会失败，模板显示 `PartiallyReady`，直到新内核被验证。因此：

1. 先确认新内核在 guest 中能以 DAX 方式挂载 EROFS。
2. 把它的摘要加入所有节点的 `CUBELET_EROFS_EXTRA_KERNEL_DIGESTS`，并重启 Cubelet。
3. 再推送新内核。

## 问题排查

| 现象 | 可能原因 | 处理方法 |
| --- | --- | --- |
| 新模板仍是 ext4 | 不是每个 CubeMaster 副本都打开了开关，或 CubeMaster 没有重启；artifact 存储不是对象存储；使用了 `docker` 镜像源 | 查看 CubeMaster 日志中的 `CUBE_ROOTFS_FORMAT=erofs needs an artifact object store`，以及 TC 日志中的 `building ext4`。 |
| 创建模板失败：`no node in scope reports cubelet-rootfs-formats=erofs` | 模板的节点范围内没有具备能力的节点 | 见[确认节点能力](#确认节点能力)。 |
| 构建失败：`layered EROFS builds are unavailable` 或 `mkfs.erofs` 报错 | TC 没有 erofs-utils 1.9.4 | 使用本版本的 TC 镜像或安装包，或把 `CUBE_TEMPLATE_CENTER_MKFS_EROFS` 指向 erofs-utils 1.9.4。 |
| 构建失败：`layered EROFS cannot inject into this image safely` | 镜像的信任库或其他注入路径是指向这些路径之外的链接 | 见[已知限制](#已知限制)。 |
| 构建失败：`the blob GC is deleting rootfs blob ...; build the template again` | 某一层正在被删除，在 `CUBE_TEMPLATE_CENTER_EROFS_DELETING_BLOB_WAIT` 内没有删完 | 稍后重新构建。 |
| 模板在部分节点上一直是 `PartiallyReady`，Cubelet 日志有 `layered EROFS rootfs needs a guest kernel verified for EROFS with DAX` | 节点当前生效的内核未验证 | 见 [Guest 内核](#guest-内核)。 |
| 创建、恢复、疏散或重启失败，错误码 `130570`（`RootfsUnavailable`） | 尝试过的节点都没能准备好 rootfs（下载、磁盘空间、摘要校验、内核）。CubeMaster 返回这个错误前已经换过节点；CubeAPI 原样透传，没有专门映射。 | 在尝试过的节点上搜索 Cubelet 日志 `prepare EROFS rootfs`。确认节点能连通 CubeMaster，CubeMaster 和 TC 能连通对象存储，以及模板镜像目录的剩余空间。 |
| 恢复失败，返回 `PreConditionFailed`，Cubelet 日志有 `snapshot rootfs check failed` | 节点上的拼接镜像与快照记录的 manifest 摘要不一致 | 内存快照只能在相同的 rootfs 上恢复，换节点也无法解决。正常运行时不应出现；请收集 Cubelet 日志和 artifact ID。 |
| S3 可达但下载慢，或者都经过 CubeMaster | 直连下载被关闭，或节点无法使用预签名地址而退回代理 | 检查 CubeMaster 和 TC 上的 `CUBE_MASTER_ARTIFACT_DIRECT_DOWNLOAD_DISABLED`。 |

日志关键字：

| 组件 | 关键字 |
| --- | --- |
| CubeMaster | `CUBE_ROOTFS_FORMAT=erofs`、`cubelet-rootfs-formats`、`erofs rootfs artifact`、`rootfs blob gc` |
| CubeTemplateCenter | `layered EROFS builds`、`layered EROFS cannot inject`、`building ext4` |
| Cubelet | `layered EROFS templates are`、`prepare EROFS rootfs`、`EROFS blob reclaim`、`snapshot rootfs check failed`、`guest kernel verified for EROFS` |

## 升级与回退

### 升级顺序

| 步骤 | 组件 | 原因 |
| --- | --- | --- |
| 1 | 数据库 | 新表和新列。迁移只做新增，在第一个升级后的 CubeTemplateCenter 或 CubeMaster 启动时自动执行（除非设置了 `CUBE_AUTO_MIGRATION=false`）；上一个版本的组件在迁移后的表结构上照常工作。 |
| 2 | 所有节点的 Cubelet | 在出现任何 EROFS 模板之前，节点要先能准备 EROFS 镜像并上报能力。 |
| 3 | CubeTemplateCenter | 旧版本 TC 即使被要求构建 erofs，也只会构建 ext4，CubeMaster 随后按 ext4 登记。 |
| 4 | CubeMaster | |
| 5 | `CUBE_ROOTFS_FORMAT=erofs` | 最后打开，并且在节点已上报能力之后。 |

one-click 升级会在开关关闭的状态下一次替换所有组件，效果相同。

开关关闭时，新旧版本混跑的行为与上一个版本一致。CubeMaster 可以滚动升级：旧副本写入的暂停记录没有钉住 rootfs artifact，升级后的副本会在一轮 GC 内（最多 10 分钟）补上。

### 出现 EROFS 模板之后

- **不要把 Cubelet**（以及 CubeTemplateCenter、CubeMaster）**降级**到不支持分层 EROFS 的版本。旧版本 Cubelet 无法准备和启动 EROFS 模板，也不会核对快照的 manifest 摘要。
- **关闭开关**（`CUBE_ROOTFS_FORMAT=ext4`）只影响之后提交的构建。已有的 EROFS 模板照常运行，也会继续分发到具备能力的节点。one-click 请显式设置 `CUBE_ROOTFS_FORMAT=ext4`：只从 `.env` 中删掉这一行，升级时会保留原来的值。
- **redo 沿用模板提交时的格式。** 关闭开关后，对 EROFS 模板执行 redo 仍会构建 EROFS。要把模板改回 ext4，请在开关关闭时重新创建模板。

### 开关关闭时也生效的变化

以下变化随升级生效，与是否使用分层 EROFS 无关：

- 暂停记录会钉住 rootfs artifact，模板被重建或删除后，暂停的沙箱仍能恢复。因此 artifact 可能保留得更久。
- 节点无法准备 rootfs 时（例如 ext4 下载失败），创建、恢复、疏散和跨节点重启会换到其他节点，而不是直接失败（所有尝试都失败后返回 `130570`）。
- 超过一次请求时长的恢复会在后台继续完成，见[客户端可见的变化](#客户端可见的变化)。

## 已知限制

- **注入路径是指向外部的链接的镜像。** 构建时会向镜像注入 `envd` 和出口 CA 证书。如果信任库（例如 `/etc/ssl/certs` 或 `/etc/pki`）或其他注入路径是指向这些路径之外的符号链接（Nix 系镜像和部分 openSUSE 镜像就是这样），EROFS 构建会失败，报错 `layered EROFS cannot inject into this image safely`。请修改镜像，让这些路径成为普通文件和目录，或者只在这些路径内部链接。
- **`dockerless` 镜像源每次构建都会完整拷贝镜像。** 即使所有层都已存储，也会执行一次完整的 `skopeo copy`，只是跳过转换。建议使用默认的 `native` 镜像源。
- **TC 在构建过程中崩溃时，已上传的对象没有登记。** blob GC 只知道已登记的对象，这些对象会留在存储中。ext4 构建也有同样的问题。
- **跨节点恢复被拒绝时，元数据留在节点上。** 目标节点在内核检查时拒绝基于 S3 的跨节点恢复后，已导入的沙箱元数据会留在该节点上，与其他早期恢复失败的情况相同。
- **EROFS 模板不支持模板迁移**，会报错 `the rootfs format of this template's artifact does not support migration`。
- **arm64 和 PVM 尚未验证。** 这些节点只上报 `ext4`，除非运维在验证 guest 内核后主动开启（`CUBELET_EROFS_ALLOW_ARM64`、`CUBELET_EROFS_EXTRA_KERNEL_DIGESTS`）。
- **能力的含义是“能运行”，不是“能构建”。** 见 [Guest 内核](#guest-内核)。

## 客户端可见的变化

- **长时间的恢复。** CubeAPI 收到恢复请求约 110 秒后不再等待，恢复在服务端继续进行：`connect` 返回 `503` 和 `Retry-After: 2`，已废弃的 `POST /sandboxes/<id>/resume` 返回 `202` 和 `"state": "resuming"`。CubeSandbox 的 Go、Python 和 Node SDK 会自动重试。详细说明和如何判断成功见[沙箱生命周期](./lifecycle.md)；E2B SDK 的行为见 [E2B 兼容性](./e2b-compatibility.md)。
- **`130570`（`RootfsUnavailable`）**：没有任何节点能准备 rootfs 时，客户端可能收到这个错误码；CubeAPI 没有为它映射专门的 HTTP 状态码。
- 除此之外，沙箱内容、SDK 和 API 都不变。
