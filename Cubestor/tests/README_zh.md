# Cubestor 测试

Copyright (C) 2026 Tencent. All rights reserved.
Author: Chengguang Xu <charliecgxu@tencent.com>
本目录下的测试代码使用 Apache License 2.0，见仓库根目录的 `LICENSE`。

[English](README.md)

测试分两层。`cargo test` 跑仓库里的集成测试和后端契约测试，不挂内核块设备之外的长时间负载。`cubestor-verify` 跑回归、专项、性能和长稳，结果写到工作目录。

```text
tests/
├── integration.rs           # cubestord / cubestorcli 集成测试
├── backend_conformance.rs   # overlay 与 local 的 Backend/Session 契约
├── device_cli.rs            # 内核 NVMe/TCP 挂载与重启恢复测试（默认 #[ignore]）
├── cli_backend.rs           # CLI 后端选择与参数校验测试
├── ratelimit_defer.rs       # 非阻塞限流延迟唤醒测试
├── ratelimit_limit.rs       # 令牌桶限流单元测试
├── README.md                # 英文测试文档
├── README_zh.md             # 中文测试文档
└── verify/                  # cubestor-verify
```

内核设备只从 `/dev/nbd200` 到 `/dev/nbd800` 分配。`cleanup` 只回收带 `.cubestor-verify-sandbox` 标记、且进程命令行落在本次工作目录里的设备，不会影响宿主机上其他服务挂载的设备。

## 编译

在仓库根目录执行。默认 `cargo build --release` 只产出 `cubestord` 和 `cubestorcli`。

```bash
cargo build --release
cargo build -p cubestor-verify --release
```

运行器在 `target/release/cubestor-verify`。下面的命令都假设当前目录是仓库根目录。

## cargo test

默认 `cargo test` 不需要 root，覆盖配置解析、NBD 协议、overlay 生命周期、local 在线克隆和后端契约。依赖 root 与内核设备（`/dev/nbd200..500`、`/dev/nvme-fabrics`）的用例标记为 `#[ignore]`，需显式带 `-- --ignored` 运行。

```bash
cargo test --workspace
cargo test --test integration
cargo test --test backend_conformance
cargo test --test integration test_kernel_nbd_attach_mmap_devices_and_detach_fence -- --ignored
cargo test --test device_cli -- --ignored
```

| 测试 | 内容 |
|---|---|
| `test_create_rw_zero_sync_clone_follow_and_delete` | 创建、读写、write zeroes、flush、在线 sync、follow 克隆、在线删除 base |
| `test_high_concurrency_pipelined_rw_and_malformed_clients` | 并发读写、畸形连接、流水线请求后断开 |
| `test_kernel_nbd_attach_mmap_devices_and_detach_fence`（`#[ignore]`） | 内核 NBD 挂载、`devices`、mmap、detach 后文件标记 clean |
| `test_local_backend_config_clone_and_lock` | local 配置、在线 clone、排他锁 |
| `conformance_overlay_with_and_without_follow` | overlay 两种读路径的同一套后端契约 |
| `conformance_local` | local 后端的同一套后端契约 |
| `tests/device_cli.rs`（`#[ignore]`） | 内核 NVMe/TCP 挂载卸载、overlay 克隆与重启恢复 |

契约检查的是同一套行为：页对齐和跨页读写、FUA、write zeroes、extents、只读拒绝写、打开期间持锁、最后一次关闭后解锁并保留数据。

## 本地缓存回归与性能测试

在 `Cubestor/` 目录执行。将 `TMPDIR` 指向被测磁盘上的可写目录，避免使用
tmpfs；测试 writearound 时文件系统需要支持 `O_DIRECT`。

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

