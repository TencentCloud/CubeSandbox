# CubeTemplateCenter 设计

CubeTemplateCenter（TC）是从 CubeMaster 拆分出来的独立模板构建服务。本文描述**当前已实现架构**；代码注释里出现的 `design §x.y` 引用本文章节。

## 1. 概述

历史上 CubeMaster 在进程内完成模板 ext4 构建：拉取源 OCI 镜像、解包 layer、执行 `mkfs.ext4`、上传 artifact、分发到节点——全部发生在对外提供沙箱管控面的同一进程里。TC 接管其中的数据面工作。

拆分的主要理由：

- **权限隔离。** loop-mount 与 rootfs 目录构建需要 root（`umoci unpack` 保留 uid/gid、loop 设备），只有层流式构建（§5.4）无需特权。把这些操作移出公开 API 进程，可以缩小爆炸半径。
- **资源隔离。** 构建会瞬时打满 CPU / IO；管控面的时延 SLO 不应直接受并发构建影响。
- **独立生命周期。** CubeMaster 主要承载 API、状态与编排；TC 主要承载构建、artifact 落盘 / 上传、对账。两者可以独立升级和排障。

除了 `from-image` 构建链路，当前版本还支持把**历史本地模板 artifact** 迁进 TC 存储。对应 API 是 `/cube/template/migrate`，CLI 命令名是 `tpl merge`。

## 2. 进程拓扑

### 2.1 进程

- **CubeMaster** —— 管控面：持久化 job 行、暴露模板 API、向 TC 提交构建 / migrate 请求、接收状态回调、向节点分发 artifact、编排删除与 redo。
- **CubeTemplateCenter** —— 数据面：拉镜像、构建 ext4、上传 S3、接收 `tpl merge` 上传的 ext4、提供 artifact 下载 / 302、回传构建状态。

TC **不是语义上的“永远单例”**：

- 使用**本地盘**时，通常保持 **1 副本**，因为每个副本只看得到自己的本地 artifact。
- 使用 **S3-backed** 或 **ReadWriteMany 共享存储** 时，可以部署 **多副本 TC**。

### 2.2 通信

- CubeMaster → TC：
  - `POST /tc/api/v1/build`（提交 `from-image` 构建）
  - `POST /tc/api/v1/artifact/upload`（`tpl merge` 上传本地 ext4）
  - `POST /tc/api/v1/artifact/delete`（物理删除 artifact 数据）
- TC → CubeMaster：
  - `POST /internal/template/jobs/:job_id/status`（构建状态回调，带认证——见 §6.1）
- 存储共享：
  - 共享 CubeDB
  - artifact 字节可以落在同机共享目录、ReadWriteMany 卷，或 S3 / MinIO

### 2.3 所有权划分

CubeMaster 拥有全部**业务状态写入**（job 行、definition、replica、alias、compat）与全部 cubelet RPC。TC 只拥有 artifact 的**物理数据**（本地 ext4 文件、S3 对象）以及与之直接相关的对账 / 删除。

TC 不初始化 worker（cubelet）grpc 连接池，因此任何可能发起 cubelet RPC 的 handler——快照创建、删除、redo 续跑、模板分发——都仍由 CubeMaster 服务，且不在 TC 上注册写路由。

## 3. API 与 job 模型

### 3.1 别名语义

模板别名是可选的稳定名字（`[a-z0-9-]`，最长 64 字符），沙箱创建请求可以用它代替生成的 `tpl-*` id。`PUT /cube/template/:template_id/alias` 传 absent / null / `""` 表示清除别名。

### 3.2 `from-image` 构建 job

`from-image` job 由 CubeMaster 创建 / 复用并持久化，TC 负责真正执行构建。job 会携带进度字段（`phase`、`progress`、pull bytes / layers、`build_step`、distribution counters），便于 CLI 和 UI 轮询展示。

构建链路大致分为：

1. 拉取 / 解包源镜像
2. 生成 ext4 rootfs
3. 计算模板规格指纹与 artifact 元数据
4. 回调 CubeMaster，触发 resume 流水线
5. 由 CubeMaster 注册 artifact、向节点分发、写最终模板 / job 状态

### 3.2a 模板定义状态

`t_cube_template_definition.status` 描述用户可见的模板生命周期，与上面的构建 job 行相互独立。

