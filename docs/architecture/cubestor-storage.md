---
aside: false
---

# Cubestor Cross-Node Storage Architecture

This page describes CubeSandbox's Cubestor cross-node storage design, with a focus on how the component plugs into CubeSandbox's control plane.

## Background

CubeSandbox already ships two storage solutions, each with a clear boundary:

- **Local XFS storage**: relies on `FICLONE` (reflink) for constant-time clones and extremely low local read/write latency, but every file stays on a single host's data disk, so sandboxes cannot be scheduled or migrated across nodes.
- **JuiceFS shared storage**: puts templates, snapshots, and sandboxes directly on a JuiceFS filesystem shared by the whole cluster, which gives cross-node visibility out of the box; however, runtime reads and writes, snapshots, and pauses all traverse FUSE and the shared metadata path, so random I/O during sandbox runtime falls behind a local disk.

Cubestor aims to **unify the shared-storage design** by splitting the **runtime hot path** from the **cross-node shared baseline** into two layers:

- **Local read/write**: online I/O, snapshot derivation, and same-node restore stay on the host's local XFS disk.
- **Cross-node sharing**: dirty blocks are merged into the shared layer through a background incremental upload only when another node needs to consume them, keeping full cross-node capability while achieving lifecycle performance close to a local disk.

## Overall architecture and component collaboration

Cubestor's architecture has two layers — **shared storage** and **local read/write** — coordinated on each node by Cubelet, `cubestorcli`, and `cubestord`:

![Cube + Cubestor two-node architecture](../assets/cubestor-architecture.png)

- **Shared storage (`share`)**: every compute node runs a JuiceFS client that mounts the same shared volume at the same `share` path. `share` holds the complete `memory` / `rootfs` baseline data of every published template and snapshot (plus shared restore metadata), giving the whole cluster one consistent cross-node view.
- **Local read/write (`local` + `cubestord`)**: `local` lives on the host's local XFS disk. It stores the new writes produced during sandbox runtime and caches the hot blocks pulled from `share` on demand. Every compute node runs a `cubestord` process that **overlays** the same-named files in `local` and `share` into one logical block volume. `memory` (`local + share`) and `rootfs` (`local + share`) are each exported as a local `/dev` block device over loopback NVMe or NBD for the sandbox to read and write.
- **Control-plane orchestration (Cubelet + `cubestorcli`)**: Cubelet invokes the `cubestorcli` command-line tool to perform volume lifecycle operations such as create, `prepare`, `clone`, device `attach` / `detach`, flush, and incremental `sync`. Online block I/O during sandbox runtime goes through the kernel `/dev` block device straight to the local `cubestord`, bypassing `cubestorcli`.

### cubestord overlay volume mapping and I/O paths

#### 1. Overlay mount and I/O overview

![cubestord overlay mount and I/O overview](../assets/cubestor-overlay-overview.png)

A sandbox's `memory` and `rootfs` each correspond to a pair of same-named `local` + `share` files:

- `cubestord` overlays `memory`'s `local + share` into one `/dev` block device and `rootfs`'s `local + share` into another, then hands both to the sandbox VM.
- The sandbox does not need to know the storage is layered: all block I/O is routed by the local `cubestord` according to the virtual block map, either to `local` (hot path) or through to `share` (on demand).
- Interaction with `share` happens only in two situations: **on-demand block fetch on a local miss (read miss)**, and **incremental `sync` upload on pause / snapshot**.

#### 2. Memory image device: normal I/O vs. read-miss path

![Memory image device: normal I/O vs. read miss](../assets/cubestor-overlay-memory.png)

When a sandbox is restored from a complete template or snapshot, the VMM maps the read-only `memory` block device as the sandbox's memory backing store:

