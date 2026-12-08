# 鉴权配置

Cube API Server 默认不启用鉴权，所有请求直接放通。如需鉴权，启动时指定一个回调地址即可。启用后，每个入站请求的凭证 header 都会被转发到你的回调服务——Cube API Server 仅负责转发，鉴权决策由回调方完成。

## 启用鉴权

通过 `--auth-callback-url` 启动参数或对应的环境变量指定回调地址：

```bash
# 启动参数
./cube-api --auth-callback-url https://your-auth-service/verify

# 或环境变量
export AUTH_CALLBACK_URL=https://your-auth-service/verify
./cube-api
```

未设置 `AUTH_CALLBACK_URL` 和 `CUBE_API_KEY` 时（默认），所有请求无需凭证即可通过。

如果只需要轻量级的单密钥校验而不需要外部回调服务，也可以只设置 `CUBE_API_KEY`——Cube API Server 会在本地将提取到的凭证（`Authorization: Bearer` 或 `X-API-Key`）与该密钥比对。两者同时设置时，回调模式（`AUTH_CALLBACK_URL`）优先。单密钥模式无法区分不同调用方，也不能做按资源归属的细粒度隔离。

## 工作原理

请求到达时，Cube API Server 按以下流程处理：

1. 从请求 header 中提取凭证（`Authorization: Bearer` 优先于 `X-API-Key`）。
2. 向回调地址发送 `POST` 请求，透传凭证 header、原始请求路径**以及 HTTP 方法**。
3. 回调返回 **HTTP 200** → 放行请求。
4. 其他状态码 → 返回客户端 **HTTP 401 Unauthorized**。

```
客户端 ──→ Cube API Server
                │
                ├─ 提取凭证（Bearer / API Key）
                ├─ 记录方法（GET / POST / DELETE / PATCH …）
                │
                └─ POST → 你的鉴权服务
                                │
                       200 ─────┤──→ 放行请求
                    非 200 ─────┘──→ 401 Unauthorized
```

## SDK 侧配置

E2B SDK 会将 `E2B_API_KEY` 的值以 `Authorization: Bearer <key>` 的形式附加到每个请求中：

```bash
export E2B_API_KEY=your-actual-api-key
```

如果不使用 E2B SDK，也可以直接发送 `X-API-Key`：

```
X-API-Key: your-actual-api-key
```

两种格式均支持。两者同时存在时，`Authorization: Bearer` 优先。

## 回调请求格式

Cube API Server 向回调地址发送的 `POST` 请求包含以下 header：

| Header | 值 |
|--------|---|
| `Authorization` | `Bearer <token>` — 客户端使用 Bearer 鉴权时透传 |
| `X-API-Key` | `<key>` — 客户端使用 API Key 鉴权时透传 |
| `X-Request-Path` | 原始请求路径，如 `/templates/my-tmpl` |
| `X-Request-Method` | 原始请求的 HTTP 方法，如 `GET`、`DELETE` |

两个凭证 header 互斥，回调方收到哪个取决于客户端发送的是哪种格式。

::: warning 必须同时校验路径**和**方法
同一路径上挂载了多个 HTTP 方法——例如 `/templates/:id` 同时处理 `GET`（读取）、`POST`（重建）、`DELETE`（删除）和 `PATCH`（更新）。如果回调仅按路径白名单授权，则读权限可能被放大为删除或覆写操作：持有只读凭证的调用方发送 `DELETE` 请求时，路径匹配不会拦截它。

请在回调中**同时校验** `X-Request-Path` 和 `X-Request-Method`。
:::

### 回调示例（Python/FastAPI）

```python
from fastapi import FastAPI, Request
from fastapi.responses import Response

app = FastAPI()

# 读操作方法集合
READ_METHODS = {"GET", "HEAD"}

# 只读凭证与完全访问凭证分开管理。
# 必须同时校验路径和方法——同一路径（如 /templates/:id）
# 既有 GET（读取），也有 DELETE、POST（重建）、PATCH（更新）。
READONLY_KEYS = {"readonly-key-1"}
FULL_ACCESS_KEYS = {"secret-key-1", "secret-key-2"}

@app.post("/verify")
async def verify(request: Request):
    path = request.headers.get("X-Request-Path", "")
    method = request.headers.get("X-Request-Method", "").upper()

    # 提取凭证（Bearer 优先）
    key = None
    auth = request.headers.get("Authorization", "")
    if auth.startswith("Bearer "):
        key = auth.removeprefix("Bearer ").strip()
    else:
        key = request.headers.get("X-API-Key", "")

    if not key:
        return Response(status_code=401)

    if key in FULL_ACCESS_KEYS:
        return {}                           # 200 → 放行所有操作

    if key in READONLY_KEYS:
        if method in READ_METHODS:
            return {}                       # 200 → 允许读操作
        return Response(status_code=403)   # 拒绝写/删操作

    return Response(status_code=401)
```