用例覆盖目录和 gRPC 插件的本地层创建、实际的二级回收、逐字段继承，
以及卷级覆盖下的后端契约（包括 FUA）。
验证[缓存模板设计变更](../docs/zh/operations/cubestorcli.md#按卷设置本地缓存)时，
分别核对全局头与本地头：`prepare` 指定的本地覆盖值不应通过 `sync` 或
`clone` 传递。回收后不带参数重建本地层，应恢复模板值而非原本地覆盖值。
运行时测试覆盖 60 种策略组合（3 种守护进程默认值 × 4 种模板值 × 5 种本地选择，
含省略和显式继承）和 24 种阈值组合。默认忽略的内核 NBD 测试还会验证不执行
`prepare` 时，`attach` 能按模板自动创建本地层。

基准程序的首个参数是 daemon 默认策略。`--volume-policy=inherit` 和
`--volume-threshold=0` 分别继承 daemon 的策略和阈值，在这个基准程序中与省略对应参数等效。
而 `cubestorcli clone` 和 `overlay prepare` 省略参数时复制模板对应字段，显式重置才跳过模板。
对比后两条 `hot` 命令，检查实际策略都是
writebehind 时，卷级覆盖和继承默认值的开销是否有差异。`hot`/`multi`
分别用单卷/四卷，在每卷 16 MiB 热区做 4 KiB 随机覆盖写，每 2048 次写
flush 一次。`seq`/`streams` 分别用单卷/四卷做 64 KiB 顺序写，每卷每
16/64 MiB flush 一次。建议磁盘空闲时轮换顺序，至少测三轮取中位数。
吞吐包含 flush；`p99_us`/`p999_us` 只统计写请求，需另看 `avg_flush_ms`。
测试直接调用 local 后端，不包含前端和虚拟机开销。

`tail`/`tails` 分别向单卷/64 卷各写 512 KiB，低于默认阈值。显式 flush
之前，用 Linux 6.5+ 的 `cachestat` 在 0、250、1000 ms 采样脏页和回写中
的页数，观察停止写入后是否仍会提交小批次。经过 `local-cache-writebehind-max-age-ms`（默认 1000 ms）即可提交回写提示，
不保证此时回写完成，脏页归零也不等于已经持久化。过载时队列可能丢弃提示，
内核仍会回写。

## cubestor-verify

```bash
cubestor-verify <regression|special|perf|soak|all|cleanup> [选项]
```

常用选项：

| 选项 | 作用 |
|---|---|
| `--work-dir DIR` | 沙箱和报告目录（也可用 `CUBESTOR_VERIFY_WORKDIR`） |
| `--frontend FILTER` | `all`、`direct`、`nbd-socket`、`nbd-kernel` |
| `--backend FILTER` | `all`、`overlay`、`local` |
| `--case TEXT` | 只跑名称里包含这段文字的用例 |
| `--threads N` | `cubestord` 线程数，默认 8 |
| `--nbd-min N` / `--nbd-max N` | 设备号范围，下限不能小于 128，默认 200 到 800 |
| `--no-kernel` | 跳过需要 root 和 `/dev/nbd` 的用例 |
| `--keep` | 通过后也保留沙箱 |

失败的沙箱会留在工作目录里，里面有 `cubestord.log` 和当时的镜像。查完后执行：

```bash
./target/release/cubestor-verify cleanup --work-dir /tmp/cubestor-verify-runs
```

每个套件结束时写 `summary-<suite>.json`。

### regression

功能回归。有 root 和空闲高号段 NBD 时大约十秒。

```bash
./target/release/cubestor-verify regression
./target/release/cubestor-verify regression --backend local
./target/release/cubestor-verify regression --case overlay_lifecycle
```

| 用例 | 内容 |
|---|---|
| `reg.config_cli` | 配置文件、命令行覆盖、`--listen --run`、`--daemon` |
| `reg.backend_conformance.overlay-follow` | overlay 打开 follow 读路径 |
| `reg.backend_conformance.overlay-no-follow` | overlay 关闭 follow 读路径 |
| `reg.backend_conformance.local` | local 后端 |
| `reg.nbd_protocol` | 导出列表、structured reply、block status、fast zero、畸形连接、流水线断开 |
| `reg.overlay_lifecycle` | 创建、flush、sync、克隆、在线删 base、diff、check、export，以及 `--follow false` 重启后继续读 |
| `reg.data_correctness_matrix` | 覆盖写、RMW、写零、flush、sync、clone、prepare、delete 的逐字节影子树校验 |
| `reg.local_block_remap` | `local-block-remap` 稀疏本地层覆盖写、读缓存、RMW、写零、sync 回源、follow 克隆、check 与冷读校验 |
| `reg.local_lifecycle` | local 的创建、在线克隆、flush、list、delete |
| `reg.kernel_io_fs_mmap.<backend>` | 挂载、`devices`、libaio 双遍校验、ext4 挂载和 mmap、detach 栅栏 |
| `ctl.*` | 已实现的 cubestorcli 成功路径和缺参数、重名、非法名字、未知命令 |
| `proto.*` | 已实现的 NBD option、command 和 flag：INFO、ABORT、EXPORT_NAME、LIST、structured reply、meta context、CACHE、DF、REQ_ONE、NO_HOLE、FAST_ZERO、越界、只读、FUA |

`<backend>` 是 `overlay-follow`、`overlay-no-follow`、`local` 之一。`ctl.*` 和 `proto.*` 只覆盖已经实现的控制面和 NBD，不包含 ublk 或 NVMe。用 `--case ctl.` 或 `--case proto.` 可以单独跑这两组。

### special

故障、竞态、规模和损坏输入。默认规模是 200 个镜像、32 个同时挂载的设备。

```bash
./target/release/cubestor-verify special
./target/release/cubestor-verify special --case daemon_crash
./target/release/cubestor-verify special --scale-images 2000 --scale-attach 128
```

| 用例 | 内容 |
|---|---|
| `spec.daemon_crash` | 写完成之后 `SIGKILL` 掉 `cubestord`，重启后页缓存里的数据和元数据都还在 |
| `spec.clone_chain_and_race` | 多代克隆，多个子卷并发读写时删除 base |
| `spec.slow_shared_tier` | 共享层只保存有数据的块；冷读记入 cache 且不打掉 synced |
| `spec.scale_control_plane` | 批量创建和枚举，分组并发 attach、校验、detach，随后立刻 sync |
| `spec.corrupt_and_compat` | 错误 magic、越界块号、base 名称不匹配；同一进程里的正常卷仍可读写 |

### perf

性能只和 Cubestor 自己比：同一块盘上的普通文件、local 后端、overlay 后端。需要 root、`/dev/nbd` 和 `fio`。

```bash
./target/release/cubestor-verify perf --size-mib 256 --runtime 30 --iodepth 8 --disks 16
./target/release/cubestor-verify perf --save-baseline /tmp/cubestor-verify-runs/baseline.json
./target/release/cubestor-verify perf --compare /tmp/cubestor-verify-runs/baseline.json --max-regression 10
```

| 选项 | 默认 | 作用 |
|---|---:|---|
| `--size-mib` | 256 | 单盘容量 |
| `--runtime` | 5 | 每项 fio 秒数 |
| `--iodepth` | 8 | 队列深度 |
| `--disks` | 16 | 多盘并发数 |
| `--save-baseline FILE` | 无 | 把本次指标写成基线 |
| `--compare FILE` | 无 | 和基线比涨跌 |
| `--max-regression PCT` | 10 | 超过这个比例算退化，命令返回非 0 |

| 用例 | 内容 |
|---|---|
| `perf.control_plane` | create、local clone、attach、devices、detach、sync、overlay clone 的耗时 |
| `perf.single_disk` | 4K 随机读写、128K 顺序读写；普通文件、local、overlay 各跑一遍 |
| `perf.overlay_paths` | 空卷首次写入、写满后的覆盖写、follow 冷读、关闭 follow 后的冷读、克隆卷第一次覆盖写 |
| `perf.multidisk` | 一个 `cubestord` 同时挂多块盘，统计总 IOPS、单盘离散度和进程 RSS |

报告是 `--work-dir` 下的 `perf-latest.json`。带宽越高越好，耗时和每盘 RSS 越低越好。`--case` 可以只跑其中一项，例如 `--case control_plane`。

### soak

长时间混合校验。持续时间内有两类负载：内核盘上的页签名读写，以及并发的 clone、写入、sync、check、delete。旁边记录 `cubestord` 的 RSS、fd、线程数和这段时间新增的内核错误日志。

```bash
./target/release/cubestor-verify soak --duration 15s
./target/release/cubestor-verify soak --duration 12h --io-disks 4 --chaos-workers 4 --sample-interval 30s
```

时长可以写 `15s`、`30m`、`12h`、`1d`。默认 15 秒、2 块校验盘、3 个并发生命周期线程、2 秒采样一次。

用例名是 `soak.burnin`。采样曲线在工作目录的 `soak-watchdog.csv`。进程退出、页内容对不上、出现新的内核 NBD 错误，或者全部设备卸掉后 fd 没有回到起点附近，都会失败并留下沙箱。

### all

按 regression、special、perf、soak 的顺序各跑一遍。性能和长稳沿用命令行里的 `--size-mib`、`--runtime`、`--duration` 等参数，所以全量跑之前先把这两类的时长设好。

```bash
./target/release/cubestor-verify all --size-mib 64 --runtime 2 --duration 15s
```

## JuiceFS / 守护进程 SIGKILL 混沌测试脚本（`tests/scripts/`）

独立的 root 专项混沌脚本（依赖 `/dev/fuse`、`juicefs` 以及内核 `ublk` 或 `nvme-tcp`），持续对 JuiceFS（`worker`、`supervisor` 或双杀）与 `cubestord` 注入 `SIGKILL`（包含 JuiceFS 未恢复时重启 `cubestord` 的组合故障），验证零 `EIO`/`SIGBUS`、共享层断链期间本地卷隔离以及 100% 逐字节数据一致性：

- `tests/scripts/juicefs_direct_chaos.py`：并发 `O_DIRECT` 读写混沌 + 全盘 `O_DIRECT` 逐块校验。
- `tests/scripts/juicefs_buffered_chaos.py`：挂载 `ext4 -o errors=remount-ro` 的 Buffered I/O 与文件 `mmap`/`msync` 混沌 + SHA256 + `e2fsck -fn` 校验。
- `tests/scripts/juicefs_mmap_chaos.py`：多进程直接对前端裸块设备执行 `mmap`（`MAP_SHARED` 冷读 major page fault、`MAP_PRIVATE` COW、`MAP_SHARED` 多页读写 + `msync`、非对齐页内/跨页 RMW）+ 全盘 `O_DIRECT` 校验。

3 个脚本均会自动从 `Cubestor/target/{release,debug}` 定位 `cubestord`/`cubestorcli`，并从 `PATH` 定位 `juicefs`（支持通过 `--cubestord-bin`、`--cubestorcli-bin`、`--juicefs-bin` 或对应环境变量覆盖）。

```bash
python3 tests/scripts/juicefs_direct_chaos.py --frontend ublk --shared-cache all --drop-caches
python3 tests/scripts/juicefs_buffered_chaos.py --frontend nvme --shared-cache all
python3 tests/scripts/juicefs_mmap_chaos.py --frontend ublk --shared-cache off --rounds 8
```
