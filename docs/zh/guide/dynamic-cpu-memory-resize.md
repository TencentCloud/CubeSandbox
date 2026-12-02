# 动态调整 CPU 与内存

默认情况下，基于某个 CubeSandbox 模板创建的沙箱都会继承该模板 MicroVM 快照固化下来的 CPU 和内存规格。如果业务同时需要 `2C/1G`、`4C/2G`、`8C/4G` 等多档规格，传统做法不得不为每一档分别构建、分发和维护独立模板。

通过**动态 CPU 与内存扩容**能力，你可以在制作模板时声明可选的热插拔上限（`maxCpu` 与 `maxMemory`），随后在基于该模板创建沙箱时按需指定更大的 `cpu` 和/或 `memory`。沙箱仍从同一份预热快照快速恢复，并在 `postStart` 钩子、就绪探针及 SDK 命令执行之前完成额外 vCPU 和内存的热插拔。

## 工作原理

1. **制作模板（`POST /templates`）**：模板仍以基础规格 `cpu`、`memory` 启动并生成快照，同时在 MicroVM 配置中预留 `maxCpu` 与 `maxMemory` 热插拔上限。
2. **按基础规格创建沙箱**：调用 `POST /sandboxes` 时不传 `cpu` 和 `memory`，沙箱直接以模板基础规格恢复运行。
3. **按扩容规格创建沙箱**：调用 `POST /sandboxes` 时传入位于 `[cpu, maxCpu]` 与 `[memory, maxMemory]` 区间内的更大规格后，CubeMaster 会按**扩容后的资源需求**进行调度和跨节点放置，Cubelet/CubeShim 会在恢复快照后立即完成 VM CPU/内存热插拔与宿主机/容器 cgroup 更新，确保 `postStart` 钩子和业务进程从启动起即可使用完整扩容资源。

## 参数单位与约束规则

> **单位注意**：REST API、CLI、Go SDK 中的 `cpu` / `maxCpu`，Python SDK 中的 `cpu_count` / `max_cpu_count`，以及 Node.js SDK 中的 `cpuCount` / `maxCpuCount`，单位均为**毫核（millicores）**而非 vCPU 核数——例如 **2 核传 `2000`**、**4 核传 `4000`**、**8 核传 `8000`**。所有内存参数单位均为 **MiB**。

- **仅支持向上扩容**：创建沙箱时请求的 `cpu` 和 `memory` 必须满足 `template.cpu <= cpu <= template.maxCpu` 以及 `template.memory <= memory <= template.maxMemory`，不支持缩容到模板基础规格以下。
- **步长与对齐**：
  - `maxCpu` 与覆盖指定的沙箱 `cpu` 必须为整核（`1000` 毫核的整数倍，如 `2000`、`4000`、`8000`）。
  - 内存增量（`maxMemory - template.memory` 与 `memory - template.memory`）必须为 `128` MiB 的整数倍。
- **支持单维扩容**：可以只扩 CPU、只扩内存，或同时扩容两项；未传入的维度保持模板基础规格。
- **架构限制**：VM CPU / 内存热插拔目前**仅支持 `x86_64` 宿主机**，ARM64 宿主机将拒绝 VM 热插拔扩容请求。
- **ACPI 内存热插槽上限**：Cloud Hypervisor 单台 VM 最多暴露 **8 个 ACPI 内存热插槽**。每次基于 VM 快照扩容内存都会占用 1 个插槽，并会随 `pause`/`resume` 及 `commit` 生成的派生 VM 快照保留。同一条快照链路上最多支持 **8 次**连续内存扩容，第 9 次内存增长会在恢复扩容阶段显式报错（`NoSlotAvailable`）；如需继续扩容，可基于新基础模板重建或使用 `fs-only` 快照重置插槽。
- **生命周期行为**：
  - `pause` / `resume` 会保留扩容后的 CPU 与内存规格。
  - 故障冷重启（`restart`）会直接按扩容后的规格拉起。
  - `commit`（将扩容后的沙箱提交为新模板或快照）会以扩容后的规格作为新基线，并保留原有的 `maxCpu` / `maxMemory` 上限，支持在上限内继续二次扩容。

