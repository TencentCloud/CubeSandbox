# NVMe-oF TCP

一个 NQN 对应一个卷 — 命名空间固定为 1。

NVMe 前端同样把块命令换成卷上的一段字节。它走 NVMe over Fabrics over TCP：连接先交换传输参数，再传命令和双向数据。默认监听 `127.0.0.1:4420`，只接受本机回环；I/O 队列数默认是 4。

一个连接的 NQN 只对应一个卷，命名空间固定是 1。Cubestor 不在这里做多命名空间、预留和分区；这里一个导出就是一份已经建好的卷。

不启用 header digest 和 data digest。ICReq 里要求 digest 时，握手会失败。不支持的 PDU 类型直接断开。

单个 in-capsule 或 H2C/C2H 数据段最大 128 KiB。SGL 使用 capsule 内的 SGL。

## 子系统名字

| NQN | 用途 |
| --- | --- |
| `nqn.2014-08.org.nvmexpress.discovery` | Discovery controller |
| `nqn.2026-11.io.cubestor:<export>` | 一个导出。`<export>` 是卷名 |

卷名无法放进这个 NQN 时，`attach` 直接失败。Discovery 和 I/O 控制器分开连接。I/O 控制器固定暴露 nsid 1，对应这一个导出。

`cubestorcli attach` 在 overlay 上会先补齐 local 文件，再直接通过内核 `/dev/nvme-fabrics` 连接，不依赖外部 `nvme-cli`。`--reconnect-delay`、`--ctrl-loss-tmo`、`--keep-alive-tmo`、`--io-queues` 分别对应内核参数 `reconnect_delay`、`ctrl_loss_tmo`、`keep_alive_tmo`、`nr_io_queues`。`--readonly` 在命名空间出现之后对该块设备 `BLKROSET`。卸载通过 sysfs `delete_controller` 断开对应控制器。

## Fabrics 与属性

连接命令走 Fabrics capsule。属性读返回控制器实现了的寄存器。属性写只接受 `CC`（偏移 `0x14`），用来置 `EN` 并进入 ready。其他属性写返回无效字段。

控制线程以非阻塞方式收发握手和 Admin 报文。未完成的握手最多占用 `accept-queue` 加控制线程数个名额。握手的 30 秒期限从服务端接受连接时算起，包含等待控制线程的时间，因此可能在读取首个报文前就已超时。正在执行的后端打开操作不能被强制中断，超期后返回的结果会被丢弃。

`cubestorcli attach` 默认向内核传入 `keep_alive_tmo=120`（秒），可用 `--keep-alive-tmo` 覆盖。Linux 在卸载时先停止发送心跳，再注销块设备，最后才发送关闭控制器的命令。较长的超时可降低并发卸载时服务端提前断开连接的风险，但也可能延迟发现失联主机。

实际保活超时由连接时协商的 KATO 决定。协议值 0 表示禁用，但在非发现控制器上，Linux 可能将命令行传入的 `0` 替换为内核默认值。收到命令会更新活动时间。超时时若同一控制器的 I/O 套接字上已有完整的命令报文等待处理，最多宽限一个额外的 KATO。检查不会消费报文或刷新活动时间，半包不能获得宽限。到期后关闭控制器及其 I/O 队列。

定时器每秒触发一次握手和保活超时检查。如果所有控制线程都阻塞在打开卷的操作上，两类检查都可能推迟，其他控制器的卷锁也可能延迟释放。

## 支持的 Admin 命令

| Opcode | 命令 | 行为 |
| --- | --- | --- |
| `0x02` | Get Log Page | 见下表 |
| `0x06` | Identify | 见下表 |
| `0x09` | Set Features | 见下表 |
| `0x0A` | Get Features | 见下表 |
| `0x0C` | Asynchronous Event Request | 收下后不产生事件，命令保持挂起 |
| `0x18` | Keep Alive | 成功，并刷新活动时间 |

其他 admin opcode 返回 Invalid Opcode，并带 Do Not Retry。

Identify（CNS）：

| CNS | 结果 |
| --- | --- |
| `0x00`，nsid 1 | Identify Namespace。非 discovery 控制器 |
| `0x01` | Identify Controller |
| `0x02` | 活动 nsid 列表，只有 1 |
| `0x03`，nsid 1 | Namespace Identification Descriptor，里面是导出名 |

Get Log Page：

| LID | 结果 |
| --- | --- |
| `0x70` | Discovery log，仅 discovery 控制器。每条记录指向一个导出的 NQN |
| `0x01` `0x02` `0x03` `0x04` | Error、SMART、Firmware、Changed Namespace。返回零页，表示没有记录这些日志 |
| 其他 | Invalid Log Page |

Set / Get Features：

| FID | 行为 |
| --- | --- |
| `0x07` Number of Queues | 非 discovery。按运行时上限 `min(在线 CPU 数, threads)`（最大 128）授予，Get 返回授予值 |
| `0x0F` Keep Alive Timer | Set 更新 KATO，Get 返回当前值 |
| `0x06` Volatile Write Cache | Get 返回 1。Set 返回成功，不改变落盘规则，写仍然按卷的 flush 语义 |
| `0x0B` Asynchronous Event Configuration | Get 返回 0。Set 返回成功 |
| `0x81` | Set 返回成功，没有对应的主机可见状态 |

其他 feature 返回 Feature Not Changeable。

## 支持的 I/O 命令

nsid 必须是 1。LBA 大小来自卷的 `block_size`。范围越过卷末尾返回 LBA Out of Range。

| Opcode | 命令 | 行为 |
| --- | --- | --- |
| `0x00` | Flush | 把该卷已接受的数据刷到存储 |
| `0x01` | Write | 数据来自 capsule 或 H2C。长度必须到齐，否则 Data Transfer Error |
| `0x02` | Read | C2H 数据，按 128 KiB 分段 |
| `0x08` | Write Zeroes | 把范围内的块记为显式零 |

只读连接上的写、写零和会改数据的命令返回只读错误。后端空间不足映射为 Namespace Insufficient Capacity。

## 不支持

下面的命令和能力会返回 Invalid Opcode、Invalid Field，或在握手阶段被拒绝：

- Dataset Management、Compare、Verify、Write Uncorrectable、Copy、Zone 命令
- Reservation
- 多 namespace、namespace 管理（Attach / Detach / Create / Delete NS）
- 固件下载和提交、格式化、安全擦除、Sanitize、Device Self-test
- 指令流、SGL 以外的 PRP 数据传输
- Header digest、Data digest、TLS、RDMA、FC
- 非回环地址
- 把一块盘分成多个 nsid。一个连接的 NQN 只对应一个卷

配置的 `io-queues`（默认 4，静态范围 `1..=128`）决定 `cubestorcli attach` 未传 `--io-queues` 时的默认队列数；显式传入 `--io-queues` 可按需覆盖。服务端 `Set Features` 的授予上限为 `min(在线 CPU 数, threads)`（最大 128）。
