# 可观测性

## 日志

默认级别是 `info`。`--log-level` 可取 `error` / `warn` / `info` / `debug`。`--daemon` 时同时写 syslog。

`--log-file` 在启动时打开一次，之后一直追加。重新打开只发生在确实要写日志的时候，不会在每个请求上开关文件。`SIGUSR1` 把当前 Prometheus 文本打进日志。

前端还会打一行监听地址，例如 `listening nbd tcp 127.0.0.1:10809`。端口配成 0 时，这行里的端口才是内核实际分配的端口。

## 指标

`metrics` 默认关闭。关闭时计数保持 0，`stats` 仍能连上，但表是空的。打开方式：配置 `metrics = true`，或命令行 `--metrics`。`--debug` 也会打开采集。

`--stats-file` 指向一个文件。大约每 10 秒，以及收到 `SIGUSR1` 时，用原子替换写成 Prometheus 文本。内容包括 NBD 连接数、请求次数、字节、错误、延迟桶，以及后端的同类计数。原子替换是为了让读这个文件的人不会看到写了一半的文本。

## 统计通道

`control-socket` 或 `--control` 是一条独立监听，可以是路径，也可以是本机回环的 `地址:端口`。不配置就没有这条通道。它不从数据面的 `--listen` 推导，也不是 NBD 或 NVMe 协议。读写走数据监听，统计走这条通道，避免把管理查询和块请求混在同一个协议里。

`cubestorcli stats` 连上之后，按前端、后端和 NBD 输出对齐的表。一次运行打累计值。`--interval` 先打累计，再按间隔打速率。`--export` 只留一个卷。`--source` 取 `all`（默认）/ `frontend` / `backend` / `nbd`。

当前这条通道只有统计，没有列出卷的控制命令。列卷用 `cubestorcli list volume`，它扫描目录，不连接守护进程 — 守护进程没启动时也能看到目录里有哪些卷。

## 实例记录

每个守护进程在 `/run/cubestor/instances/<pid>` 写下自己的数据监听地址，并持有一把锁。进程退出时删掉该文件。启动时会清掉 pid 已经不在的记录。NBD 设备绑定记在 `/run/cubestor/nbd/nbdN`，`devices` 与 `detach --name` 读它，用来知道哪块 `/dev/nbdN` 对应哪个卷。