新建的定义行一律是 `kind=template`，从 **PENDING** 开始（`ensureTemplateDefinitionWithOptions`）。快照和暂停快照的生命周期分别记录在 `t_cube_snapshot` 和 `t_cube_pause_snapshot` 中。这张表里仍可能残留历史遗留的 `kind='snapshot'` 和 `kind='pause_snapshot'` 行：迁移 `20260824120000_backfill_snapshot_tables.sql` 只把它们复制到新表，并不删除。

停留在 CREATING 的遗留行会被 `hasActiveDefinitionBuild` 视为构建进行中。如何删除取决于 backfill 的结果：

- 如果该行已复制到 `t_cube_snapshot`，`DeleteTemplateWithOptions` 会把这个 ID 交给 `DeleteSnapshot` 处理，后者不看 `Force`，并且拒绝 CREATING。需要等快照超时 reconciler 把它标为 FAILED，再正常删除。
- 如果 backfill 没有复制该行，则走模板删除路径：普通删除会被拒绝，只能强制删除。

```
PENDING  ─┬─→ READY             所有副本均 READY
          ├─→ PARTIALLY_READY   至少一个副本 READY，且至少一个不是
          └─→ FAILED            汇总结果为没有 READY 副本，或创建时副本落库失败
                                （persistErr，见下方说明），或构建被强制删除中断

任意状态 ──→（行被删除）        删除操作会物理删除定义及其副本行；
                                模板定义没有 DELETED 状态
```

`redo` 成功时会按同样的汇总规则重新发布 READY / PARTIALLY_READY / FAILED。

**create** 时副本落库失败（persistErr），定义会以脱敏信息发布为 FAILED，但前提是该 job 仍是这个模板当前未结束的 CREATE（`publishCreateFailedIfJobActive` 在同一事务里检查 job 行）。如果期间模板被强制删除并以同一 ID 重新创建，新一代的定义不会被改动。如果该 job 新构建了 artifact，随后会清理该 artifact 及其副本行（`cleanupArtifactFully` 只删除 `cleanup_required=false` 的行；`cleanup_required=true` 的行会保留给副本清理 reconciler）。redo 等其他操作不受影响：persistErr 时仍只把 job 标为失败（后续处理）。

已知遗留（后续处理）：TC 的超时 job 清扫（`failStaleJobs`）会把处于 RUNNING 且不在 PULLING 阶段、超过一小时没有进展的 job 标为 FAILED，包括 DISTRIBUTING 和 CREATING_TEMPLATE（PENDING 和 PULLING 的阈值更短；BUILT 不会被清扫）。如果分发或副本创建超过这个时间，随后又遇到 persistErr，此时 job 已经结束，`publishCreateFailedIfJobActive` 不会写入，定义会和改动前一样停留在 PENDING，而 job 为 FAILED。

注意：副本行是逐节点写入的，persistErr 可能只是部分失败。如果 create 复用了已有 artifact（`builtFreshArtifact == false`），或者清理失败，写入成功的节点的 READY 副本行可能与 FAILED 的定义并存。因此 FAILED 的定义并不保证没有可用副本。为保证删除安全，只要还有 READY 副本行，`shouldCheckInUse` 对 FAILED 的定义仍会执行使用中检查；没有 READY 副本行的 FAILED 定义则与以前一样跳过该检查。这一保护是有意保守的：`cleanup_required=true` 的 READY 行调度不会使用，但这里也会计入，因此这类删除可能多做一次并非必需的使用中检查。这一保护只覆盖删除路径。`submitTemplateFromImage` / `SubmitTemplateCommit` 中对 FAILED 定义重新提交的分支会在没有使用中检查的情况下清理副本，但正常 API 走不到这个分支：请求校验总会生成新的模板 ID（`request_validation.go`）。

不变式：

- PENDING（以及遗留行上的 CREATING）会被 `hasActiveDefinitionBuild` 视为构建进行中，普通（非强制）删除会以 `ErrTemplateAttemptInProgress` 拒绝。强制删除会先把定义标为 FAILED（`UpdateDefinitionStatus`），再删除该行。
- 只写 job 行的 `template_status` 不会更新定义。create 的 persistErr 路径会通过 `publishCreateFailedIfJobActive` 发布 FAILED。其他失败仍然只写 job 行，目前尚未覆盖。redo 的 persistErr 以及 redo 中 `refreshTemplateReplicaSummary` / `GetTemplateInfo` 出错时，定义保持原来的状态，结果取决于原状态：
  - 定义 PENDING + job FAILED：定义原本仍是 PENDING（与 create 的 finalize 发布失败时情形相同）；
  - 定义 READY + job FAILED：模板原本是 READY。这比卡在 PENDING 更糟：模板看起来仍然可用，也仍能调度沙箱；
  - 定义不受影响：`prepareRedoTemplateReplicas` 在写定义之前就失败了。
