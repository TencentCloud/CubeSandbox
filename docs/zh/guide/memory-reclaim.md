# 沙箱内存节省与回收

在高密度部署场景下，一台宿主机往往需要同时承载数百甚至上千个沙箱。为了在保证强隔离的前提下最大化单机内存利用率，CubeSandbox 从**分配、共享、回收**三个环节构建了一套完整的内存节省机制（均无需暂停沙箱即可在运行态生效）：

| 阶段 | 策略 | 默认状态 | 核心效果 |
| --- | --- | --- | --- |
| **创建与分配** | **内存按需申请** | 默认开启 | 仅在实际访问内存页时分配物理内存，不预占整块规格 |
| **同模板并发** | **模板内存共享与写时复制（CoW）** | 默认开启 | 同模板沙箱共享只读基线内存页，仅写入时分配私有页 |
| **运行中回收** | **Free Page Reporting** | **v0.7.2 起默认开启** | Guest 释放的空闲页自动归还宿主机，RSS 随峰值回落 |
| **深度冷页回收** | **DAMON（`damon_reclaim`）** | 默认关闭（v0.9.0+ 按需开启） | 主动回收长期未访问的冷 Page Cache，再归还宿主机 |

> 如果沙箱进入长期完全空闲状态，还可配合[自动暂停（Auto-Pause）](./lifecycle.md)将整机内存落盘为快照，使运行态物理内存占用直接降为 0。

---

## 一、内存按需申请与模板内存共享（默认开启）

这两项能力由底层 Hypervisor 内存管理默认提供，**开箱即用、无需额外配置**，主要解决“启动即占满”和“多沙箱重复占用基线内存”的问题。

### 1. 内存按需申请（Demand Paging）

- **机制**：无论是冷启动沙箱还是从快照恢复，VMM 默认以 `MAP_NORESERVE` 且关闭 `prefault` 的方式建立 Guest 内存的虚拟地址映射，**不会在创建时一次性把全部规格内存（例如 4 GiB）预先分配成物理内存**。只有当沙箱内进程实际读写到某一页、触发缺页异常（Page Fault）时，宿主机才按需分配物理页或从快照加载对应页。
- **预期效果**：
  - 给沙箱配置了 4 GiB 规格，但实际工作负载只触碰了 300 MiB 时，宿主机上就只消耗约 300 MiB 物理内存；
  - 既避免了启动阶段加载全量内存的耗时，也为单机内存超卖提供了基础。

### 2. 模板内存共享与写时复制（Copy-on-Write）

- **机制**：基于同一个模板快照创建的多个沙箱，在恢复时都会以 **`MAP_PRIVATE`** 方式直接 `mmap` 映射到同一份只读模板内存快照文件上：
  - **只读页共享**：所有沙箱读取未修改的基线内存（例如 Guest 内核、系统基础库、Python/Node 运行时、预热好的应用常驻数据）时，在宿主机上共享同一份内核 Page Cache 物理页，**同节点无论并发启动多少个同模板沙箱，这部分基线内存只占一份**。
  - **写时复制（CoW）**：只有当某个沙箱向某个基线页发起写入时，宿主机内核才会为该沙箱单独拷贝出一页私有匿名页；其余沙箱继续共享原页。
- **预期效果**：
  - 在保证沙箱间严格内存隔离的同时，每个新沙箱在宿主机上的增量内存严格收敛到**自身实际修改过的脏页（dirty pages）**；
  - 同节点高并发运行同模板沙箱（如代码执行、Agent 批量任务）时，可大幅节省基线内存开销。

---

## 二、Free Page Reporting：空闲页自动回收（默认开启）

按需申请与共享解决了“启动和分配时少占”，但运行中的沙箱常出现“峰值高、稳态低”的情况——例如编译或大文件处理曾把内存推到高水位，任务结束后即使沙箱内进程已经释放内存，宿主机上对应的 VMM 进程 RSS 仍会停留在高水位。Free Page Reporting 专门用来解决这一问题。

### 1. 默认行为与版本要求

- **v0.7.2 起默认开启**：CubeShim 为新建沙箱默认启用 virtio-balloon 的 `free_page_reporting`，官方 Guest 内核也默认内置了 `CONFIG_VIRTIO_BALLOON` 与 `CONFIG_PAGE_REPORTING`。
- **开箱即用、无需开关**：无须额外配置即可生效，目前也不提供关闭开关。
- **存量旧模板升级注意**：在 v0.7.2 之前构建的模板快照里保存的是旧设备拓扑，恢复后不会自动获得 balloon 设备；如需对旧模板生效，请重建模板或执行 `tpl redo`。

### 2. 预期效果