1. **Normal memory I/O bypasses the block device**: once a page is resident in guest RAM, subsequent `read` / `write` operations complete directly in host memory, without touching `/dev` or `cubestord`.
2. **Read miss fetches blocks on demand**: the first access to a memory page that has not been loaded raises a page fault (read miss); the request enters `cubestord` through `/dev (memory)`, and if the block is not cached in the local `local` layer, `cubestord` pulls it from `share` on demand.
3. **Backfill `local` and return the page**: fetched blocks are backfilled into `local` under the cache policy (later sandboxes on the same node can then hit the local cache directly) and then read back into guest memory. Memory modifications are never written back to `local` or to `share` at runtime.

#### 3. Rootfs image device: reads and writes land in local

![Rootfs image device: reads and writes land in local](../assets/cubestor-overlay-rootfs.png)

The sandbox root filesystem is served by an independently derived `rootfs` block device:

1. **Regular I/O lands directly on local XFS**: sandbox disk `read` / `write` operations enter `cubestord` through `/dev (rootfs)`; new writes land in the sandbox's own `local` volume, and blocks that were written or cached are read from local.
2. **Baseline misses pass through on demand**: only when a baseline block that is neither rewritten nor cached locally is read (read miss) does `cubestord` pass through to `share` to fetch it.
3. **No real-time writes to the shared layer**: every disk change during sandbox runtime stays in local `local` and is never written back to `share`.

#### 4. Shared read-only ext4 OS image volumes (`virtio-pmem + DAX`)

Templates built with `--backend cubestor` also store their immutable ext4 OS rootfs image as a single cluster-shared Cubestor volume (`img-<artifactID>`, 2 MiB-aligned) instead of distributing local `.ext4` / `.vm` copies to every node's `cubebox_os_image/` directory:

- **Single import, zero per-node pre-download**: CubeMaster skips cluster-wide `CreateImage` distribution and replica backfill; the builder node imports `img-<artifactID>` into `share` once, and any node in the cluster attaches it on demand.
- **Full `virtio-pmem + DAX` memory sharing**: Cubelet attaches `img-<artifactID>` as a host block device and maps it directly into `cube.pmem` (`discard_writes: true`, `r--p`). All sandboxes on the same node share 100% of the host block-device page cache with zero guest page-cache duplication and no `CubeShim` changes.
- **Two-pass cluster GC**: when an artifact is deleted, CubeMaster first deactivates local attachments on all healthy nodes and only deletes the shared baseline once every node confirms no sandbox is still using it. (During rolling upgrades, upgrade `Cubelet` before `CubeMaster` so every node understands `cube.master.rootfs.image.volume`.)

#### 5. Sync upload to share on pause / snapshot

![Sync upload to share on pause / snapshot](../assets/cubestor-overlay-sync.png)

Changes in `local` are never written to `share` at runtime. Synchronization is triggered only when another node needs to consume the data (**pause**, **snapshot**, or **template publish**). Destroying a sandbox directly involves no synchronization at all:

1. **Flush and pin locally**: capture and pin the sandbox's dirty `memory` pages into `local`, and flush the `rootfs` block device so the local copy is consistent.
2. **Background incremental `sync` upload**: `cubestorcli sync` consults the delta bitmap to select only the blocks that were genuinely rewritten (pure cache blocks copied from `share` are skipped automatically) and uploads them incrementally to `share`. Other compute nodes can then start or restore that sandbox from `share` on demand.

## End-to-end workflows

The following sections walk through a sandbox's lifecycle, showing how `Cubelet`, `cubestorcli`, and `cubestord` cooperate at each step.

### Starting a sandbox from a template

![Starting a sandbox from a template](../assets/cubestor-start-from-template.png)

