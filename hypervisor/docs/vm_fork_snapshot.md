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
  file. Re-snapshotting such a VM with `--fork` is supported, as
  long as the destination directory is **not** the same as the
  backing file's directory (see below).
- You do not need an incremental / dirty-tracked snapshot.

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
- The VM has a virtio-balloon (`balloon=`). Concurrent inflation
  could `MADV_DONTNEED` guest pages while the child is still
  writing them out.
- The VM has a virtio-mem zone. Hot(un)plug mutates the snapshot
  layout asynchronously; the parent's `state.json` and the child's
  dump could disagree.
- Dirty-log incremental snapshots are in use; VmFork is full-dump
  only and the two paths are mutually exclusive.
- The destination `memory-ranges` file is the same inode as any
  guest RAM region's backing file. The child's `renameat(2)` would
  replace the very file the parent is still mapped against. In
  practice this means: when re-snapshotting a `fast_restore`'d VM,
  pick a destination directory different from the one its
  `memory-ranges` was loaded from.

The VMM enforces every constraint above at runtime and returns an
error rather than silently falling back.

### Re-snapshotting a `fast_restore`'d VM

`fast_restore` mmap's the previous `memory-ranges` as `MAP_PRIVATE`
over guest RAM. Pages the guest never modifies stay shared with the
file's page cache; pages the guest writes are COW'd into private
anonymous pages. Both behave correctly under `fork(2)`: the child
sees a point-in-time view either way.

The one footgun is collision with the destination file. The plan
builder rejects any region whose backing file shares its
`(st_dev, st_ino)` with the destination `memory-ranges`. Using a
fresh directory (or even the same directory under a different
ancestor) is enough.

Note that the child will fault in every page that was still lazy in
the parent, in order to dump it. After the snapshot completes the
parent's resident set will be larger than before, even though the
backing file is unchanged.

## On-disk layout

VmFork writes its memory image to the **same** file as the legacy
synchronous path, so the two are interchangeable on restore:

```
<snapshot_dir>/
  config.json         # VM configuration (parent, synchronous)
  state.json          # CPU / device state (parent, synchronous)
  memory-ranges       # full guest RAM (child, written via fork+pwrite)
```

`memory-ranges` is written to `memory-ranges.tmp` first and then
`renameat(2)`-ed to its final name, so a consumer that observes
`memory-ranges` always sees a complete file. The API call returns
before the rename; wait for the `SnapshotComplete` event instead.

## Invocation

### `ch-remote`

```
ch-remote --api-socket <sock> snapshot file://<dir> --fork
```

`pause2snapshot` deliberately ignores `--fork`: the VM is being torn
down anyway, so deferring the dump buys nothing.

### REST API

`PUT /vm.snapshot` body:

```json
{
  "destination_url": "file:///path/to/dir",
  "fork": true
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
    VMM->>vCPU: pause
    VMM->>VMM: serialize cpu/device/config state
    VMM->>VMM: write config.json + state.json
    VMM->>VMM: prepare_fork_plan (drop locks)
    VMM->>Child: fork()
    Child-->>VMM: pid
    VMM->>vCPU: resume   <-- VM downtime ends
    VMM->>Reaper: spawn(pid)
    VMM-->>API: 204 (does not wait for dump)
    Note over Reaper,Child: VM is running again, child dumps in parallel
    Child->>Child: close inherited fds
    Child->>Child: pwrite() each guest region
    Child->>Child: fsync + renameat memory-ranges.tmp -> memory-ranges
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
   is pure `libc` — `pwrite`, `fsync`, `renameat`, `_exit`. No
   `println!`, no `log` crate, no allocator pressure.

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

## Observability

Each fork-mode snapshot emits two `info!` lines:

```
VmFork: snapshot downtime <us> us, child pid <pid>
VmFork: child <pid> dumped memory in <us> us (in parallel with running VM)
```

The first measures VM downtime (pause → resume). The second measures
how long the child took to write `memory-ranges`; this happens with
the VM already resumed, so it doesn't add to downtime.
