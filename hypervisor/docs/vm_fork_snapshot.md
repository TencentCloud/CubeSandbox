# VmFork Snapshot

VmFork is an opt-in snapshot mode that uses `fork(2)` to dramatically
reduce VM downtime when taking a snapshot. The VMM only pauses long
enough to serialize CPU/device state and `fork(2)`. The forked child
then writes the memory image while the parent immediately resumes
vCPUs.

The API call returns as soon as the child has been forked and the
VM resumed; it does **not** wait for the memory dump to finish. A
detached reaper thread reaps the child and emits a notify event
when the dump is done: `SnapshotComplete` on success, `SnapshotFail`
otherwise. Consumers must wait for `SnapshotComplete` before using
the snapshot directory. Both **VM downtime** and the API latency
drop to `pause + state serialization + fork`.

## When to use

Use `--fork` when:

- You want short snapshot downtime (sub-second on multi-GB VMs).
- The guest uses `MAP_PRIVATE` memory, either anonymous (default)
  **or** file-backed. The latter is what `fast_restore` produces:
  guest RAM is `MAP_PRIVATE`-mmap'd over a previous `memory-ranges`
  file. Re-snapshotting such a VM with `--fork` is supported; for a
  full dump the destination directory must **not** be the same as
  the backing file's directory (see below).