- 并发的强制删除不会被演变成第二次失败（job 活跃期间普通删除会被拒绝）。定义行被物理删除后，两个写入方（`publishTemplateStatusWithAlias` 和 `publishCreateFailedIfJobActive`）都会得到 `ErrTemplateNotFound`。强制删除会先把 PENDING/RUNNING 的 job 标为 FAILED，再删除定义；在这段时间里 `publishCreateFailedIfJobActive` 看到的是已结束的 job，返回 `published=false` 且不报错，不改动定义。两者也会拒绝 DELETING 的定义，但这只是防御性检查：目前没有任何写入方会把定义设为 DELETING。
  已知遗留（后续处理）：上述保证只对 PENDING/RUNNING 的 job 成立。`failActiveTemplateWork` 不会把 BUILT 的 job 标为 FAILED，而 `templateJobTerminal` 把 BUILT 视为活跃。如果定义删除后 `cleanupTemplateMetadata` 失败，`deleteTemplateWithTargets` 会在 `cleanupTemplateJobs` 之前返回，BUILT 的 job 行可能残留，image-job reconciler 可能把它重放到以同一模板 ID 重新创建的新一代上。要彻底解决，需要在写入方增加"是否为最新 job"的检查，或在强制删除时把 BUILT 的 job 也标为失败。
- 发布时的别名认领条件是 `status != FAILED`：READY 和 PARTIALLY_READY 会认领请求的别名，FAILED 跳过认领。跳过认领不会释放模板已经持有的别名。手动设置别名（`SetTemplateAlias`）更严格，要求 READY。
- 创建沙箱不检查定义状态，只要求某个健康节点上有可调度的副本（`EnsureTemplateLocalityReady`）：副本为 READY 且不是 `cleanup_required`（`isReplicaSchedulableNow`）。因此定义状态是面向用户的汇总信息，而不是调度闸门。
- 两处错误文本都是公开的：定义的 `last_error` 列由 CubeOps 路由 `GET /templates/:id` 以 `lastError` 字段返回（CubeOps 会把顶层字段转为驼峰），由 CubeMaster 原生接口 `GET /cube/template` 以 `last_error` 字段返回；job 行的 `error_message` 列由 `GET /templates/:id/builds/:bid/status` 以 `message` 字段返回。只有 create 的 persistErr 路径做了脱敏：它向 job 行写入用户可读的文本，发布成功时定义也写入同样的文本（发布失败时只更新 job 行，且除定义已不存在外会追加 "; template status could not be updated"），其原始错误只进 CubeMaster 日志。`finishTemplateImageJobAfterArtifact` 的其他失败分支（分发失败、重新加载 job、redo 准备、定义注册、redo 的 persistErr，以及没有 persistErr 时 `finalizeTemplateReplicas` / 状态发布失败）仍会把原始错误写进 job 行（后续处理）。

### 3.3 `tpl merge` / migrate job

`POST /cube/template/migrate` 会提交一个 **migrate job**。CLI 命令名保持用户习惯上的 `tpl merge`，但后端 API 路径明确使用 `migrate`，强调它做的是**artifact 存储迁移**，不是“模板请求 merge”。

语义如下：

- 输入是一个已经 `READY` 的模板。
- 如果 artifact 仍在 CubeMaster 本地磁盘：
  - 优先迁到 S3（若已配置）
  - 否则上传到 TC 自己的 artifact store（`/tc/api/v1/artifact/upload`）
- 如果 artifact 已经是 S3-backed：
  - 做幂等检查
  - 尝试清理遗留的本地 ext4 副本

对**存量镜像制作出来的历史模板**，运维文档应统一采用以下口径：**`tpl merge` 解决历史 artifact 的存储收敛问题，`tpl redo` 解决节点侧重新分发 / 必要时重建问题。**

典型场景是：模板最初的 artifact 仍保存在 CubeMaster 本地盘，后续集群开启了 `s3Backed=true`，需要将这批历史 artifact 从本地盘迁移到 **S3 托管存储**。在这个场景下，应先执行 `tpl merge` 完成存储迁移；若同一次运维还需要让模板重新覆盖目标节点，再继续执行 `tpl redo`。

