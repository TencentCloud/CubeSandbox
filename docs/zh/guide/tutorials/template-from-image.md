# 从 OCI 镜像制作模板

本文介绍如何从标准 OCI 容器镜像出发，完成模板的创建、进度监控、可选的 `tpl merge` 存储迁移，以及删除操作。

建议在开始前先阅读[模板概览](../templates.md)，了解 OCI 镜像、模板快照、端口、探针和 `envd` 等相关概念。

## 前置条件

- 已安装 `cubemastercli` 并可以连接 CubeMaster
- OCI 镜像须可被 CubeMaster 节点访问（公开仓库或已配置认证的私有仓库）

> 明文 HTTP 仓库（未启用 TLS）须在镜像引用前加上 `http://`，例如 `http://harbor.internal:5000/ns/app:tag`。不加此前缀时，CubeMaster 默认走 HTTPS（localhost 和 RFC1918 地址除外）。

## 第一步 — 选择 OCI 镜像

`create-from-image` 接收一个已经构建并发布的 OCI 镜像。本教程使用预装 `envd` 的 CubeSandbox 基础镜像：

```text
ghcr.io/tencentcloud/cubesandbox-base:latest
```

该镜像中的 `envd` 默认监听 `49983`，可以直接使用 `GET /health` 作为模板探针。

如需自定义镜像模板以及将其他现有镜像接入 CubeSandbox，请参阅[自定义模板镜像](./bring-your-own-image.md)。

## 第二步 — 从镜像创建模板

使用 `tpl create-from-image` 子命令发起构建任务：

```bash
cubemastercli tpl create-from-image \
  --image     ghcr.io/tencentcloud/cubesandbox-base:latest \
  --writable-layer-size 1G \
  --expose-port 49983 \
  --probe 49983 \
  --probe-path /health
```

> 加上 `--backend jfs` 后，模板及其派生的沙箱 / 快照会走集群共享的 JuiceFS CoW 后端（预览版），这是 [跨机 Pause / Resume / FromSnap](../cross-node-snapshot/requirements.md) 的前提。省略该标志则沿用默认的单机 `xfs` 路径。


构建模板的过程可以暴露多个端口以及自定义探针路径，也可以传入环境变量

```bash
cubemastercli tpl create-from-image \
  --image     cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/sandbox-code:latest \
  --writable-layer-size 1G \
  --expose-port 49999 \
  --expose-port 49983 \
  --probe      49999 \
  --probe-path /health \
  --env        MY_ENV=production
```

`--user` 指定模板构建进程、以及之后从该模板创建的沙箱的容器用户。写法是 `uid`、`uid:gid`、`用户名` 或 `用户名:gid`，组必须是数字。不传 `--user` 时仍然以 root 运行，和以前一样。

```bash
cubemastercli tpl create-from-image \
  --image     ghcr.io/tencentcloud/cubesandbox-base:latest \
  --writable-layer-size 1G \
  --user      1000:1000
```

`POST /templates` 的字段名也是 `user`。模板构建仍然保持 privileged，构建过程才能准备设备；变的只是容器进程的用户。

`--host` 给从这个模板创建的沙箱追加 `/etc/hosts`。可以重复传入。逗号表示多个名字共用一个地址，IPv6 地址用方括号，并且要加引号，否则 shell 会把方括号当作通配符（默认 zsh 下会报 `no matches found`）。`POST /templates` 的字段是 `hosts`：`[{"ip":"10.0.0.8","hostnames":["registry.internal"]}]`。Cubelet 在沙箱启动时写入这个文件。这些名字不进 rootfs，也不改变 `template_spec_fingerprint`。名字里不能有空格、Tab、`:`、`#` 或控制字符，否则会改变 `/etc/hosts` 的解析结果。

```bash
cubemastercli tpl create-from-image \
  --image     ghcr.io/tencentcloud/cubesandbox-base:latest \
  --writable-layer-size 1G \
  --host      registry.internal:10.0.0.8 \
  --host      'git.internal:[2001:db8::1]'
```

