# 生命周期 Webhook

沙箱生命周期 Webhook 用于在沙箱发生关键状态变化（创建、恢复、暂停、快照、配置更新、销毁）时，由 **CubeMaster** 主动向你指定的 HTTP(S) 服务推送 JSON 事件通知，适合对接审计日志、状态同步、运维告警等下游系统。

> **定位说明**
>
> - **集群级静态配置**：由集群运维在 CubeMaster 配置文件中开启，默认关闭；不支持通过 SDK 动态创建用户级订阅。
> - **旁路异步通知**：Webhook 只观察沙箱操作结果，投递失败不会影响沙箱本身的业务状态。

---

## 一、如何配置

### 启用步骤

1. **准备接收端服务**：提供一个支持 `POST` JSON 的接口，在接收并保存任务后尽快返回 `2xx` 状态码，并做好幂等去重。
2. **添加配置**：在 CubeMaster 配置文件（如一键部署的 `CubeMaster/conf.yaml`，或 Kubernetes 部署中的 Master 配置）中增加顶级字段 `webhooks`。
3. **重启生效**：将一致的配置同步到**所有 CubeMaster 实例**并重启（不支持运行时热加载）。之后执行一次沙箱操作，检查接收端日志或 Master 监控指标即可验证。

### 配置示例

**生产环境（公网 HTTPS）：**

```yaml
webhooks:
  enabled: true
  ingress_capacity: 1024
  workers: 4
  request_timeout: 5s
  max_attempts: 3
  store:
    max_records: 10000
  subscriptions:
    - id: lifecycle-receiver
      enabled: true
      url: https://receiver.example.com/cubesandbox/events
      events:
        - sandbox.lifecycle.created
        - sandbox.lifecycle.resumed
        - sandbox.lifecycle.paused
        - sandbox.lifecycle.checkpointed
        - sandbox.lifecycle.updated
        - sandbox.lifecycle.killed
```

**内网或本地调试（允许私网/回环 HTTP）：**

访问私网或本机地址必须显式声明 `allowed_cidrs`；如需使用明文 `http://`，还必须同时开启 `allow_http: true`：

```yaml
webhooks:
  enabled: true
  allow_http: true
  allowed_cidrs:
    - "127.0.0.1/32" # 内网部署时改为接收端实际所在的精确网段
  subscriptions:
    - id: local-dev-receiver
      enabled: true
      url: http://127.0.0.1:18096/events
      events:
        - sandbox.lifecycle.created
        - sandbox.lifecycle.killed
```

### 配置项说明

| 配置项（`webhooks` 下） | 默认值 | 范围 / 要求 | 说明 |
| --- | --- | --- | --- |
| `enabled` | `false` | 布尔值 | 全局总开关。全局开启但没有任何启用的订阅时，不会产生投递开销 |
| `subscriptions` | 空 | 最多 64 条 | 订阅列表 |
| `subscriptions[].id` | 必填 | 非空且唯一，≤ 1024 字节 | 自定义订阅标识，会随请求头 `e2b-webhook-id` 发送（不是沙箱 ID） |
| `subscriptions[].enabled` | `false` | 布尔值 | 单条订阅开关，**需与全局 `enabled` 同时为 `true` 才生效** |
| `subscriptions[].url` | 必填 | ≤ 4096 字节 | 接收端地址。默认仅允许公网 HTTPS，禁止包含用户名密码或 `#fragment` |
| `subscriptions[].events` | 必填 | 1–16 个不重复事件名 | 精确匹配完整事件名，不支持通配符 |
| `request_timeout` | `5s` | `1ms`–`1m` | 单次 HTTP 投递（含建连、发请求、读响应）的总超时时间 |
| `max_attempts` | `3` | `1`–`1000` | 单条通知的最大尝试次数（包含首次投递） |
| `workers` | `4` | `1`–`32` | 每台 Master 的并发投递工作协程数 |
| `ingress_capacity` | `1024` | `1`–`4096` | 每台 Master 入口事件缓冲容量 |
| `store.max_records` | `10000` | `1`–`1000000` | 每台 Master 待发送 + 发送中的投递任务总数上限（一个事件命中 3 个订阅占 3 条） |
| `allow_http` | `false` | 布尔值 | 是否允许对 `allowed_cidrs` 命中的私网/回环地址使用明文 HTTP |
| `allowed_cidrs` | 空 | 最多 64 个有效 CIDR | 允许访问的私网/回环网段（访问内网 HTTPS 也必须配置） |

