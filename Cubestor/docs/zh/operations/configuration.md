# 配置

示例文件位于 `config/cubestord.conf.example`。

```
cubestord --config /etc/cubestor/cubestord.conf
cubestorcli --config /etc/cubestor/cubestord.conf list volume
```

键名大小写不敏感，`_` 和 `-` 等价。布尔值接受 `1/0`、`true/false`、`yes/no`、`on/off`。

## `[common]`

| 键 | 默认 | 作用 |
| --- | --- | --- |
| `threads` | 在线 CPU 数乘 4，再限制在 16 到 256 之间 | 工作线程数，至少 1。NBD、NVMe 和 ublk 相同 |
| `conn-batch` | 8 | 一次 epoll 唤醒最多连续处理的事件数，至少 1（用于 NBD / NVMe） |
| `accept-queue` | 512 | 控制通道（`control-socket`、`ublk` 控制口）与前端握手（`nbd`、`nvme`）固定工作线程池前的有界排队队列容量，同时决定对应监听套接字的 `listen(2)` backlog（范围 `1..=65536`，backlog 限制在 `128..=65535` 且受内核 `net.core.somaxconn` 约束；命令行对应 `--accept-queue`） |
| `readonly` | false | 所有导出只读 |
| `pidfile` | 不创建 | 启动时非阻塞排他 `flock`，进程退出前一直持有 |
| `log-level` | `info` | `error`、`warn`、`info`、`debug` |
| `log-file` | 不写文件 | 启动时打开，之后追加 |
| `stats-file` | 不写 | Prometheus 文本的输出路径 |
| `metrics` | `true` | 打开每请求的 iops、带宽、延迟和错误计数。`--debug` 也会打开 |
| `perf` | `false` | 打开按工作线程 × IO 阶段的延迟直方图统计（也可通过 `cubestorcli stats --perf-on\|--perf-off` 运行时动态开关） |
| `metrics-listen` | `127.0.0.1:19092` | HTTP `/metrics` 监听地址（`off` 或空值关闭；环境变量 `CUBESTOR_METRICS_LISTEN`） |
| `multi-instance` | false | false 时第二个 `cubestord` 因实例锁退出 |
| `verify-policy` | `off` | `DATA_VERIFY` 卷读校验失败时的处理策略：`off`、`warn`、`error`、`abort`、`fence` |
| `control-socket` | `/run/cubestor/control/<ip>-<port>.ctl` | 本机控制通道，用于 `stats`、`perf` 与在线策略标记（命令行对应 `--control`）。所有前端始终开启（非 root 回退到 `$XDG_RUNTIME_DIR/cubestor/control` 或 `$TMPDIR/cubestor-control-<uid>`）；显式配置可覆盖为自定义路径或本机回环 `ADDR:PORT`（`SET_LOCAL_FLAGS` / `attach --reclaimable` 等写类命令仅限 Unix 套接字） |

## `[frontend]`

`type` 省略时是 `nvme`，默认监听 `127.0.0.1:4420`。

### `type = nvme`

| 键 | 默认 | 作用 |
| --- | --- | --- |
| `listen` | `127.0.0.1:4420` | 本机回环 TCP |
| `io-queues` | 4 | 每卷默认 I/O 队列数（静态范围 `1..=128`，可通过 `cubestorcli attach --io-queues` 覆盖；运行时上限为 `min(在线 CPU 数, threads)`） |
| `max-io-size` | 协议默认（NVMe `128K` / ublk `512K` / NBD `64M`） | 可选跨前端统一单次 I/O 传输上限（命令行 `--max-io-size`，须为 `64K`–`1M` 之间的 2 的幂，如 `256K`、`512K`、`1M`）；未配置时各前端沿用各自默认值。NVMe 用于设置 `MDTS`/`MAXH2CDATA`，ublk 用于设置 `max_io_buf_bytes`/`max_sectors`，NBD 用于通告并校验 `NBD_INFO_BLOCK_SIZE` 上限 |
| `vol-read-iops` | 0 | 每个卷各自的读 IOPS，0 不限制 |
| `vol-read-bandwidth` | 0 | 每个卷各自的读带宽，字节/秒，后缀 K/M/G/T |
| `vol-write-iops` | 0 | 每个卷各自的写 IOPS。flush 算 1 次，不计字节 |
| `vol-write-bandwidth` | 0 | 每个卷各自的写带宽 |

