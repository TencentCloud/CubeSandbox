# Cubestor 共享后端插件

默认部署用 JuiceFS 把共享层挂载成本地 POSIX 目录（`cubestor.conf` 的 `shared-dir`）。共享层不是文件系统时，可以通过 C ABI `.so` 插件或 gRPC 转发接入。

::: warning
Cubestor 共享后端插件目前处于 Preview 预览阶段，插件接口在后续版本中仍可能调整。积极开发中，敬请期待。
:::

TODO 文档

## 三种共享后端

`cubestor.conf` 的 `[backend]` 段中，以下三种配置**三选一（互斥）**：

| 方式 | 配置键 | 适用场景 |
|---|---|---|
| 内置目录（默认） | `shared-dir` | JuiceFS、NFS 等 POSIX 目录；热路径直接 `pread`/`pwrite` |
| C ABI `.so` 插件 | `shared-plugin` + `shared-plugin-config` | 共享层不是文件系统，希望零跨进程开销直连 |
| gRPC 转发 | `shared-grpc = HOST:PORT` | 适配逻辑运行在独立进程中，与 `cubestord` 隔离 |

镜像格式解析、稀疏位图、`sync` 发布流程以及 `reclaim` 淘汰策略始终由宿主机上的 Cubestor 负责，插件只需按字节范围实现底层数据读写与卷控制。

## `.so` 插件接口

- **数据面符号（必选）**：导出 `cubestor_shared_plugin_v1`（ABI 1，契约见 `Cubestor/plugins/include/cubestor_shared_plugin.h`），实现 `init`/`shutdown`、`capabilities`、`open_volume`/`close_volume`、`read_at`/`write_at`/`len`/`sync_data` 以及基于时间戳条件提交的 `commit_header`。
- **控制面符号（可选）**：导出 `cubestor_shared_plugin_control_v1`（ABI 1），实现 `create_volume`、`remove_volume`、`set_len`、`lock_exclusive`/`unlock`、`punch_hole`、`sync_directory`。实现后，`cubestorcli` 的 `create`/`clone`/`sync`/`delete`/`info`/`check`/`reclaim` 等命令都会自动走该 `.so` 插件。

参考实现：

- C ABI 插件：`Cubestor/plugins/shared-fs-so`
- gRPC 服务：`Cubestor/plugins/shared-fs-grpc`

## 配置示例

### `.so` 插件

```ini
[backend]
type = overlay
local-dir = /data/cubelet/storage/cubestor/local
shared-plugin = /usr/lib/cubestor/libcubestor_shared_fs_so.so
shared-plugin-config = <透传给插件 init() 的配置文本或路径>
follow = true

# 若插件未在 capabilities 中声明 CAP_FALLBACK，需显式关闭逃生写
shared-fallback-low = 0
shared-fallback-high = 0
```

### gRPC 后端

```ini
[backend]
type = overlay
local-dir = /data/cubelet/storage/cubestor/local
shared-grpc = 127.0.0.1:9101
follow = true
```

## 注意事项

1. **ABI 兼容**：共享插件的接口与参考实现仍在积极开发中。
2. **逃生写开关**：插件未声明 `CAP_FALLBACK` 时，必须把 `shared-fallback-low` 与 `shared-fallback-high` 显式设为 `0`。
3. **与 one-click 集成**：`cubestor-mount.sh` 启动时会挂载 JuiceFS 并覆写 `cubestor.conf` 为 `shared-dir` 模式。使用自定义后端时需自行维护 `cubestor.conf` 与 `cubestord` 启动方式。
4. **元数据目录**：Cubelet 的模板/快照元数据目录仍需在各节点间共享可见，这部分不由插件负责。