> **配置容错**：如果 `webhooks` 块内存在未知字段、类型错误或参数越界，CubeMaster **不会启动失败**，而是自动禁用 Webhook 并在启动日志中打印一条脱敏告警。因此仅凭 API 健康不能判断 Webhook 已生效。

---

## 二、有哪些事件

CubeSandbox 共提供 **16 种**生命周期事件：6 种 E2B 同样定义的 `sandbox.lifecycle.*` 事件，加上 10 种模板构建、快照与存储卷的 Cube 扩展事件。订阅时必须填写完整事件名：

| 事件名 | 一句话含义 | 专属 `event_data` 字段 |
| --- | --- | --- |
| `sandbox.lifecycle.created` | 新建沙箱成功 | `sandbox_metadata`（如有） |
| `sandbox.lifecycle.resumed` | 沙箱从暂停恢复，或从用户快照模板启动成功 | `resume_mode`、`sandbox_metadata`（仅快照创建时） |
| `sandbox.lifecycle.paused` | 沙箱本地暂停成功 | `pause_mode`、`execution` |
| `sandbox.lifecycle.checkpointed` | 沙箱本地快照制作完成并就绪 | 无 |
| `sandbox.lifecycle.updated` | 沙箱超时时间或出网网络策略更新成功 | `set_timeout` 或 `network_egress` |
| `sandbox.lifecycle.killed` | 沙箱销毁完成 | `kill_reason`、`execution` |
| `template.lifecycle.build.started` | 模板构建任务被接受 | `source_image_ref`、`instance_type`、`build_mode` |
| `template.lifecycle.build.completed` | 构建注册产物，模板达到 `READY` | `source_image_ref`、`instance_type`、`build_mode`、`artifact_id`、`ready_node_count` |
| `template.lifecycle.build.failed` | 任一持久化 `FAILED` 的路径，在写入 job 行之后发布 | `source_image_ref`、`instance_type`、`build_mode`、`error_message` |
| `template.lifecycle.deleted` | 模板及其资源清理完成 | `instance_type` |
| `template.lifecycle.migrated` | redo 完成重分布且任务以 `READY` 结束 | `instance_type`、`ready_node_count` |
| `template.lifecycle.snapshot.created` | 快照任务持久化 `READY` 并注册副本 | `backend` |
| `template.lifecycle.snapshot.deleted` | 快照及其文件已删除 | 无 |
| `template.lifecycle.snapshot.rollback.completed` | 沙箱回滚到某个快照代次完成 | `new_gen` |
| `volume.lifecycle.created` | 存储卷创建成功 | `volume_driver` |
| `volume.lifecycle.deleted` | 存储卷销毁且记录已删除 | `volume_driver` |

其中 10 种 `template.lifecycle.*` 与 `volume.lifecycle.*` 是 Cube 扩展：E2B 只定义了沙箱生命周期，标准的 E2B 消费端不会订阅它们。`template.*` 事件携带 `sandbox_template_id`，`volume.*` 事件携带 `volume_id`，快照事件携带 `snapshot_id`（存在来源沙箱时还携带其 `sandbox_id`）；缺少标识 ID 的事件会被解码拒绝。

---

## 三、每个事件的具体含义与边界

### 1. `sandbox.lifecycle.created`（创建成功）

