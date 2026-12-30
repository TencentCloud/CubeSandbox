# Sandbox Memory Optimization & Reclaim

In high-density deployments, a single host often runs hundreds or even thousands of sandboxes concurrently. To maximize host memory density without weakening isolation, CubeSandbox layers memory-saving mechanisms across **allocation, sharing, and live reclamation** (all active while sandboxes keep running):

| Stage | Mechanism | Default status | Key effect |
| --- | --- | --- | --- |
| **Boot & allocation** | **On-demand memory allocation** | Enabled by default | Allocates physical host pages only when touched, avoiding full upfront reservation |
| **Same-template scale** | **Template memory sharing & CoW** | Enabled by default | Sandboxes from the same template share read-only baseline pages and copy only on write |
| **Live free-page reclaim** | **Free Page Reporting** | **Enabled by default since v0.7.2** | Automatically returns guest-freed pages to the host so RSS drops after peaks |
| **Proactive cold-page reclaim** | **DAMON (`damon_reclaim`)** | Disabled by default (opt-in since v0.9.0) | Actively evicts long-idle cold Page Cache so it can be returned to the host |

> For sandboxes that stay completely idle for extended periods, pair these mechanisms with [Auto-Pause](./lifecycle.md) to persist VM memory to a snapshot and drop live physical memory usage to zero.

---

## 1. On-Demand Allocation & Template Memory Sharing (Enabled by Default)

Both mechanisms are built into the hypervisor memory layer and work **out of the box with zero configuration**, preventing sandboxes from consuming full memory upfront or duplicating identical baseline memory across instances.

### 1. On-demand memory allocation (Demand Paging)

- **How it works**: Whether cold-booting or restoring from a snapshot, the VMM maps guest RAM with `MAP_NORESERVE` and `prefault` disabled by default, so **it never pre-allocates the full configured memory size (such as 4 GiB) up front**. Physical host pages are allocated or faulted in from the snapshot only when guest processes actually touch them.
- **Expected effect**:
  - A sandbox configured with 4 GiB of RAM whose workload touches only 300 MiB consumes roughly 300 MiB of physical RAM on the host;
  - Eliminates full-memory load overhead at startup and provides the foundation for safe memory overcommit.

### 2. Template memory sharing & Copy-on-Write (CoW)

- **How it works**: Multiple sandboxes created from the same template snapshot all `mmap` the same read-only template memory snapshot file using **`MAP_PRIVATE`**:
  - **Shared read-only baseline**: Unmodified baseline pages (guest kernel, system libraries, Python/Node runtimes, pre-warmed application state) share the exact same host Page Cache frames — **no matter how many sandboxes from that template run on a node, the baseline memory is stored only once**.
  - **Copy-on-Write (CoW)**: Only when a sandbox writes to a baseline page does the host kernel allocate a private copy for that sandbox; all other sandboxes continue sharing the original page.
- **Expected effect**:
  - Preserves strict per-sandbox memory isolation while bounding each additional sandbox's memory footprint to **only the dirty pages it writes**;
  - Substantially reduces aggregate memory usage when running many concurrent sandboxes from the same template (such as code execution or parallel agent tasks).

---

## 2. Free Page Reporting (Enabled by Default)

On-demand allocation and sharing minimize memory spent at startup, but running sandboxes still face bursty workloads: builds or large file processing can push memory to a high peak, and even after guest processes release those allocations, the host VMM RSS would otherwise remain near the high-water mark. Free Page Reporting solves this.

### 1. Default behavior and version requirements

- **Enabled by default since v0.7.2**: CubeShim enables virtio-balloon `free_page_reporting` for all newly created sandboxes, and the official guest kernel builds include `CONFIG_VIRTIO_BALLOON` and `CONFIG_PAGE_REPORTING`.
- **Zero configuration**: Works automatically with no opt-in required (there is no toggle to disable it).
- **Existing templates**: Templates built prior to v0.7.2 preserve their older device topology in the VM snapshot and do not gain a balloon device on restore. Rebuild or run `tpl redo` on legacy templates to enable free page reporting.

