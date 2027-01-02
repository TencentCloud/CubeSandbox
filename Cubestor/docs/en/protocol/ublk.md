# ublk

The ublk frontend exposes volumes as Linux `/dev/ublkbN` block devices backed by kernel `ublk_drv` and `io_uring`.

One `cubestord` hosts all attached ublk devices on a sharded inline `io_uring` worker pool and listens on a loopback TCP control endpoint (default `127.0.0.1:10810`) for `cubestorcli attach`, `detach`, `devices`, and mapping checks. Non-loopback listen addresses are rejected.

## Kernel requirements

`cubestord --frontend ublk` probes `/dev/ublk-control` via `UBLK_U_CMD_GET_FEATURES` at startup and refuses to start if requirements are not met:

| Requirement | Detail |
| --- | --- |
| Kernel version | Linux >= 6.6 with `ublk_drv` loaded |
| Privileges | Access to `/dev/ublk-control` and `/dev/ublkcN` (`CAP_SYS_ADMIN`) |
| Required flags | `UBLK_F_USER_COPY`, `UBLK_F_USER_RECOVERY`, `UBLK_F_USER_RECOVERY_REISSUE`, `UBLK_F_CMD_IOCTL_ENCODE` |
| Optional flag | `UBLK_F_URING_CMD_COMP_IN_TASK` (enabled automatically when advertised by the kernel) |

## Worker pool and data path

Worker count follows `[common] threads` (default: online CPUs × 4, clamped to 16–256). Each worker thread owns:

- One `io_uring` (512 SQEs / 4096 CQEs, standard 64-byte `UringCmd16` SQEs).
- One reusable thread-local I/O buffer used with `UBLK_F_USER_COPY` (`pread` / `pwrite` on `/dev/ublkcN` at kernel-encoded user-copy offsets).
- One local timer heap for deferred rate-limit retries.

Hardware queues (`io-queues`, default 4, capped to `min(online CPUs, threads)`) of attached devices are distributed across the least-loaded workers, so one daemon can host thousands of `/dev/ublkbN` devices without per-device thread explosion. Requests execute inline on the worker owning that queue with no cross-thread handoff on the hot path. When a request hits a token-bucket rate limit, the worker defers it onto its local timer heap instead of sleeping, so other devices sharing the worker keep running.

## Block parameters and supported operations

| Parameter | Value |
| --- | --- |
| Logical block size | Volume minimum block size (power of two, `512`..=host page size) |
| Physical / optimal block size | Volume preferred block size, clamped to the largest power of two `<= max_io_bytes` |
| `max_io_bytes` | Up to 512 KiB |
| `io-queues` | Default 4 (`1..=128`, capped at runtime to `min(online CPUs, threads)`) |
| `queue-depth` | Default 16 (`1..=1024` per hardware queue) |

Read-only exports set `UBLK_ATTR_READ_ONLY`. Writable exports advertise `UBLK_ATTR_VOLATILE_CACHE` and `UBLK_ATTR_FUA` according to session capabilities, and advertise write-zeroes via `UBLK_PARAM_TYPE_DISCARD` (`max_write_zeroes_sectors = max_sectors`, `max_discard_sectors = 0`).

| Operation | Behavior |
| --- | --- |
| `UBLK_IO_OP_READ` | Read from volume, copy data into kernel via `/dev/ublkcN` `pwrite` (`UBLK_F_USER_COPY`) |
| `UBLK_IO_OP_WRITE` | Copy data from kernel via `/dev/ublkcN` `pread`, write to volume; supports `UBLK_IO_F_FUA` |
| `UBLK_IO_OP_FLUSH` | Flush accepted writes for the volume |
| `UBLK_IO_OP_WRITE_ZEROES` | Mark range as explicit zeroes; supports `UBLK_IO_F_NOUNMAP` and `UBLK_IO_F_FUA` |

Unsupported operations and constraints:

- `UBLK_IO_OP_DISCARD` is not supported (`max_discard_sectors = 0`; returns `-EOPNOTSUPP`).
- Zone commands are not supported.
- Export names containing whitespace or NUL bytes are rejected.
- Writes and write-zeroes on read-only exports fail with `-EROFS` / read-only error.

## Loopback control protocol

The TCP loopback listener accepts line-oriented commands (max 4096 bytes per line, served by a fixed pool of 8–32 control workers backed by a bounded pending queue defaulting to 512 via `[common] accept-queue`, which also sizes the TCP `listen` backlog; queue overflow returns explicit `error busy` counted in `cubestor_ublk_control_rejected_total`, 5 s command read/reply timeout, 60 s client RPC timeout):

| Command | Arguments | Purpose |
| --- | --- | --- |
| `ATTACH` | `<export> [dev_id=N] [readonly=0\|1] [io_queues=N] [queue_depth=N]` | Open volume, create/start `/dev/ublkbN`, record bindings |
| `DETACH` | `dev_id=N \| name=<export> \| all` | Remove bindings, stop/drain queues, delete `/dev/ublkbN`, close session |
| `LIST` | — | Return all attached devices (`dev_id`, size, block size, readonly, queues, depth, export) |
| `LOOKUP` | `<export>` | Check whether `<export>` is attached and return its `dev_id` |
| `LOOKUP_DEV` | `<dev_id>` | Check whether `<dev_id>` is managed by this daemon in O(1) and return its export name |

## Device bindings and `USER_RECOVERY`

Every attached device writes two records atomically:

- `/run/cubestor/ublk/ublkb<id>`: ublk-specific binding (`dev_id`, `listen`, `export`, `readonly`, `io_queues`, `queue_depth`, `max_io_bytes`, `size`, `blocksize`, `pid`, `sysfs_ino`).
- `/run/cubestor/bindings/<major>:<minor>`: unified frontend-neutral device record (see [observability.md](../design/observability.md)).

`sysfs_ino` records the kernfs inode of `/sys/block/ublkb<id>` so recovery and offline detach can verify kernel device identity and guard against `dev_id` reuse.

When `cubestord` stops (graceful `SIGTERM` / `SIGINT` / `SIGHUP` or crash):

1. Graceful shutdown stops the worker pool, flushes open writable volumes in parallel, and closes all `/dev/ublkcN` descriptors.
2. Because devices are created with `UBLK_F_USER_RECOVERY | UBLK_F_USER_RECOVERY_REISSUE`, closing `/dev/ublkcN` transitions `/dev/ublkbN` from `LIVE` to `QUIESCED` rather than deleting it. Kernel mounts stay intact and in-flight/new I/O waits.
3. When a new `cubestord` starts on the same `--listen` address, it scans `/run/cubestor/ublk/`, verifies each binding's `sysfs_ino` and device flags, and recovers all `QUIESCED` devices in parallel (`START_USER_RECOVERY` → re-open `/dev/ublkcN` → re-register queues → `END_USER_RECOVERY`). Recovery works even if the restarted daemon has fewer `--threads` than a device's `nr_hw_queues`.

If a daemon will not be restarted, `cubestorcli detach --device /dev/ublkbN` (or `--name` / `--all`) acts as an offline escape hatch: it verifies the cubestor binding and `sysfs_ino`, refuses to force-detach a `LIVE` device owned by an alive process, and otherwise force-stops and deletes the `QUIESCED` kernel device via `/dev/ublk-control`.

## `--run` environment variables

Available to the child command:

| Variable | Value |
| --- | --- |
| `CUBESTOR_FRONTEND` | `ublk` |
| `ublk_addr` | Bound loopback IP |
| `ublk_port` | Actual bound port (kernel-assigned when `--listen 127.0.0.1:0`) |