### `type = nbd`

| 键 | 默认 | 作用 |
| --- | --- | --- |
| `listen` | `127.0.0.1:10809` | 本机回环 TCP。非回环地址被拒绝 |
| `io-queues` | 4 | 每卷默认 NBD 连接数（静态范围 `1..=128`，可通过 `cubestorcli attach --io-queues` 覆盖；运行时上限为 `min(在线 CPU 数, threads)`） |
| `max-io-size` | 协议默认（`64M`） | 与 NVMe 相同，可选跨前端单次 I/O 上限（`64K`–`1M`，2 的幂） |
| `vol-*` | 0 | 与 NVMe 相同，按卷限流 |

`queue-depth` 出现在 NBD 或 NVMe 段里会报错。

### `type = ublk`

需要 Linux >= 6.6、已加载 `ublk_drv` 模块并具备 `CAP_SYS_ADMIN` 权限。

| 键 | 默认 | 作用 |
| --- | --- | --- |
| `listen` | `127.0.0.1:10810` | 本机回环 TCP 控制地址（供 `cubestorcli attach/detach/devices` 使用）。非回环地址被拒绝 |
| `io-queues` | 4 | 每块设备默认硬件队列数（静态范围 `1..=128`，可通过 `cubestorcli attach --io-queues` 覆盖；运行时上限为 `min(在线 CPU 数, threads)`） |
| `queue-depth` | 16 | 每个硬件队列默认深度，`1..=1024` |
| `max-io-size` | 协议默认（`512K`） | 与 NVMe 相同，可选跨前端单次 I/O 上限（`64K`–`1M`，2 的幂），对应 `max_io_buf_bytes` / `max_sectors` |
| `vol-*` | 0 | 与 NVMe 相同，按卷限流 |

关于 `io-queues` 的使用说明：
- **默认值而非服务端硬上限**：在 `nbd` 和 `nvme` 模式下，`[frontend] io-queues` 仅在 `cubestorcli attach` 读取同一配置文件时用作每卷默认连接/队列数，并非 `cubestord` 对第三方客户端的硬上限（NVMe 服务端按 `min(在线 CPU 数, threads)` 限制 `Set Features 0x07`，NBD 连接数由客户端决定）。在 `ublk` 模式下，`cubestord` 直接将其作为未指定 `io_queues` 的 `ATTACH` 请求的默认 `nr_hw_queues`，同样受 `min(在线 CPU 数, threads)` 约束。

关于 `max-io-size` 的使用说明：
- **仅对新挂载生效**：修改 `max-io-size` 并重启 `cubestord` 后，仅影响新 attach 的设备；ublk 经 `USER_RECOVERY` 恢复的存量设备仍保留创建时的 `max_io_buf_bytes`，存量 NVMe/NBD 连接也需重新挂载才会重新协商。
- **NBD 内核队列同步**：使用 NBD 时，`cubestorcli attach` 会自动读取服务端通过 `NBD_INFO_BLOCK_SIZE` 通告的最大块大小并写入 `/sys/block/nbdN/queue/max_sectors_kb`。若使用旧版 CLI 或第三方 `nbd-client` 挂载，Linux 内核会停在默认 128 KiB（配置 `< 128K` 时可能触发 `EINVAL`，配置 `> 128K` 时不会放大）。
- **与 `shared-cache-max-io` 的联动**：overlay 后端的 `[backend] shared-cache-max-io` 默认为 `0`（不限长度），将 `max-io-size` 调大到 `512K` 或 `1M` 后，大读默认同样会触发 `shared → local` 缓存填充；如果希望大于某阈值的顺序大读直接透读共享层而不写本地盘，可显式配置 `shared-cache-max-io`（如 `256K`）。

## `[backend]`

`type` 可以省略：同时有 `local-dir` 和 shared 存储配置时视为 overlay，只有 `dir` 时视为 local。两边的目录键混用会报错。

### `type = overlay`