- **触发时机**：通过公开创建接口新建沙箱成功时触发（使用普通模板快速启动同样触发 `created`）。
- **携带数据**：如果创建请求传入了用户自定义 `metadata`，会写入 `event_data.sandbox_metadata`（平台内部键 `host-mount`、`X-Caller`、`cube.master.*` 会被自动过滤）。
- **不会触发的情况**：创建失败，或请求在成功前被客户端取消并触发内部回滚时，既不会发 `created`，也不会发 `killed`。

### 2. `sandbox.lifecycle.resumed`（恢复成功）

- **触发时机**：以下两种场景成功时触发：
  1. 将处于 `paused` 状态的沙箱恢复运行，且代理路由刷新完成；
  2. 基于**用户快照模板**创建沙箱成功（由服务端可信解析结果判定，不依赖调用方传入的标签或 ID 前缀）。
- **携带数据**：`event_data.resume_mode` 当前固定为 `"restore"`；如果是从用户快照模板创建，还会携带本次请求传入的 `event_data.sandbox_metadata`。
- **不会触发的情况**：恢复失败时不会发送；恢复流程内部顺带刷新超时时间不会额外触发 `updated`。

### 3. `sandbox.lifecycle.paused`（暂停成功）

- **触发时机**：沙箱在计算节点完成本地暂停，且 Master 成功记录暂停状态时触发。
- **携带数据**：
  - `event_data.pause_mode`：当前固定为 `"full"`。
  - `event_data.execution`：单容器 `cubebox` 沙箱会尽量填充 `vcpu_count` 和 `memory_mb`（详见下文字段说明）。
- **重要边界**：
  - 无论底层使用 XFS 还是 S3 存储，该事件仅表示**本地暂停成功**，**不代表快照已上传至 S3 完成或具备跨节点恢复能力**；后续上传成功或失败都不会重发或撤回该事件。
  - 暂停过程中拆除旧运行实例属于内部动作，不会触发 `killed`。

### 4. `sandbox.lifecycle.checkpointed`（快照就绪）

- **触发时机**：沙箱快照任务完成本地制作并将状态置为 `READY` 时触发。
- **重要边界**：
  - 与 `paused` 相同，仅表示**本地快照就绪**，不代表远端 S3 上传完成。
  - 后续反复查询快照状态不会重复触发；触发后即使查询接口自身出错，也不会撤回已发出的通知。

### 5. `sandbox.lifecycle.updated`（配置更新）

- **触发时机**：以下两类操作成功时触发：
  1. **超时时间更新**：调用 `SetTimeout`（超时 ≥ 0 秒，含 `0` 立即到期）或 `Refresh`（正整数秒）成功返回有效截止时间。**设置 `-1`（永不超时）不会触发该事件。**
  2. **出网网络策略更新**：更新沙箱的网络出站策略在节点生效后触发。
- **携带数据**：
  - 超时更新：`event_data.set_timeout`，为新的 UTC RFC3339 截止时间（精确到秒）。
  - 网络更新：`event_data.network_egress`，包含本次请求的 `allowed_cidrs`、`denied_cidrs`、`allowed_domains`，以及（当包含端口/ICMP 规则时）扩展字段 `allowed_ports`。
- **重要边界**：
  - 重复调用成功会各自产生一条新的 `updated` 事件。
  - 超时更新返回 `EndAt > 0` 即可触发通知，不代表后台异步持久化写入必然成功；网络更新在节点生效后即触发通知，后续 spec 落库失败不会撤销该通知。

### 6. `sandbox.lifecycle.killed`（销毁完成）

- **触发时机**：同步销毁调用成功，或异步销毁任务实际执行完成时触发。**异步删除请求仅入队成功时不会触发。**
- **携带数据**：
  - `event_data.kill_reason`：销毁原因，常见值如下：
    - `"request"`：用户主动调用删除接口
    - `"timeout"`：空闲超时自动回收
    - `"node_lost"`：所在计算节点失联后的清理销毁
    - `"unknown"`：未指明来源
    - 其他由调用方显式传入的原因字符串
  - `event_data.execution`：占位对象，当前销毁路径不提供 CPU/内存数据，内容为 `{"started_at": ""}`。
