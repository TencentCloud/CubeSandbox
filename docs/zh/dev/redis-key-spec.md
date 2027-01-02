# Redis Key 命名规范

> 适用范围：CubeOps、CubeMaster、CubeProxy 共享的 Redis 实例；CubeAPI 未来接入时亦须遵循本规范。

## 1. 概述

CubeSandbox 多个服务（CubeOps、CubeMaster、CubeProxy，以及未来可能接入的 CubeAPI）共用同一 Redis 实例。为避免 key 碰撞、误删、误覆盖，以及便于 `SCAN` 治理与审计，所有 Redis key 必须遵循统一的命名空间约定。

**核心原则**：

- 禁止裸实体 ID 直接作为顶层 key。
- 所有 key 须经各服务统一的 **key 构造模块**生成，禁止散落字面量拼接。
- 跨服务共享的数据使用 `shared` 命名空间，变更须多端协同。

## 2. 命名格式

```
cube:{ver}:{scope}:{resource}[:{sub}...]:{id}
```

| 段 | 说明 | 取值 |
| --- | --- | --- |
| `cube` | 固定产品前缀，杜绝与第三方 key 碰撞 | 常量 `cube` |
| `ver` | schema 版本；value 结构发生**破坏性**变更时升版 | 当前 `v1` |
| `scope` | 归属命名空间（按 key 的归属/共享关系，而非编程语言） | 见 §3 |
| `resource[:sub]` | 业务实体，全小写，冒号分段 | 如 `node:metric`、`instance:info` |
| `id` | 实体 ID（sandboxID、nodeID、taskID 等） | 禁止省略 |

**示例**：`cube:v1:shared:sandbox:proxy:7c8fbcd45ffe450fb8f7fb223ad45507`

## 3. Scope 枚举

| scope | 含义 | 读写方 |
| --- | --- | --- |
| `master` | CubeMaster 私有数据 | 仅 CubeMaster |
| `proxy` | CubeProxy 私有数据 | 仅 CubeProxy |
| `api` | CubeAPI 私有数据（预留） | 仅 CubeAPI |
| `shared` | 跨服务共享契约 | 多个服务协同读写 |

`shared` 下的 key 是跨服务契约：新增、改名或变更数据结构时，**所有读写方必须同步变更**，不得单方面修改。

## 4. 强制规则