- You want an incremental snapshot. `--snapshot-type incremental`
  works in fork mode as well as inline; see
  [Incremental snapshots](#incremental-snapshots).

Do **not** use `--fork` when any of these is true:

- Guest memory is `MAP_SHARED` (e.g. `mem,shared=on`, hugepages,
  or a `MAP_SHARED` backing file). The child would observe the
  parent's post-fork writes through the shared mapping.
- The VM uses VFIO (`devices=`), vfio-user (`user_devices=`),
  vDPA (`vdpa=`) or vhost-user net/blk. These pin host pages or share guest
  memory with an external process in ways that break across
  `fork(2)`. (Native in-VMM virtio-fs, `--fs ...,native=true`,
  *is* supported; the vhost-user virtio-fs backend requires
  `mem,shared=on` and is therefore already caught by the
  `MAP_SHARED` rule above.)
- The VM has a virtio-mem zone. Hot(un)plug mutates the snapshot
  layout asynchronously; the parent's `state.json` and the child's
  dump could disagree.
- You are taking a **full** snapshot and the memory image
  (`memory-ranges`, or wherever `--memory-vol-url` puts it) is the
  same inode as any guest RAM region's backing file. The child
  opens the image with `O_TRUNC`, which would zero the pages the
  guest still shares with that file's page cache. In practice this
  means: when re-snapshotting a `fast_restore`'d VM with
  `--snapshot-type full`, write the image somewhere other than the
  `memory-ranges` it was loaded from. The check does
  not apply to `incremental`, which deliberately writes back into
  the image it overlays. An inline full snapshot runs the same
  check, since its `O_TRUNC` open is just as destructive.

The VMM enforces every constraint above at runtime and returns an
error rather than silently falling back. These checks run before the
VM is paused and before anything is written to the destination, so a
rejected request leaves the guest running and the directory as it
was. If a later step fails after the pause (state serialization,
`fork(2)` itself), the VM is resumed before the error is returned.

### One dump at a time

The API call returns as soon as the child exists, but the child may
keep writing for a while. Until the reaper has collected it, the VMM
refuses another `/vm.snapshot` (with or without `--fork`),
`/vm.pause2snapshot`, `/vm.restore`, `/vm.create`,
`/vm.send-migration` and `/vm.receive-migration` with
"A fork-based snapshot is still being written". Wait for `snapshot-complete`,
`snapshot-fail` or `snapshot-cancelled` before issuing the next one;
the flag is cleared before that event is sent.

The child arms `PR_SET_PDEATHSIG(SIGKILL)` as its first step, so if
the VMM exits (sandbox torn down, crash) while a dump is in flight,
the child is killed with it rather than finishing the write with
nobody left to report to. The death signal follows the thread that
forked (the VMM control loop), so in library mode, where that thread can
exit while the process lives on, the child is killed as well. The image
it was writing is then incomplete and must not be used.

### Cancelling

`/vm.cancel-snapshot` (`ch-remote cancel-snapshot`) only takes effect
on a `--fork` snapshot. It raises a flag on a `MAP_SHARED` page that
the child checks between writes; the child then stops, exits with
`CANCEL_EXIT_CODE`, and the reaper sends `snapshot-cancelled`. The
image is left partially written.

A snapshot without `--fork` cannot be cancelled. The cancel request is
handled by the same VMM control loop that is busy writing the inline
dump, so it only runs after that dump has finished, and the flag it
raises is cleared when the next snapshot starts. The call still
returns success, so do not take a 204 as proof that anything stopped.

### Re-snapshotting a `fast_restore`'d VM

`fast_restore` mmap's the previous `memory-ranges` as `MAP_PRIVATE`
over guest RAM. Pages the guest never modifies stay shared with the
file's page cache; pages the guest writes are COW'd into private
anonymous pages. Both behave correctly under `fork(2)`: the child
sees a point-in-time view either way.

For a full dump the one footgun is collision with the destination
file. The plan builder rejects any region whose backing file shares
its `(st_dev, st_ino)` with the destination `memory-ranges`. Using a
fresh directory (or even the same directory under a different
ancestor) is enough. `incremental` skips this check on purpose:
overlaying the image guest RAM was restored from is its normal mode
of use, and it updates that image in place instead of replacing it.

Note that a full dump makes the child fault in every page that was
still lazy in the parent, in order to write it out. After the
snapshot completes the parent's resident set will be larger than
before, even though the backing file is unchanged. `incremental`
avoids this: a page with no PTE is a page the base image already
describes, so the child never touches it.

## Incremental snapshots

`--snapshot-type incremental` saves only the pages the guest changed
since it was restored, overlaying them onto an image that already holds
a full dump. It is independent of `--fork`: inline and fork snapshots
both support it and both produce the same bytes.

It builds on the same `MAP_PRIVATE` property that makes VmFork work.
After a `fast_restore`, a guest page is in one of three states:

| State | Backing | Base image still correct? |
| --- | --- | --- |
| never accessed | no PTE | yes |
| read, never written | base image's page cache | yes |
| written | private anonymous page (COW) | no |

Only the third group differs from the base, and the kernel already
tells us which pages those are: `/proc/self/pagemap` exposes bit 61
(`PM_FILE`, "page is file-page or shared-anon") for every resident page.
Under `MAP_PRIVATE` guest RAM there is no shared-anon, so a present
page with bit 61 clear is exactly a copy-on-write anonymous page. The
scan costs nothing at run time — the COW faults happen whether or not
anyone is watching. The alternatives (`clear_refs`,
`UFFDIO_WRITEPROTECT`, `KVM_MEM_LOG_DIRTY_PAGES`) all have to arm a
baseline first, and arming it write-protects pages that were already
private, making the guest fault again on every subsequent write.

Pagemap bit 61 is used rather than `KPF_DIRTY` because writeback clears
the dirty bit behind our back, whereas the file/shared-anon flag stays
put for as long as the page is mapped. It is also cheaper than
following the PFN into `/proc/kpageflags` — one file, one `pread(2)`,
no second lookup per page — and it needs no capability, so the scan
works under any user the VMM runs as.

Swapped pages (pagemap bit 62) are always saved: their contents are no
longer reachable through the base image. Pages under migration are
reported as swapped too, so they are saved rather than skipped.

### Requirements

- **An existing base image.** Since every skipped page asserts the
  base already has the right content, there has to be a base. The
  snapshot is rejected if none is found at the destination or at
  `--memory-vol-url`.
- **`MAP_PRIVATE` guest memory**, as for `--fork`. With
  `mem,shared=on` a write never creates an anonymous page, so the
  scan would find nothing to save. Hugepage-backed memory is refused
  for the same reason.
- **No virtio-mem**, as for `--fork`: it can change the layout
  under the scan.

virtio-balloon is allowed, for `--fork` and `incremental` alike. A
page the balloon took, or the guest reported free, has no anonymous
PTE, so the scan skips it and the image keeps whatever it held
before. That is harmless: the guest treats such a page as free and
does not read it before writing it (the balloon offers no
`PAGE_POISON`, so the guest assumes nothing about its contents).
Inflating while a `--fork` dump runs only drops the parent's PTEs;
the child still maps the fork-time pages.

These are checked on the inline path too, before any file is
written, so `incremental` is refused rather than reporting success
for an image it did not bring up to date. `/vm.pause2snapshot` runs
them before pausing, so a refused request leaves the VM running.

No special capability is needed: unlike the page frame number, pagemap
bit 61 is visible to unprivileged readers, so the scan works without
`CAP_SYS_ADMIN`.

### Overwriting metadata

Unlike a full snapshot, an incremental one does not create a new image
— it writes into an existing one, in place. Because the destination is
therefore already populated, `config.json` and `state.json` are opened
with truncation rather than `create_new`, so an incremental snapshot
can overwrite the metadata of the snapshot it is rolling forward.
Snapshotting a VM back into the directory it was restored from just
rolls that snapshot forward. Full snapshots still refuse to clobber an
existing directory.

## Where the memory image lives

By default the image is `memory-ranges` inside the snapshot directory.
`--memory-vol-url` moves it to a regular file or block device you name,
leaving only `config.json` and `state.json` in the destination — useful
when the image belongs on a dedicated volume, or is shared across
several snapshots.

**This is independent of `--snapshot-type`.** The type decides what gets
written into the image; the URL decides where the image is. All four
combinations are supported.

Either way the image is written in place, so a named image keeps
its inode and a full snapshot can target `/dev/vdb`. Nothing in the
image says whether it is complete: wait for `SnapshotComplete`
before using it.

A named image does not have to exist yet — a full snapshot creates it —
but its directory does, so a typo fails before any guest memory is
written. An incremental snapshot is the one case that requires the image
to already be there, since it overlays it.

### Restoring such a snapshot

Nothing in the snapshot metadata records where the image was put, so a
restore has to be handed the same location: `RestoreConfig` takes a
`memory_vol_url` that means for restore exactly what it means for
snapshot, and defaults the same way. Restore is the one direction that
always needs the image to already exist, at either location.

```
# metadata from the snapshot dir, memory from the volume it was dumped to
ch-remote --api-socket <sock> restore \
    source_url=file://<meta_dir>,memory_vol_url=/dev/vdb
```

## On-disk layout

VmFork writes its memory image to the **same** file as the legacy
synchronous path, so the two are interchangeable on restore:

```
<snapshot_dir>/
  config.json         # VM configuration (parent, synchronous)
  state.json          # CPU / device state (parent, synchronous)
  memory-ranges       # full guest RAM (child, written via fork+pwrite)
                      # unless --memory-vol-url moved it elsewhere
```

The child `pwrite(2)`s into the image directly, which leaves it
inconsistent while the dump is in flight. The API call returns
before the child finishes, so wait for `SnapshotComplete` before
reading the snapshot.

## Invocation

### `ch-remote`

```
# full dump in a forked child
ch-remote --api-socket <sock> snapshot file://<dir> --fork

# incremental, overlaying the image the VM was restored from
ch-remote --api-socket <sock> snapshot file://<dir> \
    --snapshot-type incremental

# full dump whose image lives on a dedicated volume
ch-remote --api-socket <sock> snapshot file://<meta_dir> \
    --memory-vol-url /dev/vdb

# incremental in a forked child, overlaying that same volume
ch-remote --api-socket <sock> snapshot file://<meta_dir> --fork \
    --snapshot-type incremental --memory-vol-url /dev/vdb
```

`--snapshot-type` accepts `full` (the default) and `incremental`.
`--memory-vol-url` takes an absolute path or `file://` URL naming a
regular file or a block device, and defaults to
`<destination_url>/memory-ranges`. The two flags are independent.

`ch-remote pause2snapshot` accepts `--snapshot-type` and
`--memory-vol-url` but not `--fork`, and the `/vm.pause2snapshot` API
refuses `"fork": true` before pausing, leaving the VM running. The VM
is deleted right after the snapshot, so a forked child would keep a
full copy of guest memory alive with no VM behind it until the dump
ends, for no gain in downtime.

### REST API

`PUT /vm.snapshot` body:

```json
{
  "destination_url": "file:///path/to/dir",
  "fork": true,
  "snapshot_type": "incremental",
  "memory_vol_url": "file:///dev/vdb"
}
```

`snapshot_type` and `memory_vol_url` are optional; omitting them gives
a full snapshot into `destination_url`.

`PUT /vm.restore` (and `PUT /vm.resume-from-snapshot`) take the
matching `memory_vol_url`:

```json
{
  "source_url": "file:///path/to/dir",
  "memory_vol_url": "file:///dev/vdb"
}
```

## Implementation overview

```mermaid
%%{init: {'theme':'dark'}}%%
sequenceDiagram
    autonumber
    participant API as API thread
    participant VMM as VMM main
    participant vCPU as vCPU threads
    participant Reaper as reaper thread
    participant Child as fork child

    API->>VMM: PUT /vm.snapshot {fork:true}
    VMM->>VMM: refuse if a dump is in flight / config not fork-safe
    VMM->>vCPU: pause
    VMM->>VMM: serialize cpu/device/config state
    VMM->>VMM: prepare_fork_plan (drop locks)
    VMM->>VMM: write config.json + state.json
    VMM->>Child: fork()
    Child-->>VMM: pid
    VMM->>vCPU: resume   <-- VM downtime ends
    VMM->>Reaper: spawn(pid)
    VMM-->>API: 204 (does not wait for dump)
    Note over Reaper,Child: VM is running again, child dumps in parallel
    Child->>Child: prctl(PR_SET_PDEATHSIG, SIGKILL)
    Child->>Child: close inherited fds
    Child->>Child: full: pwrite() each guest region
    Child->>Child: full: fsync the image
    Child->>Child: pagemap_anon: scan pagemap bit 61, pwrite changed runs
    Child->>Child: pagemap_anon: fsync the overlaid image
    Child->>Child: _exit(0)
    Reaper->>Reaper: waitpid(pid)
    Reaper->>API: NotifyEvent::SnapshotComplete / SnapshotFail
```

### Lock discipline

`fork(2)` clones only the calling thread, so any mutex held by another
thread at the moment of fork stays locked forever in the child. The
implementation works around this by:

1. Pausing the VM first, so vCPU threads are not actively touching
   guest memory or devices.
2. Building a self-contained `VmForkPlan` (just primitive numbers and
   host pointers) before `fork()`, then dropping every Rust mutex.
3. In the child, **never** taking a Rust-level lock. The child path
   is pure `libc` — `open`, `pread`, `pwrite`, `fsync`,
   `_exit`. No `println!`, no `log` crate, no allocator pressure.

The incremental scan obeys the same rule. `AnonScanner` in
`vmm/src/pagemap_anon.rs` issues only `open(2)` and `pread(2)` and
scans into buffers the caller supplies, so it allocates nothing; the
`VmForkPlan` carries the pagemap and page-flag scratch buffers, sized
for the widest region and allocated before `fork()`. That is also why
the inline path and the child share one implementation instead of
having two that could drift apart.

### File descriptor hygiene

Right after `fork()` the child closes every inherited fd above 2 by
walking `/proc/self/fd`. This avoids leaking the API socket, KVM
ioeventfds, virtio queue eventfds, and any other host-side fd into
the child's lifetime. Anonymous mmap regions are unaffected because
they are not fd-backed.

### Reaping

A detached `vmfork-reaper` thread calls `waitpid()` after the API
call has already returned. This:

- prevents zombie children, and
- detects when `memory-ranges` is fully on disk and emits the
  corresponding notify event — `SnapshotComplete` on a clean exit,
  `SnapshotFail` on a non-zero exit or `waitpid` error.

Because the API no longer blocks on the dump, callers must wait for
`SnapshotComplete` before copying or restoring from the snapshot
directory.

If the request fails after the child was forked (the VM cannot be
resumed, or the reaper thread cannot be spawned), there is no reaper
to report on the dump. The VMM then `SIGKILL`s the child and reaps it
on the spot instead of waiting for it to write all of guest memory on
the control loop. The call returns the error, and no notify event is
sent for that dump.

## Observability

Each fork-mode snapshot emits two `info!` lines:

```
VmFork: snapshot downtime <us> us, child pid <pid>
VmFork: child <pid> dumped memory in <us> us (in parallel with running VM)
```

The first measures VM downtime (pause → resume). The second measures
how long the child took to write `memory-ranges`; this happens with
the VM already resumed, so it doesn't add to downtime.

An inline incremental snapshot additionally reports what the scan
found, which is the quickest way to confirm the guest's working set is
as small as expected:

```
Incremental snapshot: <n> of <total> bytes changed (<n> of <total> pages, <n> swapped), skipping <pct>%
Incremental snapshot saved: <n> bytes across <n> ranges written to <path>
```

The forked child cannot log — it may not allocate or take the logger's
lock — so in fork mode these lines are absent and the child reports
only success or failure, via `SnapshotComplete` / `SnapshotFail`.
