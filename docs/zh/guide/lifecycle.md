# 沙箱生命周期

沙箱（Sandbox）是 CubeSandbox 的核心运行单元。本页介绍沙箱有哪些生命周期状态、状态之间如何切换、哪些用户操作或平台策略会触发状态变化，以及自动暂停/恢复与进程崩溃重启的使用方式。

> 本页 SDK 形态与 [E2B](https://e2b.dev/docs/sandbox) 保持一致，便于已有 E2B 用户直接迁移。

---

## 一、沙箱有哪些状态

### 1. API 返回的 4 种状态（`state`）

调用 `GET /sandboxes/<id>` 或列表接口时，沙箱的 `state` 字段会返回以下 4 个值之一：

| 状态 | 含义 | 资源占用 | 能否直接执行代码 |
| --- | --- | --- | --- |
| `running` | 正在运行，可以正常接收请求与执行代码 | 占用 CPU、内存、磁盘 | 可以 |
| `pausing` | 正在暂停（冻结 VM 并落盘快照的瞬时态） | 过渡中 | 不可以 |
| `paused` | 已暂停，VM 内存与磁盘完整保存为快照 | **释放物理 CPU 与内存**，仅占快照存储 | 不可以，需先恢复 |
| `unknown` | 无法归入上述三类：沙箱仍在启动、主容器已退出，或节点暂时无法读取状态 | 视具体情况而定 | 需进一步判断 |

> **列表查询与 `pausing`**：E2B 协议没有 `pausing` 状态，因此 `Sandbox.list()` 默认会把 `pausing` 折叠显示为 `paused`；仅在显式按 `state=pausing` 过滤时单独展示。

### 2. 另外两个生命周期阶段

除了上述 4 个查询枚举外，沙箱在实际流转中还会经历两个重要阶段：

- **恢复中（Resuming）**：从快照重建并恢复运行态的瞬时过程（不是 `state` 枚举值）。期间若并发调用连接、查询或同步删除，可能返回 `HTTP 503`。请按 `Retry-After` 响应头指定的时间等待后再重试。
- **已销毁（Terminated）**：被显式删除或超时回收后的最终状态。沙箱与快照会被彻底清理，**不可恢复**，之后查询将返回 `404 Not Found`。

### 3. 如何判断 `unknown` 的真实原因

`unknown` 并不等于“已经死了”——启动中、容器退出、节点失联都会落在这个值里。可以通过两种方式区分：

1. **查看 `GET /sandboxes/<id>` 返回的 `errorReason`**（CubeSandbox 扩展字段，正常运行时省略）：

   | `errorReason` | 含义 |
   | --- | --- |
   | `Completed` | 主进程正常退出（退出码 `0`） |
   | `Error` | 主进程异常退出（非零退出码或被信号终止） |
   | `OOMKilled` | 因内存不足被终止 |
   | `SandboxCrashed` | 沙箱运行时异常中断 |
   | `PauseFailed` | 暂停失败（沙箱可能仍在运行） |

   如果启用了自动重启，还可结合 `restartStatus` 查看重启状态机进度（详见[第四节](#四、进程退出后的自动重启)）。
2. **调用 `POST /sandboxes/<id>/connect`**：主容器已经退出时会直接返回 **`HTTP 409`**（`... is not connectable in state 'stopped'`），表示不可恢复；仍在启动或暂时可读失败时仍可正常连接。

---

## 二、状态如何切换：流转图与触发动作

### 状态流转图

```mermaid
stateDiagram-v2
    [*] --> running : Sandbox.create()

    running --> pausing : sandbox.pause()<br/>或 空闲超时 (on_timeout="pause")
    pausing --> paused : 快照保存完成

    paused --> running : Sandbox.connect()<br/>或 新请求到达 (auto_resume=True)

    running --> unknown : 主进程退出 / OOM / 存活探针失败
    unknown --> running : 自动重启成功<br/>(restartPolicy=OnFailure/Always)

    running --> [*] : sandbox.kill() / DELETE<br/>或 空闲超时 (on_timeout="kill")
    paused --> [*] : sandbox.kill() / DELETE<br/>(直接清理快照，不唤醒 VM)
    unknown --> [*] : sandbox.kill() / DELETE
```

### 哪些实际动作会切换状态

下表按“用户主动操作”、“平台自动策略”和“沙箱内部异常”三类，汇总所有会引发状态变化（或影响下一次切换）的动作：

| 触发来源 | 实际动作 | 状态变化 | 关键说明 |
| --- | --- | --- | --- |
| **用户操作** | `Sandbox.create()` | `无 → running` | 基于模板创建并启动沙箱 |
| **用户操作** | `sandbox.pause()` | `running → pausing → paused` | 主动制作快照并释放算力；存在未关闭的 `exec` 会话时会被拒，沙箱保持 `running` |
| **用户操作** | `Sandbox.connect()` / `resume()` | `paused → (恢复中) → running` | 从快照恢复运行；对已在 `running` 的沙箱调用 `connect()` 不会重建，仅可续期超时 |
| **用户操作** | `sandbox.set_timeout()` / `refresh()` | 保持 `running` | 修改空闲超时截止时间；设为 `0` 会立即成为到期候选（不直接同步销毁） |
| **用户操作** | `sandbox.kill()` / `DELETE` | `running / paused / unknown → 已销毁` | 不可逆；删除 `paused` 沙箱直接清理快照，**不会**先唤醒 VM |
| **平台自动** | 空闲超时 + `on_timeout="kill"`（默认） | `running → 已销毁` | **仅对 `running` 生效**；手动或自动暂停后的沙箱不会被超时删除 |
| **平台自动** | 空闲超时 + `on_timeout="pause"` | `running → pausing → paused` | 空闲到期后自动制作快照挂起 |
| **平台自动** | 业务请求到达 + `auto_resume=True` | `paused → (恢复中) → running` | 已鉴权流量透明唤醒，唤醒成功后重置空闲计时 |
| **内部异常** | 主进程退出 / OOM / 存活探针失败 | `running → unknown` | 默认不重启；若配置 `OnFailure` / `Always` 会按退避冷重启回到 `running` |

---

## 三、常用操作与超时机制

### 1. 创建与查询

```python
from cubesandbox import Sandbox

# 创建沙箱：空闲 60 秒后自动销毁（默认 on_timeout="kill"）
sandbox = Sandbox.create(
    template="<your-template-id>",
    timeout=60,  # 单位：秒
)

info = sandbox.get_info()
print(info["sandboxID"], info["state"])

# 列出沙箱（默认返回 running 和 paused/pausing）
for sb in Sandbox.list():
    print(sb["sandboxID"], sb["state"])
```

`Sandbox.create()` 核心参数：

| 参数 | 说明 |
| --- | --- |
| `template` | 模板 ID；不传时读取环境变量 `CUBE_TEMPLATE_ID` |
| `timeout` | 空闲超时（秒），具体取值规则见[超时管理、自动暂停与自动恢复](#_4-超时管理、自动暂停与自动恢复) |
| `lifecycle` | 超时后行为与自动唤醒策略，见[超时管理、自动暂停与自动恢复](#_4-超时管理、自动暂停与自动恢复) |
| `metadata` | 自定义键值对，可在列表和详情接口中读出 |
| `env_vars` | 注入沙箱进程的环境变量 |
| `allow_internet_access` / `network` | 公网开关与细粒度出站网络策略 |
| `cpu_count` / `memory_mb` / `rootfs_size` | 按需覆写 CPU（毫核）、内存（MiB）与可写 rootfs 大小，详见[动态调整 CPU、内存与 Rootfs](./dynamic-cpu-memory-resize.md) |

> 详情接口同时会回显 `lifecycle`、`allowInternetAccess` 与 `network`（出于安全考虑，可能含密钥的 egress 规则本身不会回显，仅用 `"rulesPresent": true` 表示存在规则）。

### 2. 手动暂停与恢复

```python
sandbox.pause()  # 保存快照，释放 CPU / 内存
# ...
sandbox = Sandbox.connect(sandbox.sandbox_id, timeout=300)  # 恢复并更新超时
sandbox.run_code("print('back!')")
```

- **状态保留范围**：CPU 寄存器、进程内存、文件系统改动与无外部对端的本地连接均完整保留；**沙箱主动建立的对外出站 TCP 连接在暂停时会断开**，恢复后需应用层重连。
- **阻塞暂停的情况**：若沙箱内仍有未关闭的 `cubecli exec` 或交互式会话，暂停会被拒绝，但沙箱保持 `running`（不会变异常）；会话结束后可再次暂停（自动暂停也会自动重试）。
- **`connect(timeout=...)` 续期规则**：既可恢复 `paused` 沙箱，也可连接 `running` 沙箱。对已运行的沙箱传入正数 `N` 时，会按 `max(当前剩余超时, N)` 从当前时刻重新续期（**只延长不缩短**；如需主动缩短请调用 `set_timeout()`）。传 `None` 保持不变，传 `-1` 设为永不超时，传 `0` 或 `< -1` 返回 `400`。
- **并发冲突处理**：若另一项暂停/恢复/删除操作仍在进行，连接会返回 `HTTP 503` + `Retry-After: 2`；如果并发请求已完成恢复，`connect()` 直接返回连接信息，而已弃用的 `POST /sandboxes/<id>/resume` 会返回 `409`。

> 跨计算节点恢复（使用 Cubestor / JuiceFS 共享后端）详见[跨机迁移](./cross-node-snapshot/requirements.md)。

### 3. 显式销毁

```python
sandbox.kill()
```

- **不可逆**：即使配置了 `on_timeout="pause"`，调用 `kill()` 也会立即终止沙箱并删除快照。
- **删除 `paused` 沙箱不唤醒 VM**：控制面直接清理快照和元数据，不触发 `resumed` 事件，也不占用节点恢复配额。

`DELETE /sandboxes/{sandboxID}` 支持可选的查询参数 `sync`，仅接受小写的 `true` 和 `false`。传入其他值时，CubeAPI 返回 `400 Bad Request`，不会发起删除。

- 省略 `sync` 或传入 `sync=true` 时，CubeAPI 会等待删除完成，成功后返回 `204 No Content`。
- 使用 `DELETE /sandboxes/{sandboxID}?sync=false` 请求异步删除。CubeMaster 受理后，CubeAPI 返回 `202 Accepted`，响应体为空。此时资源可能仍在清理，后续清理也可能失败。受理前发生的错误（如 `404 Not Found`）仍会返回给调用方。

收到 `202` 后，`GET /sandboxes/{sandboxID}` 仍可能短暂返回 `200`。要**确认删除完成**，可设置超时时间，轮询同一沙箱 ID 直至返回 `404 Not Found`。如果已订阅 [`sandbox.lifecycle.killed` Webhook](./webhooks.md)，也可通过该事件确认删除完成。

CubeAPI 在同步删除完成时记录 `sandbox.deleted`，在 CubeMaster 受理异步删除请求时记录 `sandbox.delete_accepted`。跟踪删除请求的告警规则应覆盖这两种审计事件。

#### 重试同步删除

如果上一次恢复仍在回滚，重试恢复会返回 `503` 和 `Retry-After: 2`。同步 `DELETE` 会等待清理，若在请求时限内清理完成，则继续删除沙箱。否则，清理会在后台继续。

若 `DELETE` 返回 `503 Service Unavailable`，请至少等待 `Retry-After` 响应头指定的秒数再重试。等待时间取决于 CubeMaster 返回的错误。

- 生命周期冲突（`130490`）或回滚尚未完成（`130600`）时，返回 `Retry-After: 2`。
- 恢复失败（`130589`）时，返回 `Retry-After: 5`。

### 4. 超时管理、自动暂停与自动恢复

适合“交互一下 → 空闲等待 → 再次交互”的 AI Agent 场景，由平台根据空闲时间自动销毁或自动暂停/唤醒，显著降低算力成本：

```python
sandbox = Sandbox.create(
    template="<your-template-id>",
    timeout=300,                 # 空闲 5 分钟后触发 on_timeout
    lifecycle={
        "on_timeout": "pause",   # 超时后暂停（默认为 "kill" 销毁）
        "auto_resume": True,     # 暂停后收到新请求时透明恢复
    },
)
```

timeout 指定沙箱的空闲超时时间，单位为秒（E2B 的 timeoutMs 为毫秒）。

- 不传时使用集群默认空闲超时配置，默认为 -1
- 传入正整数 N 表示空闲 N 秒后触发 on_timeout
- 传入 -1（NEVER_TIMEOUT）表示永不超时
- 传入 0 表示立即进入超时判定流程，而非同步销毁沙箱

> 集群默认超时时间可修改 CubeMaster 配置文件，详见[集群默认空闲超时](#集群默认空闲超时-default-timeout-insec)。

### 重置超时时间

Cube 会根据**转发到沙箱映射端口的入站 TCP 流量**来更新沙箱的最近活跃时间

| 操作 | 是否重置空闲计时 |
|---|---|
| 执行命令 commands.run() | ✅ |
| 执行代码 run_code() | ✅ |
| 上传、下载文件 | ✅ |
| 访问沙箱暴露的 Web 服务 | ✅ |
| 查询沙箱信息 get_info() | ❌ |
| 沙箱内部持续进行 CPU 计算 | ❌ |
| 沙箱主动访问外部 API | ❌ |

请注意，**沙箱内部的 CPU 活动不会重置空闲计时**，因为 Cube 无法判断是空闲的 CPU 运转还是实际的计算任务。

> 对于这种长任务，可以在提交任务前调用 `sb.set_timeout()` 调整超时时间。

### 超时后的沙箱处理

**默认情况下，运行中的沙箱空闲超时后会被销毁。**`on_timeout` 决定沙箱空闲超时后如何处理。

- **`"kill"`（默认）** 会销毁沙箱，释放资源。
- **`"pause"`** 会保存快照并暂停沙箱。

空闲超时只对运行中的沙箱生效。无论是手动暂停还是超时自动暂停，沙箱在暂停期间都不会因空闲超时被销毁。

#### 暂停后如何恢复？

`auto_resume` 决定新请求能否自动唤醒已暂停的沙箱。它无法恢复已销毁的沙箱。

- 设为 **`False`（默认）** 时，普通请求不会唤醒沙箱，需要主动恢复。
- 设为 **`True`** 时，收到通过鉴权的请求后，沙箱会自动恢复，空闲计时也会重新开始。

> 自动唤醒时，未通过鉴权的请求会收到 `403`。如果 CubeMaster 确认沙箱无法恢复，CubeProxy 会返回 `502`。如果 CubeMaster 繁忙，CubeProxy 会返回 `503` 和 `Retry-After: 2`，客户端可在 2 秒后重试。

可运行仓库内示例体验：
- 自动暂停 + 自动恢复：[`examples/code-sandbox-quickstart/auto-resume.py`](https://github.com/tencentcloud/CubeSandbox/blob/master/examples/code-sandbox-quickstart/auto-resume.py)
- 自动销毁：[`examples/code-sandbox-quickstart/auto-kill.py`](https://github.com/tencentcloud/CubeSandbox/blob/master/examples/code-sandbox-quickstart/auto-kill.py)
- 手动暂停与恢复：[`examples/code-sandbox-quickstart/pause.py`](https://github.com/tencentcloud/CubeSandbox/blob/master/examples/code-sandbox-quickstart/pause.py)

---

## 四、进程退出后的自动重启

创建沙箱时可通过 `restartPolicy` 配置进程退出或存活探针失败后的自动重启（语义对齐 Kubernetes）。重启粒度是**整台 microVM**：保留磁盘、网络、卷挂载与沙箱 ID，以冷启动方式重建（内存不保留）。

| `restartPolicy` | 触发重启的条件 |
| --- | --- |
| `Never`（默认） | 从不重启（不能配置存活探针，否则返回 `400`） |
| `OnFailure` | 主进程非 0 退出、OOM、沙箱崩溃，或存活探针失败 |
| `Always` | 任何退出（含退出码 `0`）或存活探针失败 |

### 退避与存活探针示例

连续失败从 `10s` 开始指数退避（默认翻倍，上限 `300s`），稳定运行满 **10 分钟**后重启计数自动清零。达到 `maxRestarts` 上限（默认 `0` 不限；服务端可用 `cubelet_conf.max_restarts_cap` 设全局上限）后停止自动拉起。

若未显式配置探针且镜像暴露了 `envd`（端口 `49983`），节点会默认探测 `GET /health`；自定义探针支持 `httpGet` 或 `tcpSocket`（二选一）：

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
    "httpGet": { "path": "/health", "port": 8080 },
    "initialDelaySecond": 30,
    "periodSecond": 10,
    "probeTimeoutSecond": 1,
    "failureThreshold": 3
  }
}
```

> 探针参数单位均为秒；未填或非正数时默认值为：启动延迟 `30s`、周期 `10s`、超时 `1s`、连续失败阈值 `3` 次。

### 查询重启状态（`restartStatus`）

当策略为 `OnFailure`/`Always` 或沙箱发生过退出时，列表与详情接口会返回独立的 `restartStatus` 对象（不改变 `state`），其中的 `restartState` 取值如下：

| `restartState` | 含义 |
| --- | --- |
| `Running` | 重启状态机空闲（创建或最近一次重启成功；沙箱当前是否在运行仍以 `state` 为准） |
| `Restarting` | 正在销毁旧 VM 并冷启动新 VM（瞬时态） |
| `BackOff` | 已退出，正在等待退避到期，见 `nextRestartAt`（瞬时态） |
| `GaveUp` | 达到 `maxRestarts` 或遇到不可恢复的磁盘/重建错误，不再重试（终态） |
| `Succeeded` | 主进程正常退出（码 `0`），按策略不重启（终态） |
| `Failed` | 主进程异常退出，按策略不重启（终态） |

关键补充：
- **`errorReason` vs `restartStatus.lastExitReason`**：排查重启过程时以 `restartStatus.lastExitReason` 为准（涵盖存活探针失败 `LivenessProbeFailed`、宿主机断电 `SandboxCrashed` 等）。
- **与暂停/超时的关系**：`Restarting`/`BackOff` 期间不会自动暂停，但空闲超时照常计算；手动暂停再恢复**不会**清零 `restartCount`。
- **宿主机宕机与 Cubelet 重启**：宿主机异常断电后重启，未记录退出事件的沙箱会按 `SandboxCrashed` 判定（确保 `OnFailure` 沙箱能按退避拉起，而非误判为 `Succeeded`）；仅 Cubelet 进程重启时，运行中的 VM 保持不变，仅重新挂载探针。

---

## 五、集群运维要点

### 集群默认空闲超时（`default_timeout_insec`）

客户端未传 `timeout` 时，CubeMaster 使用 `CubeMaster/conf.yaml` 中的 `cubelet_conf.default_timeout_insec`（一键部署路径：`/usr/local/services/cubetoolbox/CubeMaster/conf.yaml`）：

| 配置值 | 客户端省略 `timeout` 时的效果 |
| --- | --- |
| 未配置或 `<= 0`（默认 `-1`） | 不设集群默认空闲超时，沙箱不会因空闲被自动回收 |
| 正整数 `N` | 默认空闲 **N 秒**后触发超时 |

修改后需重启 CubeMaster 生效。同一配置段中的 `create_timeout_insec` 仅限制创建调度 RPC 超时，与空闲 TTL 无关。更多配置见[服务管理](service-management.md#cubemaster-settings)。

### 暂停资源释放比例（`paused_resource_release_ratio`）

沙箱暂停后物理 CPU/内存已释放，`paused_resource_release_ratio` 控制将多大比例的调度配额释放回调度器（值域 `[0, 1]`）：

- **启用共享存储的全新部署**（Helm 或 One-Click 启用 Cubestor / JuiceFS）：CubeOps 首次启动会自动将集群默认比例初始化为 **`1.0`**，释放暂停沙箱配额并在原节点满载时自然触发跨机恢复。
- **纯本地 XFS 或存量老集群升级**：默认保持 **`0.0`**（`helm upgrade` 通过 `lookup` 识别存量 `cube-ops` Deployment，One-Click 升级默认钉死为 `0`，CubeOps 同时以数据库已有注册节点或哨兵行兜底）。若在禁用 `lookup` 的离线 GitOps（如 ArgoCD）下升级零节点老集群，可显式设置 `cubeOps.defaultPausedReleaseRatio: "0"` 锁定。

可通过 `cubeopscli` 在集群级或单节点级在线热更新（无需重启）：

```bash
# 设置集群默认（通过 ops-agent 自动下发到继承节点）
cubeopscli -a <cubeops-ip> -p 3010 cluster quota-defaults set 0.5 --operator <名字>

# 单节点覆盖（未纳管节点也可直接修改 Cubelet/dynamicconf/conf.yaml 的 host.quota.paused_resource_release_ratio）
cubeopscli -a <cubeops-ip> -p 3010 node quota set <node-id> --paused-ratio 0.5 --operator <名字>
```

| 取值 | 行为 | 适用场景 |
| --- | --- | --- |
| `0.0` | 保留全部配额，恢复有保障 | 纯本地 XFS、单机部署或可用性优先、不允许恢复被拒的场景 |
| `1.0` | 全部释放给调度器，恢复按余量尽力而为（共享存储下自动跨机回退） | 共享存储集群（全新安装默认）与追求最高密度的场景 |
| `0 < r < 1` | 释放 `r` 比例并保留 `1-r` 余量，暂停多的节点会被自然降权 | 平衡密度与原节点恢复成功率 |

当 `ratio > 0` 且节点剩余容量不足以容纳恢复沙箱时，恢复会返回 **`HTTP 409`**（可重试，或在使用共享存储后端时由调度器回退到其他兼容节点）。磁盘配额与 `MvmNum` 不受此参数影响。

---

## 下一步

- [生命周期 Webhook](./webhooks.md) —— 实时订阅沙箱创建、暂停、恢复、更新与销毁事件。
- [模板概览](./templates.md) —— 了解沙箱启动所依赖的模板体系。
- [快速开始](./quickstart.md) —— 跑通“创建沙箱 → 执行代码 → 销毁”的完整示例。
