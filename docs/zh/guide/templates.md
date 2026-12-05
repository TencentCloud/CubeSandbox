# 模板概览 (Templates)

模板是 CubeSandbox 创建沙箱时使用的可复用运行环境。它不仅包含来自 OCI 镜像的根文件系统，还包含沙箱启动所需的配置和预热后的 MicroVM 快照。基于同一个模板可以反复创建相互隔离、环境一致的沙箱，并通过恢复快照缩短启动时间。

## 核心概念

### OCI 镜像

OCI（Open Container Initiative）定义了容器镜像的开放标准。日常使用的 Docker 镜像通常就是 OCI 镜像：它由一组只读文件系统层和镜像配置组成，记录了操作系统文件、应用及依赖，以及 `ENTRYPOINT`、`CMD`、环境变量等启动信息。镜像一般以 `仓库/名称:标签` 引用，例如 `docker.io/library/python:3.11`，也可以用 digest 锁定具体内容。

CubeSandbox 不会把 OCI 镜像直接当作沙箱运行。它会拉取并展开镜像，将其转换为适合 MicroVM 使用的 rootfs，按镜像中的启动配置运行服务，然后生成可快速恢复的模板快照。因此，OCI 镜像是模板的输入，模板才是创建沙箱时使用的产物。

### 什么时候制作模板快照

CubeSandbox 拉取 OCI 镜像后，会用它启动一个临时 MicroVM。镜像中的入口程序、系统服务和应用会像正常启动沙箱一样运行。Cube 不会在进程刚启动时立刻制作模板，而是**等待指定的就绪探针成功**——默认为 HTTP 探针返回 2xx，使用 `--probe-type tcp` 时则为一次原始 TCP 连接成功；这表示环境已经到达适合保存的时刻。随后 Cube 冻结此时的文件系统和内存状态并生成模板快照。

选择探针，本质上是在定义“什么时候算启动完成”。探针返回得太早，快照可能生成在应用仍在初始化或依赖尚未预热时；探针始终不成功，模板构建则会超时。理想的探针端点应在模板中需要预热的服务都准备完成后才返回 2xx。

### 用端口和探针定义就绪时机

Cube 平台在制作模板时，会启动容器并探测容器是否已就绪——默认通过 HTTP 探测，使用 `--probe-type tcp` 时则通过一次原始 TCP 连接探测，适用于不提供 HTTP 服务的场景（如安卓镜像上的 `adbd` :5555、数据库或 SSH）。因此：

1. 使用默认 HTTP 探针时，你的容器镜像**必须**在某个固定端口上启动一个 HTTP 服务器，并提供返回 2xx 的就绪端点；它可以来自 `envd`，也可以来自你的应用。使用 `--probe-type tcp` 时，任何能接受 TCP 连接的端口都可以作为就绪信号，无需 HTTP 服务器。
2. 创建模板时**必须**指定以下参数：
   - `--expose-port <port>` — 声明就绪服务监听的端口
   - `--probe <port>` — 告诉 Cube 要探测哪个端口
   - `--probe-path <path>` — Cube 将 `GET` 的 HTTP 路径（仅 HTTP 探针有效，如 `/` 或 `/health`）
3. 被选择的探针端点应在**需要预热的服务完全准备好之后**才发出就绪信号：HTTP 探针意味着此时才返回 2xx，TCP 探针意味着此时才接受连接。Cube 会以此为信号制作快照；如果探测的是 `envd`，该信号只表示 `envd` 本身已经就绪。

一次模板构建选择一个探针端口（HTTP 探针还会选择一个路径）。Cube 会持续请求 `http://<sandbox>:<probe-port><probe-path>`——使用 `--probe-type tcp` 时则持续尝试连接 `<probe-port>`——直到成功后制作快照。

探针默认的整体超时为 `30s`。对于启动较慢、需要更久才能就绪的镜像，可用 `--probe-timeout <duration>` 调大，例如 `--probe-timeout 2m` 或 `--probe-timeout 90s`。该参数仅在同时指定 `--probe` 时生效。

另有两个参数可以调整探测行为：

- `--probe-type <http|tcp>` — 探测方式，默认 `http`
- `--probe-initial-delay <时长>` — 探针开始轮询前的等待时间，用于启动耗时固定的整操作系统镜像，如 `--probe-initial-delay 10s`。该延迟仅作用于模板构建沙箱；从模板恢复的沙箱会立即开始探测。

