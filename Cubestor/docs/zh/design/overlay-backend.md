# Overlay 后端

本地层写、共享基线读 — 热路径留在本节点。

一份导出对应两个同名文件：共享基线供多节点读，本地层承接本节点设备读写。守护进程打开卷时不会创建文件；创建、导入、准备、克隆、扩容都属于 `cubestorcli`。本地层与共享基线不能是同一目录。

| 文件 | 位置 | 作用 |
| --- | --- | --- |
| 共享基线 | `shared-dir/<名字>`，或插件 / gRPC | 已发布的完整副本；多节点可读 |
| 本地层 | `local-dir/<名字>` | 本节点可写层；不存在时先 `prepare` |

插件与 gRPC 提供同一组操作，见 [storage-plugin.md](storage-plugin.md)。

## 读：数据从哪来

写过的块永远在本地层；没写过的块才继续往下看。

```
虚拟地址 → 分段 + 映射项
  ├── 显式零          → 返回零
  ├── 本地块          → 读本地层
  └── 空缺
        ├── 父卷可用且未改写 → 读父卷
        └── 否则
              ├── 共享基线有数据 → 读基线
              │                     └── 满足缓存条件？
              │                           ├── 是 → 复制到本地，标「来自共享」
              │                           └── 否 → 直接返回
              └── 没有数据 → 返回零
```

这几条路径不要混在一起：

- **本地块**：本节点写过的数据，或之前从共享基线缓存下来的拷贝。最高位为 1 时，内容仍与基线一致，读的仍是本地文件；下次整块覆盖时清掉最高位，块号保留，这块变成待发布的本地数据。
- **跟随父卷**：见下一节。
- **共享基线**：本地映射为空缺时用。`prepare` 出来的本地层就是这种 — 头在，数据不在，读时才到基线取。
- **共享缓存**：读完基线后的可选动作，默认打开（`shared-cache = all`）。受 `shared-cache-max-io` 长度上限控制（默认 `0` 表示不限长度；可按需配置上限如 `256K`，避免一次性顺序大读写满本地盘）。缓存成功后映射变成「本地块号 + 来自共享」；下次读不再访问共享存储；发布时跳过这些块。本地写配额不够时放弃缓存，读取本身仍成功。

区间查询用同样分类，告诉 NBD 哪些范围是已分配数据、哪些读出来是零。

## 跟随父卷（follow）

`clone` 默认 `--follow false`；显式传入 `--follow true` 时会在本地层头上带上 `FOLLOW`（守护进程侧 `follow` 开关默认 `true`，控制是否允许按头上的 `FOLLOW` 标记读父卷）。它的目的是让同机多个克隆直接读父卷数据块，以**共享内核页缓存**。**前提是被跟随的父卷不可变**（不再接受写入，允许被删除或回收）；子卷未改写的块优先读父卷，子卷自己改写某一块后变更位置 1，以后只读子卷自己的副本。若克隆后父卷仍需继续写入，保持默认的 `--follow false` 即可（更多前提见 [constraints.md](constraints.md)）。

和共享基线不是一回事：

| | 跟随父卷 | 读共享基线 |
| --- | --- | --- |
| 何时 | 本地映射有块号，但变更位为 0，且允许跟随 | 本地映射为空缺 |
| 读谁 | 同目录本地父卷文件 | 共享基线 |
| 「来自共享」标记 | 无关 | 缓存成功后可标在本地映射上 |
| 空缺页 | 空缺**不**跟随父卷，继续走共享 / 零 | — |

启用条件（打开时核对，对不上就不跟随，改读子卷自己的副本）：

- 本地头带 `FOLLOW`，且守护进程 / CLI 未关跟随（`--follow false` 或配置 `follow = false`）。
- 父卷在同一 `local-dir`，名字来自本地头 `base_name`，uuid 等于子卷 `base_uuid`。
- 与子卷相同：`block_size`、`chunk_blocks`、`chunk_meta_offset`、`chunk_meta_bytes`。
- 父卷的段数、虚拟大小、文件长度都不小于子卷。

