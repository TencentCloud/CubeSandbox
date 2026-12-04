# 持久化卷（Persistent Volumes）

> 英文版见 [`volume.md`](./volume.md)。本文为中文版，内容对齐英文版。

`Volume` 是管理 CubeSandbox **持久化卷**的类级别工具类——卷是与 e2b 兼容的存储，
底层由卷插件（COS、NFS…）支撑。创建卷后通过
`Sandbox.create(volume_mounts={...})`（e2b 兼容的 mapping 形式）挂载进沙箱，其数据可跨沙箱重启保留，也可在多个
沙箱之间共享。

```python
from cubesandbox import Sandbox, Volume, VolumeMount
```

卷管理方法均为**类方法**——无需手动实例化即可调用。对齐 e2b：`create` 与
`connect` 返回一个 **`Volume` 实例**（携带 `volume_id` / `name` / `token`），而
`Volume.list()` / `Volume.get_info(volume_id)` 返回纯数据 `VolumeInfo`，`destroy` 返回 `bool`。
在实例上调用的 `list(path)` / `get_info(path)` 则读取卷内文件（见[读取卷内容](#读取卷内容)）。

---

## 配置

卷管理类调用以及 `vol.read_file` / `vol.list(path)` 只走管控面（`CUBE_API_URL`）。
而通过挂载该卷的沙箱进行**文件读写**走数据面，因此在 CubeProxy 节点之外运行时还需要配置
`CUBE_PROXY_NODE_IP`。

| 环境变量 | 是否必填 | 默认值 | 使用方 |
|---|:---:|---|---|
| `CUBE_API_URL` | ✅ | `http://127.0.0.1:3000` | 所有 `Volume.*` 调用 |
| `CUBE_PROXY_NODE_IP` | 远程时必填 | — | 对已挂载卷的 `sb.files.*` 读写 |
| `CUBE_TEMPLATE_ID` | 挂载时必填 | — | `Sandbox.create(...)` |

也可以给每个方法显式传入 `config=` 参数指定 `Config`。

---

## API 参考

| 方法 | HTTP | 入参 | 返回 |
|---|---|---|---|
| `Volume.create(name=None, *, driver=None, config=None)` | `POST /volumes` | 见下方参数表 | `Volume` |
| `Volume.create_with_private_data(name=None, *, private_data, driver=None, config=None)` | `POST /v2/volumes` | 不透明字符串输入；Cube/SDK ≥ 0.8.0 | `Volume` |
| `Volume.connect(volume_id, *, config=None)` | `GET /volumes/{id}` | `volume_id`：卷标识 | `Volume` |
| `Volume.list(*, config=None)` | `GET /volumes` | — | `list[VolumeInfo]`（**`token` 恒为空**） |
| `Volume.get_info(volume_id, *, config=None)` | `GET /volumes/{id}` | `volume_id`：卷标识 | `VolumeInfo`（**含 `token`**） |
| `Volume.destroy(volume_id, *, config=None)` | `DELETE /volumes/{id}` | `volume_id`：卷标识 | `bool`（成功 `True`，404 时 `False`） |

**`Volume.create` 参数**

| 参数 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `name` | `str \| None` | 否 | 卷名称。须满足 `^[a-zA-Z0-9_-]+$`，≤128 字符。省略时服务端分配 UUID。 |
| `driver` | `str \| None` | 否 | 卷插件名称（如 `"cos"`）。传 `None` 或 `""` 时不发送该字段，后端使用默认插件。 |
| `config` | `Config \| None` | 否 | SDK 配置对象，覆盖环境变量。 |

### 插件输入

通过 `Volume.create_with_private_data("my-data", driver="my-storage", private_data='{"cred_ref":"account-7"}')`
调用独立的新创建入口。要求 CubeAPI、所有处理卷操作的 CubeMaster 与 Cubelet 均为 0.8.0
或更高版本，所选插件支持该协议，且 Python SDK ≥ 0.8.0；原 `Volume.create` 的定义和路径保持不变。
`private_data` 必须是有效 UTF-8，最多 1024 字节，不含 NUL，且字符范围不超出 BMP。
只传凭据引用，不传明文密钥。空字符串会显式转发；CubeAPI 不支持 `/v2/volumes` 时直接报错，
不会回退旧路径并丢弃输入。校验只检查一次 JSON 解码后的字符串；ASCII 字面量 `\uD83D\uDE00`
仍按原样处理，不会再解析。返回的 `Volume` 继续使用已有查询、删除和挂载 API。

升级顺序：先检查或升级 Controller/Node 插件，确保 Create 接收输入 A、Attach/Destroy
使用返回状态 B；再升级**所有处理卷操作的 CubeMaster**；最后部署新 CubeAPI 并开始调用新方法。
新 API 连接旧 Master 时，可能返回 201 但 A 已被静默丢弃，旧 Master 删除时也不会传 B。
SDK 不会自动检测这种混合版本部署。回退版本时，依赖 A/B 的既有卷仍须由兼容的 Master 处理。
详情见[插件升级说明](../../../docs/zh/guide/volume-plugin.md)。

### 返回值详解

`create` / `connect` 返回可用的 `Volume` 实例，`list` / `get_info` 返回 `VolumeInfo`
数据，`destroy` 返回 `bool`。各方法返回的字段填充情况如下：

| 方法 | 返回类型 | `.volume_id` | `.name` | `.token` |
|---|---|:---:|:---:|:---:|
| `create` | `Volume` | ✅ 有值 | ✅ 有值 | ✅ 卷内容 token（服务端未配置签名密钥时为空串） |
| `connect` | `Volume` | ✅ 有值 | ✅ 有值 | ✅ 卷内容 token（服务端未配置签名密钥时为空串） |
| `list` | `list[VolumeInfo]` | ✅ 每项有值 | ✅ 每项有值 | ⚠️ **恒为空串**（列表不返回 token） |
| `get_info` | `VolumeInfo` | ✅ 有值 | ✅ 有值 | ✅ 卷内容 token（服务端未配置签名密钥时为空串） |
| `destroy` | `bool` | — | — | — |

### `create`

对齐 e2b —— `Volume.create(name)` 不带 driver：

- **`create(name)`** —— e2b 兼容。请求体仅为 `{"name": ...}`；后端使用
  **第一个已配置**的卷插件。
- **`create(name, driver="cos")`** —— CubeSandbox 扩展。传入非空 `driver` 即绑定指定插件。
  仅在需要在多个插件中显式选择时才用。

> 省略 `name` 时，服务端生成一个 UUID，并将其同时用作卷名与卷 ID。

### `VolumeInfo`

| 属性 | 类型 | 说明 |
|---|---|---|
| `.volume_id` | `str` | 稳定标识（等于 `name` 或自动生成的 UUID）。由返回体的 `volumeID`/`volume_id` 映射而来。 |
| `.name` | `str` | 显示名称。 |
| `.token` | `str` | 卷内容 token，有效期一小时。`create` / `get_info` 时填充；**`list` 时恒为空串**；CubeMaster 未配置 `CUBE_TEMPLATE_CALLBACK_TOKEN` 时也为空串。 |

### 挂载与按沙箱访问模式

传入一个 mount 路径到卷的映射（e2b 兼容）：

```python
Sandbox.create(volume_mounts={"/workspace": vol})
Sandbox.create(volume_mounts={"/workspace": "vol-xxx"})
```

每个值可以是 `Volume`、`VolumeInfo` 或 `volume_id` 字符串，且必须能解析为已存在的卷。原有 e2b 风格写法继续保持读写挂载。

若只想把某次沙箱挂载设为只读，用 `VolumeMount` 包装对应值：

```python
from cubesandbox import Sandbox, VolumeMount

Sandbox.create(
    volume_mounts={
        "/dataset": VolumeMount(vol, read_only=True),
        "/workspace": workspace_vol,
    }
)
```

`read_only` 仅表示该挂载点以只读方式挂载。只会禁止当前沙箱经由该挂载点写入或修改文件，不会生成不可变快照。同一个 Volume 可以同时在不同沙箱中以不同权限挂载，例如在沙箱 A 中读写，在沙箱 B 中只读。

---

### 读取卷内容

与 e2b 兼容，只读：无需启动沙箱即可读取卷中的文件。这些调用使用 `vol.token`，
因此请通过 `Volume.create` 或 `Volume.connect` 获取实例（token 有效期一小时，
过期后重新 `connect` 即可）。

| 方法 | HTTP | 返回 |
|---|---|---|
| `vol.read_file(path, format="text"\|"bytes"\|"stream")` | `GET /volumecontent/{id}/file` | `str` / `bytes` / `Iterator[bytes]` |
| `vol.list(path, depth=None)` | `GET /volumecontent/{id}/dir` | `list[VolumeEntryStat]`（`depth` 取 1-3，省略时服务端按 1 处理；最多 10000 条） |
| `vol.get_info(path)` | `GET /volumecontent/{id}/path` | `VolumeEntryStat` |
| `vol.exists(path)` | `GET /volumecontent/{id}/path` | `bool` |
| `vol.write_file` / `make_dir` / `update_metadata` / `remove` | — | 抛出 `NotImplementedError`（对应 HTTP 接口返回 501） |

在类上调用的 `Volume.list()` / `Volume.get_info(volume_id)` 仍用于管理卷。路径相对于卷根目录
（允许以 `/` 开头），拒绝 `..`。`mode` / `uid` / `gid` 和时间在有 s3fs 元数据时取元数据，否则为 s3fs 的默认值
（文件 `0640`、目录 `0750`，属主 root）。卷根目录取 s3 插件写在 `volumes/<id>/` 目录标记上的
元数据（插件写入 s3fs 目录标记之后为 `0755`）。节点上的 s3fs 为 1.90（`ubuntu:22.04` 的 Cubelet
镜像）时，挂载根目录不使用这些元数据，沙箱内显示为 `0777`。`list` 结果中的子目录总是使用默认值
（`0750`、root、mtime 为 `1970-01-01`）；需要目录的 s3fs 元数据时请对该目录调用 `get_info`。
符号链接按普通文件返回。
列出的条目超过 10000 条时返回 HTTP 400，请缩小路径或降低 `depth`。除 `request_timeout` 外，
不支持按次传入其他连接参数。

支持范围：`s3` 驱动的默认布局（`volumes/<volume_id>/`，未传 `private_data`）且使用静态密钥。
其他驱动和 `CREDENTIALS=instance_role` 返回 HTTP 501。CubeMaster 从 s3 插件自己的
`volume-s3.conf` 读取存储配置（优先 `$CUBE_S3_CONFIG`，否则取插件二进制同目录），并用
`CUBE_TEMPLATE_CALLBACK_TOKEN` 签发 token；one-click 和 Helm chart 都会提供这两项。

授权模型：卷没有归属者，内容接口只校验 token 有效且卷仍存在。任何能调用
`Volume.get_info(volume_id)` 或 `Volume.connect(volume_id)` 的调用方都能拿到读取该卷文件的
token；持有 `CUBE_TEMPLATE_CALLBACK_TOKEN` 的组件（包括 CubeTemplateCenter）也能为任意卷签发
token。因此应认为卷内容对任何有控制面访问权限的一方可读；在卷支持归属者之前，
按租户隔离的数据请放在各自独立的部署中。

```python
vol = Volume.connect("my-data")
print(vol.read_file("/note.txt"))
for entry in vol.list("/"):
    print(entry.path, entry.type, entry.size)
```

## 示例

### 1. 创建

```python
from cubesandbox import Volume

vol = Volume.create("my-data")     # 指定名称
print(vol.volume_id, vol.name, vol.token)

vol = Volume.create()              # 省略 name，服务端生成 UUID
print(vol.volume_id)               # 自动生成的 UUID
```

### 2. 挂载进沙箱

```python
from cubesandbox import Sandbox, Volume

vol = Volume.create("my-data", driver="cos")

with Sandbox.create(
    volume_mounts={"/workspace": vol},
) as sb:
    sb.files.write("/workspace/note.txt", "已持久化！")
    print(sb.files.read("/workspace/note.txt"))   # "已持久化！"
```

### 3. 查询与销毁

```python
for v in Volume.list():            # 注意：此处 v.token 为 ""
    print(v.volume_id, v.name)

one = Volume.get_info(vol.volume_id)  # one.token 已填充
vol = Volume.connect(vol.volume_id)   # -> 返回可用的 Volume 实例
Volume.destroy(vol.volume_id)         # 删除前须先 kill 所有挂载它的沙箱（见注意事项）
```

### 4. 跨沙箱数据共享

多个沙箱可同时挂载同一个卷，数据对所有挂载者实时可见。

```python
from cubesandbox import Sandbox, Volume

vol = Volume.create("shared", driver="cos")
mount = {"/workspace": vol}

# 沙箱 A 写入数据。
a = Sandbox.create(volume_mounts=mount)
a.files.write("/workspace/probe.txt", "hello from A")

# 沙箱 B 挂载同一卷，立即可读。
with Sandbox.create(volume_mounts=mount) as b:
    print(b.files.read("/workspace/probe.txt"))   # "hello from A"

# ⚠️ 删除卷前，必须 kill 所有挂载它的沙箱。
a.kill()
b.kill()  # 上下文管理器退出时已自动 kill，此处仅为说明
Volume.destroy(vol.volume_id)
```

---

## 错误与状态码

`Volume` 的每个方法都会把非 2xx 响应经过同一套映射：

| HTTP 状态码 | 抛出的异常 | 含义 |
|---|---|---|
| 2xx | —（正常返回） | 成功 |
| 401 / 403 | `AuthenticationException`（即 `AuthenticationError`） | 未认证 / 无权限 |
| 404 | `VolumeNotFoundError` | 卷不存在（`get_info` / `connect` / `destroy`） |
| 404（内容调用） | `VolumePathNotFoundException` | 文件或目录不存在；卷不存在时该异常同时也是 `VolumeNotFoundError`。与 e2b 一致，它不是 `VolumeException`。`exists()` 在此情况下返回 `False` |
| 其余非 2xx（400 / 405 / 409 / 500 …） | `ApiError` | 参数非法、重名冲突、后端错误 |
| 内容调用的其余非 2xx（400 / 501 / 502 / 503 …） | `VolumeException`（`ApiError` 的子类） | 路径或 depth 非法、卷类型不支持、存储错误 |

客户端预校验会在**任何网络请求之前**就抛异常：

| 条件 | 异常 |
|---|---|
| `name` 不满足 `^[a-zA-Z0-9_-]+$` 或超过 128 字符 | `ValueError` |
| 挂载 dict 缺少 `name` / `path` | `ValueError` |

所有 API 异常都派生自 `CubeSandboxError`，并暴露 `.status_code`：

```python
from cubesandbox import Volume, VolumeNotFoundError, ApiError

try:
    Volume.get_info("does-not-exist")
except VolumeNotFoundError:
    ...                       # 404
except ApiError as e:
    print(e.status_code)      # 500
```

---

## 注意事项

- **删除卷前必须 kill 所有挂载方。** 一个卷可以被多个沙箱同时挂载。`Volume.destroy()` 不会
  自动 detach——若仍有运行中的沙箱持有该卷，删除操作可能失败或导致后端挂载泄漏。务必先对所有
  挂载它的沙箱执行 `sb.kill()`，再调用 `Volume.destroy(volume_id)`。
- **`list` 不返回 token。** token 仅在 `create` 和 `get_info` 时暴露；需要 token 时请调用
  `Volume.get_info(volume_id)`。
- **`name` 可选。** 省略时服务端分配一个 UUID，该 UUID 同时用作 `volume_id` 和 `name`。
- **只读是单次挂载属性。** 在创建沙箱时使用 `VolumeMount(volume, read_only=True)`；创建 `Volume` 本身的接口不变。
