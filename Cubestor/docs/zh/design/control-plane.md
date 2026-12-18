# 控制面流程

控制面是 `cubestorcli` 对卷文件的生命周期操作：创建、导入、准备、克隆、发布、删除、扩容、检查等。它们在卷被 `cubestord` 打开服务**之前**就把文件和头部写完整；守护进程只打开已有文件，不会补建。

数据面见 [data-plane.md](data-plane.md)。共享基线三种接入见 [storage-plugin.md](storage-plugin.md)。

## 两种常见布局

overlay 下每个卷名对应「共享基线 + 本机本地层」。跨节点时，大家看到的是**同一份共享基线**；本地层永远只在本机。

```
节点 A（写者 / 同机）
  local-dir/vol     ← 本机可写层（设备 IO 打这里）
  shared-dir/vol    ← 已发布基线（可被多节点读）

节点 B（读者 / 跨机）
  local-dir/vol     ← 本机 prepare 出来的壳，或尚不存在
  shared-dir/vol    ← 与 A 相同的共享存储（目录 / 插件 / gRPC）
```

| 场景 | 本机有什么 | 典型动作 |
| --- | --- | --- |
| 同机，local + shared 都在 | 两边同名文件布局一致 | 设备读写走 local；未改块可读 shared；`sync` 把变更推回 shared |
| 跨机，只有 shared | 他机已 `sync` 出基线；本机可能还没有 local | 先 `prepare`（或 `attach` 触发 prepare）生成本地壳，再挂设备；读未缓存块走 shared |
| 跨机克隆基线 | 本机没有源卷的 local，只有 shared 上的源 | `clone` **只复制 shared**，不建目标 local；之后再 `prepare` / `attach` |

Cubestor 不把 NBD/NVMe/ublk 暴露到外网。跨机靠共享基线，不靠块协议连过去。

## create

`cubestorcli create --size … --name …`

新建一份空的 v1 卷：

- **overlay**：在 `shared-dir` 与 `local-dir` **同时**建同名文件（布局相同）。共享侧是初始基线；本地侧可立刻挂设备写。可选 `--verify` 预留 CRC 表并置 `DATA_VERIFY`。
- **local 后端**：只在 `--dir` 建一份文件，没有 shared，也没有发布语义。

头部最后写完整；半截文件不会被当成有效卷。守护进程打开时文件必须已存在。

`import` 从裸盘或带 `FULL` 的 Cubestor 卷导入完整镜像。overlay 会发布共享基线；若已指定或配置本地目录，还会同时创建本地层。否则，首次 `prepare` 或 `attach` 时才创建本地层。

