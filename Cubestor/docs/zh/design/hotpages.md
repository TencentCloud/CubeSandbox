# Hotpages 预加载设计

## 背景与目标

在冷节点（本地 overlay 与共享缓存覆盖率均为 0%）恢复大内存模板或快照时，`RestoreVm` 仅对内存块设备执行 `mmap`（`prefault = false`），Guest 在初次唤醒和首次 VSock Agent 握手期间会触发数千次基本串行的按需缺页中断。当底层共享存储（如对象存储上的 JuiceFS）读延迟为数十毫秒时，串行缺页会迅速拉高握手耗时甚至触发超时。

`hotpages` 在 Cubestor 层提供原生、与共享存储后端解耦的热页元数据存储与后台预加载能力：

- 仅拉取关键热页区间，而非整卷全量预热；
- 保持“一卷一文件”的 V1 卷模型（无伴生文件），兼容本地目录、JuiceFS 及 `.so` / gRPC `SharedStore` 插件；
- 提供 **显式预加载（调度/创建前）** 与 **`attach` 自动异步预加载（冷节点兜底）** 两个入口，共用一套后端预读线程池。

## 职责边界

- **热页采集（Producer）归上层**：精确的热页识别更贴近 VMM / 虚拟机内核（如 VMM `pagemap` 或 `userfaultfd` 采样结合 `Restore -> Handshake -> Ready` 生命周期），避免宿主机块设备 Page Cache 命中和内核 readahead 造成失真。
- **存储与预加载（Store & Consumer）归 Cubestor**：负责 V1 卷头存储、CLI 管理、`sync` / `prepare` / `clone` 透传以及后台并发预加载执行。

## V1 盘上格式

沿用 V1 的 `journal` / `DATA_VERIFY` 显式布局规范，在头部前缀正式划出独立 `hotpages` 区域：

```text
[ 全局头 (4 KiB) ]
[ 本地头 (4 KiB) ]
[ 日志预留区 (journal_size, 0 或 4 KiB 对齐) ]
[ Hotpages 区域 (hotpages_size, 0 或 4 KiB 对齐) ]
[ 前缀补齐 -> data_alignment (64 KiB) ]
[ 分段 0 元数据 (chunk_meta_offset) -> 分段 0 数据 ]
[ 分段 1 ... ]
```

### 全局头字段与标志

| 位置 | 字段 / 位 | 含义 |
| --- | --- | --- |
| `compat_features`（偏移 56） | `0x1` `CUBESTOR_COMPAT_HOTPAGES` | 声明卷格式含 `hotpages` 兼容区域；旧版本忽略未知 compat 位并按显式 `chunk_meta_offset` 正常定位所有分段 |
| 偏移 132（`u32`） | `hotpages_size` | `hotpages` 区域预留字节数（4 KiB 倍数，最大 16 MiB，0 表示无）；起点固定为 `local_header_begin + 4096 + journal_size` |
| `global_flags`（偏移 40） | `0x8` `CUBESTOR_G_F_HOTPAGES` | 卷级预读使能开关；仅在 `hotpages_size > 0` 且置有 `CUBESTOR_COMPAT_HOTPAGES` 时允许置位 |

双端一致性校验（`open`、`sync`、`resize`、`reclaim`）强制校验 `hotpages_size` 和 `CUBESTOR_COMPAT_HOTPAGES` 一致，但不强制要求两端 `CUBESTOR_G_F_HOTPAGES` 相同，以支持对共享基线独立启停预读而不影响已 `prepare` 的旧节点。

### 平铺条目格式（`HotpageEntry`）

`hotpages` 区域内直接平铺定长 8 字节 `HotpageEntry` 数组（无额外子头），末尾全 0 填充，读取时遇到首条 `block_count == 0` 即停止（全 0 区域为合法空表）：

| 偏移 | 类型 | 字段 | 说明 |
| --- | --- | --- | --- |
| 0 | `u32` | `start_block` | 0-based 逻辑块号（4 KiB 块最大覆盖 16 TiB） |
| 4 | `u16` | `block_count` | 连续逻辑块数（`1..=65535`，单条最大 256 MiB；`0` 为终止标记） |
| 6 | `u8` | `tier` | 优先级分层：`0` = 关键唤醒/握手页，`1` = 应用就绪页，`2` = 常规热页 |
| 7 | `u8` | `flags` | 单条预加载策略位掩码：`0` = 默认 copy-up 写回本地；`0x01` `NO_LOCAL_WRITE` = 仅读共享层热共享缓存，不写本地 XFS；其余位预留 |

64 KiB 区域可存放 **8,192** 条区间。写入（`hotpages set` / `import --hotpages-file`）时会对输入区间做块对齐、同 `(tier, flags)` 邻接合并（保持访问顺序），并按 `tier` 升序稳定排序落盘；运行时预读只需线性扫描 `0..N`，碰到 `entry.tier > max_tier` 即 O(1) 截断，无需排序。

## 预加载引擎（`PreloadPool`）

`OverlayBackend` 内部维护一个固定上限、懒启动的后台线程池（`cubestor-preload-*`，默认 4 线程，可配 1–64），被 NBD / NVMe / ublk 三种前端及控制套接字共用：

