# Reflink-overlay restore

The reflink-overlay restore is a fast path for resuming a paused sandbox whose
memory snapshot is a reflink clone of a shared template base volume. It is
opt-in and off by default.

## Background

On storage layouts where every sandbox's pause snapshot is a reflink clone of
the template's base memory volume (XFS with `reflink=1`), the untouched bytes of
the clone are physically shared with the base, but the Linux page cache is
per-inode: a restore that maps the clone re-reads every untouched guest page
from disk through the clone's own cold inode, even though every other sandbox
on the node has already read the same bytes through the base. On a concurrent
resume wave the aggregate disk bandwidth becomes the bottleneck and resume
latency grows with concurrency.

With the overlay restore, the VMM maps the **template base memory volume**
instead - its page cache is warm because every sandbox reads it - and copies
only the clone's **dirty set** on top of the `MAP_PRIVATE` mapping before the
vCPUs restart. The copied pages become anonymous pages, exactly like the guest
CoW writes of a fresh create.

The dirty set is the union of the clone's extents that do not resolve to the
base's physical blocks (`FIEMAP`) and the clone's page-cache-resident pages
(`mincore`). Over-copying is always safe; under-copying would corrupt the
guest, so the restore falls back to the legacy path whenever the dirty set
cannot be determined.

## Enabling

Set `CUBE_VMM_REFLINK_OVERLAY_RESTORE=1` (`true`, `on`, `yes` are accepted,
case-insensitive) in the environment of the VMM process (`cube-runtime`). The
variable is read once per VMM process. Unset, empty, `0`, `false`, `off` or
`no` keeps the legacy restore, which is the default.

When deployed through Cubelet, the variable is inherited from the Cubelet
service; a systemd drop-in is the usual way to set it without changing the
deployment:

```
# /etc/systemd/system/cube-sandbox-cubelet.service.d/reflink-overlay.conf
[Service]
Environment="CUBE_VMM_REFLINK_OVERLAY_RESTORE=1"
```

## Requirements

- The pause snapshot must be a reflink clone of the template base memory
  volume, and the base volume must sit beside the clone under the same name
  as the directory (`<dir>/<dir>` and `<dir>/<dir>-snap-<snapshot>-memory`),
  with the same length. Otherwise the restore logs
  `reflink-overlay restore not applicable (no separate base volume beside the
  clone)` and takes the legacy path.
- XFS with reflink support (the fast path is built on `FIEMAP` and
  reflink-shared extents). `prepare()` checks the clone's filesystem with
  `fstatfs` and does not attempt the overlay anywhere else: a filesystem that
  answers `FIEMAP` with synthetic block addresses (a FUSE-based backend using
  the same directory layout) would otherwise look like a fully shared clone.
  Other filesystems log `reflink-overlay restore not applicable (the clone is
  not on XFS)` and fall back.
- The dirty-set and residency limits are a quarter of the saved guest memory
  layout, not of the memory volume (an external volume is never shrunk, so it
  can be larger).
- The VMM seccomp filter must allow `fiemap` and `mincore` (the shipped filter
  does).

## Verifying

Every resume logs which path it took:

- `reflink-overlay restore from shared base, N dirty bytes in M ranges` -
  the overlay path was taken; `reflink-overlay restore replayed N dirty bytes`
  follows once the copy is done.
- `reflink-overlay restore not applicable (<reason>), falling back to share
  map` - the switch is on but the overlay was not taken (no separate base
  volume beside the clone, the clone is not on XFS, not a reflink clone, more
  than a quarter of the clone is dirty or page-cache resident, or the base has
  been written since the clone was taken). The legacy line follows and the
  sandbox resumes on the legacy path.
- `restore non-shared map, speed up restore by share map memory file` - the
  switch is off, or the configuration is excluded (see below).

## Operational invariants

- **The template base memory volume must not be written while sandboxes
  derived from it exist.** After an overlay restore, guest RAM is mapped over
  the base inode: an in-place write to the base file (an administrative
  `cp`/`dd` over it, a repair tool, a re-capture into the same inode) changes
  the bytes that every derived sandbox reads. Cubelet's store keeps completed
  template images immutable and re-creates a re-captured volume under a new
  inode, so the normal template lifecycle is safe; the invariant is about
  manual or out-of-band writes. `prepare()` checks at restore time that the
  base has not been written since the clone was taken (its extent map, read
  with `FIEMAP_FLAG_SYNC`, must still be contained in the clone's) and falls
  back if it was, but that is a check, not a lock.
- **Local fd-passing migration is refused after an overlay restore.** The
  sandbox's memory fds refer to the shared base, so passing them to a
  destination would let it write into the template base and start without the
  overlay pages. `send_memory_fds` returns
  `Local migration is not supported after a reflink-overlay restore` in that
  case.

## Limitations

- Sandboxes that have written more than a quarter of their memory volume since
  the snapshot was taken fall back: an eager copy of that much would be slower
  than the legacy lazy restore.
- More than a quarter of the clone being page-cache resident also falls back,
  since residency then cannot be told apart from a large write without a
  writeback on the resume path.
- VMs configured with hugepages are excluded (the restore takes the slow
  path), because hugepages is the one non-shared configuration for which
  local fd-passing migration is otherwise allowed.
- Once the base is mapped, a failure while copying the dirty set fails the
  resume instead of falling back; the guest memory would have to be rebuilt to
  fall back.
