# Guest 内存回收配置

在高密度部署场景中，运行中的沙箱在经历内存峰值后，guest 内部已释放或长期不活跃的内存页可能仍占据宿主机内存。CubeSandbox 支持在构建模板时通过 `--kernel-cmdline-append` 调优 guest 侧内存回收参数，更及时地将闲置内存归还宿主机。

绝大多数常规模板不需要手动配置这些参数；仅当需要优化单机密度和宿主机内存利用率时再按需启用。

## 支持的参数组

`--kernel-cmdline-append` 可重复传入（格式为 `module.param` 或 `module.param=value`），目前支持以下两类 Linux 内核模块参数：

- `page_reporting.*`：调整 virtio-balloon 空闲页上报粒度（例如 `page_reporting.page_reporting_order=6` 表示最小上报块大小为 `4 KiB × 2^6 = 256 KiB`）。
- `damon_reclaim.*`：启用并调优基于 Linux DAMON 的冷页主动回收（要求 guest 内核已启用 `CONFIG_DAMON_RECLAIM`）。

## 配置方式

通过 `cubemastercli tpl create-from-image` 创建模板时传入 `--kernel-cmdline-append`：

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

由于模板包含预热后的 MicroVM 内存快照，这些内核参数会在**构建模板时固化到快照中**，之后从该模板创建的所有沙箱会自动继承。

> **存量模板升级说明**：升级集群组件不会自动修改历史模板快照中已固化的内核命令行。如需让新的参数或 DAMON 自动监控区间对旧模板生效，请重建模板（或执行 `tpl redo`）。

## DAMON 监控区间

### 自动配置（推荐）

当模板参数包含任意 `damon_reclaim.*` 且未手动指定 `monitor_region_start` 与 `monitor_region_end` 时，CubeSandbox 会在构建模板（以及任意冷启动）时自动计算这两个边界，覆盖模板的全部初始内存。

常规场景下无需手动计算物理地址——在 `x86_64` 上，对于大于 3 GiB 的模板，guest 内存会被 3–4 GiB 的 PCI 空洞切分为两段，Linux DAMON 默认只会监控其中最大的一段；自动配置会一并覆盖整段启动内存，避免漏掉另一侧的内存。

### 动态内存扩容场景的手动覆盖

自动计算的区间只覆盖模板的**初始启动内存**。如果模板启用了[动态调整 CPU 与内存](./dynamic-cpu-memory-resize.md)（模板配置了 `maxMemory > memory`，且创建沙箱时扩容了内存），恢复后热插拔进来的那部分内存会落在自动监控区间之外，DAMON 不会对其进行回收。

如需让 DAMON 同时覆盖热插拔内存，可显式传入 `monitor_region_start` 与 `monitor_region_end`：

- **必须成对设置**：只传 `start` 或只传 `end` 会被拒绝。
- **单位为 guest 物理字节地址**：必须为正整数（十进制或 `0x` 前缀）且满足 `start < end`，不是 MiB 也不是页数。
- **注意 `x86_64` PCI 空洞偏移**：在 `x86_64` 上，热插拔内存位于 3–4 GiB PCI 空洞之上（启动内存 `<= 3 GiB` 时从 `4 GiB` 起算；启动内存 `> 3 GiB` 时从启动内存末尾向上按 `128 MiB` 对齐处起算）。例如：`4 GiB` 启动内存、最高扩容至 `8 GiB`（`--max-memory 8192`）时，算上 1 GiB PCI 空洞，物理地址最高达到 `9 GiB`（`9663676416` 字节），而非 `8 GiB`：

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
