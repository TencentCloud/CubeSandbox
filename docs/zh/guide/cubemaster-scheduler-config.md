# CubeMaster 调度器配置参考

配置 CubeMaster 调度器只需要回答三个问题：配置写在哪、哪份配置在生效、怎么配。本页按这个顺序展开，末尾是排障参考。

只需要给多机部署加基础评分的话，看[多机集群部署](./multi-node-deploy.md#配置-cubemaster-调度评分)就够了。

## 配置在哪里

调度配置在 CubeMaster 的 `conf.yaml` 里。不同部署方式的文件位置：

| 部署方式 | 位置 |
|----------|------|
| one-click / systemd | `/usr/local/services/cubetoolbox/CubeMaster/conf.yaml` |
| 源码配置模板 | `configs/single-node/cubemaster.yaml` |
| Terraform / TKE | `tke-addons.tf` 中的 `kubernetes_secret.cubemaster_conf` |
| Helm chart | `chart/files/cube-master/conf.yaml`（渲染为 Secret） |

修改后重启或滚动更新 cube-master 使其生效。

节点的资源配额和标签不在这份配置里——它们由每台 Cubelet 自己上报。one-click 环境下 Cubelet 的配置在 `/usr/local/services/cubetoolbox/Cubelet/` 下：静态配置 `config/config.toml`（上报频率），动态配置 `dynamicconf/conf.yaml`（标签和配额），改完重启 Cubelet。动态配置长这样：

```yaml
host:
  scheduler_label: "default-cluster"
  quota:
    mcpu_limit: 0
    mem_limit: ""
    mvm_limit: 0
    creation_concurrent_num: 0
    # 可选。仅在未设置 mcpu_limit / mem_limit 时生效。
    # 默认：cpu_overcommit_factor=2.0，mem_overcommit_factor=1.25。
    # 都设为 1.0 即可不超卖，同时仍自动识别宿主机规格。
    # 范围：cpu 0–20，mem 0–3；0 表示用默认。
    # cpu_overcommit_factor: 2.0
    # mem_overcommit_factor: 1.25
```

配额里的 `0` 表示让 Cubelet 按宿主机资源自动推导，不是无限。自动推导时会对检测到的 CPU 乘以 `cpu_overcommit_factor`（历史默认 `2.0`）、对内存乘以 `mem_overcommit_factor`（历史默认 `1.25`）。不想超卖时可把两个 factor 都设为 `1.0`，而不必手填机器规格；压测或高密度场景也可继续显式设置 `mcpu_limit` / `mem_limit`。这两个 factor 是节点本地配置（只改 `conf.yaml`，Web/CLI 不会下发）。调高 factor 时，CubeMaster 用作水位过滤的 Capacity / `CpuTotal` / `MemMBTotal` 也会按同一比例抬高，物理空闲资源门限随之放大。

控制面与计算节点的部署配置见[混合部署](./hybrid-deploy.md)与[多机集群部署](./multi-node-deploy.md)。

## 哪份配置在生效

CubeMaster 按下面的优先级决定调度策略：

```mermaid
flowchart TD
    A["配置了 scheduler.profiles"] -->|是| B["使用这些 Profile<br>按标签或实例类型路由"]
    A -->|否| C{"配置了 legacy<br>filter / score / postscore"}
    C -->|是| D["编译为兼容的<br>default Profile"]
    C -->|否| E["注入出厂 Profile<br>启动时输出告警"]
```

三个分支的行为：

- **配了 `profiles`**：按配置顺序做路由，第一个命中请求标签或实例类型的 Profile 生效，都没命中走标记为 `default: true` 的那个。
- **只配了 legacy 块**：编译成一个兼容的 `default` Profile，容错语义和 `priority_select_num`、`least_select_name` 的行为都保持不变。
- **全为空**：注入出厂 Profile（`burst_balance`、`template_reuse`、`mixed_binpack`），零配置也能按真实策略调度。因为放置行为和旧版的随机选点不同，注入时会打一条告警；想保持旧行为就设 `scheduler.disable_factory_profiles: true`。

有一个容易踩的坑：内置 Score（`real_time_weighted_average`、`image_score`、`multi_factor_weighted_average`）的因子开关不在 Profile 里配，而是始终读全局的 `scheduler.score` 树。Profile 引用了它们但缺这块配置，会在启动或热更新时报编译错误。出厂 Profile 自带这块配置，所以零配置部署不受影响；自己写 Profile 引用内置 Score 时要记得保留。

## 推荐配置

### 小集群

POC、功能验证、低并发场景。新建集群可以直接用，已有集群按需合并，不要整体覆盖：

```yaml
scheduler:
  priority_select_num: 3
  metric_update_timeout: 300s
  local_metric_update_timeout: 300s
  filter:
    enable_filters:
      - cpu
      - mem
      - template_locality
      - realtime_create_num
  score:
    enable_scorers:
      - real_time_weighted_average
    resource_weights:
      mvm_num: 2
      local_create_num: 3
      quota_cpu_usage: 1
      quota_mem_usage: 1
    plugin_conf:
      real_time_weighted_average:
        weight: 1.0
        enable_weight_factors:
          - mvm_num
          - local_create_num
          - quota_cpu_usage
          - quota_mem_usage
```

要点：至少 2 台计算节点；`priority_select_num` 从 3 开始，节点不够 3 台就设成节点数；Cubelet 上报周期和超时保持默认；配额用推导值即可，压测前再显式检查。

### 生产集群

规模上去之后，在起始配置基础上注意：

- 用 `host.scheduler_label` 把不同用途的节点分成节点池（通用、内存型、压测等），避免互相挤占。
- 大小规格混部时，给不同 `instance_type` 单独设 `node_max_mvm_num_conf`，不要共用一组上限。
- `priority_select_num` 调到健康节点数的一小部分即可，大到接近全量就退化成完全随机。
- `template_locality` 过滤器保持开启。
- 给 `host.quota.creation_concurrent_num` 设明确上限，防止单节点被突发创建打满。
- 控制面同步扩容（TKE 节点数、控制面副本数），别让 CubeMaster 或 cube-api 先成为瓶颈。

## 调度流程

一次创建请求进来后，CubeMaster 做四步：

```mermaid
flowchart LR
    A[解析请求约束] --> B[过滤节点] --> C[打分] --> D[从高分节点中选一个]
```

过滤阶段会排除不健康、指标过期、超出 MVM 上限、缺模板副本、创建并发到顶、不满足亲和性的节点。打分基于 MVM 数、实时创建数、CPU/内存配额使用率加权。最后从评分靠前的候选里选：legacy 配置下由 `priority_select_num` 控制候选范围，Profile 模式下对应 `selection.method` 与 `selection.top_n`（见[调度插件](./scheduler-plugin.md#profile-配置)）。

没配评分时仍然会过滤，但选点会偏向候选列表的前几个节点，表现为新沙箱集中到少数机器，直到资源过滤器把流量推走。

::: details 字段参考

| 字段 | 作用 |
|------|------|
| `priority_select_num` | 最终选点从评分前 N 名里做。多节点建议大于 1，小集群从 3 开始。 |
| `metric_update_timeout` | 节点指标超过此时长视为过期、不可调度。应远大于上报周期。 |
| `local_metric_update_timeout` | 本地指标超时字段。当前预过滤对两类指标的新鲜度检查都用 `metric_update_timeout`。 |
| `filter.enable_filters` | 启用过滤器，常见有 CPU、内存、模板本地性、实时创建并发。 |
| `score.enable_scorers` | 启用评分器。多机部署通常启用 `real_time_weighted_average`，且必须配好对应的 `plugin_conf`，否则该评分器不生效（有 Warn 日志）。 |
| `score.resource_weights` | 各打分因子的权重；因子必须同时列在 `enable_weight_factors` 里。 |
| `node_max_mvm_num` / `node_max_mvm_num_conf` | 全局或按实例类型限制单节点 MVM 数，与 Cubelet 上报值共同决定实际上限。 |
| `disk_usage_max_percent` | 磁盘水位阈值，节点的数据盘或存储盘任一超过即被排除。Cubelet 在 `config.toml` 的 `root` 下统计数据盘（默认 `/data/cubelet/root`），在存储插件的 `data_path` 统计存储盘（默认 `/data/cubelet/storage`），或使用 cubecow 存储池的数据。系统盘（`/`）照常上报，但不会因此排除节点。 |
| `affinityconf` / `node_affinity_selector_allowed_keys` | 按标签、可用区、机型等做亲和约束。 |

:::

## 节点元数据

Cubelet 通过 CubeOps 的 `/internal/v1/node-agent` 接口注册并持续上报状态，数据落在 MySQL/Redis；CubeMaster 每隔几秒同步一次节点视图，调度时读的是本地缓存快照。

::: details Cubelet 上报了什么

| 上报内容 | 来源 | 用途 |
|----------|------|------|
| `instance_type` | 节点身份 | 匹配请求、选模板副本、套用按类型的上限 |
| `cluster_label` | `host.scheduler_label` | 节点池亲和与隔离 |
| `quota_cpu` / `quota_mem_mb` | `host.quota` 绝对额度，或宿主机 CPU/内存 × 超卖倍率（默认 2.0 / 1.25） | 可调度容量，参与过滤和打分 |
| `max_mvm_num` | `host.quota.mvm_limit` 或内存推导 | 单节点 MVM 上限 |
| `create_concurrent_num` | `host.quota.creation_concurrent_num` | 创建并发；为 0 时调度层回落到 CubeMaster 自身的限流配置 |
| 资源用量 / 磁盘 / cgroup | 周期上报 | 使用率、磁盘水位、打分因子 |

这些值是每台节点独立配置的，异构集群里不同节点可以有不同的标签、配额和上限。
:::

## 扩容后的 template redo

新节点注册成功不代表模板已经在它上面可用——`template_locality` 过滤器要求目标节点有模板副本，否则创建会失败或继续落到旧节点。镜像构建的模板需要在扩容后执行一次 redo：

```bash
cubemastercli tpl redo --template-id <tpl-id> --node <node-ip>
```

`--node` 可重复传入多个节点；默认等待任务完成，`--detach` 只提交不等待，`--failed-only` 只重做失败的节点。redo 成功后再放开这个节点上的业务流量。

标准扩容顺序：装节点 → 确认节点健康、上报正常 → 对需要的模板执行 redo → 等任务成功 → 放流量。

## 排障

### 创建报 no more resource

按顺序检查：配额是否低于请求的资源需求（尤其还在用推导默认值时）；`mvm_num` 是否到上限；创建并发是否被打满。注意 `create_concurrent_num: 0` 在调度层仍会回落到 CubeMaster 的限流配置，不等于不限并发。

```bash
curl http://127.0.0.1:3010/internal/v1/nodes
sudo tail -F /data/log/CubeMaster/cubemaster-req.log
sudo tail -F /data/log/Cubelet/Cubelet-req.log
```

### 节点指标过期

日志出现 metric update timeout 时：确认计算节点的 `cube-sandbox-cubelet.service` 在跑；确认从计算节点能访问 CubeOps 地址；检查 `node_status_update_frequency` 有没有被误改；确认 `metric_update_timeout` 远大于上报周期。

### 模板不可用

新节点加入后创建仍只落旧节点，或日志提示模板本地副本不可用。确认请求的 `template_id`，对新增节点执行 redo，看模板 job 状态确认成功。不要通过关掉 `template_locality` 来绕过。

### 节点标签不匹配

请求带了 affinity 或 cluster label 但没有候选节点：对照 Cubelet 的 `host.scheduler_label` 和请求的标签；确认 `node_affinity_selector_allowed_keys` 放行了请求用的 selector key；异构节点池要确认模板已 redo 到对应实例类型。

### 创建集中在少数节点

确认 `score.enable_scorers` 已启用、`enable_weight_factors` 包含预期因子、`priority_select_num` 大于 1。再检查各节点的模板副本是否都可用——`template_locality` 会把缺副本的节点排除出候选集。

## 节点侧资源准入

CubeMaster 依赖节点上报的用量进行调度，这些数据可能落后于并发创建。微虚拟机 `Create` RPC（包括从暂停状态恢复）在进入资源工作流前检查并预留 CPU、内存和沙箱数量额度。普通创建和恢复共用一把锁和一份预留账本；锁只覆盖记账，镜像拉取、存储、网络、运行时启动和清理在锁外执行。

早期预留基于请求；同节点暂停恢复至少保留原记录中的宿主机资源需求。分配 cgroup 前按实际开销和快照规格细化预留，不再重复执行保存前的全量扫描。发布记录继续使用已有的暂停记录所有权保护。预留只补足当前记录尚未计入的部分，避免暂停、删除和持久化切换期间漏算或重复计费。已准入请求失败后先同步回滚再释放预留，包括分配资源后出现的 `PreConditionFailed`。已准入但禁用回滚的创建在执行任何工作流步骤前被拒绝；独立的自动重启工作流保持原行为。

- 普通节点容量不足由 Cubelet 内部返回 `HostResourcesNotEnough`（`130591`）。CubeMaster 可在现有 `cubelet.max_retries` 和请求截止时间内排除该节点并重新调度。重试耗尽、被策略排除或请求固定节点时，客户端收到 `SelectNodesNoRes`（`130597`），而不是 `130591`；重调度指标使用 `node_capacity` 原因分类。
- 恢复时容量不足仍返回 `Conflict`（`130409` / HTTP 409）及既有暂停资源策略消息。释放比例为零时，完整的暂停记录已保留全部额度，资源需求不变的恢复无需追加 CPU 或内存额度。
- 参数检查和准入共用非负值及字节、毫核范围校验，保留零值兼容性。无效请求返回 `InvalidParamFormat`。无法读取或校验微虚拟机资源元数据时返回 `UpdateLocalMetaDataFailed`（`130553`，经 CubeAPI 映射为 HTTP 500），释放比例为零的暂停记录也不例外。客户端收到固定消息；沙箱 ID 和底层错误只记录在节点日志中。此类错误需要检查或修复记录，而非增加配额。
- 重复 ID 在资源分配前被拒绝：创建仍在进行时返回 `TaskStateInvalid`，已存在非暂停记录时返回 `PreConditionFailed`。失败请求需等回滚完成后重试，不会销毁已有的成功沙箱。

解析后的配额在准入锁外按配置缓存，配置变化后刷新；继续使用既有 CPU、内存派生默认值及 `mem_limit: "0"` 的回退语义，不修改调度器精确匹配边界或配置解析。跨节点恢复仍需先导入并读取快照包以取得请求规格，准入位于后续资源工作流之前。运行时类型不以 `io.containerd.cube` 开头的记录不参与微虚拟机 CPU、内存检查，但保留既有的全沙箱数量统计；缺少运行时信息的历史记录仍保守校验。OCI 创建和自动重启保持独立工作流。

预留仅存在于当前进程。崩溃后持久化的 `CREATED` 记录仍计入用量，直到既有 DeadGC 恢复流程确认运行时状态；不会仅因记录过旧就释放额度。清理不完整或历史元数据损坏可能需要人工恢复。本改动是 CPU、内存和数量配额防线，不提供持久化预留日志或磁盘空间准入。

## 相关文档

- [混合部署](./hybrid-deploy.md)
- [多机集群部署](./multi-node-deploy.md)
- [服务管理与日志](./service-management.md)
- [模板相关排障](./troubleshooting/templates.md)