扩容：父卷继续变大，或子卷变大后仍不超过父卷，跟随保持。子卷超过父卷，或两边分段布局不一致，卸掉跟随。

读路径细节：

- 一次合并读不跨段。
- 映射指向本文件物理块、且变更位为 0：先试父卷同一段内块号；父卷对不上再读本地。
- 映射为空缺（`ABSENT`）：不跟随父卷，直接走共享基线或返回零。
- 大约每 4096 次跟随读检查父文件是否还在；已删除则卸掉父卷，改读子卷自己的副本。

未开启 `FOLLOW`（`clone` 默认 `--follow false`，或守护进程配置关掉 `follow`）时，未改写块也不再读父卷，只按子卷自己的映射与共享基线走。字段与变更位编码见 [volume-format.md](volume-format.md)；数据面流程见 [data-plane.md](data-plane.md)。

## 写

整块写在该块所在段里分配或覆盖物理块，并置上变更位。不足一块的写先读出旧内容（本地 / 父卷 / 共享基线），拼上新字节再整块写回 — 块设备没有「半块」存储单位。

写失败时，还没提交的映射改动会退回，变更位也不会提前置上。一次没写完的请求不应让发布交出并不存在的新数据。

`write_zeroes` 把这块记成显式零。带 `NO_HOLE` 时仍占住原分配位。`FAST_ZERO` 只接受对齐到块大小的范围，否则返回不支持。

`FUA` 与 `flush` 走同一次刷盘。数据先写完，刷盘时再按 [数据面流程](data-plane.md) 的顺序写稳位图和块映射。同一卷上并发刷盘会合成一轮。

本地层一旦标记为已发布，就不再接受设备写。要继续改，先克隆出新的一层。

## 本地磁盘空间不够时

| 配置 | 默认 | 含义 |
| --- | --- | --- |
| `shared-fallback-low` | 2048 MiB | 可用空间降到这里及以下 → 新设备写改到共享基线，本地标志带 `FALLBACK` |
| `shared-fallback-high` | 4096 MiB | 空间涨回这里才恢复写本地 |

进入和退出用两个水位，避免在一条线上来回跳。

- `high` > `low`：要涨到 high 才恢复写本地。
- `high` = 0：一超过 low 就恢复。
- `low` 显式为 0，且省略 high，或 high 也配成 0：关闭这条路径。`low = 0` 同时把 `high` 写成正数会被拒绝。

回退期间，新数据直接写进共享基线对应块；本地映射改回「没有这一块」，变更位清掉。非 remap 卷进入回退前会先将本地已加载的 `alloc_bitmap` 前缀合并到共享基线，防止基线分配出与本地冲突的块号；`local-block-remap` 卷则通过独立懒加载的 `SharedAllocTrack` 隔离两套位图，绝不合并本地位图给基线，并在将页迁往基线时同步回收本地位图中的旧 `lblk` 槽位。热路径打到共享存储，性能和稳定性都会大幅下降。多个节点若同时因空间不足写同一份基线，会互相覆盖 — 这是单节点磁盘告急时的退路，不是多写者协议。生产环境要做好本地容量监控和管理，尽量不要进入回退。

回收默认水位设在这个回退区间之上，见 [reclaim-and-fallback.md](reclaim-and-fallback.md)。

## Local Block Remap（`local-block-remap`）

传统 overlay 模式下（`local-block-remap = false`），稀疏本地层覆盖写已有共享块（或开启 `shared-cache` 读缓存 copy-up）会复用共享基线的物理块号 `sblk`。由于 `sblk` 在共享基线中往往分布离散，在稀疏本地文件中落盘会产生大量孤立的 4 KiB extent，无法走 `local-prealloc-window` 的顺序预分配窗口。

`[backend]` `local-block-remap`（**默认开启 `true`**，可通过 `local-block-remap = false` 或 `--local-block-remap=false` 关闭）对**新建的稀疏本地层**（`prepare` / `attach` 触发）将本地物理块号空间及 `alloc_bitmap` 与共享基线彻底解耦：

