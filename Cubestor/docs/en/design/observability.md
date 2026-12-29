# Observability

## Logging

The default log level is `info`; `--log-level` also accepts `error`, `warn`, and `debug`. `--daemon` additionally sends logs to syslog. `--log-file` stays open and is reopened only when a log line finds that the path now names a different file, such as after rotation. `SIGHUP` still stops the daemon. `SIGUSR1` writes the current Prometheus text to the log.

Frontend startup logs include the bound address, for example `listening nbd tcp 127.0.0.1:10809`, `nvme listening 127.0.0.1:4420`, or `ublk listening 127.0.0.1:10810 ...`.

## Metrics

Metrics are enabled by default (`metrics = true`) and exposed over HTTP at `/metrics` on `metrics-listen` (default `127.0.0.1:19092`; set `metrics-listen = off` or `CUBESTOR_METRICS_LISTEN=off` to disable). `--debug` also enables collection. `--stats-file` is atomically replaced with Prometheus text roughly every ten seconds and after `SIGUSR1`.

The output includes frontend and backend request counts, bytes, errors, latency buckets, NBD connection counts, and accept-queue rejection counters (`cubestor_control_rejected_total`, `cubestor_ublk_control_rejected_total`, `cubestor_nbd_handshake_rejected_total`, and `cubestor_nvme_handshake_rejected_total`). With metrics disabled (`metrics = false`), I/O and connection counters remain zero, while accept-queue rejection counters still increment so queue overflows remain visible in `/metrics` and `STATS`.

## Stats channel

The control socket (`control-socket` / `--control`, defaulting to `/run/cubestor/control/<ip>-<port>.ctl` for root or `$XDG_RUNTIME_DIR`/`$TMPDIR` for non-root on every frontend) creates a separate local Unix or loopback TCP listener that is not part of the NBD, NVMe, or ublk data protocols. `cubestorcli stats` reads cumulative tables and can calculate rates with `--interval`, filter by export, and select `all`, `frontend`, `backend`, or `nbd`.

With `--perf`, `cubestorcli stats` displays a **per-worker × I/O stage** latency breakdown (`p50/p90/p99` in microseconds per column, prefixed with a stage legend and followed by an exact cross-worker `ALL` summary row). Each worker maintains its own single-writer log-linear histograms with zero cross-thread lock contention. Stage profiling is disabled by default (`[common] perf = false`) and can be enabled at startup (`--perf`) or toggled live over the control socket (`cubestorcli stats --perf-on` / `--perf-off` / `--perf-reset`), with `--op all|read|write|flush|other`, `--interval` window percentiles, and `--all-stages`.

The channel currently exposes stats and perf controls only. `list volume` scans directories directly and does not query the daemon.

## Runtime records

- `/run/cubestor/instances/<pid>`: each daemon records its frontend listen address and removes the record at exit; startup cleans records whose PID has exited.
- `/run/cubestor/nbd/nbdN`: NBD device bindings used by `devices` and `detach --name`.
- `/run/cubestor/ublk/ublkbN`: ublk device bindings (including `sysfs_ino`, queue geometry, and `pid`) used for `USER_RECOVERY` on daemon restart, `devices`, and offline `detach`.
- `/run/cubestor/bindings/<major>:<minor>`: unified frontend-neutral device binding registry written atomically for every attached NBD, NVMe, and ublk device. Each `key=value` record stores `version`, `frontend`, `dev`, `sysfs_ino`, `export`, `instance`, optional `control`, `pid`, and a boot-monotonic `gen`. External control planes and cgroup/eBPF agents can map kernel `<major>:<minor>` IDs directly to Cubestor exports and verify `sysfs_ino` against `/sys/dev/block/<major>:<minor>` to guard against kernel ID reuse. Daemon startup reconciles records owned by its listen address (preserving `gen` while updating `pid` and `control` for recovered devices, and dropping stale entries). A secondary reverse index under `/run/cubestor/bindings/by-export/<encoded_export>/<major>:<minor>` (where `<encoded_export>` percent-encodes bytes outside `[A-Za-z0-9._-]` as well as a leading `.`, and empty export names are not indexed) lets `detach --name` resolve attachments in O(1) without scanning `/sys/class/nvme` or `/proc/partitions`, falling back to a full scan if absent or stale.