> **高亮提醒**
> 在默认共盘 / 共享存储拓扑下，未执行 `tpl merge` 并不意味着现有 `READY` 模板会立即失去下载能力；真正的问题是历史 artifact 仍未完成从**本地盘到 S3 托管存储**的收敛。
>
> - **存储侧**：开启 `s3Backed=true` 后，旧模板不会自动补做迁移。
> - **恢复侧**：如果本地 ext4 先丢了，再跑 `tpl merge` 也无法补救，因为已经没有可上传的文件；这时只能对可重建的 `from-image` 模板执行 `tpl redo`，回退到重建流程。

migrate job 有自己独立的状态读取路径：`GET /cube/template/migrate?job_id=...`。

### 3.4 错误映射

HTTP 层把领域错误映射为 API 错误码：

- `ErrTemplateIDRequired`、`ErrDuplicateTemplate`、`ErrNoTemplateNodes` → 参数错误
- `ErrTemplateStoreNotInitialized` → DB / store 初始化错误
- not-found → `130404`
- `ErrTemplateNotReady` → conflict

渐进式拆分会把更多错误翻译逐步下沉到 store 层。

### 3.5 Redo

`POST /cube/template/redo` 用于续跑失败的模板 job。分发阶段失败但 artifact 已为 `READY` 的 job 会复用 artifact，而不是重建；复用 `PENDING` / `BUILDING` 的 artifact 会读到半成品 ext4，因此是禁止的。若 artifact 不再可复用，redo 会退回到从 `source_image_ref` 做 full rebuild（该构建由 TC 执行，而不是依赖先前 `merge` 的结果）。

在运维文档中，`tpl merge` 应描述为**历史 artifact 从本地盘迁移到 S3 托管存储**的存储收敛动作，`tpl redo` 应描述为**节点侧重新分发 / 必要时重建**动作。只有在同一次运维同时涉及历史 artifact 迁移和节点重新覆盖时，才需要按 **先 `merge`、后 `redo`** 的顺序执行。

### 3.6 Resume 流水线

TC 上报 `BUILT` / 构建完成后，CubeMaster 执行 resume：

1. 注册远端构建产出的 artifact
2. 向目标节点分发 artifact
3. 写 template / replica / job 终态

当解析不到目标节点时，resume 会以 `ErrNoTemplateNodes` 失败，并有意不写 definition / replica 行。

### 3.7 Job 幂等

不变量 **I1**：同一模板规格最多存在一个活跃（`PENDING` / `RUNNING`）`from-image` job。

对 migrate 也有类似约束：同一模板在同一时刻最多存在一个活跃 migrate job；跨副本并发提交时，后写入者会在 DB 中让位给“更早创建的赢家”并复用其 job id，避免多个副本同时上传同一个 ext4。

## 4. 路由划分

CubeMaster 上对外暴露的 `/cube/template*` 路由：

| 路由 | 服务方 | 原因 |
| --- | --- | --- |
| POST `/cube/template`、`/from-image`、`/redo`、`/migrate`；DELETE；GET；PUT alias | CubeMaster（本地） | 涉及 job 持久化、状态编排、cubelet RPC、缓存或向 TC 转发请求 |
| GET `/cube/template/build/:id/status` | CubeMaster（本地） | `tpl commit` 的 build-status / build-watch 读取的是 master 本地 job 行 |
| GET `/cube/template/from-image?job_id=...` | CubeMaster（本地） | `from-image` job 轮询读取 master 持久化状态 |
| GET `/cube/template/migrate?job_id=...` | CubeMaster（本地） | migrate job 轮询读取 master 持久化状态 |
| GET / POST `/cube/template/compat` | 反代到 TC | 无缓存的 DB 读写 |
| GET / HEAD `/cube/template/artifact/download` | 反代到 TC | 文件服务 / S3 重定向 |
| GET `/cube/rootfs-artifact?...` 等元数据接口 | CubeMaster（本地） | 返回的是 master 维护的 artifact 行与模板元数据 |

当 artifact 存储后端为 `s3` 且 artifact 位于其中时，分发还会在
`cube.master.rootfs.artifact.direct_url` 中给 Cubelet 一个对象存储预签名 URL，
原有的 CubeMaster URL 与 token 保持不变。Cubelet 先用直连 URL 下载，不携带 Cube
token；任何失败都会回退一次到 CubeMaster URL，并在那里续传已下载的部分；两条路径都由
sha256 校验把关。在 CubeMaster 上设置 `CUBE_MASTER_ARTIFACT_DIRECT_DOWNLOAD_DISABLED=true`
可让所有下载都走 CubeMaster。

