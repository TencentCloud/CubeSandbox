# 升级

Chart 为每个计算节点运行一个 `cube-node` StatefulSet。Big Pod 模板变更会重建 Pod，Operator 用 `cubeNode.statefulSet.maxUnavailable` 限制同时更新的节点数。保持网络模式不变时，可使用标准 `helm upgrade` 滚动升级。

`cubeNode.statefulSet.upgradeStrategy.type` 默认为 `pause-resume`，依赖 CubeOps 和 CubeMaster。排空期间阻止新沙箱落入节点，新 Pod 健康后只恢复本次升级暂停的沙箱。不要求固定 Pod IP，也不保留既有连接。如果有可用的远端快照而原节点不可调度，沙箱可能恢复到其他兼容节点。

高密度节点可在 `cubeNode.statefulSet.upgradeStrategy.pauseResume` 下调整 `drainTimeoutSeconds`、`pauseConcurrency` 和 `resumeConcurrency`，同时调整 Helm 滚动超时。排空超时不会重建 Pod。取消进行中的暂停恢复升级时，请使用支持 `pause-resume` 的 Chart 和 Operator 恢复旧配置，让 Operator 恢复沙箱并撤销本次隔离。

## 仅升级控制面与计算节点灰度

通过 `cubeNode.statefulSet.rollout` 可以控制本次 `helm upgrade` 是否滚动计算节点，以及具体滚动哪些节点（默认全量滚动）：

| 参数 | 默认值 | 说明 |
| --- | --- | --- |
| `enabled` | `true` | 设为 `false` 时冻结所有已有计算节点（不重启 Big Pod），适合仅升级控制面 |
| `nodes` | `[]` | 指定要灰度的节点，支持 K8s 节点名（即节点 ID）或 `InternalIP` |
| `nodeSelector` | `{}` | 按节点标签筛选灰度批次；与 `nodes` 同时指定时取交集 |
| `excludeNodes` | `[]` | 排除暂不升级的节点，优先级高于 `nodes` 和 `nodeSelector` |

### 仅升级控制面

关闭计算节点滚动，并清空之前可能残留的筛选条件（建议只修改控制面镜像 tag，避免顺带触发辅助 DaemonSet 更新）：

```bash
helm upgrade cube ./deploy/kubernetes/chart -n cube-system --reuse-values --wait \
  --set-string images.api.tag=<tag> \
  --set cubeNode.statefulSet.rollout.enabled=false \
  --set 'cubeNode.statefulSet.rollout.nodes={}' \
  --set cubeNode.statefulSet.rollout.nodeSelector=null \
  --set 'cubeNode.statefulSet.rollout.excludeNodes={}'
```

### 灰度升级计算节点

先指定少量节点验证：

```bash
helm upgrade cube ./deploy/kubernetes/chart -n cube-system --reuse-values --wait \
  --set-string images.cubelet.tag=<tag> \
  --set cubeNode.statefulSet.rollout.enabled=true \
  --set 'cubeNode.statefulSet.rollout.nodes={worker-01}'
```

后续放量只需替换为下一批节点；验证完成后清空过滤条件即可恢复全量滚动（已升到目标版本的节点不会重复重启）：

```bash
helm upgrade cube ./deploy/kubernetes/chart -n cube-system --reuse-values --wait \
  --set cubeNode.statefulSet.rollout.enabled=true \
  --set 'cubeNode.statefulSet.rollout.nodes={}' \
  --set cubeNode.statefulSet.rollout.nodeSelector=null \
  --set 'cubeNode.statefulSet.rollout.excludeNodes={}'
```

### 回滚灰度

- 若历史版本原本开启了滚动且覆盖本次灰度节点，直接 `helm rollback` 即可（原本就在旧版本的节点不会重启）。
- 若历史版本处于冻结态或未包含该灰度节点，请改用 `helm upgrade` 填回旧版镜像并显式指定灰度节点，避免回滚后节点仍被冻结。

### 注意事项

