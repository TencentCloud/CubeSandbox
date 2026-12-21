# 回收与回退

本地盘紧张时：删可丢的本地层，或把新写入改到共享基线。

回收只删除 overlay 的本地层。共享基线上的数据、分配位和物理块不会被回收：那些块可能仍被别的节点的映射指着，清掉就会让别人读到错的数据。local 后端没有这条路径，配置里出现 `reclaim*` 会报错。

本地缓存覆盖值随本地层一起删除，`sync` 不会把它们写入共享基线的缓存模板。只要基线仍在，[`prepare`](../operations/cubestorcli.md#prepare) 或 `attach` 自动重建本地层时默认采用原模板。如需恢复本机特有的设置，在挂载前将参数传给 `prepare`。

守护进程与 `cubestorcli reclaim` 使用同一套规则。删除前会重新打开文件（不跟随符号链接），取得排他锁，核对文件身份，再对照共享基线检查一遍。任何一点对不上就跳过 — 宁可漏删，也不删错一份还带着未发布写入的本地层。

## 级别

| 级别 | 做什么 |
| --- | --- |
| 0 | 不删。命令行上是试运行，只列出级别 1 / 2 会删的候选 |
| 1 | 删除共享基线里已经没有同名文件的本地层。基线不在了，这份本地层不能再给其他节点用，也没有另一份数据可对照 |
| 2 | 先做级别 1，再按 priority 从低到高删除带 `SYNCED` 或 `RECLAIMABLE` 标志（且共享基线为 `FULL`）的本地层，直到空闲空间达到 high。基线上已有完整副本，本地层以后可用 `prepare` 再做出来。这是默认 |

不会在级别 2 里被删的：

- 还没发布且不带 `RECLAIMABLE` 标志的本地层（上面的写入还没进共享基线）
- 带 `FALLBACK` 的卷（正在把新写入接到基线上）
- 正被设备打开的卷

守护进程按 `reclaim-interval` 秒跑一轮，默认 60，且必须 > 0。级别 0 时不启回收线程。

回收锁是本地目录里的 `.reclaim.lock`。发布与回收共用这把锁，避免一边发布一边把源文件删掉。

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
   - **进入 `shared_fallback`**：`enter_shared_fallback()` 显式清除 `RECLAIMABLE`。
   - **扩容（`cubestorcli resize`）**：拒绝带 `READONLY` 的卷；对可写卷扩容后自动清除 `RECLAIMABLE`。
   - **离线修复（`cubestorcli check --fix`）**：常规元数据修复不改动合法的 `READONLY | RECLAIMABLE`（避免只读缓存修完后永久无法回收）；仅在检测到非法标志位组合（如缺少 `READONLY` 或 local 后端带 `RECLAIMABLE`）时报告并清除 `RECLAIMABLE`。
5. **`clone` 不继承**：子卷不继承父卷的 `RECLAIMABLE` 或 `READONLY`。由于复制的本地层可能包含未发布的写入，`clone` 支持 `--readonly`，但不接受 `--reclaimable`。子卷自身 `sync` 成功后会自动设置这两个标记。

日志字段向后兼容：若 `sync_state == SYNCED` 仍输出 `reason=synced`；仅凭 `CUBESTOR_L_F_RECLAIMABLE` 满足条件时输出 `reason=reclaimable`。`0x8` 与 `0x10` 均属于本地兼容标志位，旧版本二进制会安全忽略。

## 水位

配置单位是 MiB。省略时：

- low = `max(1 GiB, min(文件系统容量 / 10, 5 GiB))`，并且抬到回退写入区间之上（至少是回退 low 的 2 倍；回退 high ≠ 0 时，回收 low 还要高于它）。
- high 默认是 low 的两倍。
- 显式写出的 high 必须大于 low，两者都不能是 0。

## 和空间不足回退的关系

回收和回退都是本地盘快满时的对策，但做的事不同。

**回退**发生在设备写路径上：本地可用空间降到 `shared-fallback-low`（默认 2048 MiB）及以下时，这一卷新的设备写入不再进本地层，改写到共享基线对应块；本地映射清成「没有这一块」，并打上 `FALLBACK`。空间涨回 `shared-fallback-high`（默认 4096 MiB）后，再恢复写本地。这是单节点磁盘告急时的退路，不是多写者协议——多个节点若同时因空间不足写同一份基线，会互相覆盖。

- 非 remap 卷进入回退前会将本地已加载的 `alloc_bitmap` 前缀合并到共享基线，防止基线分配出已被本地占用的块号。
- 带 `CUBESTOR_L_INCOMPAT_BLOCK_REMAP` 的卷使用独立懒加载的 `SharedAllocTrack` 跟踪共享基线位图，**不会**合并本地位图给共享基线，也**不会**清零本地 `alloc_loaded`；直写共享基线并清掉 `local_map[page]` 时会同步释放本地位图中对应的旧 `lblk` 槽位，避免反复进出回退造成本地块号泄漏。级别 2 回收同样会跳过带 `FALLBACK` 或无 `RECLAIMABLE` 标记的 `UNSYNCED` remap 卷，并在 `SYNCED` 或标记 `RECLAIMABLE`（且共享基线 `FULL`）时安全回收。

回退期间热路径打到共享存储，性能和稳定性都会大幅下降。生产环境要做好本地容量监控和管理，尽量不要进入回退；回退只当最后手段，不能当常态。

`shared-fallback-high = 0` 表示一超过 low 就恢复。`shared-fallback-low = 0` 且省略 high，或两个都写成 0，关闭回退。`low = 0` 同时把 `high` 写成正数会被拒绝。

**回收**不改写路径，只删已可丢掉的本地层文件，把空闲空间腾出来，尽量让写入继续留在本地。

```
正常写本地层
  → 空间下降到 reclaim-low → 回收已发布本地层
  → 达到 reclaim-high     → 停止本轮回收
  → 若仍降到 fallback-low → 新写入改到共享基线（回退）
  → 达到 fallback-high    → 恢复写本地
```

所以回收默认水位要高于回退区间：先腾本地，再不得已才回退。如果删完之后空闲还停在回退带里，新写入会马上再落到基线，回收就白做了。进入和退出用不同水位，也是避免空间在一条线附近抖动时反复切换。细节见 [overlay-backend.md](overlay-backend.md)。
