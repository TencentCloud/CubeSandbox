---
aside: false
---

# Cubestor 跨机存储架构

本文介绍 CubeSandbox 的 Cubestor 跨机存储方案, 重点介绍该组件与 CubeSandbox 对接的控制面流程。

## 方案背景

CubeSandbox 已经提供两种存储方案:

- **XFS 本地存储**：依托 FICLONE（reflink）实现常数时间克隆与极低的本地读写延迟，但所有文件都停留在单台宿主机数据盘上，无法跨节点调度或迁移。
- **JuiceFS 共享存储**：将模板、快照、沙箱的存储直接放在全集群共享的 JuiceFS 文件系统上，原生具备跨机可见性；但沙箱运行期的读写、快照与暂停全部经过 FUSE 与共享元数据链路，因此沙箱运行时的随机读写相比本地盘存在一定的性能差距。

Cubestor 方案希望**统一共享存储设计**，把**运行期热路径**与**跨节点共享基线**拆分为两层

- **本地读写**：在线读写、快照派生和本机恢复留在宿主机本地 XFS 盘上
- **跨机共享**：仅在需要跨机消费时通过后台增量上传把脏块合并进共享层，从而在保留完整跨节点能力的同时获得接近本地盘的生命周期性能。

## 整体架构与组件协作

Cubestor 的整体架构可以分为**共享存储**与**本地读写**两个层次，由各节点上的 Cubelet、`cubestorcli` 与 `cubestord` 协同完成：

![Cube + Cubestor 双节点整体架构](../../assets/cubestor-architecture.png)

- **共享存储（`share`）**：每个计算节点都会运行一个 JuiceFS 客户端，将同一份共享存储卷挂载到各节点相同的 `share` 路径下。`share` 中保存所有已发布的模板、快照的完整 memory/rootfs 基线数据（以及共享恢复元数据），为全集群提供跨节点可见的统一视图。
- **本地读写（`local` + `cubestord`）**：`local` 位于宿主机本地 XFS 盘上，既保存沙箱运行期产生的新写入，也缓存从 `share` 按需拉取的热数据块。每台计算节点常驻一个 `cubestord` 进程，以 **Overlay（分层叠加）** 方式将 `local` 和 `share` 中的同名文件合成为同一个逻辑块卷。memory（`local + share`）与 rootfs（`local + share`）各经回环 NVMe 或 NBD 导出为一个本机 `/dev` 块设备供沙箱读写。
- **控制面编排（Cubelet + `cubestorcli`）**：Cubelet 调用 `cubestorcli` 命令行工具完成卷的创建、准备（`prepare`）、克隆（`clone`）、设备挂接/卸载（`attach` / `detach`）、刷盘与增量同步（`sync`）等生命周期操作；沙箱运行期的在线块读写则经内核 `/dev` 块设备直连本机 `cubestord`，不经过 `cubestorcli`。

### cubestord Overlay 卷映射与读写路径

#### 1. Overlay 挂载与读写总览

![cubestord Overlay 挂载与读写总览](../../assets/cubestor-overlay-overview.png)

单个沙箱的 `memory` 和 `rootfs` 各自对应一对同名的 `local` + `share` 文件：

- `cubestord` 分别将 `memory` 的 `local + share` 叠加导出为一个 `/dev` 块设备，将 `rootfs` 的 `local + share` 叠加导出为另一个 `/dev` 块设备，接入沙箱 VM；
- 沙箱无需感知底层是否分层，所有块 I/O 均由本机 `cubestord` 按虚拟块映射路由至 `local`（热路径）或 `share`（按需穿透）；
- 与 `share` 之间的交互只发生在两类时机：**本地未命中时的按需拉块（read miss）**，以及**暂停 / 制作快照时的增量 `sync` 上传**。

#### 2. Memory 镜像设备：正常读写 vs Read Miss 路径

![内存镜像设备：正常读写 vs Read Miss 路径](../../assets/cubestor-overlay-memory.png)

从完整模板或快照恢复沙箱时，VMM 会将只读的 `memory` 块设备映射为沙箱的内存后备源：