1. **Prepare the template's local layer on demand**: Cubelet reads the template metadata. If the node does not yet have the template's `local` file (for example, the template is used on this node for the first time, or the local copy was reclaimed), Cubelet calls `cubestorcli prepare` to copy only the 4 KiB global header and the prefix metadata from `share` — **no whole-volume prefetch is needed**.
2. **Derive an independent rootfs for the sandbox**: Cubelet calls `cubestorcli clone` to derive an independent working volume for this sandbox from the template rootfs.
3. **Attach block devices and restore / boot**: Cubelet calls `cubestorcli attach` to attach the new rootfs as a block device. For a full template, the sandbox also reuses the read-only block device of the template's memory volume (multiple sandboxes on the same node share one read-only memory device and its page cache). The VMM then restores from the memory snapshot or cold-boots the sandbox.
4. **Local hot I/O at runtime**: after the sandbox starts, all new writes land in the sandbox's own `local` volume. Hot reads hit the local disk or the parent volume's page cache first; only on a local miss does `cubestord` read blocks from `share` on demand and cache them locally under the configured policy.

### Creating a snapshot

![Creating a snapshot at runtime and publishing in the background](../assets/cubestor-snapshot.png)

Snapshot creation separates the **user-visible synchronous API path** from the **asynchronous upload path that enables cross-node use**:

1. **Freeze and capture a consistent point**: Cubelet freezes the target sandbox and flushes dirty pages out of the rootfs block device. It also performs **incremental memory capture** on top of the memory baseline: clone the baseline memory volume first, then let the VMM write only the dirty pages into the clone.
2. **Clone an independent snapshot volume**: Cubelet calls `cubestorcli clone` to derive the snapshot volume from the sandbox's current rootfs.
3. **Return the API as soon as local commit completes**: once the local snapshot volume and local restore metadata are written, the sandbox is unfrozen and keeps running, and the snapshot RPC returns in milliseconds. The control plane records `remote_status=inprogress`: **the snapshot is immediately usable on this node but not yet consumable by other nodes**.
4. **Background asynchronous upload and atomic publish**
   - Run `cubestorcli sync` on the snapshot data volumes (rootfs and memory) to upload them to `share` (incremental blocks only).
   - CubeMaster polls `UploadStatus`; once both the data volumes and the metadata are published, it marks the snapshot `remote_status=ready`.
   - The cross-node state becomes `remote_status=ready`, and the snapshot can now be used across nodes.

### Pause and same-node restore

![Pause and same-node restore](../assets/cubestor-pause-local-resume.png)

**Pause**:

1. Cubelet freezes the sandbox and captures memory and VM state with the same mechanism as snapshots.
2. It clones and pins the paused rootfs volume and flushes dirty pages out of the memory device, while **keeping the pause package's memory device attached** so the host kernel page cache is preserved for a fast same-node restore.
3. It destroys the running VMM process; the sandbox enters `PAUSED` and the API returns synchronously. At this point **the pause package is immediately usable on this node but not yet consumable by other nodes**.
4. A background `cubestorcli sync` publishes the incremental dirty blocks to `share`; once that finishes, the pause package can be used across nodes.

**Same-node restore**:

Cubestor's same-node restore is very fast. Referring to the restore numbers in the [Cubestor performance benchmark](/blog/posts/2026-12-04-cubesandbox-cubestor-perf-benchmark), this comes from the `FOLLOW` design:

| Metric | 1 concurrent | 5 concurrent | 10 concurrent |
|---|---:|---:|---:|
| Same-node restore | 175.4 ms | 244.9 ms | 315.6 ms |

