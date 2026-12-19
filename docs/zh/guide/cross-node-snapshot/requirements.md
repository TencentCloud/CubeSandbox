# 跨机迁移说明

跨机迁移是指将沙箱在节点A恢复到节点B，让任务从保存时的进度继续运行。

## 为什么需要跨机迁移

1. **保留任务进度**。源节点离线后，Agent 可以在其他节点从已上传的快照或暂停状态继续执行，省去重新配置环境和重复计算的时间。
2. **减少维护对任务的影响**。宿主机升级、重启或下线前，可以先迁走沙箱，无需等长时间运行的任务结束。
3. **缓解资源压力**。多个 Agent 同时编译代码时，可以把部分任务迁到空闲节点，减少对 CPU 和内存的争用。

## 主动迁移

当你明确希望任务换一台机器运行时，可以主动迁移。例如，某台宿主机即将下线，但目前仍可调度。为了在停机前迁走沙箱，你可以通过 SDK 指定其他节点，无需等到源节点下线。

> [Kubernetes 滚动升级](../kubernetes/upgrade.md#关键机制与注意事项)时，Operator 默认会自动隔离节点、暂停运行中的沙箱，并在新 Pod 就绪后恢复这些沙箱。如果原节点不可调度且暂停数据已上传，沙箱可在其他兼容节点上恢复。永久下线节点时，仍需提前迁移或清理存量沙箱。

根据是否需要保留沙箱 ID，选择一种方式：

- **恢复原沙箱**。调用 `pause` 暂停，等待暂停数据[上传完成](#共享数据就绪检查)，然后在新节点上恢复。
- **创建新沙箱**。创建完整快照，等待上传完成，然后在新节点上创建沙箱。

假设源节点是 `node-a`，下面的示例将目标限定为 `node-b`。也可以传入多个节点 ID 或宿主机 IP。**要主动换机，请把源节点排除在列表之外**，否则系统仍会优先选择可用的源节点。

::: code-group

```python [Python]
from cubesandbox import Sandbox

# 恢复原沙箱
resumed = Sandbox.connect(sandbox_id, distribution_scope=["node-b"])

# 或从快照创建新沙箱
created = Sandbox.create(template=snapshot_id, distribution_scope=["node-b"])
```

```go [Go]
client := cubesandbox.NewClient(cubesandbox.Config{})

// 恢复原沙箱
resumed, err := client.Connect(ctx, sandboxID, cubesandbox.ConnectOptions{
    DistributionScope: []string{"node-b"},
})

// 或从快照创建新沙箱
created, err := client.Create(ctx, cubesandbox.CreateOptions{
    TemplateID: snapshotID,
    Extra:      map[string]any{"distributionScope": []string{"node-b"}},
})
```

```ts [Node.js]
import { Sandbox } from "@cubesandbox/sdk";

// 恢复原沙箱
const resumed = await Sandbox.connect(sandboxId, { distributionScope: ["node-b"] });

// 或从快照创建新沙箱
const created = await Sandbox.create({
  template: snapshotId,
  extra: { distributionScope: ["node-b"] },
});
```

:::

## 被动迁移

使用共享后端（`cubestor` 或 `jfs`）模板创建的沙箱默认支持被动迁移。恢复时，若源节点资源不足或因其他原因不可调度，系统会自动选择其他符合条件的节点，无需手动指定。

## 跨机迁移条件

主动迁移和被动迁移都需要满足以下条件：

1. **使用共享存储**。创建沙箱所用的模板或快照采用 `cubestor` 或 `jfs` 后端，目标节点能访问已保存的数据。
2. **数据已上传**。快照或暂停数据的[远端状态](#共享数据就绪检查)为 `ready`。仅在本机就绪时，还不能跨机恢复。
3. **目标节点可用**。目标节点可调度且资源充足。恢复内存状态时，还需通过 CPU、内核和 KVM 兼容性检查。
4. **挂载可在目标节点使用**。恢复时不能依赖源节点的本地目录。使用 Plugin Volume 时，目标节点需要安装对应驱动并能访问存储后端。

主动迁移时，系统只在指定范围内选择节点。如果范围内没有符合条件的节点，请求会失败。

### 使用共享后端创建模板

默认的 `xfs` 后端只在本机保存数据，无法跨机恢复。请先在各节点挂载同一份共享存储，再创建模板。当前支持 [Cubestor](./cubestor.md)（`--backend cubestor`）和 [JuiceFS](./juicefs.md)（`--backend jfs`）。

以下以 JuiceFS 为例：

```bash
# 创建 juicefs 模板
cubemastercli tpl create-from-image \
  --image <img> \
  --writable-layer-size 4Gi \
  --expose-port 49983 \
  --probe 49983 \
  --probe-path /health \
  --backend jfs
```

> 已创建的模板和快照不支持原地修改后端，但可以将现有的 `xfs` 或 `jfs` 模板/快照转换为新的 `cubestor` 副本（原对象及其别名/名称保持不变）：

```bash
cubemastercli tpl convert --template-id <template-id-or-alias> --backend cubestor
cubemastercli snapshot convert --snapshot-id <snapshot-id-or-name> --backend cubestor
```

### 检查外部挂载

- **host-mount** 依赖源节点的本地目录，无法跨机恢复。仅文件系统快照（fs-only）不保存挂载，从这类快照新建沙箱时需重新声明挂载。
- **Plugin Volume** 支持跨机恢复。请确认目标节点已安装对应的驱动并能访问存储后端。Cube 不会自动检查卷是否可用，详见 [Volume 使用](../volume.md#_4-7-配合快照、回滚、克隆与跨机恢复)。

### 检查节点兼容性

恢复已暂停的沙箱或完整快照时，默认要求源节点和目标节点的 CPU 特性与宿主机内核版本一致。仅文件系统快照不恢复内存，无需匹配这两项。

运行 `cubeopscli node groups` 可按 CPU 特性和内核版本查看节点分组，方便选择同组节点：

```bash
$ cubeopscli node groups
GROUP    CPU_VENDOR     CPU_MODEL             COUNT  NODES
type-1   GenuineIntel   Intel(R) Xeon(R) ...  3      node-1,node-2,node-3
type-2   AMD            AMD EPYC 7B13 ...     2      node-4,node-5
```

也可以使用 `cubeopscli node list --json` 查看每个节点的 `HostFacts` 信息。

| 字段 | 含义 | 检查规则 |
|---|---|---|
| `cpuid_hash` | CPU 身份与特性哈希 | 两端一致 |
| `host_kernel_release` | `uname -r` | 两端一致 |
| `kvm_module_taint` | 强制、树外或未签名 KVM 模块标记 | 目标节点必须为空 |

如果 CPU 相同，只有宿主机内核小版本不同，可以通过绑定[机型](../node-operations.md#机型配置)豁免内核版本检查。

## 共享数据就绪检查

创建快照或暂停沙箱成功后，数据在本机立即可用，系统会在后台上传到共享存储。**上传期间跨机恢复会失败**。请等快照的 `remoteStatus` 或暂停沙箱的 `pauseRemoteStatus` 变为 `ready` 后再跨机恢复。

::: code-group

```python [Python]
from cubesandbox import Sandbox

# 快照：创建快照，API 返回时快照已在本机就绪
sbx = Sandbox.create(template="<shared-backend-template>")
snap = sbx.create_snapshot("v1")

# 单次查询快照状态
snap = Sandbox.get_snapshot(snap.snapshot_id)
print(snap.remote_status)

# 等待快照就绪
snap = Sandbox.wait_snapshot_remote_ready(snap.snapshot_id, timeout=300)
assert snap.is_remote_ready  # snap.remote_status == "ready"

# 暂停：创建暂停，API 返回时暂停已在本机就绪
sbx.pause()

# 单次查询暂停状态
info = sbx.get_info()
print(info.backend, info.pause_snapshot_id, info.pause_remote_status)

# 轮询等待暂停就绪
info = sbx.wait_pause_remote_ready(timeout=300)
assert info.is_pause_remote_ready
```

```go [Go]
client := cubesandbox.NewClient(cubesandbox.Config{})

// 快照：创建快照，API 返回时快照已在本机就绪
sbx, err := client.Create(ctx, cubesandbox.CreateOptions{TemplateID: "<shared-backend-template>"})
snap, err := sbx.CreateSnapshot(ctx, "v1")

// 单次查询快照状态
snap, err = client.GetSnapshot(ctx, snap.SnapshotID)
fmt.Println(snap.RemoteStatus)

// 等待快照就绪
snap, err = client.WaitSnapshotRemoteReady(ctx, snap.SnapshotID, 5*time.Minute, time.Second)
// snap.IsRemoteReady() == true  // snap.RemoteStatus == "ready"

// 暂停：创建暂停，API 返回时暂停已在本机就绪
err = sbx.Pause(ctx, cubesandbox.PauseOptions{})

// 单次查询暂停状态
info, err := sbx.GetInfo(ctx)
fmt.Println(info.Backend, info.PauseSnapshotID, info.PauseRemoteStatus)

// 轮询等待暂停就绪
info, err = sbx.WaitPauseRemoteReady(ctx, 5*time.Minute, time.Second)
// info.IsPauseRemoteReady() == true
```

```ts [Node.js]
import { Sandbox } from "@cubesandbox/sdk";

// 快照：创建快照，API 返回时快照已在本机就绪
const sbx = await Sandbox.create({ template: "<shared-backend-template>" });
let snap = await sbx.createSnapshot("v1");

// 单次查询快照状态
snap = (await Sandbox.getSnapshot(snap.snapshotId))!;
console.log(snap.remoteStatus);

// 等待快照就绪
snap = await Sandbox.waitSnapshotRemoteReady(snap.snapshotId, { timeoutMs: 300_000 });
// snap.isRemoteReady === true  // snap.remoteStatus === "ready"

// 暂停：创建暂停，API 返回时暂停已在本机就绪
await sbx.pause();

// 单次查询暂停状态
let info = await sbx.getInfo();
console.log(info.backend, info.pauseSnapshotID, info.pauseRemoteStatus);

// 轮询等待暂停就绪
info = await sbx.waitPauseRemoteReady({ timeoutMs: 300_000 });
// info.pauseRemoteStatus === "ready"
```

:::

也可以直接通过 CubeAPI HTTP 接口查询：

```bash
# 查询快照 remoteStatus（使用 snapshotID 过滤）
curl -H "X-API-Key: <api-key>" \
  "http://<cubeapi-host>:3000/snapshots?name=<snapshot-id>"

# 查询暂停沙箱 pauseRemoteStatus
curl -H "X-API-Key: <api-key>" \
  "http://<cubeapi-host>:3000/sandboxes/<sandbox-id>"
```

响应关键字段示例：

```json
// GET /snapshots?name=<snapshot-id>
[
  {
    "snapshotID": "snap-01abc",
    "backend": "cubestor",
    "remoteStatus": "ready"
  }
]

// GET /sandboxes/<sandbox-id>
{
  "sandboxID": "sb-01abc",
  "state": "paused",
  "backend": "cubestor",
  "pauseSnapshotID": "snap-pause-01abc",
  "pauseRemoteStatus": "ready"
}
```

::: details 从 v0.9.x 升级（CubeS3lvol 已移除）

v1.0.0 已移除旧版 `CubeS3lvol` 后端（`backend=s3`）。原有 `s3` 模板、快照与暂停沙箱无法恢复，也不支持原地迁移，请删除后改用 `cubestor` 或 `jfs`（单机场景使用默认 `xfs`）重新创建。

旧版 CubeS3lvol 数据面（`s3lvol_tgt`）仍然存在时，一键部署会在修改任何内容前停下，并打印停止它的命令。执行后重新运行安装器。

- **一键部署**：`yes` / `ONE_CLICK_CONFIRM_S3LVOL_REMOVAL=1` 只确认旧数据，不能绕过仍在运行的数据面。已停止但仍 enabled 的旧 unit 会被自动移除。
- **Helm**：重新执行升级并传入 `--set migration.s3lvolRemovalAck=true`，确认旧 `s3` 记录。
- **独立启动 CubeMaster**：设置 `CUBE_CONFIRM_S3LVOL_REMOVAL=1` 做同样的确认。

数据面停止后，升级会移除旧程序目录、unit 与日志轮转配置；旧数据文件和对象桶保留，供手工清理：

```bash
sudo rm -f /data/cubelet/s3.cfg /data/cubelet/rcow/wal_bdev.img
sudo rm -rf /data/cubelet/storage/s3
# 删除专用对象存储桶（按实际工具二选一）：
mc rb --force <ALIAS>/cube-s3lvol
aws s3 rb s3://cube-s3lvol --force
```

:::