## 各接入方式参数对照表

| 含义 | REST API（`CubeAPI`） | CLI（`cubemastercli`） | Python SDK | Node.js SDK | Go SDK | 单位 |
| --- | --- | --- | --- | --- | --- | --- |
| 模板基础 CPU | `cpu` | `--cpu` | `cpu_count` | `cpuCount` | `CPU` | 毫核（`2000` = 2 核） |
| 模板基础内存 | `memory` | `--memory` | `memory_mb` | `memoryMb` | `Memory` | MiB |
| 模板最大 CPU | `maxCpu` | `--max-cpu` | `max_cpu_count` | `maxCpuCount` | `MaxCPU` | 毫核（`1000` 整数倍） |
| 模板最大内存 | `maxMemory` | `--max-memory` | `max_memory_mb` | `maxMemoryMb` | `MaxMemory` | MiB（相对基础增量需为 `128` 整数倍） |
| 沙箱扩容 CPU | `cpu` | — | `cpu_count` | `cpuCount` | `CPU` | 毫核（`1000` 整数倍） |
| 沙箱扩容内存 | `memory` | — | `memory_mb` | `memoryMb` | `Memory` | MiB（相对基础增量需为 `128` 整数倍） |

## 第一步：制作声明最大 CPU 与内存的模板

以下示例均构建一个基础规格为 **2 核 / 1024 MiB**、最大可扩容至 **8 核 / 4096 MiB** 的模板。

### REST API（`POST /templates`）

```bash
curl -X POST "http://<cubeapi-host>:3000/templates" \
  -H "Content-Type: application/json" \
  -H "X-API-Key: <your-api-key>" \
  -d '{
    "image": "ghcr.io/example/python-runtime:3.12",
    "alias": "python-resizable",
    "writableLayerSize": "2G",
    "exposedPorts": [49983],
    "probePort": 49983,
    "probePath": "/health",
    "cpu": 2000,
    "memory": 1024,
    "maxCpu": 8000,
    "maxMemory": 4096
  }'
```

提交后轮询 `GET /templates/<templateID>`，待状态变为 `READY` 后即可创建沙箱。

### CLI（`cubemastercli`）

```bash
cubemastercli tpl create-from-image \
  --image ghcr.io/example/python-runtime:3.12 \
  --alias python-resizable \
  --writable-layer-size 2G \
  --expose-port 49983 \
  --probe 49983 \
  --probe-path /health \
  --cpu 2000 \
  --memory 1024 \
  --max-cpu 8000 \
  --max-memory 4096
```

### 各语言 SDK

::: code-group

```python [Python]
import time
from cubesandbox import Template

job = Template.build(
    image="ghcr.io/example/python-runtime:3.12",
    name="python-resizable",
    writable_layer_size="2G",
    exposed_ports=[49983],
    probe_port=49983,
    probe_path="/health",
    cpu_count=2000,       # 基础 2 核（毫核）
    memory_mb=1024,       # 基础 1024 MiB
    max_cpu_count=8000,   # 最大可扩至 8 核（毫核）
    max_memory_mb=4096,   # 最大可扩至 4096 MiB
)

while True:
    info = Template.get(job.template_id)
    if info.status == "READY":
        break
    if info.status in ("FAILED", "ERROR"):
        raise RuntimeError(f"template build failed: {info}")
    time.sleep(2)
```

```ts [Node.js]
import { Template } from "@cubesandbox/sdk";

const job = await Template.build({
  image: "ghcr.io/example/python-runtime:3.12",
  name: "python-resizable",
  writableLayerSize: "2G",
  exposedPorts: [49983],
  probePort: 49983,
  probePath: "/health",
  cpuCount: 2000,      // 基础 2 核（毫核）
  memoryMb: 1024,      // 基础 1024 MiB
  maxCpuCount: 8000,   // 最大可扩至 8 核（毫核）
  maxMemoryMb: 4096,   // 最大可扩至 4096 MiB
});

while (true) {
  const info = await Template.get(job.templateId);
  if (info.status === "READY") break;
  if (info.status === "FAILED" || info.status === "ERROR") {
    throw new Error(`template build failed: ${JSON.stringify(info)}`);
  }
  await new Promise((r) => setTimeout(r, 2000));
}
```

