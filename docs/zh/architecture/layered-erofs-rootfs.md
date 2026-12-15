---
aside: false
---

# 模板 rootfs 分层 EROFS

本文说明模板以**分层 EROFS** 而不是单个 ext4 镜像构建时，CubeSandbox 如何存储、分发和准备模板的只读根文件系统。开启和运维方法见[运维指南](../guide/layered-erofs-rootfs.md)。

分层 EROFS 需要手动开启（`CUBE_ROOTFS_FORMAT=erofs`），目前**仅支持 `x86_64` 节点**。不打开开关时，所有模板仍按 ext4 构建，行为与之前完全相同。

## 概述

使用 ext4 时，CubeTemplateCenter（TC）把每个模板镜像做成一个满分配的 ext4 文件，运行这个模板的每个节点都要下载并保存一整份。基于同一个底座镜像构建的两个模板，无论传输还是磁盘占用都无法共享。

使用分层 EROFS 时：

- **镜像的每一层转换成一个 EROFS blob**：由 TC 用固定版本的 `mkfs.erofs` 转换，zstd 压缩后存入 artifact 对象存储。被多个模板使用的层只转换、存储、下载一次。
- **节点只下载本地缺少的 blob**，再用 reflink 把它们拼成模板的只读盘。多个模板共用的 blob 在节点上只占一份空间。
- **虚拟机以 EROFS + DAX 挂载拼接后的盘**，走的仍是 ext4 使用的只读 pmem 路径。Guest、CubeShim 和 agent 都不变。

不变的部分：每个沙箱的可写层、内存快照、暂停包格式、沙箱内看到的文件，以及 SDK 和 API。

## 改动范围：只读层

```mermaid
flowchart LR
  subgraph Host["节点"]
    direction TB
    os["模板镜像目录<br/>层 blob + 每个模板一个拼接镜像<br/>（变化：跨模板共享）"]
    pool["/data 存储池<br/>每个沙箱的可写盘、内存、暂停包<br/>（不变）"]
  end
  subgraph Guest["沙箱"]
    direction TB
    lower["只读下层"]
    upper["可写上层"]
    root["沙箱看到的 /<br/>（overlayfs）"]
    lower --> root
    upper --> root
  end
  os -->|"只读 pmem，DAX"| lower
  pool -->|"可写盘"| upper
```

| 部分 | 使用分层 EROFS 后 |
| --- | --- |
| 模板 rootfs（只读层） | 分层 EROFS，镜像层跨模板共享 |
| 沙箱可写层 | 不变，每个沙箱一份 |
| 内存快照和暂停包 | 格式不变；额外记录 rootfs manifest 摘要 |
| 沙箱内看到的文件（内容、权限、属主、时间、链接、扩展属性） | 不变 |

## 核心概念

| 概念 | 说明 |
| --- | --- |
| 层 blob | 一个镜像层转换成的 EROFS 镜像。按转换器标识、层 diffID 和 blob 的 sha256 命名，被所有用到这一层的模板共享。 |
| meta | 每个模板一份。所有层合并后的目录树，通过设备号和偏移指向各个层 blob。 |
| 注入层 | 每个模板一份。存放 TC 给每个模板加入的内容：`envd`、启动文件和出口 CA 证书，路径与 ext4 构建写入的完全一致。 |
| rootfs manifest | 按顺序列出模板由哪些 blob 组成，以及每个 blob 的 sha256、大小和压缩后大小。manifest 自身的摘要在各处标识这份 rootfs：artifact 记录、节点上拼接镜像的记录、每一份快照 catalog。 |
| 拼接镜像 | 节点用 meta、各层和注入层拼成的文件，作为一块只读盘挂给虚拟机。文件名沿用 `<artifact id>.ext4`，旁边的记录文件标明它是 EROFS。 |
| 转换器标识 | 由 erofs-utils 版本、`mkfs.erofs` 的全部参数和 TC 自身处理逻辑的版本号算出。任何一项变化都会让所有层得到新的对象名，不同转换器的产物不会混用。 |
| 布局摘要 | `erofs-layout-sha256:<hex>`，只由 manifest 算出（各段的角色、偏移、大小和 sha256）。它在 artifact 记录里占用原来 ext4 sha256 的位置，但不是拼接文件的 sha256。 |