直连 URL 使用 CubeMaster 的 `CUBE_S3_*` 地址签名，因此 Cubelet 需要能访问该地址。
访问不到时，下载会在连接超时（5 秒）或响应头超时（10 秒）后回退到 CubeMaster，而不是失败；响应体连续 30 秒没有数据时同样回退。
运维说明见 one-click README 以及多节点、混合部署指南。

`RegisterTemplateRoutes`（TC 进程）只注册**无缓存纯 DB 路由**与**artifact 下载 / 内部 API**子集。两份清单由合同测试钉住，保证“模板写路由不漂移到 TC”。

## 5. 配置

### 5.1 命名

TC 读取的变量一律是 `CUBE_TEMPLATE_CENTER_*`。CubeMaster 主要读取：

- `CUBE_TEMPLATE_CENTER_ADDR`：提交构建 / artifact 上传 / 删除的内部地址
- `CUBE_TEMPLATE_CALLBACK_TOKEN`：TC 回调认证令牌（见 §6.1）

### 5.2 地址接线

- **Helm**：`cube.templateCenterEndpoint` 把集群内 Service 地址渲染进 master 的 `CUBE_TEMPLATE_CENTER_ADDR` 环境变量和 `conf.yaml` 的 `template_center_addr`。TC 侧以同样方式获得 `CUBE_MASTER_ADDR`。
- **one-click**：`cubemaster-start.sh` 默认把 `CUBE_TEMPLATE_CENTER_ADDR` 设为 `http://127.0.0.1:8090`；TC 的 `conf.yaml` 则在安装期由 `__CUBETEMPLATECENTER_*__` 占位符渲染得到。

### 5.3 向后兼容窗口

改名前的拼写（`CUBE_TC_*`、`CUBE_MASTER_*`、`CUBEMASTER_*`）仍作为 fallback 生效，并记录弃用提示（可通过 `tcconfig.Warnings()` 获取）。保留窗口的原因是：未同步更新的部署脚本否则可能静默把 artifact 写到错误目录，最后只在下载 404 时暴露。

新部署应只使用 `CUBE_TEMPLATE_CENTER_*` 命名。

### 5.4 层流式 ext4 构建

在 native 导出模式下，TC 默认优先走用户态层流式构建：将展平后的 OCI 层 tar 流直接送入 `mke2fs -t ext4 -d -`（需要带 `libarchive` 支持的 `e2fsprogs >= 1.47.1`，无需解包 rootfs 目录、loop 设备或特权）。TC 运行镜像（`ubuntu:26.04`）已内置该工具链；设置 `CUBE_TEMPLATE_CENTER_LAYER_STREAM_EXT4_ENABLED=false` 可关闭该路径。当 `mke2fs` 不支持 tar 输入、无法从 manifest 估算镜像大小，或镜像包含 `mke2fs -d -` 无法无损表达的内容（具体判定见 `layerstream.go`）时，TC 会自动回退到 rootfs 目录构建（若启用了 `CUBEMASTER_LOOP_MOUNT_EXT4_ENABLED=true` 则先尝试 loop-mount）。回退路径需要 root，因此在无特权（`CapEff=0`）的 Pod 中此类构建会失败。

## 6. 安全

### 6.1 回调认证

状态回调的 payload 会被 resume 流水线整体信任——伪造的 `BUILT` 上报里的 artifact id / sha 可能最终成为节点启动使用的 rootfs。因此该端点要求共享密钥：

- TC 发送 `X-Cube-Template-Callback-Token`
- CubeMaster 用常量时间与 `CUBE_TEMPLATE_CALLBACK_TOKEN` 比较
- 不匹配返回 `401`

为了兼容滚动升级，若 CubeMaster 未设置该变量，端点会暂时保持开放并打印一次警告。Helm、one-click 与 terraform 都会默认接好该密钥。

### 6.2 TC 内部端点

TC 的 `/tc/api/v1/*` 端点不带认证，必须保持在集群内部 / VPC 内部地址上；不要把它们直接暴露到公网。chart 默认渲染成内网 Service / 内网 LB；one-click 默认绑定 loopback。

## 7. Reconcile（对账）

### 7.1 进度快照

实时 pull 进度与 `BUILDING_EXT4` 期间的 build-step 进度共用共享 Redis 实时快照（任务处于 `RUNNING` 时叠加返回，长构建期间周期续期 TTL，并在上报 `BUILT` 前清除以避免后续阶段残留）；持久化的阶段与终态快照通过状态回调落库。

