---
title: 节点相关操作
lang: zh-CN
---

# 节点相关操作

日常节点管理建议使用控制节点上的 `cubeopscli` 命令行工具，也可以使用 WebUI 节点详情页（12088 端口）。

本页说明 CubeSandbox 集群的主要计算节点操作：查看节点兼容性、管理机型与节点标签，以及增加、隔离、宕机处置和删除节点。

> cubeopscli 默认访问本地 127.0.0.1:3010 的 CubeOps 服务。分离部署时可以用 `--address` 和 `--port` 指定控制面地址。

可以通过以下命令确认节点 ID 和当前状态：

```bash
cubeopscli node list

# 查询单个节点
cubeopscli node list --hostid <node_id>
```

## 节点标识与动态 IP 解析

CubeSandbox 将计算节点的稳定身份标识（`node_id` / `InstanceID`）与可拨号地址（`HostIP` / Endpoint IP）解耦，使计算节点 IP 变更后控制面与数据面链路仍能自动跟随新 IP。

### `node_id` 与 Endpoint IP 的选择规则

`cubelet` 启动时按以下优先级解析自身身份（见 `Cubelet/pkg/utils/cloud.go`）：

1. **`node_id`（稳定节点标识）**：
   1. `CUBE_SANDBOX_NODE_ID`——最高优先级，可为任意稳定标识。在 Kubernetes Helm 部署中，Chart 通过 Downward API 默认注入 `spec.nodeName`，因此同一宿主机上 `cube-node` Pod 重启或重建后 `node_id` 保持不变。
   2. `CUBE_SANDBOX_NODE_IP`——当未设置 `CUBE_SANDBOX_NODE_ID` 时使用（一键安装 / systemd 默认走此路径，节点静态 IP 直接作为 `node_id`）。
   3. 自动探测的主网卡非回环 IPv4（默认路由网卡 → 出站探测 IPv4 → 首个非回环 IPv4）——以上两个环境变量均未设置时的兜底。
2. **Endpoint IP（可拨号的 `HostIP`）**：
   1. `CUBE_SANDBOX_ENDPOINT_IP`——在 Kubernetes Helm 部署中，Chart 通过 Downward API 默认注入 `status.podIP`。
   2. 若未设置，且 `node_id` 本身是合法的非回环 IPv4，则直接复用 `node_id`。
   3. 否则兜底使用自动探测的主网卡非回环 IPv4。

> **动态 IP 跟随的前提**：要使节点 IP 变更后控制面和数据面无感切换，`node_id` 在 IP 变更前后必须保持稳定（显式配置 `CUBE_SANDBOX_NODE_ID`，或使用 Kubernetes Helm Chart 默认注入的 `spec.nodeName`）。若未设置 `CUBE_SANDBOX_NODE_ID` 而由 IP 兜底作为 `node_id`，IP 变化会被视为一个新节点。

### 控制面与数据面如何跟随节点 IP 变更

当计算节点以相同 `node_id`、新 `HostIP` 重新注册时：

- **CubeOps**：更新节点注册信息中的 `HostIP`，并在注册与每次心跳时将 `node_id -> host_ip` 同步写入共享 Redis Hash `cube:v1:shared:node:endpoint`（节点删除时同步移除）；后续心跳保持最新注册的 `HostIP` 不被旧值覆盖。
- **CubeMaster**：在沙箱代理路由、本地缓存、暂停快照、异步任务和状态对账器中同时保存 `HostID` 与 `HostIP`，向 `cubelet` 发起调用前按 `node_id` 动态解析最新 `HostIP`；检测到节点 IP 变更时自动关闭旧 IP 对应的 gRPC 连接池。
- **CubeProxy**：在本地路由缓存中保存 `HostID`，通过 `cube:v1:shared:node:endpoint` 解析节点实时上游 IP（本地缓存 10s 刷新 TTL，并发刷新单飞合并，Redis 异常时优先回退到最近一次查到的实时 IP 并启用 1s 错误退避，无需清理存量沙箱路由缓存）。

**兼容性与滚动升级顺序**：

