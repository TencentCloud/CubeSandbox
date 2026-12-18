# 跨机迁移说明

沙箱的跨机迁移指把一个正在机器 A 上运行的沙箱，迁移到另一台机器 B 上继续运行，并尽可能保留沙箱原来的运行状态。

跨机迁移的价值主要有三个：

1. **资源调度。** 某台宿主机资源不足，可以将长时间运行的 Agent 沙箱迁移到另一台资源充足的机器，而不必重新执行任务。
2. **宿主机维护。** 当机器需要升级内核、重启或下线时，可以提前迁走沙箱，减少任务中断。
3. **负载均衡。** Agent 任务具有明显的动态特征，例如编译时 CPU 使用率很高，等待模型响应时资源使用率很低。跨机迁移可以帮助平台重新分配计算资源。

Cube 默认使用的 `xfs` 后端只在源节点保存 rootfs、memory 和 metadata。跨机迁移需要使用共享后端，将暂停包或快照保存在所有兼容节点共同挂载的存储中，当前支持两种共享后端：

- **Cubestor（`cubestor`，预览版）**：部署方法见 [Cubestor 服务配置](./cubestor.md)
- **JuiceFS（`jfs`，预览版）**：部署方法见 [JuiceFS 服务配置](./juicefs.md)

## 跨机迁移条件

并不是所有沙箱都支持跨机迁移，需要满足以下条件：

1. 沙箱使用共享后端的模板/快照创建；
2. 源节点不可调度；
3. 源节点和目的节点 CPU、kernel 和 KVM 兼容；

### 使用共享后端创建模板

使用 cubemastercli 或者 SDK API 默认创建的模板使用 `xfs` 后端，使用该后端的模板创建的沙箱不支持跨机迁移。

如果希望创建的沙箱支持跨机迁移，需要主动声明使用 `--backend cubestor|jfs` 创建支持跨机的模板。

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

### 源节点不可调度

由于沙箱跨机需要将共享数据上传到目标节点，第一次在非本机节点恢复的性能较差，因此在源节点可用时调度器始终优先调度源节点。调度的优先级为：

1. 源节点健康且可调度时，在源节点恢复；
2. 源节点离线或被[隔离](../node-operations.md)时，检查共享数据和主机兼容性；
3. 条件全部满足后选择兼容节点，否则返回错误。

需要注意的是，外部存储也会限制调度：

- **host-mount**：如果沙箱使用了 host-mount 挂载宿主机目录，则无法跨机迁移，因为无法保证挂载的目录在目标节点上也能访问。从 fs-only 快照创建的沙箱不记录挂载，需在创建时重新声明，按普通新建沙箱调度。
- **Plugin Volume**：如果沙箱使用了 Plugin Volume，则沙箱可以跨机，但需要保证目标节点上也安装了对应的 driver 并能访问后端。Cube 不会自动检查目标节点上的 Volume 状态以及是否可用，需要运维侧自行保证，见 [Volume 使用](../volume.md#_4-7-配合快照、回滚、克隆与跨机恢复)

### CPU、kernel 兼容

为了保证跨机后的沙箱能够正常恢复，需要保证源节点和目的节点 CPU、kernel 兼容。

若想直接查看整个集群的兼容类别，可以运行 `cubeopscli node groups`：该命令按上述两个相等门禁（`cpuid_hash` + `host_kernel_release`）对所有节点分组，展示集群混用了几种节点类型、每个类别的成员节点有哪些

```bash
$ cubeopscli node groups
GROUP    CPU_VENDOR     CPU_MODEL             COUNT  NODES
type-1   GenuineIntel   Intel(R) Xeon(R) ...  3      node-1,node-2,node-3
type-2   AMD            AMD EPYC 7B13 ...     2      node-4,node-5
```

也可以使用 `cubeopscli node list --json` 查看每个节点的 `HostFacts` 信息。

| 字段 | 含义 | 当前门禁 |
|---|---|---|
| `cpuid_hash` | CPU 身份与特性哈希 | 相等匹配 |
| `host_kernel_release` | `uname -r` | 相等匹配 |
| `kvm_module_taint` | 强制、树外或未签名 KVM 模块标记 | 目标侧非空则拒绝 |

默认情况下两个相等门禁同时生效。CPU 相同、只是宿主内核小版本不同的机器，可以通过绑定[机型](../node-operations.md#机型配置)豁免内核门禁。

## 共享数据就绪检查

制作快照和暂停的流程有两个阶段

- API 返回时快照已在本机就绪，此时可以**立即在本机使用快照/恢复**。
- 后台异步完成快照上传，上传期间在**非本机节点从快照启动/恢复会直接报错**。
- 上传完成后，同机型的所有节点都可以使用快照/恢复。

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