- **重要边界**：遵循原销毁接口的容错语义（例如节点缺失、实例已不存在等按成功处理的情况也会发 `killed`），业务重试仍可能再次触发。

### 7. 模板构建、快照与存储卷事件

这 10 种事件遵循与沙箱事件相同的规则：只在持久化状态边界（成功或终态失败）发布，且发布发生在它所声明的状态落库之后，事后不会撤回。

- **构建类**：`build.started` 每个任务只发一次，在任务被接受时触发——转发给 CubeTemplateCenter，或对仅做重分布的 redo 在本进程内直接启动（`build_mode` 为 `remote:<instance_type>` 或 `redo:<instance_type>`）。`build.completed` 与 `build.failed` 闭合这一对事件，三者都从 job 行读取身份，因此同一次构建的 `build_mode` 始终一致。`build.failed` 覆盖镜像构建与 redo（`CREATE` / `REDO`）所有持久化 `FAILED` 的路径：builder 状态回调、Master 重启后的续跑、BUILT 对账、重分布中途失败的 redo，以及模板强制删除。是否已宣告构建开始记录在 job 行上，因此续跑不会重复宣告同一次开始；失败只在 FAILED 行落库之后发布，没有对应 `started` 的失败（历史任务或开始边界之前就失败）也照常发布。配对是最佳努力的至少一次语义：记录开始与发布事件之间崩溃可能留下不完整的一对。
- **模板类**：`deleted` 在所有清理目标都成功后、删除调用返回前发布。`migrated` 仅在 redo 任务以 `READY` 结束时发布（与 `build.completed` 一起，无论 redo 是在本进程内重分布还是经 CubeTemplateCenter 重建）；失败的 redo 会发出 `build.failed` 而不会发出 `migrated`，订阅方不会看到一次被撤销的迁移。
- **快照类**：一次快照成功会产生**两个**事件——以 `sandbox_id` 标识的 `checkpointed`，以及以 `snapshot_id` 标识的 `snapshot.created`，后者便于把快照当作独立资源与 `snapshot.deleted` 关联。`snapshot.deleted` 只在文件与记录都删除之后发布，因此它不携带 `error_message`；删除失败不发布任何事件。`snapshot.rollback.completed` 在回滚任务提交新代次时发布。
- **存储卷类**：`created` 在插件创建后端且记录落库后发布，`deleted` 在后端销毁且记录硬删除后发布。仍被任一节点挂载的卷会在两步之前被拒绝，因此解挂失败不会宣告删除。卷事件只携带 `volume_id`，`sandbox_id` 为空。

---

## 四、请求格式与 Payload 说明

### HTTP 请求头

| Header | 说明 |
| --- | --- |
| `Content-Type` | 固定为 `application/json` |
| `e2b-webhook-id` | 配置中的订阅 `id` |
| `e2b-delivery-id` | 本次投递尝试的随机 UUID，**每次重试都会变化** |

### 公共信封字段（`v2` 格式）

Webhook 采用与 E2B `v2` 兼容的 JSON 结构（不承诺所有字段与托管 E2B 完全一致）：