- **动态回落宿主机 RSS**：沙箱内进程申请大块内存并在任务结束后释放（或进程退出），这些已被 Guest 内核标记为空闲（Free）的物理页会由 VMM 异步归还宿主机，节点内存占用随沙箱真实用量动态下降，无需通过 pause/resume 释放内存。
- **边界**：Free Page Reporting **只归还已经空闲的页**，不会主动清理仍在 Page Cache（文件缓存）中、只是长时间不再读取的冷数据。

### 3. 可配置项（v0.9.0+）

Linux 内核默认的页上报粒度较大（通常为 `MAX_ORDER`，如 2 MiB / 4 MiB），当 Guest 内存碎片化较严重时，较小块的空闲页无法凑整上报。

如需提高小块空闲页的回收率，可在构建模板时通过 `--kernel-cmdline-append` 调小 `page_reporting.page_reporting_order`：

```bash
cubemastercli tpl create-from-image \
  --image     ghcr.io/tencentcloud/cubesandbox-base:latest \
  --writable-layer-size 1G \
  --memory    4096 \
  --expose-port 49983 \
  --probe 49983 \
  --probe-path /health \
  --kernel-cmdline-append page_reporting.page_reporting_order=6
```

- `page_reporting_order=6` 表示最小上报块大小为 `4 KiB × 2^6 = 256 KiB`（值越小回收越积极，但上报频次会略有上升）。

### Guest PCP

Guest 可将空闲页暂存在每 CPU 空闲页链表（PCP）中，再归还伙伴分配器。缩小链表可能让更多空闲页参与上报，也可能增加分配开销。默认不追加任何配置。

执行 `cubemastercli tpl create-from-image` 时，每个参数使用一次 `--kernel-cmdline-append`，例如 `--kernel-cmdline-append sysctl.vm.percpu_pagelist_high_fraction=4096`。普通创建和直连 Cubelet 时，首个容器的 `cube.vm.kernel.cmdline.append` JSON 数组也遵循同一校验规则，没有新增 PCP 专项权限检查。只允许以下三个 sysctl，每个键最多出现一次，值仅接受无前导零的十进制数字。

| Guest 参数 | 允许值 |
| --- | --- |
| `sysctl.vm.percpu_pagelist_high_fraction` | `0` 或 `8` 至 `2147483647` |
| `sysctl.vm.percpu_pagelist_auto_tune` | `0` 或 `1` |
| `sysctl.vm.percpu_pagelist_high_max` | `0` 至 `2147483647` 页 |

非零 `high_fraction` 按内存域固定 `high_min` 和 `high_max`，优先于自动调节。当前 `high` 和 `count` 可能暂时高于新上限。`auto_tune=0` 时禁止传入 `high_max`。调低 `high_max` 可限制高水位的增长，空闲时各区的高水位下限保持不变。

先确认 Guest 内核支持相应参数。冷启动后检查 `/proc/sys/vm/percpu_pagelist_*` 的值和 `/proc/zoneinfo` 的阈值。内存快照恢复保留采集时的配置，修改参数需要重建模板。

降级 CubeMaster 或 Cubelet 前，先将新请求切回不含这些参数的模板。旧版本可能拒绝带新参数的恢复、重启、重建或补副本请求。保留兼容的校验组件，直到相关运行中和已暂停的实例、待重放的构建任务均已处理。

---

## 三、DAMON 冷页主动回收（`damon_reclaim`，按需开启）

### 1. 更强的回收效果

许多工作负载（如 `pip`/`npm` 装包、代码编译、读取大数据集）会在 Guest 内留下大量后续不再访问的 **Page Cache**。只要 Guest 自身剩余内存充足，Linux 不会主动丢弃这些缓存，Free Page Reporting 也就无页可报。

开启 **Linux DAMON（Data Access MONitor）** 后，Guest 内核后台线程会持续监测内存访问热度，主动把超过阈值时间未访问的**冷页**从缓存回收为空闲页，随后立即由 Free Page Reporting 归还宿主机：

- **预期效果**：在“突发读写 / 装包后长期常驻”的沙箱中，宿主机 VMM RSS 可进一步压低到仅接近当前活跃工作集大小，显著提升单机超卖密度。

### 2. 如何配置（v0.9.0+）

要求 Guest 内核开启 `CONFIG_DAMON_RECLAIM`（CubeSandbox 官方发布的 6.6 内核已默认编入）。通过 `cubemastercli tpl create-from-image` 的 `--kernel-cmdline-append` 传入 `damon_reclaim.*` 参数（通常建议与 `page_reporting_order` 配合使用）：

```bash
cubemastercli tpl create-from-image \
  --image     ghcr.io/tencentcloud/cubesandbox-base:latest \
  --writable-layer-size 1G \
  --memory    4096 \
  --expose-port 49983 \
  --probe 49983 \
  --probe-path /health \
  --kernel-cmdline-append page_reporting.page_reporting_order=6 \
  --kernel-cmdline-append damon_reclaim.enabled=Y \
  --kernel-cmdline-append damon_reclaim.min_age=1000000
```