- **卷级持久化特性位**：在本地头 `local_incompat_features` 写入 `CUBESTOR_L_INCOMPAT_BLOCK_REMAP`（`0x1`），共享基线格式零变化。运行时（`open` / `sync` / `check`）严格以头部特性位为准，修改守护进程配置不影响已有卷；重复 `prepare` 已存在的有效本地层也保持原特性位不变；旧版本二进制遇到该位会安全拒绝打开（`check --fix` 遇到未知 incompat 位同样报 fatal 拒绝重建）。
- **生效范围**：`prepare` / `attach` 按配置决定；`create` 不启用（空卷本身顺序分配）；同机有本地父卷的 `clone` 字节继承父卷特性位；仅存在共享基线的跨机 `clone` 交由目标节点后续 `prepare` 决定；`local` 后端不支持该配置且拒绝打开带该特性的卷。
- **独立位图与顺序分配**：本地 `alloc_bitmap` 从全 0 起步（`ensure_alloc_blk` 不合并 `shared.alloc`），覆盖写、新写与 `shared-cache` copy-up 均按顺序分配 `lblk = 1, 2, 3, ...` 并复用 `local-prealloc-window`，即便共享基线已 100% 满盘也不会退化或 `ENOSPC`；`CUBESTOR_FROM_SHARED` 标记完整保留（读缓存页仍跳过 `sync`，二次覆写清该位并原地覆写 `local[lblk]`）。
- **`WRITE_ZEROES` 优化**：对未映射的共享页（`local_map == ABSENT` 且 `shared_map == sblk`）直接记本地 `CUBESTOR_ZERO`，不占本地物理块；`sync` 时对 `shared[sblk]` 原位打洞/清零并保留 `sblk`。
- **`sync` 按逻辑页回源**（无需额外持久化映射表，按 `page` 同时查 `local_map[page]` 与 `shared_map[page]`）：

| 类别 | `local_map[page]` | `shared_map[page]` | `sync` 行为 |
| --- | --- | --- | --- |
| 读缓存 / 未变更 `DELTA` | `lblk \| FROM_SHARED` 或 `delta == 0` | `sblk` | 跳过不上传（可作为 `(sblk -> lblk)` 桥接 256 KiB 内小空隙） |
| 覆盖写已有页 | `lblk` | `sblk` | 读 `local[lblk]` 原地写回 `shared[sblk]`；不改 `shared_map` 与 `shared.alloc` |
| 全新写入页 | `lblk` | `ABSENT` / `ZERO` | 基于 `shared_map` 存活集顺序分配新 `sblk`（先按 `lblk` 排序实现本地读与远端写双向顺序化），写数据与 `shared.alloc` 脏页后更新 `shared_map` |
| 写零页 | `CUBESTOR_ZERO` | `sblk` / `ABSENT` | 若 `shared` 已有 `sblk` 则合并连续区间原位 `discard`（保留 `sblk`）；否则设 `shared_map[page] = CUBESTOR_ZERO` |

所有待回源数据按目标 `sblk` 排序并合并为最大 4 MiB 连续写；发布严格遵循「数据 → CRC → `shared.alloc` → `shared_map` → `shared` 头 + `fdatasync` → `local` 标记 `SYNCED`」，任意阶段崩溃重试均幂等且零块泄漏。

## 准备、克隆、发布

三步对应三种数据来源，差别在于复制了什么。同机 local+shared、跨机只有 shared、以及 `create` / `delete` 的完整控制面说明见 [control-plane.md](control-plane.md)。

```
共享基线  →  prepare（复制头部和前缀）  →  本地层可读写
本地父卷  →  clone（复制文件并更新身份）→  本地层可读写
已改本地层 →  sync（发布需要提交的块） →  基线更新，本地层标记已发布
```

### prepare

