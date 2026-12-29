# Snapshot and Restore

The goal for the snapshot/restore feature is to provide the user with the
ability to take a snapshot of a previously paused virtual machine. This
snapshot can be used as the base for creating new identical virtual machines,
without the need to boot them from scratch. The restore codepath takes the
snapshot and creates the exact same virtual machine, restoring the previously
saved states. The new virtual machine is restored in a paused state, as it was
before the snapshot was performed.

## Snapshot a Cloud Hypervisor VM

First thing, we must run a Cloud Hypervisor VM:

```bash
./cloud-hypervisor \
    --api-socket /tmp/cloud-hypervisor.sock \
    --cpus boot=4 \
    --memory size=4G \
    --kernel vmlinux \
    --cmdline "root=/dev/vda1 console=hvc0 rw" \
    --disk path=focal-server-cloudimg-amd64.raw
```

At any point in time when the VM is running, one might choose to pause it:

```bash
./ch-remote --api-socket=/tmp/cloud-hypervisor.sock pause
```

Once paused, the VM can be safely snapshot into the specified directory and
using the following command:

```bash
./ch-remote --api-socket=/tmp/cloud-hypervisor.sock snapshot file:///home/foo/snapshot
```

Given the directory was present on the system, the snapshot will succeed and
it should contain the following files:

```bash
ll /home/foo/snapshot/
total 4194536
drwxrwxr-x  2 foo bar       4096 Jul 22 11:50 ./
drwxr-xr-x 47 foo bar       4096 Jul 22 11:47 ../
-rw-------  1 foo bar       1084 Jul 22 11:19 config.json
-rw-------  1 foo bar 4294967296 Jul 22 11:19 memory-ranges
-rw-------  1 foo bar     217853 Jul 22 11:19 state.json
```

`config.json` contains the virtual machine configuration. It is used to create
a similar virtual machine with the correct amount of CPUs, RAM, and other
expected devices. It is stored in a human readable format so that it could be
modified between the snapshot and restore phases to achieve some very special
use cases. But for most cases, manually modifying the configuration should not
be needed.

`memory-ranges` stores the content of the guest RAM.

`state.json` contains the virtual machine state. It is used to restore each
component in the state it was left before the snapshot occurred.

## Restore a Cloud Hypervisor VM

Given that one has access to an existing snapshot in `/home/foo/snapshot`,
it is possible to create a new VM based on this snapshot with the following 
command:

```bash
./cloud-hypervisor \
    --api-socket /tmp/cloud-hypervisor.sock \
    --restore source_url=file:///home/foo/snapshot
```

Or using two different commands from two terminals:

```bash
# First terminal
./cloud-hypervisor --api-socket /tmp/cloud-hypervisor.sock

# Second terminal
./ch-remote --api-socket=/tmp/cloud-hypervisor.sock restore source_url=file:///home/foo/snapshot
```

Remember the VM is restored in a `paused` state, which was the VM's state when
it was snapshot. For this reason, one must explicitly `resume` the VM before to
start using it.

```bash
./ch-remote --api-socket=/tmp/cloud-hypervisor.sock resume
```

At this point, the VM is fully restored and is identical to the VM which was
snapshot earlier.

## Limitations

VFIO devices and Intel SGX are out of scope.

## Snapshot types

The `--snapshot-type` flag of the `snapshot` and `pause2snapshot` ch-remote
subcommands selects how guest RAM is captured. The other snapshot artifacts
(`config.json`, `state.json`) are unaffected.

| Type | What gets saved to `memory-ranges` | When to use |
|------|------------------------------------|-------------|
| `full` | Every byte of guest RAM. | First snapshot after VM start, or any time you need a legacy full sequential write. |
| `sparse-full` | Non-zero guest RAM chunks; unallocated pages and `>= 64 KiB` all-zero chunks are skipped on freshly zero-initialized targets (preserving `SEEK_DATA` baseline regions on restored `MAP_PRIVATE` VMs). | Standalone full snapshots without a reflink base (e.g. cold-booted / `fs-only` VMs) to avoid full-quota zero allocation. |
| `incremental` | Only pages modified since the base `MAP_PRIVATE` restore. Uses KVM manual dirty-log when THP is disabled (default `thp=off` via `PR_SET_THP_DISABLE`, or host `THP=[never]`) and supported; otherwise scans `/proc/self/pagemap` bit 61 (`PM_FILE`). | Cheap pause/incremental snapshot when a base file already exists. The set of saved pages monotonically grows over the VM's lifetime. |
| `soft-dirty` | Only the pages written **since the previous `soft-dirty` snapshot** (a true delta). Uses KVM manual dirty-log when THP is disabled and supported; otherwise uses `/proc/self/clear_refs` + pagemap bit 55. | Repeated incremental snapshots on a long-running VM, where most pages are not touched between cycles. |

### KVM manual dirty-log