> **Why is a Cubestor same-node restore even faster than XFS?**
>
> - **XFS (`FICLONE`) hits a cold page-cache read bottleneck**: in the Linux kernel, the page cache is indexed by a file's **`(inode, offset)`**, not shared per underlying physical block. XFS's `FICLONE` (reflink) can make the old and new files share the same underlying physical extents in O(1) time, but every clone produces a **brand-new `inode`**. In the pause-and-restore path — whether it is incremental memory capture (`FICLONE` the parent memory baseline into a new file, then write only this round's dirty pages) or the two rootfs clones during pause and restore — the VMM always faces a new `inode`, while the large amount of **unmodified memory pages and disk blocks** that were warm in the parent volume has a completely empty page cache under the new `inode`. When restore triggers page faults or reads, the kernel cannot reuse the parent `inode`'s page cache and must reissue physical disk reads for exactly the same data. That not only slows the restore but also amplifies disk read pressure at high concurrency and makes the host keep duplicate copies of the same page cache.
> - **How Cubestor breaks the bottleneck with `FOLLOW` + a kept-alive memory device**:
>   1. **Keep the memory block device alive**: pause deliberately leaves the pause package's memory block device attached, so restore reuses it directly — saving the re-attach cost and keeping the freshly flushed dirty pages in the kernel page cache.
>   2. **`FOLLOW` reuses the parent volume's `inode` page cache across volumes**: for clones whose parent is immutable (incremental memory baseline clone, paused rootfs clone, and the new-generation working volume derived during restore), Cubelet passes `cubestorcli clone --follow true` to enable `FOLLOW`. The child volume records the parent's `base_uuid` in its local header and clears its delta bitmap. During restore reads, as long as `cubestord` sees that a virtual block has **delta bit `0` (not rewritten)**, it does not read the child's own cold `inode`: it **reads through the parent volume's file descriptor (the original parent `inode`)** instead, hitting the parent's warm OS page cache directly. What used to be a cold disk read becomes a pure memory hit, and the host no longer keeps duplicate page cache copies.
>   3. **Safety boundary and automatic fallback**: once the child rewrites a block (delta bit `1`), reads switch back to the child immediately. If the parent volume is reclaimed later, `cubestord` detaches the parent reference and falls back seamlessly to the child's local copy and the `share` baseline. (Where the parent keeps being written — such as a snapshot taken of a running sandbox — Cubelet disables `FOLLOW` to guarantee isolation.)

### Cross-node start and cross-node restore

![Cross-node start and cross-node restore](../assets/cubestor-cross-node.png)

When a snapshot must start on another node, or a paused sandbox must be restored on target node `B` because the source node is unavailable, under maintenance isolation, or due to load balancing:

1. **Scheduling pre-checks**: the control plane verifies two hard requirements — the template/snapshot/pause package has reached `remote_status=ready`, and target node `B` has a CPU and kernel compatible with source node `A`.
2. **Target node reads the shared metadata and runs `prepare`**: Cubelet on node `B` calls `cubestorcli prepare` to create the header and prefix for the required volumes in node `B`'s `local` directory (zero prefetch), then runs `clone` to derive a writable rootfs working volume.
3. **Local attach and on-demand restore**: node `B` runs the local `cubestorcli attach`, and node `B`'s own `cubestord` exports a `/dev/nvmeXnY` device for the VMM to start or restore from. Page faults during restore and subsequent health checks are served by node `B`'s `cubestord`, which pulls blocks from `share` on demand and progressively copies them up into node `B`'s `local` cache.

> Nodes A and B mount the same `share` directory through JuiceFS, so they see the same file view.

## Comparison with XFS and JuiceFS

| Dimension | XFS backend | JuiceFS backend | Cubestor backend |
|---|---|---|---|
| Runtime hot path | Local XFS files | Shared FUSE (+ local read cache / writeback staging) | Local XFS working volume (via local `cubestord` NVMe/NBD) |
| Clone mechanism | `FICLONE` (reflink) | `copy_file_range` (copies slice references) | `cubestorcli clone` (CoW view copy + `FOLLOW` reuse of parent page cache) |
| Cross-node capability | Not supported | Supported (same FUSE volume shared) | Supported (background `sync` merges deltas into the shared baseline + on-demand `prepare` on the target node) |
| High-concurrency local lifecycle and restore | Fastest, purely local | Affected by FUSE, metadata network, and staging-queue contention | Close to a local disk; hot path isolated from background upload |
| Shared backend extensibility | None | JuiceFS only (various metadata/object stores) | JuiceFS by default (`--writeback=false`), plus C ABI `.so` plugins and gRPC |
| Best fit | Single-node density, no cross-node migration | Lightweight deployments, shared-file model first | Both high-concurrency low-latency local lifecycle and cross-node migration/rescheduling |