| 字段 | 说明 |
| --- | --- |
| `id` | 事件唯一 UUID。**在重试和多订阅扇出中保持不变，请用它做去重** |
| `version` | 固定为 `"v2"` |
| `type` | 16 个完整事件名之一（见第二节） |
| `timestamp` | Master 捕获该事件时的 UTC 时间（RFC3339Nano），不是 HTTP 发送时间 |
| `sandbox_id` | 沙箱 ID；模板与存储卷事件为 `""`，`snapshot.deleted` 也为 `""`（`snapshot.created` 与 `snapshot.rollback.completed` 携带对应沙箱） |
| `sandbox_template_id` | 模板事件为模板 ID；快照事件为来源模板（已知时）；沙箱事件在创建、暂停、恢复、快照已有信息时填写，超时/网络更新和销毁不会额外查询，为 `""`；存储卷事件为 `""` |
| `snapshot_id` | 快照事件为快照 ID；其他事件省略该字段 |
| `volume_id` | 存储卷事件为存储卷 ID；其他事件省略该字段 |
| `sandbox_execution_id` | 固定 `""`（无等价概念，注意不要做强 UUID 校验） |
| `sandbox_build_id` | `build.*` 与 `migrated` 事件为构建（job）ID；其余为 `""` |
| `sandbox_team_id` | 固定 `""`（无等价概念，注意不要做强校验） |
| `event_category` | 固定 `""`（保留键） |
| `event_label` | 固定 `""`（保留键） |
| `event_data` | 事件专属数据；无内容时省略该字段 |

### 常见 Payload 示例

**创建事件（`sandbox.lifecycle.created`）：**

```json
{
  "id": "d12727fc-ab97-43d8-80cf-556cc1215017",
  "version": "v2",
  "type": "sandbox.lifecycle.created",
  "timestamp": "2026-10-14T12:00:00Z",
  "event_category": "",
  "event_label": "",
  "sandbox_id": "sb-1",
  "sandbox_execution_id": "",
  "sandbox_template_id": "tpl-1",
  "sandbox_build_id": "",
  "sandbox_team_id": "",
  "event_data": {
    "sandbox_metadata": {
      "env": "prod"
    }
  }
}
```

**超时更新事件（`sandbox.lifecycle.updated`）：**

```json
{
  "id": "8f2a9c40-6b3e-4e11-a210-1c82b90c3e44",
  "version": "v2",
  "type": "sandbox.lifecycle.updated",
  "timestamp": "2026-10-14T12:05:00Z",
  "event_category": "",
  "event_label": "",
  "sandbox_id": "sb-1",
  "sandbox_execution_id": "",
  "sandbox_template_id": "",
  "sandbox_build_id": "",
  "sandbox_team_id": "",
  "event_data": {
    "set_timeout": "2026-10-14T13:00:00Z"
  }
}
```

**销毁事件（`sandbox.lifecycle.killed`）：**

```json
{
  "id": "3c7b1e90-1a2f-4d55-9b08-7f6e5d4c3b2a",
  "version": "v2",
  "type": "sandbox.lifecycle.killed",
  "timestamp": "2026-10-14T12:10:00Z",
  "event_category": "",
  "event_label": "",
  "sandbox_id": "sb-1",
  "sandbox_execution_id": "",
  "sandbox_template_id": "",
  "sandbox_build_id": "",
  "sandbox_team_id": "",
  "event_data": {
    "kill_reason": "request",
    "execution": {
      "started_at": ""
    }
  }
}
```

### 嵌套字段细则

- **`event_data.execution`**（仅 `paused` / `killed` 出现）：
  - `started_at` 当前固定为 `""`（非合法 RFC3339 时间）；`execution_time` 始终省略，**不可直接用于计费**。
  - `vcpu_count`：仅单容器 `cubebox` 沙箱且 CPU 为正整数核时填写（如 `1000m` → `1`；`1500m` 等小数核省略）。
  - `memory_mb`：仅单容器 `cubebox` 沙箱填写，按字节向上取整后换算为整数 MiB（如 `1Gi` → `1024`，`512M` → `488`）。
