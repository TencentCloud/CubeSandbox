# Configuration

The example is `config/cubestord.conf.example`.

```bash
cubestord --config /etc/cubestor/cubestord.conf
cubestorcli --config /etc/cubestor/cubestord.conf list volume
```

Keys are case-insensitive and `_` and `-` are equivalent. Boolean values accept `1/0`, `true/false`, `yes/no`, and `on/off`.

## `[common]`

| Key | Default | Meaning |
| --- | --- | --- |
| `threads` | 4 × online CPUs, clamped to 16–256 | Worker threads; must be at least 1 (applies to NBD, NVMe, and ublk) |
| `conn-batch` | 8 | Maximum events handled per epoll wakeup (NBD and NVMe) |
| `accept-queue` | 512 | Bounded pending-connection queue capacity in front of the fixed worker pools for `control-socket`, `ublk` control, and `nbd`/`nvme` handshakes, and the matching socket `listen(2)` backlog (`1..=65536`, backlog clamped to `128..=65535` and kernel `net.core.somaxconn`; CLI flag: `--accept-queue`) |
| `readonly` | `false` | Export every volume read-only |
| `pidfile` | unset | File held with a non-blocking exclusive lock |
| `log-level` | `info` | `error`, `warn`, `info`, or `debug` |
| `log-file` | unset | Append logs to this file |
| `stats-file` | unset | Prometheus text output |
| `metrics` | `true` | Collect per-request counters and latency |
| `perf` | `false` | Enable per-worker I/O stage latency histograms (also toggleable at runtime via `cubestorcli stats --perf-on\|--perf-off`) |
| `metrics-listen` | `127.0.0.1:19092` | HTTP `/metrics` listen address (`off` or empty disables; env `CUBESTOR_METRICS_LISTEN`) |
| `multi-instance` | `false` | Allow more than one daemon instance |
| `verify-policy` | `off` | Mismatch policy for `DATA_VERIFY` reads: `off`, `warn`, `error`, `abort`, or `fence` |
| `control-socket` | `/run/cubestor/control/<ip>-<port>.ctl` | Local control socket for `stats`, `perf`, and online policy flags (CLI flag: `--control`). Always enabled for all frontends (non-root falls back to `$XDG_RUNTIME_DIR/cubestor/control` or `$TMPDIR/cubestor-control-<uid>`). Set explicitly to override the path or bind loopback `ADDR:PORT` (mutating commands like `SET_LOCAL_FLAGS` / `attach --reclaimable` require a Unix socket). |

## `[frontend]`

Omitting `type` selects `nvme` with listen `127.0.0.1:4420`.

| Key | Default | Meaning |
| --- | --- | --- |
| `type` | `nvme` | `nvme`, `nbd`, or `ublk` |
| `listen` | `127.0.0.1:4420` for NVMe; `127.0.0.1:10809` for NBD; `127.0.0.1:10810` for ublk | Loopback TCP listener (data plane for NBD/NVMe; control endpoint for ublk) |
| `io-queues` | 4 | Default per-volume I/O queues (NVMe/ublk) or connections (NBD), static range `1..=128`; overridable via `cubestorcli attach --io-queues` and capped at runtime to `min(online CPUs, threads)` |
| `queue-depth` | 16 for ublk | Default queue depth per hardware queue (`1..=1024`); ublk only |
| `max-io-size` | protocol default (`128K` NVMe, `512K` ublk, `64M` NBD) | Optional maximum single I/O transfer size shared across all frontends (CLI flag: `--max-io-size`, power of two in `64K..=1M`, e.g. `256K`, `512K`, `1M`). Sets NVMe `MDTS`/`MAXH2CDATA`, ublk `max_io_buf_bytes`/`max_sectors`, and NBD `NBD_INFO_BLOCK_SIZE` max block size |
| `vol-read-iops` | 0 | Per-volume read IOPS limit |
| `vol-read-bandwidth` | 0 | Per-volume read bytes/second limit |
| `vol-write-iops` | 0 | Per-volume write IOPS limit |
| `vol-write-bandwidth` | 0 | Per-volume write bytes/second limit |