- **清理残留参数**：Helm 会保存上一次的滚动范围，使用 `--reuse-values` 时需显式清空不再需要的过滤条件。
- **核对节点名单**：`nodes` 包含无效节点或筛选结果为空时，即使名单里有部分节点匹配，升级检查也会报错，并阻止计算节点开始新的 Pod 替换；已替换 Pod 的节点继续恢复。
- **重试预拉失败**：解决镜像预拉故障后，用相同配置重跑 `helm upgrade`。新一轮会复用尚在拉取的预拉 Pod，并重建前几轮留下的失败预拉 Pod。
- **中断与扩缩容**：冻结会中止准备阶段的升级，已替换的 Pod 仍会完成沙箱恢复；新扩容节点照常按新模板拉起，节点下线不受影响。该开关不控制辅助 DaemonSet。
- **验收与前置条件**：`helm upgrade --wait` 只等待目标节点和进行中的恢复；`helm test` 还会检查未灰度节点的当前版本健康度，且异常节点仍占用全局 `maxUnavailable`。首次引入此能力时，需先将 Chart 与 Operator 一同升级，再使用滚动开关。

## 从旧 DaemonSet 迁移

1. 隔离计算节点，等待在途调度结束并排空沙箱，见[节点运维](../node-operations.md)。
2. 删除旧 `cube-node` 和独立 `ops-agent` DaemonSet，等待旧 Pod 退出。在已排空节点上以旧沙箱网段作为 `CUBE_NETWORK_CIDR` 执行 `cleanup-node-host.sh`。
3. 删除 values 中的 `cubeNode.workloadMode: daemonset`，通过 `cubeNode.hostNetwork` 选择网络模式；如设置了 `cubeNode.updateStrategy`，改用 `cubeNode.statefulSet.maxUnavailable`。本次升级设置 `cubeNode.hostNetworkChangeAck: true`，完成后移除；确认项本身不会改变 Pod 模板。
4. 用 `helm test` 核验 Operator 和受管 StatefulSet，再恢复调度。

首次迁移不是热迁移。不要用 `helm rollback` 或 `--atomic` 回到 DaemonSet revision：回滚会重放旧 Chart，可能绕过迁移检查。已完成迁移的集群正常滚动不需要确认项。去掉计算标签前仍须排空沙箱；只 `cordon` 不会下线 StatefulSet。

## 切换 Big Pod 网络模式

`cubeNode.hostNetwork` 默认为 `false`。设为 `true` 时使用节点 IP，仅支持 `pause-resume`。启用前确认宿主机的运行时端口没有冲突，沙箱 CIDR 与宿主路由不重叠。

1. 保持原网络配置，停止新沙箱调度并排空计算节点。移除计算标签，让 Operator 下线 `cube-node` StatefulSet。如果 `cubeNode.statefulSet.deleteOnUnlabel=false`，先在**原网络模式**下将其启用。
2. 确认旧 StatefulSet 和 Pod 已删除。TKE 上切出 Pod 网络时，还要确认旧 `VpcIPClaim` 已清理。复用节点前检查 Cube 网络残留，如有残留只清理网络状态，不删除运行时数据。
3. 用新的 `cubeNode.hostNetwork` 值执行 `helm upgrade`。在 Helm 等待期间，确认 release 的 `cube-node-template` ConfigMap 已显示新模式，再恢复计算标签。等待升级完成且节点已注册，再执行 `helm test` 并恢复沙箱调度。

切换网络模式不是滚动升级。不要用旧 DaemonSet 的宿主清理脚本切换 StatefulSet 的网络模式：它会删除运行时数据。要切回原模式，重复排空和下线步骤，不要跨模式使用 `helm rollback` 或 `--atomic`，尤其是回滚到没有此检查的旧版本。

## 恢复卡住的 Big Pod 滚动

使用 `helm rollback cube <revision> -n cube-system --wait --timeout 20m` 回到含发布检查钩子的健康版本。Operator 只在 StatefulSet 已观察到恢复后的模板、且 Pod 未 Ready 并仍属于错误版本时，才优雅替换卡住的 Pod。回退到不含钩子的旧版本时，Helm 不等待计算面完成；也可保留当前 Operator 镜像，通过 `helm upgrade` 重新应用旧版 Big Pod 配置。

