# 设计前提与限制

本文件集中说明 Cubestor 当前设计所依赖的前置假设、边界条件与明确不支持的场景。违反这些前提的使用方式不在正确性或安全性保证范围内。

## 运行平台与网络边界

- **仅支持 Linux（`x86_64` / `aarch64`）**：数据面与控制面直接调用 `epoll`、`io_uring`、`eventfd`、`timerfd`、`pipe2`、`fallocate`、`flock` 及内核 NBD / NVMe-oF TCP / `ublk_drv` 接口。使用 `--frontend ublk` 需要 Linux >= 6.6、已加载 `ublk_drv` 模块并具备 `CAP_SYS_ADMIN`。不支持 macOS、BSD 或 Windows。
- **前端监听仅限本机 TCP loopback**：`cubestord` 的 NBD、NVMe/TCP 与 ublk 控制监听地址强制校验 `is_loopback()`（`127.0.0.1` / `::1`）。**前端监听不支持 Unix domain socket，也不支持绑定非 loopback 地址对外暴露**。
- **控制通道仅限本机**：守护进程控制通道只接受本机 Unix 路径（`0600` 权限，root 默认 `/run/cubestor/control/<ip>-<port>.ctl`，非 root 回退 `$XDG_RUNTIME_DIR`/`$TMPDIR`）或 loopback TCP。在线更新本地标记（`SET_LOCAL_FLAGS`）和受管设备轻量刷新检查（`CHECK_WRITE`）只允许通过 Unix 控制套接字执行。
- **无内置网络认证与 TLS**：数据面默认依赖本机 loopback 隔离；`shared-fs-grpc` 转发服务本身不带认证与 TLS，默认仅允许绑定 loopback 地址（如需在受信任的隔离网络监听非 loopback 地址，必须显式传入 `--allow-non-loopback`）。

## 卷生命周期与并发写

- **单卷单写者**：可写本地卷通过文件锁（`flock`）互斥，同一时刻只允许一个读写导出 / 挂载点写入同一本地卷，不支持多写者并发共享同一本地文件。
- **已发布的本地层冻结为只读**：本地层一旦 `sync` 成功并标记为已发布（`SYNCED`），不再接受设备写入；继续修改必须先 `clone` 出新一层。
- **控制面与数据面职责隔离**：`cubestord` 只服务已经存在的卷，不会在打开时创建或删除卷；离线检查与修复（`cubestorcli check --fix`）要求目标卷当前没有活跃写者。
- **不支持跨卷事务**：刷新（`flush` / `FUA`）与崩溃一致性顺序只针对单卷保证。

## Emergency