| 键 | 默认 | 作用 |
| --- | --- | --- |
| `local-dir` | 必填 | 本机可写层 |
| `shared-dir` | 与 `shared-plugin-so`、`shared-plugin-grpc` 三选一 | 内置基线目录。不能和 local 是同一目录 |
| `shared-plugin-so` | 与 `shared-dir`、`shared-plugin-grpc` 三选一 | 进程内 C ABI `.so` 路径 |
| `shared-plugin-so-config` | 空 | 原样传给 `.so` 的 `init`。目录参考插件把它当作目录路径 |
| `shared-plugin-grpc` | 与 `shared-dir`、`shared-plugin-so` 三选一 | gRPC 转发进程地址，`HOST:PORT` 或 URL |
| `follow` | true | 未改写的页是否读本地父卷 |
| `shared-cache` | `all` | `all` 把读到的共享数据写入本地层，并标成来自共享。`off` 不缓存。`reclaim = 2` 时，剩余空间低于 `reclaim-low` 暂停新增缓存，达到 `reclaim-high` 后恢复。 |
| `shared-cache-max-io` | `0` | 只有不超过这个长度的读才缓存到本地。0 表示不限长度 |
| `local-prealloc-window` | `8M` | 本地数据块顺序分配时的 `fallocate(FALLOC_FL_KEEP_SIZE)` 滑动预分配窗口。小于 `2 * block_size` 时关闭预分配，卷关闭时回收窗口末尾的未用块。元数据始终通过 buffered `pwrite` 写入。 |
| `local-cache-policy` | `writeback` | 本地数据区写入策略：`writeback`（内核回写）、`writebehind`（后台请求回写）、`writearound`（`O_DIRECT` 写）。所有模式下数据读和元数据均保持 buffered |
| `local-cache-writebehind-threads-max` | `4` | 整个守护进程的回写线程上限，范围 1–64。每个分片按需启动一个线程 |
| `local-cache-writebehind-threshold` | `4M` | 每个 8 MiB 区域按写入涉及的 4 KiB 单元去重计数，部分写入也算一个完整单元。范围为 `4K`–`8M`，须为 `4K` 的倍数。区域首次写入后经过 `local-cache-writebehind-max-age-ms` 也可触发回写 |
| `local-cache-writebehind-max-age-ms` | `1000` | 脏区域自首次写入起等待触发后台回写的最大时间（毫秒），范围 1–3600000 |
| `local-cache-writebehind-max-dirty` | `256M` | 守护进程级排队及在途回写提示总脏页额度，范围 `8M`–`64G`，须为 `4K` 的倍数；按分片均分且每分片最低 8 MiB |
| `local-block-remap` | `true` | 新建稀疏本地 overlay 卷（`prepare`/`attach`）的默认策略：将本地物理块号及 `alloc_bitmap` 与共享层解耦（写 `CUBESTOR_L_INCOMPAT_BLOCK_REMAP = 0x1`），使随机覆盖写和读缓存均顺序分配。**兼容性提示**：共享基线格式零变化（集群内开/关节点可混用同一共享存储），但旧版本 `cubestord`/`cubestorcli` 不认识本地 incompat 位 `0x1`，会直接拒绝打开、`sync` 或 `check --fix`；如需兼容旧版本或准备回滚，显式配置 `local-block-remap = false`（并在回滚前 `sync` 并清理本机已生成的 remap 本地文件） |
| `reclaim` | 2 | 0 关闭，1 只删失去 shared 的 local，2 再按水位淘汰符合条件的本地副本 |
| `reclaim-low` | 本地文件系统容量的 10%，最低 1 GiB（小于 4 GiB 时上限为 25%） | 级别 2 的[回收](../design/reclaim.md)低水位。可显式指定正数（MiB），不受默认值上下限限制。若水位与文件系统容量不匹配或存在冲突，启动时输出 `warn` 日志并自动修正为安全有效值。 |
| `reclaim-high` | 实际生效的 low 的两倍 | MiB，须大于 low 且在本地文件系统可达容量内（不合理时输出 `warn` 并自动修正） |
| `reclaim-interval` | 60 | 定期回收扫描间隔（秒）。级别 2 在扫描之间每秒检查一次本地剩余空间。 |
| `reclaim-orphan-grace` | 600 | 守护进程级别 1 回收删除 orphan 前，本地卷必须在健康共享挂载上持续缺席的最短时间（秒，`0` 关闭观察期；不影响级别 2 已同步卷的即时淘汰）。 |
| `shared-io-timeout` | 0（不限） | `cubestord` 在共享目录 FUSE 重启/重新挂载或 `.so` / `gRPC` 插件故障期间重试共享数据面 I/O 的最大等待时间（秒），超时返回 `EIO`。`0` 表示一直等待直至恢复或守护进程退出。控制面 `open`/`list` 不会在共享故障期间休眠等待：恢复后仅执行一次即时的失效句柄刷新即可成功，故障期间直接快速失败，避免 attach/重连握手卡死并长时间占用本地锁。注意：进程内无感恢复仅在部署编排器的存活探针/重启窗口内生效（例如 systemd `cubestor-mount.sh` 及 Kubernetes `livenessProbe` 默认阈值）。 |
| `local-space-reserve` | `min(100M, 本地文件系统总容量的 5%)`（`reclaim = 2` 时同时低于 `reclaim-low`） | 本地剩余空间保护水位（支持 `K`/`M`/`G`/`T`，`0` 关闭）。`cubestord` 后台每秒探测一次 `fstatvfs`（低空间时每 200ms，突发大写提前探测）；剩余空间低于该值时将新写通过前端定时器弹回重试（不阻塞 `pread`/`flush`/`write_zeroes`/`detach`）并暂停 `shared-cache` 读缓存回填。若显式值超出文件系统可达容量或在 `reclaim = 2` 时 `>= reclaim-low`，启动时输出 `warn` 日志并自动修正为安全有效值。 |
| `local-nospace-retry-timeout` | `0`（不限） | 本地空间持续低于 `local-space-reserve` 时，弹回重试等待的最大秒数；超时返回 `ENOSPC`。`0` 表示一直弹回重试直至空间恢复或设备停机/卸载（受宿主机块设备 I/O 超时限制）。仅在 `local-space-reserve > 0` 时生效。 |
| `local-read-iops` / `local-read-bandwidth` | 0 | 本进程全部 local 卷合计 |
| `local-write-iops` / `local-write-bandwidth` | 0 | 同上，写 |
| `shared-read-iops` / `shared-read-bandwidth` | 0 | 本进程全部 shared 卷合计 |
| `shared-write-iops` / `shared-write-bandwidth` | 0 | 同上，写 |

