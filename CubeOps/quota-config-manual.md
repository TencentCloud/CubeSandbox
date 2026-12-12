# Quota 配置手册

本文说明如何为计算节点配置 quota。quota 分两大类：

| 类别 | 字段 | 配置方式 |
|---|---|---|
| **超卖配置** | `mcpu_limit` / `mem_limit` / `mvm_limit` / `creation_concurrent_num` | Web 或 CLI |
| **Paused 释放比例** | `paused_resource_release_ratio`（下文简称 ratio） | 仅 CLI（节点级 / 集群级） |

两类相互独立：超卖配置只有节点级，ratio 有节点级与集群级两级，节点级优先级高于集群级。

---

## 一、超卖配置（前四个字段）

### 1.1 字段说明

| 字段 | 类型 | 语义 | 守卫上限 |
|---|---|---|---|
| `mcpu_limit` | 整数（milli-core） | CPU 配额，1 核 = 1000 | ≤ 物理核数 × 1000 × 20 |
| `mem_limit` | 字符串（二进制后缀） | 内存配额，如 `256Gi` / `262144Mi` | ≤ 物理内存 × 3 |
| `mvm_limit` | 整数 | 单节点最大 MVM 数 | 无（节点资源自然约束） |
| `creation_concurrent_num` | 整数 | 创建并发上限 | 无（节点资源自然约束） |

> 0 / 空串 = 不设置，节点回落到 cubelet 按宿主机推导的默认值。
> `mem_limit` 只接受 `Ki`/`Mi`/`Gi`/`Ti` 二进制后缀（大小写敏感），裸数字与十进制后缀会被拒绝。

### 1.2 Web 配置

进入节点详情页 → 「配额设置」区块，四个输入框分别对应上述字段，保存前弹确认框展示变更字段的新旧值。

Web 表单显示实际生效值。节点已处于「全纳管」状态时，保存只提交用户编辑过的字段（清空即提交 0/空，回落默认），未编辑的字段不提交、保持不变；首次纳管时的提交规则不同，见 3.1「首次纳管」。Web 只涉及前四个字段，不涉及 ratio（ratio 走 CLI，见第二节）。

### 1.3 CLI 配置

```bash
cubeopscli -a <cubeops-ip> -p 3010 node quota set <node-id> \
  --mcpu 80000 \
  --mem 256Gi \
  --mvm 100 \
  --create-concurrent 20 \
  --operator <你的名字>
```

- `set` 为**增量 overlay**：只覆盖显式传入的字段，未传入字段保持原值；每次 set 以读到的 revision 做 CAS，并发写冲突返回 409。
- 恢复默认：`--mcpu 0 --mem '' --mvm 0 --create-concurrent 0`。

查询与审计：

```bash
cubeopscli -a <cubeops-ip> -p 3010 node quota get <node-id>      # spec vs actual vs drift
cubeopscli -a <cubeops-ip> -p 3010 node quota history <node-id>  # 变更审计
```

`get` 输出示例：

```
NODE_ID    10.0.1.15
ACTUAL     mcpu=80000    mem=262144Mi    maxMvm=100    createConcurrent=20    pausedRatio=0.6
DRIFT      none
```

### 1.4 API