`envd` 是预装在 CubeSandbox 基础镜像中的一个后台服务：沙箱创建后，SDK 的“执行命令”“读写文件”和“打开终端”等操作，实际都会请求沙箱内的 `envd`。`envd` 默认监听 `49983`，其 `/health` 接口会在 `envd` 可以接收这些请求时返回 204。

下面的参数配置是一个最常见的例子，表示开放 `envd` 的 49983 端口，监听探测 49983 端口，并在 `/health` 返回成功后制作模板快照：

```bash
--expose-port 49983 --probe 49983 --probe-path /health
```

但 `envd` 就绪只代表 SDK 数据面已经就绪，不一定代表业务应用也已完成启动。如果模板需要预热 Web 应用、Jupyter 等其他服务，应把探针指向能够反映该应用就绪状态的端口和路径，详见[预热模板服务](./tutorials/prewarm-template-service.md)。

> `envd` 不是制作模板的必需组件。只提供自有 Web 服务且不使用命令、文件或终端等 SDK 能力的镜像，可以不安装 `envd`，直接探测应用自己的健康检查端点。需要这些 SDK 能力时，则应使用包含 `envd` 的基础镜像，或在构建模板时注入 `envd`。具体接入方式见[自定义模板镜像](./tutorials/bring-your-own-image.md)。

### 沙箱就绪语义

被探测的端口同时也是沙箱的就绪契约：由于模板只有在探针成功后才会被标记为就绪，因此由该模板创建的**运行中**沙箱，其被探测端口在创建返回时即可提供服务。客户端无需在 `create` 创建沙箱后额外等待或重试；通过 resume / 自动恢复重新运行起来的沙箱同样适用。

有两点需要注意：

- **该保证只覆盖被探测的端口。** 仅用 `--expose-port` 暴露而未被探测的端口，其上的服务在沙箱开始接收流量时可能仍在启动中；如果需要同样的就绪保证，请改为探测该端口。
- **服务自身必须健康。** 该保证针对的是平台侧的端口可达性——运行中的沙箱里若服务崩溃或停止监听，在其恢复之前仍然不可访问。


## 如何制作模板

CubeSandbox 支持两种制作方式：

- **从 OCI 镜像制作**：准备包含系统、工具和应用依赖的 OCI 镜像，再由 CubeSandbox 将其转换为模板。这是创建可复现模板的常用方式，详见[从 OCI 镜像制作模板](./tutorials/template-from-image.md)。
- **从运行中的沙箱制作**：先在沙箱内安装软件或调整环境，再将其当前文件系统和内存状态提交为新模板。适合交互式调试和快速固化环境，详见[将运行中的沙箱提交为模板](./tutorials/template-from-sandbox.md)。

无论采用哪种方式，模板制作过程都可以概括为：准备根文件系统，启动 MicroVM 并等待环境就绪，生成快照，最后注册并发布模板。模板就绪后，CubeSandbox 可以用它快速创建新的沙箱；如果是历史模板或旧部署中仍保存在 CubeMaster 本地盘上的 artifact，也可以后续再用 `cubemastercli tpl merge <template-id>` 把该 rootfs 迁入 TC 管理的 artifact 存储。对**存量镜像对应的历史模板**，文档口径应统一为：**`tpl merge` 解决历史 artifact 的存储收敛问题，`tpl redo` 解决节点侧重新分发 / 必要时重建问题。** 典型场景是后续开启 `s3Backed=true`，需要将历史 artifact 从本地盘迁移到 **S3 托管存储**；若同一次运维还需要重新覆盖节点，则在 `merge` 完成后再执行 `redo`。

## 模板与镜像的关系

OCI 镜像是制作模板的一种输入，而不是可直接启动的 CubeSandbox 模板。两者的主要区别如下：

| | OCI 镜像 | CubeSandbox 模板 |
| --- | --- | --- |
| 包含内容 | 根文件系统和容器元数据 | 根文件系统、MicroVM 快照及沙箱运行配置 |
| 主要用途 | 分发和复现软件环境 | 快速创建 CubeSandbox 沙箱 |
| 使用方式 | 需要先转换为模板 | 可以直接用于创建沙箱 |

因此，同一个 OCI 镜像可以根据 CPU、内存、网络、启动命令等配置制作出不同的模板；从运行中沙箱提交的模板，则会保留该沙箱提交时的文件系统和内存状态。