没有 `shared-dir` 时，`cubestorcli` 的 create、sync、clone、delete、info、check、list、prepare、diff、export 走已配置的 `.so` 或 gRPC。离线 sync 从打开 shared 卷到发布结束持有独占锁；只读命令不加这把锁。

无论使用哪种共享后端，设备写入始终落在本地层，空间或配额不足时可能返回 `ENOSPC` 或 `EDQUOT`。`cubestorcli sync` 将本地变更发布到共享基线。`reclaim` 通过对应的共享后端检查卷是否存在并读取卷头，只删除本地文件。

**升级兼容**：旧版 overlay 配置项 `shared-fallback-low`、`shared-fallback-high` 及对应的 `cubestord` 参数 `--shared-fallback-low`、`--shared-fallback-high` 仍按无符号整数解析。解析后忽略，非零设置会触发告警，不影响回收水位。Helm 和 one-click 不再生成这两项配置。

### `type = local`

| 键 | 默认 | 作用 |
| --- | --- | --- |
| `dir` | 必填 | 镜像目录 |
| `follow` | true | 同目录父卷 |
| `local-prealloc-window` | `8M` | 本地数据块顺序分配时的 `fallocate(FALLOC_FL_KEEP_SIZE)` 滑动预分配窗口。小于 `2 * block_size` 时关闭预分配。元数据始终通过 buffered `pwrite` 写入。 |
| `local-cache-policy` | `writeback` | `writeback`、`writebehind` 或 `writearound`（语义与 overlay 后端一致） |
| `local-cache-writebehind-threads-max` | `4` | 整个守护进程的回写线程上限，范围 1–64 |
| `local-cache-writebehind-threshold` | `4M` | 区域回写阈值，语义与 overlay 一致，`4K`–`8M`，须为 `4K` 的倍数 |
| `local-cache-writebehind-max-age-ms` | `1000` | 脏区域最大等待回写时间（毫秒），1–3600000（语义与 overlay 一致） |
| `local-cache-writebehind-max-dirty` | `256M` | 守护进程级回写提示总脏页额度，`8M`–`64G`，须为 `4K` 的倍数（语义与 overlay 一致） |
| `local-space-reserve` | `min(100M, 本地文件系统总容量的 5%)` | 本地剩余空间保护水位（`0` 关闭，语义与 overlay 一致，后台每秒 `fstatvfs` 探测并在低空间时弹回写请求重试） |
| `local-nospace-retry-timeout` | `0`（不限） | 本地低空间写重试最大等待秒数，`0` 表示一直等待直至恢复或停机（语义与 overlay 一致） |
| `local-read-*` / `local-write-*` | 0 | 这个目录上全部卷合计 |