Zero disables a limit.

Notes on `io-queues`:
- **Default vs. hard ceiling**: For `nbd` and `nvme`, `[frontend] io-queues` seeds the default per-volume connection/queue count when `cubestorcli attach` reads the same config file; `cubestord` does not treat it as a hard ceiling for external initiators (NVMe caps `Set Features 0x07` grants to `min(online CPUs, threads)`, and NBD connection count is client-driven). For `ublk`, `cubestord` uses it directly as the default `nr_hw_queues` for `ATTACH` requests that omit `io_queues`, capped to `min(online CPUs, threads)`.

Notes on `max-io-size`:
- **Applies on new attachments**: Changing `max-io-size` and restarting `cubestord` only affects newly attached devices. Existing ublk devices recovered via `USER_RECOVERY` retain their original `max_io_buf_bytes`, and existing NVMe/NBD connections keep their previously negotiated limits until re-attached.
- **NBD kernel sync**: For NBD, `cubestorcli attach` reads the advertised `NBD_INFO_BLOCK_SIZE` maximum and writes `/sys/block/nbdN/queue/max_sectors_kb` automatically. Older CLI binaries or third-party `nbd-client` tools do not update `max_sectors_kb` (Linux defaults to 128 KiB), so values `< 128K` may trigger `EINVAL` and values `> 128K` will not take effect unless attached with a matching `cubestorcli`.
- **Interaction with `shared-cache-max-io`**: On overlay, `[backend] shared-cache-max-io` defaults to `0` (unlimited), so larger reads under `max-io-size = 512K` or `1M` still trigger `shared -> local` cache fill by default. Set a positive `shared-cache-max-io` (for example `256K`) if you want large sequential reads to bypass local caching and stream directly from the shared layer.

## `[backend]`

### `type = overlay`

