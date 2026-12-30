# 设计前提与限制

本文件集中说明 Cubestor 当前设计所依赖的前置假设、边界条件与明确不支持的场景。违反这些前提的使用方式不在正确性或安全性保证范围内。

## 运行平台与网络边界

- **仅支持 Linux（`x86_64` / `aarch64`）**：数据面与控制面直接调用 `epoll`、`io_uring`、`eventfd`、`timerfd`、`pipe2`、`fallocate`、`flock` 及内核 NBD / NVMe-oF TCP / `ublk_drv` 接口。使用 `--frontend ublk` 需要 Linux >= 6.6、已加载 `ublk_drv` 模块并具备 `CAP_SYS_ADMIN`。不支持 macOS、BSD 或 Windows。
- **前端监听仅限本机 TCP loopback**：`cubestord` 的 NBD、NVMe/TCP 与 ublk 控制监听地址强制校验 `is_loopback()`（`127.0.0.1` / `::1`）。**前端监听不支持 Unix domain socket，也不支持绑定非 loopback 地址对外暴露**。
- **控制通道仅限本机**：守护进程控制通道（响应 `cubestorcli stats`、`perf` 及在线 local-flags 更新）只接受本机 Unix 路径（`0600` 权限，root 默认 `/run/cubestor/control/<ip>-<port>.ctl`，非 root 回退 `$XDG_RUNTIME_DIR`/`$TMPDIR`）或 loopback TCP，不提供跨机网络访问；其中写类命令（`SET_LOCAL_FLAGS`）仅允许通过 Unix 控制套接字执行。
- **无内置网络认证与 TLS**：数据面默认依赖本机 loopback 隔离；`shared-fs-grpc` 转发服务本身不带认证与 TLS，默认仅允许绑定 loopback 地址（如需在受信任的隔离网络监听非 loopback 地址，必须显式传入 `--allow-non-loopback`）。

## 卷生命周期与并发写

- **单卷单写者**：可写本地卷通过文件锁（`flock`）互斥，同一时刻只允许一个读写导出 / 挂载点写入同一本地卷，不支持多写者并发共享同一本地文件。
- **已发布的本地层冻结为只读**：本地层一旦 `sync` 成功并标记为已发布（`SYNCED`），不再接受设备写入；继续修改必须先 `clone` 出新一层。
- **控制面与数据面职责隔离**：`cubestord` 只服务已经存在的卷，不会在打开时创建或删除卷；离线检查与修复（`cubestorcli check --fix`）要求目标卷当前没有活跃写者。
- **不支持跨卷事务**：刷新（`flush` / `FUA`）与崩溃一致性顺序只针对单卷保证。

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

## 本地存储空间前提

- **本地可用空间是保障性能与稳定性的关键因素**：无论 `overlay` 还是 `local` 后端，数据面写入均落在本地目录（`local-dir` / `dir`），`overlay` 的 `shared-cache` 读缓存也依赖本地空间来降低共享存储访问延迟。部署时应通过容量规划、空间监控以及及时的 `sync` / `reclaim` 保持充足的本地剩余空间。
- **`local-space-reserve` 提供软保护而非硬配额**：`cubestord` 通过后台 `fstatvfs` 探测（正常 1 秒、低空间 200 毫秒，高速突发写提前探测），在剩余空间低于 `local-space-reserve`（默认 `min(100 MiB, 本地文件系统总容量的 5%)`，开启 `reclaim = 2` 时须小于 `reclaim-low`）时暂停 `shared-cache` 回填并将新写弹回前端定时器重试，以保留基础余量并平滑吸收瞬时空间波动。使用时需注意以下边界：
  - 仅感知 `fstatvfs` 返回的文件系统可用块（`f_bavail * f_frsize`），无法感知未体现在 `statvfs` 中的目录配额或外部进程的瞬时占用；
  - 写重试等待受 `local-nospace-retry-timeout` 及宿主机内核块设备 I/O 超时（通常约 30 秒）约束；若空间持续未恢复或在写中途遇到底层真实 `ENOSPC` / `EDQUOT`，写入仍会向上返回错误；
  - 若显式配置 `local-space-reserve` 超出本地文件系统可达容量，或在 `reclaim = 2` 时 `>= reclaim-low`，`cubestord` 会打印 `warn` 日志并自动修正为安全有效值（`reclaim-low / 2` 或按容量计算的默认值），避免阻塞启动或导致级别 2 回收无法触发。