### 拼接镜像的布局

```mermaid
flowchart LR
  meta["meta"] --> l1["层 1"] --> l2["层 2"] --> dots["……"] --> ln["层 N"] --> inj["注入层"] --> pad["补齐到 2 MiB"]
```

- 每一段都从 4 KiB 边界开始，与 meta 中记录的偏移一致。
- 每一段都是对节点上对应 blob 文件的 reflink：拼接镜像与 blob 共享数据块，不复制数据。所以模板镜像目录必须在支持 reflink 的文件系统上（例如 `reflink=1` 的 XFS）。
- 拼接镜像的字节完全由 manifest 决定。在一个节点上打的内存快照能在另一个节点恢复，正是因为两个节点拼出的镜像逐字节相同。

## 组件分工

```mermaid
flowchart LR
  Reg[(镜像仓库)] -->|"尚未存储的层"| TC[CubeTemplateCenter]
  TC -->|"上传 blob"| OS[(artifact 对象存储<br/>S3 或 fs)]
  TC <-->|"构建请求 /<br/>BUILT 与 manifest"| M[CubeMaster]
  M <--> DB[(MySQL / PostgreSQL)]
  M -->|"创建、分发、<br/>恢复"| CL[Cubelet]
  CL -->|"manifest 和对象"| M
  M -->|"转发"| TC
  OS -. "可选的直连下载（307）" .-> CL
  CL -->|"拼接镜像，只读 pmem"| VM[MicroVM]
```

| 组件 | 职责 |
| --- | --- |
| CubeTemplateCenter | 确定一次构建实际产出的格式；按层读取镜像，转换并上传尚未存储的层；生成 meta 和注入层；回报 manifest。提供 manifest 和对象的下载接口。按 CubeMaster 的要求删除对象。 |
| CubeMaster | 管理格式开关；登记 blob 以及每个 artifact 由哪些 blob 组成；不把 EROFS 模板放到没有该能力的节点；把下载请求转发给 TC；回收不再使用的 blob。 |
| Cubelet | 上报本节点能否运行 EROFS 模板；按需准备拼接镜像；使用镜像前核对 manifest 摘要；删除本地不再使用的 blob。 |
| 对象存储 | 层 blob、meta、注入层唯一的持久副本（`erofs/layers/...`、`erofs/artifacts/...`）。 |
| 数据库 | blob 记录、artifact 的组成关系、每条暂停记录钉住的 rootfs artifact。 |

## 模板构建

```mermaid
sequenceDiagram
  participant M as CubeMaster
  participant TC as CubeTemplateCenter
  participant R as 镜像仓库
  participant S as 对象存储
  M->>TC: 构建请求（rootfs 格式）
  TC->>TC: 确定实际格式，计算指纹
  TC->>R: 读取层列表
  TC->>M: 对已存储的层领取租约
  M-->>TC: 可用 / 缺少 / 正在删除
  loop 每个缺少的层（并行）
    TC->>R: 下载，校验 diffID
    TC->>TC: 转换为 EROFS，压缩
    TC->>S: 不存在时上传
  end
  TC->>S: 上传 meta 和注入层
  TC->>M: BUILT（格式、manifest、复用的层）
  M->>M: 一个事务内登记 artifact、blob、组成关系
```