- 存量不含 `HostID` 的 `sandbox:proxy:{sandboxID}` 路由，在 CubeMaster 和 CubeProxy 中都会自动降级使用静态 `HostIP`，无需数据迁移。
- 推荐滚动升级顺序：先升级 **CubeOps**（节点心跳约 10s 内自动补齐 `cube:v1:shared:node:endpoint`），再升级 **CubeProxy** 和 **CubeMaster**（先升级 CubeMaster 再升级 CubeProxy 同样安全，旧版 CubeProxy 会忽略 `HostID` 并继续使用静态 `HostIP`）。
- **多副本 CubeMaster 滚动升级注意事项**：在所有 CubeMaster 副本完成升级前，请避免执行跨节点 Resume。新旧版本混跑期间，旧版 CubeMaster 不识别 `HostID`，跨节点恢复时仅改写 `HostIP` 而不会清除新版写入的 `HostID`，可能导致该沙箱继续解析到旧节点。
- **多副本 CubeMaster 滚动升级注意事项（路由缓存）**：旧版副本不消费 `sandbox:route:events` 事件流，其他副本发出失效通知后旧副本仍会继续使用本地缓存的路由。混版本集群内，该副本的路由可能持续指向旧节点，直到下一次周期性缓存重置（每 2 小时）为止。
- **回滚注意事项**：若将 **CubeMaster** 从新版回滚到旧版，Redis 中已写入的 `HostID` 字段不会被旧版清理；后续旧版 CubeMaster 跨节点 Resume 时只改写 `HostIP`，而新版 CubeProxy 仍会按旧 `HostID` 解析并把流量导回原节点。回滚时请**先回滚 CubeProxy**，或清理受影响 `sandbox:proxy:{sandboxID}` 中的 `HostID` 字段。
- **CubeProxy 平滑重载说明**：升级后通过 nginx 平滑重载保留的旧路由缓存项不含 `HostID` 字段，首次命中时会集中从 Redis 重新加载一次。

## 节点分组

沙箱的跨机恢复要求源节点和目标节点的 CPU 和 Kernel 完全一致，对于这种机器我们称为同一机型。在一类机型上产生的内存快照只能恢复到同类机型上。

查看集群的节点类别及每组的成员：

```bash
cubeopscli node groups
```

输出示例（默认精简显示——组名、CPU 信息、成员数量和成员列表）：

```text
GROUP    CPU_VENDOR     CPU_MODEL             COUNT  NODES
type-1   GenuineIntel   Intel(R) Xeon(R) ...  3      node-1,node-2,node-3
type-2   AMD            AMD EPYC 7B13 ...     2      node-4,node-5(cordoned)
```

- 同组节点之间可以互相跨机恢复内存快照，不同组之间不可以。
- 节点状态标记：`(down)` 不健康、`(cordoned)` 已隔离（停止调度）、`(tainted)` 宿主机 KVM 模块带有可疑污染标志。
- `unknown` 组汇集了未上报 `cpuid_hash`/`host_kernel_release` 的节点（例如旧版本 Cubelet 未采集）。这类节点的类别无法确认，跨机恢复对其按失败处理。

在构建共享存储后端的模板、执行跨机恢复、规划宿主内核滚动升级之前，都可以先用该命令确认集群里混用了几种节点类型。

## 机型配置

机型用于声明一组可以互相恢复内存快照的节点。

默认的跨机恢复规则要求源、目标节点 CPU 相同**且**宿主内核版本完全一致。宿主内核滚动升级之后，同一批机器的内核小版本常常不一致，本可以互相恢复的机器因此被挡在门外。把这组机器绑定到同一个机型，即可豁免内核一致性要求：

- 在 WebUI 的「节点 → 机型管理」或用 `cubeopscli machine-type` 创建机型，并把节点绑定到机型上。
- 绑定后的节点会带上标签 `cube.cubesandbox.io/machine-type=<机型名>`；没有该标签就是未绑定，不需要逐节点开关。
- 机型只放宽内核比较，CPU 仍必须相同。

绑定机型后，跨机恢复的判定变为：

| 源节点 | 目标节点须满足 |
|---|---|
| 未绑定机型 | `cpuid_hash` 和 `host_kernel_release` 都相等（不变） |
| 绑定机型 `<T>` | 同为机型 `<T>` 且 `cpuid_hash` 相同；不再比较宿主内核 |

绑定机型后，节点只能恢复到同一机型、`cpuid_hash` 相同的节点；未绑定节点即使 CPU、内核一致也会被排除。给一组原本可互相恢复的节点启用机型时，要整组一起绑定。

暂停沙箱或创建快照时会记住源节点的机型，即使源节点之后解绑或被移除，仍可跨机恢复到同机型的其他节点；若源节点在线改绑了新机型，则以新机型为准。

