# Cubestor Tests

Copyright (C) 2026 Tencent. All rights reserved.  
Author: Chengguang Xu <charliecgxu@tencent.com>  
Tests in this directory are licensed under the Apache License 2.0 (see root `LICENSE`).

[中文文档](README_zh.md)

Testing is split into two layers: `cargo test` runs unit, integration, and backend conformance tests; `cubestor-verify` runs regression, special fault/race, performance, and soak suites and writes structured reports to a working directory.

```text
tests/
├── integration.rs           # cubestord / cubestorcli integration tests
├── backend_conformance.rs   # overlay and local Backend/Session contract tests
├── device_cli.rs            # kernel NVMe/TCP attach/detach & recovery tests (ignored by default)
├── cli_backend.rs           # CLI backend selection and option checks
├── ratelimit_defer.rs       # non-blocking rate-limit deferring tests
├── ratelimit_limit.rs       # rate-limit token bucket tests
├── README.md                # English test guide
├── README_zh.md             # Chinese test guide
└── verify/                  # cubestor-verify runner
```

Kernel NBD tests allocate only from `/dev/nbd200` through `/dev/nbd800`. `cubestor-verify cleanup` only detaches devices carrying the `.cubestor-verify-sandbox` marker whose process command line points inside the target working directory, leaving unrelated host devices untouched.

## Build

Run from the `Cubestor` root directory. Default `cargo build --release` builds `cubestord` and `cubestorcli`.

```bash
cargo build --release
cargo build -p cubestor-verify --release
```

The verification binary is placed at `target/release/cubestor-verify`.

## cargo test

Default `cargo test` requires **no root** and no kernel block devices. It covers config parsing, NBD/NVMe protocol handling, overlay lifecycle, local online cloning, plugins, rate limiting, and backend conformance. Tests requiring root and kernel devices (`/dev/nbd200..500` or `/dev/nvme-fabrics`) are marked `#[ignore]` and can be run explicitly with `-- --ignored`.

```bash
cargo test --workspace
cargo test --test integration
cargo test --test backend_conformance
cargo test --test integration test_kernel_nbd_attach_mmap_devices_and_detach_fence -- --ignored
cargo test --test device_cli -- --ignored
```

| Test | Coverage |
| --- | --- |
| `test_create_rw_zero_sync_clone_follow_and_delete` | create, read/write, write-zeroes, flush, online sync, follow clone, live base delete |
| `test_high_concurrency_pipelined_rw_and_malformed_clients` | concurrent I/O, malformed clients, pipelined disconnect |
| `test_kernel_nbd_attach_mmap_devices_and_detach_fence` (`#[ignore]`) | kernel NBD attach, `devices`, mmap+flush, detach fence |
| `test_local_backend_config_clone_and_lock` | local config, online clone, exclusive lock |
| `conformance_overlay_with_and_without_follow` | overlay backend contract with follow on and off |
| `conformance_local` | local backend contract |
| `tests/device_cli.rs` (`#[ignore]`) | kernel NVMe/TCP attach/detach, overlay clone, daemon restart recovery |

## Local cache regression and performance

Run from `Cubestor/`. Set `TMPDIR` to a writable directory on the device
under test, not tmpfs. Use a filesystem with `O_DIRECT` for writearound.

```bash
export TMPDIR=/path/on/test/disk
cargo test --lib -- local_cache global_cache cache_fields writebehind
cargo test --test integration --test backend_conformance -- local_cache test_priority_type_reclaim_and_prepare
cargo build --release --example bench_cache_policy
bench=target/release/examples/bench_cache_policy
$bench writeback hot
$bench writebehind hot --volume-policy=inherit --volume-threshold=0
$bench writeback hot --volume-policy=writebehind --volume-threshold=4M
$bench writebehind streams --local-cache-writebehind-threads-max=1
$bench writebehind streams
$bench writearound seq
$bench writebehind tails
```

