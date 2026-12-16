# Control plane

The control plane is `cubestorcli` volume lifecycle work: create, import, prepare, clone, sync, delete, resize, check, and similar. These finish files and headers **before** `cubestord` opens a volume for I/O. The daemon only opens existing files; it never creates them.

Data plane: [data-plane.md](data-plane.md). Shared-store adapters: [storage-plugin.md](storage-plugin.md).

## Two common layouts

Under overlay, each volume name is a **shared baseline + a host-local layer**. Across nodes, everyone shares the **same baseline**; the local layer stays on that host only.

```text
node A (writer / same host)
  local-dir/vol     ← writable layer (device I/O)
  shared-dir/vol    ← published baseline (readable by many nodes)

node B (reader / remote)
  local-dir/vol     ← prepare shell, or missing
  shared-dir/vol    ← same shared store as A (dir / plugin / gRPC)
```

| Case | What this host has | Typical actions |
| --- | --- | --- |
| Same host, local + shared present | Matching pair of files | Device I/O on local; unread blocks may come from shared; `sync` pushes changes to shared |
| Remote host, shared only | Peer already `sync`'d a baseline; local may be missing | `prepare` (or `attach` triggers it) builds a local shell, then attach; uncached reads hit shared |
| Remote clone of a baseline | No local for the source; source exists only on shared | `clone` **copies shared only**, no target local; later `prepare` / `attach` |

Cubestor does not expose NBD/NVMe/ublk on the network. Remote sharing is through the baseline, not the block protocol.

## create

`cubestorcli create --size … --name …`

Creates an empty v1 volume:

- **overlay**: creates the **same name in both** `shared-dir` and `local-dir` with matching layout. Shared is the initial baseline; local can be attached immediately. Optional `--verify` reserves the CRC table and sets `DATA_VERIFY`.
- **local backend**: one file under `--dir`; no shared, no publish.

Headers are written last so a half-written file is not treated as valid. The daemon requires the file to exist at open.

`import` publishes a complete image from raw data or a Cubestor volume with `FULL`. Overlay also creates the local layer if a local directory is supplied or configured. Otherwise the first `prepare` or `attach` materializes it.

