# 本地空间回收

设备写入始终落在本地层。回收独立运行，不能保证为每次写入腾出足够空间。文件系统空间耗尽或超出本地配额时，写入可能返回 `ENOSPC` 或 `EDQUOT`。请同时监控这两项限制。

回收只删除 overlay 的本地层。共享基线上的数据、分配位和物理块不会被回收：那些块可能仍被别的节点的映射指着，清掉就会让别人读到错的数据。local 后端没有这条路径，配置里出现 `reclaim*` 会报错。

本地缓存覆盖值随本地层一起删除，`sync` 不会把它们写入共享基线的缓存模板。只要基线仍在，[`prepare`](../operations/cubestorcli.md#prepare) 或 `attach` 自动重建本地层时默认采用原模板。如需恢复本机特有的设置，在挂载前将参数传给 `prepare`。

守护进程与 `cubestorcli reclaim` 使用同一套文件校验规则。删除前会重新打开文件（不跟随符号链接），取得排他锁，核对文件身份，再对照共享基线检查一遍。任何一点对不上就跳过 — 宁可漏删，也不删错一份还带着未发布写入的本地层。

## 级别

| 级别 | 做什么 |
| --- | --- |
| 0 | 不删。命令行上是试运行，只列出级别 1 / 2 会删的候选 |
| 1 | 删除共享基线里已经没有同名文件的本地层。基线不在了，这份本地层不能再给其他节点用，也没有另一份数据可对照 |
| 2 | 先做级别 1，再按 priority 从低到高删除带 `SYNCED` 或 `RECLAIMABLE` 标志（且共享基线为 `FULL`）的本地层，直到空闲空间达到 high。基线上已有完整副本，本地层以后可用 `prepare` 再做出来。这是默认 |

`WRITE_ERROR_SEEN` 不改变回收资格。共享基线已删除的本地层仍按级别 1 处理；基线仍在时，级别 2 不会仅因写入失败就删除未发布的数据。

共享基线仍在时，级别 2 不会删除：

- 还没发布且不带 `RECLAIMABLE` 标志的本地层（上面的写入还没进共享基线）
- 带旧版 `FALLBACK` 标记的卷（级别 1 也会跳过）
- 正被设备打开的卷

守护进程按 `reclaim-interval` 秒跑一轮，默认 60，且必须 > 0。级别 0 时不启回收线程。

级别 2 下，回收线程在两轮扫描之间每秒调用一次 `statvfs()` 检查本地剩余空间，不遍历卷，也不访问共享存储。剩余空间低于 `reclaim-low` 时提前回收一次。定期回收照常执行，空间恢复到 `reclaim-high` 后才能再次触发提前回收。扫描耗时较长时，下一次检查会相应延后。

级别 2 启动时也会检查剩余空间。低于 `reclaim-low` 或检查失败时，该后端所有卷暂停新增 `shared-cache` 读缓存，直到剩余空间达到 `reclaim-high`。已有本地缓存命中和设备写入不受影响，已分配块的缓存批次可以继续完成。

NBD、NVMe 和 ublk 在读取和校验成功后先发送读应答，再由同一个 worker 使用应答缓冲区同步填充本地缓存。ublk 复用现有的批量提交机制，先向内核提交当前批次，再填充缓存，不等待新请求凑批。缓存写入仍占用 worker，可能影响后续请求的排队时间。

分配块、写入缓存数据或提交缓存元数据时遇到 `ENOSPC` 或 `EDQUOT` 不会改变已发送的读应答；级别 2 下还会暂停新增缓存。无法修复的元数据错误仍会触发卷隔离。读取源数据或校验本身的错误仍在应答前处理。

回收锁是本地目录里的 `.reclaim.lock`。发布与回收共用这把锁，避免一边发布一边把源文件删掉。overlay 守护进程启动时会尝试预建该文件，不加锁、不截断已有内容，避免满盘后才申请 inode。级别 0 也会预建。预建失败只记录警告，不保证满盘时仍能创建锁文件。

使用内置目录后端时，守护进程在启动时记录 `shared-dir` 的文件系统类型和挂载点状态，在获取 `.reclaim.lock` 前校验。非 FUSE 目录（包括 XFS 上的普通子目录）的设备号和目录 inode 必须与启动时一致。FUSE 重新挂载时允许这两项变化。挂载指纹不能区分不同的 JuiceFS 卷，启动和重挂时仍需确保挂载的是目标存储。

在把 `ENOENT` 判定为共享文件缺失或依据 `FULL` 基线淘汰本地副本前，守护进程和 CLI 都会确认当前路径仍指向本轮打开的目录，核对挂载 ID（可获取时）、设备号和目录 inode。不一致就中止本轮回收。

守护进程级别 1 删除 orphan 前，要求共享文件持续缺失满 `reclaim-orphan-grace` 秒（默认 `600`，`0` 关闭观察期）。检测到挂载故障或重挂时重新计时，即使重挂发生在两次正常扫描之间也一样。级别 2 淘汰已同步或可回收卷不受此延迟影响。手动执行 `cubestorcli reclaim` 不使用守护进程的启动指纹和观察期。

priority 越大越晚被级别 2 选中。`temporary` / `snapshot` / `checkpoint` / `template` / `image` 只是创建时把 priority 写成 0 / 10 / 20 / 30 / 40。

## `RECLAIMABLE` 与 `READONLY` 本地策略标记

级别 2 回收判定本地层可释放的条件为：`sync_state == SYNCED` **或** `local_flags` 同时置有 `CUBESTOR_L_F_RECLAIMABLE`（`0x8`）与 `CUBESTOR_L_F_READONLY`（`0x10`），且同名共享基线存在、带有 `CUBESTOR_G_F_FULL` 并通过全部安全校验（几何兼容、无 `FALLBACK`、无 `follow` 环、成功拿到排他锁；带 `follow` 子卷的父卷会按 `dynamic_priority` 排在子卷之后回收）。**可写卷不允许携带 `RECLAIMABLE`**。

`CUBESTOR_L_F_READONLY`（`0x10`）提供卷级只读保护：数据面在 `device_writes_closed()` 拒绝所有设备写入（返回 `EROFS`），并通过 `Session::info().writable = false` 让 NBD / NVMe / ublk 前端对外通告只读，同时**保持 `shared -> local` 的 `shared-cache` 读缓存 copy-up 正常工作**。

典型分工与生命周期：

1. **自动置位（`sync` / overlay `import`）**：发布完成后，源节点本地层同时获得 `SYNCED`、`CUBESTOR_L_F_RECLAIMABLE` 与 `CUBESTOR_L_F_READONLY`（`SYNCED` 自身仍保持已发布不可写语义；同时置 `READONLY` 使源节点与跨节点只读缓存呈现一致的策略标记）。
2. **控制面显式打标（`attach` / `prepare` / `set-local-flags` / `clear-local-flags`）**：普通 `prepare` 默认不自动打 `RECLAIMABLE` 或 `READONLY`；挂载跨节点只读缓存（如共享 OS `image`、跨节点只读 `template`/`snapshot`/`checkpoint` 父卷与内存卷）时优先使用 `cubestorcli attach --readonly --reclaimable`，由 `cubestord` 持有排他文件锁后再落盘 `READONLY | RECLAIMABLE`（避免 `prepare` 到 `attach` 之间与后台 `reclaim` 发生竞态）。离线物化仍可使用 `prepare --readonly --reclaimable`（单独传 `--reclaimable` 会被拒绝；若卷仍带 `RECLAIMABLE`，单独执行 `clear-local-flags --readonly` 也会被拒绝，需一并传 `--reclaimable`）。`set-local-flags` / `clear-local-flags` 仅开放 `--readonly` / `--reclaimable`，不暴露内部位 `follow`/`delta`/`fallback`。
3. **读操作与 `shared-cache` copy-up 保持不变**：缓存共享基线的干净数据块到本地层（`CUBESTOR_FROM_SHARED`）不产生未发布写入，不会清除 `RECLAIMABLE` 或 `READONLY`。
4. **发生未发布本地变更时自动清除 `RECLAIMABLE`**：
   - **首次设备写**（`pwrite` / `write_zeroes`）：对未标 `READONLY` 的可写卷，`stamp_device_write()` 会立刻清除内存与本地头映射中的 `RECLAIMABLE` 并置 `flags_dirty` 刷盘落盘。
   - **扩容（`cubestorcli resize`）**：拒绝带 `READONLY` 的卷；对可写卷扩容后自动清除 `RECLAIMABLE`。
   - **离线修复（`cubestorcli check --fix`）**：常规元数据修复不改动合法的 `READONLY | RECLAIMABLE`（避免只读缓存修完后永久无法回收）；仅在检测到非法标志位组合（如缺少 `READONLY` 或 local 后端带 `RECLAIMABLE`）时报告并清除 `RECLAIMABLE`。
5. **`clone` 不继承**：子卷不继承父卷的 `RECLAIMABLE` 或 `READONLY`。由于复制的本地层可能包含未发布的写入，`clone` 支持 `--readonly`，但不接受 `--reclaimable`。子卷自身 `sync` 成功后会自动设置这两个标记。

日志字段向后兼容：若 `sync_state == SYNCED` 仍输出 `reason=synced`；仅凭 `CUBESTOR_L_F_RECLAIMABLE` 满足条件时输出 `reason=reclaimable`。`0x8` 与 `0x10` 均属于本地兼容标志位，旧版本二进制会安全忽略。

## 水位

级别 2 在可用空间低于 `reclaim-low` 时开始淘汰符合条件的本地副本，达到 `reclaim-high` 或没有候选卷时停止。水位以 MiB 为单位，须满足 `0 < low < high`。两项均未配置时，默认水位为本地文件系统容量的 20% 和 40%，小容量文件系统按以下规则调整：

- `low = min(max(本地文件系统容量 / 5, 1 GiB), 本地文件系统容量 / 4)`
- `high = 2 * low`

默认 `low` 上限为总容量的 25%（对应 `high` 不超过 50%），使容量小于 4 GiB 的本地卷也能回到 `reclaim-high` 并恢复 `shared-cache` 填充。如果 `local-dir` 受到小于底层文件系统容量的目录配额限制，请显式配置 `reclaim-low` 和 `reclaim-high`。

Helm 和 one-click 默认将两项留空。`cubestord` 只推导未配置的水位，不调整显式值。启用级别 2 时，启动前通过 `statvfs(local-dir)` 获取文件系统总容量（`f_blocks * f_frsize`）。如果不满足 `0 < low < high < 总容量`，守护进程会报错并拒绝启动。

- 只配置 `high`：为保持升级兼容，仍按总容量的 10% 计算 `low`，上下限同上。若结果不低于 `high`，则取 `high` 的一半。例如，1 TiB 磁盘只指定高水位 100 GiB 时，低水位为 50 GiB。
- 只配置 `low`：`high` 默认为 `low` 的两倍。若结果达到或超过总容量，则取 `low` 与总容量的中点。例如，100 GiB 磁盘只指定低水位 60 GiB 时，高水位为 80 GiB。

手动执行 `cubestorcli reclaim` 仍要求 `0 < low < high`，但允许显式指定超过总容量的水位，以便一次性回收所有符合条件的副本。执行前请先用 `--level 0` 预览候选卷。详见[配置说明](../operations/configuration.md)。

## Emergency

回收只能删除符合条件的本地副本。如果卷都在使用或仍有未发布数据，回收可能腾不出空间。Emergency 独立于回收运行，目的是减少非必要分配，并在快照确认前尽早发现本地落盘错误。它不删除卷，也不主动清理已有读缓存。

`local` 和 `overlay`（包括 `reclaim = 0/1`）默认都启用监测。`local-space-emergency-threshold` 以整数 MiB 配置，省略时按总容量的 5% 计算；级别 2 下默认值还受实际 `reclaim-low / 4` 限制。正值必须小于总容量，级别 2 下还必须严格小于 `reclaim-low`。设为 `0` 只关闭 Emergency，不关闭回收或 `WRITE_ERROR_SEEN` 检查。

守护进程在启动时、之后约每秒对本地目录调用 `fstatvfs`，按 `f_bavail * f_frsize` 计算可用字节数，不在每次写入时查询。首次探测失败会拒绝启动。运行中可用空间低于阈值或探测失败时进入 Emergency；探测成功且可用空间达到同一阈值时退出。没有单独的恢复水位，阈值附近可能反复切换。

例如，100 GiB 的 overlay 文件系统使用级别 2 和默认水位时：

1. 可用空间降到 20 GiB 以下，回收线程暂停新读缓存填充并尝试回收。
2. 降到 5 GiB 以下，Emergency 暂停预分配、尝试释放未用的预分配块，受管设备的轻量刷新额外等待本地落盘。
3. 回升到 5 GiB，退出 Emergency，允许预分配。若级别 2 已暂停读缓存填充，须回升到 40 GiB 才恢复填充。两个线程独立采样，突发写入时不保证触发顺序。

用 [`cubestorcli stats --source backend`](../operations/cubestorcli.md#stats) 区分两种暂停状态。读写、快照和控制请求的性能影响及错误卷处置见[设计限制](constraints.md#emergency)。

## 升级带 `FALLBACK` 标记的旧卷

旧版本可能将部分数据块直接写入共享基线。升级后，[overlay 读路径](overlay-backend.md)仍按原映射读取，包括只存在于共享基线的块。以可写方式打开卷时会清除旧的 `FALLBACK` 标记，不迁移数据。标记仍在时，回收会跳过该卷。新写入留在本地，直到通过 `cubestorcli sync` 显式发布。