::: warning `/etc/hosts` 里的名字不能当作域名放进 `allow_out`
`--host` / `hosts` 写进 `/etc/hosts` 的名字在沙箱内就解析完了，不会发出 DNS 查询。CubeVS 对域名 `allow_out`、限定端口的域名，以及 L7 `rules` 的 `host` / `sni`，只从出站 DNS A 应答里学习地址。把这些名字写进 `allow_out` 不会放行对应流量。

要放行就写地址本身：IPv4、CIDR，或限定端口的 IP，例如 `10.0.0.8:443:tcp`。`allow_internet_access` 保持开启时，内置内部网段（`10.0.0.0/8`、`172.16.0.0/12`、`192.168.0.0/16`，以及[网络策略](../network-policy.md#配置语法)里列出的其余网段）仍然拒绝，除非在 `allow_out` 里按 IP 写明。
:::

::: details 高级选项：自定义 Guest 内核参数（`--kernel-cmdline-append`）

如果需要在模板中调优 guest 内存回收行为，可通过 `--kernel-cmdline-append` 追加内核参数（可重复传入，格式为 `module.param` 或 `module.param=value`）。目前仅支持 `page_reporting.*` 与 `damon_reclaim.*` 参数；参数会在构建模板时固化到快照中，基于该模板创建的沙箱会自动继承。

```bash
cubemastercli tpl create-from-image \
  --image     ghcr.io/tencentcloud/cubesandbox-base:latest \
  --writable-layer-size 1G \
  --kernel-cmdline-append page_reporting.page_reporting_order=6
```

关于完整配置示例、DAMON 监控区间行为以及与动态内存扩容配合时的注意事项，请参阅 [沙箱内存节省与回收](../memory-reclaim.md)。

:::

### 配置容器生命周期钩子

通过 CubeAPI 的 `POST /templates` 请求体中的可选字段 `lifecycle`，可以在沙箱启动或优雅删除时执行命令。可以只配置一个钩子，也可以同时配置两个。`exec.command` 数组的首项是镜像中可用的可执行程序，其余各项是传给该程序的参数。命令以容器用户身份运行。

```json
{
  "image": "registry.example.com/my-app:latest",
  "writableLayerSize": "1G",
  "lifecycle": {
    "postStart": {
      "exec": { "command": ["/usr/local/bin/init-workspace"] }
    },
    "preStop": {
      "exec": { "command": ["/usr/local/bin/flush-workspace"] }
    }
  }
}
```

命令会直接执行，不会隐式启动 shell。可执行文件（`command[0]`）不能为空或包含首尾空白，其他参数保持原样。如果需要使用 `&&`、管道、重定向或环境变量展开等 shell 功能，请显式调用 shell。例如，当镜像包含 `/bin/sh` 时，`postStart` 钩子可以这样配置：

```json
{
  "postStart": {
    "exec": {
      "command": ["/bin/sh", "-c", "mkdir -p /tmp/workspace-cache && echo ready > /tmp/workspace-ready"]
    }
  }
}
```

- `postStart` 在每个新沙箱就绪前执行，包括从模板快照创建的沙箱。同一沙箱的所有容器共用 10 秒钩子执行预算，容器启动时间不计入该预算。如果命令返回非零退出码或超时，沙箱创建失败并开始清理。
- `preStop` 在优雅删除期间、guest 仍可执行命令时运行。钩子执行和发送 `SIGTERM` 后等待主进程退出共用最多 5 秒。旧有 HTTP `Poststop` 钩子在 `SIGTERM` 之前执行，其耗时可能用尽剩余终止宽限时间。删除请求剩余时间较短时，这个时限也会缩短。Cubelet 会记录钩子的失败和超时，并继续删除。重试删除时会跳过已尝试执行的钩子。超时钩子进程会获得一次独立且有时限的清理尝试。

构建模板快照或暂停、恢复、重启已有沙箱时会跳过这两个钩子。

`POST /sandboxes` 接受的沙箱级 `lifecycle` 对象通过 `onTimeout` 和 `autoResume` 控制空闲时的行为，与 `POST /templates` 接受的模板容器生命周期钩子是不同的配置。

## 第三步 — 监控进度

有两种方式跟踪构建任务。

### Watch（阻塞，推荐）

`tpl watch` 循环轮询任务，直到任务到达终态（`READY` 或 `FAILED`）才退出：

```bash
cubemastercli tpl watch --job-id <job_id>
```

任务完成时的示例输出：

```
job_id:                    2e71b561-153e-4c08-ac37-5270d94f5f15
template_id:               tpl-748094d2f2374b0a8a37e6ec
attempt_no:                1
artifact_id:               rfs-1e8e07c90e9bb8eff94ecde2
status:                    READY
phase:                     READY
progress:                  100%
distribution:              1/1 ready, 0 failed
template_spec_fingerprint: 1e8e07c90e9bb8eff94ecde20396002c411f6b812612a2a05086b85fe245b858
artifact_status:           READY
artifact_sha256:           5d413bc735062d49d36ef9c0e62cd0c3a915853be5ec0c7fba90e13d9fd33f79
template_status:           READY
```

主要输出字段说明：

| 字段 | 说明 |
|------|------|
| `status` / `template_status` | 任务和模板的整体状态。`READY` 表示模板可用。 |
| `phase` | 当前流水线阶段，依次推进：`PULLING`（拉取镜像）→ `UNPACKING`（解包）→ `BUILDING_EXT4`（构建 rootfs）→ `DISTRIBUTING`（分发到节点）→ `CREATING_TEMPLATE`（生成模板快照）→ `READY`。 |
| `progress` | 任务整体进度百分比（例如在 `BUILDING_EXT4` 阶段期间会保持在 `40%`）。 |
| `build_step` | 在 `BUILDING_EXT4` 阶段当前正在执行的子步骤及该步骤内的进度（例如应用镜像层、创建或校验 ext4 文件系统、上传产物）。仅在步骤进行中显示，构建完成后自动清除。 |
| `distribution` | `N/M ready` — 已收到 artifact 的集群节点数。 |
| `artifact_id` | 构建出的 rootfs artifact 的稳定 ID。 |
| `artifact_sha256` | rootfs artifact 的 SHA-256 摘要，用于完整性校验。 |
| `template_spec_fingerprint` | 用于复用已构建 rootfs（`artifact_id`）的指纹键。仅由源镜像 digest、`--user`、CubeEgress CA 和注入的 `envd` 决定；仅修改其他配置（`--cpu`/`--memory`、`--cmd`/`--arg`、`--env`、`--probe`、`--expose-port`、`--network-type`、`--dns`、`--host`、`--writable-layer-size`、生命周期钩子等）的模板会共享同一 `artifact_id`。 |

> 在 `BUILDING_EXT4` 阶段，构建和上传 rootfs 可能需要数分钟，期间整体 `progress` 会停留在 `40%`。此时 `tpl watch` 会在 `BUILDING_EXT4` 旁（非交互式日志中为 `step=...`）、`tpl status` 会通过 `build_step:` 实时显示当前子步骤进度，便于确认构建仍在推进。

### Status（单次查询）

只需查看一次当前状态而不阻塞时使用：

```bash
cubemastercli tpl status --job-id <job_id>
```


### 查看构建日志

用 `tpl watch` 跟踪构建阶段，用 `tpl status` 查看失败原因和排查提示，用 `tpl logs -f` 跟踪实时容器输出。加上 `--node` 可按节点 ID 或 IP 筛选。

使用构建命令返回的任务 ID。筛选值区分大小写。`--component` 可选 `CubeMaster`、`CubeTemplateCenter`、`Cubelet` 或 `container`，`--level` 可选 `info`、`warn` 或 `error`。

```bash
cubemastercli tpl logs --job-id <job_id> -f
cubemastercli tpl logs --job-id <job_id> --node <node_id_or_ip> --component container --level error
```

构建失败或只有部分副本就绪（`PARTIALLY_READY`）时，`tpl watch` 的结束摘要、`tpl status` 和 `tpl build-status --build-id <build_id>` 都会显示已采集的诊断信息，包括失败步骤、节点、超时预算和最近的 stderr 日志。若解释器错误中出现 `^M`，请先检查镜像中启动脚本的换行符，改为 LF 后再尝试构建。

`GET /templates/{templateID}/builds/{buildID}/logs` 返回结构化事件 `events`、文本行 `lines`、游标 `nextCursor`、翻页标志 `hasMore` 和日志可用状态 `availability`。保持筛选条件不变，将上一页的 `nextCursor` 作为下一页的 `since`。默认每页 100 条，最多 500 条。传入 `follow=1` 可通过 SSE 持续读取，每个 `build` 事件包含一页。读完当前可用的页后，服务端每 2 秒轮询一次。连接在 2 分钟后或发送终态的最后一页后关闭。若构建仍在进行，重连时将最新的 `nextCursor` 作为 `since` 传入。

```python
from cubesandbox import Template

diagnostics = Template.get_build_status(template_id, build_id).diagnostics
if diagnostics:
    print(diagnostics)

page = Template.get_build_logs(template_id, build_id, component="container")
while True:
    for line in page["lines"]:
        print(line)
    for event in page.get("live", []):
        print(event["message"])
    if not page["hasMore"]:
        break
    page = Template.get_build_logs(
        template_id, build_id, component="container", since=page["nextCursor"]
    )
```

`page["lines"]` 返回已保存的日志，包括构建结束后保留的失败输出。构建期间，可用的实时输出在 `page["live"]` 中。每次轮询时用新结果替换上一次的快照。只有已保存的 `events` 会推进游标。事件时间表示 Master 记录结果的时间，容器原始输出时间可能更早。

Cubelet 只读取本次操作期间新增的输出，每个输出流最多读取末尾 8 KiB，返回 16 行，每行上限为 512 字节。如果变量名表明它可能存放凭据，Cubelet 会遮盖该变量的值，不限长度。对其他环境变量，Cubelet 只遮盖至少 8 字节的值，绝对路径和数字除外。系统还会过滤常见凭据和私钥格式。请避免在日志中打印敏感信息。一次查询最多读取 16 个活跃节点，可使用 `node` 指定节点。

Master 在原有任务结果中保存最多 16 个失败副本的日志，保留期与任务记录一致。成功构建的容器输出不长期保存。查看 `availability` 可区分截断、轮转、无输出和日志不可用等情况。旧版 Cubelet 仍可构建，日志查询会显示 `unsupported`。

## 第四步 — 使用模板

`template_status: READY` 后，通过 `template_id` 使用 E2B SDK 创建沙箱：

```bash
export CUBE_TEMPLATE_ID=tpl-748094d2f2374b0a8a37e6ec
python CubeAPI/examples/create.py
```


## 查询模板

### 列出所有模板

```bash
cubemastercli tpl list
```

输出示例：

```
TEMPLATE_ID                  INSTANCE_TYPE   STATUS   CREATED_AT             IMAGE_INFO
tpl-748094d2f2374b0a8a37e6ec cubebox         READY    2026-04-02T08:10:30Z   docker.io/library/nginx:latest@sha256:abcd...
tpl-4ff5adc5eea44c14b1c8dbb3 cubebox         READY    2026-04-01T17:42:11Z   docker.io/library/python:3.11
```

`CREATED_AT` 使用 UTC RFC3339 格式输出。`IMAGE_INFO` 会优先展示镜像引用 +
digest（`image@sha256:...`）；当 digest 不可用时降级为仅展示镜像引用。

如果需要同时查看 `VERSION` 和 `LAST_ERROR`，使用宽格式输出：

```bash
cubemastercli tpl list -o wide
```

加 `--json` 输出完整 JSON，便于脚本处理：

```bash
cubemastercli tpl list --json | jq '.data[].template_id'
```

### 查看单个模板详情

```bash
cubemastercli tpl info tpl-748094d2f2374b0a8a37e6ec
```

模板 ID 既可以用位置参数传入（与 docker/kubectl 风格一致），也可以继续使用 `--template-id`，两种写法等价。

需要机器可读输出时，加上 `--json`：

```bash
cubemastercli tpl info tpl-748094d2f2374b0a8a37e6ec --json
```

如果想查看模板的创建配置，可再加 `--include-request`。返回的 `create_request` 会去掉下载凭据、镜像 token 和 inject secret。

```bash
cubemastercli tpl info tpl-748094d2f2374b0a8a37e6ec --json --include-request
```

如果想预览创建沙箱时最终生效的请求，可使用：

```bash
cubemastercli tpl render --template-id tpl-748094d2f2374b0a8a37e6ec --json
```

关于镜像 `ENV`、模板 `--env` 以及 Sandbox 运行时环境变量的作用域和覆盖规则，见[环境变量](../environment-variables.md)。

## 第五步 — （可选）把历史本地 artifact 迁入 TC 存储

大多数**新建**的 `from-image` 模板已经沿当前数据面直接走 TC 构建，因此**不一定需要再手动执行 `tpl merge`**。`tpl merge` 主要用于以下场景：

- 历史模板的 rootfs ext4 还只在 CubeMaster 本地磁盘上
- 集群后来开启了 `s3Backed=true`，希望把旧模板收敛进 S3 / TC artifact store
- artifact 已经迁移过，但你想再次触发幂等检查并清理遗留的本地 ext4 文件

命令名叫 `merge`，对应的 API 路径是 `/cube/template/migrate`。默认会阻塞到 migrate job 结束：

```bash
cubemastercli tpl merge tpl-748094d2f2374b0a8a37e6ec
```

如果只想提交 migrate job 就返回，可使用：

```bash
cubemastercli tpl merge tpl-748094d2f2374b0a8a37e6ec --detach
```

这里的 `merge` 指的是**artifact 存储迁移**，不是 `tpl render` 里看到的 `merged_request` 请求合并。

如果你在处理的是**存量镜像对应的历史模板**，文档口径应统一为：**`tpl merge` 解决历史 artifact 的存储收敛问题，`tpl redo` 解决节点侧重新分发 / 必要时重建问题。**

典型场景是：模板最初的 artifact 仍保存在 `CubeMaster` 本地盘，后续集群开启了 `s3Backed=true`，需要将这批历史 artifact 从本地盘迁移到 **S3 托管存储**。如果同一次运维还需要让模板重新覆盖目标节点，可以按下面的顺序执行：

```bash
cubemastercli tpl merge tpl-748094d2f2374b0a8a37e6ec
cubemastercli tpl redo --template-id tpl-748094d2f2374b0a8a37e6ec
```

> **高亮提醒**
> 在默认共盘 / 共享 PVC 部署里，即使跳过 `tpl merge`，现有 `READY` 模板通常也**仍可继续下载**；真正的问题是这些历史 artifact 仍未完成从**本地盘到 S3 托管存储**的收敛。
>
> - **存储侧**：开启 `s3Backed=true` 后，旧模板不会自动补做迁移。
> - **恢复侧**：如果本地 ext4 已经丢失，再补跑 `tpl merge` 也修不回来，因为已经没有可上传的文件；这时只能对可重建的 `from-image` 模板执行 `tpl redo`，回退到重建流程。

## 第六步 — 删除模板

```bash
cubemastercli tpl delete tpl-748094d2f2374b0a8a37e6ec

# 一次删除多个模板
cubemastercli tpl delete tpl-first tpl-second tpl-third

# 使用 --force 清除卡住的构建工作
cubemastercli tpl delete --force tpl-748094d2f2374b0a8a37e6ec
```

传入多个模板 ID 时，即使其中某个模板删除失败，CLI 也会继续尝试删除其余模板，最后汇总返回失败项。

成功后输出：

```
template deleted: tpl-748094d2f2374b0a8a37e6ec
```

`--force` 只用于清除卡住的构建任务或定义构建，使删除可以继续；它不会覆盖使用中检查：只要仍有运行中的沙箱依赖该模板，后端就会拒绝删除，包括带 `--force` 的请求。

> ⚠️ 删除成功表示模板元数据和所有可达节点上的副本已被移除。删除后无法再用该模板创建新沙箱。

如果模板的 rootfs artifact 与其他模板共享，删除该模板不会立即回收 artifact；要等最后一个引用它的模板被删除后才回收。

**不可达节点**：CubeMaster 超过 15 分钟未收到心跳的节点不会阻塞删除，它会被记为待清理，删除照常返回成功，因此该节点上可能暂时保留模板的本地数据。节点恢复后，CubeMaster 会在后台完成清理，通常在 10 分钟内。节点一直不恢复，待清理记录就一直保留。不可达不足 15 分钟的节点仍会被正常请求，失败时删除返回错误，可稍后重试。

在待清理完成之前，不要复用已删除的模板 ID。

可以在 CubeMaster 日志中查看以下关键字来跟踪待清理进度：

| 日志关键字 | 含义 |
|------------|------|
| `unreachable past grace` | 节点被跳过，已记为待清理 |
| `orphan replica cleanup still failing` | 节点已恢复，但清理仍然失败 |
| `orphan replica cleanup converged` | 该节点上的模板本地数据已删除 |
| `deferred placement cleanup converged` | 该节点上的镜像文件已删除 |

CubeMaster 设置了 `CUBE_MASTER_IMAGE_JOB_RECONCILE_DISABLED` 时，恢复节点上的模板本地数据不会被补清理，镜像文件仍会清理。


## 常见问题

| 现象 | 可能原因 | 处理方式 |
|------|----------|----------|
| `phase: PULLING` 长时间卡住 | 镜像拉取慢、集群节点无法访问镜像仓库，或构建中 TC 进程被重启 / OOM 杀掉 | 检查网络/防火墙并查看 TC 日志确认是否重启；私有仓库需添加 `--registry-username` / `--registry-password` |
| TC 重启后任务一直 `RUNNING`，或稍后以 `image pull stalled` / `build was interrupted at phase ...` 失败 | 预期行为：停滞清扫约需 30–40 分钟（`PULLING`）或 60–70 分钟（其他阶段）才会置为 `FAILED`；该文案只是通用停滞提示，不是根因结论 | 等任务变为 `FAILED` 后重试；或用 `tpl delete --force` 删除模板（JFS/cubestor 后端的活跃任务会被拒绝，只能等扫描） |
| 明文 HTTP 仓库拉取失败（`server gave HTTP response to HTTPS client`） | 镜像引用未加 `http://` 前缀 | 写成 `http://harbor.internal:5000/ns/app:tag` |
| `status: FAILED`（`BUILDING_EXT4` 阶段） | 构建错误（磁盘满、Dockerfile 问题等） | 执行 `tpl status --job-id <id> --json` 查看 `last_error` 字段 |
| `CREATING_TEMPLATE` 阶段失败或超时 | 启动脚本执行失败或就绪探针超时 | 用 `tpl status --job-id <id>` 查看失败步骤和提示，再用 `tpl logs --job-id <id> --node <node_id_or_ip>` 查看对应节点的日志 |
| `distribution: 0/N ready`（状态已 READY） | artifact 分发仍在进行（短暂正常） | 等待后重新执行 `tpl info`；若长时间未恢复检查目标节点的 Cubelet 日志 |
| 沙箱启动后就绪探针一直失败 | 容器内服务未在预期端口/路径监听，或服务尚未完全就绪时 HTTP server 已提前启动 | 确认 HTTP server 在应用完全就绪后再启动；检查 `--probe-path` 是否正确 |