1. **正常内存读写不走块设备**：已经加载到沙箱内存（Guest RAM）中的页面，后续 `read / write` 直接在宿主机内存中完成，不经过 `/dev` 与 `cubestord`；
2. **Read Miss 按需拉块**：首次访问尚未加载的内存页触发缺页（read miss）时，请求经 `/dev (memory)` 进入 `cubestord`；若本机 `local` 尚未缓存该块，则按需从 `share` 拉取数据块；
3. **回填 `local` 并返回内存页**：拉取的数据块按策略回填缓存到 `local`（同节点后续其他沙箱可直接命中本地缓存），再读回沙箱内存。运行期间不会将内存修改实时写回 `local`，也不会更新到 `share` 。

#### 3. Rootfs 镜像设备：读写直落 Local 路径

![Rootfs 镜像设备：读写直落 Local 路径](../../assets/cubestor-overlay-rootfs.png)

沙箱的根文件系统通过独立派生的 `rootfs` 块设备提供可写磁盘：

1. **常规读写直落本地 XFS**：沙箱的磁盘 `read / write` 经 `/dev (rootfs)` 进入 `cubestord`，新写入直接落在当前沙箱的 `local` 卷中，已写或已缓存的数据块直接从本地读取；
2. **基线 Miss 按需穿透**：仅当读取本地既未改写、也未缓存的基线块（read miss）时，`cubestord` 才穿透 `share` 按需拉取对应数据块；
3. **运行期不实时写共享层**：沙箱运行期间的所有磁盘变更都停留在本地 `local`，不会写回 `share`。

#### 4. 只读 ext4 镜像共享卷（`virtio-pmem + DAX`）

使用 `--backend cubestor` 构建的模板默认将不可变的 ext4 系统镜像作为全集群共享的 Cubestor 卷（`img-<artifactID>`，按 2 MiB 对齐）存储，不再向每个节点的 `cubebox_os_image/` 目录分发本地 `.ext4` 与 `.vm` 副本：

- **单次导入、节点零预下载**：CubeMaster 跳过全集群 `CreateImage` 分发与新节点 backfill；由首个构建节点将 `img-<artifactID>` 导入 `share` 一次，其余计算节点调度时直接 `attach` 按需拉块。
- **完整保留 `virtio-pmem + DAX` 物理页共享**：Cubelet 将 `img-<artifactID>` 挂接为本机只读块设备后直接接入既有 `cube.pmem`（`discard_writes: true`、`r--p` 映射）。同节点多沙箱 100% 共享宿主机块设备页缓存，Guest 内零重复 Page Cache，且无需改动 `CubeShim`。
- **两阶段集群安全回收**：删除模板/制品时，CubeMaster 先在所有健康节点校验在用状态并执行本地 `deactivate`，确认无节点在用后才在共享层删除基线卷。（滚动升级时请先升级 `Cubelet` 再升级 `CubeMaster`，确保所有计算节点均已支持 `cube.master.rootfs.image.volume`。）

#### 5. 暂停 / 制作快照时 Sync 上传到 Share

![暂停 / 制作快照时 Sync 上传到 Share](../../assets/cubestor-overlay-sync.png)

`local` 中的变更不会在运行期实时写入 `share`，仅在需要跨节点消费（**暂停**、**制作快照**或**模板发布**）时才触发同步，如直接销毁沙箱则不会存在同步操作：

1. **本地刷脏固定**：先将沙箱 `memory` 脏页捕获并固定到 `local`，同时对 `rootfs` 块设备执行刷脏，确保本地副本一致；
2. **后台增量 `sync` 上传**：由 `cubestorcli sync` 按变更位图仅筛选真正改写过的脏块（自动跳过纯缓存自 `share` 的块）增量上传至 `share`，之后其他计算节点即可基于 `share` 按需拉起或跨机恢复该沙箱。

## 核心配合流程

下面按沙箱完整生命周期，说明 `Cubelet`、`cubestorcli` 与 `cubestord` 如何一步步配合完成各项操作。

### 从模板启动沙箱

![从模板启动沙箱流程](../../assets/cubestor-start-from-template.png)

