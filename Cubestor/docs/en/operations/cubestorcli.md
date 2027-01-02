# cubestorcli

Volume lifecycle and device attach/detach — without going through the daemon.

Run `cubestorcli --help` for the full command list and `cubestorcli <command> --help` for per-command options. Global options may appear before or after the subcommand.

```
Global: --debug  --quiet  --config FILE  --error-format text|json
```

`--config` (alias `-c`) sets the default directories, selects `overlay` vs `local` for volume commands, and selects `nbd`, `nvme`, or `ublk` for `attach`. `--frontend nbd|nvme|ublk` is a global override that takes precedence over the config file (it is omitted from the short overview help). Without a config or `--frontend`, `attach` defaults to NVMe. `detach` detects NBD, NVMe, or ublk from the device path. The `CUBESTOR_FRONTEND` environment variable also accepts `nbd`, `nvme`, or `ublk`. `--error-format text|json` (or `CUBESTORCLI_ERROR_FORMAT=text|json`, with the CLI flag taking precedence) switches stderr error diagnostics to single-line JSON for control-plane callers; see [Exit status and error format](#exit-status-and-error-format).

`--debug` prints elapsed timings to stderr when a command finishes. `--quiet` suppresses success messages for `create`, `import`, `clone`, `prepare`, `sync`, `delete`, `mark-shared`, `export`, `flush`, and `detach`, and keeps only the final summary for `reclaim`. `resize` produces no output on success. Errors always go to stderr. `info`, `list`, `devices`, `stats`, `check`, `diff`, and `attach` print their output normally.

Prefixing a command with `overlay <cmd>` or `local <cmd>` forces that backend and cross-checks it against the config `type`. For example:

```bash
cubestorcli --config cubestord.conf overlay create --size 10G --name base
cubestorcli --config cubestord.conf local list volume
```

`reclaim` is only supported on `overlay`. Use `cubestorcli help`, `cubestorcli <cmd> --help`, and `cubestorcli list volume --help` for overview, command, and list subcommand help.

When neither `--config` nor a backend prefix is given, volume commands default to `overlay` and directories must be supplied explicitly.

## Exit status and error format

Success is `0`. Command errors write a diagnostic to stderr and exit with the positive Linux `errno` (`1..=125`; values outside that range fall back to `EIO`, `5`), avoiding shell-reserved status codes (`126`, `127`, and `128 + signal`). For example, `ENOENT` is `2`, `EBUSY` is `16`, `EEXIST` is `17`, and `EINVAL` is `22`.

`diff` follows standard system `diff` semantics: `0` when logical content matches, `1` when content differs, and `>1` (Linux `errno`, with `EPERM` mapped to `EACCES`) on error. `check` keeps its existing result codes: `0` for clean or repaired, `1` for outstanding repairable issues, and `2` for unrecoverable damage. Because `check` command errors still exit with the raw Linux `errno`, `EPERM` (`1`) and `ENOENT` (`2`) overlap those result codes; callers that must distinguish command failures from check findings should inspect stdout (which receives the check report) and stderr (which receives command diagnostics) rather than relying on the exit status alone.

### Structured JSON errors (`--error-format`)

Because a single Linux `errno` can arise from distinct failure causes (for example, `ENOENT` may mean a missing `--config` file, a missing volume, a missing `import`/`clone` source, a missing daemon socket, or an unattached export in `detach`), `cubestorcli` accepts a global `--error-format=text|json` option (or the `CUBESTORCLI_ERROR_FORMAT=text|json` environment variable; the CLI flag overrides the environment variable).

- `text` (default): prints `cubestorcli: <message>` to stderr (unchanged).
- `json`: prints a single-line JSON object to stderr on command failure while leaving stdout and the process exit code unchanged (debug timing lines are suppressed on error so stderr remains a single valid JSON object). Non-error result codes such as `diff` exit `1` (content differs) and `check` exit `1`/`2` (check report findings) are not command failures and emit no JSON object on stderr:

```json
{"version":1,"code":"VOLUME_NOT_FOUND","errno":2,"errno_name":"ENOENT","command":"info","message":"info: vol1 not found"}
```

| Field | Type | Description |
| --- | --- | --- |
| `version` | integer | Schema version (`1`). |
| `code` | string | Stable semantic error code for programmatic branching. |
| `errno` | integer | Underlying positive Linux `errno` (normalized to `EIO` if none). Note that this can differ from the process exit status when `errno` is outside `1..=125` (exit status falls back to `EIO`, `5`) or in `diff` mode where `EPERM` (`1`) exits with `EACCES` (`13`). |
| `errno_name` | string | POSIX symbolic name (e.g., `ENOENT`, `EBUSY`, or `ERRNO_<N>`). |
| `command` | string (optional) | Subcommand name (e.g., `info`, `delete`, `list volume`); omitted if argument parsing fails before a command is identified. |
| `message` | string | Human-readable diagnostic (same text as `text` mode without the `cubestorcli: ` prefix). |

#### Semantic error codes (`code`)

| `code` | Typical `errno` | Meaning |
| --- | --- | --- |
| `CONFIG_NOT_FOUND` | `ENOENT` | `--config` file does not exist. |
| `CONFIG_INVALID` | `EINVAL` / `EISDIR` / `EACCES` | `--config` cannot be read, is not valid UTF-8, or fails config parsing/validation. |
| `INVALID_ARGUMENT` | `EINVAL` | Invalid CLI flag, missing option value, or invalid usage. |
| `VOLUME_NOT_FOUND` | `ENOENT` | Target volume or export does not exist. |
| `SOURCE_NOT_FOUND` | `ENOENT` | Source file (`import`) or source volume (`clone`) does not exist. |
| `VOLUME_ALREADY_EXISTS` | `EEXIST` | Target volume already exists (`create`, `clone`, `import`, `prepare`). |
| `VOLUME_BUSY` | `EBUSY` | Target volume is locked / in use by another process. |
| `VOLUME_MAPPED` | `EBUSY` | Target volume is currently mapped to a block device; detach it first. |
| `VOLUME_ALREADY_SYNCED` | `EALREADY` | Local overlay volume is already synced/published and the shared layer is `FULL`. |
| `VOLUME_CORRUPT` | `EIO` | On-disk image header or block map is malformed or not a valid Cubestor image. |
| `VOLUME_WRITE_ERROR_SEEN` | `EIO` | The operation was rejected because the volume has a recorded write or writeback failure. If the current I/O operation fails, it retains its own code, such as `NO_SPACE` or `IO_ERROR`. |
| `METADATA_MISMATCH` | `EIO` | Overlay local and shared layers have incompatible metadata, layouts, or sync state (for example, local is marked synced while shared is not `FULL`). |
| `DEVICE_NOT_ATTACHED` | `ENOENT` | `detach` found no attached device for the requested export. |
| `DAEMON_UNAVAILABLE` | `ENOENT` / `ECONNREFUSED` / `ETIMEDOUT` | Failed to connect to or reach `cubestord` control/frontend endpoint. |
| `RECLAIM_BUSY` | `EBUSY` | Another `reclaim` run already holds the reclaim lock. |
| `NOT_FOUND` | `ENOENT` | Other missing path or directory (for example, a missing `--shared-dir` in `reclaim`). |
| `ALREADY_EXISTS` | `EEXIST` | Other target path already exists (for example, an existing `export` destination file). |
| `BUSY` | `EBUSY` | Other resource busy condition. |
| `PERMISSION_DENIED` | `EACCES` / `EPERM` | Permission denied or policy rejected access. |
| `READ_ONLY` | `EROFS` | Target filesystem or volume is read-only. |
| `NO_SPACE` | `ENOSPC` / `EDQUOT` | No space left or quota exceeded. |
| `UNSUPPORTED` | `ENOTSUP` | Unsupported image version, incompatible feature bit, sync state, or operation. |
| `TIMEOUT` | `ETIMEDOUT` | Operation timed out. |
| `IO_ERROR` | `EIO` (or other) | Generic I/O or unclassified backend failure (including short/empty reads when no valid header bytes can be read). |

**Compatibility contract**: Existing specific `code` values are frozen for their documented failure modes. New optional fields may be added, and generic fallback codes (`IO_ERROR`, `NOT_FOUND`, `ALREADY_EXISTS`, `BUSY`) may be refined into more specific `code` values in future releases without bumping `version`. Control-plane consumers may ignore unknown JSON fields, but **must propagate unknown `code` values and unsupported `version` values as generic failures** rather than falling back to `errno` for idempotent success, error suppression, or operation-specific retries (for example, a future `SHARED_DIRECTORY_NOT_FOUND` carrying `ENOENT` must not be treated as a missing volume during `delete`). Only explicitly recognized `code` values for the relevant command should trigger idempotent success, error suppression, or operation-specific retries.

**Concurrent `import`**: A collision on the shared baseline or a standalone local volume returns `VOLUME_ALREADY_EXISTS` (`EEXIST`). A collision on the optional overlay local copy returns `ALREADY_EXISTS` instead. An existing name does not guarantee valid contents: `import` neither repairs nor replaces files left by older versions.

## 1. Volume commands

These commands read and write volume files directly without talking to `cubestord`.

### Per-volume cache settings

The Global Header stores a cache template that travels with the volume. The Local Header stores the raw settings for one local copy. On [first open](configuration.md#local-cache-defaults), the daemon resolves each local field against its own defaults, never against the template. There is no in-place or live update.

`create`, `import`, and `clone` on both backends, plus `overlay prepare`, accept the same two independent options:

- `--local-cache-policy inherit|writeback|writebehind|writearound` selects how the host caches local data writes. `inherit` uses the daemon policy.
- `--local-cache-writebehind-threshold 0|SIZE` sets the writeback hint threshold per 8 MiB region (`4K`–`8M`, multiples of `4K`). Each distinct 4 KiB unit touched counts once per batch, even for a partial write. `0` uses the daemon threshold. A threshold alone does not enable `writebehind`.

When setting `writearound`, `create`, `import`, `clone`, and `overlay prepare` require a block size of at least 4096 bytes and a multiple of 4 KiB. The daemon checks the block size again on writable open, including when the volume inherits `writearound`.

Omitting an option is different from explicitly requesting `inherit` or `0`:

- `create` and `import` set the template from the options and store zero for omitted fields, even with `--config`. They initialize the local copy from that template. `import` never copies cache settings from the source, even a `FULL` image.
- `clone` starts with the parent's template and replaces only the specified fields. The resulting child template initializes any local copy.
- `overlay prepare` initializes a new local copy from the template, replacing only the specified **local** fields. Explicit `inherit` or `0` stores zero for that field, bypassing the template.

For example, with an overlay configuration, publish a base and clone it with just the threshold reset:

```bash
cfg=/etc/cubestor/cubestord.conf
cubestorcli -c "$cfg" create --name cache-base --size 1G \
  --local-cache-policy writebehind --local-cache-writebehind-threshold 1M
cubestorcli -c "$cfg" sync --name cache-base
cubestorcli -c "$cfg" clone cache-base cache-child --local-cache-writebehind-threshold 0
cubestorcli -c "$cfg" info --name cache-child
```

The child's template and local copy both store `writebehind` and `0`. With daemon defaults, a region becomes eligible for a writeback hint after writes touch 1024 distinct 4 KiB units (`4M`) or `local-cache-writebehind-max-age-ms` (default `1000` ms) after the first write, whichever comes first.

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
| `--local-cache-policy` | `inherit` | [Local write policy](#per-volume-cache-settings) |
| `--local-cache-writebehind-threshold` | `0` | Per-region writeback threshold |

`local create` rejects an existing file. `overlay create` rejects an existing shared baseline. **If the baseline is missing but a regular file with the same name exists locally, creating the baseline is followed by deleting and recreating that local file**, provided it is unmapped and can be locked exclusively. This discards its data and cache preferences. The new file uses the supplied settings and inherits daemon defaults for omitted fields.

### import

`cubestorcli import --file FILE --name NAME [--node-id ID]`

Imports a raw image or a complete (`FULL`) Cubestor volume into a new v1 volume. Cubestor sources are detected by magic and must have `FULL` set. Other options match `create`. Virtual size must align to block size (default 4096 for raw sources, or the source block size for Cubestor sources).

On `overlay`, if `--local-dir` is neither supplied nor configured, `import` writes only the shared baseline, including the cache template. The first `prepare` or `attach` initializes a local copy from that template. With a local directory, `import` creates both layers.

`import` writes and syncs private `.import.<uuid>.<node-id>` files before publishing each with an atomic no-replace rename. The `.import.` prefix is reserved. `--node-id` labels temporary files only; it defaults to `unknown` and accepts 1–214 ASCII letters, digits, dots, underscores or hyphens (except `.` and `..`). No volume lock is required. Concurrent writers can upload in parallel, but only one can publish a given name. A crash may leave hidden staging files; retries use fresh names and do not delete other attempts.

The shared rename commits first. If directory sync or local publication fails, the command reports the error without removing the published baseline. Check the shared volume before retrying; use `prepare` for a missing local copy. An RPC failure can leave the rename outcome unknown. Backends without [atomic rename support](../design/storage-plugin.md#atomic-import) return `UNSUPPORTED`; there is no non-atomic fallback.

```bash
cubestorcli import --file disk.raw --dir /mnt/shared --name disk \
  --local-cache-policy writebehind --local-cache-writebehind-threshold 2M
cubestorcli prepare --name disk --shared-dir /mnt/shared --local-dir /var/lib/cubestor/local
```

For example, pin a single-file volume to `writeback` even if the daemon uses `writebehind`:

```bash
cubestorcli local import --dir /var/lib/cubestor/volumes --file disk.raw \
  --name disk --local-cache-policy writeback
```

### clone

`cubestorcli clone SRC DST`

With a local source, `clone` copies the image file(s) and updates `priority` and local-header identity (`name`, `uuid`, `base_*`, `--follow`) on the local target. On `overlay`, the shared target gets the child's cache template immediately; its `priority` is updated on subsequent `sync`.

All clones, including shared-only clones, inherit the parent's **Global Header template**, never the parent's local overrides or runtime values, regardless of `--follow`. Pass `--local-cache-policy inherit --local-cache-writebehind-threshold 0` to reset both child template fields to zero.

If the source local layer does not exist on this host (the volume exists only in `shared`), `clone` copies only the shared baseline and does not create a local target file; `--follow` does not apply in that case, the destination baseline keeps the source baseline's `priority`, and the local layer is materialized later by `prepare` / `attach`.

For example, on a second host with access to the published `cache-base` above but no local copy, set the child's template threshold to `2M`, then use the daemon threshold on this host only:

```bash
cfg=/etc/cubestor/cubestord.conf
cubestorcli -c "$cfg" clone cache-base remote-child --local-cache-writebehind-threshold 2M
cubestorcli -c "$cfg" prepare --name remote-child --local-cache-writebehind-threshold 0
cubestorcli -c "$cfg" info --name remote-child
```

Both policies are `writebehind`. The global threshold is `2097152` bytes and the local threshold is `0`. Cloning `remote-child` without options or rebuilding its local layer after reclaim defaults to `2M`.

| Option | Meaning |
| --- | --- |
| `SRC DST` (`--src` / `--dst` on overlay) | Source and destination volume names |
| `--follow true\|false` | Whether unchanged pages may read from the immutable local parent (default `false`) |
| `--readonly` | Make the cloned local image read-only. This does not make it reclaimable. |
| `--priority` / `--type` | Same as `create`; default priority 0 |
| `--local-cache-policy` / `--local-cache-writebehind-threshold` | Replace the corresponding [child template field](#per-volume-cache-settings) and initialize it in any local copy |
| `--dir` / `--shared-dir` / `--local-dir` | Override configured directories |

Source and destination names must differ. Existing targets fail. Local and shared directories cannot be the same directory.

`clone` rejects `--reclaimable` because the child may contain unpublished writes copied from its parent. On overlay, a successful `sync` of the child sets `RECLAIMABLE` and `READONLY`.

### resize

`cubestorcli resize --name NAME --size SIZE`

Grows a volume only. The new size must be a multiple of the block size. Shrinking, keeping the same size, misaligned sizes, and open volumes are rejected.

`overlay` grows both local and shared in a two-phase prepare-then-commit flow and normally requires matching block size, chunk layout, and current virtual size on both sides. If a previous overlay resize was interrupted after committing the shared header (`shared > local`), re-running `resize` with `--size` greater than or equal to the committed shared size resumes and completes the resize (shrinking below the committed size or a `local > shared` mismatch is still rejected). `local` uses `cubestorcli local resize --dir DIR --name NAME --size SIZE` to grow the single file.

Existing chunk capacities and data offsets stay unchanged. When the new virtual size exceeds current capacity, sparse chunks are appended and only `virtual_size` and `chunk_count` are updated in the header. See [volume-format.md](../design/volume-format.md).

| Option | Meaning |
| --- | --- |
| `--name` | Volume name |
| `--size` | New virtual size (`K`/`M`/`G`/`T`) |
| `--dir` / `--shared-dir` | Overlay shared directory or configured shared store |
| `--local-dir` | Overlay local directory |

### sync

`cubestorcli sync --name NAME [--iops N] [--bandwidth RATE]`

On `overlay`, publishes local modifications to the shared baseline. `sync` never promotes local cache overrides into the template. `--name` may be repeated. On `local`, rate-limit options are accepted as no-ops without copying. Both backends reject `sync` and cloning from a local volume marked [`write_error_seen`](#info). Retrying after freeing space does not clear the marker.

`--iops` and `--bandwidth` override `[cli] sync-iops` and `sync-bandwidth` (`0` = unlimited). One coalesced range counts as one I/O.

A local layer that is already `SYNCED` cannot be synced again; clone a new layer first.

**Consistency requirements**:
- **No active writers**: Callers must ensure all writes to the volume have stopped and been flushed before running `sync` (for example, publish from a frozen/read-only snapshot clone). Live `sync` alongside active read-only sessions is supported—once `sync` writes `SYNCED` to the local header, `cubestord` immediately observes it through the shared mapping and rejects subsequent device writes with `EROFS`—but concurrent writing during `sync` is not supported.
- **Immutable baselines and unique volume names**: Once published (`FULL`), a shared baseline is immutable across all nodes. Do not overwrite or reuse a published volume name via delete-and-recreate; remote nodes hold open descriptors and cached shared metadata bound to the original volume identity (UUID and layout) and reject replaced files.

### delete

`cubestorcli delete --name NAME`

On `overlay`, deletes both local and shared files. `--name` may be repeated. Detach open or attached volumes before deleting.

### reclaim

`cubestorcli reclaim [--level 0|1|2]`

> **Warning: omitting `--level` runs level 2, which can delete files.** Both levels 1 and 2 can immediately delete a local volume as an orphan if its matching shared baseline is missing. This includes `UNSYNCED` volumes and can permanently destroy unpublished writes. The CLI uses neither the daemon's startup mount fingerprint nor its default 600-second grace period.

Use the daemon for routine reclamation. Before running reclaim manually, verify that `shared-dir` points to the intended storage and is accessible. Checking that the directory exists is insufficient: unmounting JuiceFS can expose an empty underlying directory. Then run `cubestorcli reclaim --level 0` with the same configuration to list candidates without deleting files. Stop if you cannot verify the mount or if a volume you expect to find on shared storage appears as an `orphan`.

Overlay only. Level 2 uses `--reclaim-low` / `--reclaim-high`, computed from filesystem size when not configured. Reclaim skips volumes carrying the legacy `FALLBACK` flag. See [local space reclamation](../design/reclaim.md).

Reclaim removes local overrides. If the shared baseline still exists, the next `prepare` or automatic `attach` uses its original template by default. To restore host-specific overrides, pass them to `prepare` before `attach`.

### mark-shared

`cubestorcli mark-shared {--name NAME | --file FILE}`

Marks already-mapped local data blocks with `FROM_SHARED`. Reads still come from the local file, while the next `sync` skips those blocks. `--name` may be repeated.

### set-local-flags / clear-local-flags

`cubestorcli set-local-flags {--name NAME | --file FILE} [--readonly] [--reclaimable]`
`cubestorcli clear-local-flags {--name NAME | --file FILE} [--readonly] [--reclaimable]`

Sets or clears user-controllable local header policy flags (`--readonly`, `--reclaimable`) on an offline local image. At least one flag must be specified explicitly; internal consistency flags (`follow`, `delta`, `fallback`) cannot be modified manually. Writable volumes cannot carry `RECLAIMABLE`: setting `--reclaimable` requires `READONLY` (overlay only), and clearing `--readonly` while `RECLAIMABLE` is set requires also passing `--reclaimable`. `--name` may be repeated with `--local-dir` (or `--dir`).

To set `--reclaimable`, identify the overlay backend with `--local-dir DIR --name NAME`, an overlay config, or the `overlay` prefix. A bare `--file` or `--dir` cannot identify the backend. For example: `cubestorcli overlay set-local-flags --file /path/to/local/vol --readonly --reclaimable`.

Clearing both flags does **not** undo publication. On a `SYNCED` overlay, device writes still fail with `EROFS`, and level-2 reclaim can still select the image (`reason=synced`) if the other safety checks pass. Offline `resize` checks `READONLY` independently, so clearing it removes that restriction.

### prepare

`cubestorcli prepare --name NAME [--readonly] [--reclaimable] [--local-block-remap[=BOOL]] [--local-cache-policy POLICY] [--local-cache-writebehind-threshold 0|SIZE]`

When creating a local layer, `overlay prepare` copies each omitted [cache setting](#per-volume-cache-settings) from the shared template. Explicit options affect only the Local Header: `inherit` or `0` selects the daemon default for that field even if the template is nonzero. `prepare` sets the requested policy flags on new local images. `--reclaimable` requires `--readonly`.

If a valid local layer already exists, `prepare` requires each requested flag to be set and each explicit cache value to match its **stored local** field. Omitted options impose no requirements. For example, `--readonly` accepts a layer with both flags, but `--readonly --reclaimable` fails on a layer with only `READONLY`. An explicit `inherit` or `0` conflicts with a nonzero stored field. Neither success nor failure changes the existing header. Use `set-local-flags` / `clear-local-flags` to change flags offline.

On `local`, `prepare` does nothing. It accepts and ignores `--local-block-remap[=BOOL]` for compatibility but rejects cache options, `--readonly` and `--reclaimable`.

For a published image, a fully read, all-zero page means the local header is absent and the local layer can be recreated. On a read error or truncated local header, `prepare` (including preparation triggered by `attach`) fails and leaves the file in place.

On `overlay`, creates a local layer from the shared baseline header without copying data blocks. `--name` may be repeated. `--local-block-remap` overrides `local-block-remap` from `--config` when creating a new local image (an existing valid local file keeps its stored feature bit). **Compatibility**: enabling `--local-block-remap=true` sets `local_incompat_features = 0x1` on the local file only (the shared baseline format is unchanged); older `cubestord` / `cubestorcli` versions safely refuse to open, `sync`, or `check --fix` that local file.

On `overlay`, `prepare` writes and syncs a private `.prepare.<uuid>` file before atomically renaming it to the volume name without overwriting an existing file. The `.prepare.` prefix is reserved. If initialization fails or another process publishes first, `prepare` attempts to remove its own temporary file. A crash, SIGKILL or OOM kill can leave this file behind. Retries use fresh names and do not remove leftovers. Only delete a leftover file after confirming that no active operation is using it.

### info

`cubestorcli info --name NAME [--dir DIR] [--size]`

**Check a volume for write errors** with `cubestorcli info --name NAME`. Look for `write_error_seen` in `local_flags`, for example `local_flags delta write_error_seen`. Older CLIs display the same bit as `write_error`. On overlay inspect `layer local`, not `layer shared`. On local there is just one image. Use `cubestorcli info --dir /path/to/local --name NAME` to inspect only the local copy. `--size` omits flags.

`info` reads the file, not the daemon's in-memory state. If the daemon logs `setting WRITE_ERROR_SEEN`, also check for `cannot persist WRITE_ERROR_SEEN`. If writing the marker failed, the daemon still rejects managed light flushes for that open volume, but `info` may not show the marker. Its absence does not prove a snapshot is valid. See [protection limits and recovery](../design/constraints.md#emergency).

Full `info` shows the template (`global_cache_policy`, `global_cache_writebehind_threshold`) and the local copy's raw settings (`local_cache_policy`, `local_cache_writebehind_threshold`). Policies appear by name and thresholds in decimal bytes (`1M` appears as `1048576`). `info` does not resolve `inherit` or `0` to daemon defaults.

Full `info` scans every chunk map; avoid polling large volumes frequently. For capacity alone, `--size` prints a single virtual-size line (preferring local on overlay, falling back to shared).

### diff

`cubestorcli diff LEFT RIGHT` or `cubestorcli diff --name NAME`

Compares logical contents. Exit code `0` means identical, `1` means different, and `>1` (positive Linux `errno`, with `EPERM` mapped to `EACCES`) indicates a command error. Positional arguments may be two image paths or two volume names. `--name` compares local vs shared for an overlay volume (`--layer` is a compatibility alias).

| Option | Meaning |
| --- | --- |
| `LEFT RIGHT` | Two image paths or volume names to compare |
| `--name NAME` / `--layer NAME` | Compare local and shared layers of an overlay volume |
| `--local-dir DIR` | Override overlay local directory |
| `--shared-dir DIR` | Override overlay shared directory |

### check

`cubestorcli check [--fix] {--name NAME | --file FILE}`

Verifies volume metadata. Exit codes: `0` = clean (or repaired), `1` = issues reported, `2` = unrepairable (written to stdout). Command failures write diagnostics to stderr with no stdout report and exit with the positive Linux `errno`, so `EPERM` (`1`) and `ENOENT` (`2`) overlap the check result codes — inspect stdout/stderr to distinguish them. `--fix` refuses mapped or locked volumes. It normally patches individual fields. When rebuilding a local header, for example after a corrupt allocation page count, it preserves the raw cache policy and threshold if the header layout is trustworthy. It refuses to rebuild a local header that cannot be read in full.

`check --file FILE` and `check --dir DIR --name NAME` cannot distinguish an overlay local layer from a local-backend image by the header alone. They preserve `READONLY | RECLAIMABLE` unless `local check` or a local backend config identifies the file as local-only. `RECLAIMABLE` without `READONLY` is always invalid; `--fix` clears `RECLAIMABLE`.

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
| `--control` | configured `control-socket` or `<control-dir>/<ip>-<port>.ctl` (`/run/cubestor/control` for root, `$XDG_RUNTIME_DIR`/`$TMPDIR` for non-root) | Daemon Unix control socket (used by `--reclaimable`) |
| `--device` | kernel-chosen free `/dev/nbdN` | Explicit NBD device |
| `--timeout` | kernel default | Kernel timeout in seconds |
| `--blocksize` | volume block size | Kernel logical block size |
| `--readonly` | writable | Request read-only access for this NBD attachment via `NBD_FLAG_READ_ONLY`. Omitting it does not override a read-only export. |
| `--reclaimable` | false | Mark the attached overlay volume `READONLY \| RECLAIMABLE` via the daemon control socket while the daemon holds the file lock (requires `--readonly`) |
| `--io-queues` | configured `io-queues` (default 4) | Number of NBD connections per device (`1..=128`, capped at runtime to `min(online CPUs, threads)`); `--nr-io-queues` is an alias |

Older clients may have left a separate block-device read-only flag on a reused `/dev/nbdN`. Upgrading the CLI does not clear that flag. If a writable attachment still rejects writes, check `blockdev --getro /dev/nbdN` and confirm the device policy before changing it.

NVMe options:

| Option | Default | Meaning |
| --- | --- | --- |
| `--listen` | configured NVMe address | Discovery / I/O TCP address |
| `--control` | configured `control-socket` or `<control-dir>/<ip>-<port>.ctl` (`/run/cubestor/control` for root, `$XDG_RUNTIME_DIR`/`$TMPDIR` for non-root) | Daemon Unix control socket (used by `--reclaimable`) |
| `--readonly` | writable | Set block device read-only (`BLKROSET`) after connect |
| `--reclaimable` | false | Mark the attached overlay volume `READONLY \| RECLAIMABLE` via the daemon control socket while the daemon holds the file lock (requires `--readonly`) |
| `--reconnect-delay` | kernel default | `reconnect_delay` (seconds) |
| `--ctrl-loss-tmo` | kernel default | `ctrl_loss_tmo` (seconds, `-1` = unlimited) |
| `--keep-alive-tmo` | 120 | `keep_alive_tmo` passed to the kernel for new connections (seconds). With `0`, the kernel may use its own default instead of disabling Keep Alive. |
| `--io-queues` | configured `io-queues` (default 4) | `nr_io_queues` (`1..=128`, capped at runtime to `min(online CPUs, threads)`); `--nr-io-queues` is an alias |

NVMe connects and disconnects directly via `/dev/nvme-fabrics` and `/sys/class/nvme` (requires `nvme_tcp` / `nvme_fabrics` kernel modules; does not depend on external `nvme-cli`). NBD's `--device` is rejected for NVMe.

`--keep-alive-tmo` controls Keep Alive on an established connection. `--ctrl-loss-tmo` sets the reconnect budget after connection loss. It can be shorter than the Keep Alive timeout. Setting only `--ctrl-loss-tmo` leaves Keep Alive at 120 seconds and does not shorten failure detection.

ublk options:

| Option | Default | Meaning |
| --- | --- | --- |
| `--listen` | configured ublk address (`127.0.0.1:10810`) | Daemon ublk loopback TCP control address |
| `--control` | configured `control-socket` or `<control-dir>/<ip>-<port>.ctl` (`/run/cubestor/control` for root, `$XDG_RUNTIME_DIR`/`$TMPDIR` for non-root) | Daemon Unix control socket (used by `--reclaimable`) |
| `--device` | kernel-chosen free `/dev/ublkbN` | Explicit `/dev/ublkbN` device |
| `--readonly` | writable | Attach read-only |
| `--reclaimable` | false | Mark the attached overlay volume `READONLY \| RECLAIMABLE` via the daemon control socket while the daemon holds the file lock (requires `--readonly`) |
| `--io-queues` | configured `io-queues` (default 4) | Number of hardware queues (`1..=128`, capped at runtime to `min(online CPUs, threads)`); `--nr-io-queues` is an alias |
| `--queue-depth` | configured `queue-depth` (default 16) | Queue depth per hardware queue (`1..=1024`) |

`attach` takes no cache options. On `overlay`, if both directories are configured, it runs `prepare` first (without setting `RECLAIMABLE` ahead of time). An existing layer keeps its stored settings; a new layer copies both fields from the shared template. Passing `--readonly --reclaimable` to `attach` defers marking `READONLY | RECLAIMABLE` until the daemon holds the volume's exclusive file lock, avoiding any race with the background reclaim thread between `prepare` and `attach`.

### detach

`cubestorcli detach {--all | --device PATH | --name NAME}`

Exactly one selector must be given. `--device` may be repeated. The device path determines the protocol (`/dev/nbdN` -> NBD, `/dev/nvmeXnY` -> NVMe, `/dev/ublkbN` -> ublk) and all three may be mixed in one command regardless of `--frontend`. `--name` and `--all` handle all active frontends; adding `--listen` scopes to that NBD or ublk daemon. `--local-dir` is only a hint for finding daemon bindings. When configured for NVMe with no NBD address, `--name` and `--all` skip scanning unrelated NBD devices.

Stop writers before detaching. Before disconnecting an active writable device, `detach` waits for dirty device pages to be written back via `sync_file_range`. It skips writeback for read-only devices. If writeback fails, it still attempts to disconnect and returns an error.

For a writable NVMe controller that is not `live` (for example, while reconnecting), `detach` skips writeback and still attempts to disconnect. It returns an error (`ENOTCONN`) even if removal succeeds. In a batch, the CLI continues processing other NVMe controllers and reports the first error. It removes a binding only after confirming that the original controller is gone.

`detach` does not call device `fsync` or guarantee local durability. Even in Emergency the CLI does not issue an extra flush, but it may still wait for the backend's [last close](../design/data-plane.md#close). For local durability, run [`cubestorcli flush --device PATH`](#flush) and verify success before detaching.

If a ublk daemon is down, `detach` on a `/dev/ublkbN` device falls back to an offline escape hatch: it verifies the cubestor binding under `/run/cubestor/ublk/` and its `sysfs_ino`, refuses to force-detach a `LIVE` device owned by an alive process, and otherwise force-stops and deletes the `QUIESCED` kernel device via `/dev/ublk-control`.

`--listen` defaults to the configured frontend listen address and cannot be combined with NVMe devices. `--export` is NBD-only and pairs with one `--device`. NVMe disconnects via sysfs `delete_controller`.

### devices

`cubestorcli devices`

Takes no arguments. Lists `/dev/nbdN` devices bound to this daemon, attached Cubestor NVMe namespaces, and `/dev/ublkbN` devices for the configured ublk daemon (or recorded bindings). When configured for NVMe without an NBD address, unrelated NBD devices are skipped.

### flush

`cubestorcli flush --device PATH [--light]`

Flushes a block device under `/dev` (NBD, ublk, or NVMe). Quiesce writers before taking a snapshot. `--light` waits for device page writeback using `sync_file_range`. For a recognized Cubestor attachment it then asks the owning daemon to check `WRITE_ERROR_SEEN` via `CHECK_WRITE` on its Unix control socket. A changed binding, failed check or write error fails the command.

Upgrade the daemon before the CLI. Both must support `VOLUME_WRITE_ERROR_SEEN` to distinguish the marker from a current I/O failure. With mixed versions the marker may produce only `IO_ERROR`, and a CLI that expects the old success reply may return `EPROTO` in Emergency.

Normally the CLI checks once and success does not guarantee durability: delayed backend errors can still surface later. If Emergency is active at the first check, the CLI calls `fsync` once on the original block device descriptor to flush through the data plane. On success it verifies the binding again and rechecks `WRITE_ERROR_SEEN` with the same daemon. Remaining in Emergency does not trigger another flush. Unmanaged devices get device writeback only. Unlike `flush --light`, [`detach`](#detach) does not issue `CHECK_WRITE`.

Without `--device`, socket flush (`--listen` + `--name`) is only available with the NBD frontend (`NBD_CMD_FLUSH`).

### export

`cubestorcli export NAME DEST`

Reads image files directly and writes `DEST` without connecting to NBD/NVMe/ublk or reading `/dev`.

On `overlay`, reads follow the local map first, then the shared baseline, and the immutable local parent when follow is enabled and the block is unchanged. If the parent is already marked `WRITE_ERROR_SEEN` when opened, both formats use the child's own copy instead.

Before copying, `--format cubestor` checks local device mappings and returns `EBUSY` (`VOLUME_MAPPED`) if it finds a writable NBD, NVMe/TCP or ublk device for the volume. Detach all writable devices first. Read-only devices may stay attached. This check does not prevent new attachments; keep writers stopped throughout the export.

For `--format cubestor`, the CLI checks `local_flags` before loading each source map and again before writing the destination header. A persisted [`WRITE_ERROR_SEEN`](#info) on the local or shared layer returns `EIO` (`VOLUME_WRITE_ERROR_SEEN`). The same applies if the selected parent acquires the marker during export, since some data may already have been read from it. File checks cannot detect errors recorded only in daemon memory.

The default `raw` format remains available for recovery. Raw files carry no volume flags and a successful export does not establish data integrity.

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

Queries the control channel (`control-socket`), not the data-plane listener. Uses the configured `control-socket` or the frontend default `/run/cubestor/control/<ip>-<port>.ctl` when omitted. I/O counters are zero when `metrics` is disabled, while accept-queue rejection counters (`control_rejected`, `ublk_control_rejected`, `handshake_rejected`, `nvme_handshake_rejected`) still increment.

`cubestorcli stats --source backend` (without `--export`) reports backend space pressure, not an individual volume's write error. Use [`info`](#info) for that.

- `local_space_emergency_active`: `1` while in Emergency. `local_space_emergency_threshold_bytes` is the effective threshold; `0` disables monitoring.
- `local_total_bytes` and `local_available_bytes`: capacity and available space from the last successful sample. A failed probe leaves the previous values visible. Both fields are omitted when monitoring is disabled.
- `local_prealloc_paused` and `local_cache_fill_paused`: `1` means preallocation or new cache fills, respectively, are paused. The latter matters for overlay and may stay `1` after Emergency ends because of level-2 reclaim.

| Option | Default | Meaning |
| --- | --- | --- |
| `--unix` / `-U` | configured control socket | Unix control socket path |
| `--listen` | same | Loopback TCP control address |
| `--export` | all volumes | Filter to one volume name (volume stats view only) |
| `--interval` / `--watch` | single cumulative snapshot | Seconds; prints cumulative table first, then interval rates |
| `--count` | unlimited | Stop after N tables (values > 1 require `--interval`) |
| `--source` | `all` | `all`, `frontend`, `backend`, `nbd` |
| `--timestamp` | automatic in interval mode | Print local timestamp on single snapshots too |
| `--perf` | false | Show per-worker × I/O stage `p50/p90/p99` latency breakdown (with stage legend and `ALL` summary row) |
| `--perf-on` | false | Enable daemon stage-level perf collection at runtime |
| `--perf-off` | false | Disable daemon stage-level perf collection at runtime |
| `--perf-reset` | false | Reset daemon stage-level perf histograms |
| `--op` | `all` | Filter `--perf` by op: `all`, `read`, `write`, `flush`, or `other` |
| `--all-stages` | false | Always display all stage columns with `--perf` (including `throttle`) |

`--unix` and `--listen` cannot be given together.
