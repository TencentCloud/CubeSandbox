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

---

## 内部服务间鉴权

内部鉴权用于阻止外部用户和沙箱内的工作负载直接访问控制面及节点服务。管理员部署的组件和节点之间相互信任。2 个共享 Bearer Token（`Authorization: Bearer <token>`）用于将控制面与计算节点链路隔离；它们不标识单个节点，也不提供计算节点之间的互相隔离，且内部链路在私网内仍为明文 HTTP/gRPC。

| 环境变量 | 作用域 / 角色 | 调用方 | 校验方 |
| --- | --- | --- | --- |
| `CUBE_NODE_TOKEN` | 计算面链路（Cubelet TCP gRPC `:9999`、OpsAgent 配额下发 `:8890`、节点上报、节点详情查询、全局出网策略拉取及 CA 下载） | CubeMaster、CubeOps、Cubelet、OpsAgent、通过 TCP 连接的 `cubecli`、集成测试、One-Click quickcheck 和 CubeEgress 初始化脚本 | Cubelet TCP gRPC 服务端（本地 Unix Socket `/data/cubelet/cubelet.sock` 仍免 Token）；OpsAgent HTTP 服务端；CubeOps（`/internal/v1/node-agent/*`、`/internal/v1/ops-agent/*`、仓库上报、`GET /internal/v1/nodes/{node_id}` 返回与控制面相同的节点详情、`GET /internal/v1/cluster/network/global-egress-policy`）；CubeMaster（`/internal/v1/sandbox-status:batch`、`/internal/v1/sandbox-ownership/batch`、`/internal/v1/idle/policies`、`/internal/v1/idle/candidates`）；CubeMaster 和 CubeTemplateCenter 的 `GET` / `HEAD /cube/ca/:filename`（证书和私钥） |
| `CUBE_CONTROL_PLANE_TOKEN` | 控制面管理接口 | CubeAPI、CubeProxy、CubeOps、CubeMaster、`cube-node-operator`、`cubemastercli`、`cubeopscli`、Helm 测试和手动升级脚本 | CubeOps 的节点、机型和集群配额管理；CubeTemplateCenter 的模板管理接口；CubeMaster 的常规 `/cube/*`、`/notify/*` 接口、`/internal/query`、`/internal/ws`、`/internal/v1/idle/wake`、`/internal/v1/nodes/:node_id/sandboxes/destroy` 和 `/internal/v1/nodes/:node_id/evacuate` |

**不使用以上 2 个 Token 的接口**：健康检查和监控指标（`/health`、`/notify/health`、`/metrics`）、独立签名下载（`/cube/template/artifact/download?token=...`、`/internal/warehouse/object`）以及模板回调（`/internal/template/jobs/:job_id/status`，单独校验 `CUBE_TEMPLATE_CALLBACK_TOKEN`）。

### 安全模型与默认 `warn` 模式说明

内部鉴权模式通过 `CUBE_INTERNAL_AUTH_MODE` 控制：

- **`warn`（本版本默认）**：校验请求中的 Bearer Token，当 Token 未配置、缺失或无效时记录 `internalauth: [...]` 告警日志，但**放行请求**。
- **`enforce`（生产推荐）**：服务端未配置 Token 时返回 HTTP `503` / gRPC `Unavailable`，请求缺少 Token、Token 错误或角色不匹配时返回 HTTP `401` / gRPC `Unauthenticated`。

::: warning `warn` 模式的安全风险与最佳实践
将 `warn` 设为本版本默认值，**仅是为了确保从 `v0.9.0` 升级时不中断业务**（旧版节点、旧 Pod、手动二进制升级或存量运维脚本尚未携带 Bearer Token）。

在 `CUBE_INTERNAL_AUTH_MODE=warn` 下，**内网未鉴权调用只打告警、不拦截**，此时内部鉴权尚未形成真正的安全边界，存在横向移动风险。

**安全建议：**
1. **全新生产部署**：安装时即显式启用 `CUBE_INTERNAL_AUTH_MODE=enforce`（Helm 中设置 `internalAuth.mode: "enforce"`）。
2. **从 `v0.9.0` 升级**：仅在滚动升级窗口期保留默认 `warn` 模式；待所有控制面服务、计算节点及运维脚本升级完成，且确认日志中不再出现 `internalauth:` 告警后，尽快切到 `enforce`。
3. **纵深防御**：始终将 CubeMaster（`:8089`）、CubeTemplateCenter（`:8090`）、CubeOps（`:3010`）、OpsAgent（`:8890`）与 Cubelet（`:9999`）隔离在私有 VPC / 集群内网，并保持 Cubelet `[debug]` pprof 监听在 `127.0.0.1:9966`。
4. **最小权限**：切勿把 `CUBE_CONTROL_PLANE_TOKEN` 同步到计算节点；计算节点只需 `CUBE_NODE_TOKEN`。
:::

### Helm 配置

