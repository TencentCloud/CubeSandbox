# ublk

ublk 前端基于内核 `ublk_drv` 和 `io_uring`，把卷直接暴露为本机 `/dev/ublkbN` 块设备。

一个 `cubestord` 实例在分片内联 `io_uring` 工作线程池上托管全部已挂载的 ublk 设备，并监听一个本机回环 TCP 控制地址（默认 `127.0.0.1:10810`），供 `cubestorcli` 执行 `attach`、`detach`、`devices` 和映射查询。非回环监听地址会被拒绝。

## 内核前置要求

`cubestord --frontend ublk` 启动时会通过 `UBLK_U_CMD_GET_FEATURES` 探测 `/dev/ublk-control`，不满足条件则拒绝启动：

| 条件 | 说明 |
| --- | --- |
| 内核版本 | Linux >= 6.6，且已加载 `ublk_drv` 模块 |
| 权限 | 能访问 `/dev/ublk-control` 和 `/dev/ublkcN`（需要 `CAP_SYS_ADMIN`） |
| 必需特性位 | `UBLK_F_USER_COPY`、`UBLK_F_USER_RECOVERY`、`UBLK_F_USER_RECOVERY_REISSUE`、`UBLK_F_CMD_IOCTL_ENCODE` |
| 可选特性位 | `UBLK_F_URING_CMD_COMP_IN_TASK`（内核支持时自动启用） |

## 工作线程池与数据路径

线程数遵循 `[common] threads`（默认：在线 CPU 数 × 4，限制在 16–256）。每个工作线程独占：

- 一条 `io_uring`（512 SQE / 4096 CQE，使用标准 64 字节 `UringCmd16` SQE）。
- 一块线程本地可复用 I/O 缓冲区，配合 `UBLK_F_USER_COPY`（按内核编码的偏移直接对 `/dev/ublkcN` 做 `pread` / `pwrite`）。
- 一个本地定时器堆，用于限流延迟重试。

设备的硬件队列（`io-queues`，默认 4，上限为 `min(在线 CPU 数, threads)`）按当前负载分配到工作线程上，因此单进程可以托管数千块 `/dev/ublkbN` 设备而不会导致线程数膨胀。请求在所属工作线程上内联执行，热路径无跨线程切换；触发限流时挂到本地定时器堆异步重试，不在工作线程里 `sleep`，不阻塞同线程上的其他设备。

## 块设备参数与支持的操作

| 参数 | 值 |
| --- | --- |
| 逻辑块大小 | 卷最小块大小（2 的幂，`512`..=宿主页大小） |
| 物理 / 最优块大小 | 卷首选块大小，并向下钳位到不超过 `max_io_bytes` 的最大 2 的幂 |
| `max_io_bytes` | 最大 512 KiB |
| `io-queues` | 默认 4（`1..=128`，运行时上限为 `min(在线 CPU 数, threads)`） |
| `queue-depth` | 默认 16（每个硬件队列 `1..=1024`） |

只读导出设置 `UBLK_ATTR_READ_ONLY`。可写导出按会话能力通告 `UBLK_ATTR_VOLATILE_CACHE` 与 `UBLK_ATTR_FUA`，并通过 `UBLK_PARAM_TYPE_DISCARD` 通告写零能力（`max_write_zeroes_sectors = max_sectors`，`max_discard_sectors = 0`）。

| 操作 | 行为 |
| --- | --- |
| `UBLK_IO_OP_READ` | 从卷读取数据，再经 `/dev/ublkcN` `pwrite`（`UBLK_F_USER_COPY`）拷入内核 |
| `UBLK_IO_OP_WRITE` | 经 `/dev/ublkcN` `pread` 从内核拷出数据并写入卷；支持 `UBLK_IO_F_FUA` |
| `UBLK_IO_OP_FLUSH` | 把该卷已接受的数据刷到稳定存储 |
| `UBLK_IO_OP_WRITE_ZEROES` | 将范围标记为显式零；支持 `UBLK_IO_F_NOUNMAP` 与 `UBLK_IO_F_FUA` |

不支持的操作与限制：