```go [Go]
package main

import (
	"context"
	"fmt"
	"time"

	cubesandbox "github.com/tencentcloud/CubeSandbox/sdk/go"
)

func main() {
	ctx := context.Background()
	client, err := cubesandbox.NewClient()
	if err != nil {
		panic(err)
	}
	defer client.Close()

	probePort := uint16(49983)
	job, err := client.BuildTemplate(ctx, cubesandbox.BuildTemplateOptions{
		Image:             "ghcr.io/example/python-runtime:3.12",
		Name:              "python-resizable",
		WritableLayerSize: "2G",
		ExposedPorts:      []uint16{49983},
		ProbePort:         &probePort,
		ProbePath:         "/health",
		CPU:               cubesandbox.Uint32Ptr(2000), // 基础 2 核（毫核）
		Memory:            cubesandbox.Uint32Ptr(1024), // 基础 1024 MiB
		MaxCPU:            cubesandbox.Uint32Ptr(8000), // 最大可扩至 8 核（毫核）
		MaxMemory:         cubesandbox.Uint32Ptr(4096), // 最大可扩至 4096 MiB
	})
	if err != nil {
		panic(err)
	}

	for {
		info, err := client.GetTemplate(ctx, job.TemplateID)
		if err != nil {
			panic(err)
		}
		if info.Status == "READY" {
			fmt.Println("template ready:", info.TemplateID)
			break
		}
		if info.Status == "FAILED" || info.Status == "ERROR" {
			panic(fmt.Sprintf("template build failed: %+v", info))
		}
		time.Sleep(2 * time.Second)
	}
}
```

:::

## 第二步：基于模板创建指定 CPU 与内存的沙箱

模板就绪后，创建沙箱时既可以不传资源字段以基础规格启动，也可以在 `[cpu, maxCpu]` 与 `[memory, maxMemory]` 范围内按需扩容。

### REST API（`POST /sandboxes`）

同时扩容 CPU 和内存至 **4 核 / 2048 MiB**：

```bash
curl -X POST "http://<cubeapi-host>:3000/sandboxes" \
  -H "Content-Type: application/json" \
  -H "X-API-Key: <your-api-key>" \
  -d '{
    "templateID": "python-resizable",
    "timeout": 300,
    "cpu": 4000,
    "memory": 2048
  }'
```

如果只需要单维扩容，可只传 `"memory": 2048`（保持 2 核）或只传 `"cpu": 4000`（保持 1024 MiB）；两者都不传时则按模板基础规格 `2C/1024Mi` 启动。

### 各语言 SDK

::: code-group

```python [Python]
from cubesandbox import Sandbox

# 扩容创建：4 核 / 2048 MiB
with Sandbox.create(
    template="python-resizable",
    timeout=300,
    cpu_count=4000,   # 4 核（毫核）
    memory_mb=2048,   # 2048 MiB
) as sb:
    res = sb.commands.run("nproc && grep MemTotal /proc/meminfo")
    print(res.stdout)

# 基础规格创建：继承模板的 2 核 / 1024 MiB
with Sandbox.create(template="python-resizable", timeout=300) as sb:
    print(sb.commands.run("nproc").stdout)
```

```ts [Node.js]
import { Sandbox } from "@cubesandbox/sdk";

// 扩容创建：4 核 / 2048 MiB
const sb = await Sandbox.create({
  template: "python-resizable",
  timeout: 300,
  cpuCount: 4000, // 4 核（毫核）
  memoryMb: 2048, // 2048 MiB
});

try {
  const res = await sb.commands.run("nproc && grep MemTotal /proc/meminfo");
  console.log(res.stdout);
} finally {
  await sb.kill();
}
```

