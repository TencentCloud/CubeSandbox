# NBD

NBD 前端使用 Fixed Newstyle，默认监听 `127.0.0.1:10809`。

只监听回环，是因为卷的共享走共享基线，不是把 NBD 暴露到网络上。本机虚拟机或内核设备连到这个地址即可。

内核挂载由 `cubestorcli attach` 完成：用户态做完 `NBD_OPT_GO`，再通过 NBD generic netlink 把已经连上的连接交给内核，进程随即退出。省略 `--device` 时由内核选一块空闲的 `/dev/nbdN`。交接之后，读写发生在内核与 `cubestord` 之间，`attach` 进程不再留在路径上。

## 握手

服务端送出 `NBDMAGIC` 和 newstyle 版本。客户端必须带 `NBD_FLAG_C_FIXED_NEWSTYLE`。同时带 `NBD_FLAG_C_NO_ZEROES` 时，导出名选项不再补 124 字节的 0。

没带 fixed newstyle 时，只接受旧的 `NBD_OPT_EXPORT_NAME`。

限制：

| 项目 | 值 |
| --- | --- |
| 握手读写超时 | 30 秒 |
| 排队握手连接上限 | 默认 512（由 `[common] accept-queue` 配置，固定 4–16 个握手工作线程处理，同步设置 TCP `listen` backlog），超出的计入 `cubestor_nbd_handshake_rejected_total` |
| 每个连接的选项个数 | 最多 32（首次成功执行 `NBD_OPT_LIST` 时一次性追加 `4 * 导出数` 个选项额度） |
| 单个选项载荷长度 | 最大 16 KiB |
| 选项里的字符串 | 最长 4096 字节 |
| 单次请求载荷 | 最大 64 MiB |
| 传输阶段超时 | 进入传输后清掉握手超时 |

## 支持的选项

| 选项 | 行为 |
| --- | --- |
| `NBD_OPT_EXPORT_NAME` | 旧式，选定导出后直接进入传输 |
| `NBD_OPT_ABORT` | 回复 ACK 并断开 |
| `NBD_OPT_LIST` | 列出后端 `list_exports()` 的名字。这是协议能力，不是 `cubestorcli list`，同一连接只能成功一次 |
| `NBD_OPT_INFO` | 返回导出大小、传输 flag、块大小。之后仍可 `GO` |
| `NBD_OPT_GO` | 选定导出并进入传输。未知名字返回 `NBD_REP_ERR_UNKNOWN` |
| `NBD_OPT_STRUCTURED_REPLY` | 打开结构化回复。同一连接只能成功一次 |
| `NBD_OPT_LIST_META_CONTEXT` | 通告 `base:allocation` |
| `NBD_OPT_SET_META_CONTEXT` | 选定 `base:allocation`。必须先打开结构化回复 |

`INFO` 通告的块大小：最小 512，首选值是卷的块大小，最大为 32 位无符号整数的上限。

不认识的选项返回 `NBD_REP_ERR_UNSUP`。`LIST` 带了载荷、过短的 `GO`，返回对应的选项错误。

## 传输 flag

只读卷带 `NBD_FLAG_READ_ONLY`。可写卷按会话能力带：

- `NBD_FLAG_HAS_FLAGS`
- `NBD_FLAG_CAN_MULTI_CONN`（后端允许时）
- `NBD_FLAG_SEND_FLUSH`
- `NBD_FLAG_SEND_FUA`
- `NBD_FLAG_SEND_WRITE_ZEROES`
- `NBD_FLAG_SEND_FAST_ZERO`
- `NBD_FLAG_SEND_DF`（仅协商了结构化回复之后）

`attach` 默认按 `[frontend] io-queues`（默认 4，静态范围 `1..=128`，可用 `--io-queues` 覆盖，运行时上限为 `min(在线 CPU 数, threads)`）建立多条 TCP 连接并通过 `NBD_ATTR_SOCKETS` 交给同一块 `/dev/nbdN` 设备。若服务端未通告 `NBD_FLAG_CAN_MULTI_CONN`，默认自动回退到单连接（显式传入 `--io-queues > 1` 时报错）。

## 支持的命令

| 命令 | 行为 |
| --- | --- |
| `NBD_CMD_READ` | 简单回复，或结构化 `NBD_REPLY_TYPE_OFFSET_DATA`。`DF` 要求一次回复一整段，且必须已打开结构化回复 |
| `NBD_CMD_WRITE` | 写入。可带 `FUA` |
| `NBD_CMD_DISC` | 断开，无回复 |
| `NBD_CMD_FLUSH` | 偏移和长度都必须是 0。可写卷才通告 flush |
| `NBD_CMD_WRITE_ZEROES` | 可带 `FUA`、`NO_HOLE`、`FAST_ZERO`。`FAST_ZERO` 不对齐块大小时返回不支持 |
| `NBD_CMD_BLOCK_STATUS` | 只在选定 `base:allocation` 之后有效。`REQ_ONE` 只返回一个 extent |

`base:allocation` 把已分配的数据和读出来是零的范围分开。显式零和还没分配的空洞在这条查询里都报告为读出来是零。

## 不支持的命令和 flag

| 项目 | 结果 |
| --- | --- |
| `NBD_CMD_CACHE` | `NBD_ENOTSUP` |
| `NBD_CMD_TRIM` | 没有实现。物理块不回收，已分配的块也不会改回“没有映射” |
| `RESIZE` 及扩展 | 没有实现 |
| 未知命令、未知 flag | `EINVAL` |
| `FUA` 用在不通告 FUA 的卷上 | 拒绝 |
| `NO_HOLE` 用在 write-zeroes 以外 | 拒绝 |
| `DF` 用在读以外，或没用结构化回复 | 拒绝 |
| `REQ_ONE` 用在 block status 以外 | 拒绝 |
| 读越过导出末尾 | 拒绝 |
| 写越过导出末尾 | `ENOSPC` |
| 只读卷上的写和 write-zeroes | `EPERM` |
| 非回环地址 | 配置阶段失败，不会开始监听 |

结构化回复的错误块使用 NBD 规定的结构化错误类型。简单回复使用 32 位 errno 风格的 NBD 错误码。

## `--run` 环境变量

子进程里可以读到：

| 变量 | 内容 |
| --- | --- |
| `CUBESTOR_FRONTEND` | `nbd` |
| `nbd_addr` | 监听 IP |
| `nbd_port` | 实际绑定的端口。`--listen 127.0.0.1:0` 时是内核分配的端口 |
| `uri` | `nbd://IP:PORT` |