常用参数说明（均为 Linux `damon_reclaim` 原生模块参数）：

| 参数 | 作用 |
| --- | --- |
| `damon_reclaim.enabled=Y` | 启用 DAMON 冷页回收 |
| `damon_reclaim.min_age` | 判定为“冷页”的最短未访问时长（单位：微秒；数值越小回收越激进） |
| `damon_reclaim.quota_ms` / `quota_sz` | 限制单个采样周期内回收消耗的 CPU 时间或字节上限，用于平抑抖动 |
| `damon_reclaim.wmarks_high` / `wmarks_mid` / `wmarks_low` | 按 Guest 空闲内存水位（千分比）自动启停回收 |

> **参数生效时机**：模板包含预热后的 MicroVM 内存快照，内核命令行会在**构建模板时固化到快照中**，之后从该模板创建的所有沙箱自动继承。升级组件或修改参数不会影响历史模板，需重建模板或执行 `tpl redo`。

### 3. DAMON 监控区间

#### 自动配置（推荐）

只要模板参数中包含任意 `damon_reclaim.*` 且未手动指定区间，CubeSandbox 会在构建模板（及任意冷启动）时自动计算 `monitor_region_start` 与 `monitor_region_end`，覆盖模板全部初始内存。

在 `x86_64` 上，大于 3 GiB 的沙箱内存会被 3–4 GiB 的 PCI 空洞切分为两段，Linux DAMON 默认只会监控其中最大的一段；自动配置会一并覆盖整段初始内存，常规场景无需手动换算地址。

#### 配合动态内存扩容时的手动覆盖

自动区间只覆盖模板的**初始启动内存**。如果模板启用了[动态调整 CPU、内存与 Rootfs](./dynamic-cpu-memory-resize.md)（`maxMemory > memory`）且希望 DAMON 同时回收热插拔扩容的内存，需成对显式传入 `monitor_region_start` 与 `monitor_region_end`：

- **必须成对设置**：只传 `start` 或只传 `end` 会被拒绝。
- **单位为 guest 物理字节地址**：必须为正整数（十进制或 `0x` 前缀）且满足 `start < end`，不是 MiB 或页数。
- **注意 `x86_64` PCI 空洞偏移**：`x86_64` 上热插拔内存位于 3–4 GiB PCI 空洞之上（启动内存 `<= 3 GiB` 时从 `4 GiB` 起算；启动内存 `> 3 GiB` 时从启动内存末尾向上按 `128 MiB` 对齐处起算）。例如：`4 GiB` 启动内存、最高扩容至 `8 GiB`（`--max-memory 8192`）时，算上 1 GiB PCI 空洞，物理地址最高达到 `9 GiB`（`9663676416` 字节），而非 `8 GiB`：

```bash
cubemastercli tpl create-from-image \
  --image     ghcr.io/tencentcloud/cubesandbox-base:latest \
  --writable-layer-size 1G \
  --memory    4096 \
  --max-memory 8192 \
  --expose-port 49983 \
  --probe 49983 \
  --probe-path /health \
  --kernel-cmdline-append damon_reclaim.enabled=Y \
  --kernel-cmdline-append damon_reclaim.monitor_region_start=4096 \
  --kernel-cmdline-append damon_reclaim.monitor_region_end=9663676416
```

### 4. 相关副作用与使用建议

开启 DAMON 属于“以少量性能开销换取更高内存密度”，需注意以下权衡：

- **缓存失效与二次读取延迟上升**：被 DAMON 回收的冷 Page Cache 如果后续再次被读取，会重新走磁盘/存储 I/O，增加读取延迟和宿主机 IOPS 压力。`min_age` 设置过小容易引发“刚缓存就被回收”的抖动（thrashing）。
- **额外的后台 CPU 开销**：Guest 内的 `kdamond` 内核线程会周期性采样内存访问并执行页回收。在 CPU 高度密集的节点上建议配合 `quota_ms` / `quota_sz` 限制回收速率。
- **再次写入时的缺页延迟**：通过 Free Page Reporting 归还宿主机的内存，在沙箱下次重新分配写入时会触发宿主机重新分配物理页与 EPT 缺页，短时突增负载的首次分配延迟会略有增加。
- **不回收进程仍在持有的匿名内存**：沙箱默认不开启 swap，DAMON 只能回收文件页（Page Cache），无法回收进程堆里尚未释放的匿名内存；若需彻底释放长期空闲沙箱的全部内存（含进程匿名内存），请使用[自动暂停](./lifecycle.md)。

**选型建议**：绝大多数场景保持默认的**按需申请 + 模板共享 + Free Page Reporting** 即可；仅当业务沙箱需要长期在线、文件缓存占用显著且希望进一步压低宿主机内存水位时，再按需为对应模板开启 DAMON 并结合实际负载压测调整 `min_age` 与配额参数。
