# Observability

## Logging

The default log level is `info`; `--log-level` also accepts `error`, `warn`, and `debug`. `--daemon` additionally sends logs to syslog. `--log-file` stays open and is reopened only when a log line finds that the path now names a different file, such as after rotation. `SIGHUP` still stops the daemon. `SIGUSR1` writes the current Prometheus text to the log.

Frontend startup logs include the bound address, for example `listening nbd tcp 127.0.0.1:10809`.

## Metrics

Metrics are disabled by default. Set `metrics = true` or use `--metrics`; `--debug` also enables collection. `--stats-file` is atomically replaced with Prometheus text roughly every ten seconds and after `SIGUSR1`.

The output includes frontend and backend request counts, bytes, errors, latency buckets, and NBD connection counts. With metrics disabled, counters remain zero.

## Stats channel

`control-socket` or `--control` creates a separate path or loopback TCP listener. It is not derived from the data listener and is not an NBD or NVMe protocol. `cubestorcli stats` reads cumulative tables and can calculate rates with `--interval`, filter by export, and select `all`, `frontend`, `backend`, or `nbd`.

The channel currently exposes stats only. `list volume` scans directories directly and does not query the daemon.

## Runtime records

Each daemon records its data-plane address under `/run/cubestor/instances/<pid>` and removes the record at exit. NBD device bindings are recorded under `/run/cubestor/nbd/nbdN`; `devices` and `detach --name` use these records.
