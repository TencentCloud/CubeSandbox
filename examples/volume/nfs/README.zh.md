# NFS 卷插件

[English](README.md)

`nfs` 二进制 Volume 插件让不同 Worker 上的沙箱共享一个 NFS 目录（NFSv3 或 NFSv4 的 4.0/4.1/4.2）。Cubelet 按需挂载卷，通过 virtiofs 将目录提供给沙箱。同一 Worker、同一 Cubelet namespace 内的沙箱共享底层挂载，最后一个沙箱解除绑定后才卸载。

## 构建与配置

在本目录中为目标 Linux 架构构建二进制：

```bash
go build -o cube-volume-nfs ./cmd/cube-volume-nfs
```

将二进制安装到 CubeMaster 和所有可能承载该卷的 Cubelet。一键部署和 Kubernetes 发布包尚未包含此插件，需要单独构建、安装。每个 Cubelet 都需要 Linux NFS 客户端工具、挂载文件系统的权限，以及到 NFS 服务器的网络连接（NFSv3 另需 `mountd` 可达，NFSv4 只需服务器的 2049 端口）。

在 CubeMaster 的 `conf.yaml` 中注册插件：

```yaml
volume_plugins:
  - name: nfs
    type: binary
    binary_path: /opt/cube-plugins/cube-volume-nfs
```

CubeMaster 使用列表中的第一个卷插件作为默认驱动。除非所有默认调用都能提供明确的、预先准备好的 NFS 卷名，否则应将现有默认驱动保留在首位。本文示例通过 `driver="nfs"` 显式选择插件。

在 Cubelet 的 `config.toml` 中注册插件：

```toml
[[plugins."io.cubelet.internal.v1.storage".volume_plugins]]
  name = "nfs"
  type = "binary"
  binary_path = "/opt/cube-plugins/cube-volume-nfs"
```

在每个 CubeMaster 上挂载同一个 NFS export，并将 `CUBE_NFS_CONTROL_ROOT` 设置为该挂载的绝对路径，例如 `/mnt/nfs-volumes`。CubeMaster 需要在预建卷目录内创建绑定文件和硬链接的权限。