| Key | Default | Meaning |
| --- | --- | --- |
| `local-dir` | required | Local writable layer |
| `shared-dir` | one of the shared adapters required | Built-in shared directory |
| `shared-plugin-so` | unset | In-process C ABI shared-store `.so` |
| `shared-plugin-so-config` | empty | Text passed unchanged to `.so` `init` |
| `shared-plugin-grpc` | unset | gRPC shared-store endpoint |
| `follow` | `true` | Read unchanged pages from a local parent |
| `shared-cache` | `all` | Cache shared reads locally; `off` disables it. With `reclaim = 2`, new fills pause below `reclaim-low` and resume at `reclaim-high`. |
| `shared-cache-max-io` | `0` | Maximum read length eligible for cache fill; 0 means unlimited |
| `local-prealloc-window` | `8M` | Sliding `fallocate(FALLOC_FL_KEEP_SIZE)` window for sequential local data allocations. Values below `2 * block_size` disable preallocation. Metadata writes always use buffered `pwrite`. |
| `local-cache-policy` | `writeback` | Local data writes: `writeback` (kernel writeback), `writebehind` (background writeback hints), or `writearound` (`O_DIRECT` writes). Reads and metadata stay buffered |
| `local-cache-writebehind-threads-max` | `4` | Daemon-wide worker limit, 1–64. One worker per shard starts on demand |
| `local-cache-writebehind-threshold` | `4M` | Per 8 MiB region, count each distinct 4 KiB unit touched once, even for partial writes. Range: `4K`–`8M` in `4K` steps. A region also becomes eligible after `local-cache-writebehind-max-age-ms` from its first write |
| `local-cache-writebehind-max-age-ms` | `1000` | Maximum age in milliseconds before a dirty 8 MiB region becomes eligible for background writeback, 1–3600000 |
| `local-cache-writebehind-max-dirty` | `256M` | Daemon-wide budget for queued and in-flight writebehind hints across shards (`8M`–`64G` in `4K` steps); divided across shards with a per-shard floor of 8 MiB |
| `local-block-remap` | `true` | Default policy for newly prepared sparse local images: decouple local physical block numbers and `alloc_bitmap` from shared (`CUBESTOR_L_INCOMPAT_BLOCK_REMAP = 0x1`). **Compatibility**: shared format is unchanged (nodes with remap on/off can share the same baseline), but older `cubestord`/`cubestorcli` binaries that do not know bit `0x1` refuse to open, `sync`, or `check --fix` remap local images — set `local-block-remap = false` during mixed-version rollouts or before downgrading |
| `reclaim` | 2 | Reclaim level 0, 1, or 2 |
| `reclaim-low` | 10% of local filesystem capacity, minimum 1 GiB (capped at 25% below 4 GiB) | Level-2 [reclaim](../design/reclaim.md) low watermark. An explicit positive MiB value overrides the default, including its floor/cap. Unreachable or conflicting watermarks log a warning and auto-adjust to safe effective values at startup. |
| `reclaim-high` | twice the effective low watermark | High watermark in MiB; must exceed low and stay within reachable filesystem capacity (otherwise logged as a warning and auto-adjusted). |
| `reclaim-interval` | 60 seconds | Scheduled reclaim scan interval. Level 2 also checks local free space every second between scans. |
| `reclaim-orphan-grace` | 600 seconds | Minimum time a local volume must stay continuously absent from a healthy shared mount before daemon level-1 reclaim deletes it as an orphan (`0` disables the grace wait; level-2 synced eviction is never delayed). |
| `shared-io-timeout` | 0 (unlimited) | Maximum seconds `cubestord` retries shared data-plane I/O across FUSE restarts/remounts or plugin/gRPC outages before returning `EIO`. `0` waits until recovery or daemon shutdown. Control-plane `open`/`list` never sleep waiting for a down shared mount — after recovery they perform one immediate stale-descriptor refresh and succeed, while during an outage they fail immediately so attach/reconnect handshakes never stall holding local locks. Note: in-process recovery only applies within the deployment orchestrator's restart/liveness window (for example, systemd `cubestor-mount.sh` and Kubernetes `livenessProbe` thresholds). |
| `local-space-reserve` | `min(100M, 5% of local fs)` (also capped below `reclaim-low` when `reclaim = 2`) | Local free-space reserve threshold (`K`/`M`/`G`/`T`, `0` disables). `cubestord` probes `fstatvfs` every 1s (200ms while low, plus early probe on write bursts); below this threshold, incoming writes defer to the frontend timer wheel for retry (`pread`/`flush`/`write_zeroes`/`detach` remain unblocked) and `shared-cache` fills pause. Values exceeding reachable filesystem capacity or `>= reclaim-low` (when `reclaim = 2`) log a warning and auto-adjust to a safe effective reserve. |
| `local-nospace-retry-timeout` | `0` (unlimited) | Maximum seconds to keep retrying deferred writes while available space stays below `local-space-reserve` before returning `ENOSPC`. `0` waits until space recovers or device stop/shutdown (still subject to host block-device I/O timeouts). Effective only when `local-space-reserve > 0`. |
| `local-*` limits | 0 | Process-wide local IOPS and bandwidth limits |
| `shared-*` limits | 0 | Process-wide shared IOPS and bandwidth limits |

`shared-dir`, `shared-plugin-so`, and `shared-plugin-grpc` are mutually exclusive. Device writes stay local with all three stores and can fail with `ENOSPC` or `EDQUOT`. `cubestorcli sync` publishes local changes to the shared baseline.

**Upgrades:** The legacy overlay keys `shared-fallback-low` and `shared-fallback-high` and their `cubestord` flags `--shared-fallback-low` and `--shared-fallback-high` still parse unsigned integers. Their values are ignored; nonzero settings produce a warning. They do not affect reclaim watermarks. Helm and one-click no longer emit these keys.

### `type = local`

