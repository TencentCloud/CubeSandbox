---
title: 分布式链路追踪
lang: zh-CN
---

# 分布式链路追踪

日志和指标能告诉你某次沙箱操作**慢或失败了**，却很少告诉你**卡在哪一步**。分布式链路追踪为每次操作记录一条 trace，经过的每个组件、每个已插桩的阶段各有一个 span。

创建沙箱、从镜像构建模板、暂停与恢复沙箱都要依次经过多个组件，追踪能展示时间花在这些阶段的哪些地方。

## 被追踪的工作流

沙箱生命周期操作已实现端到端追踪：

| 工作流 | 入口 | trace 展示的内容 |
|---|---|---|
| 创建沙箱（含从快照创建） | `POST /sandboxes` | 入队与调度、节点选择、创建容器，恢复场景下还有快照准备与 VM 恢复 |
| 镜像转模板 | `POST /templates` | 镜像构建、rootfs/ext4、产物发布、分发 |
| 沙箱转模板（commit） | `POST /cube/sandbox/commit` | 横跨 CubeMaster 与 Cubelet 的大致阶段：Master 上的提交、运行、快照与注册，Cubelet 上的抓取与发布 |
| 创建快照 | `POST /sandboxes/:sandboxID/snapshots` | 准备、抓取、注册 |
| 回滚 | `POST /sandboxes/:sandboxID/rollback` | 准备、恢复、注册 |
| 暂停 / 恢复 | `POST /sandboxes/:sandboxID/pause`、`.../resume` | 准备、抓取或运行时、收尾 |

以下服务会在各自追踪功能启用时上报 Span：

| 服务 | 在 trace 中的角色 |
|---|---|
| `cube-api` | 经 CubeAPI 发起的请求的 HTTP 入口 span |
| `cubemaster` | 编排：调度、派发、异步任务生命周期 |
| `cubetemplatecenter` | 模板镜像构建与产物处理 |
| `cubelet` | 单节点运行时工作流与生命周期锁 |
| `cube-shim` | 单沙箱 VMM 启动、引导或恢复、容器启动 |
| `cube-proxy` | 携带已采样上下文的 HTTP 数据面请求 |

containerd 插桩还会记录 Task、RPC 和传输等 span，并使用调用方服务的身份上报。

有几点边界值得了解：

- 绕过 CubeAPI 时，trace 可以从 CubeMaster 开始；此时入口 span 是 CubeMaster 自己的 HTTP `POST /cube/...` span，未必带有具名的 `cubemaster.*` 业务名称。
- 传播协议是 W3C Trace Context。未传播上下文的 SDK 发来的控制面 API 请求仍会在服务端被追踪——你拿到的是服务端 trace，只是缺少客户端自身的 span。
- 克隆等由 SDK 组合的多种操作不会合并成同一条 trace。启用 Guest 追踪后，支持的 Guest RPC 会在相应的 `cube-shim` span 下显示。

## 启用追踪

追踪默认关闭。和指标、日志一样，作为内置可观测栈的一部分开启：

| 开关 | one-click | Helm | 默认 |
|---|---|---|---|
| 可观测 | `ONE_CLICK_ENABLE_OBSERVABILITY` | `observability.enabled` | 关闭 |
| 链路追踪 | `CUBE_TRACES_ENABLED` | `observability.traces.enabled` | 关闭 |
| Guest span | `CUBE_TRACES_GUEST_ENABLED` | `observability.traces.guest.enabled` | 关闭 |
| 根采样比例 | `OTEL_TRACES_SAMPLER` + `OTEL_TRACES_SAMPLER_ARG` | `observability.traces.sampleRatio` | 为空：`parentbased_always_on` |
| 外部接收端 | `CUBE_TRACES_OTLP_ENDPOINT` | `observability.traces.otlpEndpoint` | 为空：内置 Tempo（使用外部 metrics/logs 后端时必填） |
| 外部接收端鉴权 | `CUBE_TRACES_AUTHORIZATION` / `CUBE_TRACES_TOKEN` / `CUBE_TRACES_TENANT_ID` | `observability.traces.auth.*` | 为空：无鉴权 |

