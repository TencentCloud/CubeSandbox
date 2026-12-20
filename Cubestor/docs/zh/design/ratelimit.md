# 限流

限流用令牌桶：超限时请求等待拿令牌，不会被丢掉。值为 **0** 表示不限制。带宽可用 `K` / `M` / `G` / `T` 后缀（按 1024 进位）。

一共四类限速，回答不同问题：

| 维度 | 配置位置 | 键 | 限制谁 |
| --- | --- | --- | --- |
| 卷 | `[frontend]` | `vol-read-iops` / `vol-read-bandwidth` / `vol-write-iops` / `vol-write-bandwidth` | **每个已打开的卷各自**一套桶，避免单卷打满机器 |
| 本地存储 | `[backend]` | `local-read-iops` / `local-read-bandwidth` / `local-write-iops` / `local-write-bandwidth` | 本进程里，打到**本地层**（overlay 的 `local-dir`，或 local 后端的 `--dir`）的全部卷合计 |
| 共享存储 | `[backend]`（仅 overlay） | `shared-read-iops` / `shared-read-bandwidth` / `shared-write-iops` / `shared-write-bandwidth` | 本进程里，打到**共享基线**的全部卷合计。local 后端不能配这些键 |
| 发布 | `[cli]` | `sync-iops` / `sync-bandwidth` | 只约束 `cubestorcli sync` 的拷贝；命令行 `--iops` / `--bandwidth` 优先 |

读写分开计。写侧里，flush 算 **1 次写 IOPS**，不计带宽字节。`sync` 里一次合并后的拷贝范围算 1 次 `sync-iops`，字节按实际复制长度计入 `sync-bandwidth`。

设备热路径上的 `vol-*` / `local-*` / `shared-*` 由守护进程按配置生效；也可在命令行用同名参数覆盖。`sync-*` 只影响 CLI 发布，默认 0（不限），单独限是为了大批量顺序写时别把共享存储占满，影响还在读基线的节点。

在 NBD / NVMe 上，超限的请求会暂停该连接直到定时器唤醒；在 ublk 上，工作线程会把超限请求挂到本地定时器堆异步重试而不在线程内 `sleep`。各种前端下，其他卷都照常继续运行。

示例（overlay）：

```ini
[frontend]
type = nvme
listen = 127.0.0.1:4420
vol-read-iops = 8000
vol-write-iops = 4000
vol-write-bandwidth = 200M

[backend]
type = overlay
local-dir = /var/lib/cubestor/local
shared-dir = /var/lib/cubestor/shared
local-write-bandwidth = 800M
shared-read-bandwidth = 400M
shared-write-bandwidth = 200M

[cli]
sync-iops = 1000
sync-bandwidth = 100M
```

键的默认值与段归属见[配置](../operations/configuration.md)。
