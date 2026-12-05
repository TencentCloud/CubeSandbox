# 升级

CubeSandbox 的控制面为无状态 Deployment，可直接通过 `helm upgrade` 滚动升级；计算面由 Operator 为每个计算节点维护一个 `cube-node` StatefulSet（Big Pod）。**升级 `cube-node` 运行时镜像或修改其 Pod 模板会重建 Big Pod**，因此在生产环境中升级计算节点时，**强烈推荐采用分批蓝绿 / 灰度滚动升级**，将已有计算节点分批隔离、升级、验证并切流，把风险和影响面严格控制在单批内。

## 升级方式选型

| 升级场景 | 推荐方式 | 对存量沙箱的影响 |
| --- | --- | --- |
| 升级计算节点运行时（生产推荐） | **[分批蓝绿 / 灰度滚动升级](#计算节点蓝绿--分批滚动升级推荐)** | **风险可控**：未选中批次不受影响；目标批次提前隔离排空可零中断，或由 `pause-resume` 自动暂停与恢复 |
| 仅升级控制面组件 | **[仅升级控制面](#仅升级控制面)** | **无影响**（冻结计算节点滚动，仅滚动控制面 Deployment） |
| 仅升级 shim / kernel / guest 等工具链产物 | 直接更新对应 Installer 镜像 tag | **无影响**（不重建 Big Pod，仅作用于后续新创建的沙箱） |

::: tip 升级前确认
- **从 `v0.8.0` 及更早版本升级到 `v0.9.0`**：计算节点工作负载已由旧 DaemonSet 改为每节点 StatefulSet，无法保留旧节点存量沙箱，请先阅读[从旧 DaemonSet 迁移（v0.8.0 → v0.9.0）](#从旧-daemonset-迁移)。
- 若本次跨版本升级涉及数据库表结构变更（尤其是从 `v0.8.0` 及更早版本升级且使用 PostgreSQL），请先阅读文末[数据库与版本迁移注意事项](#数据库与版本迁移注意事项)。
- 建议每次升级只修改 `runtime-values.yaml` 中需要变更的镜像 `tag`，各镜像对应哪条工作负载见[工作负载分工与重建边界](#工作负载分工与重建边界)。
:::

**从使用旧生命周期服务的版本升级时，不能直接滚动更新。** 先暂停生命周期写入和入口唤醒，排空旧服务已受理的操作，并暂停可能重建旧服务的自动化。再以前台级联方式删除旧 Deployment，等其 ReplicaSet 和 Pod 全部消失。仅将 Deployment 缩容到零不够。

Chart 只在目标命名空间按 release 实例和组件标签检查这些资源；不代为删除，也不检查其他 release 或命名空间。可在带有实际 release、Chart 和命名空间的 `helm upgrade` 命令中加入 `--dry-run=server` 做在线预检，`helm template` 不能代替。回退同样需要反向交接，恢复版本匹配的控制面、节点、Proxy、Chart 和配置；单独运行 `helm rollback` 不够。进入以下步骤前请先查看[沙箱生命周期](../lifecycle.md)。

---

## 计算节点蓝绿 / 分批滚动升级（推荐）

通过 `cubeNode.statefulSet.rollout`，可以将集群中**已有的计算节点**按标签分组（例如蓝组 / 绿组）或按节点名分批滚动升级：

- **分批隔离变更**：每次 `helm upgrade` 仅替换当前批次节点的 `cube-node` Big Pod，**其余批次节点保持旧版本运行，不重启、不中断业务**。
- **两种排空方式可选**：
  - **零中断切换（生产高敏业务推荐）**：升级某批节点前，先用 `cubeopscli node isolate` 隔离该批节点，让新沙箱落到其余批次，待该批存量沙箱自然结束后再升级。
  - **自动暂停恢复（默认 `pause-resume`）**：若业务可接受短暂暂停与重连，直接执行 `helm upgrade` 即可，Operator 会自动隔离节点、暂停运行中沙箱、重建 Pod 并在健康后恢复本次暂停的沙箱。
- **平滑放量不重复重启**：第一批验证通过后再切到下一批，已升级到目标版本的节点在后续批次中**不会重复重启**。

```mermaid
flowchart LR
  A["1. 给已有计算节点分组<br/>（如绿组 / 蓝组，或指定批次）"] --> B["2. 仅升级第一批（绿组）<br/>（蓝组保持旧版本承接业务）"]
  B --> C["3. 验证绿组就绪与<br/>新沙箱创建正常"]
  C --> D["4. 绿组承接新流量<br/>继续升级剩余批次（蓝组）"]
  D --> E["5. 清空过滤条件并<br/>执行 helm test 验收"]
```

### 滚动范围控制参数

通过 `cubeNode.statefulSet.rollout` 控制本次 `helm upgrade` 滚动哪些已有计算节点（默认全量滚动）：

| 参数 | 默认值 | 说明 |
| --- | --- | --- |
| `enabled` | `true` | `false` 时冻结所有已有计算节点（不重启 Big Pod），适合仅升级控制面 |
| `nodes` | `[]` | 按 K8s 节点名（即节点 ID）或 `InternalIP` 指定升级批次 |
| `nodeSelector` | `{}` | 按节点标签筛选升级批次（如蓝/绿分组）；与 `nodes` 同时指定时取交集 |
| `excludeNodes` | `[]` | 排除暂不升级的节点，优先级高于 `nodes` 和 `nodeSelector` |

### 第 1 步：给已有计算节点划分批次

对于多节点集群，推荐给已有计算节点打上分组标签（例如分为 `green` 和 `blue` 两组，或按比例分为 `canary` / `batch-1` / `batch-2`）：

```bash
# 第一批（绿组 / 灰度组，建议先选少量节点）
kubectl label nodes <worker-01> <worker-02> cube.tencent.com/upgrade-group=green --overwrite

# 第二批（蓝组 / 其余节点）
kubectl label nodes <worker-03> <worker-04> cube.tencent.com/upgrade-group=blue --overwrite
```

> 节点较少时，也可以跳过打标签，直接在第 2 步用 `cubeNode.statefulSet.rollout.nodes={worker-01}` 按节点名指定批次。

### 第 2 步：更新镜像版本并先升级第一批（绿组）

在本地 `runtime-values.yaml`（与首次安装一致的 values 文件）中更新需要升级的镜像 `tag`，例如：

```yaml
images:
  cubelet:
    tag: v0.8.0
  # 需要一起升级控制面或工具链时再补上对应键，例如：
  # master:
  #   tag: v0.8.0
  # cubeShim:
  #   tag: v0.8.0
```

执行 `helm upgrade`，仅滚动绿组计算节点（蓝组保持旧版本不动）：

```bash
# 方式 A：按分组标签升级绿组
helm upgrade cube ./deploy/kubernetes/chart -n cube-system \
  -f runtime-values.yaml --wait --timeout 20m \
  --set cubeNode.statefulSet.rollout.enabled=true \
  --set 'cubeNode.statefulSet.rollout.nodes={}' \
  --set 'cubeNode.statefulSet.rollout.excludeNodes={}' \
  --set cubeNode.statefulSet.rollout.nodeSelector.'cube\.tencent\.com/upgrade-group'=green
# TKE 等环境继续叠加首次安装时使用的 values-tke.yaml
```

若不打标签、直接按节点名灰度，等价命令为：

```bash
# 方式 B：直接按节点名（或 InternalIP）指定批次
helm upgrade cube ./deploy/kubernetes/chart -n cube-system \
  -f runtime-values.yaml --wait --timeout 20m \
  --set cubeNode.statefulSet.rollout.enabled=true \
  --set 'cubeNode.statefulSet.rollout.nodes={worker-01,worker-02}' \
  --set cubeNode.statefulSet.rollout.nodeSelector=null \
  --set 'cubeNode.statefulSet.rollout.excludeNodes={}'
```

### 第 3 步：验证绿组节点就绪

确认绿组的 `cube-node` Pod 已切换为新镜像并处于 `Ready`：

```bash
kubectl get pods -n cube-system -l app.kubernetes.io/component=cube-node -o wide
kubectl get statefulset -n cube-system -l app.kubernetes.io/component=cube-node
```

确认绿组节点已重新注册到 CubeOps 且状态健康，并创建测试沙箱验证功能正常：

```bash
kubectl -n cube-system exec deploy/cube-cubemastercli -- \
  sh -lc 'cubeopscli --address "$CUBEOPSCLI_ADDRESS" --port "$CUBEOPSCLI_PORT" node list'
```

若升级钩子失败，可查看保留下来的 `*-node-rollout-wait` Job 日志定位原因。

### 第 4 步：切换并升级剩余批次（蓝组）

绿组验证无误并稳定承接流量后，再升级蓝组：

```bash
# 升级蓝组（方式 A：切到蓝组标签）
helm upgrade cube ./deploy/kubernetes/chart -n cube-system \
  -f runtime-values.yaml --wait --timeout 20m \
  --set cubeNode.statefulSet.rollout.enabled=true \
  --set 'cubeNode.statefulSet.rollout.nodes={}' \
  --set 'cubeNode.statefulSet.rollout.excludeNodes={}' \
  --set cubeNode.statefulSet.rollout.nodeSelector.'cube\.tencent\.com/upgrade-group'=blue
```

若集群分为 2 批以上，按同样方式依次推进后续批次。全部批次完成后，清空过滤条件恢复默认全量配置（**已升到目标版本的节点不会重复重启**）：

```bash
helm upgrade cube ./deploy/kubernetes/chart -n cube-system \
  -f runtime-values.yaml --wait --timeout 20m \
  --set cubeNode.statefulSet.rollout.enabled=true \
  --set 'cubeNode.statefulSet.rollout.nodes={}' \
  --set cubeNode.statefulSet.rollout.nodeSelector=null \
  --set 'cubeNode.statefulSet.rollout.excludeNodes={}'
```

### 第 5 步：最终验收

```bash
helm test cube -n cube-system --timeout 20m --logs
```

### 回滚当前批次

在第一批（绿组）验证阶段若发现新版本异常，蓝组全程未受影响，可立即回滚：

- **先隔离异常批次**：`cubeopscli node isolate <worker-01> <worker-02>`，让新流量继续由未升级的蓝组承接。
- **回退版本**：
  - 若目标历史 revision 开启了滚动且覆盖本次灰度节点，直接执行 `helm rollback cube <revision> -n cube-system --wait --timeout 20m`（原本就在旧版本的蓝组不会重启）。
  - 若历史 revision 处于冻结态或未包含该批次节点，请改用 `helm upgrade` 填回旧版镜像并显式指定绿组节点，避免回滚后节点仍被冻结。
- **取消进行中的暂停恢复升级**：使用支持 `pause-resume` 的 Chart 与 Operator 恢复旧配置，让 Operator 自动恢复已暂停的沙箱并撤销本次隔离。

### 关键机制与注意事项

- **默认策略 `pause-resume` 行为**：重建 `cube-node` Pod 前，Operator 会自动隔离节点并暂停运行中沙箱，新 Pod 健康后**仅恢复本次升级暂停的沙箱**。不要求固定 Pod IP，**既有网络连接不会保留**（客户端需重连）；若存在可用远端快照且原节点不可调度，沙箱可能恢复到其他兼容节点。
- **并发度与超时设置**：通过 `cubeNode.statefulSet.maxUnavailable`（默认 `1`）限制单批内同时更新的节点数。高密度节点可在 `cubeNode.statefulSet.upgradeStrategy.pauseResume` 下调整 `drainTimeoutSeconds`、`pauseConcurrency` 和 `resumeConcurrency`，并同步调大 `cubeNode.statefulSet.rolloutTimeoutSeconds` 与 Helm `--timeout`。排空超时会阻止重建 Pod。
- **清理残留过滤参数**：Helm 会记住上一次的滚动范围，使用 `--reuse-values` 时务必显式清空不再需要的过滤条件；且 `rollout.enabled=false` 不能与非空的 `nodes` / `nodeSelector` / `excludeNodes` 同时使用。
- **核对节点名单**：`nodes` 包含无效节点或筛选结果为空时，升级检查会直接报错并阻止开始新的 Pod 替换（已替换 Pod 的节点会继续完成恢复）。
- **重试预拉失败与验收差异**：解决镜像拉取故障后用相同配置重跑 `helm upgrade`，新一轮会复用尚在拉取的预拉 Pod 并重建失败的预拉 Pod。`helm upgrade --wait` 只等待目标批次与进行中的恢复；`helm test` 还会检查未选中节点的当前版本健康度，且异常节点会占用全局 `maxUnavailable` 配额。

::: tip 补充：通过弹性扩容新节点替换旧节点
如果你的集群具备弹性扩容余量、希望不等待旧节点排空即可立即切流，也可以利用 `rollout.enabled=false` 的特性：先以 `rollout.enabled=false` 执行 `helm upgrade` 冻结旧节点并更新模板 → 扩容新计算节点并打上 `cube.tencent.com/cube-node=true` 标签（新节点会自动直接按最新模板拉起新版 `cube-node`）→ 验证新节点后隔离旧节点 → 待旧节点存量排空后摘标签下线，最后恢复 `rollout.enabled=true`。
:::

---

## 仅升级控制面

如果本次只发布控制面组件（如 `cube-api`、`cube-master`、`cube-ops`、`cube-webui` 等），关闭计算节点滚动并清空残留筛选条件即可（仅修改控制面镜像 tag，避免顺带触发辅助 DaemonSet 更新）：

```bash
helm upgrade cube ./deploy/kubernetes/chart -n cube-system --reuse-values --wait \
  --set-string images.api.tag=<tag> \
  --set cubeNode.statefulSet.rollout.enabled=false \
  --set 'cubeNode.statefulSet.rollout.nodes={}' \
  --set cubeNode.statefulSet.rollout.nodeSelector=null \
  --set 'cubeNode.statefulSet.rollout.excludeNodes={}'
```

确认控制面 Deployment 滚动完成：

```bash
kubectl get deploy -n cube-system
kubectl rollout status deploy/cube-master -n cube-system
```

---

## 工作负载分工与重建边界

计算面拆分为四条工作负载，**日常升级只需修改对应组件的镜像 tag**，避免顺手改动 Big Pod 模板字段导致意外重建。

### 镜像键与工作负载对照

| 升级内容 | 目标工作负载 | values 镜像键 | 是否重建 Big Pod |
| --- | --- | --- | --- |
| `cubelet`（含内嵌网络运行时） | **Big Pod**（`cube-node` StatefulSet） | `images.cubelet` | **是** |
| `wait-node-prep` init / Bootstrap 就绪标记 | **Big Pod** / **Bootstrap** | `images.waitNodePrep` | **是** |
| shim / kernel / guest 工具链产物 | **Installer**（`cube-node-installer`） | `images.cubeShim`、`images.cubeKernel`、`images.cubeGuest` | 否 |
| node-init / 节点预检逻辑 | **Bootstrap**（`cube-node-bootstrap`） | `images.nodeInit` | 否 |
| PVM 宿主机换核脚本 | **PVM**（`cube-node-pvm`） | `images.pvmHostBootstrap` | 否（改参数时节点可能 reboot） |

### 也会触发 Big Pod 重建的配置变更

除升级 Big Pod 镜像外，以下操作同样会改变 Pod 模板并触发 Big Pod 重建（请勿在非维护窗口随意修改，或按上述分批蓝绿流程执行）：

- 增删 Big Pod 容器、修改容器名 / `volumeMount` / `securityContext` / 资源配额
- 修改 `cubeNode.env`、`cubeNode.podAnnotations`、网络相关 env、`global.timezone`
- 修改 `wait-node-prep` 的 env 或 mount
- 手动删除 `cube-node` Pod

若修改了 `bootArgs` / `prepGeneration` 等节点准备策略、担心误伤 Big Pod 模板，可在变更前运行守卫脚本检查模板零 diff：

```bash
sh deploy/kubernetes/chart/scripts/test-big-pod-inplace-guard.sh
```

---

## 专项维护与低频操作

以下为低频基础设施变更、故障恢复与历史版本迁移操作，日常镜像升级无需关注。

### 下线计算节点

1. 隔离节点并停止新沙箱调度：`cubeopscli node isolate <node>`，同步执行 `kubectl cordon <node>`。
2. 等待或主动排空该节点上的存量沙箱。
3. 移除计算标签：`kubectl label nodes <node> cube.tencent.com/cube-node-`。
4. 确认 Big Pod 消失（TKE 上同时确认 `VpcIPClaim` 已清理），再执行 `cubeopscli node rm <node>`。

::: tip TKE 节点永久失联清理
TKE 节点消失或长期 `NotReady` 时，Operator 会保留 `VpcIPClaim` 和零副本 StatefulSet。确认旧实例已停机且 CNI 接入已清理后，再手动删除对应 claim 和 StatefulSet。
:::

### 恢复卡住的 Big Pod 滚动

使用以下命令回退到包含发布检查钩子的健康 revision：

```bash
helm rollback cube <revision> -n cube-system --wait --timeout 20m
```

Operator 仅在 StatefulSet 已观察到恢复后的模板、且 Pod 未 Ready 并仍属于错误版本时，才优雅替换卡住的 Pod。若需回退到不含钩子的旧版本，Helm 不会等待计算面完成；也可保留当前 Operator 镜像，改用 `helm upgrade` 重新应用旧版 Big Pod 配置。

### 切换 Big Pod 网络模式

`cubeNode.hostNetwork` 默认为 `false`（**推荐的 Pod 网络**，可避免与 Cilium / Calico 等 CNI 及宿主机服务冲突，详见[安装 · cube-node 网络与 Pod 重建](./install.md#_8-3-cube-node-网络与-pod-重建)）。设为 `true` 时使用节点 IP，仅支持 `pause-resume`，启用前请确认不与 CNI、宿主机服务端口及宿主路由冲突。

切换网络模式**不是**滚动升级，且**切换 `hostNetwork` 模式需要重启计算节点机器**（以彻底清理宿主机残留的网络状态，避免新旧模式冲突）：

1. 保持原网络配置，停止新沙箱调度并排空计算节点。移除计算标签，让 Operator 下线 `cube-node` StatefulSet（若此前关闭了 `cubeNode.statefulSet.deleteOnUnlabel`，先在**原网络模式**下将其设为 `true`）。
2. 确认旧 StatefulSet 和 Pod 已全部删除（TKE 切出 Pod 网络时同步确认旧 `VpcIPClaim` 已清理），然后**重启计算节点机器**。
3. 使用新的 `cubeNode.hostNetwork` 值执行 `helm upgrade`。在 Helm 等待期间确认 `cube-node-template` ConfigMap 已显示新模式，再恢复计算标签。等待节点重新注册后运行 `helm test` 并恢复调度。

不要使用旧 DaemonSet 的宿主机清理脚本（它会删除运行时数据），也不要跨网络模式使用 `helm rollback` 或 `--atomic`。

### 修改 JuiceFS 开关或存储配置

对已有 release **开启、关闭或修改** JuiceFS 配置（挂载路径、root、元数据/对象后端、镜像或挂载参数）时，Helm preflight Hook 会拦截变更并要求显式确认（`cubeJuiceFS.lifecycleChangeAck: true`），原因是这三类变更都会影响计算节点：

- **开启 JuiceFS**：会修改 `cube-node` Pod 模板，触发计算节点 Big Pod 重建。
- **关闭 JuiceFS**：会删除 `cube-juicefs` DaemonSet 并卸载全部节点的 FUSE 挂载，因此集群中**不能再有 JFS 后端的存量沙箱**。
- **修改存储/挂载配置**：`cube-juicefs` DaemonSet 默认使用 `OnDelete` 策略（避免升级时直接卸载正在使用的 FUSE 挂载），新模板需在节点无运行中 JFS 沙箱后手动删除该节点的 `cube-juicefs` Pod 才会生效。

操作步骤：

1. 按变更类型完成前置准备：关闭前清空所有 JFS 后端沙箱；开启或修改配置时安排好对应节点的维护窗口（或提前排空受影响节点）。
2. 为本次升级临时设置 `cubeJuiceFS.lifecycleChangeAck: true` 执行 `helm upgrade`。
3. 升级完成后将其改回 `false` 再执行一次相同的 `helm upgrade` 清除一次性确认（不会重启工作负载）。若为修改配置，再逐节点删除已排空节点上的 `cube-juicefs` Pod 使新模板生效。

不要用 `helm rollback` 或 `helm upgrade --atomic` 回退到不含该 preflight Hook 的旧 revision；修改或关闭 JuiceFS 时请始终使用带 `lifecycleChangeAck: true` 的 `helm upgrade`。

### 修改 PVM 内核参数（会触发节点重启）

日常仅更新 `images.pvmHostBootstrap` 且指纹仍匹配时，通常**不会**重新触发 `pvm-not-ready` 门闩或重启。

若需主动修改 `bootstrap.pvmHostKernel.bootArgs` 或 kernel pattern（预期指纹变化并重启节点），建议先排空节点沙箱，再在 `helm upgrade` 前手动打维护门闩（`value=maintenance`）：

```bash
# 1. 确认 CNI、kube-proxy 能容忍该 NoSchedule 污点
kubectl taint node <pvm-node> \
  cube.tencent.com/pvm-not-ready=maintenance:NoSchedule --overwrite

# 2. 更新 runtime-values.yaml 中的 bootstrap.pvmHostKernel 配置后升级
helm upgrade cube ./deploy/kubernetes/chart -n cube-system \
  -f runtime-values.yaml
```

节点重启恢复且新 PVM init 校验 live 指纹匹配后会自动清除该污点。关闭某节点的 PVM 只需去掉其 `allow-pvm-bootstrap` 标签（不要仅改 `cubeNode.pvmGuestKernel.enabled=false`）。详见[架构说明 · PVM](./architecture.md#pvmcube-node-pvm)。

### 数据库与版本迁移注意事项

::: warning 数据库表结构迁移
- MySQL 和 PostgreSQL 均应先完成所需数据库迁移，再将流量切到依赖新表结构的组件版本。CubeMaster、CubeOps 和 CubeTemplateCenter 默认在启动时自动执行迁移；设置 `CUBE_AUTO_MIGRATION=false` 时，请在启动新版组件前带外执行迁移。
- **PostgreSQL 从 `v0.8.0` 及更早版本升级**：若迁移向现有表添加列（`ADD COLUMN`），旧版连接上的缓存查询可能返回 `SQLSTATE 0A000`（[Issue #2380](https://github.com/TencentCloud/CubeSandbox/issues/2380)）。请先将读取受影响表的旧实例全部摘流并停止（注意 CubeOps 默认 `RollingUpdate` 且 `maxSurge: 1`，若 CubeMaster 配置了多副本 `RollingUpdate` 同样需确认所有旧副本已停止），再启动新版组件或执行带外迁移，待迁移成功且新连接建立后再恢复流量。
:::

::: info 历史架构迁移顺序（cube-master → cube-ops）
仅当从旧版无 CubeOps 架构向 CubeOps 架构迁移时，请按以下顺序操作以避免端点不一致：
1. 先启动并确认 **CubeOps** 可达（新版 cubelet 的 `meta_server_endpoint` 指向 CubeOps，不可达会 fail-fast）。
2. 再启动 **CubeMaster**（配置了 `cube_ops_addr` 且 CubeOps 不通时会 fail-fast）。
3. 切流期不要在同集群混跑上报 `:8089` 的旧 cubelet 与上报 `:3010` 的新 cubelet；建议逐节点替换或停机切换后再恢复。
:::

### 从旧 DaemonSet 迁移

适用于从 `v0.8.0` 及更早版本升级到 `v0.9.0` 的集群：在 `v0.8.0` 到 `v0.9.0` 之间，计算节点 `cube-node` 从旧的 DaemonSet 架构迁移为由 Operator 管理的每节点 StatefulSet。**该跨版本升级不支持热迁移，升级前必须先清理/销毁旧计算节点上的全部存量沙箱。**

**推荐方式（直接在新计算节点上安装 `v0.9.0`）：**

由于 `v0.9.0` 之前的 Kubernetes 部署均为 Preview 版本，建议按以下方式干净过渡，避免旧机器遗留宿主机状态：

1. 隔离旧计算节点，等待在途调度结束，并**清理/销毁旧计算节点上的全部存量沙箱**（见[节点运维](../node-operations.md)）。
2. 删除旧版 `cube-node` 与独立 `ops-agent` DaemonSet，摘除旧计算节点标签并下线旧机器。
3. 准备新的计算节点机器，打上计算角色标签与污点后，直接安装/升级到 `v0.9.0`（从 values 中移除已废弃的 `cubeNode.workloadMode` 和 `cubeNode.updateStrategy`）。

**备选方式（原地复用旧计算节点）：**

若必须复用原有节点机器，请严格按以下步骤操作：

1. 隔离计算节点，等待在途调度结束并销毁全部存量沙箱，见[节点运维](../node-operations.md)。
2. 删除旧 `cube-node` 和独立 `ops-agent` DaemonSet，等待旧 Pod 退出；在已排空节点上以旧沙箱网段作为 `CUBE_NETWORK_CIDR` 执行 `cleanup-node-host.sh`。若本次同时切换 `cubeNode.hostNetwork` 模式，请**重启计算节点机器**。
3. 从 values 中删除 `cubeNode.workloadMode: daemonset`，通过 `cubeNode.hostNetwork` 选择网络模式，将 `cubeNode.updateStrategy` 替换为 `cubeNode.statefulSet.maxUnavailable`。本次升级临时设置 `cubeNode.hostNetworkChangeAck: true`，升级完成后移除（确认项本身不会改变 Pod 模板）。
4. 运行 `helm test` 核验 Operator 与受管 StatefulSet 后再恢复调度。

不要用 `helm rollback` 或 `--atomic` 回退到旧 DaemonSet revision。

### 卸载重装（最后手段）

```bash
helm uninstall cube -n cube-system
sudo ./deploy/kubernetes/chart/scripts/cleanup-node-host.sh
helm upgrade --install cube ./deploy/kubernetes/chart \
  -n cube-system -f runtime-values.yaml
```

该操作仅清理 Chart 管理的对象；宿主机 hostPath 或内核改动需结合清理脚本与平台 runbook 另行处理。

---

## 下一步

- [架构说明](./architecture.md)
- [Helm 安装](./install.md)
- [节点运维](../node-operations.md)
- [常见问题](./faq.md)
