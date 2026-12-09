# 持久化卷（Persistent Volumes）

> 英文版见 [`volume.md`](./volume.md)。本文为中文版，内容对齐英文版。

`Volume` 是管理 CubeSandbox **持久化卷**的类级别工具类——卷是与 e2b 兼容的存储，
底层由卷插件（COS、NFS…）支撑。创建卷后通过
`Sandbox.create(volume_mounts={...})`（e2b 兼容的 mapping 形式）挂载进沙箱，其数据可跨沙箱重启保留，也可在多个
沙箱之间共享。

```python
from cubesandbox import Sandbox, Volume, VolumeMount
```

`Volume` 的方法均为**类方法**——无需手动实例化即可调用。对齐 e2b：`create` 与
`connect` 返回一个 **`Volume` 实例**（携带 `volume_id` / `name` / `token`），而
`list` / `get_info` 返回纯数据 `VolumeInfo`，`destroy` 返回 `bool`。

---

## 配置

卷管理类调用只走管控面（`CUBE_API_URL`）。而对已挂载卷的**文件读写**走数据面，
因此在 CubeProxy 节点之外运行时还需要配置 `CUBE_PROXY_NODE_IP`。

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
| `create` | `Volume` | ✅ 有值 | ✅ 有值 | ✅ 插件签发时有值，否则为空串 |
| `connect` | `Volume` | ✅ 有值 | ✅ 有值 | ✅ 插件签发时有值，否则为空串 |
| `list` | `list[VolumeInfo]` | ✅ 每项有值 | ✅ 每项有值 | ⚠️ **恒为空串**（列表不返回 token） |
| `get_info` | `VolumeInfo` | ✅ 有值 | ✅ 有值 | ✅ 插件签发时有值，否则为空串 |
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
| `.token` | `str` | 插件签发的 token。`create` / `get_info` 时填充；**`list` 时恒为空串**。 |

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

### 4. 不启动沙箱直接读取卷内容

```python
vol = Volume.connect("my-data")
print(vol.read_file("/note.txt"))                  # str；也可传 "bytes" 或 "stream"
for entry in vol.list("/", depth=2):               # depth 取 1-3
    print(entry.path, entry.type, entry.size, entry.defaulted)
info = vol.get_info("/note.txt")
vol.exists("/missing")                             # False
```

实例方法与 e2b 的 `Volume` 一致：`read_file(path, format)`、`list(path, depth)`、
`get_info(path)`、`exists(path)`。类方法 `Volume.list()` 和
`Volume.get_info(volume_id)` 含义不变。本版本只读：`write_file`、`make_dir`、
`update_metadata` 和 `remove` 抛出 `NotImplementedError`。

> **升级注意：** 在实例上调用 `vol.list(path)` 和 `vol.get_info(path)` 现在读取的是卷内容，
> 与 e2b 一致。原先在实例上调用 `vol.list()` 或 `vol.get_info(volume_id)` 管理卷的代码，
> 请改为在类上调用 `Volume.list()` / `Volume.get_info(volume_id)`。
>
> 只有 CubeSandbox SDK（Python、Go 和 Node.js）能读取卷内容：官方 e2b SDK 调用的是 `/volumecontent`，Cube 不提供该接口。

每次调用先向 CubeAPI 申请对象存储的预签名 URL（`POST /volumes/{id}/content-url`，
走常规 API 鉴权），再由 SDK 直接请求对象存储。文件内容不经过 CubeAPI 和
CubeMaster，因此：

- SDK 所在主机必须能访问插件签名所用的存储地址（`volume-s3.conf` 中的
  `CONTENT_ENDPOINT`，未设置时为 `ENDPOINT`）。访问不到时调用直接失败，不会改走 Cube 转发。
- 只有插件实现了 presign 钩子（binary 或 rpc）的驱动可用：目前是 `s3` binary 插件，包括使用
  自有 bucket 和 `cred_ref` 的卷。builtin 驱动和未实现 `Presign` 的 rpc 插件返回 HTTP 501；
  没有实现该钩子的 binary 插件返回 HTTP 500，并带上插件自己的错误信息（例如 `unknown op: presign`）。需要读取其他存储时，
  请在其前面部署 S3 兼容网关。
- 每个 URL 有效 15 分钟，只对应一个 key 或一个列举前缀。存储只在请求开始时校验有效期，
  长时间下载不会被中断。`stream` 读取连续 60 秒收不到数据会失败；显式传入
  `request_timeout` 时以它为准。

**元数据。** 对象存储没有 mode、属主和访问时间。s3fs 会把它们以 `x-amz-meta-*`
保存在经沙箱挂载写入的 key 上；`get_info` 会返回这些值，列举结果则一个都没有。
`VolumeEntryStat.defaulted` 列出所有填的是默认值而不是存储值的字段：

