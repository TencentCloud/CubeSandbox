# cubestord

The daemon serves volume I/O over NBD, NVMe/TCP, or Linux ublk for volumes that already exist. Use `cubestorcli` to create, import, clone, or sync volumes into the configured directories first.

## Starting

```bash
cubestord --config /etc/cubestor/cubestord.conf

cubestord --frontend nvme --listen 127.0.0.1:4420 \
  --backend overlay --local-dir /var/lib/cubestor/local \
  --shared-dir /var/lib/cubestor/shared

cubestord --frontend nvme --listen 127.0.0.1:4420 \
  --backend local --dir /var/lib/cubestor/volumes

cubestord --frontend nbd --listen 127.0.0.1:10809 \
  --backend local --dir /var/lib/cubestor/volumes

cubestord --frontend ublk --listen 127.0.0.1:10810 \
  --backend local --dir /var/lib/cubestor/volumes

cubestord --config /etc/cubestor/cubestord.conf --daemon
```

With `--daemon`, the parent waits until the child has bound the frontend listener, control channel, and instance record (and opened syslog) before exiting `0`. On startup failure the parent prints the error and exits `1`.

`--listen 127.0.0.1:0` lets the kernel assign an ephemeral port. The actual bound port is logged (`listening nbd tcp` / `nvme listening` / `ublk listening`), recorded in `/run/cubestor/instances/<pid>`, and exported into the `--run` child environment.

With `--frontend ublk` (requires Linux >= 6.6 with `ublk_drv` loaded and `CAP_SYS_ADMIN`), startup also probes `/dev/ublk-control` features and recovers any `QUIESCED` `/dev/ublkbN` devices bound to the same `--listen` address in parallel before entering the main loop.

## Options

CLI flags largely correspond 1-to-1 with INI keys in [configuration.md](configuration.md) (note that INI `control-socket` maps to CLI `--control PATH|ADDR:PORT`; `[common]` also accepts `--multi-instance` and `--verify-policy off|warn|error|abort|fence`). CLI-only flags without config-file keys:

| Flag | Meaning |
| --- | --- |
| `--config FILE` / `-c` | Load INI file; subsequent CLI flags override file keys |
| `--daemon` | Daemonize into the background |
| `--run CMD` | Run `/bin/sh -c CMD` once listening; daemon stops when child exits and returns the child's exit code |
| `--debug` | Enable debug logging and metrics |

Frontend flags:

```
--frontend nbd|nvme|ublk
--listen ADDR:PORT
--io-queues N          NBD, NVMe, and ublk (default 4, 1..=128; sets ublk default nr_hw_queues and cubestorcli attach default via shared config, not a daemon hard ceiling for NBD/NVMe; runtime cap min(online CPUs, threads))
--queue-depth N        ublk only (1..=1024, default 16)
```

Backend flags:

```
--backend overlay|local
--local-dir DIR --shared-dir DIR
--dir DIR
--follow[=BOOL]
--shared-cache off|all
--shared-cache-max-io SIZE
--local-prealloc-window SIZE
--local-cache-policy writeback|writebehind|writearound
--local-cache-writebehind-threads-max N     (1..=64, default 4)
--local-cache-writebehind-threshold SIZE    (4K to 8M in 4K steps, default 4M)
--local-cache-writebehind-max-age-ms MS     (1..=3600000, default 1000)
--local-cache-writebehind-max-dirty SIZE    (8M to 64G in 4K steps, default 256M)
--local-block-remap[=BOOL]
--reclaim 0|1|2 --reclaim-low MB --reclaim-high MB --reclaim-interval SEC --reclaim-orphan-grace SEC
--shared-io-timeout SEC                     (default 0 = wait until shared recovers)
--local-space-reserve SIZE                  (0 disables; default min(100M, 5% of local fs), capped at reclaim-low/2 for reclaim=2)
--local-nospace-retry-timeout SEC           (per low-space episode, default 0 = unlimited)
```

For both backends, the policy (default `writeback`) and threshold flags set [daemon defaults](configuration.md#local-cache-defaults). At first open, each Local Header field falls back directly to its daemon default if unset or invalid. The Global Header template does not participate at runtime. `inherit` and threshold `0` are `cubestorcli` volume options only. The worker limit applies to the whole daemon.

Rate-limit options are documented in [configuration.md](configuration.md) (`0` = unlimited).

## Single-instance lock and address conflicts

Without `--multi-instance`, a second daemon fails before binding its port because `/run/cubestor/cubestord.lock` is held, exiting `1` with `already running`.

With `--multi-instance`:

- Binding an occupied `--listen` address fails with `already in use`.
- Acquiring an already-locked `--pidfile` fails with `already locked`.

Listeners are released when the process exits, so restarting on the same address immediately after `SIGKILL` works.

## Signals

| Signal | Action |
| --- | --- |
| `SIGINT` `SIGTERM` `SIGHUP` | Stop accepting new connections, flush open writable volumes, log final metrics snapshot, remove pidfile and control socket, exit `0` (ublk devices transition to `QUIESCED` for `USER_RECOVERY` on restart) |
| `SIGUSR1` | Write Prometheus metrics text to the log and refresh `--stats-file` without interrupting I/O |

## `--run`

The child process inherits data-plane address variables so it can export or attach volumes in one command. While the child runs, the daemon continues handling signals and periodic maintenance (such as local free-space sampling). On a stop signal, the daemon sends `SIGTERM` to the child first, then shuts down cleanly and exits `0`. When the child exits on its own, the daemon returns the child's exit code.

For NBD, exported environment variables are `CUBESTOR_FRONTEND=nbd`, `nbd_addr`, `nbd_port`, and `uri=nbd://ADDR:PORT`:

```bash
cubestord --listen 127.0.0.1:0 --backend local --dir /tmp/volumes \
  --run 'cubestorcli local export --dir /tmp/volumes vol ./vol.raw'
```

For NVMe, exported variables are `CUBESTOR_FRONTEND=nvme`, `nvme_addr`, `nvme_port`, and `uri=nvme://ADDR:PORT`. For ublk, exported variables are `CUBESTOR_FRONTEND=ublk`, `ublk_addr`, and `ublk_port`. Attaching is typically done separately with `cubestorcli --config ... attach`.

## Directory permissions

The daemon user needs read/write access to `local-dir`, `shared-dir`, or `dir`. Parent directories for `pidfile`, `log-file`, `stats-file`, and `control-socket` must already exist. `--frontend ublk` additionally requires access to `/dev/ublk-control` and `/dev/ublkcN` (`CAP_SYS_ADMIN`).