1. **按需准备模板本地层**：Cubelet 读取模板元数据。如果当前节点还没有模板的 `local` 文件（例如首次在该节点使用某模板，或本地副本曾被回收），先调用 `cubestorcli prepare` 仅从 `share` 复制 4 KiB 全局头与前缀元数据，**不需要预下载整卷数据**。
2. **派生沙箱独立 rootfs**：Cubelet 调用 `cubestorcli clone` 从模板 rootfs 派生当前沙箱的独立工作卷。
3. **挂接块设备与恢复/启动**：Cubelet 调用 `cubestorcli attach` 将新 rootfs 挂接为块设备；完整模板同时复用模板只读 memory 卷的块设备（同一节点多沙箱共享同一份只读内存设备与页缓存），随后 VMM 从内存快照恢复或冷启动沙箱。
4. **运行期本地热读写**：沙箱启动后，所有新写入直接落在沙箱自己的 `local` 卷，热读取优先命中本地盘或父卷页缓存，仅在本地空缺时由 `cubestord` 穿透 `share` 按需读块并按策略缓存到本地。

### 制作快照

![运行中制作快照与后台发布流程](../../assets/cubestor-snapshot.png)

快照制作过程将「用户可见的同步 API 路径」与「跨机可用的异步上传路径」分开：

1. **冻结与一致点捕获**：Cubelet 冻结目标沙箱，排出 rootfs 块设备脏页；并基于内存基线使用**增量捕获**，先克隆内存基线卷，再由 VMM 仅把脏页写入克隆卷；
2. **克隆独立快照卷**：Cubelet 调用 `cubestorcli clone` 从当前沙箱 rootfs 派生快照卷。
3. **本地提交即返回 API**：本地快照卷与本地恢复元数据写入完成后，原沙箱立刻解除冻结继续运行，快照 RPC 毫秒级返回；此时控制面记录 `remote_status=inprogress`，此时**快照已可在本机立即使用，但尚不可跨节点消费**。
4. **后台异步上传与原子发布**
   - 对快照数据卷（rootfs、memory）执行 `cubestorcli sync` 上传至 `share`（仅上传增量部分）。
   - CubeMaster 轮询 `UploadStatus` 确认数据卷与元数据均发布完成后，将快照标记为 `remote_status=ready`。
   - 此时跨机状态转为 `remote_status=ready`，快照已可在跨机使用。

### 暂停与本机恢复

![暂停与本机恢复流程](../../assets/cubestor-pause-local-resume.png)

**暂停**：

1. Cubelet 冻结沙箱，按与快照相同的机制捕获内存与 VM 状态；
2. 克隆固定暂停 rootfs 卷，排出内存设备脏页；同时**保持暂停包的内存设备处于挂接状态**，保留宿主机内核页缓存供后续快速本机恢复；
3. 销毁原运行中 VMM 进程，沙箱即进入 `PAUSED` 状态并同步返回 API，此时**暂停包已可在本机立即使用，但尚不可跨节点消费**；
4. 后台异步调用 `cubestorcli sync` 将增量脏块发布到 `share`，上传完成后暂停包可在跨机使用。

**本机恢复**：

Cubestor 的本机恢复非常快速，参考 [Cubestor 性能测试](/zh/blog/posts/2026-12-04-cubesandbox-cubestor-perf-benchmark) 中恢复的数据，这得益于 follow 的设计：

| 指标 | 1 并发 | 5 并发 | 10 并发 |
|---|---:|---:|---:|
| 本机恢复 | 175.4 ms | 244.9 ms | 315.6 ms |