```go [Go]
package main

import (
	"context"
	"fmt"
	"time"

	cubesandbox "github.com/tencentcloud/CubeSandbox/sdk/go"
)

func main() {
	ctx := context.Background()
	client, err := cubesandbox.NewClient()
	if err != nil {
		panic(err)
	}
	defer client.Close()

	// 扩容创建：4 核 / 2048 MiB
	sb, err := client.Create(ctx, cubesandbox.CreateOptions{
		TemplateID: "python-resizable",
		Timeout:    5 * time.Minute,
		CPU:        cubesandbox.Uint32Ptr(4000), // 4 核（毫核）
		Memory:     cubesandbox.Uint32Ptr(2048), // 2048 MiB
	})
	if err != nil {
		panic(err)
	}
	defer sb.Kill(ctx)

	res, err := sb.Commands().Run(ctx, "nproc && grep MemTotal /proc/meminfo", cubesandbox.CommandOptions{})
	if err != nil {
		panic(err)
	}
	fmt.Println(res.Stdout)
}
```

:::

## 声明更大上限带来的额外开销

在模板上声明 `maxCpu` 和 `maxMemory` **不会**在沙箱实际扩容前提前占用最大宿主机资源，但会给 guest 内核和 VMM 进程带来一定可量化的预留元数据开销。

### 哪些资源**不会**提前消耗

- **宿主机 vCPU 线程**：Cloud Hypervisor 仅按基础启动核数创建 vCPU 线程。给 1 核模板配置 `maxCpu=64000` 并不会提前拉起 64 个宿主机 vCPU 线程。
- **宿主机物理内存与调度配额**：声明 `maxMemory` 不会提前分配物理内存，也不会在未扩容沙箱上按最大内存扣减节点调度配额。
- **快照恢复耗时**：即便配置较大上限，快照恢复延迟仅增加数毫秒。

### 扩容前的实测开销（`boot = 1 核 / 1024 MiB`）

下表为在 `x86_64` KVM 节点上，基于不同 `maxCpu` / `maxMemory` 上限模板恢复**未扩容** `1C/1G` 沙箱的实测数据：

| 模板配置 | Restore 耗时 | Guest `possible` CPU | Guest `MemTotal` | Guest `MemAvailable` | Guest `Percpu` | Guest `Slab` | Host Shim RSS | Host 线程数 |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| `boot=1C/1G`, `max=none` | ~61 ms | `0` | 985,760 kB | 682,272 kB | 300 kB | 30,592 kB | 137,964 kB | 24 |
| `boot=1C/1G`, `max=16C/1G` | ~63 ms | `0-15` | 981,636 kB | 679,488 kB | 4,800 kB | 32,980 kB | 141,292 kB | 24 |
| `boot=1C/1G`, `max=32C/1G` | ~67 ms | `0-31` | 977,280 kB | 668,412 kB | 9,600 kB | 35,484 kB | 142,364 kB | 24 |
| `boot=1C/1G`, `max=64C/1G` | ~67 ms | `0-63` | 968,560 kB | 652,060 kB | 19,200 kB | 40,368 kB | 153,388 kB | 24 |
| `boot=1C/1G`, `max=64C/8G` | ~67 ms | `0-63` | 968,560 kB | 652,432 kB | 19,200 kB | 40,372 kB | 147,800 kB | 23 |

核心结论：

- **`maxCpu` 开销**：更大的 `maxCpu` 会增大 guest Linux 内核的 possible-CPU per-CPU（`Percpu`）和 `Slab` 数据结构，大约**每增加 1 个 possible vCPU 占用 ~0.5 MiB guest 内存**。`maxCpu=64000` 相比 `maxCpu=1000` 约减少 **~30 MiB** guest `MemAvailable`、增加 **~15 MiB** 宿主机 VMM RSS，宿主机线程数无增长。
- **`maxMemory` 开销**：较大的 `maxMemory`（例如 1 GiB 基础模板配置 `maxMemory=8192`）在扩容前对 guest 可用内存和宿主机 RSS 的额外开销几乎可以忽略不计。

