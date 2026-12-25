# Memory Base Fingerprint Guard (memfp-v2)

Pause/Resume restores a sandbox's guest RAM directly from the memory volume captured at
publish time: every still-clean page of the restored VM is served from those bytes through the
`MAP_PRIVATE` attach. A memory image that drifted or was tampered with after publish would
otherwise be silently served to the guest as RAM. The memory-base fingerprint guard gives every
memory image a cheap integrity fingerprint recorded at a trusted moment (publish, restore
attach, rollback), and re-verifies it before the bytes are reused. A complementary
performance mechanism, the content-rebase pause memory tier, keeps that snapshot chain
unfragmented across pause/resume cycles.

> The guard applies to the pause/commit memory ladder described in
> [Snapshot, Rollback & Clone](./snapshot-rollback-clone.md), and complements the runtime
> memory mechanisms in [Sandbox Memory Optimization & Reclaim](./memory-reclaim.md).

---

## Fingerprint format

```
memfp-v2:dev:ino:size:mtime_ns:ctime_ns:ifmt:sha256(4x64KiB samples)
```

One verification costs a single `stat` plus at most 256 KiB of reads, so the guard is always
on. `ctime` cannot be rewound even by root, so every VFS-level write is detected; deterministic
samples at 0/25%/50%/75% of the volume catch writes that bypass the filesystem. `st_blocks` is
deliberately excluded: on XFS it is an allocation-accounting counter rather than a content
bound, and asynchronous preallocation settling would otherwise trip the guard on untouched
volumes.

## Recording points (trusted moments)

- **R2 — pause publish**: the pause publisher fingerprints the memory volume while the staging
  path is still live (bytes are final) and records it into the snapshot catalog entry
  (`memory_fingerprint`). A fingerprint failure here only downgrades the later restore check to
  the legacy skip — never the pause itself.
- **R1 — create/restore attach**: the volume the VM actually maps is fingerprinted and bound
  into the memory lineage (runtime base, restore base, launch ancestor), so the record survives
  Cubelet restarts with the CubeBox blob.
- **R3 — rollback finalize**: the restore base is rebound with the fingerprint of the package
  memory object while it is still activated.

## Gates

- **G2 — restore attach**: before the memory volume is mapped `MAP_PRIVATE`, the current volume
  must match the publish-time record. A mismatch fails the create with
  `ErrMemoryFingerprintMismatch` (recorded and current fingerprints in the error) instead of
  silently restoring tampered bytes as guest RAM. This is the only hard gate. The comparison is
  two-level: a stable file is compared on the full fingerprint, while a volume that was
  re-materialized since publish — a cubestor object re-hydrated from the object store to a
  fresh local file, so `ino`/`mtime`/`ctime` legitimately changed while the bytes did not — is
  verified content-only (size + sampled content hash) and the fallback is logged as a warning.
  Altered content fails both levels.
- **G1 — capture tiers**: every pause/commit tier that clones or overlays a base re-verifies it
  against the lineage record first — including the commit tier that overlays guest RAM onto the
  imported disk, and the content-rebase tier's launch-ancestor clone when that tier is enabled.
  The outcome is tri-state:
  - a confirmed mismatch, or a fingerprint error, skips the tier like any other unusable base
    and the ladder falls back to a self-contained full capture;
  - a base that merely has no device path — cubestor resolves bases by name from the catalog and
    never stages one just to fingerprint it — keeps its tier without verification: "cannot
    verify" is not proof of change, and skipping here would have disabled every cubestor base
    tier;
  - a lineage row with no record is trust-on-first-use (see below).

## Legacy compatibility

Entries and lineage rows without a fingerprint (legacy data, or producers that cannot
fingerprint) simply skip the check and adopt the fresh value on first verified use
(**trust-on-first-use**): from the next capture onward they are guarded. Capture and pause
themselves never fail because of a fingerprint problem — only the restore attach (G2) refuses.

---

## Operational notes

- **Enablement**: the guard needs no configuration and is on by default.
- **Red line**: do not run `xfs_fsr` or other extent-moving defragmentation against the cube
  storage root. Extent moves change the fingerprint, so affected sandboxes conservatively fall
  back to a full capture on their next pause (no data is lost; it is a performance fallback,
  not an outage).
- **Symptom on mismatch**: restores fail with
  `memory volume ... changed since publish (recorded ..., current ...)`; check what touched the
  volume between publish and resume.