CLI 走内部无鉴权路由：

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/internal/v1/nodes/:nodeID/config/quota` | 读取期望/实际/漂移 |
| PUT | `/internal/v1/nodes/:nodeID/config/quota` | 写入期望配额 |
| GET | `/internal/v1/nodes/:nodeID/config/quota/history` | 审计 |

请求体（PUT，部分字段可省略，缺省保持原值）：

```json
{
  "mcpu_limit": 80000,
  "mem_limit": "256Gi",
  "mvm_limit": 100,
  "creation_concurrent_num": 20
}
```

---

## 二、Paused 释放比例（ratio）

`paused_resource_release_ratio` 是调度策略参数：暂停沙箱的 CPU/内存配额中，释放回调度器的比例，取值 `[0,1]`。

- `0` = 不释放（暂停保留全额，恢复有保证）
- `1` = 全部释放（密度最高，恢复尽力而为；启用 CubeStor / JuiceFS 共享存储时，原节点满载可由调度器自动跨机恢复）

### 2.0 集群初始化默认值（全新安装 vs 存量升级）

CubeOps 支持通过环境变量 `CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO`（或 YAML `default_paused_release_ratio`，取值 `[0, 1]`）在**全新集群首次启动**时一次性初始化集群默认 ratio（写入哨兵行 `*`，审计操作人记为 `bootstrap`）：

- **全新安装**：Helm（`cubeCubestor.enabled || cubeJuiceFS.enabled`）与 One-Click（`ONE_CLICK_ENABLE_CUBESTOR=1 || ONE_CLICK_ENABLE_JFS=1`）在开启共享存储时默认注入 `1`，纯本地 XFS 默认注入 `0`；也可通过 `cubeOps.defaultPausedReleaseRatio` 或 `.env` / 进程环境变量中的 `CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO` 显式覆盖。配置留空或 `0` 均表示不触发 bootstrap（保持节点未纳管 `0`，允许手改 `conf.yaml`）；若需要在数据库显式锁定 `0`，请执行 `cubeopscli cluster quota-defaults set 0`。
- **存量升级**：Helm `helm upgrade` 会通过 `lookup` 识别存量 `cube-ops` Deployment 保留旧默认 `0`，One-Click 升级会将缺失键钉死为 `0`；CubeOps 启动时若发现数据库已存在注册节点且从未设置过哨兵行，也会跳过 bootstrap 并写入 `upgrade-preserve` 哨兵行（值为 `NULL`，等效 `0`，并记入 `node quota history '*'` 审计），确保老集群升级后行为不变。存量集群如需开启，可直接执行 `cubeopscli cluster quota-defaults set 1 --operator <名字>`。
- **持久化保护**：无论运维后续执行 `cluster quota-defaults set <值>`（如 `0`、`0.6`）还是 `set clear`（置回 `NULL` / 等效 `0`），哨兵行都会保留在数据库中，CubeOps 重启或升级不会重新覆盖。

### 2.1 两级配置与优先级

ratio 分节点级和集群级：

```
生效值 = 节点显式值（优先级高）
       > 集群默认值
       > 0
```

| 配置项 | 作用范围 | 命令 |
|---|---|---|
| 节点级 | 单节点覆盖，独立于集群 | `node quota set --paused-ratio` |
| 集群级 | 所有「未显式设置」的节点跟随 | `cluster quota-defaults set` |

**节点级 > 集群级**：节点设了显式 ratio 后，集群默认变更不会覆盖它；只有清除节点显式值（`--paused-ratio-inherit`）才会回落跟随集群。

### 2.2 集群级 CLI

```bash
# 查询
cubeopscli -a <cubeops-ip> -p 3010 cluster quota-defaults get

# 设置（扇出到所有继承节点）
cubeopscli -a <cubeops-ip> -p 3010 cluster quota-defaults set 0.6 --operator <名字>

# 清除（继承节点回落为 0）
cubeopscli -a <cubeops-ip> -p 3010 cluster quota-defaults set clear --operator <名字>

# 查看集群默认变更的审计
cubeopscli -a <cubeops-ip> -p 3010 node quota history '*'
```

`set` 输出含传播统计 `bumped`/`pushed`/`push_failed`，失败的节点由 300s pull reconcile 兜底收敛。

### 2.3 节点级 CLI

```bash
# 显式覆盖（优先级高于集群默认）
cubeopscli -a <cubeops-ip> -p 3010 node quota set <node-id> \
  --paused-ratio 0.2 --operator <名字>

# 清除覆盖，回落跟随集群默认
cubeopscli -a <cubeops-ip> -p 3010 node quota set <node-id> \
  --paused-ratio-inherit --operator <名字>
```

`--paused-ratio` 与 `--paused-ratio-inherit` 互斥，不能同时传。

查看节点当前生效 ratio：

```bash
cubeopscli -a <cubeops-ip> -p 3010 node quota get <node-id>
```

### 2.4 API

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/internal/v1/cluster/quota-defaults` | 读集群默认（内部路由，无鉴权） |
| PUT | `/internal/v1/cluster/quota-defaults` | 写集群默认并扇出（内部路由，无鉴权） |

节点级 ratio 复用超卖配置的 `/internal/v1/nodes/:nodeID/config/quota`（`paused_resource_release_ratio` 字段 = 显式覆盖；清除覆盖用 `--paused-ratio-inherit`）。

---

## 三、生效链路与排障

配置经以下链路生效：`set` 写库 → 同步 push 到节点 ops-agent → 改写 cubelet dynamicconf → cubelet 热加载 → 心跳上报实际值 → 控制面 drift 对账归零。

除 push 外还有 **pull 兜底**：ops-agent 每 300s 主动拉取一次期望 spec（`GET /internal/v1/ops-agent/:nodeID/config/quota`），push 未达（节点不可达、agent 拒绝）时靠 pull 收敛，保证最终一致。