### 7.2 停滞构建检测

TC 侧 reconciler（`pkg/reconcile`）周期性扫描进度上报停止的 job，并把长期停滞的 job 标记为 `FAILED`。

### 7.3 被遗弃的构建

TC 重启会丢失内存中的构建状态。reconciler 按停滞阈值清扫卡在 `RUNNING` 的 job（默认 10 分钟一轮，可通过 `CUBE_TEMPLATE_CENTER_RECONCILE_*` 调整）并置为 `FAILED`；客户端需要重试。若已经存在 `READY` artifact，redo 会优先复用。

该机制是强制的：没有它，一次崩溃的构建会借助不变量 I1 把模板永久卡死在“已有活跃 job”的状态里。

## 8. 健康与就绪

- **CubeMaster**：`GET /notify/health` —— 不依赖 DB 或 nodemeta。
- **TC**：`GET /health` —— store 已连接且 `nodemeta` 已初始化才算就绪。

`nodemeta.Ready()` 表示“初始化已完成”，而不是“release manifest 文件存在”。`release-manifest.json` 只有 one-click 包会安装；Kubernetes 部署里没有它也不应导致 TC 就绪失败。

## 9. 存储与并发

### 9.1 副本模型与 artifact 存储

TC 的副本策略取决于 artifact 字节存在哪里：

- **本地盘 / RWO PVC**：推荐 **1 副本**。否则不同副本彼此看不到对方构建出的 ext4，请求被打到非构建副本时会 404。
- **ReadWriteMany 共享卷**：可多副本，所有副本能看到同一份 ext4 字节。
- **S3-backed**：可多副本；artifact 下载统一走 presigned URL / 302。

因此，正确结论不是“TC 永远单例”，而是：**本地盘模式通常单副本；共享存储或 S3 模式支持多副本。** CubeMaster 仍然是无状态、最适合水平扩展的一侧。

### 9.2 DB 锁

跨进程互斥（如 artifact 认领、并发迁移、对账互斥）使用 MySQL `GET_LOCK` 命名锁，取代无法跨越 CubeMaster 与 TC 的进程内 `sync.Mutex`。锁名会做归一化，以保持在 MySQL 64 字符限制内。

### 9.3 孤儿 GC

CubeMaster 上的后台清扫会移除引用计数归零（模板删除、构建失败）且超过 GC 期限的 artifact，并执行与在线删除相同的三阶段清理。

### 9.4 Job 归属

job 表没有 owner 列：TC 重启后，任何仍然存活的 TC 副本都可以对账停滞 job。进度上报会刷新停滞时钟，因此对账依赖的是共享 DB / 状态时间戳，而不是“某个固定副本拥有某个 job”。

### 9.5 Artifact 删除

删除采用三阶段最后属主清理（`cleanupArtifactFully`）：

1. **Phase 1（短事务）**：统计剩余引用，把行标为 `CLEANUP_PENDING`
2. **Phase 2（无锁、幂等）**：删除各放置节点上的 ext4
3. **Phase 3（短事务）**：复查引用与状态、删除 placement 行，并通知 TC 删除物理数据

只有 TC 删除 S3 对象 / 本地文件 / artifact 行。过去由 CubeMaster 直接删会泄漏 S3 对象，而且没有 `CLEANUP_PENDING` 行留给兜底清扫。

### 9.6 节点放置

`ArtifactNodePlacement` 行记录哪些节点持有副本，同时驱动 artifact 删除时逐节点的物理清理（即 §9.5 三阶段中的第二阶段）与下载就近性。

删除 artifact 时，CubeMaster 要依次通知每个 placement 行对应的节点删掉本地 ext4。若某个节点已经失联，这个通知永远不可能成功，整轮删除就会一直卡在 `CLEANUP_PENDING`，artifact 行和它占用的模板指纹都无法释放。

因此，当节点从节点视图缺失，或仍在视图但心跳过期持续满 15 分钟（取异步操作超时）时，该节点不再参与本轮物理清理：不向它发销毁请求，其 placement 行保留并写入 `deferred_at`；其余节点的行照常清理，随后通知 TC 删除 artifact 并释放指纹。每轮 artifact GC 会针对已恢复可达的 deferred 行，用节点当前地址重试销毁，确认成功后才删行；节点一直不可达则该行一直保留。历史回填的 `ip:` 前缀 id 不参与判定。

