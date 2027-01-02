# Snapshot mapping overlap on a single Linux host

Diagnostic for TencentCloud/CubeSandbox issues [1934](https://github.com/TencentCloud/CubeSandbox/issues/1934)
and [2467](https://github.com/TencentCloud/CubeSandbox/issues/2467). Python 3.9+ standard library.
Run from scripts/snapshot-maps. The diagnostic does not modify the VMMs or scheduler.

## Run

Use process leader PIDs (not thread IDs) for two stable VMM processes on one host. Select the local regular **memory snapshot**
file used by each restore, visible in the host namespace. Confirm the snapshot revision
separately. Replace example PIDs and paths. Use existing procfs read permissions.

```sh
python3 -B -m unittest -v
python3 snapshot_maps.py 1234 5678 /data/snap/memory
python3 snapshot_maps.py 1234 5678 /data/snap/memory --second-snapshot /data/replica/memory --smaps
```

The portable test checks that a private write through one mapping leaves the
other child and the original file unchanged. On Linux, the live test compares
the same path, a hard link and a separate file. After the first child writes,
the same-file overlap stays at one page for the first two cases and zero for
the separate file. The writer has one anonymous page in all three cases.
The live test needs readable child status, maps and smaps.
The diagnostic itself reads process metadata only and stats the specified files.
Use maps for a first pass. Reading smaps walks page tables and can perturb timing.
Sample outside timed trials. Errors exit nonzero. Missing mappings are inconclusive.
Rootfs-only restores, anonymous memory, remote filesystems and cross-host identity
comparisons are out of scope. Samples are sequential, not atomic. A process start time
or file identity change aborts sampling, but a remap within a process can go unnoticed.

## Interpret

* mapped_unique_bytes counts the union of mapped file offsets per process, including
  page rounding. Repeated aliases count once. vmas counts selected mapping records.
* offset_overlap_bytes intersects the two unions, even across distinct files. Equal
  offsets alone imply nothing about equal contents.
* same_file_overlap_bytes additionally requires matching device and inode. This
  bounds candidate shared file mappings, including untouched and privately copied
  regions. It measures neither shared physical RAM nor cache hits. Separate XFS
  reflink inodes can share disk extents while this value is zero.
* smaps_kib sums kernel Rss, Pss and Anonymous counters across selected mappings,
  including their aliases and nonoverlapping ranges. Pss apportions resident memory
  among mappings, including other processes. Anonymous can include private copies.
  Do not subtract Pss from Rss to estimate pairwise sharing. Without --smaps this
  field is null. Missing or incomplete requested counters are errors.
* resident_file_overlap_upper_bytes with --smaps caps same-file overlap at the
  smaller of the two resident non-anonymous totals (Rss minus Anonymous).
  Without counters the value is null. For example, if both processes map the
  same single page but one has privately written it, the mapping still overlaps
  while this bound falls to zero. A positive bound does not prove sharing.
  This assumes stable ordinary file mappings and excludes explicit huge pages.