1. **分块并发执行**：将 `HotpageEntry` 拆为有界 chunk（最大 256 块 = 1 MiB），多个 worker 跨活跃任务轮转消费并复用各自 scratch 缓冲区。
2. **锁外远端读**：`Image.shared` 使用 `Arc<dyn SharedVolume>`；`preload_chunk` 仅在规划区间与本地 copy-up 的微秒级窗口内短暂持有 `Arc<ImageEntry>` 与锁，**阻塞的远端 `volume_read` 全程在 `self.img.inner` 锁外且不持有 `Arc<ImageEntry>` 执行**。
3. **跳过冗余与校验**：读共享层前跳过 `local_map` 已命中页与共享空洞；若开启 `DATA_VERIFY`，预读数据先校验 CRC32C 通过后再写入本地并标 `CUBESTOR_FROM_SHARED`。

## 两个入口与特殊场景处理

### 入口 1：`attach` 自动异步预加载（`hotpages-preload-auto`）

当配置 `hotpages-preload-auto = true` 且卷在 `open_session` 打开时满足：`shared` 存在、本地非 `FULL`、卷启用了 `CUBESTOR_G_F_HOTPAGES`、且 **`!img.follow`**，守护进程通过卷级原子状态 `preload_state` 去重并异步提交预加载任务，不阻塞 `attach`。

- **`FOLLOW` 子卷自动跳过**：`clone --follow true` 继承父卷布局与 `hotpages` 内容，但 `hotpages-preload-auto` 会自动跳过携带 `FOLLOW` 标记的子卷，避免同机多个沙箱克隆各自 copy-up 同一批父卷热页、造成空间放大并破坏 `FOLLOW` 页缓存共享。

### 入口 2：显式预加载（Control Socket / CLI）

通过 Unix 控制套接字提供三条命令：

- `PRELOAD <name> [max_tier=<N>] [wait=1]`：复用已打开的卷，或内部临时打开会话（不创建 `/dev/nvme*` / `/dev/nbd*` 块设备）执行预读；完成后立即释放临时会话。
- `PRELOAD_STATUS <name>`：返回 `state`（`idle`/`running`/`done`/`cancelled`/`failed`）、`total_blocks`、`done_blocks`、`loaded_blocks`、`skipped_blocks`、`elapsed_ms`。
- `PRELOAD_CANCEL <name>`：立即置位取消并释放临时会话锁。

### `detach`、`delete` 与 `reclaim` 联动

- **`detach`**：`image_release` 置位 `closing` 与 `cancel` 后，仅等待微秒级在途本地写入完成即关闭 `local_fd` 释放 `flock`，绝不等待慢远端读返回。
- **`delete`**：`cubestorcli delete` 遇到本地 `flock` 忙且配置了 Unix 控制套接字时，自动尝试发送 `PRELOAD_CANCEL` 取消纯预热会话后重试抢锁；若存在真实前端挂载则仍安全返回 `is in use`。
- **`reclaim` 与水位线**：预读每个 chunk 前检查本地磁盘 `fallback_low_bytes` 水位线；`reclaim` 刷新磁盘水位发现低水位时也会主动取消所有在途预读，避免预热触发 `shared_fallback`。

## 生命周期传播

- `create` / `import`：支持 `--hotpages-size SIZE`（`import` 另支持 `--hotpages-file`）；
- `hotpages set` / `clear` / `show`：随时写入、更新、清空或查看热页表（对已 `FULL` 发布的卷同步更新双端）；
- `sync`：将本地 `hotpages` 区域及 `CUBESTOR_G_F_HOTPAGES` 同步到共享基线；
- `prepare`：将共享基线的 `hotpages` 区域复制到本地前缀；
- `clone`：原样继承父卷的 `hotpages_size` 与热页内容（不改盘上布局）。

## 参考性能数据

在 `--release` 下使用 `cargo run --release --example bench_hotpages`（64 MiB overlay 卷，200 个离散 64 KiB 热区间 = 12.5 MiB，注入 15 ms / 40 ms 远端共享读 RTT，8 预读线程，`attach-auto` 模拟 600 ms `RestoreVm` 窗口）：

| 模式 | 远端 RTT | Guest 并发 | 创建前 Preload | Guest 读总耗时 | 平均读延迟 | p99 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| `baseline` | 15 ms | 1q | 0 ms | 3,041 ms | 15.20 ms | 15.19 ms |
| `attach-auto` | 15 ms | 1q | 0 ms | 2 ms | 0.01 ms | 0.02 ms |
| `explicit-preload` | 15 ms | 1q | 465 ms | 2 ms | 0.01 ms | 0.02 ms |
| `baseline` | 40 ms | 1q | 0 ms | 8,068 ms | 40.34 ms | 40.21 ms |
| `attach-auto` | 40 ms | 1q | 0 ms | 927 ms | 4.64 ms | 40.37 ms |
| `explicit-preload` | 40 ms | 1q | 1,161 ms | 2 ms | 0.01 ms | 0.02 ms |

热卷本地 4K 随机读隔离（4 线程）：空闲基线 `2,700,599 IOPS`（p99 `2.21 us`）；后台 4 线程持续预热冷卷期间 `2,256,999 IOPS`（p99 `2.48 us`）。
