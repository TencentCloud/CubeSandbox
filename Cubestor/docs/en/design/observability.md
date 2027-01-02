# Observability

## Logging

The default log level is `info`; `--log-level` also accepts `error`, `warn`, and `debug`. `--daemon` additionally sends logs to syslog. `--log-file` stays open and is reopened only when a log line finds that the path now names a different file, such as after rotation. `SIGHUP` still stops the daemon. `SIGUSR1` writes the current Prometheus text to the log.

Frontend startup logs include the bound address, for example `listening nbd tcp 127.0.0.1:10809`, `nvme listening 127.0.0.1:4420`, or `ublk listening 127.0.0.1:10810 ...`.

Routine NVMe controller and I/O queue events and NBD connection events are logged at `debug`. An NVMe keep-alive timeout is a `warn`. Repeated handshake failures are sampled by frontend and error message.

With metrics enabled, all frontend requests taking at least 100 ms count as slow. For successful requests under 1 s, the daemon logs one slow warning per frontend and operation per second across all volumes. Slow failures and requests taking at least 1 s bypass this sampling. Both slow I/O and handshake sampling report skipped repeats as `suppressed N` on the next matching log after the one-second window. Use `--log-level debug` to see every occurrence.

## Metrics

Metrics are enabled by default (`metrics = true`) and exposed over HTTP at `/metrics` on `metrics-listen` (default `127.0.0.1:19092`; set `metrics-listen = off` or `CUBESTOR_METRICS_LISTEN=off` to disable). `--debug` also enables collection. `--stats-file` is atomically replaced with Prometheus text roughly every ten seconds and after `SIGUSR1`.

The output includes frontend and backend request counts, bytes, errors, latency buckets, NBD connection counts, and accept-queue rejection counters (`cubestor_control_rejected_total`, `cubestor_ublk_control_rejected_total`, `cubestor_nbd_handshake_rejected_total`, and `cubestor_nvme_handshake_rejected_total`). With metrics disabled (`metrics = false`), I/O and connection counters remain zero, while accept-queue rejection counters still increment so queue overflows remain visible in `/metrics` and `STATS`.

## Stats channel

The control socket (`control-socket` / `--control`, defaulting to `/run/cubestor/control/<ip>-<port>.ctl` for root or `$XDG_RUNTIME_DIR`/`$TMPDIR` for non-root on every frontend) creates a separate local Unix or loopback TCP listener that is not part of the NBD, NVMe, or ublk data protocols. `cubestorcli stats` reads cumulative tables and can calculate rates with `--interval`, filter by export, and select `all`, `frontend`, `backend`, or `nbd`. All active exports remain registered unconditionally; disconnected exports are retained in a bounded idle cache of the 1,024 most recently active volumes, after which evicted exports return `no such export` on `--export` queries and restart counters from zero if reopened.

With `--perf`, `cubestorcli stats` displays a **per-worker × I/O stage** latency breakdown (`p50/p90/p99` in microseconds per column, prefixed with a stage legend and followed by an exact cross-worker `ALL` summary row). Each worker maintains its own single-writer log-linear histograms with zero cross-thread lock contention. Stage profiling is disabled by default (`[common] perf = false`) and can be enabled at startup (`--perf`) or toggled live over the control socket (`cubestorcli stats --perf-on` / `--perf-off` / `--perf-reset`), with `--op all|read|write|flush|other`, `--interval` window percentiles, and `--all-stages`.

The Unix control channel also supports `SET_LOCAL_FLAGS` and `CHECK_WRITE`. `list volume` scans directories directly and does not query the daemon.

## Low space and volume write errors

- **Is the backend operating under pressure?** Check `local_space_emergency_active`, `local_prealloc_paused` and `local_cache_fill_paused` with [`cubestorcli stats --source backend`](../operations/cubestorcli.md#stats). The daemon logs transitions as `local space emergency active=true` or `active=false`. See [performance impact](constraints.md#emergency) when investigating slow shared reads, sequential writes or snapshots.
- **Which volume failed?** The daemon logs `NAME: write failed: cause; setting WRITE_ERROR_SEEN` when it first records a failure. On that node, inspect the local header's `local_flags` with [`cubestorcli info --name NAME`](../operations/cubestorcli.md#info). I/O error counters in `stats` are not volume flags. Neither free space recovery nor a reset counter means missing data was restored.

## Runtime records

- `/run/cubestor/instances/<pid>`: each daemon records its frontend listen address and removes the record at exit; startup cleans records whose PID has exited.
- `/run/cubestor/nbd/nbdN`: NBD device bindings used by `devices` and `detach --name`.
- `/run/cubestor/ublk/ublkbN`: ublk device bindings (including `sysfs_ino`, queue geometry, and `pid`) used for `USER_RECOVERY` on daemon restart, `devices`, and offline `detach`.
- `/run/cubestor/bindings/<major>:<minor>`: unified frontend-neutral device binding registry written atomically for every attached NBD, NVMe, and ublk device. Each `key=value` record stores `version`, `frontend`, `dev`, `sysfs_ino`, `export`, `instance`, optional `control`, `pid`, and a boot-monotonic `gen`. External control planes and cgroup/eBPF agents can map kernel `<major>:<minor>` IDs directly to Cubestor exports and verify `sysfs_ino` against `/sys/dev/block/<major>:<minor>` to guard against kernel ID reuse. Daemon startup reconciles records owned by its listen address (preserving `gen` while updating `pid` and `control` for recovered devices, and dropping stale entries).
