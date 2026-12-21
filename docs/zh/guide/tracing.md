---
title: 分布式链路追踪
lang: zh-CN
---

# 分布式链路追踪

日志和指标能告诉你某次沙箱操作**慢或失败了**，却很少告诉你**卡在哪一步**。分布式链路追踪为每次操作记录一条 trace，经过的每个组件、每个已插桩的阶段各有一个 span。

创建沙箱、从镜像构建模板、暂停与恢复沙箱都要依次经过多个组件，追踪能展示时间具体花在哪个阶段。

## 被追踪的工作流

沙箱生命周期操作已实现端到端追踪：

| 工作流 | 入口 | trace 展示的内容 |
|---|---|---|
| 创建沙箱（含从快照创建） | `POST /sandboxes` | 入队与调度、节点选择、创建容器，恢复场景下还有快照准备与 VM 恢复 |
| 镜像转模板 | `POST /templates` | 镜像构建、rootfs/ext4、产物发布、分发 |
| 沙箱转模板（commit） | `POST /cube/sandbox/commit` | CubeMaster 上的提交、运行、快照与注册；Cubelet 上的抓取与发布 |
| 创建快照 | `POST /sandboxes/:sandboxID/snapshots` | 准备、抓取、注册 |
| 回滚 | `POST /sandboxes/:sandboxID/rollback` | 准备、恢复、注册 |
| 暂停 / 恢复 | `POST /sandboxes/:sandboxID/pause`、`.../resume` | 准备、抓取或运行时、收尾 |

开启链路追踪后，以下服务会上报 span：

| 服务 | 在 trace 中的角色 |
|---|---|
| `cube-api` | 经 CubeAPI 发起的请求的 HTTP 入口 span |
| `cubemaster` | 编排：调度、派发、异步任务生命周期 |
| `cubetemplatecenter` | 模板镜像构建与产物处理 |
| `cubelet` | 单节点运行时工作流与生命周期锁 |
| `cube-shim` | 单沙箱 VMM 启动、引导或恢复、容器启动 |
| `cube-proxy` | 携带已采样 W3C `traceparent` 的 HTTP 和 gRPC 数据面请求 |

containerd 插桩还会记录 Task、RPC 和传输等 span，归属到对应调用方服务名下。CubeOps 当前不上报 span。

有几点边界值得了解：

- 绕过 CubeAPI 时，trace 会从 CubeMaster 开始；此时入口 span 是 CubeMaster 自己的 HTTP `POST /cube/...` span，未必带有具名的 `cubemaster.*` 业务名称。
- 上下文传播采用 W3C Trace Context。未透传上下文的 SDK 发来的请求仍会在服务端生成完整 trace，只是缺少客户端自身的 span。
- 克隆等由 SDK 组合的多次调用不会合并成同一条 trace。开启 Guest 追踪后，支持的 `cube-agent` RPC 会作为子 span 挂在对应 `cube-shim` span 下。

### 空闲超时

Cubelet 上报空闲候选时以 `cubelet.idle.report` 开启新链路，每次重试独立起链。常规定时检查和策略刷新不产生链路。两个服务均启用追踪时，CubeMaster 通过 HTTP 延续链路并在 `POST /internal/v1/idle/candidates` Server Span 下记录 `cubemaster.idle.evaluate`。在 Tempo 中按沙箱 ID 查询：

```traceql
{ name = "cubemaster.idle.evaluate" && span.cube.sandbox_id = "YOUR_SANDBOX_ID" }
```

评估 Span 记录 `cube.sandbox_id`、`cube.node_id` 和 `cube.idle.outcome`。策略已变更（`policy_changed`）或绑定缺失（`binding_missing`）时会跳过执行。暂缓处理（`deferred`）时可查看 `cube.idle.defer_reason`。

`cubelet.idle.report` 和 `POST /internal/v1/idle/candidates` 两个 Span 在有响应时记录 `http.response.status_code`。暂缓处理和执行失败都会返回 HTTP 503。Cubelet 完整收到 503 时保留 `Unset`，读取响应失败时标记为 `Error`。CubeMaster 对 `sandbox_exited` 等预期重试保留 `Unset`，对依赖异常和执行失败标记为 `Error`。

开始执行时，评估 Span 会记录 `cube.action`。只有尝试执行时才会产生 `cubemaster.idle.kill` 或 `cubemaster.idle.pause`，评估结果为 `completed` 或 `failed`。