下线计算节点分四步：（1）`kubectl cordon` 并停止向该节点分配新沙箱；（2）排空存量沙箱；（3）移除计算标签；（4）确认 Big Pod 消失，TKE 上同时确认 `VpcIPClaim` 已清理。TKE 节点消失或未 Ready 时，Operator 保留 claim 和零副本 StatefulSet。永久失联时，先确认旧实例已停、CNI 接入已清理，再手动删除 claim 和 StatefulSet。

## 修改 JuiceFS 开关或存储配置

启用 JuiceFS 后，挂载 DaemonSet 使用 `OnDelete`，日常 Helm 升级不会自动
卸载正在使用的节点。已有 release 在启用、关闭，或修改挂载路径、root、
元数据/对象后端、镜像及挂载参数时，会被同一个 preflight Hook 拦截。

先 drain 所有计算节点，为本次升级设置
`cubeJuiceFS.lifecycleChangeAck: true`。升级完成后将其改回 `false`，并再次
执行相同的 Helm upgrade 以清除 release 中的一次性确认；这不会重启工作负载。如果 JuiceFS
仍保持启用，应只在对应节点完成 drain 后逐个删除 `cube-juicefs` Pod，
使新的 `OnDelete` 模板生效。关闭 JuiceFS 会删除 DaemonSet 并卸载全部节点，
因此集群中不能再保留 JFS 后端沙箱。

不要用 `helm rollback` 回到不包含本 preflight Hook 的旧 revision：旧目标无法
拦截危险的卸载。失败的 `helm upgrade --atomic` 也可能自动回滚到这种无闸门
revision。执行这两类操作前都必须 drain 所有计算节点；修改或关闭 JuiceFS 时，
应优先使用带 `lifecycleChangeAck: true` 的 `helm upgrade`。

## 升什么，动哪条工作负载？

计算面拆成四条线，**日常升级只改对应组件的镜像 tag**，避免顺手改 Big Pod 的 env / volumeMount / 容器列表（这些同样会 recreate）。

| 你想升级的东西 | 动哪条工作负载 | values 里改谁 | 是否会 recreate Big Pod |
| --- | --- | --- | --- |
| cubelet / wait-node-prep / 槽位镜像或 resources | **Big Pod**（`cube-node`） | `images.cubelet` 等 | **是**（见上方警告） |
| shim / kernel / guest 产物 | **Installer** | `images.cubeShim` 等 | 否（Big Pod template 不变） |
| node-init / 节点预检逻辑 | **Bootstrap** | `images.nodeInit` | 否（Big Pod template 不变） |
| PVM 宿主机换核脚本 | **cube-node-pvm** | `images.pvmHostBootstrap` | 否（但节点可能 reboot） |

```text
升运行时组件  →  只改 Big Pod 相关 images.*.tag（会 recreate Big Pod）
升 toolbox 产物 →  只改 Installer 相关 images.*.tag
升节点预检     →  只改 images.nodeInit.tag
升 PVM 换核     →  只改 images.pvmHostBootstrap.tag
```

---

## 日常升级（推荐路径）

::: warning 数据库表结构升级
MySQL 和 PostgreSQL 都应先完成所需的数据库迁移，再将流量切到依赖新表结构的组件版本。CubeMaster、CubeOps 和 CubeTemplateCenter 都可以在启动时运行迁移。设置 `CUBE_AUTO_MIGRATION=false` 时，请在启动依赖新表结构的组件版本前带外执行迁移。

