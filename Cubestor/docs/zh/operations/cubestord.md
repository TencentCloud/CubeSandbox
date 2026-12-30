# cubestord

守护进程做卷的 IO 读写：监听 NBD / NVMe / ublk，服务已有卷。创建、导入、发布用 `cubestorcli`，先把卷放入配置指定的目录。

## 启动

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

`--daemon` 在子进程完成监听、控制通道和实例记录之后，父进程才返回，并打开 syslog。启动失败时父进程打印错误，退出码为 1，不会先返回成功。

`--listen 127.0.0.1:0` 让内核分配端口。实际端口打在日志 `listening nbd tcp`、`nvme listening` 或 `ublk listening` 里，写进 `/run/cubestor/instances/<pid>`，`--run` 时也写进环境变量。

使用 `--frontend ublk`（需要 Linux >= 6.6、已加载 `ublk_drv` 模块并具备 `CAP_SYS_ADMIN`）时，启动还会探测 `/dev/ublk-control` 特性位，并在进入主循环前并行恢复绑定到同一 `--listen` 地址的 `QUIESCED` `/dev/ublkbN` 设备。

## 参数

命令行基本与配置文件的键一一对应，见 [configuration.md](configuration.md)（其中配置键 `control-socket` 对应的命令行参数是 `--control PATH|ADDR:PORT`；`[common]` 也支持 `--multi-instance`、`--verify-policy off|warn|error|abort|fence`）。只在命令行出现、没有同名配置键的有：

| 参数 | 作用 |
| --- | --- |
| `--config FILE` / `-c` | 读 INI。后面的参数覆盖文件 |
| `--daemon` | 转入后台 |
| `--run CMD` | 监听成功后用 `/bin/sh -c CMD` 跑子进程，子进程退出则守护进程退出，退出码跟随子进程 |
| `--debug` | 调试日志，并打开 metrics |

前端：

```
--frontend nbd|nvme|ublk
--listen ADDR:PORT
--io-queues N          nbd、nvme 和 ublk（默认 4，1..=128；ublk 作为默认 nr_hw_queues，nbd/nvme 通过共享配置文件供 cubestorcli attach 作为默认值而非服务端硬上限；运行时上限为 min(在线 CPU 数, threads)）
--queue-depth N        仅 ublk（1..=1024，默认 16）
```

后端：

```
--backend overlay|local
--local-dir DIR --shared-dir DIR
--dir DIR
--follow[=BOOL]
--shared-cache off|all
--shared-cache-max-io SIZE
--local-prealloc-window SIZE
--local-cache-policy writeback|writebehind|writearound
--local-cache-writebehind-threads-max N     （1..=64，默认 4）
--local-cache-writebehind-threshold SIZE    （4K 到 8M，须为 4K 的倍数，默认 4M）
--local-cache-writebehind-max-age-ms MS     （1..=3600000，默认 1000）
--local-cache-writebehind-max-dirty SIZE    （8M 到 64G，须为 4K 的倍数，默认 256M）
--local-block-remap[=BOOL]
--reclaim 0|1|2 --reclaim-low MB --reclaim-high MB --reclaim-interval SEC --reclaim-orphan-grace SEC
--shared-io-timeout SEC                     （默认 0 = 一直等待共享恢复）
--local-space-reserve SIZE                  （0 关闭；默认 min(100M, 本地文件系统总容量的 5%)，reclaim=2 时默认值不超过 reclaim-low/2）
--local-nospace-retry-timeout SEC           （每次持续低空间的重试时限，默认 0 = 不限）
```

两个后端的缓存策略（默认 `writeback`）和回写阈值参数设置的是[守护进程默认值](configuration.md#本地缓存默认值)。首次打开卷时，本地头中未设置或非法的字段分别直接回退到守护进程默认值，全局头模板不参与运行时取值。`inherit` 和阈值 `0` 只用于 `cubestorcli` 的卷参数。后台线程数上限对整个守护进程生效。

限流见配置文档。0 是不限制。

## 单实例和地址冲突

默认不带 `--multi-instance` 时，第二个进程在绑地址之前就因 `/run/cubestor/cubestord.lock` 失败，退出码 1，错误里包含 `already running`。

`--multi-instance` 之后：

- 同一个 `--listen` 再次绑定，失败信息包含 `already in use`。
- 同一个 `--pidfile` 已被锁，失败信息包含 `already locked`。

进程退出后监听端口自然释放。`SIGKILL` 之后可以用同一地址马上再启动。

## 信号

| 信号 | 作用 |
| --- | --- |
| `SIGINT` `SIGTERM` `SIGHUP` | 停止接收，刷完已打开的可写卷，写指标快照，删除 pidfile 和控制套接字文件，退出码 0（ublk 设备切入 `QUIESCED`，供重启后通过 `USER_RECOVERY` 接管） |
| `SIGUSR1` | 把 Prometheus 文本写入日志，并刷新 `--stats-file`。不打断 I/O |

## `--run`

子进程继承数据面地址，便于同一条命令里导出或挂载。命令运行期间守护进程仍处理信号，并继续做周期维护，例如采样本地磁盘剩余空间。收到停止信号时，先向这条命令发 `SIGTERM`，再按守护进程停机退出，退出码为 0。命令自己结束时，退出码跟随命令。NBD 的变量是 `CUBESTOR_FRONTEND=nbd`、`nbd_addr`、`nbd_port`、`uri=nbd://ADDR:PORT`。

```bash
cubestord --listen 127.0.0.1:0 --backend local --dir /tmp/volumes \
  --run 'cubestorcli local export --dir /tmp/volumes vol ./vol.raw'
```

NVMe 的变量是 `CUBESTOR_FRONTEND=nvme`、`nvme_addr`、`nvme_port`、`uri=nvme://ADDR:PORT`。ublk 的变量是 `CUBESTOR_FRONTEND=ublk`、`ublk_addr`、`ublk_port`。挂载更常见的做法是另起 `cubestorcli --config ... attach`。

## 目录权限

`local-dir`、`shared-dir` 或 `dir` 需要守护进程的用户能读写镜像文件。`pidfile`、`log-file`、`stats-file`、`control-socket` 的父目录要事先存在。使用 `--frontend ublk` 时还需要访问 `/dev/ublk-control` 和 `/dev/ublkcN` 的权限（`CAP_SYS_ADMIN`）。