> **核心优化解析：为什么 Cubestor 本机恢复会比 XFS 还要快？**
>
> - **XFS（FICLONE）的页缓存冷读瓶颈**：在 Linux 内核中，Page Cache 是按文件的 **`(inode, offset)`** 索引的，而不是按底层物理磁盘块共享。XFS 的 FICLONE（reflink）虽然能在 O(1) 时间内让新旧文件共享相同的底层物理 Extent，但每次克隆都会产生一个**全新的 `inode`**。在暂停与本机恢复链路中，无论是增量内存捕获（FICLONE 父内存基线生成新文件，再仅写入本次脏页）还是暂停/恢复两轮 rootfs 克隆，VMM 恢复时面对的都是新 `inode`——原本在父卷中已经温热的大量**未改写内存页与磁盘块**，在新 `inode` 上的 Page Cache 却是完全空的。恢复阶段触发缺页或读盘时，内核无法复用父 `inode` 的页缓存，只能重新发起物理磁盘读 I/O 把相同数据再加载一遍，不仅拖慢恢复延迟，高并发下还会放大磁盘读压力并造成宿主机页缓存多份重复占用。
> - **Cubestor 如何通过 `FOLLOW` + 内存设备保活突破瓶颈**：
>   1. **内存块设备保活**：暂停阶段刻意保持暂停包的内存块设备处于挂接状态，恢复时直接复用，既省去重复挂接开销，也让刚刷出的脏页继续留在内核页缓存中；
>   2. **`FOLLOW` 跨卷复用父卷 `inode` 页缓存**：在父卷不可变的克隆场景（内存基线增量克隆、暂停 rootfs 克隆、恢复时派生新代工作卷）下，Cubelet 会通过 `cubestorcli clone --follow true` 开启 `FOLLOW`——子卷在本地头记录父卷 `base_uuid`，并将变更位图（Delta Bitmap）清零。恢复读取时，只要 `cubestord` 发现某虚拟块**变更位为 `0`（未改写）**，就不会去读子卷自己的冷 `inode`，而是**直接改由父卷的文件描述符（原父卷 `inode`）读取**，从而直接命中父卷已温热的 OS Page Cache，把原本的磁盘冷读变成纯内存命中，并避免多副本重复占用宿主机页缓存；
>   3. **安全边界与自动回退**：一旦子卷改写某块（变更位置 `1`），读取立即切回子卷自身；若父卷后续被回收，`cubestord` 会自动卸载父卷引用并无缝回退到子卷本地副本与 `share` 基线（而在运行中制作快照等父卷仍继续写入的场景下，Cubelet 会关闭 `FOLLOW` 以确保隔离）。

### 跨机启动与跨机恢复

![跨节点启动与跨节点恢复流程](../../assets/cubestor-cross-node.png)

当快照需要在另一台节点启动，或暂停沙箱因源节点不可用、隔离维护或负载均衡需要调度到目标节点 `B` 恢复时：

1. **调度前置校验**：控制面检查两项硬条件——该模板/快照/暂停包已达到 `remote_status=ready`，且目标节点 `B` 与源节点 `A` 的 CPU 及内核兼容。
2. **目标节点读取共享元数据并 `prepare`**：目标节点 `B` 上的 Cubelet 调用 `cubestorcli prepare` 为所需卷在节点 `B` 的 `local` 目录建立头部与前缀（零预下载），再 `clone` 出可写 rootfs 工作卷。
3. **本机挂接与按需恢复**：节点 `B` 调用本机 `cubestorcli attach`，由节点 `B` 自己的 `cubestord` 导出 `/dev/nvmeXnY` 设备供 VMM 启动或恢复。恢复阶段与后续健康检查触发的缺页由节点 `B` 的 `cubestord` 按需从 `share` 拉取数据块，并渐进 copy-up 到节点 `B` 的 `local` 缓存中。

> A/B 两个节点通过 JuiceFS 挂载了相同的 share 目录，可以看到相同的文件视图。

## 与 XFS、JuiceFS 方案的对比

| 维度 | XFS 后端 | JuiceFS 后端 | Cubestor 后端 |
|---|---|---|---|
| 运行期热路径 | 本地 XFS 文件 | 共享 FUSE（+ 本地读缓存 / writeback staging） | 本地 XFS 工作卷（经本机 `cubestord` NVMe/NBD） |
| 克隆方式 | FICLONE（reflink） | `copy_file_range`（复制 slice 引用） | `cubestorcli clone`（CoW 视图复制 + `FOLLOW` 复用父卷页缓存） |
| 跨机能力 | 不支持 | 支持（共享同一 FUSE 卷） | 支持（后台 `sync` 增量合并到共享基线 + 目标节点按需 `prepare`） |
| 高并发本机操作与恢复 | 最快，纯本地 | 受 FUSE、元数据网络与 staging 队列竞争影响 | 接近本地盘水平，热路径与后台上传隔离 |
| 共享后端扩展性 | 无 | 固定 JuiceFS（多种元数据/对象存储） | 默认 JuiceFS（`--writeback=false`），同时支持 C ABI `.so` 插件与 gRPC |
| 适用场景 | 单机高密度、无需跨机迁移 | 轻量部署、共享文件模型优先 | 兼顾高并发低延迟本机生命周期与跨节点迁移/重调度 |