在 Cubelet 进程环境中设置 `CUBE_NFS_EXPORT`，例如 `nfs.example:/exports/volumes`。插件按需挂载 `<export>/<volume-id>`，验证 CubeMaster 保存的绑定，只向沙箱暴露其 `data` 子目录。export 必须允许 Worker 以读写方式挂载这些子目录。同一环境中设置 `CUBE_NFS_VERSION` 为 `3`（默认）、`4`、`4.0`、`4.1` 或 `4.2` 以固定协议版本；NFSv4 对服务器配置和 `CUBE_NFS_EXPORT` 语义的影响见 [NFS 协议版本](#nfs-协议版本)。Cubelet 进程的 `PATH` 中应包含 `mount.nfs` 和 `umount`。部署和 SDK 配置参见 [Volume 插件指南](../../../docs/zh/guide/volume-plugin.md)。

### NFS 协议版本

`CUBE_NFS_VERSION` 为每次挂载固定协议版本：`3`（默认，保持既有部署行为不变）、`4`（等价 `4.0`）、`4.0`、`4.1` 或 `4.2`。插件不让 `mount.nfs` 自动协商版本：固定版本才能让挂载校验保持严格——插件明确知道 `/proc/self/mountinfo` 中应当出现的文件系统类型和选项集合——也避免 Worker 上 `/etc/nfsmount.conf` 的默认值在集群不知情时改变协议。整个集群应统一使用一个版本：v3 的 export 路径与 v4 的伪根路径是两套拼写，混用版本的集群无法可靠共享卷目录。CubeMaster 上的 `CUBE_NFS_CONTROL_ROOT` 应从同一导出树、以同一版本挂载。

NFSv4 下，`CUBE_NFS_EXPORT` 按服务器伪根（pseudoroot）的相对路径解释：`nfs.example:/` 表示卷目录直接位于伪根之下，`nfs.example:/volumes` 表示位于伪根的 `volumes` 子树下。服务器应将整个卷目录树作为单个 NFSv4 导出并设置 `fsid=0`（嵌套导出需加 `crossmnt`）；中间目录不在伪根树内时，按卷子目录挂载会失败。

NFSv4 只要求 Worker 能访问服务器的 2049 端口，NFSv3 所需的 `mountd` 和 portmapper 端点不再需要。NFSv4 文件锁内建于协议，Worker 不需要为 v4 挂载运行 `rpc.statd`（v3 挂载因插件不传 `nolock`，仍依赖 `lockd`/`rpc.statd`）。NFSv4.0 及之后的挂载在 `/proc/self/mountinfo` 中注册为 `nfs4` 文件系统类型，插件对 v4 严格期望该类型，遗留的 v3 挂载不会被静默复用为 v4 卷。

NFSv4 的文件归属通过字符串 principal 经各 Worker 的 `rpc.idmapd` 解析：idmapd 配置错误会表现为挂载内文件归属为 `nobody`，并破坏非特权沙箱的访问；注册卷之前应先在每个 Worker 上验证 uid 解析正常。NFSv4 服务器重启后，客户端 I/O 会在服务器宽限期内阻塞（挂载本身仍有效），请据此安排恢复时间。

### RPC 模式

同一个二进制也支持 rpc 插件协议：`cube-volume-nfs serve` 启动长驻 gRPC daemon，基于共享的驱动核心同时实现 `VolumeControllerService`（Create/Destroy，CubeMaster 调用）与 `VolumePluginService`（Attach/Detach，Cubelet 调用），因此两种入口的语义完全一致——认领、版本固定、挂载校验、附件元数据记录。同一驱动名二选一注册即可；也可以用不同的名字把 binary 和 rpc 两种入口并存注册。

daemon 监听 `CUBE_NFS_LISTEN`（完整的 `unix://` 或 `tcp://` 地址，或 `host:port`）或 `CUBE_NFS_SOCKET`（纯 socket 路径），默认 `/run/cube-volume-nfs.sock`；该值必须与两端配置的 `socket_path` 一致。`CUBE_NFS_CONTROL_ROOT`（控制面 daemon）与 `CUBE_NFS_EXPORT` / `CUBE_NFS_VERSION`（计算节点 daemon）从 daemon 的环境变量读取，并在其生命周期内固定；变更后需重启服务。

```yaml
volume_plugins:
  - name: nfs
    type: rpc
    socket_path: /run/cube-volume-nfs.sock
```

```toml
[[plugins."io.cubelet.internal.v1.storage".volume_plugins]]
  name = "nfs"
  type = "rpc"
  socket_path = "/run/cube-volume-nfs.sock"
```

框架按需懒连接 socket，但不托管 daemon 进程；请用 systemd 单元或 DaemonSet 以失败重启方式运行。调用方错误以 gRPC `codes.InvalidArgument` 保留公开安全消息，上下文取消保留原状态，其余失败一律返回脱敏的通用内部错误、完整细节写入 daemon 的 stderr 日志——与 binary 入口的隐私纪律一致。超时由调用方约束；20 秒 Hook 预算仍为 binary 入口专属。

目前框架侧仍有一处分类差异：CubeMaster 的 rpc 驱动尚未把 `codes.InvalidArgument` 转换为其参数错误类型，在该映射落地之前，本入口的调用方错误在 CubeAPI 层表现为通用 500（`130593`），而不是 binary 入口经 `error_kind: invalid_argument` 得到的 400（`130400`）。插件侧的映射已就绪，补齐该缺口属于 CubeMaster rpc 驱动的改动。

> **挂载命名空间注意**：rpc daemon 在自身的挂载命名空间里执行内核 NFS 挂载，而 Cubelet 始终运行在独立的挂载命名空间中（宿主共享树的 slave）。因此 daemon 必须运行在宿主挂载命名空间——其挂载经单向传播进入 Cubelet 的 rslave 命名空间——或直接加入 Cubelet 的命名空间（见 [Volume 插件指南](../../../docs/zh/guide/volume-plugin.md) 对 rpc 插件的说明）。该传播要求宿主 `/` 为 shared 挂载（systemd 发行版默认如此），daemon 的服务单元若被赋予私有挂载命名空间（如设置 `PrivateMounts=yes`）即失效；容器化 Cubelet 部署同样需要 daemon 与 Cubelet 共享命名空间或显式传播。binary 入口由 Cubelet 直接 fork 进其自身命名空间，不受此约束。

一个同时覆盖控制面与计算节点的 systemd 单元（纯控制面节点只需 `CUBE_NFS_CONTROL_ROOT`；纯计算节点只需 `CUBE_NFS_EXPORT` 和 `CUBE_NFS_VERSION`）：

```ini
[Unit]
Description=CubeSandbox NFS volume plugin (rpc)
After=network-online.target

[Service]
Type=simple
ExecStart=/opt/cube-plugins/cube-volume-nfs serve
Environment=CUBE_NFS_CONTROL_ROOT=/mnt/nfs-volumes
Environment=CUBE_NFS_EXPORT=nfs.example:/exports/volumes
Environment=CUBE_NFS_VERSION=4.1
Restart=on-failure
RestartSec=5

[Install]
WantedBy=multi-user.target
```

## 注册与挂载

必须显式指定卷名，并与预建目录名一致。卷名由 1 到 128 个 ASCII 字母、数字、下划线或连字符组成。省略名称时 CubeMaster 会生成 UUID，但对应目录尚未预建，注册将失败。注册前请在 NFS 服务器上创建 `data` 目录，并设置所需文件系统权限。以下示例使用 `/exports/volumes/session-1/data`，注册名为 `session-1`。

此插件假定一个 export 内的调用者属于同一信任域。首次成功的 Create 会认领尚未绑定的目录；绑定能阻止后续注册复用目录，但不验证首次调用者是否有权认领。插件不实施租户所有权校验，共享 export 中的卷应由可信操作人员注册。若调用者互不信任，必须在 Volume API 之前由外部授权层限制目录注册和挂载权限。

```python
from cubesandbox import Sandbox, Volume, VolumeMount

volume = Volume.create("session-1", driver="nfs")

with Sandbox.create(volume_mounts={"/workspace": volume}) as writer:
    writer.files.write("/workspace/example.txt", "shared data")
    with Sandbox.create(
        volume_mounts={"/workspace": VolumeMount(volume, read_only=True)},
    ) as reader:
        print(reader.files.read("/workspace/example.txt"))
```

底层挂载使用 `rw,nosuid,nodev`，协议版本由 `CUBE_NFS_VERSION` 固定。复用挂载前，插件会检查其来源和访问模式。Cubelet 通过 bind mount 和 virtiofs 为每个沙箱实施只读限制。实际写权限取决于 NFS export、UID/GID 映射、目录权限、ACL 和 `root_squash`。外部应用也可使用同一 NFS 目录。父目录应由平台管理，并限制沙箱工作负载直接访问 export 的网络权限。

使用测试卷验证跨 Worker 读写、只读沙箱写入被拒绝，以及沙箱退出后数据仍然存在。

目录未预建、卷 ID 无效、目录已被认领等调用错误返回 `error_kind: "invalid_argument"`，经 CubeMaster 映射为 HTTP 400。控制根目录配置错误或文件系统 I/O 失败仍属于内部错误。公开的 Hook 错误不包含服务器路径或挂载工具输出；诊断详情写入 stderr。二进制驱动可能在进程成功退出后丢弃 stderr，排障时可能需要显式捕获。

插件采用前台 hard NFS 挂载。[nfs(5)](https://man7.org/linux/man-pages/man5/nfs.5.html) 说明，`retry=0` 对前台和后台挂载都表示首次失败后停止重试；它不限制单次尝试的耗时，也不限制后续文件系统 I/O。每个 Hook 使用 20 秒上下文，超时后取消外部命令。这不是所有文件系统操作的严格时限：服务器故障时，应用 I/O、宿主机路径检查或处于不可中断内核 I/O 的辅助进程仍可能等待服务器恢复。Attach 失败后的清理另用 3 秒上下文。请据此安排服务器可用性和故障恢复。

## 注销并保留数据

所有沙箱解除绑定后，调用 `Volume.destroy(volume.volume_id)` 注销卷。NFS 目录及其绑定会保留；只要原目录仍在，重新注册同一个 ID 就会被拒绝。

需要复用 ID 时，存储管理员应将旧目录退役，并重新准备 `<volume-id>/data`。迁移保留数据时应将绑定与整个旧目录一起移动。

### 恢复失败的注册

Create 可能先发布绑定，CubeMaster 随后才提交数据库记录。如果数据库更新失败，回滚会调用 Destroy；该操作有意保留数据和绑定，因此再次注册会提示目录已被认领。

恢复前，停止该 ID 的并发注册请求，并确认 CubeMaster 中没有对应卷记录，所有 Worker 上也没有挂载引用。存储管理员随后可将包含绑定的旧目录退役，准备新的 `<volume-id>/data`，迁移所需数据，再以相同的显式名称注册。不要删除使用中卷的绑定。

## 验证

在本目录运行 `go test ./...`，覆盖绑定、挂载元数据、引用计数、卸载和错误分类。测试使用临时目录及注入的挂载操作，不会挂载真实 NFS 服务器。

共享的 `tests/e2e/sdk_compat/cases/volume` CRUD 用例会随机生成卷名，不能仅设置 `SDK_E2E_VOLUME_DRIVER=nfs` 就原样运行。应先预建独立的 `<volume-id>/data`，再参考上述 SDK 示例，在测试 fixture 中使用该显式 ID。验证一个沙箱写入、另一 Worker 上的沙箱读取、`VolumeMount(..., read_only=True)` 拒绝写入，以及两者解除绑定后的数据保留。最后注销测试卷，保留或退役包含绑定的目录；再次测试注册前需准备新的目录。