1. **集中构造**：CubeMaster 使用 [`CubeMaster/pkg/base/rediskey/rediskey.go`](https://github.com/tencentcloud/CubeSandbox/blob/master/CubeMaster/pkg/base/rediskey/rediskey.go)；CubeProxy 使用 [`CubeProxy/lua/redis_keys.lua`](https://github.com/tencentcloud/CubeSandbox/blob/master/CubeProxy/lua/redis_keys.lua)。新增 key 时先在这两处（或 CubeAPI 对应模块）注册构造函数，再在业务代码中调用。
2. **TTL 显式声明**：缓存类 key 必须设置 TTL；生命周期由业务显式 `DEL` 管理的 key（如沙箱路由）默认不设 TTL，仅在具备续期路径或 TTL 大于实体最大存活时间时才可启用兜底 TTL。
3. **保留语义段**（新增锁、幂等等 key 时沿用）：
   - 分布式锁：`cube:v1:{scope}:lock:{resource}:{id}`
   - 幂等键：`cube:v1:{scope}:idemp:{resource}:{id}`
4. **治理友好**：同类 key 必须可用 `SCAN cube:v1:{scope}:{resource}:*` 枚举；禁止把可变 ID 嵌入前缀中间导致无法批量匹配。
5. **版本演进**：仅当 value 的数据结构发生破坏性变化时升 `ver`；新增 Hash field、扩展字段不升版。
6. **ID 安全**：`id` 段不得包含未转义的 `:`；构造前应对实体 ID 做格式校验，防止 key 注入导致越权读取。

## 5. 已注册 Key 清单

以下为当前系统中已注册的标准 key（`v1`）。新增业务 key 须在本节补充登记。

| 业务含义 | Key 模式 | 数据结构 | scope | 写入方 | 读取方 | TTL |
| --- | --- | --- | --- | --- | --- | --- |
| 节点资源指标 | `cube:v1:master:node:metric:{nodeID}` | Hash | master | CubeMaster | CubeMaster | 刷新式（心跳续期，默认 600s） |
| 节点实时地址表 | `cube:v1:shared:node:endpoint` | Hash | shared | CubeOps | CubeProxy | 无（注册/心跳 `HSET`，节点删除 `HDEL`） |
| 沙箱代理路由 | `cube:v1:shared:sandbox:proxy:{sandboxID}` | Hash | shared | CubeMaster | CubeProxy | 无（生命周期由 `DEL` 管理） |
| 沙箱路由 owner（host port） | `cube:v1:master:sandbox:route-owner:hostport:{id\|ip}:{node}:{hostPort}` | String | master | CubeMaster | CubeMaster | 无（驱逐时被新 owner 覆盖；pause/resume/delete 时尽力释放，见下文） |
| 沙箱路由 owner（VM IP） | `cube:v1:master:sandbox:route-owner:vmip:{id\|ip}:{node}:{sandboxIP}` | String | master | CubeMaster | CubeMaster | 无（驱逐时被新 owner 覆盖；pause/resume/delete 时尽力释放，见下文） |
| 沙箱、节点与模板失效事件流 | `cube:v1:master:sandbox:route:events` | Stream | master | CubeMaster | CubeMaster | MAXLEN ~ 100000 |
| 实例信息 | `cube:v1:master:instance:info:{insID}` | Hash | master | CubeMaster | CubeMaster | 无 |
| Describe 任务结果 | `cube:v1:master:task:describe:{taskID}` | Hash | master | CubeMaster | CubeMaster / 外部 | 86400s（可配置） |
| 实例 metadata（预留） | `cube:v1:master:instance:meta:{...}` | string / list | master | CubeMaster | CubeMaster | 无 |
| 沙箱超时与唤醒策略 | `cube:v1:shared:sandbox:lifecycle:meta` | Hash | shared | CubeMaster | CubeMaster（向 Cubelet 提供策略查询接口） | 无（生命周期由 `HDEL` 管理） |
| Proxy 管理端点注册表 | `cube:v1:shared:cube_proxy:registry` | Hash | shared | CubeProxy | CubeMaster（清理路由缓存） | 无 key TTL |
| Proxy 副本心跳 | `cube:v1:shared:cube_proxy:heartbeat` | Sorted Set | shared | CubeProxy | CubeMaster（清理路由缓存） | 无 key TTL；score 为心跳的 Unix 毫秒时间戳 |
| 沙箱操作锁（pause/resume/delete） | `cube:v1:master:lock:sandbox:{sandboxID}` | String | master | CubeMaster | CubeMaster | 按操作 SET NX EX：pause **180s**，resume/delete **120s**，其它 **60s**；解锁为 token 匹配的 Lua GET+DEL（不续期） |

`sandbox:route:events` 复用同一事件流承载以下失效提示：

| `event_type` | 字段 | 本地效果 |
| --- | --- | --- |
| 缺省（旧格式） | 必填 `sandbox_id` | 使沙箱路由缓存过期 |
| `node_deleted` | 必填 `node_id`，可选 `node_ip` | 驱逐节点及其本地路由 |
| `template_cache_invalidate` | 必填 `template_id`（每条仅一个 ID） | 失效该模板／快照的元数据缓存及相关模板查询缓存 |

`origin` 为发布副本标识，消费者跳过自身事件；为兼容旧格式，该字段保持可选。未知事件类型沿用旧版 `sandbox_id` 回退逻辑。

每个 CubeMaster 进程使用普通 `XREAD` 和独立游标，**不使用 consumer group**，各自消费提示而非由副本分摊。已有的沙箱／节点及模板／快照删除通知保持不变。别名／状态更新（含构建时别名发布）仅在元数据实际改变且事务提交成功后，使本地缓存失效，并为每个实际受影响的模板 ID 发送一条既有 `template_cache_invalidate` 消息。别名转移针对新 holder 和旧 holder 分别发送单 ID 消息。重复请求未改变 `display_name`、`status` 和 `last_error`，或清空已为空的别名时，不广播；**并非所有模板写入都广播**。`PublishTemplateCacheInvalidate` 本身仅将提示入队，本地失效由调用方完成。模板消费回调只删除本地缓存，不写数据库、不回发事件。

事件仍是 best-effort 提示：本地队列满时丢弃，Redis 发布失败不重试，`XADD MAXLEN ~ 100000` 限制保留长度。沙箱仍由 `common.sandbox_cache_ttl`（默认 `1m`，负值禁用自然过期）与 proxy key 校验兜底收敛。模板缓存沿用既有的 `common.template_cache_ttl`（默认 `1m`）及 ±10% 抖动行为；提示丢失时依靠到期或成功刷新。这是**最终一致性**，不保证跨副本同步读到刚写入的数据，不承诺最多一个 TTL 内收敛，也不承诺任意故障下 15 秒内收敛。事件流不提供持久投递保证，也不保证数据库变更的全局顺序。

须**升级全部 CubeMaster 写入方**才能获得别名变更广播。已具备 #2997 模板事件流支持的消费者能识别这些单 ID 提示，但旧写入方不会发布别名变更。尚无模板事件流支持的版本依赖原有 TTL；滚动升级期间仍可能读到旧元数据。

### 5.1 Hash 字段约定

**`node:metric`**（节点指标）

| field | 含义 |
| --- | --- |
| `ins_id` | 节点 ID |
| `update_at` | 指标更新时间 |
| `quota_cpu_usage` | CPU 配额用量（milli-cpu） |
| `quota_mem_mb_usage` | 内存配额用量（MB） |
| `mvm_num` | 虚拟机数量 |
| `nic_queues` | 网卡队列数 |
| `data_disk_usage_per` / `storage_disk_usage_per` / `sys_disk_usage_per` | 磁盘使用率（%） |

**`node:endpoint`**（节点实时地址表，跨服务契约）

| field | 含义 |
| --- | --- |
| `{nodeID}` | 计算节点当前可拨号的 `HostIP`（CubeOps 在节点注册与心跳时更新，删除节点时移除） |

**`sandbox:proxy`**（沙箱路由，跨服务契约）

| field | 含义 |
| --- | --- |
| `HostID` | 稳定的计算节点 ID（老数据可选；CubeMaster 与 CubeProxy 据此动态解析节点最新 IP，缺失时降级使用 `HostIP`） |
| `HostIP` | 路由写入时的宿主机 IP（`HostID` 缺失或未命中时的降级地址） |
| `SandboxIP` | 沙箱内网 IP（可选） |
| `CreatedAt` | 创建时间 |
| `AllowPublicTraffic` | public URL 是否无需访问令牌 |
| `TrafficAccessToken` | public URL 私有访问令牌（可选） |
| `MaskRequestHost` | CubeProxy 转发给用户服务的 Host 模板（可选，`${PORT}` 按请求展开） |
| `{containerPort}` | 容器端口 → 宿主机映射端口（动态 field） |

**`instance:info`**（实例信息）

见 [`CubeMaster/pkg/base/types/redis.go`](https://github.com/tencentcloud/CubeSandbox/blob/master/CubeMaster/pkg/base/types/redis.go) 中 `InstanceInfoMap` 的 `redis` tag 定义。

**`task:describe`**（异步任务）

| field | 含义 |
| --- | --- |
| `task_id` | 任务 ID |
| `status` | 任务状态 |
| `error_code` | 错误码 |
| `error_message` | 错误信息 |

**`sandbox:lifecycle:meta`**（共享命名空间中的权威策略）

| field | 含义 |
| --- | --- |
| `{sandboxID}` | JSON 编码的 `SandboxLifecycleMeta`：超时、自动暂停/唤醒策略、策略 ID 和预计期限（见 [`CubeMaster/pkg/lifecycle/schema.go`](https://github.com/tencentcloud/CubeSandbox/blob/master/CubeMaster/pkg/lifecycle/schema.go)）。节点观测的入站活动不写入 Redis。 |

## 6. TTL 策略

| Key 类型 | 策略 | 说明 |
| --- | --- | --- |
| `node:metric` | 刷新式 TTL | 每次心跳写入后 `EXPIRE`（默认 600s）；活跃节点持续续期，下线节点自动过期清理 |
| `node:endpoint` | 无 TTL | 由 CubeOps 维护：节点注册与每次心跳时 `HSET`，删除节点时 `HDEL`。CubeProxy 在 `ngx.shared.local_cache` 中以固定 10s TTL（命中不续期）缓存查询结果 |
| `sandbox:proxy` | 无 TTL | CubeMaster 在创建和每次 resume 时写入；pause 和驱逐会删除其中的拨号字段（`SandboxIP` 和端口映射），保留其余字段；生命周期由 CubeMaster 在沙箱销毁时 `DEL`。**禁止**设置短于沙箱最大存活时间的 TTL |
| `sandbox:route:events` | MAXLEN ~ | 每次 `XADD` 时裁剪（约 100000 条）；失效提示不归档 |
| `sandbox:route-owner:*` | 无 TTL | 每个地址登记两次：`id:{HostID}` 和路由中写入的 `ip:{HostIP}`，因为 CubeProxy 先按 `node:endpoint[HostID]` 拨号，查不到再回退到 `HostIP`。任一索引上的 claim 都会驱逐旧 owner，因此无论是节点换了新 IP，还是其他节点接管了旧 IP，残留路由都能被发现。若一台在线节点换了 IP、另一台在线节点又拿到它的旧 IP，第一台节点上的沙箱可能被第二台上的 claim 驱逐：它在路由被重写前（对它 pause 再 resume，或重建沙箱）返回 502，但不会串到别的沙箱。create/resume 时写入索引；驱逐时由新 owner 直接覆盖被接管的条目。pause、delete，以及丢弃了某个地址的 resume，会通过 CAS Lua 释放沙箱自己的条目。释放是尽力而为：DEL 失败只记日志，claim 会保留到下一次写入或人工清理。设计上不设 TTL——暂停沙箱的存活时间可能超过任何固定 TTL，而残留 claim 无害（驱逐时会校验 owner 是否仍路由到该地址） |
| `task:describe` | 固定 TTL | 写入后 `EXPIRE`，默认 86400s（`describe_task_expire_time`） |
| `instance:info` / `instance:meta` | 无 TTL | 随实例生命周期管理；后续可按需补充 |
| `sandbox:lifecycle:meta` | 无 TTL | 沙箱创建时写入，销毁时 `HDEL` |
| `lock:sandbox` | SET NX EX（按操作） | 仅作崩溃／泄漏兜底；正常解锁为 token 安全的 Lua（`GET` 匹配持锁 token 后才 `DEL`）。TTL：pause **180s**，resume/delete **120s**，默认 **60s**（见 `CubeMaster/pkg/sandboxlock`）。不续期。 |
| 缓存类（未来新增） | 必须设 TTL | 写入时显式声明，并在文档中登记 |

## 7. 各服务实现约定

### CubeOps（Go）

- 节点地址同步：[`internal/nodemanagement/nodemetric/node_snapshot_store.go`](https://github.com/tencentcloud/CubeSandbox/blob/master/CubeOps/internal/nodemanagement/nodemetric/node_snapshot_store.go) 在写入/删除节点快照时同步维护 `cube:v1:shared:node:endpoint`（注册/心跳 `HSET`，删除 `HDEL`）

### CubeMaster（Go）

- Key 构造：[`pkg/base/rediskey`](https://github.com/tencentcloud/CubeSandbox/blob/master/CubeMaster/pkg/base/rediskey/rediskey.go)
- 业务读写：[`pkg/localcache`](https://github.com/tencentcloud/CubeSandbox/tree/master/CubeMaster/pkg/localcache)、[`pkg/instancecache`](https://github.com/tencentcloud/CubeSandbox/tree/master/CubeMaster/pkg/instancecache)
- 沙箱生命周期锁：[`pkg/sandboxlock`](https://github.com/tencentcloud/CubeSandbox/blob/master/CubeMaster/pkg/sandboxlock/lock.go)
- 配置项（`redis:` 段）：`node_metric_ttl_sec`（节点指标 TTL，秒）
- 每次 create 和 resume 写路由、驱逐、pause 摘除拨号字段以及释放 owner 索引，都会执行单 key 的 Lua 脚本（`EVAL`）。Redis 必须允许执行脚本：`EVAL` 被禁用或被 ACL 拒绝时，create 和 resume 都会失败。

### CubeProxy（OpenResty / Lua）

- Key 构造：[`lua/redis_keys.lua`](https://github.com/tencentcloud/CubeSandbox/blob/master/CubeProxy/lua/redis_keys.lua)
- 业务读取：[`lua/sandbox_backend.lua`](https://github.com/tencentcloud/CubeSandbox/blob/master/CubeProxy/lua/sandbox_backend.lua)、[`lua/utils.lua`](https://github.com/tencentcloud/CubeSandbox/blob/master/CubeProxy/lua/utils.lua)
- CubeProxy 通过 `cube:v1:shared:node:endpoint` 解析 `HostID` 对应的实时节点 IP（本地缓存固定 10s TTL），缺失或未命中时降级使用 `HostIP`
- CubeProxy 读取沙箱路由与节点地址；注册进程仅写入副本端点和心跳，供 CubeMaster 清理路由缓存。副本心跳不代表沙箱活动。

### CubeAPI（Rust，预留）

CubeAPI 当前不使用 Redis。若未来接入，须遵循：

- 私有数据：`cube:v1:api:{resource}:{id}`
  - 会话：`cube:v1:api:session:{token}`
  - 限流：`cube:v1:api:ratelimit:{apikey}`
  - 配置缓存：`cube:v1:api:setting:{setting_key}`
- 共享数据：复用 `cube:v1:shared:*`，不得新造无前缀 key
- 须实现与 CubeMaster / CubeProxy 对等的 key 构造模块

## 8. 新增 Key 流程

1. 在本文档 §5 登记 key 模式、数据结构、scope、读写方、TTL。
2. 在对应服务的 key 构造模块中新增构造函数（Go `rediskey` / Lua `redis_keys`）。
3. 若为 `shared` scope，同步修改所有读写方并补充集成测试。
4. 确认 `SCAN cube:v1:{scope}:{resource}:*` 可正确枚举。

---

## 附录：历史 Key 对照表

以下为从不规范命名迁移到本规范时的对照关系，供排查存量数据、日志或运维脚本时参考。**新代码只允许使用右侧的标准 key。**

| 业务含义 | 历史 key（已废弃） | 标准 key | 数据结构 | scope |
| --- | --- | --- | --- | --- |
| 节点资源指标 | `{nodeID}`（裸 ID） | `cube:v1:master:node:metric:{nodeID}` | Hash | master |
| 沙箱代理路由 | `bypass_host_proxy:{sandboxID}` | `cube:v1:shared:sandbox:proxy:{sandboxID}` | Hash | shared |
| 实例信息 | `cube_instance_info:{insID}` | `cube:v1:master:instance:info:{insID}` | Hash | master |
| Describe 任务结果 | `describetask:{taskID}` | `cube:v1:master:task:describe:{taskID}` | Hash | master |
| 实例 metadata | `instance:metadata:{...}` | `cube:v1:master:instance:meta:{...}` | string / list | master |
