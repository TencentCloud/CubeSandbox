# 升级

CubeSandbox 的控制面为无状态 Deployment，可直接通过 `helm upgrade` 滚动升级；计算面各节点组件均由 Operator 按节点管理，支持通过 `nodeRollout` 统一分批蓝绿 / 灰度升级。**升级 `cube-node` 运行时镜像或修改其 Pod 模板会重建 Big Pod**，因此在生产环境中升级计算节点时，**强烈推荐采用分批蓝绿 / 灰度滚动升级**，将已有计算节点分批隔离、升级、验证并切流，把风险和影响面严格控制在单批内。

## 升级方式选型

| 升级场景 | 推荐方式 | 对存量沙箱的影响 |
| --- | --- | --- |
| 升级计算节点运行时（生产推荐） | **[分批蓝绿 / 灰度滚动升级](#计算节点蓝绿--分批滚动升级推荐)** | **风险可控**：未选中批次不受影响；目标批次提前隔离排空可零中断，或由 `pause-resume` 自动暂停与恢复 |
| 仅升级控制面组件 | **[仅升级控制面](#仅升级控制面)** | **无影响**（冻结计算节点滚动，仅滚动控制面 Deployment） |
| 仅升级 shim / kernel / guest 等工具链产物 | 更新对应 Installer 镜像 tag（可配合 `nodeRollout` 分批灰度） | **无影响**（不重建 Big Pod，仅作用于后续新创建的沙箱） |

::: tip 升级前确认
- **保留出网配置**：备份各节点 `Cubelet/dynamicconf/conf.yaml`。同节点升级会保留节点本地网络配置，含 `common.dns_learn_server_ip_check_enabled`（缺键写入 `false`）。升级后节点继续按旧路径学习，直到运维把该键改成 `true`。详见[平台全局出网策略](../network-policy.md#平台全局出网策略)。每次升级仍需通过 `-f runtime-values.yaml` 指定 DNS 和全局白名单 `cubeNode.operatorAllowOut`，使用 `[]` 清空白名单。
- **计算节点内核：** CubeEgress 要求计算节点 Linux 内核 **≥ 5.4.259**。见[出网安全代理 · 宿主机内核](../security-proxy.md#宿主机内核)。
- **Cubelet 与 CubeEgress 一起升级：** 共享 IP 的 L3 回落由 CubeVS 写入 `ingress_sessions`，再由 CubeEgress 读取。同一次计算节点升级里应用新 chart，并同时更新 `images.nodeInit`、`images.cubelet` 和 `images.cubeEgress`。chart 只把宿主机目录 `/sys/fs/bpf/cube-egress` 挂进 CubeEgress，node-init 会创建该目录。CubeEgress 保留 `CAP_SYS_ADMIN`，worker 保持 root，以便查找 `ingress_sessions`。chart 为 CubeEgress 设置 `seccompProfile: RuntimeDefault`；Docker 和 containerd 的 RuntimeDefault 在容器带有 `CAP_SYS_ADMIN` 时允许 `bpf()`。Cubelet 仍把 `ingress_sessions` pin 在 `/sys/fs/bpf/ingress_sessions`，并把同一张表再 pin 到 `/sys/fs/bpf/cube-egress/ingress_sessions`。该子目录挂到容器内 `/sys/fs/bpf` 之后，CubeEgress 看到的是 `/sys/fs/bpf/ingress_sessions`。master 打开这张表后，master 和 worker 0 允许 lookup、`BPF_OBJ_GET` 和 map info，以便在导出 pin 被替换时 reload；其余 worker 只能 lookup。CubeEgress 最多等待 10 秒，直到宿主机导出 pin `/sys/fs/bpf/cube-egress/ingress_sessions` 出现（容器内路径是 `/sys/fs/bpf/ingress_sessions`）。超时后仍找不到这张表时，具名 L7 规则继续服务，L3 回落保持关闭，`/admin/v1/health` 返回 `fallback_ready: false`。pin 随后出现时，worker 0 会 reload nginx。Cubelet recover 重新挂上 TAP 程序后，会把残留的 `/56` 和 `/48` L7 行收敛到 `/58`，并且只在这次改写发生时递增 `policy_version`，让已建立的 L7 连接重新打标。这次收敛完成前，残留 `/56` 或 `/48` L7 行可能在 `/56` 回落查找里挡住更短的 L3 放行。
- **全局出网策略**：复用节点旧配置文件时完整保留 `common.global_egress_policy`，不补齐缺失字段。整个块缺失或为 `null` 时保持关闭且无列表；无旧文件的新节点默认开启全局黑名单，启用 14 条 IPv4 网段。沙箱要访问黑名单网段内的服务时，把对应网段、单 IP（写成 `IP/32`）或 `IP+协议+端口` 写入全局白名单 `cubeNode.operatorAllowOut`。新节点启用默认黑名单后，沙箱若要访问集群 Service/Pod 网段或 CubeProxy ClusterIP，把对应 CIDR 或 `IP:port:tcp` 写入这份白名单。节点 IPv4 DNS 只自动写入白名单的 TCP/UDP 53，解析到 ClusterIP 之后的连接仍需白名单条目。Chart 的 Service CIDR preflight 检查沙箱网段与集群 Service CIDR 是否重叠。沙箱访问 Service 或 Pod 网段仍由 `cubeNode.operatorAllowOut` 单独配置。计算节点或管控服务使用公网 IP 时，把这些地址写成 `IP/32` 或网段加入黑名单。原已开启拒绝的节点需核对重叠的全局白名单和节点显式配置的 DNS（TCP/UDP 53）：最长掩码优先，最终命中白名单后仍要经过沙箱策略（含 L7）。先在金丝雀节点用 `sudo cubevsmapdump --map global_egress` 核对。回退到旧版仅含拒绝规则的实现后，拒绝重新优先，可能中断访问。若节点上已有 Cubelet 二进制但 `conf.yaml` 丢失，部署会中止，需恢复文件再重试。
- **从 `v0.9.0` 及更早版本升级**：开启全局策略前显式配置所需的 `deny_out` 网段。计算节点或管控服务使用公网 IP 时，把这些公网 IP（写成 `IP/32`）或网段加入黑名单。沙箱仍仅在有域名或 L7 域名规则时自动放行 DNS。先在金丝雀节点验证 `dns_learn_server_ip_check_enabled: true` 并核对 `dns_learn_ipchk`，再推广该校验。详见[升级方案](../network-policy.md#upgrade-from-v0-9-0)。
- **从 `v0.8.0` 及更早版本升级到 `v0.9.0`**：计算节点工作负载已由旧 DaemonSet 改为每节点 StatefulSet，无法保留旧节点存量沙箱，请先阅读[从旧 DaemonSet 迁移（v0.8.0 → v0.9.0）](#从旧-daemonset-迁移)。
- 若本次跨版本升级涉及数据库表结构变更（尤其是从 `v0.8.0` 及更早版本升级且使用 PostgreSQL），请先阅读文末[数据库与版本迁移注意事项](#数据库与版本迁移注意事项)。
- 建议每次升级只修改 `runtime-values.yaml` 中需要变更的镜像 `tag`，各镜像对应哪条工作负载见[工作负载分工与重建边界](#工作负载分工与重建边界)。
- 本版本默认开启 Cubestor。原本关闭的集群若要保持关闭，升级时设置 `cubeCubestor.enabled: false`。
- 本版本默认将控制面业务日志输出到容器标准输出（`stdout`/`stderr`）。若需保持容器内文件日志行为（仅 `cubeProxy.logs.hostPath` 保留在宿主机），升级时设置 `controlPlane.logs.console.enabled=false`，详见文末[数据库与版本迁移注意事项](#数据库与版本迁移注意事项)。
- 本版本新建沙箱默认启用 `restartPolicy: OnFailure`，并默认关闭隐式 `envd` 存活探针。如需保持原有行为，可在 `runtime-values.yaml` 中设置 `controlPlane.master.defaultRestartPolicy: Never`，或在 `Cubelet/dynamicconf/conf.yaml` 设置 `common.default_liveness_probe.enabled: true`。
- 本版本全新安装默认关闭宿主机目录挂载。存量集群随本 Chart 执行 `helm upgrade` 时会自动保留原有开关状态（如需关闭请显式设置 `hostMount.enabled: false`）；使用离线/GitOps 渲染（`helm template`、Argo CD、Flux）时，需显式设置 `hostMount.enabled`（保持开启请设为 `true`）。
:::

**从使用旧生命周期服务的版本升级时，不能直接滚动更新。** 先暂停生命周期写入和入口唤醒，排空旧服务已受理的操作，并暂停可能重建旧服务的自动化。再以前台级联方式删除旧 Deployment，等其 ReplicaSet 和 Pod 全部消失。仅将 Deployment 缩容到零不够。

Chart 只在目标命名空间按 release 实例和组件标签检查这些资源；不代为删除，也不检查其他 release 或命名空间。可在带有实际 release、Chart 和命名空间的 `helm upgrade` 命令中加入 `--dry-run=server` 做在线预检，`helm template` 不能代替。升级顺序请先升 `cube-master` 再升 `cube-api`；若从 `v0.8.0`（暂停尚未剥离拨号字段的版本）直升且依赖流量自动唤醒，升级前已暂停的沙箱需手动 `resume` 或 `connect` 一次。回退同样需要反向交接，恢复版本匹配的控制面、节点、Proxy、Chart 和配置；单独运行 `helm rollback` 不够。进入以下步骤前请先查看[沙箱生命周期](../lifecycle.md)。

---

## 计算节点蓝绿 / 分批滚动升级（推荐）

通过 `nodeRollout`，可以将集群中**已有的计算节点**按标签分组（例如蓝组 / 绿组）或按节点名分批滚动升级：

- **分批隔离变更**：每次 `helm upgrade` 仅替换当前批次节点中发生变更的计算面组件，**其余批次节点保持旧版本运行，不重启、不中断业务**。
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

通过 `nodeRollout` 控制本次 `helm upgrade` 滚动哪些已有计算节点（默认全量滚动）：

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

> 节点较少时，也可以跳过打标签，直接在第 2 步的批次文件里通过 `nodes` 按节点名指定批次。

### 第 2 步：更新镜像版本并先升级第一批（绿组）

在本地 `runtime-values.yaml`（与首次安装一致的 values 文件）中更新需要升级的镜像 `tag`，例如：

```yaml
images:
  cubelet:
    tag: v1.0.0-rc2
  cubeEgress:
    tag: v1.0.0-rc2
  nodeInit:
    tag: v1.0.0-rc2
  # 需要一起升级控制面或工具链时再补上对应键，例如：
  # master:
  #   tag: v1.0.0-rc2
  # cubeShim:
  #   tag: v1.0.0-rc2
```

本版本的共享 IP L3 回落需要在同一次计算节点升级里同时改这三个 tag。详见本页开头的提示。

基础 `runtime-values.yaml` 不保存批次筛选条件。把当次范围放到单独的文件，例如 `rollout-green.yaml`：

```yaml
nodeRollout:
  nodeSelector:
    cube.tencent.com/upgrade-group: green
```

如果按节点名或 `InternalIP` 灰度，将 `nodeSelector` 换成 `nodes: [worker-01, worker-02]`。把批次文件放在基础和环境 values 之后；执行时仅滚动绿组，蓝组保持旧版本：

```bash
helm upgrade cube ./deploy/kubernetes/chart -n cube-system \
  -f runtime-values.yaml -f rollout-green.yaml --wait --timeout 20m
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

若 `helm upgrade` 失败，可通过 `kubectl logs -n cube-system job/<release>-node-rollout-wait-...` 查看失败原因（镜像拉取失败会直接指出节点、容器和镜像名），修正后重跑 `helm upgrade` 即可。

### 第 4 步：切换并升级剩余批次（蓝组）

绿组验证无误并稳定承接流量后，用 `rollout-blue.yaml` 指定蓝组标签或节点列表，再升级蓝组：

```bash
helm upgrade cube ./deploy/kubernetes/chart -n cube-system \
  -f runtime-values.yaml -f rollout-blue.yaml --wait --timeout 20m
```

若有更多批次，按同样方式推进。全部完成后，省略批次文件即可恢复默认全量配置（**已升到目标版本的节点不会重复重启**）：

```bash
helm upgrade cube ./deploy/kubernetes/chart -n cube-system \
  -f runtime-values.yaml --wait --timeout 20m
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
- **并发度与超时设置**：`nodeRollout.maxUnavailable`（默认 `1`）限制同时更新的计算节点数量（对所有计算面组件统一生效）。高密度节点可在 `nodeRollout.upgradeStrategy.pauseResume` 下调整 `drainTimeoutSeconds`、`pauseConcurrency` 和 `resumeConcurrency`，并同步调大 `nodeRollout.rolloutTimeoutSeconds` 与 Helm `--timeout`。排空超时会阻止重建 Pod。
- **清理残留过滤参数**：使用 `--reuse-values` 时务必清空不再需要的过滤条件；`nodeRollout.enabled=false` 不能与非空的 `nodes` / `nodeSelector` / `excludeNodes` 同时使用。
- **核对节点名单**：节点名写错或未匹配到任何节点时，`helm upgrade` 会直接报错拦截，不会误操作。
- **验收范围**：修复镜像拉取故障后直接重跑 `helm upgrade` 即可。`helm upgrade --wait` 只等待当前批次完成；`helm test` 会检查全集群所有节点的健康状态。

### 暂停快照上传策略

默认配置（`uploadPolicy: local`）适用于大多数场景：日常只升级 Big Pod 时原地快速恢复，不会重启存储 Pod；升级独立存储（JuiceFS / Cubestor）时，Operator 会先等该存储上的暂停快照上传完成再替换。

如果希望在仅升级 Big Pod 时也确保远端快照上传完成（例如便于跨机恢复），可将 `uploadPolicy` 改为 `upload`：

| 升级对象 | `local`（默认） | `upload` |
| --- | --- | --- |
| 只升级 Big Pod | 不等待远端上传，原地快速恢复（独立存储 Pod 不重启） | 等待远端暂停快照上传完成后再替换 Big Pod |
| 升级独立存储（JuiceFS / Cubestor） | 等待该存储上的暂停快照上传完成后再替换 | 等待全部远端暂停快照上传完成后再替换 |

```yaml
nodeRollout:
  upgradeStrategy:
    pauseResume:
      uploadPolicy: upload
      uploadTimeoutSeconds: 600 # 上传等待超时，独立于 drainTimeoutSeconds
```

- 修改 `uploadPolicy` 或 `uploadTimeoutSeconds` 不会改变 Pod 模板，但可能让正在等待上传的滚动升级继续。
- 上传等待超时后，即使上传随后完成，Operator 也不会自动替换 Pod。可调大 `uploadTimeoutSeconds` 继续升级，或重新应用旧的工作负载配置来取消升级并恢复沙箱。
- 调整超时时，请确保 `nodeRollout.rolloutTimeoutSeconds` 与 Helm `--timeout` 覆盖排空和上传两阶段的总耗时。

::: tip 补充：通过弹性扩容新节点替换旧节点
仅在[首次迁移到统一计算面](#从旧-daemonset-迁移)完成后使用此方法。

如果你的集群具备弹性扩容余量、希望不等待旧节点排空即可立即切流，也可以利用 `nodeRollout.enabled=false` 的特性：先以 `nodeRollout.enabled=false` 执行 `helm upgrade` 冻结旧节点并更新模板 → 扩容新计算节点并打上 `cube.tencent.com/cube-node=true` 标签（若需启用 PVM，在同一条命令里加上 `allow-pvm-bootstrap=true`）→ 验证新节点后隔离旧节点 → 待旧节点存量排空后摘标签下线，最后恢复 `nodeRollout.enabled=true`。
:::

---

## 仅升级控制面

> 从 `v0.8.0` 及更早版本升级时，请先完成[从旧 DaemonSet 迁移](#从旧-daemonset-迁移)，之后再使用此方式单独升级控制面。

如果本次只发布控制面组件（如 `cube-api`、`cube-master`、`cube-ops`、`cube-webui` 等），将 `nodeRollout.enabled` 设为 `false` 即可冻结所有已有计算节点（不重启计算面 Pod）：

```bash
helm upgrade cube ./deploy/kubernetes/chart -n cube-system -f runtime-values.yaml --wait \
  --set-string images.api.tag=<tag> \
  --set nodeRollout.enabled=false
```

确认控制面 Deployment 滚动完成：

```bash
kubectl get deploy -n cube-system
kubectl rollout status deploy/cube-master -n cube-system
```

---

## 工作负载分工与重建边界

下表列出 Operator 按节点管理的工作负载。**日常升级只需修改对应组件的镜像 tag**，避免意外重建 Big Pod。`component-otelcol` 是独立的 DaemonSet，不参与计算面滚动。

### 镜像键与工作负载对照

| 升级内容 | 目标工作负载 | values 镜像键 | 是否重建 Big Pod |
| --- | --- | --- | --- |
| `cubelet`（含内嵌网络运行时） | **Big Pod**（`cube-node` StatefulSet） | `images.cubelet` | **是** |
| `cube-egress`（L7 代理） | **Big Pod**（`cube-node` StatefulSet） | `images.cubeEgress` | **是** |
| `cube-egress-net`（主机 TPROXY 规则） | **Big Pod**（`cube-node` StatefulSet） | `images.cubeEgressNet` | **是** |
| `wait-node-prep` init / Bootstrap 就绪标记 | **Big Pod** / **Bootstrap** / **JuiceFS** / **Cubestor** | `images.waitNodePrep` | **是** |
| shim / kernel / guest 工具链产物、沙箱 agent 磁盘 | **Installer**（`cube-node-installer`） | `images.cubeShim`、`images.cubeKernel`、`images.cubeGuest`、`images.cubeAgent` | 否 |
| node-init / 节点预检逻辑 | **Bootstrap**（`cube-node-bootstrap`） | `images.nodeInit` | 否 |
| PVM 宿主机换核脚本 | **PVM**（`cube-node-pvm`） | `images.pvmHostBootstrap` | 否（改参数时节点可能 reboot） |
| 节点本地 JuiceFS 挂载 | **JuiceFS**（`cube-juicefs`） | `images.juicefs` | 仅在 Big Pod 模板也变更时重建；两者共用一次暂停恢复 |
| 节点本地 Cubestor 挂载与守护进程 | **Cubestor**（`cube-cubestor`） | `images.cubestord`、`images.juicefs` | 仅在 Big Pod 模板也变更时重建；两者共用一次暂停恢复 |
| 节点遥测采集 | **Node Collector**（`node-otelcol`） | `observability.otelCollector.image` | 否 |

本版本的共享 IP L3 回落需要在同一次计算节点升级里同时更新 `images.cubelet` 和 `images.cubeEgress`，并更新 `images.nodeInit`，这样 bootstrap 才会创建 `/sys/fs/bpf/cube-egress`。详见本页开头的提示。

### 也会触发 Big Pod 重建的配置变更

除升级 Big Pod 镜像外，以下操作同样会改变 Pod 模板并触发 Big Pod 重建（请勿在非维护窗口随意修改，或按上述分批蓝绿流程执行）：

- 增删 Big Pod 容器、修改容器名 / `volumeMount` / `securityContext` / 资源配额
- 修改 `cubeNode.env`、`cubeNode.podAnnotations`、网络相关 env、`global.timezone`
- 修改 `wait-node-prep` 的 env 或 mount
- 手动删除 `cube-node` Pod

---

## 专项维护与低频操作

以下为低频基础设施变更、故障恢复与历史版本迁移操作，日常镜像升级无需关注。

### 重启单个计算工作负载

如需单独重启某个节点的 Big Pod、JuiceFS 或 Cubestor，直接删除对应 Pod 即可（每次只操作一个节点，等新 Pod 就绪且沙箱恢复后再继续）：

```bash
kubectl -n cube-system delete pod <pod-name>
```

Operator 会暂停该节点上运行中的沙箱，待新 Pod 就绪后再恢复，不受 `nodeRollout.enabled` 冻结影响，也不会应用待发布的模板变更。手动删除受 Pod 终止宽限期限制；需要确保快照上传完成后再替换存储时，请使用 `helm upgrade`。

- **请勿使用 `--force` 或 `--grace-period=0`**：强删会跳过沙箱暂停，导致未快照的运行状态丢失，且在 Pod 网络模式下可能残留孤儿沙箱进程。
- **请勿直接对计算节点执行 `kubectl drain`**：默认 PDB 会拦截驱逐，节点维护请按下方「下线计算节点」流程操作。

### 受控升级存量节点的 PVM 宿主机内核

日常 `helm upgrade` **不会**升级已有 PVM 节点的宿主机内核，也不会触发节点重启（仅新加入的 PVM 节点会自动安装内核并重启）。

如需在维护窗口内升级存量 PVM 节点的内核，建议单机或分批推进：

1. 隔离目标节点，停止新沙箱调度：`cubeopscli node isolate <node>`，同步执行 `kubectl cordon <node>`。升级会自动暂停该节点上的存量沙箱，并等待 JuiceFS / Cubestor 暂停快照上传完成后再重启；也可以提前清理或迁移沙箱来缩短维护时间。
2. 为目标节点打上维护污点，授权本次换核与重启：

```bash
kubectl taint node <node> cube.tencent.com/pvm-not-ready=maintenance:NoSchedule --overwrite
```

3. 仅对目标节点执行升级：

```bash
helm upgrade cube ./deploy/kubernetes/chart -n cube-system -f runtime-values.yaml --wait --timeout 20m \
  --set bootstrap.pvmHostKernel.upgradePolicy=Always \
  --set "nodeRollout.nodes={<node>}"
```

   未打 `maintenance` 污点的节点不会被驱逐、换核或重启（会在变更前直接拦截）。

4. 节点重启恢复后，确认 `uname -r` 已切到新内核且 `kvm_pvm` 正常（维护污点会在节点就绪后自动清除）。取消节点隔离并推进下一批；全部完成后将 `bootstrap.pvmHostKernel.upgradePolicy` 改回默认值 `IfAbsent`。

### 下线计算节点

1. 隔离节点并停止调度：`cubeopscli node isolate <node>`、`kubectl cordon <node>`。
2. 排空存量沙箱，可执行 `cubeopscli node rm --dry-run <node>` 确认无残留沙箱与未完成上传。
3. 移除计算标签：`kubectl label nodes <node> cube.tencent.com/cube-node-`。
4. 等待 Big Pod 消失且 `cubeopscli node list` 中节点已移除（Operator 会自动完成隔离确认、上传等待、Pod 缩容、TKE `VpcIPClaim` 清理与 `node rm`）。

> 应急跳过健康节点的排空检查时，可在目标 Kubernetes Node 上添加注解 `cube.tencent.com/force-retire=true`。

::: tip 将非 PVM 计算节点切换为 PVM
不同模式的模板所用内核不同，不支持直接对运行中的非 PVM 计算节点就地开启 PVM。请先按上方步骤迁移沙箱并下线节点，重装系统后同时打上 `cube.tencent.com/cube-node=true` 与 `cube.tencent.com/allow-pvm-bootstrap=true` 重新加入集群，走 PVM bootstrap 初始化。
:::

::: tip TKE 节点永久失联清理
TKE 节点消失或长期 `NotReady` 时，Operator 会保留 `VpcIPClaim` 和零副本 StatefulSet。确认旧实例已停机且 CNI 接入已清理后，再手动删除对应 claim 和 StatefulSet。
:::

### 恢复卡住的 Big Pod 滚动

使用以下命令回退到健康 revision：

```bash
helm rollback cube <revision> -n cube-system --wait --timeout 20m
```

回滚后 Operator 会自动替换卡住的异常 Pod；也可以直接把 `runtime-values.yaml` 改回旧版配置后重新执行 `helm upgrade`。

### 切换 Big Pod 网络模式

`cubeNode.hostNetwork` 默认为 `false`（**推荐的 Pod 网络**，可避免与 Cilium / Calico 等 CNI 及宿主机服务冲突，详见[安装 · cube-node 网络与 Pod 重建](./install.md#_8-3-cube-node-网络与-pod-重建)）。设为 `true` 时使用节点 IP，仅支持 `pause-resume`，启用前请确认不与 CNI、宿主机服务端口及宿主路由冲突。

切换网络模式**不是**滚动升级，且**切换 `hostNetwork` 模式需要重启计算节点机器**（以彻底清理宿主机残留的网络状态，避免新旧模式冲突）：

1. 保持原网络配置，停止新沙箱调度并排空计算节点。移除计算标签，让 Operator 下线 `cube-node` StatefulSet（若此前关闭了 `nodeRollout.deleteOnUnlabel`，先在**原网络模式**下将其设为 `true`）。
2. 确认旧 StatefulSet 和 Pod 已全部删除（TKE 切出 Pod 网络时同步确认旧 `VpcIPClaim` 已清理），然后**重启计算节点机器**。
3. 使用新的 `cubeNode.hostNetwork` 值执行 `helm upgrade`。在 Helm 等待期间确认 `cube-node-template` ConfigMap 已显示新模式，再恢复计算标签。等待节点重新注册后运行 `helm test` 并恢复调度。

不要使用旧 DaemonSet 的宿主机清理脚本（它会删除运行时数据），也不要跨网络模式使用 `helm rollback` 或 `--atomic`。

### 修改独立存储开关或配置

适用于 `cubeJuiceFS` 与 `cubeCubestor`：

- **日常滚动**：启用后，修改镜像、挂载参数或 Cubestor 守护进程参数可按 `nodeRollout` 灰度，Operator 会在替换存储 Pod 前自动等待该存储上的暂停快照上传完成。仅当 Big Pod 模板也变更（例如调整 `cubeCubestor.frontend.type` / `port`）时，才会与存储共用一次暂停恢复并联动重建 Big Pod。
- **开启或关闭**：已有 release 开启或关闭 JuiceFS / Cubestor 时，须先排空计算节点，使用全量 `nodeRollout`（不加筛选条件），并临时设置对应的 `lifecycleChangeAck: true`（`cubeJuiceFS.lifecycleChangeAck` 或 `cubeCubestor.lifecycleChangeAck`）。禁用前，清空对应后端的所有沙箱（包括已暂停的沙箱）并确认无待上传数据；升级完成后移除确认项并再执行一次 `helm upgrade` 清除记录（不重启工作负载）。

**不要在常规滚动升级中更换底层存储后端。** 修改对象存储、元数据后端或卷名（`volumeName`）时，Helm 不会自动迁移数据，直接切换会导致存量沙箱、快照和模板无法访问。如需更换，请先排空计算节点并单独完成数据迁移。

### 修改 PVM 内核参数（会触发节点重启）

日常仅更新 `images.pvmHostBootstrap` 且指纹仍匹配时，通常**不会**重新触发 `pvm-not-ready` 门闩或重启。

修改 `bootstrap.pvmHostKernel.bootArgs` 或 kernel pattern 时，先用 `nodeRollout` 选定本批 PVM 节点，排空沙箱，并在 `helm upgrade` 前打维护门闩（`value=maintenance`）。PVM 阶段可能重启机器，不负责保留运行中的沙箱。若新旧 PVM 内核命名系列不同，请先把 `desiredKernelPattern` 扩展为同时匹配当前内核与目标内核（例如 `cubesandbox\.\(oc9\|oc10\|pvm\.host\)`），待所有 PVM 节点分批升级完成后再收窄：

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

::: warning GHSA-hrph-w9wm-p3hg 修复前更新过的私有沙箱
- 受影响版本中，网络更新若省略 `allowPublicTraffic`，会把该字段从存储的 create spec 中清掉，而运行中沙箱仍然是私有的。本次修复把入站设置改为创建时锁定并保留创建时值，**不会回填**已经被清掉的 spec。
- 升级后，凡是做过这种更新的私有沙箱，在 fork 或 clone 之前请重建。之后再在更新请求里带 `"allowPublicTraffic": false` 也无法修复 spec —— 该字段会被忽略。在重建之前，请把没有 `trafficAccessToken` 的 fork 响应当作公开沙箱处理。
:::

::: info 控制面控制台日志（默认开启）
- **控制面滚动与混合版本**：从旧版 Chart 首次升级会滚动全部 5 个控制面 Deployment。若分步做混合版本升级，请在所有控制面镜像更新完成前保持 `controlPlane.logs.console.enabled=false`。
- **本地留存与集中采集**：容器日志由 kubelet 按 CRI 规则轮转，Pod 重建后本地副本即消失。如需持久化留存，请开启集中组件日志采集（详见[可观测性部署](../observability.md)）。
- **外部 CubeProxy 日志采集**：控制台模式下，CubeProxy 改为输出到 `stdout`/`stderr` 而不再写入 `cubeProxy.logs.hostPath`。若集群有外部日志 Agent 采集该宿主机目录，请切换为采集 `/var/log/pods` 容器日志并手动清理旧宿主机文件，或设置 `controlPlane.logs.console.enabled=false` 保持 CubeProxy 宿主机文件采集方式（其他控制面组件在该模式下仅写入容器内，仅 `cubeProxy.logs.hostPath` 为兼容历史采集保留）。
- **权限确认**：CubeProxy 访问日志（含请求路径与查询参数）可通过 `kubectl logs` 查看，共享集群请确认命名空间的 Pod 日志查看权限。
:::

::: info 历史架构迁移顺序（cube-master → cube-ops）
仅当从旧版无 CubeOps 架构向 CubeOps 架构迁移时，请按以下顺序操作以避免端点不一致：
1. 先启动并确认 **CubeOps** 可达（新版 cubelet 的 `meta_server_endpoint` 指向 CubeOps，不可达会 fail-fast）。
2. 再启动 **CubeMaster**（配置了 `cube_ops_addr` 且 CubeOps 不通时会 fail-fast）。
3. 切流期不要在同集群混跑上报 `:8089` 的旧 cubelet 与上报 `:3010` 的新 cubelet；建议逐节点替换或停机切换后再恢复。
:::

### 从旧 DaemonSet 迁移

适用于从 `v0.8.0` 及更早版本升级到 `v0.9.0` 的集群：计算节点组件已从旧版 DaemonSet 迁移为由 Operator 管理的每节点 StatefulSet。**本次跨版本升级不支持热迁移，升级前必须先清理旧计算节点上的全部存量沙箱。**

**注意**：本次跨版本迁移请基于新版 `values.yaml` 准备你的 `runtime-values.yaml`，**不要使用 `--reuse-values`**。首次迁移时请保持默认的 `nodeRollout` 全量配置（不设置节点过滤条件或冻结开关），迁移完成后即可使用分批灰度与冻结功能。

排空后用以下命令删除旧计算面 DaemonSet。示例使用 `cube-system` 命名空间下的 `cube` release；执行前请核实并替换为实际渲染的名称和命名空间。

```bash
kubectl -n cube-system delete daemonset --ignore-not-found \
  cube-node cube-ops-agent cube-node-bootstrap cube-node-installer \
  cube-node-pvm cube-juicefs cube-node-otelcol
```

**推荐方式（直接在新计算节点上安装 `v0.9.0`）：**

由于 `v0.9.0` 之前的 Kubernetes 部署均为 Preview 版本，建议按以下方式干净过渡，避免旧机器遗留宿主机状态：

1. 隔离旧计算节点，等待在途调度结束，并**清理/销毁旧计算节点上的全部存量沙箱**（见[节点运维](../node-operations.md)）。
2. 用上面的命令删除旧计算面 DaemonSet，等待旧 Pod 退出，再摘除旧计算节点标签并下线旧机器。
3. 准备新的计算节点并打上角色标签与污点。按下文第 3 步迁移 values，已有 release 升级时临时设置 `cubeNode.hostNetworkChangeAck: true`。

**备选方式（原地复用旧计算节点）：**

若必须复用原有节点机器，请严格按以下步骤操作：

1. 隔离计算节点，等待在途调度结束并销毁全部存量沙箱，见[节点运维](../node-operations.md)。
2. 删除上述旧计算面 DaemonSet，等待旧 Pod 退出；在已排空节点上以旧沙箱网段作为 `CUBE_NETWORK_CIDR` 执行 `cleanup-node-host.sh`。若本次同时切换 `cubeNode.hostNetwork` 模式，请**重启计算节点机器**。
3. 移除旧版 `cubeNode.workloadMode` 及各组件下的 `updateStrategy` 配置。通过 `cubeNode.hostNetwork` 选择网络模式，按需在顶层 `nodeRollout` 中配置滚动参数。本次升级临时设置 `cubeNode.hostNetworkChangeAck: true`，升级完成后移除（确认项本身不会改变 Pod 模板）。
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