## 启用追踪

链路追踪**默认关闭**。随可观测栈一并开启即可，无需额外自备接收端（如需推送到自有追踪平台，见下文「接入外部追踪后端」）。

**one-click** — 在 `install.sh` 同级 `.env` 中添加以下两项，再重新执行 `sudo ./install.sh`（详见 [one-click README · OpenTelemetry tracing](https://github.com/TencentCloud/CubeSandbox/blob/master/deploy/one-click/README.md#opentelemetry-tracing-optional)）：

```dotenv
ONE_CLICK_ENABLE_OBSERVABILITY=1
CUBE_TRACES_ENABLED=1
```

**Kubernetes Helm** — 在 `runtime-values.yaml` 中添加以下配置，再执行 `helm upgrade --install`（详见 [Helm 安装 · 链路追踪配置](./kubernetes/install.md#_8-4-链路追踪配置)）：

```yaml
observability:
  enabled: true
  traces:
    enabled: true
```

开启或关闭后的行为：

- **开箱即用**：未配置外部接收端时自动部署内置 Tempo，同时向 Prometheus 输出服务级 span 指标，并在 Grafana 中预置 `cubesandbox-traces` 看板。
- **单次重启影响**：进程仅在启动时读取追踪配置，因此切换开关会重启一次（Helm 下为滚动更新）CubeAPI、CubeMaster、CubeTemplateCenter、CubeProxy 和 Cubelet。已在运行的沙箱不受影响——存量 `CubeShim` 进程保留旧配置，之后新建的沙箱自动生效。
- **如何关闭**：将开关设为 `CUBE_TRACES_ENABLED=0`（one-click）或 `observability.traces.enabled=false`（Helm）后重新执行安装或升级即可。

端口要求、防火墙建议与完整可观测配置见[沙箱可观测性部署](./observability.md)。

### 采样与容量控制

开启追踪后，默认策略 `parentbased_always_on` 会对所有新根请求全量采样，同时遵循上游父级决策。全量采样下，一次常规沙箱创建约产生 50 个 span（1,000 次创建约 50,000 个 span），生产环境通常建议按比例降采样。

例如对 10% 的新根请求采样（同时保持跨服务整条链路完整）：

- **Helm**：设置 `observability.traces.sampleRatio: "0.1"`（数值需用引号写成字符串；单组件自定义 `env` 优先）。
- **one-click**（或 Helm 单组件 `env`）：

```dotenv
OTEL_TRACES_SAMPLER=parentbased_traceidratio
OTEL_TRACES_SAMPLER_ARG=0.1
```

策略说明：`parentbased_always_on`、`parentbased_always_off`、`parentbased_traceidratio` 遵循上游采样决策；`always_on`、`always_off`、`traceidratio` 独立决策。未知策略名回退为默认值；比例缺失或超出 `[0, 1]` 时按 `1.0` 处理。Go 服务同样遵循 SDK 标准的 `OTEL_BSP_*` 批处理与导出超时配置。

当请求上下文包含有效 Span 时，CubeAPI、CubeMaster、CubeTemplateCenter 和 Cubelet 会在结构化日志中输出 `trace_id` 和 `span_id`。未采样请求也可能带有这些 ID，日志中出现 `trace_id` 不代表后端一定保存了对应 trace。

### 接入外部追踪后端（可选）

使用内置后端时保持追踪接收端地址留空即可，系统会自动部署并使用内置 Tempo。若需转发到团队已有的 OTLP/**gRPC** 追踪平台，可配置以下参数——**在不部署内置后端的拓扑下（如 Helm 设置 `observability.backend.enabled=false`，或 one-click 跳过本地后端仅装采集器）必须显式填写外部地址**：

| 配置项 | one-click | Helm | 说明 |
|---|---|---|---|
| 外部 OTLP/gRPC 接收端 | `CUBE_TRACES_OTLP_ENDPOINT` | `observability.traces.otlpEndpoint` | 留空即使用内置 Tempo；填写后将跳过部署内置 Tempo |
| 外部接收端鉴权 | `CUBE_TRACES_AUTHORIZATION` 或 `CUBE_TRACES_TOKEN`、`CUBE_TRACES_TENANT_ID` | `observability.traces.auth.*` | 可选 `Authorization` 与 `X-Scope-OrgID` 请求头 |
| 外部 Tempo 查询地址 | `CUBE_GRAFANA_TEMPO_URL` | *（在 Grafana 中自行配置）* | one-click 场景下填写后，仍可在内置 Grafana 中预置外部 Tempo 数据源与 `cubesandbox-traces` 看板 |

完整鉴权配置示例见[对接外部监控与日志平台](./observability.md#对接外部监控与日志平台含鉴权)。

### cube-agent Guest 追踪（可选）

沙箱内部的 Guest RPC 追踪默认关闭。如需对之后新建的沙箱采集 `cube-agent` span（沙箱初始化、容器创建与启动），在开启追踪的同时追加：

- **one-click**：`CUBE_TRACES_GUEST_ENABLED=1`
- **Helm**：`observability.traces.guest.enabled: true`

使用前提与限制：

- 需使用包含新版 `cube-agent` 的模板（若旧版 Agent 不支持拉取接口，CubeShim 会自动停止轮询）。
- 采用尽力上报机制：CubeShim 通过现有 ttrpc 连接定期拉取（默认 `15s`，可通过工作节点环境变量 `CUBE_GUEST_TRACE_POLL_INTERVAL_SECS` 调整，范围 `5`–`300` 秒）。Guest 繁忙、暂停/回滚或沙箱销毁时，尚未拉取的 Guest span 可能丢失。

### CubeProxy 与 Rust `envd` 数据面追踪

- **CubeProxy**：通过内置可观测栈开启追踪后会自动接入 Collector，无需额外配置。CubeProxy 会为常规 HTTP(S) 入口以及专用 gRPC 入口（默认 `9090`）上携带已采样 W3C `traceparent` 的请求记录 span 并向沙箱透传子上下文；gRPC span 会从响应尾部或响应头读取最终的 gRPC 状态，对 CubeProxy 生成的错误通过 `cube.grpc.error_source` 区分代理拒绝（`proxy`）和上游传输失败（`upstream_transport`），并使用路由模板作为 span 名称（不记录原始 RPC 路径或消息）。如需保持控制面与 Cubelet 生命周期追踪开启的同时单独关闭 CubeProxy 数据面追踪，可设置 `CUBE_TRACES_PROXY_ENABLED=0`（one-click）或 `observability.traces.proxy.enabled=false`（Helm）。如需绕过 Collector 单独指向外部明文 `http://` OTLP/HTTP JSON 接收端，可设置 `CUBE_PROXY_OTEL_ENDPOINT`（one-click；升级时设为空值 `CUBE_PROXY_OTEL_ENDPOINT=` 可恢复默认）或 `cubeProxy.tracing.endpoint`（Helm，需填写完整集群域名）。可选调优项：`CUBE_PROXY_OTEL_SERVICE_NAME`、`CUBE_PROXY_OTEL_FLUSH_INTERVAL_MS`、`CUBE_PROXY_OTEL_TIMEOUT_MS`（Helm 对应 `cubeProxy.tracing.{serviceName,flushIntervalMs,timeoutMs}`）。
- **自动恢复**：已采样的 CubeProxy 请求触发唤醒时，CubeMaster 在代理 span 下记录 `POST /internal/v1/idle/wake`，包含 `cube.sandbox_id` 和 `http.response.status_code`。只有进入恢复流程才会出现 `cubemaster.sandbox.resume.*` 阶段。并发请求发现沙箱已运行时，可以返回 200 而不产生恢复阶段。在 Tempo 中按沙箱 ID 搜索并展开唤醒 span 即可查看。沿用 CubeProxy 和 CubeMaster 现有追踪端点。没有已采样的代理 span 时，唤醒不会新建链路。
- **Rust `envd`**：不受控制面追踪开关控制。如需启用，请在沙箱内 `envd` 启动环境中设置 `CUBE_ENVD_OTEL_ENDPOINT` 为沙箱可达的 OTLP/HTTP protobuf 地址（如 `http://<receiver>:4318/v1/traces`）。请求携带已采样 `traceparent`（例如由 CubeProxy 透传）时，会生成对应的 `envd` server span。

### 高级：不经 Collector 直接导出

如果你已有自建的 OTLP/gRPC 收集链路，希望某些组件直接上报而不经过内置 Collector，可在 one-click `.env` 或对应组件的 Helm `env` 数组中设置 `OTEL_EXPORTER_OTLP_ENDPOINT`（或优先级更高的 `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`），格式为 `http://<receiver-host>:<OTLP-gRPC-port>`。

- 安装器与 Helm Chart 不会覆盖用户显式设置的直连地址。
- 直连模式下如需 Guest 追踪，请在工作节点同一环境中自行设置 `CUBE_GUEST_TRACE=1`。
- 各组件会以各自的服务名上报（`cube-api`、`cubemaster`、`cubetemplatecenter`、`cubelet`、`cube-shim`、`cube-proxy`），请**不要**设置全局共享的 `OTEL_SERVICE_NAME`。
- 直连导出的 span 不经过 Collector，不会进入内置 `cubesandbox-traces` 看板，请直接在你的追踪后端或 Grafana **Explore** 中查询。

## 查询与解读耗时

### 使用内置 Grafana 看板（`cubesandbox-traces`）

使用内置 Tempo（或 one-click 配置了 `CUBE_GRAFANA_TEMPO_URL`）开启追踪后，打开 Grafana（`:3001`）进入 **CubeSandbox Traces**（`cubesandbox-traces`）看板即可开箱使用：

- **服务概览**：基于 Prometheus span 指标展示各服务的请求速率、错误率与服务端 span P95 耗时。
- **链路检索**：浏览最近 trace，或在 `sandbox_id` 搜索框输入沙箱 ID 筛选，点击任意 Trace ID 即可在 Grafana **Explore** 中展开完整瀑布图。
- **三信号联动**：同时开启日志（Loki）和指标（Prometheus）时，可在 Grafana **Explore** 中通过 `trace_id` 在链路、日志与指标间一键跳转。

### 按业务 ID 检索

也可以直接在 Grafana **Explore**（Tempo 数据源）或外部追踪后端中按 API 返回的业务 ID 搜索。它们都不是 trace ID，且字段名与 span 属性名不一定相同：

| 你手上的标识 | span 属性 |
|---|---|
| 创建沙箱响应中的 `clientID`（仅限创建场景的请求 ID） | `cube.request_id` |
| 沙箱 ID | `cube.sandbox_id` |
| 模板 ID | `cube.template_id` |
| 快照 ID | `cube.snapshot_id` |
| 异步任务 ID（`jobID` / `job_id`） | `cube.job_id` |

只有创建响应的 `clientID` 对应 `cube.request_id`（详情或列表响应里的 `clientID` 可能是宿主机 ID，不要混用）。HTTP 请求头 `x-request-id` 对应 CubeAPI 入口 span 上的 `cube.http_request_id`。

只要整条 trace 中任意一个 span 命中条件，就会返回完整链路。TraceQL 查询示例：

```traceql
{ span.cube.request_id = "<creation-client-id>" }
```

```traceql
{ span.cube.sandbox_id = "<sandbox-id>" }
```

```traceql
{ span.cube.job_id = "<job-id>" }
```

同一个沙箱 ID 在保留期内可能对应多次操作，建议把时间范围缩窄到目标操作附近。若请求在生成沙箱或快照 ID 前就失败了，可优先用 `cube.request_id` 检索。

### 解读 Span 耗时

拿到 trace 瀑布图后，按以下规则解读耗时：

- 父 span 的耗时通常**包含**其嵌套子 span，不要把子 span 耗时再叠加到父 span 上；只有时间上重叠的兄弟 span 才代表并行执行，脱离请求生命周期的异步子 span 可能超出父 span。
- 子 span 耗时之和不一定等于父 span 耗时，阶段间的空隙可能来自排队等待或未单独插桩的工作。
- 异步模板任务的执行时间超过提交它的 API span，最终是否成功请以任务状态为准，不要只看 span。
- 业务失败仍可能返回 HTTP 200，请一并检查 span 状态与业务属性（`cube.ret_code`）。

追踪回答的是**「卡在哪一步」**，而不是**「为什么」**。定位到慢或失败的组件与阶段后，结合该组件的日志即可查明原因——参见[沙箱日志](./sandbox-logs.md)与[服务管理与日志](./service-management.md)。

### 自备 Grafana 时手动导入看板（可选）

如果你使用的是自有 Grafana + 外部 Tempo 数据源（未启用内置 `cubesandbox-traces` 看板），可按需下载并导入 [docs/grafana/cubesandbox-sandbox-trace.json](https://github.com/TencentCloud/CubeSandbox/blob/master/docs/grafana/cubesandbox-sandbox-trace.json)，按 Sandbox ID 或 Trace ID 查看瀑布图。