一个机型里混入多种 CPU 时只会得到告警——这些节点之间依然无法跨机恢复。查看机型内的 CPU、内核分布用 `cubeopscli machine-type get <name>`。

删除仍绑定着节点的机型时必须同时解绑（CLI 加 `--unbind`）。

```bash
# 创建机型并绑定首批节点
cubeopscli machine-type create intel-oc9-k66 \
  --display-name "Intel OC9" \
  --description "same CPU, mixed host kernel" \
  --nodes node-1,node-2

# 查看机型：成员、CPU 与内核分布、告警
cubeopscli machine-type list
cubeopscli machine-type get intel-oc9-k66

# 之后随时绑定、解绑；bind 会把节点从原机型迁出
cubeopscli machine-type bind intel-oc9-k66 node-3
cubeopscli machine-type unbind node-3

# 按机型查找节点
cubeopscli node list --machine-type intel-oc9-k66
cubeopscli node list --unassigned-machine-type

# 删除仍绑定节点的机型需要 --unbind
cubeopscli machine-type delete intel-oc9-k66 --unbind
```

以上命令同样可以写成 `cubeopscli node machine-type …`。

## 节点标签

节点支持自由格式的标签，便于做自己的记录，例如 `team=infra`、`zone=gz`：

```bash
cubeopscli node label list node-1
cubeopscli node label set node-1 team=infra
cubeopscli node label replace node-1 team=infra zone=gz
cubeopscli node label delete node-1 team
```

`set` 增加或更新单个标签；`replace` 安装完整标签集，命令里没写的标签会被删除。系统标签——机型、隔离状态、Cubelet 上报的数据面标签（`kubernetes.io/*`、`beta.kubernetes.io/*`、`cube.cloud.tencentcloud.com/*`）——不会被标签命令改动。机型由上面的机型命令管理；隔离状态只能用 `node isolate` / `node unisolate` 修改。

## 增加节点

增加计算节点的过程是安装计算面组件，并让 Cubelet 向 CubeOps 注册。系统没有单独的 `node add` 命令；**计算节点服务启动后会自动完成注册**。

### 操作步骤

1. 将控制节点使用的同一份发布包复制到计算节点并解压。
2. 复制环境配置模板，然后设置计算节点角色、节点 IP 和控制面地址：

   ```bash
   cp env.example .env

   ONE_CLICK_DEPLOY_ROLE=compute
   CUBE_SANDBOX_NODE_IP=<当前节点IP>
   ONE_CLICK_CONTROL_PLANE_IP=<控制面IP>
   ```

3. （可选但强烈建议）从控制节点复制 `CUBE_S3_*` 到本机 `.env`：
   ```bash
   # 在控制节点执行，把输出拷贝到计算节点 .env
   grep '^CUBE_S3_' /usr/local/services/cubetoolbox/.one-click.env
   ```
   也可指向其他共享的 S3 兼容存储。缺失时仅告警并继续安装，但 S3 卷插件不可用，安装结束时会再次提醒。
4. 安装计算节点：

   ```bash
   sudo ./install-compute.sh
   ```

5. 检查本地服务：

   ```bash
   sudo ./quickcheck.sh
   ```

6. 在控制节点确认新节点已经注册并处于健康状态：

   ```bash
   cubeopscli node list
   ```