- When THP is disabled (default `--memory thp=off` via `prctl(PR_SET_THP_DISABLE)`,
  or host `/sys/kernel/mm/transparent_hugepage/enabled` is `[never]`, with no
  hugepages) and the kernel supports `KVM_CAP_MANUAL_DIRTY_LOG_PROTECT2` (Linux
  5.2+ on x86_64 and ARM64), VMM automatically enables KVM dirty-page logging at
  VM init.
- `incremental` writes the accumulated dirty union since restore and skips
  `KVM_CLEAR_DIRTY_LOG` (no SPTE re-protection or TLB shootdown before VM teardown).
- `soft-dirty` writes only the pages dirtied since the previous cycle and calls
  `KVM_CLEAR_DIRTY_LOG` to re-arm tracking.
- `sparse-full` folds current dirty bits into the accumulated union and re-arms
  KVM dirty-log so the next `soft-dirty` commit (e.g. after memory hotplug)
  starts from a clean window while `incremental` keeps the full union since restore.
- Live migration (`send-migration`) is mutually exclusive with snapshot manual
  dirty-log: starting or stopping migration hands KVM dirty-log ownership to
  migration (calling `KVM_CLEAR_DIRTY_LOG` on each migration dirty pass so
  iterations converge) and falls back any future snapshots on the source VM to
  `pagemap_anon`.
- When THP is enabled (`thp=on` on `always`/`madvise` hosts, where eager KVM
  dirty-logging would split 2 MiB hugepages), or with hugetlbfs, `virtio-mem`
  zones, shared memory, external DMA / vhost-user devices (VFIO, vDPA, vfio-user,
  vhost-user-blk/net/fs), or kernels lacking the capability, VMM silently falls
  back to the `pagemap_anon` / `soft-dirty` paths below.

#### Tracking backend comparison

| Backend | Active when | Pause (`incremental`) scan | Multi-round Commit (`soft-dirty`) | Post-commit guest runtime |
|---------|-------------|----------------------------|-----------------------------------|---------------------------|
| **KVM manual dirty-log** | THP disabled (`thp=off` default or host `THP=[never]`), no hugepages, Linux 5.2+ | **O(1)** bitmap copy (~0.07 ms for 2 GiB RAM); skips re-protect & TLB flush | **O(dirty pages)** (~0.5 ms tracking for 32 MiB dirty); true per-round delta | **Zero read faults** on untouched resident pages; ~0% no-snapshot overhead (at most one write-protect fault per newly dirtied page per commit cycle; HVM with Intel EPT PML avoids write-protect faults via hardware logging) |
| **`pagemap_anon` / `soft-dirty`** (fallback) | `thp=on` on `always`/`madvise` host, hugepages, or kernel `< 5.2` | **O(total RAM)** `/proc/self/pagemap` scan (~5–13 ms for 2 GiB RAM) | **O(total RAM)** pagemap scan + `clear_refs(4)` (~21 ms for 2 GiB RAM) | `clear_refs(4)` zaps SPTEs via MMU notifier, causing heavy read/write refaults on untouched resident pages after commit |

#### ARM64 (`aarch64`) behavior

- **Without KVM manual dirty-log** (e.g. `thp=on` on `always`/`madvise` host or kernel `< 5.2`):
  mainline Linux ARM64 does not support `CONFIG_MEM_SOFT_DIRTY`, so `soft-dirty`
  commits silently degrade to `pagemap_anon` and rewrite all historically dirtied
  anonymous pages every round (no per-round delta, though without `clear_refs(4)`
  read-refault penalties).
- **With KVM manual dirty-log** (THP disabled, Linux 5.2+): unlocks true per-round
  deltas for `soft-dirty` commits on ARM64, avoids cross-core Stage-2 `TLBI`
  broadcasts on Pause, and sizes bitmaps by host `PAGE_SIZE` (4 KiB / 16 KiB / 64 KiB;
  a 2 GiB guest uses only a 4 KiB bitmap on 64 KiB kernels). On ARMv8.1+ CPUs with
  `FEAT_HAFDBS`, newer kernels can additionally leverage hardware Stage-2 DBM.

### Soft-dirty fallback details

- The first `soft-dirty` snapshot taken after VM start writes a full base
  image and arms the kernel tracker.
- Each subsequent `soft-dirty` snapshot writes only the pages whose PTE has
  been marked soft-dirty since the previous call, then re-arms the tracker.
- Requires the host kernel to be built with `CONFIG_MEM_SOFT_DIRTY=y`. On
  kernels without this support, `soft-dirty` requests are silently downgraded
  to the `incremental` (pagemap_anon) path and a debug log is emitted.
- A runtime failure of the `clear_refs` write (e.g. seccomp blocking it)
  also degrades subsequent snapshots to `incremental` for the rest of the
  VM's lifetime, with a warning log.

