# 沙箱生命周期

沙箱（Sandbox）是 Cube-Sandbox 的核心运行单元。本页介绍沙箱从创建到销毁的**完整生命周期**，以及如何让平台自动管理生命周期、降低成本。

> 本页 SDK 形态与 [e2b](https://e2b.dev/docs/sandbox) 保持一致，便于已有 e2b 用户直接迁移。

## 状态模型

一个沙箱在它的生命周期里会处于以下几种状态之一：

| 状态        | 含义                                                                 |
|-------------|----------------------------------------------------------------------|
| `running`   | 正在运行，CPU/内存被实际占用，可以接收请求与执行代码                 |
| `pausing`   | 平台正在暂停沙箱（保存 VM 快照中），瞬时态                           |
| `paused`    | 沙箱已暂停，VM 内存已落盘为快照，**不消耗** CPU 与内存，状态完整保留 |
| `resuming`  | 平台正在从快照恢复沙箱，瞬时态                                       |
| `terminated`| 沙箱被显式销毁（`kill`）或因 `on_timeout="kill"` 超时被回收，无法恢复 |
| `unknown`   | CubeAPI 无法把沙箱映射为上表任一状态：沙箱仍在创建、容器已退出，或无法从节点读取其状态 |

`unknown` 并不等于"已经没了"：上述三种情况 CubeAPI 都会报 `unknown`。上表的 `terminated` 描述的是 `kill()` 与 `on_timeout="kill"` 的结果；容器自行退出时报的是 `unknown`，而不是另一个独立的终态。因为这几种情况共用一个取值，只看 `state` 无法区分沙箱是还在启动还是已经死了——判据是 `POST /sandboxes/<id>/connect`：容器已经退出时返回 HTTP 409（`... is not connectable in state 'stopped'`），另外两种情况仍能正常 connect。

状态转换主要由两个参数驱动：

- **`timeout`**（可选）：沙箱**空闲**多久后触发超时，单位为**秒**（e2b 的 `timeoutMs` 是毫秒）。不传时由服务端决定；SDK 不再自带 300 秒之类的默认值。
- **`on_timeout`**：超时后怎么办——`"kill"`（默认，销毁）或 `"pause"`（暂停，可之后恢复）。

`timeout` 取值（语义对齐 e2b）：

| 取值 | 行为 |
|------|------|
| 不传 | 使用服务端配置的默认空闲超时；服务端未配置或设为 ≤ 0 时，**永不超时** |
| `NEVER_TIMEOUT`（`-1`） | **永不超时**——不会因空闲被自动回收 |
| `0` | **立刻超时**——空闲后首次扫描即回收 |
| 正整数 `N` | 空闲 **N 秒**后触发超时 |

Go：`cubesandbox.NeverTimeout`；Python：`from cubesandbox import NEVER_TIMEOUT`。

```
                       ┌──────────────────────────────────────┐
                       │                                      │
   create()       ┌────▼────┐   timeout & on_timeout=pause   ┌─────────┐
  ───────────────►│ running │ ──────────────────────────────►│ paused  │
                  │         │◄──────── connect() 或          │         │
                  └──┬────┬─┘     auto_resume 触发的请求      └──┬────┬─┘
                     │    │                                     │    │
                     │    │ timeout & on_timeout=kill           │    │ timeout & on_timeout=kill
                     │    └────────────────┐                    │    └──────────────┐
                     │                     ▼                    │                   ▼
                     │               ┌────────────┐◄────────────┘
                     │               │ terminated │
                     │               └──────▲─────┘
                     │                      │
                     │ kill()               │ kill()
                     └──────────────────────┘
```

### 异常与退出原因（`errorReason`）

当沙箱进入 `unknown` 或发生暂停失败时，可通过 `GET /sandboxes/<id>` 返回的 `errorReason` 查看原因（CubeSandbox 扩展字段，e2b API 中无对应字段；仅反映主容器，正常运行或无异常记录时省略）：

| 取值 | 含义 |
|------|------|
| `Completed` | 主进程正常退出（退出码 0） |
| `Error` | 主进程异常退出（非零退出码或被信号终止） |
| `OOMKilled` | 因内存不足被终止 |
| `SandboxCrashed` | 沙箱运行时异常中断 |
| `PauseFailed` | 暂停失败（沙箱可能仍在运行） |

`errorReason` 仅提供诊断信息，不改变 `state`；沙箱恢复运行后会清除旧的退出原因，删除后不保留历史。若沙箱启用了自动重启，重启进度和最近一次触发重启的原因请看[查询重启状态](#查询重启状态)。

## 创建沙箱

```python
from cubesandbox import Sandbox

# 创建沙箱，空闲 60 秒后自动销毁（默认 on_timeout="kill"）
sandbox = Sandbox.create(
    template="<your-template-id>",
    timeout=60,                # 单位：秒
)

print(sandbox.sandbox_id)
```

`Sandbox.create()` 关键参数：

| 参数                    | 说明                                                                       |
|-------------------------|----------------------------------------------------------------------------|
| `template`              | 模板 ID，沙箱基于它启动；缺省读环境变量 `CUBE_TEMPLATE_ID`                  |
| `timeout`               | 可选，空闲超时（秒），见上文取值说明 |
| `lifecycle`             | 生命周期策略，详见下文 "[平台自动暂停 / 自动恢复](#平台自动暂停-自动恢复)" |
| `metadata`              | 任意键值对，写入沙箱元数据，可在列表 / 详情接口中读出                      |
| `env_vars`              | 注入沙箱进程的环境变量                                                     |
| `allow_internet_access` | 是否允许出公网；`network` 提供更细粒度的出站策略                           |
| `cpu_count`             | 可选，请求 CPU，单位为**毫核**（非 vCPU 核数，如 `4000` = 4 核；需为模板 `[cpu, maxCpu]` 内的整核，仅 `x86_64`）。详见[沙箱动态 CPU / 内存扩容](./templates.md#沙箱动态-cpu--内存扩容) |
| `memory_mb`             | 可选，请求内存（MiB，需在模板 `[memory, maxMemory]` 内且按 128 MiB 步进，仅 `x86_64`）。详见[沙箱动态 CPU / 内存扩容](./templates.md#沙箱动态-cpu--内存扩容) |

> Cube 不像托管 e2b 那样有严格的 24h/1h 单次运行上限。省略 `timeout` 时，实际空闲 TTL 由集群运维在服务端配置（见下文[设计与运维要点](#设计与运维要点)）。

## 查询沙箱信息

```python
info = sandbox.get_info()
print(info)
# {
#   "sandboxID": "iiny0783cype8gmoawzmx-ce30bc46",
#   "templateID": "rki5dems9wqfm4r03t7g",
#   "state": "running",
#   "startedAt": "2026-06-17T12:34:56Z",
#   "endAt":       "2026-06-17T12:39:56Z",
#   "endAtStatus": "deadline",
#   "metadata":  {...}
# }
```

`endAt` 是沙箱预计超时的时间，用最后一次设置 `timeout` 的时刻（创建、`set_timeout`、`resume`）加上 `timeout` 算出来。有流量的沙箱会被保活，实际暂停可能晚于这个时间，所以把它当作"最早可能暂停的时间"，而不是准确时刻。暂停不会取消有限的超时，因此暂停中的沙箱在详情和列表 API 里仍返回相同的 `endAt`。E2B SDK 要求每个响应都带该字段，所以它总是存在；具体含义看旁边的 `endAtStatus`：

| `endAtStatus` | `endAt` | 含义 |
|---|---|---|
| `deadline` | 预计时刻 | 存在有限的超时。它是估算值，有流量时实际暂停会更晚。 |
| `never` | `9999-12-31T23:59:59Z` | 沙箱永不超时。哨兵不是真实时刻。 |
| `unknown` | `9999-12-31T23:59:59Z` | 截止时间查询失败。按未知处理，不要据此回收沙箱。 |

同一响应还会回显沙箱持久化的配置：

- `lifecycle`：`onTimeout`（`"pause"` / `"kill"`）与 `autoResume`。
- `allowInternetAccess`：出网开关。
- `network`：`allowOut`、`denyOut`、`allowPublicTraffic`、`maskRequestHost`。

字段缺席是因为持久化 spec 没读到（未知），或该项从未设置、由服务端默认值生效。egress 规则永远不会出现在这些响应里，因为规则可能携带 inject 密钥；当规则是沙箱唯一的出网策略时，`network` 只带 `"rulesPresent": true`，告知"存在策略"而不暴露内容。

## 列出运行中的沙箱

```python
for sb in Sandbox.list():
    print(sb["sandboxID"], sb["state"])
```

## 显式销毁

```python
sandbox.kill()
```

`kill()` 是不可逆的：与暂停不同，被 kill 的沙箱**不能**恢复。即便 `lifecycle.on_timeout="pause"`，调用 `kill()` 仍然立即终止并丢弃快照。

### 删除暂停状态的沙箱

`kill()` 和 `DELETE /sandboxes/{sandboxID}` 均可用于删除处于 `running` 或 `paused` 状态的沙箱。

删除 `paused` 沙箱时，CubeSandbox **不会**先 Resume／唤醒 MicroVM。控制面直接删除 paused tombstone、清理 pause 快照（catalog／CoW），并清除 pause 元数据。Plugin volume 的 refcount 已在 Pause 时调整，删除路径无需为销毁再挂载一遍。

接口仍保持同步语义：只有清理完成后才返回 `204 No Content`。该路径不是一次 Resume：

* 不会触发 `sandbox.resumed` 生命周期事件；
* 不会重置空闲超时；
* 不需要节点容量准入（不再有「删除前恢复」）。

删除暂停状态的沙箱时，通常会遇到以下几类情况：

* 删除成功时返回 **`204 No Content`**，表示沙箱、pause 快照及相关资源已经完成清理。

* 如果沙箱正在进入暂停状态，或其他生命周期操作（pause／resume／delete）尚未完成并持有沙箱锁，会返回 **`503 Service Unavailable`**，并携带 `Retry-After: 2`。客户端应等待至少两秒后重试。

`Retry-After` 的单位为秒，仅用于提示客户端等待后重试。它不表示 CubeSandbox 会在后台继续删除，也不会启动后台重试任务。

`404 Not Found`、`408 Request Timeout` 以及 `running` 沙箱的删除行为保持不变。

## 显式暂停 / 恢复

```python
sandbox.pause()                       # 主动保存快照，释放 CPU/内存
# ... 一段时间过去 ...
sandbox = Sandbox.connect(sandbox.sandbox_id, timeout=300)  # 从快照恢复，并重置空闲超时
sandbox.run_code("print('back!')")    # 像没暂停过一样继续用
```

未关闭的 `cubecli exec` / 交互会话会阻止 Pause。Cubelet 仍返回 `TaskPauseFailed`（130588）和 “pause forbidding / terminate exec tasks first” 类错误，但沙箱保持 `running`（不会落成 `unknown(failed)`）。会话结束后 auto-pause 会重试。

Cubelet 只有在 shim 声明支持 `CheckPauseAllowed`（shim 能力声明中的 `update.check_pause_allowed`）时才会先做该预检——见[快照能力声明](#快照能力声明)。没有声明的 shim 不再被调用，Pause 直接走 `PauseToSnapshot`，由它在冻结前做同样的检查。该 busy-reject 处理仍需要 Cubelet、CubeMaster 与 CubeShim 一起升级：分类发生在 CubeMaster，只升一侧可能导致状态展示或快照血缘短暂不对。新版 CubeShim 会在拒绝信息前加 `shim_error_pause_busy` 错误码，CubeMaster 同时识别该错误码与历史文案，因此无论滚动升级的先后顺序如何，分类都不会失效。

`pause()` **不会取消**空闲回收。默认 `on_timeout="kill"` 时，之后被暂停的沙箱空闲仍超过 `timeout` 一样会被销毁。若要保住暂停中的沙箱，请传 `timeout=NEVER_TIMEOUT`、省略 `timeout`（且服务端未设正数默认）、或把 `timeout` 设得足够大——见下文 [行为说明](#行为说明)。

`connect(timeout=...)` 可以更新空闲超时，无论沙箱已经在运行，还是需要先从暂停状态恢复。对于运行中的沙箱，正数 timeout 只会在请求窗口更长时延长 deadline；如果要主动缩短生命周期，请使用 `set_timeout(...)`：

| `connect(timeout=...)` | 效果 |
|---|---|
| 不传 / `None` | 保持当前超时 |
| `NEVER_TIMEOUT`（`-1`） | 连接后永不超时 |
| `N > 0` | 确保至少剩余 N 秒；运行中或暂停中的沙箱保留更长的现有 deadline，否则在连接后重新开 N 秒窗口 |
| `0` 或 `N < -1` | 拒绝请求并返回 HTTP 400 |

连接或恢复暂停中的沙箱时，如果该沙箱上另一个生命周期操作尚未完成、沙箱还没有运行，CubeAPI 返回 HTTP 503 和 `Retry-After: 2`；请至少等待该时间后重试。如果并发请求已经把沙箱恢复，connect 会成功并返回连接信息，`POST /sandboxes/<id>/resume` 则返回 409（已在运行）。connect 返回 409 也可能是沙箱容器已经退出：这种状态不可恢复，重试不会成功，详见[状态模型](#状态模型)。

如果上一次恢复失败且仍在同一 Cubelet 上清理，重试恢复会通过 CubeAPI 和 CubeOps SDK 接口收到 HTTP 503 和 `Retry-After: 2`。独立的回滚协调器会在后台重试清理，并保留原有暂停快照。DELETE 会加入正在执行的清理，或立即重试等待中的清理任务，包括已经降频的任务。清理成功后，DELETE 继续正常删除流程。如果清理未能在请求时间预算内完成，DELETE 返回可重试的 HTTP 503，共享清理任务仍继续执行。

实际清理失败达到 60 次后，Cubelet 会输出要求运维介入排查的错误日志，并将后台重试降频为每 10 分钟一次。等待生命周期锁失败、销毁工作流并发限流不会消耗此失败预算。运维人员可监控 `cubelet_resume_rollback_pending`，按 sandbox ID 检查回滚错误，并在修复运行时或存储问题后重试 DELETE。DELETE 和重试预算耗尽都不会绕过运行时退出验证。

`Retry-After` 表示再次请求前的最短等待时间，实际清理可能耗时更久。重试原操作时应保持同一 sandbox ID，并在客户端设置总重试时限。如果持续收到 HTTP 503，请根据该 ID 检查 Cubelet 的回滚错误日志。

Cubelet 会在进入创建工作流前将恢复意图写入 `<cubebox-root>/resume-rollbacks/`，并在删除 bundle 前原子持久化运行时进程身份及未确认的 PID 线索。启动时会先恢复这些任务和安全门禁，再接受恢复请求，并继续后台清理。日志写入失败会阻止进入创建工作流或对应的拆除操作；无效记录会重命名为 `.json.corrupt`，相应沙箱 ID 仍保持阻塞并等待运维恢复，其他健康记录继续恢复。指标 `cubelet_resume_rollback_quarantined` 报告隔离的身份数量；无法从隔离文件名识别身份时，保守阻止新的恢复请求。日志目录本身无法读取时，初始化仍会失败。该目录应随 Cubelet 状态持久保存；出现日志错误时应先排查，避免在运行时仍可能占有资源时直接删除记录。

Cubelet 仅在失败尝试的清理阶段，从列表及按 ID 查询中隐藏该沙箱；正常恢复过程保持对节点列表消费者可见。CubeMaster 根据暂停绑定及节点观测结果生成查询视图。若绑定查询失败且节点未返回沙箱记录，详情查询会返回服务错误，而不会将其误报为沙箱不存在。

进入创建工作流前，Cubelet 会持久化“已开始分配资源”标记。对于确认尚未开始分配的新格式意图，重启恢复只结束意图，不执行 Destroy。缺少该标记的旧记录仍按状态不确定处理，保留保守清理行为。日志写入采用按 ID 分片的锁，避免所有沙箱串行等待同一磁盘写入锁。`InitHost` 保留日志目录，后续写入也会重新创建缺失目录。

重试响应会区分正在正常恢复和清理失败，并在可用时提供最近错误与慢重试时间。`Retry-After: 2` 是客户端最小等待间隔，不承诺两秒内清理结束。对于记录缺失或仍为 PAUSED 的沙箱，清理先短暂等待，再通过 Linux pidfd 终止与已保存 PID/start-time 匹配的进程；pidfd 不可用或身份无法确认时继续保留门禁。

恢复流程只有在“已完成”状态持久化后才确认成功；若无法持久化该状态，恢复仍视为未提交，并保留回滚路径。完成状态持久化后，删除日志记录失败只记录告警，不会使恢复失败或销毁沙箱；重启时会识别已完成记录，只重试删除记录。

同节点恢复会在创建流程替换本地记录前，将原始 PAUSED 元数据一并写入日志。失败尝试清理后会恢复该记录，保证重试仍经过暂停资源准入检查。前置条件拒绝会结束该恢复意图，不调度破坏性回滚。创建失败且已确认插件卷挂载时，会先尝试同步回滚，以便在 Create 响应中回报已确认的释放结果，由 CubeMaster 结算；状态不确定或尚未完成的释放不会被提前报告为成功。

持续回滚失败时的运维恢复流程：

1. 记录 sandbox ID、request ID、日志文件名、最近错误及原始暂停快照 ID；介入前保存日志和运行时日志副本，结合 `cubelet_resume_rollback_pending` 和 `cubelet_resume_rollback_quarantined` 区分等待重试与证据损坏。
2. 修复日志权限、可用空间和存储故障，再对该 ID 重试 DELETE。DELETE 加入已有清理并绕过慢重试间隔，但不会跳过运行时退出校验。
3. 若运行时仍存活，从宿主机进程表及 `/proc/<pid>/stat` 的 start-time 核对日志身份。优先使用内置 pidfd 回收；不可用时，由宿主机管理员使用支持 pidfd 的工具固定并终止已核验的进程，记录操作，并确认该进程实例已退出后再重试清理。不得对未经核验的裸 PID 发信号，也不得在存活状态不确定时释放磁盘或网络资源。
4. 对 `.json.corrupt` 记录，先停止 Cubelet 进行离线修复，防止 ID 被复用。从可信副本恢复经过验证的原始记录；仅在审计确认该 ID 已无运行时和部分分配资源后，才可归档隔离标记。保留原始暂停包，启动 Cubelet 后重试操作。若未确认失败导致插件卷准入仍未结算，需要根据已确认的节点挂载／卸载回执在 CubeMaster 对账；修改日志或假定卸载成功都不能作为释放凭据。

此日志协调到达同一 Cubelet 的请求，包括 Cubelet 重启后的请求。如果 S3 后端的恢复重试被调度到另一节点，它仍不提供集群级协调；跨节点回滚协调不在此机制的覆盖范围内。

已弃用的 `resume(timeout=...)` 保留原有的 `0` 语义：

| `resume(timeout=...)` | 效果 |
|---|---|
| 不传 / `None` | 保持当前超时 |
| `0` | 保持当前超时（立刻到期请用 `set_timeout(0)`） |
| `NEVER_TIMEOUT`（`-1`） | 恢复后永不超时 |
| `N > 0` | 从恢复时刻起重新开 N 秒窗口 |
| `N < -1` | 拒绝请求并返回 HTTP 400 |

可参考示例：[`examples/code-sandbox-quickstart/pause.py`](https://github.com/tencentcloud/CubeSandbox/blob/master/examples/code-sandbox-quickstart/pause.py)。跨机 Resume（`jfs` 或 `s3`，且 `remote_status=ready`）见[跨机迁移](./cross-node-snapshot/requirements.md)。

### Resume 后的 CubeProxy 缓存

Resume 会重建 guest NIC／主机端口，并重写 Redis 沙箱代理路由。CubeMaster 随后调用 CubeProxy 的 `POST /admin/backend_cache/delete` 清理 `local_cache`，避免流量继续打到 pause 前的旧 IP；清理失败时，Resume 会直接返回错误。

CubeProxy 从 Redis 读到路由后缓存 `timeout_min`–`timeout_max` 秒（默认 55–65；one-click 在 `global.conf`，Helm 为 `cubeProxy.timeout.min/max`）。命中缓存不会延长这个时间，所以即使清理失败，路由变化也会在 `timeout_max` 秒内同步到所有副本。Redis 不可达期间，CubeProxy 会继续使用已过期（但未被清理）的条目，保证运行中的沙箱仍可访问。这个兜底没有时长上限：故障前漏掉清理的副本，在 Redis 恢复前会一直使用旧路由，请求可能转发给该地址的新主人。调小这两个值可以缩短这个窗口，代价是 Redis 读取增多：每个副本对每个活跃沙箱，每个缓存周期读一次路由。

**CubeMaster 与 CubeProxy 必须配置相同的 admin token**：Helm 安装由 Chart 自动完成，手写部署需自行对齐。两端不一致时清理会返回 **403**，resume 失败；CubeProxy 会继续把请求转发到暂停前的地址，直到缓存条目过期。

Cubelet 完成暂停后，即使 Master 随后记录暂停元数据失败，沙箱路由在 resume 之前也不再带任何地址。如果调用 Cubelet 暂停超时，路由保持不变，因为沙箱可能仍在运行；若 Cubelet 实际已暂停并把地址分给了新沙箱，新沙箱的 claim 会驱逐这条路由，窗口约为一次沙箱创建的耗时。路由不带地址时，CubeProxy 返回 502 "The sandbox was not found"（未开启自动恢复时由暂停网关返回 503），`GET /sandboxes/{id}/exposed-ports/{port}` 返回 404。运行中的沙箱如果主机端口或沙箱 IP 被 Cubelet 分给了新沙箱（例如节点重启后），表现相同；这类情况计入 `cube_route_owner_evictions_total`，按地址类型和命中的节点索引（`id` 表示 HostID，`ip` 表示 HostIP）分标签。

Pause、Destroy，以及新沙箱接管已释放的主机端口或沙箱 IP 时，CubeMaster 也会清理受影响沙箱的缓存，因为它的旧地址可能已分配给其他沙箱。这类清理是尽力而为，失败不会导致操作失败。漏掉清理的副本，或者清理到达时正在从 Redis 读取路由、并在清理之后才写入旧数据的副本，在缓存过期前（Redis 可用时最长 `timeout_max` 秒；Redis 故障期间见上文）可能把这个沙箱的流量转发给地址的新主人。即使清理成功，只要新路由删掉了某个容器端口，这个上限同样适用：失效操作只删除固定字段，被删端口的 `{sid}:{port}` 会保留到自己的 TTL 到期，跨节点请求该端口仍会拨到之前的 hostPort。整条剥离是安全的——`SandboxIP` 已不存在，读缓存时的完整性检查不会通过；只删部分端口则不然。请对 `cube_route_owner_purge_failures_total` 配置告警；如果这个窗口对你很重要，请保持较小的 `timeout_max`。

**升级。** CubeProxy 需先于 CubeMaster 升级，或与之同时升级：旧版 CubeProxy 每次命中缓存都会续期，漏掉的清理会一直持续到它重启。旧版 CubeMaster 写入的路由没有 owner 索引，新沙箱拿到它们的地址时不会驱逐它们；仍存放在旧 key `bypass_host_proxy:{id}` 下的路由在 pause 时也不会被摘除拨号字段。升级完成后，请对升级前就在运行的每个沙箱执行一次 pause 再 resume（或重建）；升级后创建或 resume 的沙箱不受影响。

轮换 `lifecycleManager.adminToken` 时，master、proxy、lifecycle-manager 会在同一次 `helm upgrade` 中依次滚动；滚动完成前发起的 Resume 可能因旧 token 仍被校验而失败。请等滚动结束后重试。

## 快照能力声明

快照走哪条捕获路径取决于**该沙箱所用组件**的能力，因此由各组件自行声明，而不是靠 Cubelet 推断。每个组件都在自己的 `version` 标记旁发布一份 `capabilities.json`（详见 `CubeShim/docs/shimapi/README.md`）：

* `cube-shim` 声明它路由了哪些捕获动作。
* `cube-agent` 声明 guest 能否冻结文件系统。

Cubelet 从本机已保存的各版本组件目录里直接读取，因此**不按沙箱写文件、也不按沙箱探测**，每个沙箱始终按它创建时所用的确切版本判定。

早于该机制的发布版本由 Cubelet 内一张冻结的历史表覆盖，其沙箱行为与升级前完全一致。对于 Cubelet 完全无法识别的沙箱，仍沿用历史上的 best-effort 路径——**未知不会被当作“不支持”**。

对用户可感知的影响：

* **没有固定 shim 版本的沙箱，在所用 shim 支持时，full 快照改走协调一致的路径**。此前这类沙箱会被静默降级到 legacy best-effort 路径，其 rootfs 捕获在 `jfs` 上可能出现撕裂。快照仍然是 full 快照，改变的只是捕获方式，一致性严格更好。
* **注定失败的 fs-only 快照会被提前拒绝**：当 shim 或其背后的 guest agent 明确表示无法在不捕获内存的情况下捕获时，Cubelet 会在暂停 VM 之前返回 `409 snapshot_filesystem_only_unsupported_node`。此前同一个请求会先暂停 guest 再失败。
* **不对未声明预检的 shim 调用 Pause 预检**：这只是省掉一次无用的往返；存在 exec 会话时 Pause 仍会被拒绝。
* 完全无法识别组件的沙箱行为不变，与升级前一致。

## 平台自动暂停 / 自动恢复

很多 Agent 工作负载并不持续繁忙：用户敲一段代码 → 模型推理 → 沙箱执行 → 等待下一轮交互。在等待期间让沙箱**自动暂停**，下次请求来时再**自动恢复**，可以显著降低资源占用。

Cube 提供与 e2b [`lifecycle`](https://e2b.dev/docs/sandbox/auto-resume) 完全一致的配置形态：

```python
sandbox = Sandbox.create(
    template="<your-template-id>",
    timeout=300,                      # 5 分钟空闲后触发 on_timeout
    lifecycle={
        "on_timeout": "pause",        # 空闲超时后 → 暂停（而不是销毁）
        "auto_resume": True,          # 暂停后下一次请求 → 透明恢复
    },
)
```

### 行为说明

- **`on_timeout="pause"`**：沙箱空闲 `timeout` 秒后，平台调度暂停流程，`state` 变为 `paused`，VM 内存被冷藏到快照存储。
- **`auto_resume=True`**：当再有任何请求路由到这个 `paused` 沙箱（HTTP 请求、`run_code`、文件读写等），平台自动唤醒它，调用方**无需**显式 `connect()`；典型恢复时间在亚秒级到秒级。
- 如果 `auto_resume=False`（或省略），沙箱暂停后必须显式 `Sandbox.connect(sandbox_id=...)` 才能再用 —— 适合"等用户决定"的场景。

### 自动恢复后的 timeout 重置

每次自动恢复成功后，**空闲计时重置**，但超时时长不变。所以"恢复 → 短暂使用 → 再次空闲超时 → 再次暂停"的循环可以无缝持续。

### 何时算"活跃"

下列动作都会重置 idle 计时：

- 通过 SDK 调用：`sandbox.run_code(...)`、`sandbox.commands.run(...)`、`sandbox.files.read(...)` / `write(...)`。
- 通过 HTTP 直连沙箱内的服务（例如 `getHost()` 返回的 URL）。

请求在**开始**时和响应**结束**时各算一次活跃，中间的执行时间不算。因此单个请求若运行时间超过 `timeout`（例如 `timeout=300` 时执行 `commands.run("sleep 900")`），可能在执行途中被暂停。对这类调用，请在长请求运行期间定期（间隔小于 `timeout`）向沙箱发送轻量请求，或先用 `set_timeout(...)` 调大超时。

未配置 `auto_pause` / 不传 `lifecycle` 的沙箱默认行为是 `on_timeout="kill"`：空闲超过 `timeout` 秒后，平台会主动销毁该沙箱。这与 e2b `lifecycle.on_timeout="kill"` 语义一致。手动 `pause()` **不会取消** auto-kill：之后被暂停的沙箱，空闲仍超过 `timeout` 时一样会被销毁。若要保住暂停中的沙箱，请传 `timeout=NEVER_TIMEOUT`、省略 `timeout`（且服务端未设正数默认）、把 `timeout` 设得足够大，或通过定期活动刷新空闲计时。

### 端到端示例

平台提供两个**互为镜像**的端到端演示，对应 `on_timeout` 的两种取值：

- [`examples/code-sandbox-quickstart/auto-resume.py`](https://github.com/tencentcloud/CubeSandbox/blob/master/examples/code-sandbox-quickstart/auto-resume.py) —— `on_timeout="pause"` + `auto_resume=True`。创建沙箱、空闲触发**自动暂停**、再发请求触发**自动恢复**，最终对比"内核内存 + 文件系统"两层状态，验证全状态保留。
- [`examples/code-sandbox-quickstart/auto-kill.py`](https://github.com/tencentcloud/CubeSandbox/blob/master/examples/code-sandbox-quickstart/auto-kill.py) —— `on_timeout="kill"`（默认行为）。创建沙箱、空闲触发**自动销毁**、验证后续请求以 502「The sandbox was not found」快速失败、`Sandbox.list()` 不再返回该沙箱，并通过创建一个对照沙箱排除集群整体故障。

```bash
export CUBE_TEMPLATE_ID=<your-template>

# 自动暂停 + 自动恢复
python examples/code-sandbox-quickstart/auto-resume.py

# 自动销毁（不可恢复）
python examples/code-sandbox-quickstart/auto-kill.py
```

## 设计与运维要点

### 集群默认空闲超时（`default_timeout_insec`）

客户端不传 `timeout` 时，由 CubeMaster 读取 `CubeMaster/conf.yaml` 中的 `cubelet_conf.default_timeout_insec`（one-click 安装路径：`/usr/local/services/cubetoolbox/CubeMaster/conf.yaml`）。

| 配置值 | 客户端省略 `timeout` 时的效果 |
|--------|------------------------------|
| 未配置或 `<= 0` | **不设集群级空闲 TTL** —— 沙箱不会因空闲被自动回收 |
| 正整数 `N` | 默认空闲 **N 秒**后触发超时 |

仓库默认**不配置集群级空闲超时**（`default_timeout_insec: -1`）。若希望集群自动回收未显式传 `timeout` 的沙箱，可改为正数（例如 `300`）。修改后需重启 `cube-sandbox-cubemaster.service`。

同一段里的 `create_timeout_insec` 与空闲 TTL 无关，仅限制创建/调度 RPC 的截止时间。更多 CubeMaster 配置项见[服务管理 — CubeMaster 配置项](service-management.md#cubemaster-settings)。

- **暂停的状态保真度**：CPU 寄存器、进程内存、TCP 连接（无外部对端）、文件系统改动都会随快照保留；面向外部的连接（如 sandbox 主动建立的 outbound socket）会在暂停时断开，恢复后由应用层自行重连。
- **集群一致性**：自动暂停由 `cube-lifecycle-manager` 协调。Helm chart 与 Terraform 一键部署默认都是两个温备副本。两个副本都消费生命周期事件、发现 CubeProxy 并处理恢复回调，由 Redis 租约选出一个副本执行空闲扫描、销毁和过期注册清理。leader 故障切换后沙箱可能多一次 pause/resume，下次请求会照常 auto-resume（见 [Kubernetes FAQ](kubernetes/faq.md)）。每沙箱 Redis 状态转换与 CubeMaster lifecycle lock 共同串行化跨副本的有效暂停/恢复操作。
- **失败回退**：自动恢复 RPC 失败时，CubeProxy 直接对客户端返回 503 + `Retry-After`，不会让用户卡在长超时上；当沙箱已经被销毁（`killing` / `killed`），则返回 502（消息为 `The sandbox was not found`，与 E2B 对已销毁沙箱的回复一致），让客户端立即停止重试。
- **故障排查**：控制节点上执行 `docker logs cube-lifecycle-manager` 查看运行日志，关键事件包括 `create event applied`、`auto-paused sandbox`、`auto-resumed sandbox`、`timeout-killed sandbox`。每个 CubeProxy 副本额外提供 `GET http://<node-ip>:8082/admin/healthz`，其中 `heartbeat_last_pushed_ms` 表示该副本最近一次向 manager 上报心跳的时间戳。管理端口默认为 `8082`；由于 CubeProxy 使用主机网络，当该端口已被占用时可通过 `CUBE_PROXY_ADMIN_PORT` 覆盖。

### 跨 CubeMaster 副本的路由缓存（`sandbox_cache_ttl`）

每个 CubeMaster 副本都会缓存沙箱所在的节点。沙箱被迁到其他节点（跨节点 resume 或节点疏散）或被销毁时，会通知其他副本并在下一次请求生效；`common.sandbox_cache_ttl` 决定漏掉通知时最长的不一致时间。

| 场景 | 行为 |
|------|------|
| 沙箱在其他副本上被销毁 | 通知到达后，或最迟 `sandbox_cache_ttl` 后，`exec`、`info`、`update`、`timeout`、`refresh` 提示沙箱不存在 |
| 沙箱迁到其他节点（跨节点 resume 或节点疏散） | 通知到达后，或最迟 `sandbox_cache_ttl` 后，请求转向新节点；原节点已下线或不健康时，首个请求会重新读取路由而无需等缓存过期，刷新结果最多复用 5 秒 |
| resume 重写路由连续 3 次失败 | resume 接口返回错误，但沙箱已在新节点上运行；`sandbox:proxy` 保留 resume 之前的路由，直到后续被重写，因此重试若被调度到其他节点可能再创建一份实例。其他副本的缓存仍会过期，但这不会修正路由 |
| Redis 500ms 内无响应 | 路由读取暂停 5 秒；已缓存节点的沙箱继续使用该节点，其余提示沙箱不存在 |

`sandbox_cache_ttl` 默认 `1m`；小于 `1s` 的值会被提升为 `1s`；负值关闭过期，此时只靠通知和 2 小时的整体缓存重置收敛。`cube_route_resolve_total{mode,outcome}` 反映路由解析情况；`cube_route_events_total{direction="publish",result="queue_full"|"error"}` 统计未能投递的通知。后者应配置告警：通知丢失后，各副本只能靠 `sandbox_cache_ttl` 收敛。

### 暂停资源释放与节点调度配额

沙箱暂停后，其 CPU 和内存在物理上已被回收——但在默认情况下，节点资源计账仍然将暂停中（`paused`/`pausing`）的沙箱视为"已占用"调度配额。这意味着：即使大量闲置沙箱被暂停，宿主机上仍然没有"空位"来创建新沙箱。

为了解决这个问题，Cube 提供了一个**节点级调节旋钮** `host.quota.paused_resource_release_ratio`（在 `Cubelet/config/config.toml` 中配置），值域 `[0, 1]`，默认 `0`：

| 值 | 行为 | 适用场景 |
|---|---|---|
| `0.0` | 暂停沙箱保留完整配额（与旧版本行为一致）。恢复始终有保障，不会因资源不足被拒绝。 | 对可用性要求极高、不希望恢复失败的场景 |
| `1.0` | 暂停沙箱的 CPU/内存配额**全部释放**给调度器。恢复变为尽力而为——节点资源不足时恢复会被拒绝。 | 追求最大化部署密度、允许恢复偶尔失败的场景 |
| `0 < r < 1` | 释放 `r` 比例，保留 `(1-r)` 作为余量。保留的配额仍会计入调度器的 CPU/内存使用量，因此**暂停密集的节点会被自然降权**，调度器不会在已有大量暂停沙箱的节点上继续堆积新沙箱。 | 需要在可用性和高利用率之间做折中的场景 |

**配置示例**：

```toml
# Cubelet/config/config.toml
[host.quota]
paused_resource_release_ratio = 0.5   # 释放一半，保留一半
```

**恢复准入检查**：

当 `ratio > 0` 时，恢复操作会触发**本地实时准入检查**——如果节点当前无法容纳该沙箱释放出去的资源量，恢复会被拒绝：

```
resume rejected by paused_resource_release_ratio policy: need 1024MB > quota 512MB
```

拒绝信息通过以下链路透传给客户端：`Cubelet (130409 Conflict)` → `CubeAPI (HTTP 409)` → `WebUI（显示容量诊断）`。409 是可重试的状态码——当其他沙箱被销毁或暂停、节点资源释放后，恢复可以重新尝试。

**注意事项**：

- 磁盘和 MvmNum **不受 ratio 影响**——暂停快照始终占用存储空间，沙箱对象始终存在。
- `ratio=0` 是零值安全的默认值：如果从未配置过此项，行为与旧版本完全一致，升级不会产生意外。
- 此项为**节点级配置**，不同节点可以设置不同的比值，灵活应对异构硬件或分池部署的需求。
- 当节点上一大批沙箱同时被唤醒、单节点无法承载时，控制面会返回 409 并给出具体配额数字。使用共享后端时，调度器可以回退到其他兼容节点——具体条件见[跨机迁移](./cross-node-snapshot/requirements.md)。

## 进程退出后的重启

创建沙箱时可以带 `restartPolicy`。语义和 Kubernetes 的 `restartPolicy` 一样：重启由沙箱主进程（主容器的 init 进程）退出或存活探针失败触发，单位是整台沙箱（一台 microVM），不是沙箱里的某个进程。

| 取值 | 行为 |
|------|------|
| `Never`（默认） | 退出后不重启 |
| `OnFailure` | 非 0 退出、OOM、沙箱崩溃，或存活探针失败时重启 |
| `Always` | 任何退出都重启，包括正常退出；存活探针失败也会重启 |

### 退避与重启上限

重启会保留磁盘、网络、卷与宿主目录挂载，以及沙箱 ID，再冷启动一次；内存不保留。

连续失败从 10 秒开始退避，每次加倍，最长 300 秒；运行满 10 分钟视为稳定，重启计数清零。「稳定」从当前这次运行开始运行的时刻起算——即沙箱被创建、重启成功或从暂停中恢复的时刻。**失败**的重启尝试不会重置这个计时，因此崩溃循环无法给自己续命。稳定窗口一到，节点就会执行清零，不需要等到下一次退出。重启次数上限由 `restartBackoff.maxRestarts` 控制，默认 `0` 表示不限；集群可以用 `cubelet_conf.max_restarts_cap` 设全局上限，配置后，`0`（不限）也会被收紧到该值。达到上限后不再重启，沙箱不再自动拉起，但仍计入节点 `MvmNum` 配额，直到空闲超时或被显式销毁。重启 Cubelet 也不会让已达到上限的沙箱复活：稳定期重置只负责归还重试额度，不会代替策略去启动一个已经放弃的沙箱。

### 存活探针

存活探针写在创建请求里。没有探针、且镜像带 envd（暴露 `49983`）时，节点会默认请求 `GET /health`。没有 envd 的镜像不会被探测，避免误重启。`Never` 配存活探针会被拒绝，返回 HTTP 400：探测永远不可能触发重启，只会把沙箱杀掉。

下面的创建请求片段会检查 `8080` 端口上的 `GET /health`。连续失败三次后，
CubeSandbox 会按照 `OnFailure` 策略冷重启整个沙箱：

```json
{
  "restartPolicy": "OnFailure",
  "restartBackoff": {
    "initialIntervalSecond": 10,
    "multiplier": 2,
    "maxIntervalSecond": 300,
    "maxRestarts": 5
  },
  "livenessProbe": {
    "httpGet": {
      "path": "/health",
      "port": 8080
    },
    "initialDelaySecond": 30,
    "periodSecond": 10,
    "probeTimeoutSecond": 1,
    "failureThreshold": 3
  }
}
```

如需 TCP 探测，可将 `httpGet` 替换为 `tcpSocket`；两种探测类型只能配置一种：

```json
{
  "restartPolicy": "Always",
  "livenessProbe": {
    "tcpSocket": {
      "port": 8080
    },
    "periodSecond": 10,
    "failureThreshold": 3
  }
}
```

探针时间的单位均为秒。未填写或填写非正数时，默认启动延迟为 30 秒、检查周期为
10 秒、单次超时为 1 秒、连续失败阈值为 3 次。

### 查询重启状态

`GET /sandboxes/<id>` 和列表接口会返回 `restartStatus`，它是 `state` 之外的独立对象：`state` 回答"沙箱在生命周期哪一站"，`restartStatus` 回答"重启状态机走到哪、为什么停下"。容器自行退出后，`state` 只会报 `unknown`，只有靠这个对象才能分清正常退出、崩溃和放弃重启。

它不改变 `state`，只在策略为 `OnFailure` / `Always`、或沙箱发生过退出时出现；默认 `Never` 且从未退出过的沙箱没有它。

`restartState` 的取值如下（首字母大写，和 `state` 的小写枚举不是一套）。表中的"主进程"指主容器的 init 进程：

| 取值 | 含义 |
|------|------|
| `Running` | 重启状态机空闲：创建成功或最近一次重启成功。**不代表沙箱正在运行**，是否在运行看 `state` |
| `Restarting` | 正在重建：销毁旧 VM，再冷启动新 VM |
| `BackOff` | 已退出，等待退避结束；`nextRestartAt` 是下次尝试时间 |
| `GaveUp` | 达到 `maxRestarts`，或重建/销毁遇到不可恢复的失败（包括保留的根盘经 `e2fsck` 仍无法修到干净），不再重试 |
| `Succeeded` | 主进程正常退出（退出码 0），策略决定不重启（`Never`，或 `OnFailure` 且退出码为 0） |
| `Failed` | 主进程异常退出，策略决定不重启（`Never` 下的任何失败） |

`Restarting`、`BackOff` 是重启流程中的瞬时态；`GaveUp`、`Succeeded`、`Failed` 是终态，不会再自动拉起。`Always` 不会停在 `Succeeded` / `Failed`：它会一直重启；如果设了 `maxRestarts`，达到上限后进入 `GaveUp`。

这两个瞬时态期间不会自动暂停；但空闲超时照常生效，重启操作也不会重置空闲计时（空闲按[客户端活动](#何时算-活跃)计算）。对象里还有 `restartCount`、`lastExitCode`、`lastExitReason`、`lastRestartAt` 等字段，可用于定位退出原因。

暂停不算一次重启：`pause()` 后恢复会保留 `restartCount` 与退出诊断信息，退避间隔也从该计数继续计算。只有稳定期重置才会清零它，因此已经达到 `maxRestarts` 的沙箱即便中间暂停再恢复，下一次退出后仍会停止重启。

**`errorReason` 与 `restartStatus.lastExitReason` 的区别**：

- `errorReason`（仅详情接口）反映主容器**当前**保存的异常或退出原因；宿主机断电这类未产生退出事件的场景下可能为空。
- `restartStatus.lastExitReason` 反映重启管理器记录的**最近一次触发重启决策的原因**（包括存活探针失败 `LivenessProbeFailed`、宿主机断电 `SandboxCrashed` 等）。排查重启过程时以 `restartStatus` 为准。

### 宿主机宕机与 Cubelet 重启后的恢复

宿主机断电、内核崩溃或其他导致整机重启的故障不会留下退出事件：容器运行时状态在 tmpfs 上，随机器一起消失，沙箱来不及记录自己是怎么结束的。Cubelet 启动时会重新读取每个沙箱的真实状态，并按下列规则决定是否拉起：

| 恢复时看到的状态 | 判定 | 结果 |
|---|---|---|
| 找不到容器或 task，且此前没有记录过退出 | **`SandboxCrashed`**（`lastExitCode` 为 `0`） | `OnFailure`、`Always` 按退避策略冷重启；`Never` 不重启 |
| task 处于停止状态，带真实退出码 | 按真实退出码判定：`0` 为 `Completed`，非 0 为 `Error` | `OnFailure` 只在非 0 时重启；退出码与原因会写入 `restartStatus` |
| 崩溃前已因存活探针失败、OOM 等进入退避 | 沿用那条记录的原因 | 继续按原退避与 `maxRestarts` 计数重试 |

宿主机宕机按崩溃处理，因此**断电重启不会让 `OnFailure` 沙箱停在 `Succeeded`**；`restartStatus.lastExitReason` 会记录 `"SandboxCrashed"`。

Cubelet 自身重启（不是宿主机宕机）时，VM 通常仍在运行，恢复只重挂存活探针，不改变任何状态。若 VM 恰好在 Cubelet 停止期间正常退出（退出码 0），`OnFailure` 仍按真实退出码判为 `Completed` 并进入 `Succeeded`，不会误重启；若它以非 0 退出，则按真实退出码重启。上一次运行留下的 `lastExitCode` / `lastExitReason` 只用于展示诊断信息，不参与本次判定。

以下情况一律不会被自动拉起：`Never`、暂停中的沙箱、已进入终态（`GaveUp`、`Succeeded`、`Failed`）的沙箱，以及正在被删除的沙箱。

大批量沙箱同时恢复时，节点按固定并发上限分批重建（默认 16，远低于节点自身的创建/销毁并发上限），其余沙箱保持 `BackOff` 排队。排队期间不消耗 `maxRestarts`：被节点并发限制拒绝的尝试不算一次重启失败。

## 下一步

- [模板概览](./templates.md) —— 沙箱基于模板启动，模板的构建过程也会影响首次冷启动开销。
- [快速开始](./quickstart.md) —— 完整跑通"创建沙箱 → 执行代码 → 销毁"的最短路径。
- 上游参考：[e2b · Sandbox lifecycle](https://e2b.dev/docs/sandbox)、[e2b · Auto-resume](https://e2b.dev/docs/sandbox/auto-resume)。