- **`get` 显示 `DRIFT detected`**：心跳约 1s 更新，但 Web 页面 15s 轮询一次（保存后额外在 4s 后多刷新一次），看到归零可能有延迟；CLI `get` 直接查询不受页面轮询影响。持续不一致说明 push 未达节点，检查 `set` 输出中的 `applied` / `skip_reason`。
- **`set` 输出 `not applied yet`**：spec 已落库但节点未确认写盘，节点侧 ops-agent 会按 reconcile 间隔（默认 300s）再次拉取收敛；**若该节点没有运行 ops-agent（或 agent 无法访问 CubeOps），不会自动收敛**，需人工检查 agent 存活与网络连通性。
- **`skip_reason=ops-agent integration disabled`**：仅表示 CubeOps 侧 `ops_agent.port=0` 关闭了 push 通道，不影响节点侧 pull；只要该节点 ops-agent 在运行，仍会按 reconcile 周期拉取并写盘，不是故障。
- **守卫拒绝（400）**：超卖值超过上限（见 1.1 表）或 ratio 超出 `[0,1]`，按报错信息调整。
- **手改节点 conf.yaml**：会被覆盖纠正（改前自动备份，轮转保留 5 份），请通过 CLI/Web 而非直接改文件。具体是否被覆盖、覆盖哪些字段，取决于该节点的「纳管状态」，见 3.1。

### 3.1 手改文件的生效边界（纳管状态）

节点本地文件 `/usr/local/services/cubetoolbox/Cubelet/dynamicconf/conf.yaml` 里的 `host.quota` 字段，权威性来自 CubeOps 数据库。手改是否被覆盖，取决于该节点的纳管状态：

| 纳管状态 | 如何进入 | 手改 conf.yaml 是否生效 |
|---|---|---|
| **不纳管** | 从未通过接口设置过该节点 | 手改值全部生效，不被数据库覆盖 |
| **仅纳管 ratio** | 只设过集群默认（`cluster quota-defaults set`），未单独设该节点 | 仅 `paused_resource_release_ratio` 被覆盖回集群默认；超卖四字段手改仍生效 |
| **全纳管** | 通过 Web 或 `node quota set` 设置过超卖四字段之一 | 5 个字段全部以数据库值为权威来源 |

要点：

- **纳管是节点级，不是字段级**：设置过超卖四字段之一即进入全纳管，5 个字段都以数据库为准；只设 ratio（`--paused-ratio`/`--paused-ratio-inherit`）不进入全纳管。
- **首次纳管必须显式提交全部四个超卖字段**：节点从「不纳管」或「仅纳管 ratio」首次被接口设置时，四个超卖字段缺任意一个都会被拒绝（400），不存在"未填写字段自动回退默认值"的情况；字段显式填 0（或 `mem_limit` 填空串）才表示回退 cubelet 默认值：`mcpu_limit` = CPU×`cpu_overcommit_factor`（缺省 2.0），`mem_limit` = 内存×`mem_overcommit_factor`（缺省 1.25），`mvm_limit` = 配额内存（已乘 mem factor）÷512（如物理内存 8192MB、factor 1.25 → 配额内存 10240MB → mvm 默认 20，不是 8192÷512=16），`creation_concurrent_num` = 0。CubeOps drift 以 Cubelet 心跳里上报的有效 factor 为准；未上报时仍按历史 2.0 / 1.25 推算。
- **`cpu_overcommit_factor` / `mem_overcommit_factor` 是节点本地配置**：只存在于 Cubelet `host.quota`（手改 `conf.yaml`），**不在** `QuotaSpec` / Web / CLI / ops-agent 下发路径里。CubeOps 只消费心跳上报的有效 factor 做 drift 推算。纳管后若继续手改超卖四字段会被 reconcile 覆盖，但 factor 本身不会被下发覆盖。
- **Web 对未编辑字段的保护**：首次纳管保存时 Web 仍会提交全部四字段，但未被用户编辑的字段会自动填充为节点当前实际值（而非 0/空）再提交，因此这些字段效果不变、不会被覆盖；只有用户主动编辑并清空（或填 0）的字段才会真正回退默认值并覆盖节点手改的对应配置，保存前的提示文案会说明这一点。副作用：首次纳管会把当时的 factor 推导结果**物化为绝对** `mcpu_limit` / `mem_limit`，之后再改节点本地 factor 不会再影响这两个已纳管字段（除非把它们显式清 0/空以回退推导）。CLI `set` 没有这层自动回填，首次纳管时若要保留某字段现状，需手动传入其当前实际值而非留空。
- **不纳管是升级兼容保护**：老版本只能手改 conf.yaml，升级后原样保留，直到你首次通过接口设置。
- **纳管后请改用 CLI/Web**：手改会被 300s pull reconcile 自动纠正（写前备份，轮转保留 5 份）。factor 仍是节点本地项，见上。