7. 确认新节点上的模板可用性。未指定 `--node` 的 `READY` 镜像模板会自动 backfill（同构 `cubestor` 节点直接可用）；若希望 `xfs`/`jfs` 节点立即就绪，或将新节点加入 `--node` 限定模板，可执行 `tpl redo --node <new-node>`。详见[扩容后的 template redo](./cubemaster-scheduler-config.md#扩容后的-template-redo)。

完整的环境变量、安装行为、调度配置和故障排查请参阅[多机集群部署](./multi-node-deploy.md)。

## 隔离节点

**隔离会临时阻止 CubeMaster 向指定计算节点调度新沙箱**，行为类似 Kubernetes `cordon`：节点仍可保持健康，已有沙箱继续运行。

对于隔离后的节点，后续的新沙箱调度不再选择该节点；如果没有其他可调度节点，创建会失败。而对于已有沙箱则不受影响，不会自动销毁或迁移。

::: warning 隔离不等于清空节点
隔离不会驱逐已有沙箱。执行会中断进程或网络的维护操作前，需要先隔离节点，再主动销毁该节点上的沙箱。
:::

### 隔离

```bash
# 隔离单个节点
cubeopscli node isolate <node_id>

# 隔离多个节点
cubeopscli node isolate <node_id_1> <node_id_2>
```

隔离操作是幂等的。执行成功后，确认 `SCHEDULING_DISABLED` 为 `true`：

```bash
cubeopscli node list
```

进行破坏性维护前，建议至少等待 60 秒，让正在进行的调度和创建窗口结束。

自动化场景可以使用带 JWT 的 CubeOps API：

```bash
curl -X PUT "http://127.0.0.1:3010/api/v1/nodes/<node_id>/isolation" \
  -H "Authorization: Bearer $TOKEN"
```

### 取消隔离

维护完成后，允许节点重新接收新沙箱：

```bash
cubeopscli node unisolate <node_id>
```

也可以使用 API：

```bash
curl -X DELETE "http://127.0.0.1:3010/api/v1/nodes/<node_id>/isolation" \
  -H "Authorization: Bearer $TOKEN"
```

节点重新投入使用前，确认 `SCHEDULING_DISABLED` 已变为 `false`。

Kubernetes 计算面升级时，请在隔离并清空节点后继续参考 [Kubernetes 升级](./kubernetes/upgrade.md)。

## 处理被隔离的恢复记录

指标 `cubelet_resume_rollback_quarantined` 大于零，表示 Cubelet 启动时发现无效的恢复记录。修复记录并重启 Cubelet 前，受影响的沙箱 ID 会一直被隔离。重试 Resume 或 DELETE 无法解除隔离。`cubelet_resume_rollback_pending` 单独统计尚未完成的清理任务。

1. 在 Cubelet 启动日志中搜索 `quarantined resume intent`，确认受影响的沙箱 ID。先隔离节点，安排维护窗口，再停止 Cubelet。
2. 停止 Cubelet 后备份 CubeStore 的各个分片。在 `resume_intent/v1` 桶中查找键与沙箱 ID 完全一致的记录。不要依赖损坏记录内部的 ID。
3. 如有经过核实的本次恢复记录，优先还原。只有确认本次恢复的 VM 和 shim 均已退出、分配的资源已回收、原有 PAUSED 元数据和快照均完好时，才能移除失效的键。无法确认时，请保留记录并联系维护人员。
4. 重启 Cubelet 以重新加载记录。确认该 ID 已解除隔离，且重启后接管的清理任务已完成，再重试请求或恢复节点调度。

## 节点宕机处置

当计算节点发生硬件故障、断电或失联时，可通过控制面将其标记为故障状态，并在其他健康节点上冷启动重建可恢复的沙箱。节点宕机需由运维显式标记（不会自动触发）；标记为故障后，控制面不再向该节点调度，后续驱逐与清理操作也不会连接该节点。

### 驱逐说明

驱逐会在其他健康、可调度的节点上**冷启动重建**沙箱（基于最新已同步的快照或原模板恢复文件系统，不恢复内存，因此不要求目标节点 CPU/内核完全一致）：

- **支持驱逐**：使用共享存储（`cubestor` 或 `jfs`）、开启了自动重启（`restart_policy` 非 `Never`）且未挂载宿主机目录（`host-mount`）的运行中沙箱。
- **跳过不驱逐**：本地盘（`xfs`）、`Never` 策略、带 `host-mount` 以及处于暂停状态的沙箱会被跳过。暂停中的 `cubestor` / `jfs` 沙箱可直接通过正常 `resume` 跨机恢复；其余无需保留的沙箱可通过 `destroy-sandboxes` 清理。

### 操作步骤

1. **标记节点故障**

   先停止故障节点上的 Cubelet（或等待心跳过期），再标记为故障。该操作会同时禁用节点调度，不会停止或删除任何沙箱：

   ```bash
   cubeopscli node mark-down <node>
   ```

2. **预览并执行驱逐**

   先预览重建计划，确认哪些沙箱会被重建或跳过：

   ```bash
   cubeopscli node evacuate <node> --dry-run
   ```

   ::: warning 执行前确认主机已隔离
   务必确认故障主机已断电或完全隔离网络后再执行驱逐，避免旧节点继续写入共享存储导致数据损坏。
   :::

   ```bash
   cubeopscli node evacuate <node> --confirm-host-down
   ```

   该命令支持幂等重试，已迁出的沙箱会自动跳过（也可通过 `--sandbox <sandbox_id>` 指定单个沙箱）。

3. **清理未驱逐的沙箱（可选）**

   对于被跳过或不再保留的沙箱，可直接从控制面清理：

   ```bash
   # 清理该节点上所有剩余沙箱
   cubeopscli node destroy-sandboxes <node>

   # 或仅清理指定沙箱
   cubeopscli node destroy-sandboxes <node> --sandbox <sandbox_id>
   ```

4. **恢复节点或下线**

   节点修复后重启 Cubelet（会自动清理本机残留），待 `cubeopscli node list` 中节点恢复健康后，解除故障状态并按需恢复调度：

   ```bash
   cubeopscli node recover <node>
   cubeopscli node unisolate <node>
   ```

   如果该节点不再恢复，请直接参考[删除节点](#删除节点)清理节点记录。

## 删除节点

删除节点会清理控制面中该节点的记录及本机模板/快照元数据（共享存储模板不受影响），不会操作宿主机进程、磁盘或 Kubernetes Node 对象。

::: warning 删除前必须隔离并清空节点
只能删除已隔离且无存量沙箱的节点。普通删除不会自动隔离节点，也不会销毁运行中的沙箱。
:::

### 推荐顺序

1. 隔离节点：`cubeopscli node isolate <node_id>`。
2. 等待至少 60 秒让在途调度结束，并清空该节点上的全部沙箱（含暂停中的沙箱）；可用 `cubeopscli node rm --dry-run <node_id>` 确认无残留沙箱和未完成上传。
3. 停止并禁用宿主机上的 Cubelet，避免进程重启后重新注册。
4. 执行 `cubeopscli node rm <node_id>`，再通过 `cubeopscli node list` 确认节点已移除。

> - **Kubernetes 部署**：按[下线计算节点](./kubernetes/upgrade.md#下线计算节点)移除计算标签即可，Operator 会自动完成隔离、检查、缩容与 `node rm`。
> - **在线删除 / 突发宕机**：节点仍在线且已清空时，也可以先执行 `node rm` 再停服；节点突发宕机且上面仍有沙箱时，请先按[节点宕机处置](#节点宕机处置)完成 `mark-down` 与驱逐/清理，再直接执行 `node rm`（无需 `--force`）。

### 使用 cubeopscli 删除

```bash
# 删除单个节点
cubeopscli node rm <node_id>

# rm 是 delete 的别名；支持一次删除多个节点
cubeopscli node delete <node_id_1> <node_id_2>

# 只读预检：输出隔离状态与各项阻塞计数
cubeopscli node rm --dry-run <node_id>
```

批量删除会依次尝试每个节点；单个失败不会中断其余节点，命令结束时汇总报错。

- `--dry-run` 只读输出隔离状态、可删判定及阻塞计数，存在不可删节点时返回非 0 退出码，可直接用于下线前预检。
- **在线节点**：同时校验宿主机实时沙箱、控制面记录（沙箱、暂停快照、快照引用及上传中快照）以及 JuiceFS 本地暂存块。
- **已停服 / 失联或已 `mark-down` 节点**：跳过宿主机连通性检查，仅校验上述控制面记录。

应急场景可跳过沙箱校验强制删除（仍需先隔离），并在控制面清理残留沙箱记录与卷引用：

```bash
cubeopscli node rm --force <node_id>
```

### 使用内部 API 删除

```bash
curl -X DELETE "http://127.0.0.1:3010/internal/v1/nodes/<node_id>"

# 应急强制删除
curl -X DELETE "http://127.0.0.1:3010/internal/v1/nodes/<node_id>?force=true"
```

常见错误：

- `404 Not Found`：节点不存在。
- `409 Conflict`：节点未隔离，或仍有未清空的沙箱记录（错误信息中会给出具体计数）。
- `502 Bad Gateway`：CubeMaster 校验或清理失败。校验失败时恢复连接后重试 `DELETE`；若提示节点已删除但清理失败，按错误信息中的清理请求重试即可（完成前勿重启该节点 Cubelet）。

删除不是永久拉黑；若该宿主机之后重启 Cubelet，仍会以相同节点 ID 重新注册。

## 相关文档

- [多机集群部署](./multi-node-deploy.md)
- [CubeMaster 调度器配置](./cubemaster-scheduler-config.md)
- [服务管理与日志](./service-management.md)
- [Kubernetes 升级](./kubernetes/upgrade.md)