| 字段 | 默认值 | 何时为默认值 |
|---|---|---|
| `mode` | 文件 `0o640`，目录 `0o750` | `list` 中总是；`get_info` 中 key 没有 `x-amz-meta-mode` 时 |
| `uid`、`gid` | `0` | 同 `mode` |
| `atime`、`ctime` | 等于 `mtime` | 同 `mode` |
| `mtime` | Unix 纪元 | 仅当目录只以 key 前缀形式存在、没有目录对象时 |

`size` 和 `type` 总是真实值；其余情况下 `mtime` 取对象的 `x-amz-meta-mtime` 或最后修改时间。

**错误。**

| 情况 | 异常 |
|---|---|
| 卷不存在 | `VolumePathNotFoundException`，同时也是 `VolumeNotFoundError` |
| 路径不存在 | `VolumePathNotFoundException` |
| 路径或 `depth` 非法、对文件调用 `list`、超过 10000 个 key 或 20 页列举结果 | `VolumeException`（`status_code` 400） |
| 驱动不支持预签名 | `VolumeException`（builtin 驱动和未实现 `Presign` 的 rpc 插件为 `status_code` 501，未实现该钩子的 binary 插件为 500） |
| 触发限流或 CubeMaster 的并发签名上限 | `VolumeException`（`status_code` 429） |
| API key 被拒绝，或存储拒绝该 URL（过期、时钟偏差） | `AuthenticationException` |
| 存储不可达或其他存储错误 | `VolumeException` |

**鉴权与多租户边界。** Cube Volume 目前还没有内置的 owner（归属者）概念：

- **未开启鉴权或单共享密钥（`CUBE_API_KEY`）：** 能调用本部署卷 API 的人可以读取任意卷的内容，
  与把卷挂进沙箱的权限相同。
- **回调鉴权（`AUTH_CALLBACK_URL`）：** 在请求到达 CubeMaster 签名之前，CubeAPI 会把调用方凭证
  （`Authorization: Bearer` 或 `X-API-Key`）、`X-Request-Method: POST` 以及
  `X-Request-Path: /volumes/{volumeID}/content-url` 转发给你的鉴权回调服务；且 CubeAPI 会拒绝带百分号编码的
  `volumeID`（返回 HTTP 400），保证回调看到的路径与 CubeMaster 实际签名的 `volumeID` 完全一致。
  因此，回调服务可以对 `POST /volumes/{id}/content-url`（以及 `GET`/`DELETE /volumes/{id}`）
  实施**按调用方 × 卷 ID** 的访问控制（详见[鉴权配置](../../../docs/zh/guide/authentication.md#按资源-id-鉴权以-volume-为例)）。

基于回调做鉴权时需要注意以下边界：

- **URL 权限范围与有效期：** 预签名 URL 仅授予该卷内单个对象 key 或单个列举前缀的只读权限
  （`GET`/`HEAD`，并非整个桶的权限），有效期 15 分钟（响应带 `Cache-Control: no-store`）。
  但 URL 一旦签出，过期前无法通过回调提前吊销。
- **仅到卷级别：** CubeAPI 只转发请求头，不转发 JSON 请求体（`op`、`path`），
  因此回调无法做到卷内子路径级别的鉴权。
- **使用 `POST` 方法：** 虽然直读内容是只读操作，但该接口方法为 `POST`。若回调对只读凭证仅放行
  `GET`/`HEAD`，需要显式为授权卷放行 `POST /volumes/{volumeID}/content-url`；
  开启读写分离限流时该接口计入 `RATE_LIMIT_WRITE_PER_SEC`。
- **共享集群中的其他接口：** 由于回调不检查请求体也无法按租户过滤响应，回调无法看到
  `POST /sandboxes` / `POST /v2/sandboxes` 请求体里的 `volumeMounts`，看不到
  `POST /volumes` / `POST /v2/volumes` 里的 `name` / `private_data`，也无法按租户过滤 `GET /volumes`。
  如需在同一部署内实现端到端的多租户卷隔离，这些管理接口应由业务侧网关/控制面代理校验归属
  （或禁止终端凭证直接调用），否则仍建议按租户分部署隔离。
- **网络隔离：** CubeMaster（`POST /cube/volume/{id}/content-url`）本身无鉴权，必须仅对 CubeAPI 内网可达。

### 5. 跨沙箱数据共享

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
| 401 / 403 | `AuthenticationError` | 未认证 / 无权限 |
| 404 | `VolumeNotFoundError` | 卷不存在（`get_info` / `connect` / `destroy`） |
| 其余非 2xx（400 / 405 / 409 / 500 …） | `ApiError` | 参数非法、重名冲突、后端错误 |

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