- **构建的格式在提交时确定。** 只有 `CUBE_ROOTFS_FORMAT=erofs` 且配置了 artifact 对象存储（`CUBE_ARTIFACT_STORE_BACKEND=fs`，或 `s3` 且 `CUBE_S3_*` 完整）时，CubeMaster 才要求构建 erofs。TC 再检查镜像源：`docker` 镜像源无法按层读取镜像，因此改为构建 ext4 并说明原因。复用指纹按实际构建的格式计算，EROFS 指纹下不会挂着一份 ext4 artifact。ext4 构建的指纹不变。
- **已存储的层直接复用，不重新构建。** TC 对 CubeMaster 已有的层领取租约（默认 6 小时，回报 BUILT 前续期），保证构建期间 blob GC 不会删除它们。上传使用条件写入：同一个对象名永远对应相同的字节。
- **遇到 blob GC 正在删除的层时等待**，绝不重新上传：重新上传会落在 GC 即将删除的 key 上。TC 每 10 秒重新领取一次，最多等 10 分钟，之后构建失败并提示稍后重试。
- **CubeMaster 在一个事务内登记完所有内容后，模板才可用。** EROFS 构建失败不会退回 ext4；已经上传的对象交给 blob GC 处理。
- **转换结果是确定的。** 同一层在任何 TC 副本上、在 amd64 或 arm64 上转换，得到的字节和 manifest 摘要都相同。

## 分发与按需准备

与 ext4 一样，节点只需要能连通 CubeMaster：

1. CubeMaster 在镜像注解中写入 manifest 地址、manifest 摘要和 artifact 的下载 token。
2. Cubelet 经 CubeMaster 获取 manifest（CubeMaster 转发给 TC），并与预期摘要核对。
3. Cubelet 列出本地缺少的 blob，按缺少的量预留磁盘，通过对象接口最多同时下载 4 个对象。
   - 默认由 TC 从对象存储读取对象，经 CubeMaster 流式返回。
   - 对象存储是 S3、且 `CUBE_MASTER_ARTIFACT_DIRECT_DOWNLOAD_DISABLED` 不是 `true` 时，接口返回 `307`，指向有效期 15 分钟的 S3 预签名地址。节点无法使用这个地址时，Cubelet 改为经 CubeMaster 再请求一次。
   - 遇到限流、`5xx` 或连接中断时按指数退避重试，每个对象最多 8 次。
4. 每个 blob 单线程解压，并校验大小和 sha256。
5. Cubelet 用 reflink 拼接镜像，对照 manifest 逐段校验，写入格式记录，再把镜像 rename 到位。中途中断只会留下临时文件，下一次准备或本地回收时清理。

节点上需要模板 rootfs 的路径都走这个准备流程：模板分发和副本补齐、创建沙箱（包括落到没有该镜像的节点上的 JuiceFS、Cubestor 共享模板）、疏散、跨节点重启和跨节点恢复。某个节点准备失败时，Cubelet 返回 `RootfsUnavailable`（`130570`），CubeMaster 把沙箱放到下一个节点。

## 调度与节点能力

每个 Cubelet 在组件版本中上报一个能力项 `cubelet-rootfs-formats`，值为 `ext4,erofs` 或 `ext4`。只有以下三条同时满足时才上报 erofs：

- 节点是 `x86_64`（或 `arm64` 且设置了 `CUBELET_EROFS_ALLOW_ARM64=true`）；
- 有一个已验证支持 EROFS + DAX 的 guest 内核：当前生效的内核，或组件库存中的某个内核（见[组件多版本](../guide/component-multiversion.md)）；
- 模板镜像目录中的文件可以 reflink。

检查在注册和每次心跳时进行，节点获得或失去能力都不需要重启。不上报 erofs 的原因在变化时写入 Cubelet 日志。

CubeMaster 在所有为 EROFS 模板选择节点的地方使用这个能力：

- 所有调度路径（创建、从快照创建、跨节点恢复、疏散、跨节点重启）跳过没有 erofs 的节点；
- 分发和副本补齐不以这些节点为目标，所以集群里有几台只支持 ext4 的节点，也不会让模板因为它们变成 `PartiallyReady`；
- 提交 EROFS 构建时，如果范围内没有任何节点有这个能力，会直接失败（`no node in scope reports cubelet-rootfs-formats=erofs`），而不是退回 ext4。

创建每个沙箱时还会再检查一次：模板启动用的内核必须已验证，否则节点以 `RootfsUnavailable` 拒绝，CubeMaster 换下一个节点。

## 暂停、快照与恢复