The tests cover directory and gRPC materialization, actual level-2 reclaim,
per-field inheritance, and the backend contract (including FUA) with a
volume override. For the [cache template design change](../docs/en/operations/cubestorcli.md#per-volume-cache-settings),
compare the Global and Local Header fields separately: a local `prepare`
override must not propagate through `sync` or `clone`. Rebuilding after
reclaim without options must restore the template, not the old override.
The runtime matrix covers 60 policy combinations (3 daemon defaults × 4
templates × 5 local choices, including omission and explicit inheritance)
and 24 threshold cases. The ignored kernel NBD test also verifies that
`attach` materializes the template without an explicit `prepare`.

The first benchmark argument sets the daemon policy.
`--volume-policy=inherit` and `--volume-threshold=0` inherit the corresponding
daemon defaults independently, just like omitting each option **in this
benchmark**. In `cubestorcli clone` and `overlay prepare`, omission copies
the template field while an explicit reset bypasses it. Compare the
last two `hot` commands to check the cost of volume overrides.
`hot`/`multi` overwrite a 16 MiB working set per volume in 4 KiB requests
(one/four volumes, flush every 2048 writes). `seq`/`streams` write 64 KiB
sequentially (one/four volumes, flush every 16/64 MiB per volume).
Rotate the order for at least three rounds on an idle disk and compare
medians. Throughput includes flushes, `p99_us`/`p999_us` measure writes
only; check `avg_flush_ms` separately. This measures the local backend
directly, not a frontend or a guest.

`tail`/`tails` write 512 KiB to one/64 volumes, below the default threshold.
Linux `cachestat` (6.5+) samples dirty + writeback pages at 0, 250 and
1000 ms before an explicit flush. Check that idle batches drain; a clean
page is not proof of durability. After `local-cache-writebehind-max-age-ms` (default 1000 ms) a batch is eligible for a
hint, not guaranteed to complete. Under load the queue can drop hints;
kernel writeback still applies.

## cubestor-verify

```bash
cubestor-verify <regression|special|perf|soak|all|cleanup> [options]
```

Common options:

| Option | Meaning |
| --- | --- |
| `--work-dir DIR` | Sandbox and report output directory (or `CUBESTOR_VERIFY_WORKDIR`) |
| `--frontend FILTER` | `all`, `direct`, `nbd-socket`, `nbd-kernel` |
| `--backend FILTER` | `all`, `overlay`, `local` |
| `--case TEXT` | Run only cases whose name contains `TEXT` |
| `--threads N` | `cubestord` worker threads (default 8) |
| `--nbd-min N` / `--nbd-max N` | NBD device range (min >= 128, default 200..800) |
| `--no-kernel` | Skip cases requiring root and `/dev/nbd` |
| `--keep` | Keep sandboxes even after passing |

Failed sandboxes stay in `--work-dir` with `cubestord.log` and disk images for inspection. Clean up afterward with:

```bash
./target/release/cubestor-verify cleanup --work-dir /tmp/cubestor-verify-runs
```

Each suite writes `summary-<suite>.json` on completion.

### regression

Functional regression suite (~5–10 s):

```bash
./target/release/cubestor-verify regression --no-kernel --work-dir /tmp/cubestor-verify-runs
./target/release/cubestor-verify regression --backend local
./target/release/cubestor-verify regression --case overlay_lifecycle
```

| Case | Coverage |
| --- | --- |
| `reg.config_cli` | INI config, CLI overrides, `--listen --run`, `--daemon` |
| `reg.backend_conformance.<backend>` | `overlay-follow`, `overlay-no-follow`, `local` backend contract |
| `reg.nbd_protocol` | export listing, structured replies, block status, `FAST_ZERO`, malformed clients, pipeline drain |
| `reg.overlay_lifecycle` | create, flush, sync, clone, live base delete, diff, check, export, `--follow false` restart |
| `reg.data_correctness_matrix` | byte-exact DAG verification across write/RMW/write-zeroes/flush/sync/clone/prepare/delete |
| `reg.local_block_remap` | `local-block-remap` sparse local overwrites, shared-cache, RMW, write-zeroes, sync translation, follow clone, check, and cold read |
| `reg.local_lifecycle` | local create, sync, clone, list, delete |
| `reg.kernel_io_fs_mmap.<backend>` | kernel NBD attach, `devices`, libaio verification, ext4 mount/mmap, detach fence |
| `ctl.*` | CLI happy paths and argument/error validation |
| `proto.*` | NBD options, commands, flags, bounds, read-only, FUA |

### special

Fault injection, concurrency races, control-plane scale, and corrupt-input isolation:

```bash
./target/release/cubestor-verify special --no-kernel --work-dir /tmp/cubestor-verify-runs
./target/release/cubestor-verify special --case daemon_crash
./target/release/cubestor-verify special --scale-images 2000 --scale-attach 128
```

| Case | Coverage |
| --- | --- |
| `spec.daemon_crash` | `SIGKILL` after writes; verifies page-cache data and metadata survive restart |
| `spec.clone_chain_and_race` | multi-generation clone chain with concurrent base deletion during reads/writes |
| `spec.slow_shared_tier` | compact shared layout; cold reads cache without clearing `SYNCED` |
| `spec.scale_control_plane` | bulk create/list, wave concurrent attach/verify/detach, immediate sync |
| `spec.corrupt_and_compat` | corrupt magic, out-of-range map index, base-name mismatch without breaking healthy exports |

### perf

Compares Cubestor against raw file, `local`, and `overlay` on the same host disk (requires root, `/dev/nbd`, and `fio`):

```bash
./target/release/cubestor-verify perf --size-mib 256 --runtime 30 --iodepth 8 --disks 16
./target/release/cubestor-verify perf --save-baseline /tmp/cubestor-verify-runs/baseline.json
./target/release/cubestor-verify perf --compare /tmp/cubestor-verify-runs/baseline.json --max-regression 10
```

| Case | Coverage |
| --- | --- |
| `perf.control_plane` | latencies for create, clone, attach, devices, detach, sync |
| `perf.single_disk` | 4K random R/W and 128K sequential R/W on raw file, local, and overlay |
| `perf.overlay_paths` | first-write alloc, steady overwrite, follow vs no-follow cold read, clone first CoW write |
| `perf.multidisk` | aggregate IOPS, per-disk spread, and daemon RSS across multiple attached disks |

### soak

Long-running mixed burn-in combining page-signature I/O verification with concurrent clone/write/sync/check/delete chaos workers and RSS/fd/dmesg watchdog sampling (`soak-watchdog.csv`):

```bash
./target/release/cubestor-verify soak --duration 15s
./target/release/cubestor-verify soak --duration 12h --io-disks 4 --chaos-workers 4 --sample-interval 30s
```

### all

Runs `regression`, `special`, `perf`, and `soak` sequentially:

```bash
./target/release/cubestor-verify all --size-mib 64 --runtime 2 --duration 15s
```

## JuiceFS / Daemon SIGKILL Chaos Scripts (`tests/scripts/`)

Standalone root-only chaos harnesses (require `/dev/fuse`, `juicefs`, and kernel `ublk` or `nvme-tcp`) that repeatedly `SIGKILL` JuiceFS (`worker`, `supervisor`, or both) and `cubestord` (including combo kills where `cubestord` restarts while JuiceFS is still down) while verifying zero `EIO`/`SIGBUS`, local-volume isolation during shared-mount outages, and 100% byte-exact data integrity:

- `tests/scripts/juicefs_direct_chaos.py`: `O_DIRECT` concurrent read/write chaos + full-volume `O_DIRECT` verification.
- `tests/scripts/juicefs_buffered_chaos.py`: mounted `ext4 -o errors=remount-ro` buffered I/O + file `mmap`/`msync` chaos + SHA256 + `e2fsck -fn` verification.
- `tests/scripts/juicefs_mmap_chaos.py`: multi-process raw frontend block device `mmap` (`MAP_SHARED` cold read major faults, `MAP_PRIVATE` COW, `MAP_SHARED` multi-page RW + `msync`, unaligned partial/cross-page RMW) + full `O_DIRECT` verification.

All three scripts auto-resolve `cubestord`/`cubestorcli` from `Cubestor/target/{release,debug}` and `juicefs` from `PATH` (overridable via `--cubestord-bin`, `--cubestorcli-bin`, `--juicefs-bin`, or `CUBESTORD_BIN` / `CUBESTORCLI_BIN` / `JUICEFS_BIN`).

```bash
python3 tests/scripts/juicefs_direct_chaos.py --frontend ublk --shared-cache all --drop-caches
python3 tests/scripts/juicefs_buffered_chaos.py --frontend nvme --shared-cache all
python3 tests/scripts/juicefs_mmap_chaos.py --frontend ublk --shared-cache off --rounds 8
```
