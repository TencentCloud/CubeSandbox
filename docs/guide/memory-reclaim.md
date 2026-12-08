# Guest Memory Reclaim

In high-density deployments, running sandboxes often keep freed or cold memory mapped in the guest even after a burst finishes. CubeSandbox allows operators to tune guest-side memory reclaim per template through `--kernel-cmdline-append` so unused guest pages can be returned to the host more effectively.

Most templates do not need custom memory-reclaim parameters. Configure them only when you want to optimize host memory utilization for specific workloads.

## Supported Parameter Groups

`--kernel-cmdline-append` accepts two Linux kernel module parameter namespaces (repeatable, formatted as `module.param` or `module.param=value`):

- `page_reporting.*` — tunes virtio-balloon free page reporting granularity (for example, `page_reporting.page_reporting_order=6` sets the minimum reported block size to `4 KiB × 2^6 = 256 KiB`).
- `damon_reclaim.*` — enables and tunes Linux DAMON-based proactive cold-page reclamation (`CONFIG_DAMON_RECLAIM` must be enabled in the guest kernel).

## Configuring a Template

Pass `--kernel-cmdline-append` when creating a template with `cubemastercli tpl create-from-image`:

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

Because a template stores a pre-warmed MicroVM memory snapshot, kernel parameters are **baked into the template at build time** and inherited automatically by every sandbox restored from it.

> **Upgrading existing templates**: Upgrading cluster components does not retroactively change the kernel command line inside previously built template snapshots. Rebuild (or `tpl redo`) existing templates for updated parameters or automatic DAMON region derivation to take effect.

## DAMON Monitor Region

### Automatic Configuration (Recommended)

When a template includes any `damon_reclaim.*` parameter and omits `monitor_region_start` and `monitor_region_end`, CubeSandbox automatically sets both bounds at template build time (and on any cold boot) to cover the guest's entire initial RAM.

You do not need to calculate memory addresses manually — this also handles guests larger than 3 GiB on `x86_64`, where guest RAM is split across the 3–4 GiB PCI hole and Linux's built-in DAMON default would otherwise monitor only the single largest RAM block.

### Manual Override for Dynamic Memory Resize

The automatically derived range covers only the template's **initial boot memory**. If you use [Dynamic CPU & Memory Resize](./dynamic-cpu-memory-resize.md) — declaring `maxMemory > memory` on the template and scaling sandbox memory up at creation time — memory hotplugged after restore falls outside the derived range and will not be reclaimed by DAMON.

To include hotplugged memory, pass an explicit `monitor_region_start` / `monitor_region_end` pair:

- **Both bounds are required together**: passing only `start` or only `end` is rejected.
- **Unit**: values are **guest physical byte addresses** (positive decimal or `0x`-prefixed integers with `start < end`, not MiB or page counts).
- **Accounting for the `x86_64` PCI hole**: on `x86_64`, hotplugged memory is placed above the 3–4 GiB PCI hole (starting at `4 GiB` when boot RAM is `<= 3 GiB`, or aligned up to the next `128 MiB` boundary above boot RAM when boot RAM is `> 3 GiB`). For example, a `4 GiB` boot template scaled up by `4 GiB` (`maxMemory = 8192`) spans physical addresses up to `9 GiB` (`9663676416` bytes), not `8 GiB`:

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
