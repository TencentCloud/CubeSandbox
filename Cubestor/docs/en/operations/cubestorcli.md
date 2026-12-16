# cubestorcli

Volume lifecycle and device attach/detach — without going through the daemon.

Run `cubestorcli --help` for the full command list and `cubestorcli <command> --help` for per-command options. Global options may appear before or after the subcommand.

```
Global: --debug  --quiet  --config FILE
```

`--config` (alias `-c`) sets the default directories, selects `overlay` vs `local` for volume commands, and selects `nbd`, `nvme`, or `ublk` for `attach`. `--frontend nbd|nvme|ublk` is a global override that takes precedence over the config file (it is omitted from the short overview help). Without a config or `--frontend`, `attach` defaults to NVMe. `detach` detects NBD, NVMe, or ublk from the device path. The `CUBESTOR_FRONTEND` environment variable also accepts `nbd`, `nvme`, or `ublk`.

`--debug` prints elapsed timings to stderr when a command finishes. `--quiet` suppresses success messages for `create`, `import`, `clone`, `prepare`, `sync`, `delete`, `mark-shared`, `export`, `flush`, and `detach`, and keeps only the final summary for `reclaim`. `resize` produces no output on success. Errors always go to stderr. `info`, `list`, `devices`, `stats`, `check`, `diff`, and `attach` print their output normally.

Prefixing a command with `overlay <cmd>` or `local <cmd>` forces that backend and cross-checks it against the config `type`. For example:

```bash
cubestorcli --config cubestord.conf overlay create --size 10G --name base
cubestorcli --config cubestord.conf local list volume
```

`reclaim` is only supported on `overlay`. Use `cubestorcli help`, `cubestorcli <cmd> --help`, and `cubestorcli list volume --help` for overview, command, and list subcommand help.

When neither `--config` nor a backend prefix is given, volume commands default to `overlay` and directories must be supplied explicitly.

## 1. Volume commands

These commands read and write volume files directly without talking to `cubestord`.

### create

`cubestorcli create --size SIZE --name NAME`

Creates a volume according to the active backend. `overlay` creates both the shared baseline and local layer; `local` creates one file under `--dir`.

| Option | Default | Meaning |
| --- | --- | --- |
| `--size` | required | Supports `K`/`M`/`G`/`T` (1024-based). Must be a multiple of block size |
| `--name` | required | Must not be `.`, `..`, or contain `/` |
| `--dir` / `--shared-dir` | configured shared or local dir | Shared directory (overlay) or volume directory (local) |
| `--local-dir` | configured local dir | Overlay only |
| `--priority` | 0 | Stored in the header; higher values are reclaimed later |
| `--type` | unset | `temporary`, `snapshot`, `checkpoint`, `template`, `image` (priority 0 / 10 / 20 / 30 / 40). Mutually exclusive with `--priority` |
| `--block-size` | 4096 | Power of two, 512 B to 1 MiB |
| `--journal-size` | 0 | Overlay only. Reserves journal space and sets the journal flag (journal itself is not implemented) |
| `--verify` | false | Reserves per-chunk CRC32C table and sets `DATA_VERIFY` |

Existing files with the same name are never overwritten.

### import

`cubestorcli import --file FILE --name NAME`

Imports a raw image or a complete (`FULL`) Cubestor volume into a new v1 volume. Cubestor sources are detected by magic and must have `FULL` set. On `overlay`, both shared and local layers are created. Other options match `create`. Virtual size must align to block size (default 4096 for raw sources, or the source block size for Cubestor sources).

### clone

`cubestorcli clone SRC DST`

Copies the image file(s) and patches only `priority` and local-header identity fields (`name`, `uuid`, `base_*`, `--follow`) on the local target. `overlay` copies both local and shared; the shared target is copied verbatim and its header `priority` is updated on subsequent `sync`.

If the source local layer does not exist on this host (the volume exists only in `shared`), `clone` copies only the shared baseline and does not create a local target file; `--follow` does not apply in that case, the destination baseline keeps the source baseline's `priority`, and the local layer is materialized later by `prepare` / `attach`.