- **`event_data.network_egress`**（仅网络类 `updated` 出现）：
  - 仅反映本次请求传入的 IPv4 CIDR、域名和端口级放行规则，不包含 IPv6、L7 代理规则或节点自动注入的 DNS。
  - 列表为空时值为 `null` 而非 `[]`；当 `allow_internet_access=false` 时，`denied_cidrs` 会被写为 `["0.0.0.0/0"]`。
  - `allowed_ports` 为 CubeSandbox 对 `v2` 的扩展字段，包含规范化并去重后的 IP 放行项（`<ip>:<port>:tcp|udp`、`<ip>:icmp`）和带端口的域名放行项（`<domain>:<port>:http|https`，例如 `api.example.com:8443:https`）。无此类条目时省略；若你的接收端开启了“拒绝未知 JSON 字段”，启用端口策略前需放开该字段。
- **模板、快照与存储卷的 `event_data`**（Cube 扩展）：
  - `instance_type` 与 `build_mode` 取自 job 行，因此同一次构建的 `started`、`completed`、`failed` 三者一致。
  - `error_message` 仅出现在 `build.failed` 上，值为落库到 job 行的错误；行上无错误时省略。`snapshot.deleted` 不会携带它——该事件只在提交成功的边界触发。
  - `ready_node_count` 为 `0` 只表示分发没有到达任何节点，不是“未知”的占位值。
  - `source_image_ref` 为构建请求所基于的镜像，请求未携带时省略；`artifact_id` 为空时同样省略。`instance_type` 与 `build_mode` 为空时也省略。
  - `snapshot.created` 的 `backend` 是提交时实际使用的存储后端，不是请求里的默认值；`snapshot.rollback.completed` 的 `new_gen` 为零时省略；`volume_driver` 为插件名，为空时省略。
  - 空字符串与零值不会写成 `""` 或 `0`，而是从 `event_data` 中省略。
  - 对于不携带任何字段的事件（如 `snapshot.deleted`），`event_data` 会被整体省略。

---

## 五、接收端开发与重试机制

- **成功判定**：接收端返回任意 **2xx** 状态码即视为投递成功。
- **失败重试**：非 2xx（包括 3xx/4xx/5xx，**不自动跟随重定向**）、网络错误或超时都会消耗重试次数。重试采用**带随机抖动的指数退避**（单次退避间隔上限 **30 秒**），最多尝试 `max_attempts` 次。
- **预算耗尽**：超过 `max_attempts` 后任务会被丢弃，接收端恢复后**不会自动重放**。注意：任务被工作协程领取即消耗 1 次尝试，地址校验拦截或超时取消同样计入次数。
- **幂等去重**：请使用正文中的 `id`（多订阅共用同一接口时可组合 `e2b-webhook-id`）作为幂等键，**不要用 `e2b-delivery-id`**。网络抖动可能导致你已处理成功但响应丢失，从而收到重复推送。
- **推荐实践**：先将收到的事件落库或投入消息队列再返回 `2xx`，避免耗时逻辑阻塞触发超时；同时接收端应能容忍**并发、乱序和重复**请求。

---

## 六、注意事项与限制

### 1. 投递可靠性：纯内存队列，不保证零丢失

- 所有待发送和待重试任务仅保存在**单台 CubeMaster 的进程内存**中，不写入磁盘或 Redis，各 Master 之间也不共享积压或互相接管。
- 以下情况会导致事件丢失：
  - 进程崩溃、被 `SIGKILL` 强杀或重启；
  - 入口缓冲（`ingress_capacity`）或任务队列（`store.max_records`）已满（直接丢弃新任务，不阻塞主业务）；
  - 重试次数耗尽。
- 正常优雅退出时，Webhook 会停止接收新事件，并在 **2 秒总预算**内尽量发完剩余任务，超时后丢弃剩余工作。
- 不提供事件历史查询、补发或严格顺序保证。

### 2. 安全与鉴权限制