**Design change:** On both backends, `create` and `import` write a [cache template](../operations/cubestorcli.md#per-volume-cache-settings) to the Global Header, then copy it into any new Local Header. Each omitted field is zero. Even a `FULL` import ignores the source's cache fields.

## prepare

`cubestorcli prepare --name …`

Used when this host has **no** local layer yet but the shared baseline exists (typical remote attach):

1. Read the shared global header.
2. Create the local file: copy the global header, clear `FULL`, set `last_sync_time` to 0.
3. Copy the prefix before the first chunk metadata (local-header hole, journal reservation, alignment gap).
4. **Do not** copy per-chunk maps, bitmaps, or data. The local map starts empty; reads pull from shared.
5. Write this node's local header (name, uuid, …). When `local-block-remap = true` is configured (or `--local-block-remap=true` is passed), also set `CUBESTOR_L_INCOMPAT_BLOCK_REMAP` (`0x1`) in `local_incompat_features`.

For each cache field in the new Local Header, `prepare` uses the explicit option if present, otherwise the shared template. Explicit `inherit` or `0` stores zero to select the daemon default. The template itself stays intact.

On overlay with both directories configured, `attach` runs prepare first if the local layer is missing, copying both cache fields from the template and inheriting `local-block-remap` from `--config` or the running `cubestord` command line.

On the local backend there is no second file; `prepare` rejects cache options and otherwise succeeds immediately.

Re-running `overlay prepare` on a valid local file leaves its header intact. Omit [cache options](../operations/cubestorcli.md#prepare) or match the stored values; a conflict fails. The stored `local_incompat_features` bit also stays unchanged: changing `local-block-remap` requires recreating the local layer.

## clone

`cubestorcli clone SRC DST`

Both paths start with the parent's Global Header cache template, never its local overrides. Each explicit option replaces one field in the child template, including resets to `inherit` or `0`. Any new Local Header takes both fields from the resulting child template.

### Same host: source local present

1. **Full-file copy** local→local and, on overlay, shared→shared.
2. Patch only the fields that must change on the **local** target: priority, name, uuid, `base_*`, clone time, `FOLLOW`, etc. Do not rewrite the whole global header page, and preserve the parent's `local_incompat_features` (such as `CUBESTOR_L_INCOMPAT_BLOCK_REMAP`).
3. On overlay, patch the shared target's cache template immediately; its `priority` waits for a later `sync`.
4. If the source is published and the baseline has `FULL`, the child gets `DELTA` so later child `sync` publishes only pages with delta bit set.
5. Default `--follow false`; passing `--follow true` sets `FOLLOW` so unchanged pages may read the immutable parent in the same directory (see follow in [overlay-backend.md](overlay-backend.md)).

### Remote / shared-only source

When this host has no local for the source (volume exists only on shared):

- `clone` **copies only the shared baseline** to the destination shared name and writes the child template there.
- It does **not** create a target local; `--follow` does nothing.
- The destination baseline keeps the source baseline's `priority`.
- To mount writable here, `prepare` / `attach` the destination name afterward.

That is “fork a published baseline name in the shared store”, not a local CoW writable layer on this host.

## sync

`cubestorcli sync --name …`

Publishes what this host's **local** layer must submit into the **shared baseline** so other nodes can read it via shared:

1. Locking: serializes with reclaim on the host; details in [storage-plugin.md](storage-plugin.md) / [reclaim-and-fallback.md](reclaim-and-fallback.md).
2. Choose blocks: with `DELTA`, skip pages whose delta bit is still 0; also skip `FROM_SHARED` map entries; write explicit zeroes as explicit zeroes on the baseline.
3. Claim physical block numbers in the shared allocation bitmap, then write data and maps. **Allocation bitmap before map** on the baseline so a concurrent clone never sees a map pointing at an unclaimed block. For volumes with `CUBESTOR_L_INCOMPAT_BLOCK_REMAP`, local `alloc_bitmap` is never merged into shared; instead `sync` translates by logical page — overwrites update `shared[sblk]` in place without modifying `shared_map` or `shared.alloc`, brand-new pages allocate sequential `sblk`s from `shared_map`'s live set (sorted by `lblk` for sequential local reads and shared writes), and `CUBESTOR_ZERO` discards existing `shared[sblk]` in place.
4. On success: shared sets `FULL` and `last_sync_time`; local `sync_state` becomes published. Local cache overrides never replace the shared template.
5. A published local **cannot sync again**; clone a new layer, write, then sync.

Rate limits: `--iops` / `--bandwidth` or `[cli] sync-*`.

Remote readers do not sync; they `prepare` and read shared (or write their own local and sync later). Concurrent fallback writers onto one shared file can overwrite each other — that is not the normal control-plane publish path.

On the local backend, `sync` accepts rate-limit flags and copies no data (there is no shared).

## delete

`cubestorcli delete --name …`

- **overlay**: deletes **both** local and shared for that name. Detach first if the volume is open or attached.
- With plugin / gRPC shared: remove via the plugin control plane; local files are removed on this host.
- **local backend**: deletes the single file under `--dir`.

Unlike reclaim: `delete` is an explicit user remove; `reclaim` drops local layers by policy after sync or when shared is gone. See [reclaim-and-fallback.md](reclaim-and-fallback.md).

## Typical remote sequence

```text
node A                         shared store                    node B
create / write local
sync  ─────────────────────►  shared/vol (FULL)
                                                      prepare (local shell)
                                                      attach → read shared / optional cache on B local
                                                      (if B writes) write B local → sync → update shared
```

On one host, local and shared stay paired; clone a child, optionally follow the parent, then sync the child's deltas.

## Boundary with the data plane

| | Control plane | Data plane |
| --- | --- | --- |
| Who | `cubestorcli` | `cubestord` + frontend |
| What | Create files, patch headers, copy, publish, delete | `pread` / `pwrite` / `flush` on an open volume |
| Missing file | create / prepare builds it | open fails; no create |
| Across hosts | Via published shared content | Local attach per node; block protocol stays on-host |