请统一通过 `internalAuth` 配置内部鉴权。Helm Chart 会自动注入 `CUBE_INTERNAL_AUTH_MODE` 和各组件所需的角色 Token。为避免配置冲突，Helm 会拒绝在 `global.env` 或各组件的 `env`、`extraEnv` 中重复设置这些环境变量。

不同 release 会各自生成随机 Token。同时启用 `externalControlPlane.enabled=true` 和 `internalAuth.mode=enforce` 时，必须从以下两种方式中选择一种，并确保值与控制面一致：

- **推荐**：将 `internalAuth.existingSecret` 指向当前 release 命名空间中的 Secret。Helm 不检查其内容，请确认包含 `cube-node-token`、`cube-control-plane-token`。`cube-control-plane-token` 供 Operator、CLI 和 Helm 测试使用，不注入 Cubelet 和 OpsAgent 容器。
- **显式配置**：在 `internalAuth` 下填全 `nodeToken`、`controlPlaneToken`。

两种模式均禁止混用以上来源，也不接受只含逗号或空白字符的非空配置。`warn` 模式下仍可自动生成缺失值，探测成功不代表两端 Token 一致。

### 从 `v0.9.0` 升级

由于 `v0.9.0` 组件不会发送 Bearer Token，存量集群建议按两阶段平滑升级：

1. **阶段一：保持默认 `warn` 模式完成全量升级**
   - **One-Click 单机（All-in-One）**：直接重新执行新版 `install.sh`，脚本会自动生成 2 个 Token 写入 `.one-click.env` 并更新 systemd unit（含 `cube-sandbox-ops-agent.service`）。
   - **One-Click 控制面 / 计算面分离**：先升级控制节点，再将控制节点 `.one-click.env` 中的 `CUBE_NODE_TOKEN`（**不要**复制 `CUBE_CONTROL_PLANE_TOKEN`）同步到各计算节点，最后逐批升级计算节点。
   - **One-Click 手动替换二进制（`deploy-manual.sh`）**：补丁包不更新 CubeAPI、CubeProxy、OpsAgent、运行脚本和 systemd unit。仅补写 Token 无法让旧客户端支持鉴权。请使用匹配的 CubeProxy 镜像并通过 `install.sh` 完整升级后再切换到 `enforce`。
   - **Kubernetes（Helm）**：保持默认 `internalAuth.mode: "warn"` 完成控制面与各批计算节点滚动升级。GitOps 推荐提前创建 Secret 并配置 `internalAuth.existingSecret`。离线渲染无法使用 Helm `lookup`，每次渲染都会为未指定的 Token 生成新的随机值。
   - **Terraform（`deploy/one-click/terraform/tencentcloud/`）**：当前 Terraform 模板尚未自动注入这 2 个 Token，请待注入 TKE Deployment、计算节点与跳板机 CLI 后再开启 `enforce`。
   - **CLI 与自研运维脚本**：按上表中的调用角色配置对应 Token。开启强制校验前，先升级 One-Click 计算节点的 CA 下载脚本。单机本地生成 CA 和 Kubernetes 挂载 Secret 的方式不变。
2. **阶段二：确认无告警后切换至 `enforce`**
   - 每个校验器每分钟最多记录一次 `internalauth:` 告警。切换前让所有调用方实际发起请求，检查 CubeMaster、CubeTemplateCenter、CubeOps、OpsAgent、Cubelet 日志，观察时间需超过一分钟并覆盖至少一个完整上报周期。
   - 切换为 `enforce`：Helm 更新 `internalAuth.mode: "enforce"`（仅更新 ConfigMap，约 30~120 秒自动热加载，**不重建任何 Pod**）；One-Click 原子更新 `.internal-auth/mode`（约 30 秒内热加载、无需重启服务）并同步写入 `.one-click.env`。

### 分阶段轮转 Token（热更新）

客户端发送英文逗号分隔列表中的第一个非空值，服务端接受所有非空值。

- **全组件免重启热加载**：所有服务（`CubeMaster`、`CubeTemplateCenter`、`CubeOps`、`CubeAPI`、`CubeProxy`、`Cubelet`、`OpsAgent`、`cube-node-operator` 及 CLI）均通过 `*_FILE` 按 30 秒缓存读取挂载卷（K8s）或 `.internal-auth/*`（One-Click）。切换 `mode` 或轮转任一 Token **均无需重建 Pod 或重启服务**。
- 由于文件同步/轮询存在异步窗口（K8s kubelet 约 30~120 秒，One-Click 约 30 秒），每步完成后需等待全节点生效再进入下一步：

1. 配置 `TOKEN=<旧>,<新>`，等待所有服务端热加载完成，同时接受 `<旧>` 与 `<新>`（客户端仍发送 `<旧>`）。
2. 配置 `TOKEN=<新>,<旧>`，等待所有客户端切换发送 `<新>`（同步窗口内仍兼容 `<旧>`）。
3. 配置 `TOKEN=<新>` 吊销 `<旧>`。