## 按资源 ID 鉴权（以 Volume 为例）

由于 Cube API Server 会同时转发调用方凭证与 `X-Request-Path`，即使 Cube 的 Volume 等资源目前尚未内置 owner（归属者）字段，回调服务仍可基于外部归属表实现**调用方 × 资源 ID** 的访问控制。

对于单卷接口，`X-Request-Path` 中会明确包含目标 `volumeID`：

| 接口 | `X-Request-Method` | `X-Request-Path` | 说明 |
|---|---|---|---|
| 直读卷内容（签发预签名 URL） | `POST` | `/volumes/{volumeID}/content-url` | 业务上是只读操作，但 HTTP 方法为 `POST` |
| 查询单个卷 | `GET` | `/volumes/{volumeID}` | 返回卷信息与插件 `token` |
| 删除单个卷 | `DELETE` | `/volumes/{volumeID}` | 破坏性操作 |

Cube API Server 会直接拒绝带百分号编码的 `volumeID` 路径段（例如 `/volumes/%76ol-1/content-url` 返回 `400 Bad Request`），确保回调看到的原始 `X-Request-Path` 与转发给 CubeMaster 的 `volumeID` 完全一致。

```python
import re
from fastapi import FastAPI, Request
from fastapi.responses import Response

VOLUME_CONTENT_RE = re.compile(r"^/volumes/([a-zA-Z0-9_-]+)/content-url$")
ALLOWED_VOLUMES = {
    "tenant-a-key": {"vol-a1", "vol-a2"},
    "tenant-b-key": {"vol-b1"},
}

# 在 /verify 回调中提取 key、path、method 之后：
m = VOLUME_CONTENT_RE.fullmatch(path)
if method == "POST" and m:
    volume_id = m.group(1)
    if volume_id in ALLOWED_VOLUMES.get(key, set()):
        return {}                      # 200 → 允许签发该卷的预签名 URL
    return Response(status_code=403)   # 拒绝访问其他租户的卷
```

::: warning 回调鉴权的边界（仅透传 Header，不透传请求体）
Cube API Server 只向回调转发 Header（`Authorization` / `X-API-Key`、`X-Request-Path`、`X-Request-Method`），**不会转发请求体，也不能按租户过滤响应列表**：

- **`POST /volumes/{volumeID}/content-url`：** 回调可以看到 `volumeID`，但看不到 JSON 请求体中的 `op` 和 `path`，因此只能做到**卷级**鉴权，不能限制卷内子路径。签出的预签名 URL 仅覆盖单个对象 key 或单个列举前缀、有效期 15 分钟，但签出后在过期前无法由回调提前吊销。另外，若只读凭证策略只放行 `GET`/`HEAD`，需显式为授权卷放行 `POST /volumes/{volumeID}/content-url`。
- **`POST /sandboxes` 与 `POST /v2/sandboxes`：** `volumeMounts` 位于 JSON 请求体中，回调**看不到**本次创建沙箱要挂载哪个卷。
- **`POST /volumes` 与 `POST /v2/volumes`：** `name` 和 `private_data`（如 `bucket`、`cred_ref`）位于请求体中，回调不可见。
- **`GET /volumes`：** 返回集群内所有卷；回调只能整体放行或拒绝，无法按租户过滤结果。

如需在共享部署内实现完整的多租户隔离，应由业务侧网关/控制面代理并校验 `POST /sandboxes`、`POST /volumes`、`POST /v2/volumes` 与 `GET /volumes`（或禁止终端用户凭证直接调用这些接口），同时保持 CubeMaster 仅对 CubeAPI 内网可达。
:::

## 错误响应

| 场景 | HTTP 状态码 |
|------|------------|
| 请求未携带凭证 | `401 Unauthorized` |
| 回调返回非 200 | `401 Unauthorized` |
| 回调地址不可达 | `500 Internal Server Error` |