- 不支持 `UBLK_IO_OP_DISCARD`（`max_discard_sectors = 0`，返回 `-EOPNOTSUPP`）。
- 不支持 Zone 命令。
- 导出名不能包含空白字符或 NUL 字节。
- 只读导出上的写与写零操作返回只读错误。

## 本机回环控制协议

TCP 回环监听接受行文本命令（单行最长 4096 字节，固定 8–32 个控制工作线程 + 默认 512 有界排队队列，由 `[common] accept-queue` 统一控制队列长度与 TCP `listen` backlog；队满返回 `error busy` 并计入 `cubestor_ublk_control_rejected_total`，服务端命令读写超时 5 秒、客户端 RPC 总超时 60 秒）：

| 命令 | 参数 | 用途 |
| --- | --- | --- |
| `ATTACH` | `<export> [dev_id=N] [readonly=0\|1] [io_queues=N] [queue_depth=N]` | 打开卷，创建并启动 `/dev/ublkbN`，写入绑定记录 |
| `DETACH` | `dev_id=N \| name=<export> \| all` | 删除绑定记录，停止并排空队列，删除 `/dev/ublkbN`，关闭会话 |
| `LIST` | — | 列出当前已挂载设备（`dev_id`、大小、块大小、只读、队列数、队列深度、卷名） |
| `LOOKUP` | `<export>` | 查询 `<export>` 是否已挂载并返回其 `dev_id` |
| `LOOKUP_DEV` | `<dev_id>` | 以 O(1) 查询 `<dev_id>` 是否由当前 daemon 托管并返回对应卷名 |

## 设备绑定与 `USER_RECOVERY`

每块挂载的设备都会原子写入两条记录：

- `/run/cubestor/ublk/ublkb<id>`：ublk 专属绑定记录（`dev_id`、`listen`、`export`、`readonly`、`io_queues`、`queue_depth`、`max_io_bytes`、`size`、`blocksize`、`pid`、`sysfs_ino`）。
- `/run/cubestor/bindings/<major>:<minor>`：前端无关的统一设备绑定记录（见 [observability.md](../design/observability.md)）。

`sysfs_ino` 记录 `/sys/block/ublkb<id>` 的 kernfs inode，用于在恢复和离线强拆时校验内核设备身份，防止 `dev_id` 复用误操作。

当 `cubestord` 退出（优雅 `SIGTERM` / `SIGINT` / `SIGHUP` 或异常崩溃）时：

1. 优雅退出会先停止工作线程池、并行刷完所有已打开的可写卷，再关闭全部 `/dev/ublkcN` 描述符。
2. 由于设备带有 `UBLK_F_USER_RECOVERY | UBLK_F_USER_RECOVERY_REISSUE`，关闭 `/dev/ublkcN` 会让 `/dev/ublkbN` 从 `LIVE` 切到 `QUIESCED` 而不是直接消失；已有挂载保持不变，在途和新到达的 I/O 挂起等待。
3. 新 `cubestord` 在同一 `--listen` 地址启动后，会扫描 `/run/cubestor/ublk/`，校验 `sysfs_ino` 与设备标志，并并行恢复所有 `QUIESCED` 设备（`START_USER_RECOVERY` → 重新打开 `/dev/ublkcN` → 重新注册队列 → `END_USER_RECOVERY`）。即便重启时 `--threads` 小于设备的 `nr_hw_queues` 也能正常恢复。

如果不再重启守护进程，可用 `cubestorcli detach --device /dev/ublkbN`（或 `--name` / `--all`）作为离线逃生通道：它会校验 cubestor 绑定与 `sysfs_ino`，拒绝强拆仍由存活进程持有的 `LIVE` 设备，对 `QUIESCED` 设备则通过 `/dev/ublk-control` 强制停止并删除。

## `--run` 环境变量

子进程里可以读到：

| 变量 | 内容 |
| --- | --- |
| `CUBESTOR_FRONTEND` | `ublk` |
| `ublk_addr` | 监听回环 IP |
| `ublk_port` | 实际绑定的端口（`--listen 127.0.0.1:0` 时是内核分配的端口） |