**Emergency 是整个后端的低空间状态，`WRITE_ERROR_SEEN` 表示单个本地卷曾发生写入错误。** 进入 Emergency 不代表卷已损坏；退出 Emergency 也不代表失败的写入已经补齐。`local` 和 `overlay` 都受影响，详见[触发与恢复条件](reclaim.md#emergency)。

### 性能影响

- **共享读（仅 overlay）**：暂停新增 `shared-cache` 填充，不主动驱逐已缓存的块。本地未命中的同一块可能反复从共享端读取，增加共享带宽消耗和读尾延迟，冷启动或跨节点恢复可能变慢。级别 2 下，默认水位从 10% / 20% 提高到 20% / 40% 后，回收和暂停填充可能更早发生，退出 Emergency 后也可能仍需等到 `reclaim-high` 才恢复填充。
- **本地写入**：暂停顺序写预分配，按需分配新块可能增加文件系统元数据开销和碎片，降低持续写吞吐。进入时尝试释放打开卷中尚未使用的预分配块；忙卷稍后重试。检查分配位图和打洞期间持有该卷写锁，可能短暂增加同卷读写延迟。不会把普通写切换为同步写或 `O_DIRECT`。
- **快照、Pause 和控制请求**：受管设备的 [`flush --light`](../operations/cubestorcli.md#flush) 在正常状态下校验绑定并发送一次 Unix 控制请求。Emergency 下，CLI 额外等待设备 `fsync` 并复查一次。控制线程检查内存状态和本地卷头，不负责落盘。脏数据量大、磁盘慢或并发快照多时，设备 I/O 和虚机冻结时间仍可能延长。`CHECK_WRITE` 的 Unix 套接字连接、读写各有 2 秒超时，不限制内核设备回刷或 `fsync` 的耗时。

### 保护范围与故障处置

设备的缓冲写成功可能只表示内核页缓存已接收数据。设备脏页写回后，数据还可能留在本地镜像的页缓存中。快照前须停止写入并检查轻量刷新的返回值。非 Emergency 下，轻量刷新成功不保证本地落盘，后续回写或 `sync` 仍可能失败；即使 Emergency 下本地落盘成功，也不等于已经发布到共享端。

[`cubestorcli detach`](../operations/cubestorcli.md#detach) 和隐式的[最后一次关卷](data-plane.md#关闭)都不保证本地持久化。若要求宿主机崩溃后仍能恢复数据，应先停止写入，确认 `cubestorcli flush --device PATH` 成功后再卸载或关卷。设备 `FLUSH` 和 `FUA` 仍等待落盘完成。

正常情况下，最后一次关卷不会主动发起本地镜像回写，剩余脏页由内核择时回写。宿主机崩溃时可能丢失数据或恢复数据所需的文件系统元数据。后续回写失败时，卷可能没有 `WRITE_ERROR_SEEN` 标记，`sync` 重新打开文件时也可能无法发现该错误。

水位不预留空间，也不保证在写满之前触发。突发写入可能快于采样，目录配额也可能先耗尽。后端不会仅因水位拒写或等待空间恢复；新写和需要写时复制或更新元数据的覆盖写都可能遇到 `ENOSPC` 或 `EDQUOT`。应监控剩余空间和配额，及时释放空间或扩容。

发生可能导致设备数据不完整的写入或回写错误时，守护进程会尝试把 `WRITE_ERROR_SEEN` 写入本地头。受管设备轻量刷新、从该卷克隆、`sync` 和 `export --format cubestor` 会报错。该标记不改变[本地回收规则](reclaim.md#级别)，不能依靠它保留本地副本。

用 [`info` 和守护进程日志](../operations/cubestorcli.md#info)确认，停止使用可疑快照，从可信数据重新生成。后续写成功、重新挂载和 `check --fix` 都不能恢复丢失的数据或清除已持久化的标记。需要抢救数据时，可在本地层被回收前[导出裸文件](../operations/cubestorcli.md#export)并独立校验。

## 克隆与跟随父卷（`FOLLOW`）

- **被跟随的父卷必须不可变**：`FOLLOW` 的目的是让同机多个克隆直接读父卷数据块以共享内核页缓存，**不是**动态追踪可变父卷。一旦有带 `FOLLOW` 的子卷存在，父卷不应再被写入（允许父卷被删除或回收；父卷消失后子卷自动回退读自身本地副本）。
- **仅在父卷不可变时才开启 `--follow true`**：`cubestorcli clone` / `local clone` 默认 `follow = false`（守护进程侧 `follow` 开关默认 `true`，用于决定是否允许跟随已带 `FOLLOW` 标记的卷）。如果克隆后还要继续往父卷写数据，请保持默认的 `--follow false`（或在守护进程配置 `follow = false` 全局关闭跟随）。
- **仅同机同布局生效**：`FOLLOW` 仅在同一 `local-dir` 下、且父卷与子卷的 `uuid` 匹配、`block_size` / `chunk_blocks` / `chunk_meta_offset` / `chunk_meta_bytes` 一致、父卷段数与虚拟容量不小于子卷时启用；不跨节点。
- **空缺页不跟随**：子卷映射为空缺（`ABSENT`）时走共享基线或读零，不走 `FOLLOW`。

## 卷格式与数据校验

- **几何参数创建后固定**：`block_size`、`chunk_blocks` 及分段元数据布局在 `create` / `import` 时确定，存量卷不可原地修改。
- **只支持在线扩容，不支持缩容**：`resize` 只能追加段增大容量，不支持缩小虚拟容量。
- **`DATA_VERIFY` 创建时决定**：CRC32C 表（`DATA_VERIFY`）只能在 `create` / `import --verify` 时开启或关闭，无法对存量卷在线增删 CRC 区。`--verify-policy` 仅控制运行期校验失败时的动作（`off`/`warn`/`error`/`fence`/`abort`），不改变盘上格式。
- **overlay 双侧布局必须一致**：本地层与共享基线必须拥有一致的块大小、分段几何及 `DATA_VERIFY` 开关（同开或同关）。

## 共享存储与插件契约

- **共享基线按常规文件/对象模型访问**：目录后端与插件只接受常规文件（拒绝符号链接逃逸与非法卷名）。
- **插件需满足 `SharedStore` 锁与持久化语义**：`shared-plugin-so` 与 `shared-plugin-grpc` 必须保证 `sync_data` / `sync_namespace` 的落盘顺序语义，以及控制面所需的独占锁（`lock_volume` / `unlock_volume`）语义。
- **`shared-fs-grpc` 为参考转发实现**：客户端异常断开不会自动回收远端已打开的句柄与锁，需由调用方正常 `close_volume` / `unlock_volume` 或通过进程生命周期托管。