## 沙箱动态 CPU / 内存扩容

制作模板时可以声明可选的热插拔上限，使基于同一模板快照恢复的沙箱在创建时直接**向上扩容** CPU 和/或内存，而无需重建模板：

- **制作模板（`POST /templates`）**：在基础规格 `cpu`、`memory` 之外，指定 `maxCpu`（毫核）和/或 `maxMemory`（MiB）。
- **创建沙箱（`POST /sandboxes`）**：按需传入 `cpu`（毫核）和/或 `memory`（MiB），范围需落在模板的 `[cpu, maxCpu]` 与 `[memory, maxMemory]` 区间内。

> **单位注意**：REST / Go SDK 的 `cpu`、`maxCpu`，以及 Python SDK 的 `cpu_count`、`max_cpu_count` 和 Node.js SDK 的 `cpuCount`、`maxCpuCount`，单位均为**毫核（millicores）**，而非 vCPU 核数——例如 **4 核需传 `4000`**，**8 核需传 `8000`**。

### 行为与限制

- **仅支持扩容**：请求的 `cpu` 和 `memory` 必须大于等于模板基础值，且不超过 `maxCpu` / `maxMemory`。
- **步长要求**：`cpu` 与 `maxCpu` 必须为整核（`1000` 毫核的整数倍）；内存增量（`memory - template.memory` 与 `maxMemory - template.memory`）必须为 `128` MiB 的整数倍。
- **架构限制**：VM CPU / 内存热插拔目前**仅支持 `x86_64` 宿主机**（ARM64 宿主机将拒绝 VM 热插拔扩容请求）。
- **ACPI 内存热插槽上限**：Cloud Hypervisor 单台 VM 最多提供 **8 个 ACPI 内存热插槽**。每次基于 VM 快照扩容内存都会占用一个插槽，并会随 `pause` / `resume` 及 `commit` 生成的派生 VM 快照保留。同一条快照链路上最多支持 **8 次**连续内存扩容，超出后会在恢复扩容阶段显式报错（ACPI 内存热插槽耗尽 / `NoSlotAvailable`）；如需继续扩容，请基于新的基础模板构建或使用 `fs-only` 快照重置插槽。
- **生命周期保持**：扩容后的 CPU 和内存规格在 `pause` / `resume` 后保持不变；`commit` 生成的新模板会以扩容后的规格作为新基线，同时继承原有的 `maxCpu` / `maxMemory` 上限。注意：**内存**扩容后的下一次 `pause` 或打快照（`create_snapshot` / `commit`）会因内存大于原基线而回退为**全量内存快照**，耗时相对增量快照会延长；完成后同规格下的后续操作会恢复增量快照。
- **预留开销与扩容启动耗时**：配置 `maxCpu` / `maxMemory` 后，沙箱启动仍按基础 `cpu` / `memory` 分配，不会提前占用最大宿主机 vCPU 线程或物理内存；但较大的 `maxCpu` 会增大 guest 内核的 possible-CPU 数据结构（每个 possible vCPU 约 ~0.5 MiB guest 内存，实测 `boot=1, max=64` 相比 `boot=1, max=1` 约增加 ~30 MiB guest 可用内存开销与 ~15 MiB 宿主机 VMM RSS，`maxMemory` 扩容前开销几乎可忽略）。实际扩容创建时会额外带来热插拔与 guest 上线耗时（`x86_64` XFS `boot=2C/1G` 实测：不扩容约 52 ms、仅扩内存至 2G 约 108 ms、仅扩 CPU 至 4C 约 203 ms、同时扩至 4C/2G 约 223 ms），详见[动态调整 CPU 与内存](./dynamic-cpu-memory-resize.md)。

## 下一步

- [从 OCI 镜像制作模板](./tutorials/template-from-image.md) — 完整的 CLI 指南，包括探针配置、进度监控和故障排查。
- [将运行中的沙箱提交为模板](./tutorials/template-from-sandbox.md) — 固化沙箱当前环境，并按需覆盖创建请求。
- [动态调整 CPU 与内存](./dynamic-cpu-memory-resize.md) — 声明模板 `maxCpu`/`maxMemory` 上限、通过 REST/CLI/各语言 SDK 扩容创建沙箱，以及预留开销实测分析。
- [环境变量](./environment-variables.md) — 区分模板、Sandbox 与单次执行的环境变量作用域和覆盖规则。