- **暂停钉住 rootfs。** 暂停记录保存沙箱所用的 rootfs artifact，只要还有记录钉住它，即使模板被删除或重建，这个 artifact 也不会被回收。ext4 模板同样适用。升级前写入的暂停记录由 CubeMaster 在后台补上；第一次补齐完成之前，artifact 清理把每个 artifact 都当作可能被钉住。
- **快照记录 manifest 摘要。** 暂停包、模板副本快照和共享模板快照都会记录拍摄时 rootfs 的 manifest 摘要。恢复前 Cubelet 将它与本地拼接镜像比对，不一致就以 `PreConditionFailed` 拒绝：内存快照只能在逐字节相同的 rootfs 上恢复，换到别的节点也不会有。
- **跨节点恢复在目标节点上准备 rootfs。** 目标节点按暂停时钉住的 manifest 拼接镜像；失败就换下一个节点。
- **长时间的恢复在后台完成。** 在新节点上准备 rootfs 可能超过一次 API 请求的时长。这时恢复在服务端继续进行，客户端重试即可；具体返回（`resume` 返回 `202`，`connect` 返回 `503` + `Retry-After`）见[沙箱生命周期](../guide/lifecycle.md)。ext4 同样适用。

## 回收

一个 artifact 只有在没有任何引用时才会被回收：没有模板定义或副本、没有进行中的构建、没有快照，也没有未删除的暂停记录。之后它的 blob 失去这份引用。没有任何 artifact 使用的 blob 不会马上删除：

```mermaid
stateDiagram-v2
  [*] --> AVAILABLE: 构建上传并登记
  [*] --> DELETE_PENDING: 构建失败时遗留
  AVAILABLE --> DELETE_PENDING: 最后一个使用它的 artifact 被回收
  DELETE_PENDING --> AVAILABLE: 宽限期内被新构建领取
  DELETE_PENDING --> DELETING: 超过宽限期（24 小时），仍未使用且没有租约
  DELETING --> [*]: 删除对象和记录
  DELETING --> DELETE_PENDING: 删除对象持续失败
```

- 宽限期（`CUBE_MASTER_ROOTFS_BLOB_GC_GRACE`，默认 24 小时）让构建和 GC 可以同时进行：宽限期内需要这个 blob 的构建会把它取回。
- 只有持有 GC 锁的 CubeMaster 副本删除 blob，删除通过 TC 执行。删除失败后等待 5 分钟，每次翻倍，最多 2 小时；失败 5 次后 blob 退回 `DELETE_PENDING` 并记录错误日志。
- meta 和注入层只属于一个 artifact，走同样的流程。
- **节点本地**：删除一个拼接镜像后，后台会删掉剩余镜像都不再使用的 blob。运行中或暂停中的沙箱所用的镜像及其 blob 会保留。

## 数据模型

| 表 | 变化 | 作用 |
| --- | --- | --- |
| `t_cube_rootfs_artifact` | 新增 `rootfs_format`（默认 `ext4`）、`rootfs_manifest`、`rootfs_manifest_digest` | 区分 ext4 和 EROFS artifact，并提供 manifest |
| `t_cube_rootfs_blob`（新表） | 每个存储对象一行：key、sha256、大小、压缩后大小、状态、租约、删除次数 | blob 状态机和租约 |
| `t_cube_rootfs_artifact_blob`（新表） | artifact、位置、角色（meta、层、注入层）和 blob key | 记录 artifact 由哪些 blob 组成 |
| `t_cube_pause_snapshot` | 新增 `rootfs_artifact_id` | 钉住暂停沙箱的 rootfs |

迁移同时提供 MySQL 和 PostgreSQL 版本。已有记录仍是 ext4，已有暂停记录由上面所说的后台补齐钉住。

## 相关文档

- [分层 EROFS 运维指南](../guide/layered-erofs-rootfs.md)：开启方法、节点要求、配置、排查、升级与回退、已知限制。
- [沙箱生命周期](../guide/lifecycle.md)：长时间恢复的返回。
- [组件多版本](../guide/component-multiversion.md)：模板绑定的内核。