安装器会让各组件导出到本机 OTel Collector：one-click 下 CubeAPI、CubeMaster、CubeTemplateCenter、Cubelet、CubeShim 走 `127.0.0.1:4317`（OTLP/gRPC），CubeProxy 走 `127.0.0.1:4318/v1/traces`（OTLP/HTTP）；Helm 下控制面组件与 CubeProxy 导出到 `component-otelcol` Service（`:4317` gRPC / `:4318/v1/traces` HTTP），Cubelet 与 CubeShim 导出到节点 IP 上的 `node-otelcol`。Collector 补充 `cubesandbox.cluster.id`、`host.name` 资源属性，导出到 Tempo 或外部 OTLP/gRPC 接收端，并把 span 指标写入 Prometheus，供 Grafana 的 `cubesandbox-traces` 看板使用。进程只在启动时读取导出地址，因此开关追踪会重启一次 CubeAPI、CubeMaster、CubeTemplateCenter、CubeProxy 和 Cubelet。安装步骤见[可观测部署](./observability.md)。

### 不经 Collector 直接导出

组件仍可通过设置 `OTEL_EXPORTER_OTLP_ENDPOINT`（或优先级更高的 `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`）为 `http://<receiver-host>:<OTLP-gRPC-port>`，直接导出到 OTLP/**gRPC** 接收端。这样设置的地址不会被上述开关覆盖；直接导出的 span 不会进入内置看板，可在 Grafana **Explore**（选择外部 Tempo 数据源）或对应后端的查询界面中，使用下文[查询与解读耗时](#查询与解读耗时)里的 TraceQL 示例检索并查看瀑布图。

启用追踪后，默认策略 `parentbased_always_on` 会采集所有新根请求，并遵循父级的采样或不采样决定。若只需采集约 10% 的新根请求，在 Helm 中可直接设置 `observability.traces.sampleRatio="0.1"`（自动向各组件注入下方变量，单组件自定义优先），或在 one-click 的 `.env` / 单组件 `env` 中配置：

```dotenv
OTEL_TRACES_SAMPLER=parentbased_traceidratio
OTEL_TRACES_SAMPLER_ARG=0.1
```

`parentbased_always_on`、`parentbased_always_off` 和 `parentbased_traceidratio` 遵循上游采样决定；`always_on`、`always_off` 和 `traceidratio` 则独立决定是否采样。未知策略回退到默认策略。比例缺失或无效（不是 `[0, 1]` 内的有限数）时，按 `1.0` 处理，不改变所选策略。策略名请用小写，Helm 中的数值请写成字符串，例如 `"0.1"`。

请据此规划采集容量：全量采样时，试点中的一次沙箱创建产生了 52 个 Span，1,000 次类似创建约产生 52,000 个 Span。Go 服务沿用 SDK 的 `OTEL_BSP_*` 批处理配置和 OTLP 导出超时配置。

当上下文中有有效的 Span 标识时，CubeAPI、CubeMaster、CubeTemplateCenter 和 Cubelet 的结构化日志可包含 `trace_id` 和 `span_id`。未采样请求也可能包含这些标识，日志中有 ID 不代表后端一定有对应链路。

各组件以各自的服务名上报（`cube-api`、`cubemaster`、`cubetemplatecenter`、`cubelet`、`cube-shim`），因此不要设置共享的 `OTEL_SERVICE_NAME`。

按安装方式：

- **裸金属 / one-click**：在 `install.sh` 同级 `.env` 中设置上述开关后重跑安装脚本，详见 [one-click README · OpenTelemetry tracing](https://github.com/TencentCloud/CubeSandbox/blob/master/deploy/one-click/README.md#opentelemetry-tracing-optional)。
- **Kubernetes**：设置 `observability.traces.*` values，参见 [Helm 安装 · 链路追踪配置](./kubernetes/install.md)中的「8.4 链路追踪配置」。

Cubelet 为每个沙箱启动一个全新的 CubeShim 进程；该进程在启动时继承 Cubelet 的环境变量，因此已在运行的 shim 会保留旧设置。

Cubelet 在 `task.Start` 前注册 containerd 的 `task.Wait`。任务启动后，等待会有意持续到任务退出；创建请求取消或超时不会丢失退出事件。等待上下文只保留 containerd 命名空间，不继承请求取消、日志字段或已结束的创建 Span。若任务启动失败，则取消等待。

### cube-agent Guest 追踪

Guest RPC 追踪默认关闭。开启链路追踪的同时设置 `CUBE_TRACES_GUEST_ENABLED=1`（one-click）或 `observability.traces.guest.enabled=true`（Helm）即可，安装器会在 CubeShim 从 Cubelet 继承的环境中设置 `CUBE_GUEST_TRACE=1`。若采用直接导出，请在配置 OTLP 地址的同一环境中自行设置 `CUBE_GUEST_TRACE=1`。

CubeShim 通过现有 ttrpc 连接拉取 span，再通过宿主机的 OTLP/gRPC 连接上报。默认每 15 秒轮询一次。在同一工作节点环境中设置 `CUBE_GUEST_TRACE_POLL_INTERVAL_SECS` 可调整间隔，取值为 5 到 300 的整数，单位为秒。无效值回退到 15 秒。没有待拉取的 Guest span 或业务客户端正忙时，CubeShim 跳过本轮请求。Guest 最多缓存 256 条，每批最多返回 32 条。沙箱初始化、容器创建和启动这三种 RPC 在收到已采样的 Shim 父上下文时生成 `cube-agent` span。Span 仅包含追踪标识、操作名称、时间和由 Shim 附加的沙箱 ID。

使用包含新版 Cube Agent 的模板。旧版 Agent 不支持拉取接口时，CubeShim 会停止轮询。销毁沙箱时，CubeShim 为最后一次 Guest 拉取预留最多 50 毫秒，不等待 OTLP 导出。暂停和回滚时直接停止轮询。Guest Span 采用尽力上报，Guest 繁忙、超时或进程退出都可能导致 Span 丢失。

### CubeProxy 数据面追踪

CubeProxy 只为常规 HTTP(S) 入口上携带有效、已采样 W3C `traceparent`
的请求创建 Span，并向沙箱传递子上下文。客户端需要主动注入该请求头。
专用 gRPC 入口（默认 `9090`）继续转发请求，当前不创建 CubeProxy Span。

默认关闭。通过内置可观测栈开启链路追踪（one-click 设置
`CUBE_TRACES_ENABLED=1` 或 Helm 设置 `observability.traces.enabled=true`）时，
安装器会自动将 CubeProxy 指向 Collector 的 OTLP/HTTP 端点（one-click 为
`127.0.0.1:4318/v1/traces`，Helm 为 `component-otelcol` Service 的
`:4318/v1/traces`）。

如需单独指向外部 OTLP/HTTP JSON 接收地址（覆盖 Collector 默认配置），一键部署时
在 `install.sh` 同目录的 `.env` 中设置：

```dotenv
CUBE_PROXY_OTEL_ENDPOINT=http://192.0.2.10:4318/v1/traces
```

将示例 IP 换成 CubeProxy 可达的 Collector IP 或完整域名。升级时显式设置
`CUBE_PROXY_OTEL_ENDPOINT=` 即可关闭直接导出。省略配置项会保留已安装的值。

Helm 部署时，设置 `cubeProxy.tracing.endpoint`，例如：

```yaml
cubeProxy:
  tracing:
    endpoint: http://otel-collector.monitoring.svc.cluster.local:4318/v1/traces
```

地址只支持明文 HTTP。Collector 必须开启 OTLP/HTTP（通常是 `4318`）并接受
JSON。域名需要 Nginx resolver，Kubernetes Service 请使用到集群域名的完整名称。
自定义部署可在启动 CubeProxy 时直接传入上述环境变量。

可选配置包括 `CUBE_PROXY_OTEL_SERVICE_NAME`（默认 `cube-proxy`）、
`CUBE_PROXY_OTEL_FLUSH_INTERVAL_MS` 和 `CUBE_PROXY_OTEL_TIMEOUT_MS`（均默认 `2000`）。
对应的 Helm 字段为 `cubeProxy.tracing.serviceName`、`flushIntervalMs` 和 `timeoutMs`。

### Rust envd REST 追踪

要启用 Rust envd 追踪，请在 envd 启动时读取的沙箱环境中设置
`CUBE_ENVD_OTEL_ENDPOINT`。取值是沙箱内可访问的完整 OTLP/HTTP protobuf
追踪地址，例如 `http://<receiver>:4318/v1/traces`。控制面的 OTLP 地址变量
不会启用 envd 追踪。

携带已采样 W3C `traceparent` 的 REST 请求会生成 `envd` Server Span，
并接在对应的父 Span 下。父上下文可以由 CubeProxy 传入。后台上报失败会写入
envd 日志，REST 请求照常处理。

## 查询与解读耗时

可以按 trace ID 查询，也可以用接口返回的某个 ID。响应里的标识与 span 属性并不总是同一个字符串，而且它们都不是 trace ID：

| 你手上的标识 | span 属性 |
|---|---|
| 创建沙箱响应中的 `clientID`（该次创建的业务请求 ID） | `cube.request_id`（仅创建场景） |
| 沙箱 ID | `cube.sandbox_id` |
| 模板 ID | `cube.template_id` |
| 快照 ID | `cube.snapshot_id` |
| 异步任务 ID（`jobID` / `job_id`） | `cube.job_id` |

只有创建响应是这样映射的：详情或列表响应里的 `clientID` 可能是宿主机 ID，不要一概而论。HTTP 请求头 `x-request-id` 是另一回事——它对应 CubeAPI 入口 span 上的 `cube.http_request_id`。

属性只需存在于**部分** span 上就能找到整条 trace：只要任一个 span 匹配，整条 trace 就会被返回。下面示例使用 Tempo 的 TraceQL，其他后端有各自的查询语言。

```traceql
{ span.cube.request_id = "<creation-client-id>" }
```

```traceql
{ span.cube.sandbox_id = "<sandbox-id>" }
```

```traceql
{ span.cube.job_id = "<job-id>" }
```

同一个沙箱 ID 可能对应保留期内的多次操作，可按操作发生时间缩小查询范围。

查不到时，先确认查询时间范围覆盖了操作时间。失败请求可能尚未生成沙箱或快照 ID，这时可用已有的 `cube.request_id` 查询。

### 可选的 Grafana Tempo 看板

如果 Grafana 已配置 Tempo 数据源，下载并导入 [CubeSandbox Sandbox Traces 看板 JSON](https://github.com/TencentCloud/CubeSandbox/blob/master/docs/grafana/cubesandbox-sandbox-trace.json)。选择 **Tempo datasource**，填写 **Sandbox ID**，再选择覆盖操作时间的查询范围。点击结果中的 Trace ID，即可在同一看板查看瀑布图。已有 Trace ID 时也可以直接填写。

搜索会返回至少一个 Span 带有 `cube.sandbox_id` 属性的 Trace。同一沙箱的不同操作可能有不同的 Trace ID。

### 解读 Span 耗时

拿到 trace 后，按以下规则解读耗时：

- 父 span 的耗时一般**包含**其嵌套工作，因此不要在它之上再累加嵌套耗时。脱离请求生命周期的异步子 span 可能超出父 span；父子重叠属于正常的嵌套——只有时间上重叠的兄弟任务才提示存在并行。
- 子 span 的耗时之和不一定等于父 span 的耗时；阶段间的空隙可能包含等待或尚未单独埋点的工作。
- 异步模板任务的存活时间超过提交它的 API span。提交 span 只度量提交动作，构建与运行的 span 记录后台执行，但整个「提交到就绪」的任务未必是单个 span——是否成功要以任务状态为准，不能只看 span。
- 业务失败仍可能返回 HTTP 200。要一并检查 span 状态与业务属性（`cube.ret_code`）以及 HTTP 状态码，而不是只相信后者。

追踪回答的是「卡在哪一步」，不是「为什么」。当某个偏慢或失败的 span 指向某个组件的某个阶段后，原因通常就在该组件的日志里——参见 [沙箱日志](./sandbox-logs.md) 与 [服务管理与日志](./service-management.md)。