local 段里不能写 `local-dir`、`shared-dir`、`shared-plugin-so`、`shared-plugin-so-config`、`shared-plugin-grpc`、`shared-cache*`、`reclaim*`、`shared-read-*`、`shared-write-*`。

### 本地缓存默认值

这些配置项设置的是守护进程默认值，不是卷的全局头缓存模板。`cubestorcli` 用模板初始化新本地副本，即使指定 `--config`，也不会把守护进程的生效值写入卷。

两个后端都由 `cubestord` 在首次打开镜像时分别确定 `local-cache-policy` 和 `local-cache-writebehind-threshold`。本地头中合法且非零的字段优先于守护进程的对应设置。字段为零、策略未知或阈值非法时，仅该字段回退到守护进程的设置，盘上原值不变。`local-cache-writebehind-threads-max`、`local-cache-writebehind-max-age-ms` 和 `local-cache-writebehind-max-dirty` 始终由守护进程统一控制。

例如，守护进程采用默认配置（`writeback`、`4M`、最多 4 个后台线程）时，只指定 `writebehind` 的卷使用 `4M` 阈值；只指定 `1M` 的卷仍用 `writeback`，阈值不起作用。

`writebehind` 的前台写入不等待队列腾出空间。每个分片的队列上限为 `local-cache-writebehind-max-dirty / local-cache-writebehind-threads-max`（默认 `256 MiB / 4 = 64 MiB`），按 4 KiB 单元向下取整，最低为 8 MiB。过载时可能丢弃回写提示，内核仍会回写，flush/FUA 语义不变。

可写打开 `writearound` 卷时，块大小必须至少为 4096 字节且为 4 KiB 的倍数。文件系统不支持 `O_DIRECT` 或设置 `POSIX_FADV_RANDOM` 失败时，打开失败，不会自动切换到 `writeback`。

同一卷的所有使用者共享这次打开时确定的设置，直到最后一个使用者关闭卷。要改变继承的默认值，需用新配置重启 `cubestord`。如何为单个卷指定参数，见[按卷设置本地缓存](cubestorcli.md#按卷设置本地缓存)。

## `[cli]`

只影响 `cubestorcli sync`，守护进程不读。

| 键 | 默认 | 作用 |
| --- | --- | --- |
| `sync-iops` | 0 | 每秒拷贝操作数。一次合并后的范围算 1 次。命令行 `--iops` 优先 |
| `sync-bandwidth` | 0 | 每秒字节数。命令行 `--bandwidth` 优先 |

## 一份可直接改的例子

```ini
[common]
threads = 16
readonly = false
pidfile = /run/cubestord.pid
log-level = info
metrics = true
log-file = /var/log/cubestord.log
stats-file = /run/cubestord.stats
control-socket = /run/cubestord.ctl

[frontend]
type = nvme
listen = 127.0.0.1:4420

[backend]
type = overlay
local-dir = /var/lib/cubestor/local
shared-dir = /var/lib/cubestor/shared
follow = true
```

把 `[frontend] type` 改成 `nbd`、`listen` 改成 `127.0.0.1:10809` 就是 NBD 数据面；改成 `type = ublk`、`listen = 127.0.0.1:10810`（可选 `io-queues`、`queue-depth`）就是 ublk 前端。把 `[backend]` 改成 `type = local` 和 `dir = ...` 就是单目录。