### 2. Expected effect

- **Host RSS drops dynamically**: When guest processes free large temporary allocations (or exit), the VMM asynchronously returns those guest-free pages to the host while the sandbox stays running. Host memory usage scales back down with real sandbox usage without needing pause/resume.
- **Limitation**: Free Page Reporting **only returns pages already marked free** by the guest kernel. Cold file-backed data still sitting in the guest Page Cache is not actively evicted.

### 3. Tuning option (v0.9.0+)

By default, Linux reports free pages in large chunks (typically `MAX_ORDER`, such as 2 MiB or 4 MiB). Under memory fragmentation, smaller contiguous free blocks may not be reported.

To reclaim smaller free blocks more aggressively, lower `page_reporting.page_reporting_order` via `--kernel-cmdline-append` when building a template:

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

- `page_reporting_order=6` sets the minimum reported block size to `4 KiB × 2^6 = 256 KiB` (smaller orders reclaim more finely at a slight increase in reporting frequency).

### Guest PCP

The guest can retain free pages on per-CPU page lists (PCP) before returning them to the buddy allocator. Smaller lists may expose more pages for reporting and increase allocation overhead. No setting is added by default.

Pass one `--kernel-cmdline-append` per key to `cubemastercli tpl create-from-image`, for example `--kernel-cmdline-append sysctl.vm.percpu_pagelist_high_fraction=4096`. Ordinary sandbox creation and direct Cubelet requests use the same validation for the first container's `cube.vm.kernel.cmdline.append` JSON array. There is no additional PCP-specific permission check. Only the following sysctls are accepted, once each, with decimal digits only and no leading zeros.

| Guest parameter | Accepted values |
| --- | --- |
| `sysctl.vm.percpu_pagelist_high_fraction` | `0` or `8` through `2147483647` |
| `sysctl.vm.percpu_pagelist_auto_tune` | `0` or `1` |
| `sysctl.vm.percpu_pagelist_high_max` | `0` through `2147483647` pages |

A nonzero `high_fraction` fixes the per-zone `high_min` and `high_max` bounds and takes precedence over automatic tuning. Current `high` and `count` can temporarily exceed the new bounds. Omit `high_max` when `auto_tune=0`. Lowering `high_max` limits how far the high watermark can grow. It leaves the per-zone minimum unchanged.

Check guest kernel support for each key. After a cold boot, verify the values in `/proc/sys/vm/percpu_pagelist_*` and thresholds in `/proc/zoneinfo`. Memory restores retain captured settings. Rebuild the template to change them.

Before downgrading CubeMaster or Cubelet, switch new requests to templates without these keys. Older versions may reject saved requests during resume, restart, template rebuilds or replica backfill. Keep compatible validators available until you have handled affected running and paused instances and pending build jobs.

---

## 3. Proactive Cold-Page Reclaim with DAMON (`damon_reclaim`, Opt-In)

### 1. Stronger reclamation effect

Workloads like `pip`/`npm` installs, compilation, or large dataset reads leave behind large amounts of **Page Cache** that are never read again. As long as the guest has free memory, Linux keeps that cache around, leaving Free Page Reporting with nothing to return.

Enabling **Linux DAMON (Data Access MONitor)** runs a background kernel monitor inside the guest that identifies cold pages untouched longer than `min_age`, reclaims them from the Page Cache into the free list, and lets Free Page Reporting immediately return them to the host:

- **Expected effect**: For long-running sandboxes with heavy file I/O or package installs, host VMM RSS can drop much closer to the sandbox's active working set, significantly increasing host memory overcommit density.

### 2. How to configure (v0.9.0+)

Requires `CONFIG_DAMON_RECLAIM` in the guest kernel (enabled by default in official CubeSandbox 6.6 kernels). Pass `damon_reclaim.*` parameters via `--kernel-cmdline-append` on `cubemastercli tpl create-from-image` (commonly paired with a smaller `page_reporting_order`):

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

