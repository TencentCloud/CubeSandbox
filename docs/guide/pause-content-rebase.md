# Content-Rebase Pause Memory Tier (P6b)

Pause/Resume keeps a sandbox's full guest memory in snapshot images: `Pause` writes the memory
volume out, and the next `Resume` restores the VM directly from those bytes. Repeated
pause/resume cycles fragment that snapshot chain: every resume gets slower than the last, even
though nothing about the workload changed. The content-rebase pause memory tier addresses the
fragmentation; a complementary integrity mechanism, the memory-base fingerprint guard, protects
the restored bytes against drift and tampering.

> The tier applies to the pause/commit memory ladder described in
> [Snapshot, Rollback & Clone](./snapshot-rollback-clone.md), and complements the runtime memory
> mechanisms in [Sandbox Memory Optimization & Reclaim](./memory-reclaim.md).

---

## Background

Each pause/resume cycle reflinks the previous memory image: the new pause volume is a
copy-on-write clone of the last restore image, and the next resume maps that clone. After
several cycles the clone's extents are heavily fragmented, so every resume has to cold-read
more and more extents from disk — on the second and third cycle, resume latency grows
substantially even though nothing about the workload changed.

## How it works

The pause memory capture picks its base from a ladder:

1. the sandbox's own memory volume (recorded by an older release);
2. **the distinct launch ancestor** — new tier: with content rebase enabled and the backend on
   XFS, pause clones the (unfragmented) launch ancestor instead of the fragmented last-restore
   image. The capture is marked `content-rebase-v1`: the hypervisor takes a full memory
   capture, diffs guest RAM against the staged clone page by page, and rewrites only the
   differing runs;
3. the last-restore catalog (an incremental overlay when the chain allows it).

On the wire the pause config forces `snapshot_type=full` plus
`capture_strategy=content-rebase-v1`, so an older shim that does not understand the extra key
still overwrites every page — the capture is correct either way, only the tier efficiency is
lost.

## Enabling

| Variable | Default | Description |
| --- | --- | --- |
| `CUBE_P6B_PAUSE_REBASE` | unset (tier off) | Set to `1` on a Cubelet node to enable the content-rebase pause memory tier. Only takes effect when the storage root is on XFS **and** the pinned shim artifact declares the `update.pause_to_snapshot.content_rebase` capability; default toolbox paths, legacy tables and runtime overrides are refused. |

Rolling enable per node is safe: the tier only changes which base pause clones from; mixed
nodes simply keep their previous behavior.

## Fallback safety

The tier is strictly best-effort. Any clone or verification failure skips the tier exactly
like any other unusable base (disappeared volume, mismatched fingerprint), and the ladder
falls through to a self-contained sparse-full destination. `Pause` itself never fails because
of the content-rebase tier.

## Observed effect

On multi-cycle pause/resume workloads the per-cycle resume regression is roughly halved — in
our benchmarks the 2nd and 3rd cycle resumes get 46%–52% faster — and resume latency no longer
accumulates with the cycle count.