**范围与限制**：
- 本机制覆盖 `ArtifactNodePlacement` 行的延迟清理。模板/快照删除遇到超过宽限期的不可达节点时，不向其发 Cubelet 清理请求，并把该节点的 replica 行标记为 `cleanup_required=true` 后保留，随后继续执行 artifact 与元数据清理，删除接口因此可以先返回成功。该节点上的模板本地数据此时尚未确认删除：节点恢复后，孤儿清理会用节点当前地址补发请求，确认成功后才删行；节点一直不可达则该行一直保留，运维可见。节点恢复后，孤儿清理（每 5 分钟）与 deferred artifact GC（每 10 分钟）约在 10 分钟内收敛。用户指南与 API 的 204 描述对外说明了这一契约。
- 已完成删除、且模板与快照记录都已不存在的 `cleanup_required=true` replica 行只用于追踪节点侧数据，不再算作 artifact 的引用，因此不会阻止 artifact 收尾或把它恢复为 `READY`。模板记录仍在的 replica 照常计为引用。
- 删除时为不可达节点保留的 replica 行，用 `cleanup_required=true` 标记“节点侧数据待清理”。这个标志也用于标记需要 redo 的失败副本。删除时，节点确认清理成功后会清除该标志，因此删除完成后，只有被延迟的节点还保留带该标志的行。先清理全部节点、再删除元数据的路径（创建失败回滚、重建 FAILED 模板）在所有节点确认后同样会清除该标志。待清理的 replica 行不会被调度。这些节点恢复之前不要复用已删除的模板 id：孤儿清理按模板 id 补发清理请求。
- 不可达节点若没有对应的 replica 行（例如 locator 只来自快照或 job 记录），无处记录待清理状态，仍会发 Cubelet 请求，失败则删除失败并可重试。redo 不会跳过不可达节点；孤儿清理对超过宽限期仍不可达的节点跳过本轮请求，保留该节点的 `t_cube_template_replica` 清理记录，待节点恢复后再重试；宽限期内仍会正常发起请求。
- 节点仍在视图中时，只依据 `HeartbeatReceivedAt` 判定，即 CubeOps 最近一次持久化该节点心跳的服务端时间，以 Unix 秒存于 `t_cube_node_status.heartbeat_received_unix`，与时区无关；接收时间未知时 fail-closed。`Healthy` 和 `UnhealthyReason` 取自 Cubelet 墙钟，不参与判定：时钟偏快的节点停止心跳后仍会长期报告 Healthy。
- CubeMaster 不拿自己的时钟去减 CubeOps 时间戳，而是由每个副本记录该值最近一次变化的本地时刻，并从这一刻开始计时。比较按整秒进行，因为从数据库重建快照会丢失秒以下精度。因此 CubeOps 各副本与 CubeMaster 之间的时钟偏差不会造成误判。CubeMaster 重启后从首次看到节点时开始计时，判定最多推迟一个宽限期。
- 节点视图超过 3 分钟（大于单次同步最坏耗时）未成功同步时，不作判定；中断后首次同步成功时，所有节点重新计时。因此 CubeOps 故障或恢复都不会造成误判。超过半数节点一分钟内没有新的接收时间时，CubeMaster 输出 WARN，每分钟最多一次。
- 心跳分支依赖 `cube_ops_addr`：DB loader 或旧版 CubeOps 不提供接收时间时，只保留视图缺失判定。
- 历史回填的 `ip:` 前缀 id 来自 20260623145000 迁移中无 `node_id` 的 replica 行，不会被判为不可达。若 artifact 在已退役节点上只剩 `ip:` 行，每轮清理仍会向旧 IP 重试销毁，artifact 永远停在 `CLEANUP_PENDING`。此类行为封闭的历史存量，可用 `SELECT COUNT(*) FROM t_cube_artifact_node_placement WHERE node_id LIKE 'ip:%'` 确认，必要时手动清理。
- 用户可见延迟：15 分钟宽限期 + 最多 10 分钟 GC 周期，即节点不可达后最多 25 分钟 artifact 才终结。

deferred 行不会被自动回收：该行是"节点上可能仍有文件"的唯一记录，按时间删除会在节点回归时让这些文件静默泄漏。确认节点已永久下线后，运维可执行 `DELETE FROM t_cube_artifact_node_placement WHERE deferred_at > 0 AND node_id = '<node-id>'` 释放其行。**建议先备份，通过受控 CLI 执行，并关注相关 metrics。**