Commonly tuned `damon_reclaim` module parameters:

| Parameter | Purpose |
| --- | --- |
| `damon_reclaim.enabled=Y` | Enables DAMON cold-page reclamation |
| `damon_reclaim.min_age` | Minimum idle duration (in microseconds) before a page is treated as cold; smaller values reclaim more aggressively |
| `damon_reclaim.quota_ms` / `quota_sz` | Caps CPU time or bytes reclaimed per interval to smooth out overhead |
| `damon_reclaim.wmarks_high` / `wmarks_mid` / `wmarks_low` | Free-memory watermarks (per-mille) to pause/resume reclamation automatically |

> **When changes take effect**: Because a template stores a pre-warmed MicroVM memory snapshot, kernel command-line parameters are **baked into the template at build time** and inherited by every sandbox created from it. Upgrading components or changing parameters does not alter existing templates — rebuild or run `tpl redo` for changes to apply.

### 3. DAMON Monitor Region

#### Automatic configuration (recommended)

When a template specifies any `damon_reclaim.*` parameter and omits `monitor_region_start` and `monitor_region_end`, CubeSandbox automatically computes both bounds at template build time (and on any cold boot) to cover the guest's entire initial RAM.

On `x86_64`, guests larger than 3 GiB are split across the 3–4 GiB PCI hole, where Linux's built-in DAMON default would only monitor the single largest RAM segment. Automatic derivation spans the entire boot RAM so you do not need to calculate physical addresses manually.

#### Manual override for dynamic memory resize

Automatically derived bounds cover only the template's **initial boot memory**. If you use [Dynamic CPU, Memory & Rootfs Resize](./dynamic-cpu-memory-resize.md) (`maxMemory > memory`) and want DAMON to reclaim hotplugged memory as well, pass an explicit `monitor_region_start` / `monitor_region_end` pair:

- **Both bounds required together**: passing only `start` or only `end` is rejected.
- **Unit**: values are **guest physical byte addresses** (positive decimal or `0x`-prefixed integers with `start < end`, not MiB or page counts).
- **Accounting for the `x86_64` PCI hole**: on `x86_64`, hotplugged memory sits above the 3–4 GiB PCI hole (starting at `4 GiB` when boot RAM is `<= 3 GiB`, or aligned up to the next `128 MiB` boundary above boot RAM when boot RAM is `> 3 GiB`). For example, a `4 GiB` boot template scaled up to `8 GiB` (`--max-memory 8192`) reaches physical byte address `9 GiB` (`9663676416`), not `8 GiB`:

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

### 4. Side Effects and Trade-offs

Enabling DAMON trades a small amount of runtime overhead for higher host memory density:

- **Lower cache hit rate and re-read latency**: If cold Page Cache reclaimed by DAMON is later read again, the guest must fetch it back from disk/storage, increasing read tail latency and host IOPS. Setting `min_age` too low can cause cache thrashing.
- **Background guest CPU usage**: The guest `kdamond` thread periodically samples page accesses and runs reclamation. On CPU-constrained nodes, bound its budget with `quota_ms` / `quota_sz`.
- **Re-allocation page faults**: Pages returned to the host via Free Page Reporting incur fresh host allocation and EPT page faults the next time the sandbox writes to them, slightly increasing first-touch latency during sudden bursts.
- **Active anonymous memory is not reclaimed**: Because sandboxes have no swap by default, DAMON only reclaims file-backed pages (Page Cache) and cannot reclaim anonymous heap memory still held by running processes. To release all memory of an idle sandbox (including anonymous memory), use [auto-pause](./lifecycle.md).

**Recommendation**: Keep the default **on-demand allocation + template memory sharing + Free Page Reporting** for most workloads. Enable DAMON selectively on templates whose sandboxes stay running long-term with heavy file caches, and benchmark `min_age` and quota settings against your real traffic.