本地还没有同名卷时，`prepare` 复制共享基线全局头并清 `FULL`，复制第一段元数据前的前缀，不复制各段映射、位图和数据。新本地头中，省略的缓存字段逐项从共享基线模板复制。显式传入 `inherit` 或 `0` 让本地副本的对应字段采用守护进程默认值。`attach` 自动创建本地层时，从模板复制两个字段。

已有有效本地层时，`prepare` 只核对显式传入的缓存参数，与本地头原值不符就报错，不改写本地头。local 后端无第二份文件，`prepare` 不做操作，也不接受缓存参数。

### clone

同机有源 local 时，`clone` 整份复制 local 和 shared，再改目标 local 身份与 `FOLLOW` / `DELTA` 等字段。本机只有 shared 源时，只复制共享基线，不建目标 local。两种路径都按父卷全局头和显式参数生成[子卷缓存模板](../operations/cubestorcli.md#clone)，忽略父卷的本地覆盖值。立即或稍后创建的本地副本都以子卷模板为初始值。跟随见上一节；细则见 [control-plane.md](control-plane.md)。

#### 共享层延迟快速克隆（`shared-fast-clone`）

`[backend] shared-fast-clone`（**默认开启 `true`**，可通过 `shared-fast-clone = false` 或 `cubestorcli clone --shared-fast-clone=false` 关闭）在未修改全局缓存模板且源卷不处于 `FALLBACK` 时，将共享基线的物理复制推迟到真正需要写共享层时再执行（同时支持已 `sync` 基线、运行中未 `sync` 沙箱以及多层硬链接快照链；无本地源的 shared-only `clone` 仍要求共享基线已带 `FULL`）：

- **O(1) 克隆**：`clone` 在共享存储中调用 `link_volume` 创建硬链接，不再整文件拷贝共享基线；存在本地层时在本地头 `local_incompat_features` 记录 `CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE`（`0x2`）。用完即删、从未 `sync` 就删除的临时子卷全程零共享数据拷贝。
- **存储层写保护（`st_nlink > 1 -> EMLINK`）与本地 `incompat` 防降级保护**：内置目录、C ABI `.so` 与 gRPC 三套共享后端在每次可写打开及句柄重开（`StableFd::adopt` / `StableFd::reopen`）时统一检查 `fstat().st_nlink`，只要 `st_nlink > 1` 就拒绝可写打开并返回 `EMLINK`。`cubestord` 平时一律只读打开共享层，只有先落盘 `CUBESTOR_L_F_FALLBACK` 后才升级可写，保证运行中的未 `sync` 卷不提前持有 `O_RDWR` 共享句柄。同时 `CUBESTOR_L_INCOMPAT_SHARED_FAST_CLONE`（`0x2`）会标记在快速克隆出的本地镜像及目录模式 `prepare`（当 `shared` 具有 `st_nlink > 1`）上，确保本机降级或同机版本错配时老版本直接以 `ENOTSUP` 安全拒绝打开，独立化落盘完成后再原子清回 `0`（跨节点 `.so`/gRPC `prepare` 依赖存储层 `EMLINK` 保护）。只读打开和 `delete`（对只读 fd 加 `flock`）不受影响，不触发独立化。
- **写前独立化（`materialize_volume`）**：所有需要写共享基线的路径（`sync`、`shared-fallback`、`resize`、`check --fix`）都会先将硬链接独立成私有文件（`st_nlink == 1`）。优先通过 reflink / 服务端零拷贝（`FICLONE`，或基于 `SEEK_DATA`/`SEEK_HOLE` 跳过空洞的分段 `copy_file_range`——在非 reflink 文件系统上保持稀疏不写实、在 JuiceFS 上走服务端元数据克隆；底层均不支持时回退到跳过全零块的 1 MiB `pread`/`pwrite`）+ `fdatasync` 写入唯一临时文件 `.cubestor.materialize.<name>.<pid>.<seq>`（在 `list_volumes()` 中隐藏且禁止作为卷名创建，保留源文件权限），再在进程内发布锁（与 `remove_volume` 共用，不对共享基线 inode 加远程 `flock`，避免同基线子卷争抢远端锁）保护下复核 `(st_dev, st_ino)` 和 `st_nlink > 1` 后原子 `renameat` + 目录 `fsync`。对已经独立的卷（`st_nlink <= 1`）走 O(1) 幂等快速路径。
- **能力探测与自动降级**：`.so` 与 gRPC 服务端通过 `capabilities()` 的 `CUBESTOR_SHARED_CAP_FAST_CLONE`（`1 << 2`）能力位声明支持；老 `.so`、旧版 gRPC 服务端（返回 `Unimplemented` 并映射为 `ENOTSUP`）或以 `cubestor-shared-fs-grpc --fast-clone=false` 启动的服务端不宣称该位，客户端 `clone` 直接跳过 `link_volume` 退化为常规复制；其中 `--fast-clone=false` 服务端仍保留 `MaterializeVolume` 与 `EMLINK` 写保护，保证存量硬链接卷平稳独立化。运行时若遇到 `ENOTSUP` / `ENOSYS` / `EXDEV` / `EPERM` / `EACCES` / `EMLINK`（文件系统 `LINK_MAX` 上限），同样透明回退为常规复制。

**并发约束与运维注意事项**：

- **单写者归属约束**：POSIX 的 `renameat(tmp, name)` 是无条件覆盖语义，没有原子 CAS 替换。`materialize_volume` 与 `remove_volume` 通过进程内互斥锁把 `fstatat` 校验和 `renameat`/`unlinkat` 包裹在临界区内（覆盖同进程多线程与单点 gRPC 服务端 `cubestor-shared-fs-grpc`），并刻意不对共享基线 inode 加远程 `flock`（避免同一基线硬链接出的不同子卷互相串行抢远端锁）。同机离线操作由本地 `local/<name>` 的 `flock` 互斥；多机直挂共享目录时务必遵循 Cubestor「单卷单写者」原则，避免两台不同主机同时对同一个硬链接卷并发执行写/删。
- **无 CoW 共享存储 + `shared-fallback` 延迟**：若共享后端既不支持 `FICLONE` 也不支持服务端 `copy_file_range`，本地盘满触发 `shared-fallback` 时会对大卷同步整文件拷贝（`cubestord` 会记录独立化耗时并在 `>= 1000 ms` 时打 `warn`）。在此类存储上若依赖 `shared-fallback`，建议在服务端传 `cubestor-shared-fs-grpc --fast-clone=false` 或配置 `shared-fast-clone = false`。
- **新旧版本混部升级**：老版本 `cubestord`/`cubestorcli` 没有 `st_nlink > 1 -> EMLINK` 检查，滚动升级要求见 [upgrade.md](../operations/upgrade.md#卷格式兼容性)。

### sync

把本地层需要发布的块写入共享基线；`DELTA` 与「来自共享」块可跳过。基线上分配位图先于块映射落稳。成功后 shared 置 `FULL`，local 标已发布，不能再 sync，除非先 clone 新层。`mark-shared` 只改映射标记。local 后端的 `sync` 接受限速、不复制数据。

## 打开时核对什么

本地层与共享基线同时存在时，这些必须相等，否则拒绝：

- 块大小、每段块数、段数
- 第一段元数据偏移与一段元数据长度
- 日志预留长度、本地头位置
- 分段 0 的数据起点

字节序标记不符、版本超出 1、incompat 位不认识、块大小或分段布局非法，同样拒绝。

每个分段有自己的映射缓存，按块大小一页懒加载。分配位图按页装入。`alloc_loaded_pages` 从分段 0 起连续计数。第一段元数据映射在内存里，后面各段元数据直接写回文件。

## 扩容

`cubestorcli resize` 同时扩大本地层与共享基线。`cubestorcli local resize` 只扩大那一个文件。都只允许变大，新大小必须是块大小整数倍；卷正被打开时拒绝。

已有段的块数、元数据偏移与数据位置不变。新范围超过当前容量时，只把新段以稀疏空洞追加到末尾。头部更新 `virtual_size` 与段数。规则见 [volume-format.md](volume-format.md)。