视图缺失和心跳过期这两类计时都只保存在进程内存中，按本地时钟计算。Master 重启后计时从头开始，HA 副本之间的判定时刻也可能不同。defer 是幂等的（`deferred_at = 0` 保护），即使副本判定时刻不同，也不会写坏数据；重启只会让判定最多推迟一个宽限期。日志会记录不可达起点和已持续的时间。

**升级顺序**：`deferred_at` 列由迁移 `20261112071208_artifact_placement_deferred_at.sql` 添加。必须先执行迁移，再滚动升级 CubeMaster / CubeTemplateCenter；否则 GC 扫描和 TC backstop 会因列不存在而报错。`CUBE_AUTO_MIGRATION=false` 时，需先手动执行迁移 SQL，再启动新版本。心跳接收时间由迁移 `20261119125300_node_heartbeat_received_unix.sql` 添加，需先执行迁移并完成全部 CubeOps 副本升级。已有行保持 0，不做时区不可靠的回填；在线节点在下一次心跳后恢复该判定，迁移前已永久失联且仍留在视图的节点保持 fail-closed。滚动升级期间接收时间可能缺失或陈旧：旧副本既不上报该时间，冲突更新时也不推进该列，之后从数据库重建快照时可能读到陈旧值。这可能延后清理，也可能把在线节点误判为不可达；在全部 CubeOps 副本升级完成前，不要依赖该判定。回滚时须先把 CubeMaster、CubeTemplateCenter 和全部 CubeOps 副本退回旧版本，再执行 Down 迁移：新版本仍在运行时，删除 `deferred_at` 会使 GC 扫描和 TC backstop 报错，删除 `heartbeat_received_unix` 会让所有心跳写入失败，节点随之变为不健康、不可调度。

### 9.7 共享 artifact 存储

TC 写 ext4，CubeMaster 通过 `/cube/template/artifact/download` 把它提供给 cubelet——两个进程必须看到同一份 artifact 字节，或者都能通过同一套 S3 路径 / presigned URL 找到它。

- one-click：同机文件系统共享
- Helm：同一个 PVC（本地盘模式时通过同节点亲和保证 master / TC 共置）
- `s3Backed=true`：由对象存储统一承载 artifact 字节

因为 artifact 存储是共享的 / 可寻址的，构建期记录的路径与对象引用对 reconciler 始终有效，即使中途发生 TC 重启也不需要把 job “绑死”在某个实例上。

当对象存储才是持久副本时，TC 写出的 ext4 并不是副本，只是构建中间产物。因此 TC
在构建收尾阶段就把它删掉，构建节点不会再“每构建一次就多留一个 artifact”：

- 上传成功（`s3` 后端）：在 BUILT 上报成功后立即删除本地副本。这类 artifact 由
  CubeMaster 从对象存储流式读取，本地文件此后不会再被任何流程读到。
- 上传失败：构建上报 FAILED，本地副本同样删除。旧行为是照样上报 BUILT、不写
  storage backend，此时 artifact 由 TC 的磁盘提供——只有 Master 恰好共享该副本的
  artifact 目录时才成立，换成远端 Master 或第二个 TC 副本就取不到了。

两种情况会保留本地文件：`CUBE_ARTIFACT_STORE_BACKEND=fs` 时存储根可能就是同一个
目录，文件本身就是持久副本；以及上传成功但没能记录下载 URL 时，Master 对这类记录
返回 502（并不会回退读 TC 的磁盘），保留字节是此时唯一的可恢复副本。

## 10. 已知限制与后续项

以下问题在当前版本里仍然存在：

- **37 天预签名 URL 不刷新。** 上传到 S3 的 artifact 在构建时记录长时效 presigned URL；没有单独的刷新任务，超过时效后需要 redo 或重新 merge / rebuild 才会得到新 URL。
- **`hasActiveJob` 不含 `BUILT`。** 幂等窗口覆盖 `PENDING` / `RUNNING`；已 `BUILT` 但 resume 流水线还在分发时，重复创建可能发起第二次分发，而不是挂到第一次上。
- **envd 时代的 redo 直接 `FAILED`。** 对旧版进程内构建器产出的模板，若缺少可复用 artifact 记录，redo 会快速失败而不是自动重建；这类模板请从源镜像重新创建。
- **TC 仍依赖 CubeMaster 包。** TC 复用 CubeMaster 的 config loader、log、recovery、nodemeta 与 templatecenter store 包，所以当前 `go.mod` 里仍需要 `replace`。把共享部分抽到 `pkgs/` 仍是后续工作。
