# 可观测性

## 日志

默认级别是 `info`。`--log-level` 可取 `error` / `warn` / `info` / `debug`。`--daemon` 时同时写 syslog。

`--log-file` 在启动时打开一次，之后一直追加。重新打开只发生在确实要写日志的时候，不会在每个请求上开关文件。`SIGUSR1` 把当前 Prometheus 文本打进日志。

前端还会打一行监听地址，例如 `listening nbd tcp 127.0.0.1:10809`、`nvme listening 127.0.0.1:4420` 或 `ublk listening 127.0.0.1:10810 ...`。端口配成 0 时，这行里的端口才是内核实际分配的端口。

NVMe 控制器、I/O 队列和 NBD 连接的常规日志使用 `debug` 级别。NVMe 保活超时使用 `warn` 级别。重复的握手失败按前端和错误消息限频。

开启指标采集时，耗时达到 100 ms 的前端请求全部计入慢请求。对耗时不足 1 秒的成功慢请求，同一前端的同一种操作在所有卷间合计每秒最多记录一次告警。失败的慢请求和耗时达到 1 秒的请求不限频。慢请求和握手失败被合并的次数，会在一秒窗口结束后下一条同类日志中以 `suppressed N` 显示。使用 `--log-level debug` 可查看每次记录。

## 指标

`metrics` 默认开启（`metrics = true`），并通过 `metrics-listen`（默认 `127.0.0.1:19092`；设为 `metrics-listen = off` 或 `CUBESTOR_METRICS_LISTEN=off` 可关闭）以 HTTP `/metrics` 端点暴露。关闭采集（`metrics = false`）时，I/O 与连接计数保持 0，`stats` 仍能连上，但排队拒绝计数（`cubestor_control_rejected_total`、`cubestor_ublk_control_rejected_total`、`cubestor_nbd_handshake_rejected_total`、`cubestor_nvme_handshake_rejected_total`）依然会持续递增以便观测队列溢出。`--debug` 也会打开采集。

`--stats-file` 指向一个文件。大约每 10 秒，以及收到 `SIGUSR1` 时，用原子替换写成 Prometheus 文本。内容包括 NBD 连接数、请求次数、字节、错误、延迟桶，以及后端的同类计数。原子替换是为了让读这个文件的人不会看到写了一半的文本。

## 统计通道

控制通道（`control-socket` 或 `--control`，所有前端默认开启，root 位于 `/run/cubestor/control/<ip>-<port>.ctl`，非 root 回退 `$XDG_RUNTIME_DIR`/`$TMPDIR`）是一条独立的本机 Unix 套接字或回环 `地址:端口` 监听，不属于 NBD、NVMe 或 ublk 数据面协议。读写走数据监听，统计与在线控制命令走这条通道，避免把管理查询和块请求混在同一个协议里。

`cubestorcli stats` 连上之后，按前端、后端和 NBD 输出对齐的表。一次运行打累计值。`--interval` 先打累计，再按间隔打速率。`--export` 只留一个卷。`--source` 取 `all`（默认）/ `frontend` / `backend` / `nbd`。所有活跃卷会一直保留；已断开的卷最多保留最近活跃的 1,024 个，超出后最久未活跃的空闲卷会被淘汰（此后 `--export` 查询返回 `no such export`，再次打开时从 0 重新累计）。

加上 `--perf` 可查看**按工作线程 × IO 阶段**的延迟拆解表（每列紧凑展示 `p50/p90/p99`，单位 `us`，输出顶部附各阶段图例，最末行为跨线程精确聚合的 `ALL` 行）。每个工作线程在本地用无锁单写者对数-线性直方图统计自身请求，默认关闭（`[common] perf = false`），可通过启动参数 `--perf` 或控制通道在线启停（`cubestorcli stats --perf-on` / `--perf-off` / `--perf-reset`），并支持 `--op all|read|write|flush|other`、`--interval` 区间分位数和 `--all-stages`。

Unix 控制通道还支持 `SET_LOCAL_FLAGS` 和 `CHECK_WRITE`。列卷用 `cubestorcli list volume`，它扫描目录，不连接守护进程。

## 空间不足与卷写入错误

- **后端是否降级**：用 [`cubestorcli stats --source backend`](../operations/cubestorcli.md#stats) 查看 `local_space_emergency_active`、`local_prealloc_paused` 和 `local_cache_fill_paused`。日志 `local space emergency active=true` / `active=false` 记录进入和退出。对照[性能影响](constraints.md#emergency)排查共享读、顺序写或快照变慢的原因。
- **哪一个卷写入失败**：守护进程首次记录错误时打印 `卷名: write failed: 原因; setting WRITE_ERROR_SEEN`。在该节点用 [`cubestorcli info --name 卷名`](../operations/cubestorcli.md#info) 检查本地头的 `local_flags`。`stats` 的 I/O 错误计数不是卷错误标记；空间恢复或计数归零不表示数据已经恢复。

## 实例与设备绑定记录

- `/run/cubestor/instances/<pid>`：每个守护进程写下自己的前端监听地址并持锁，进程退出时删除；启动时会清理 pid 已不存在的旧记录。
- `/run/cubestor/nbd/nbdN`：NBD 设备绑定记录，`devices` 与 `detach --name` 读它定位哪块 `/dev/nbdN` 对应哪个卷。
- `/run/cubestor/ublk/ublkbN`：ublk 设备绑定记录（含 `sysfs_ino`、队列参数和 `pid`），供重启时 `USER_RECOVERY`、`devices` 以及离线 `detach` 使用。
- `/run/cubestor/bindings/<major>:<minor>`：前端无关的统一设备绑定注册表，每块已挂载的 NBD、NVMe、ublk 设备都会原子写入一条 `key=value` 记录，包含 `version`、`frontend`、`dev`、`sysfs_ino`、`export`、`instance`、可选 `control`、`pid` 以及单调递增的 `gen`。外部控制面或 cgroup/eBPF 代理可直接把内核 `<major>:<minor>` 映射到 Cubestor 卷名，并对照 `/sys/dev/block/<major>:<minor>` 的 `sysfs_ino` 防止内核设备号复用。守护进程启动时会按监听地址对账（已恢复设备保留 `gen` 并刷新 `pid` 与 `control`，失效记录被清理）。