### 扩容创建时的启动耗时影响（`boot = 2 核 / 1 GiB`，`max = 8 核 / 4 GiB`）

未扩容沙箱的恢复速度几乎不受上限影响；但创建时实际指定更大的 `cpu` 和/或 `memory` 时，会在 `create` 返回前执行 VM 热插拔、guest 内核在线化以及同步 cgroup 更新，从而增加启动耗时。以下为 `x86_64` XFS 节点（本地已有模板镜像）上的实测端到端创建耗时：

| 沙箱创建覆盖参数 | 生效 Guest 规格 | 端到端创建耗时 | 相对基础规格增量 |
| --- | --- | --- | --- |
| 不覆盖（基础规格） | 2 vCPU / 1 GiB（`MemTotal` 960 MiB） | ~52 ms | — |
| 仅扩容内存 `memory=2048` | 2 vCPU / 2 GiB（`MemTotal` 1984 MiB） | ~108 ms | +~56 ms |
| 仅扩容 CPU `cpu=4000` | 4 vCPU / 1 GiB（`MemTotal` 960 MiB） | ~203 ms | +~151 ms |
| 同时扩容 `cpu=4000`, `memory=2048` | 4 vCPU / 2 GiB（`MemTotal` 1984 MiB） | ~223 ms | +~171 ms |

- **仅扩容内存**会增加约 **50–60 ms** 启动耗时（ACPI 内存热插拔、guest sysfs 内存块上线及 cgroup 刷新）。
- **扩容 CPU** 增加的耗时更明显（约 **150 ms**），主要来自 guest Linux 内核 SMP CPU 上线与 sysfs 联机开销；同时扩容 CPU 与内存总耗时约 **220 ms**。
- **内存扩容后首次 `pause` / 打快照耗时延长**：由于扩容后的 VM 内存容量大于原模板的内存快照基线，**内存变化后的下一次 `pause` 或打快照（`create_snapshot` / `commit`）会跳过增量复用、退化为全量内存快照**，因此该次操作的写入量和耗时都会明显延长。完成这次全量快照后，在相同内存规格下的后续 `pause` / 打快照会以新快照为基线，重新恢复增量内存快照（直到再次扩容内存）。
- **扩容后的运行开销**：当沙箱实际以更大 `cpu`/`memory` 创建时，集群调度、跨节点快照放置、宿主机与容器 cgroup 都会按**扩容后的最终规格**计费与限额，而非模板基础规格。

### 选型与配置建议

- **按实际业务上限设置 `maxCpu`**：尤其是 `256 MiB–512 MiB` 的小内存模板，盲目设置 `maxCpu=64000` 会白白占用约 ~30 MiB guest 内核内存；将其设为贴合业务档位的 `8000` 或 `16000` 仅消耗约 3–7 MiB。
- **`maxMemory` 可按需适当放宽**：扩容前几乎无额外内存开销，只要确保相对基础内存的增量满足 `128 MiB` 步长对齐，并注意单条快照链路最多 8 次内存热插拔的 ACPI 插槽限制。
- **在模板收敛与启动延迟之间权衡**：对于多档位或低频扩容场景，推荐使用单份可扩容模板避免维护多份镜像模板；如果某个高频大规格档位（如 `4C/2G`、`8C/4G`）对启动延迟极度敏感（要求 ~50 ms 级冷启），仍建议为该档位保留一份独立的基础模板，避免每次创建都承担 ~150–170 ms 的热插拔耗时。

## 下一步

- [模板概览](./templates.md) — 了解模板快照、探针与就绪语义。
- [从 OCI 镜像制作模板](./tutorials/template-from-image.md) — 完整的 CLI 制作与排障流程。
- [沙箱生命周期](./lifecycle.md) — 了解扩容规格在暂停、恢复、超时与重启时的行为。
- [快照、回滚与克隆](./snapshot-rollback-clone.md) — 了解快照与克隆和扩容沙箱的配合方式。