`create` 和 `import` 都根据各自的命令参数初始化[缓存模板](../operations/cubestorcli.md#按卷设置本地缓存)。即使导入 `FULL` 镜像，也不复制源卷的缓存字段。

## prepare

`cubestorcli prepare --name …`

本机**还没有**同名本地层、但共享基线已存在时用（跨机接到别人发布的卷是典型场景）：

1. 读共享基线全局头。
2. 在 `local-dir` 建本地文件：复制全局头，清掉 `FULL`，`last_sync_time` 置 0。
3. 复制第一段元数据之前的前缀（本地头空位、日志预留、对齐空洞）。
4. **不**复制各段映射、位图和数据。本地映射为空，读时再去共享基线取。
5. 写上本节点本地头（名字、uuid 等）。若配置启用了 `local-block-remap = true`（或命令行传入 `--local-block-remap=true`），同步在本地头 `local_incompat_features` 置 `CUBESTOR_L_INCOMPAT_BLOCK_REMAP`（`0x1`）。

新本地头中的缓存字段逐项取值：`prepare` 优先采用显式参数，省略时从共享基线模板复制。显式传入 `inherit` 或 `0` 会写入零，表示采用守护进程默认值。模板本身不变。

`attach` 在 overlay 且配置了两个目录时，若本地层缺失，会先做一次 `prepare`，从模板复制两个缓存字段，并继承配置或运行中 `cubestord` 的 `local-block-remap` 策略。

local 后端没有第二份文件，`prepare` 不接受缓存参数，未传入时直接成功。

已有有效本地层时，重复 `overlay prepare` 不改写本地头。[缓存参数](../operations/cubestorcli.md#prepare)可省略，显式传入的值须与盘上值一致，否则报错。原有的 `local_incompat_features` 标记也保持不变，切换 `local-block-remap` 须重建本地层。

## clone

`cubestorcli clone SRC DST`

以下两条路径都从父卷全局头取缓存模板，不继承父卷的本地覆盖值。显式参数逐项替换子卷模板中的字段，包括用 `inherit` 或 `0` 重置。若新建本地头，两个字段都从最终的子卷模板复制。

### 同机：源卷 local 在

1. **整份复制** local 源 → local 目标，shared 源 → shared 目标（若 overlay）。
2. 只改目标 **local** 上需要变的字段：priority、名字、uuid、`base_name` / `base_uuid`、克隆时间、`FOLLOW` 等。不清整页重写全局头，并保留父卷原有的 `local_incompat_features`（例如 `CUBESTOR_L_INCOMPAT_BLOCK_REMAP`）。
3. overlay 立即更新 shared 目标的缓存模板，`priority` 留给后续 `sync` 再改。
4. 源已发布且基线带 `FULL` 时，子卷带 `DELTA`：之后子卷 `sync` 只交变更位为 1 的块。
5. 默认 `--follow false`；传入 `--follow true` 时在本地头写入 `FOLLOW`，未改写块可读同目录不可变父卷（见 [overlay-backend.md](overlay-backend.md) 跟随一节）。

### 跨机 / 本机只有 shared 源

本机没有源卷的 local（卷只存在于 shared）时：

- `clone` **只复制共享基线**到目标 shared 名，并在目标基线写入子卷模板。
- **不**创建目标 local；`--follow` 不生效。
- 目标基线沿用源基线的 `priority`。
- 本机要可写挂载时，再对目标名 `prepare` / `attach`。

这对应「从远端已发布镜像拉一份基线副本到本集群共享名」，而不是在本机 fork 一层可写 CoW。

## sync

`cubestorcli sync --name …`

把**本机 local** 上需要发布的内容写入**共享基线**，让其他节点能通过 shared 读到：

1. 锁：挡住同机 reclaim；在线时守护进程已占 local 排他锁，则按在线发布路径，不再抢 shared 排他锁那一套细节见 [storage-plugin.md](storage-plugin.md) / [reclaim-and-fallback.md](reclaim-and-fallback.md)。
2. 选出要交的块：带 `DELTA` 时跳过变更位仍为 0 的块；映射带「来自共享」的块也跳过；显式零写成基线显式零。
3. 在基线分配位图里占住物理块号，再写数据与映射。**分配位图先于块映射**落到基线，避免别人克隆时看到「映射已指向、位图未占用」。对于带 `CUBESTOR_L_INCOMPAT_BLOCK_REMAP` 的卷，不再把本地 `alloc_bitmap` 合并给基线，而是按逻辑页转换回源：覆盖写原位写回 `shared[sblk]`（不改 `shared_map` / `shared.alloc`），新增页由 `shared_map` 存活集顺序分配新 `sblk`（先按 `lblk` 排序实现本地读与远端写双向顺序化），`CUBESTOR_ZERO` 对已有 `shared[sblk]` 原位打洞。
4. 成功后：shared 置 `FULL`、更新 `last_sync_time`；local 的 `sync_state` 变为已发布。本地缓存覆盖值不会写入共享基线模板。
5. 已发布的 local **不能再 sync**；要继续改，先 `clone` 出新层再写、再 sync。

限速：`--iops` / `--bandwidth` 或配置 `[cli] sync-*`。

跨机读者不跑 sync；他们只 `prepare` 后读 shared（或再在本机写自己的 local，另一次 sync 才会改 shared）。多节点同时因 fallback 写同一份 shared 会互相覆盖 — 那不是控制面的正常发布路径。

local 后端的 `sync` 只接受限速参数，不复制数据（没有 shared）。

## delete

`cubestorcli delete --name …`

- **overlay**：删除该名下的 **local 与 shared**。卷仍被打开或已 attach 时应先 detach。
- shared 走插件 / gRPC 时：经插件控制面删共享对象，并删本机 local 文件。
- **local 后端**：只删目录里那一份。

与 reclaim 不同：`delete` 是用户点名删除；`reclaim` 按水位与规则清已 `SYNCED`、带 `RECLAIMABLE` 标记（且 shared 为 `FULL`）或失去 shared 的 local。详见 [reclaim-and-fallback.md](reclaim-and-fallback.md)。

## 典型跨机节奏

```
节点 A                         共享存储                      节点 B
create / 写 local
sync  ─────────────────────►  shared/vol (FULL)
                                                      prepare（生成本地壳）
                                                      attach → 读 shared / 可选缓存到 B 的 local
                                                      （若 B 要改）写 B 的 local → sync → 更新 shared
```

同机则 A 上 local 与 shared 始终成对；clone 出子卷后可 follow 父卷，再 sync 子卷的增量。

## 和数据面的边界

| | 控制面 | 数据面 |
| --- | --- | --- |
| 谁 | `cubestorcli` | `cubestord` + 前端 |
| 做什么 | 建文件、改头、复制、发布、删除 | 已打开卷上的 pread/pwrite/flush |
| 缺文件 | create / prepare 建 | 打开失败，不补建 |
| 跨机 | 靠 shared 上的发布结果 | 各节点本机 attach；块协议不跨机 |