| Option | Meaning |
| --- | --- |
| `SRC DST` (`--src` / `--dst` on overlay) | Source and destination volume names |
| `--follow true\|false` | Whether unchanged pages may read from the immutable local parent (default `false`) |
| `--priority` / `--type` | Same as `create`; default priority 0 |
| `--dir` / `--shared-dir` / `--local-dir` | Override configured directories |

Source and destination names must differ. Existing targets fail. Local and shared directories cannot be the same directory.

### resize

`cubestorcli resize --name NAME --size SIZE`

Grows a volume only. The new size must be a multiple of the block size. Shrinking, keeping the same size, misaligned sizes, and open volumes are rejected.

`overlay` grows both local and shared and requires matching block size, chunk layout, and current virtual size on both sides. `local` uses `cubestorcli local resize --dir DIR --name NAME --size SIZE` to grow the single file.

Existing chunk capacities and data offsets stay unchanged. When the new virtual size exceeds current capacity, sparse chunks are appended and only `virtual_size` and `chunk_count` are updated in the header. See [volume-format.md](../design/volume-format.md).

| Option | Meaning |
| --- | --- |
| `--name` | Volume name |
| `--size` | New virtual size (`K`/`M`/`G`/`T`) |
| `--dir` / `--shared-dir` | Overlay shared directory or configured shared store |
| `--local-dir` | Overlay local directory |

### sync

`cubestorcli sync --name NAME [--iops N] [--bandwidth RATE]`

On `overlay`, publishes local modifications to the shared baseline. `--name` may be repeated. On `local`, rate-limit options are accepted as no-ops without copying.

`--iops` and `--bandwidth` override `[cli] sync-iops` and `sync-bandwidth` (`0` = unlimited). One coalesced range counts as one I/O.

A local layer that is already `SYNCED` cannot be synced again; clone a new layer first.

### delete

`cubestorcli delete --name NAME`

On `overlay`, deletes both local and shared files. `--name` may be repeated. Detach open or attached volumes before deleting.

### reclaim

`cubestorcli reclaim [--level 0|1|2]`

Overlay only. Default level is 2. Level 0 lists candidates without deleting. Level 2 also uses `--reclaim-low` / `--reclaim-high`, computed automatically from filesystem size when omitted; see [reclaim-and-fallback.md](../design/reclaim-and-fallback.md).

### mark-shared

`cubestorcli mark-shared {--name NAME | --file FILE}`

Marks already-mapped local data blocks with `FROM_SHARED`. Reads still come from the local file, while the next `sync` skips those blocks. `--name` may be repeated.

### set-local-flags / clear-local-flags

`cubestorcli set-local-flags {--name NAME | --file FILE} [--readonly] [--reclaimable]`
`cubestorcli clear-local-flags {--name NAME | --file FILE} [--readonly] [--reclaimable]`

Sets or clears user-controllable local header policy flags (`--readonly`, `--reclaimable`) on an offline local image. At least one flag must be specified explicitly; internal consistency flags (`follow`, `delta`, `fallback`) cannot be modified manually. Writable volumes cannot carry `RECLAIMABLE`: setting `--reclaimable` requires `READONLY` (overlay only), and clearing `--readonly` while `RECLAIMABLE` is set requires also passing `--reclaimable`. `--name` may be repeated with `--local-dir` (or `--dir`).

### prepare

`cubestorcli prepare --name NAME [--readonly] [--reclaimable] [--local-block-remap[=BOOL]]`

On `overlay`, creates a local layer from the shared baseline header without copying data blocks. `--name` may be repeated. `--readonly` / `--reclaimable` tag newly materialized local images with policy flags (the fast path leaves an already-present local file untouched; use `set-local-flags` / `clear-local-flags` to modify existing files offline). `clone` also accepts `--readonly` / `--reclaimable` when creating a local clone. `--local-block-remap` overrides `local-block-remap` from `--config` when creating a new local image (an existing valid local file keeps its stored feature bit). **Compatibility**: enabling `--local-block-remap=true` sets `local_incompat_features = 0x1` on the local file only (the shared baseline format is unchanged); older `cubestord` / `cubestorcli` versions safely refuse to open, `sync`, or `check --fix` that local file. On `local`, there is no second file so it succeeds immediately.