从 v0.8.0 或更早版本升级时，如果 PostgreSQL 迁移向现有表添加列（`ADD COLUMN`），旧版组件连接上的缓存查询可能返回 `SQLSTATE 0A000`。请先将所有读取受影响表的旧实例摘流，等待在途请求完成，再停止这些实例。完成这一步后，才能启动启用了自动迁移的新版 CubeOps、CubeMaster 或 CubeTemplateCenter 实例，或者启动带外迁移。迁移成功且替换实例建立新数据库连接后，再恢复流量。 [问题 #2380](https://github.com/TencentCloud/CubeSandbox/issues/2380)

CubeOps 默认使用 `RollingUpdate`，`maxSurge: 1`。即使 CubeOps 只有一个副本，新 Pod 也可能在旧 CubeOps 或旧 CubeMaster Pod 仍运行时开始迁移。CubeMaster 默认的 `Recreate` 策略控制本 Deployment 内的 Pod 替换顺序。如果配置了 `controlPlane.master.deploymentStrategy.type: RollingUpdate`（适用于制品存储使用 ReadWriteMany 卷或仅使用 S3），新旧 CubeMaster Pod 可能同时运行。若 `controlPlane.master.replicas` 大于 1，请确认每个旧副本都已完成摘流并停止，再开始迁移。
:::

1. 在本地 `runtime-values.yaml`（与首次安装相同的 values 文件）里更新要升的镜像 **tag**，例如：

```yaml
images:
  cubelet:
    tag: v0.8.0
  # 需要一起升再写上，例如：
  # cubeShim:
  #   tag: v0.8.0
```

只改你真正要升的键；其它镜像保持不动即可。完整键名见文末[附录](#附录-镜像键速查)。

2. 用与安装时相同的 `-f` 组合执行升级：

**⚠️警告：** 在生产环境中执行升级时，请逐个节点、组件进行灰度升级。全量操作是非常危险的！

::: warning Preview 版本警告
升级 Big Pod 运行时镜像会重建 Pod。若业务不能容忍暂停或重连，升级前请先排空。
:::

```bash
helm upgrade cube ./deploy/kubernetes/chart -n cube-system \
  -f runtime-values.yaml --wait --timeout 20m
# TKE / 单节点等场景继续叠加首次安装时用过的 values-tke.yaml / values-single-node.yaml
```

### 怎么确认升级成功？

启用钩子时，发布检查 Job 只在所有目标计算节点运行本次版本且 Big Pod 均 Ready 后成功。失败时查看保留下来的 `*-node-rollout-wait` Job 日志。日常镜像发布不要同时修改计算节点 selector；集群节点较多时，同时调大 `cubeNode.statefulSet.rolloutTimeoutSeconds` 和 Helm `--timeout`，为整批滚动留足时间。

```bash
# 确认新 Pod Ready；开启固定 IP 时确认 Pod IP 没变。
kubectl get pods -n cube-system -l app.kubernetes.io/component=cube-node -o wide
kubectl get statefulset -n cube-system -l app.kubernetes.io/component=cube-node

# 控制面 Deployment 可按常规滚动验收
kubectl get deploy -n cube-system
kubectl rollout status deploy/cube-master -n cube-system
```

期望：

- 控制面 Pod 已按各自 Deployment 配置的策略完成升级
- 计算面：对应 StatefulSet 或节点准备 DaemonSet 的 Pod 已换成新镜像并 Ready
- 若升了 Big Pod 运行时：新沙箱可创建，节点已重新注册到 CubeOps。Ready 不代表存量连接未中断。

---

## 升级顺序

从 v0.8.0 或更早版本升级且涉及 PostgreSQL 加列时，请在启动任何可执行迁移的组件或执行带外迁移之前，[将受影响的旧实例摘流并停止](#日常升级-推荐路径)。

在 cube-master → cube-ops 迁移过程中，各组件的目标端点不同
按以下顺序升级，避免切流期集群出现不一致：

1. **先起 CubeOps（保证可达）。** 新 cubelet 把 `meta_server_endpoint` 指向
   cube-ops，如果地址不可达会 fail-fast，所以必须先把 CubeOps 起好。
2. **CubeOps 起来后再起 CubeMaster。** CubeMaster 启动时如果配了
   `cube_ops_addr` 且 CubeOps 不通，会 fail-fast。
3. **切流期不要新老 cubelet 同集群混跑。** 旧 cubelet 向 cube-master `:8089`
   上报，新 cubelet 向 cube-ops `:3010` 上报；混跑会导致节点状态不一致。
   逐节点滚动升级，或先把整个计算面停了再升。
4. **以上就绪后**，再按需滚动 `cube-master`、`cube-api`、计算节点。


## 红线：这些操作也会 recreate Big Pod

以下操作会重建 Big Pod，Pod UID 会变化。可能影响业务的变更请安排在维护窗口。

| 不要随便做 | 为什么 |
| --- | --- |
| 增删 Big Pod 容器 | 改变 Pod 模板，Operator 滚动更新 StatefulSet |
| 改 volumeMount / securityContext / 容器名 / 直接改 env | 同上 |
| 改 `wait-node-prep` 的 env / mount（只 bump 镜像也会 recreate） | wait 为 initContainer；template 变更即重建 |
| 手动删 Big Pod | 等于重建数据面 |
| 把产物安装塞进 Big Pod | 破坏分工；产物应走 Installer |

另外：`cubeNode.env`、`cubeNode.podAnnotations`、网络相关 env、`global.timezone` 也会改 Pod template——**不是日常无感升级项**。

---

## 特殊场景

### A. 改 PVM kernel pattern / boot args（会 reboot）

日常只换 `images.pvmHostBootstrap` 镜像、且指纹仍匹配时，一般**不会**再打 `pvm-not-ready` 门闩。

若你要**主动改** `bootArgs` / kernel pattern（期望指纹变化），建议在 `helm upgrade` **之前**打运维门闩（`value=maintenance`，与 Hook 自动打的 `true` 不同——旧 hold 默认不会清 maintenance）：

```bash
# 1. 确认 CNI、kube-proxy 能容忍该 NoSchedule 污点
kubectl taint node <pvm-node> \
  cube.tencent.com/pvm-not-ready=maintenance:NoSchedule --overwrite

# 2. 在 runtime-values.yaml 里改好 bootArgs / kernel 相关配置后升级
helm upgrade cube ./deploy/kubernetes/chart -n cube-system \
  -f runtime-values.yaml
```

例如 values 中：

```yaml
bootstrap:
  pvmHostKernel:
    bootArgs: "nopti pti=off <new-arg>"
```
节点恢复后，只有新的 PVM init 在 live 指纹匹配时才会清掉 maintenance。任一步失败都不应 reboot。细节见[架构说明 · PVM](./architecture.md#pvmcube-node-pvm)。

关某节点的 PVM：去掉该节点的 `allow-pvm-bootstrap` label即可。**不要**指望只改 `cubeNode.pvmGuestKernel.enabled=false` 把已在跑 PVM 的节点悄悄切回 bm。

### B. 卸干净重装（最后手段）

```bash
helm uninstall cube -n cube-system
sudo ./deploy/kubernetes/chart/scripts/cleanup-node-host.sh
helm upgrade --install cube ./deploy/kubernetes/chart \
  -n cube-system -f runtime-values.yaml
```

这会清掉 Chart 管理的对象；宿主机 hostPath / 内核改动需脚本与平台 runbook 另行处理。

---

## 附录：镜像键速查

需要查「这个 image 键对应哪个容器」时用：

| values 键 | 工作负载 | 容器 |
| --- | --- | --- |
| `images.cubelet` | Big Pod | `cubelet`（含内嵌网络运行时） |
| `images.waitNodePrep` | Big Pod / Bootstrap | Big Pod 的 `wait-node-prep` init；Bootstrap 的 write-ready 也用它 |
| `images.cubeShim` | Installer | `cube-shim-install` |
| `images.cubeKernel` | Installer | `cube-kernel-install` |
| `images.cubeGuest` | Installer | `cube-guest-install` |
| `images.nodeInit` | Bootstrap | `wait-pvm-host` / `cube-node-init` |
| `images.pvmHostBootstrap` | cube-node-pvm | `pvm-host-bootstrap` / hold reconcile |

改完 `bootArgs` / `prepGeneration` 等策略后，若担心误伤 Big Pod template，可跑：

```bash
sh deploy/kubernetes/chart/scripts/test-big-pod-inplace-guard.sh
```

该守卫要求这些策略变化对 Big Pod Pod template **零 diff**（避免无关配置变更触发 recreate）。

---

## 下一步

- [架构说明](./architecture.md)
- [Helm 安装](./install.md)
- [常见问题](./faq.md)