- **无签名与认证机制**：当前版本不支持配置 secret、`e2b-signature` 或自定义认证 Header，请求头里的 ID 不能用于验证发送方身份。若接收端强制要求验签，当前版本暂不兼容；建议在网络层通过内网隔离、来源 IP 白名单或网关鉴权进行保护。
- **严格的防 SSRF 出网策略**：
  - 公网目标强制使用 HTTPS，并校验 TLS 证书与主机名；
  - 访问私网或回环地址（包括 HTTPS）必须显式配置匹配的 `allowed_cidrs`；
  - 明文 HTTP 仅在同时设置 `allow_http: true` 且命中 `allowed_cidrs` 时放行，公网 HTTP 始终禁止；
  - 云元数据地址（如 `169.254.169.254`）、link-local、组播、未指定地址等保留网段始终禁止，即使配置 `allowed_cidrs` 也无法绕过；
  - 若目标域名解析出多个 IP，**全部 IP** 均须满足策略才允许连接；
  - 禁用环境变量代理与 HTTP 重定向；响应头最多读取 16 KiB，响应体最多读取 8 KiB。

### 3. 数据大小与隐私脱敏

- **超限直接丢弃**：创建时的用户 `metadata` 最多 64 条、总字节数 ≤ 16 KiB、单 key ≤ 256 字节、单 value ≤ 4096 字节；单条编码后的完整 JSON 正文 ≤ 256 KiB。超过任一限制都会**丢弃整条通知**（不截断，也不影响业务成功）。
- **敏感字段提醒**：除 `host-mount`、`X-Caller`、`cube.master.*` 外，其余用户 `metadata`（即使键名包含 `token`/`secret`/`password`）都会原样发送，接收端打印日志时请注意脱敏。

### 4. 配置变更与撤销

- 订阅配置不支持热更新，修改后必须重启**所有 Master**。
- 如需紧急撤销某个敏感接收地址，建议**先停止所有旧配置 Master，再启动新配置**，避免滚动重启期间旧实例继续向原地址发送事件；已经发出的 HTTP 请求无法撤回。

---

## 七、监控指标与排障速查

### Prometheus 指标

| 指标 | 说明 |
| --- | --- |
| `cubemaster_webhook_operations_total{operation,result}` | 各阶段计数（捕获、入队、编码、存储、发送、终态） |
| `cubemaster_webhook_claim_age_seconds` | 任务从创建到被工作协程领取的耗时分布（含重试等待） |
| `cubemaster_webhook_ingress_depth` | 本地入口缓冲当前深度 |
| `cubemaster_webhook_inflight` | 当前正在处理中的投递任务数 |

### 收不到通知怎么查

1. **确认配置生效**：检查 Master 启动日志是否有 `webhooks disabled: invalid startup configuration` 告警；确认全局 `enabled` 与对应订阅的 `enabled` **均为 `true`**，且 `events` 中拼写了精确的完整事件名。
2. **确认业务真的触发了成功点**：查看相关沙箱操作是否真正成功（例如 `SetTimeout(-1)` 不会发 `updated`，创建取消回滚不会发 `created`/`killed`）。参考[沙箱生命周期](./lifecycle.md)。
3. **查看丢弃类指标**（`cubemaster_webhook_operations_total`）：
   - `capture/oversized`：metadata 或正文超过大小上限被丢弃；
   - `ingress/full` 或 `put/capacity`：本地缓冲或 `store.max_records` 已满；
   - `event/unmatched`：事件已捕获，但没有任何启用的订阅匹配该事件类型。
4. **查看发送与失败指标**：
   - `send/address_rejected`：目标 URL 被安全策略拦截（检查 HTTPS、`allow_http`、`allowed_cidrs` 及 DNS 解析结果）；
   - `send/timeout` / `send/transport_error`：接收端超时或网络不可达；
   - `http_status/*` 与 `terminal/failed`：接收端返回非 2xx 且重试耗尽；
   - `task/shutdown_discarded`：进程重启退出时丢弃了未发出的任务。

> 如需在本地使用内置模拟接收端做六事件端到端联调，可参考仓库中的 [Webhook 测试运行说明](https://github.com/TencentCloud/CubeSandbox/blob/master/tests/e2e/webhook/README.md)。