### info

`cubestorcli info --name NAME [--size]`

Prints header fields and map counts. On `overlay`, prints both local and shared; `--dir` inspects only that single directory. `--size` prints only a single virtual-size line (preferring local on overlay, falling back to shared). Full `info` scans every chunk map — use `--size` on multi-TiB volumes.

### diff

`cubestorcli diff LEFT RIGHT` or `cubestorcli diff --name NAME`

Compares logical contents. Exit code `0` means identical, `1` means different. Positional arguments may be two image paths or two volume names. `--name` compares local vs shared for an overlay volume (`--layer` is a compatibility alias).

| Option | Meaning |
| --- | --- |
| `LEFT RIGHT` | Two image paths or volume names to compare |
| `--name NAME` / `--layer NAME` | Compare local and shared layers of an overlay volume |
| `--local-dir DIR` | Override overlay local directory |
| `--shared-dir DIR` | Override overlay shared directory |

### check

`cubestorcli check [--fix] {--name NAME | --file FILE}`

Verifies volume metadata. Exit codes: `0` = clean (or repaired), `1` = issues reported, `2` = unrepairable. `--fix` repairs only safe header/bitmap inconsistencies, refuses volumes that are currently mapped or locked, and patches individual fields rather than zeroing header pages.

### list volume

`cubestorcli list volume`

Scans directories and prints `name size N` without contacting `cubestord`. `overlay` merges local and shared (preferring local size on name match); `local` scans `--dir`.

| Option | Meaning |
| --- | --- |
| `--dir DIR` | Scan a single directory |
| `--local-dir DIR` | Override overlay local directory |
| `--shared-dir DIR` | Override overlay shared directory |

`list` requires a subcommand (`list exports` does not exist).

## 2. Device commands

Frontend selection comes from `--config` or `--frontend`.

### attach

`cubestorcli attach --name NAME`

NBD options:

| Option | Default | Meaning |
| --- | --- | --- |
| `--listen` | configured NBD address | Daemon TCP address |
| `--device` | kernel-chosen free `/dev/nbdN` | Explicit NBD device |
| `--timeout` | kernel default | Kernel timeout in seconds |
| `--blocksize` | volume block size | Kernel logical block size |
| `--readonly` | writable | Attach read-only |

NVMe options:

| Option | Default | Meaning |
| --- | --- | --- |
| `--listen` | configured NVMe address | Discovery / I/O TCP address |
| `--readonly` | writable | Set block device read-only (`BLKROSET`) after connect |
| `--reconnect-delay` | kernel default | `reconnect_delay` (seconds) |
| `--ctrl-loss-tmo` | kernel default | `ctrl_loss_tmo` (seconds, `-1` = unlimited) |
| `--keep-alive-tmo` | kernel default | `keep_alive_tmo` (seconds) |
| `--io-queues` | kernel default | `nr_io_queues` (`--nr-io-queues` is an alias) |

NVMe connects and disconnects directly via `/dev/nvme-fabrics` and `/sys/class/nvme` (requires `nvme_tcp` / `nvme_fabrics` kernel modules; does not depend on external `nvme-cli`). NBD's `--device` is rejected for NVMe.

ublk options:

| Option | Default | Meaning |
| --- | --- | --- |
| `--listen` | configured ublk address (`127.0.0.1:10810`) | Daemon ublk loopback TCP control address |
| `--device` | kernel-chosen free `/dev/ublkbN` | Explicit `/dev/ublkbN` device |
| `--readonly` | writable | Attach read-only |
| `--io-queues` | configured `io-queues` (default 8) | Number of hardware queues |
| `--queue-depth` | configured `queue-depth` (default 16) | Queue depth per hardware queue (`1..=1024`) |

On `overlay`, if both directories are configured, `attach` runs `prepare` first.