| Key | Default | Meaning |
| --- | --- | --- |
| `dir` | required | Image directory |
| `follow` | `true` | Read unchanged pages from a parent in the same directory |
| `local-prealloc-window` | `8M` | Sliding `fallocate(FALLOC_FL_KEEP_SIZE)` window for sequential local data allocations. Values below `2 * block_size` disable preallocation. Metadata writes always use buffered `pwrite`. |
| `local-cache-policy` | `writeback` | `writeback`, `writebehind`, or `writearound` (same semantics as overlay) |
| `local-cache-writebehind-threads-max` | `4` | Daemon-wide worker limit, 1–64 |
| `local-cache-writebehind-threshold` | `4M` | Same per-region threshold as overlay, `4K`–`8M` in `4K` steps |
| `local-cache-writebehind-max-age-ms` | `1000` | Maximum dirty region age in milliseconds, 1–3600000 (same semantics as overlay) |
| `local-cache-writebehind-max-dirty` | `256M` | Daemon-wide writebehind dirty hint budget, `8M`–`64G` in `4K` steps (same semantics as overlay) |
| `local-space-reserve` | `min(100M, 5% of local fs)` | Local free-space reserve threshold (`0` disables; same 1s `fstatvfs` probe and frontend write-deferral semantics as overlay) |
| `local-nospace-retry-timeout` | `0` (unlimited) | Maximum seconds to keep retrying deferred writes while below `local-space-reserve` (`0` = wait until recovery/shutdown; same semantics as overlay) |
| `local-*` limits | 0 | Process-wide limits for all images in `dir` |

Shared storage, shared cache, and reclaim keys are invalid for the local backend. When `type` is omitted, `local-dir` plus shared storage selects overlay, while `dir` selects local.

### Local cache defaults

These settings configure the daemon, not the volume's Global Header cache template. `cubestorcli` uses the template to initialize new local copies. It does not write resolved daemon defaults into the volume, even with `--config`.

On both backends, `cubestord` resolves `local-cache-policy` and `local-cache-writebehind-threshold` independently on the first open of an image. A valid, nonzero local-header value overrides the corresponding daemon setting. Zero, an unknown policy, or an invalid threshold uses the daemon setting for that field without rewriting the header. `local-cache-writebehind-threads-max`, `local-cache-writebehind-max-age-ms`, and `local-cache-writebehind-max-dirty` are always daemon-wide.

For example, with daemon defaults (`writeback`, `4M`, 4 workers maximum), a volume that specifies only `writebehind` uses `4M`. A volume that specifies only `1M` still uses `writeback`; its threshold is inactive.

`writebehind` never makes foreground writes wait for queue space. Each shard tracks up to `local-cache-writebehind-max-dirty / local-cache-writebehind-threads-max` (default `256 MiB / 4 = 64 MiB`) in whole 4 KiB units, with a minimum of 8 MiB. Under load, hints may be dropped. Kernel writeback and flush/FUA semantics are unchanged.

Writable `writearound` opens require a block size of at least 4096 bytes and a multiple of 4 KiB. If the filesystem does not support `O_DIRECT` or setting `POSIX_FADV_RANDOM` fails, the open fails without falling back to `writeback`.

All users of the same open volume share the resolved settings until the last close. To change inherited defaults, restart `cubestord` with the new configuration. For explicit overrides, see [per-volume cache settings](cubestorcli.md#per-volume-cache-settings).

## `[cli]`

| Key | Default | Meaning |
| --- | --- | --- |
| `sync-iops` | 0 | `cubestorcli sync` copy operations per second |
| `sync-bandwidth` | 0 | `cubestorcli sync` bytes per second |

Command-line `--iops` and `--bandwidth` take precedence; zero means unlimited. A coalesced copy range counts as one operation.

Example overlay configuration:

```ini
[common]
threads = 16
pidfile = /run/cubestord.pid
log-level = info
metrics = true
control-socket = /run/cubestord.ctl

[frontend]
type = nvme
listen = 127.0.0.1:4420

[backend]
type = overlay
local-dir = /var/lib/cubestor/local
shared-dir = /var/lib/cubestor/shared
follow = true
```