### detach

`cubestorcli detach {--all | --device PATH | --name NAME}`

Exactly one selector must be given. `--device` may be repeated. The device path determines the protocol (`/dev/nbdN` -> NBD, `/dev/nvmeXnY` -> NVMe, `/dev/ublkbN` -> ublk) and all three may be mixed in one command regardless of `--frontend`. `--name` and `--all` handle all active frontends; adding `--listen` scopes to that NBD or ublk daemon. `--local-dir` is only a hint for finding daemon bindings. When configured for NVMe with no NBD address, `--name` and `--all` skip scanning unrelated NBD devices.

For NBD and ublk, `detach` calls `fsync` before disconnecting; `--light` flushes dirty pages via `sync_file_range` without sending a cache flush. NVMe disconnect does not `fsync` (`--light` is accepted as a no-op).

If a ublk daemon is down, `detach` on a `/dev/ublkbN` device falls back to an offline escape hatch: it verifies the cubestor binding under `/run/cubestor/ublk/` and its `sysfs_ino`, refuses to force-detach a `LIVE` device owned by an alive process, and otherwise force-stops and deletes the `QUIESCED` kernel device via `/dev/ublk-control`.

`--listen` defaults to the configured frontend listen address and cannot be combined with NVMe devices. `--export` is NBD-only and pairs with one `--device`. NVMe disconnects via sysfs `delete_controller`.

### devices

`cubestorcli devices`

Takes no arguments. Lists `/dev/nbdN` devices bound to this daemon, attached Cubestor NVMe namespaces, and `/dev/ublkbN` devices for the configured ublk daemon (or recorded bindings). When configured for NVMe without an NBD address, unrelated NBD devices are skipped.

### flush

`cubestorcli flush --device PATH [--light]`

Flushes a block device under `/dev` (NBD, ublk, or NVMe). With `--device`, `--light` writes dirty pages back with `sync_file_range` instead of `fsync`, avoiding a backend cache flush.

Without `--device`, socket flush (`--listen` + `--name`) is only available with the NBD frontend (`NBD_CMD_FLUSH`).

### export

`cubestorcli export NAME DEST`

Reads image files directly and writes `DEST` without connecting to NBD/NVMe/ublk or reading `/dev`.

On `overlay`, reads follow the local map first, then the shared baseline, and the immutable local parent when follow is enabled and the block is unchanged.

| Option | Default | Meaning |
| --- | --- | --- |
| `NAME DEST` | required | Source volume name and destination file (must not already exist) |
| `--format raw\|cubestor` | `raw` | `raw` writes a raw file (leaving zero pages sparse); `cubestor` writes a complete standalone volume |
| `--name` | | Alternative to positional `NAME` |
| `--dir` | configured shared or local dir | Overlay shared dir or local backend dir |
| `--local-dir` | configured local dir | Overlay only |
| `--shared-dir` | configured shared dir | Overlay only (mutually exclusive with `--dir`) |
| `--follow true\|false` | configured `follow`, else `true` | Whether unchanged pages read from the parent |

For the `local` backend, use `local export` (or `export` when configured as `local`); `--local-dir` and `--shared-dir` are not accepted.

### stats

`cubestorcli stats {--unix PATH | --listen ADDR:PORT}`

Queries the control channel (`control-socket`), not the data-plane listener. Uses the configured `control-socket` when omitted. Counters are zero when `metrics` is disabled.

| Option | Default | Meaning |
| --- | --- | --- |
| `--unix` / `-U` | configured control socket | Unix control socket path |
| `--listen` | same | Loopback TCP control address |
| `--export` | all volumes | Filter to one volume name |
| `--interval` / `--watch` | single cumulative snapshot | Seconds; prints cumulative table first, then interval rates |
| `--count` | unlimited | Stop after N tables (values > 1 require `--interval`) |
| `--source` | `all` | `all`, `frontend`, `backend`, `nbd` |
| `--timestamp` | automatic in interval mode | Print local timestamp on single snapshots too |

`--unix` and `--listen` cannot be given together.
