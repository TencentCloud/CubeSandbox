# 将运行中的沙箱提交为模板

本文介绍如何将运行中沙箱的当前文件系统和内存状态制作成一个新模板。对于一些不适合写 Dockerfile 以及已经有一个符合运行环境的沙箱的情况，可以直接将其制作为模板以供后续使用。

建议在开始前先阅读[模板概览](../templates.md)，了解 OCI 镜像、模板快照、端口、探针和 `envd` 等相关概念。

## 操作沙箱

创建沙箱后可以使用 cubecli 进入该沙箱（和 docker 命令类似），后续可以在沙箱内部安装依赖，执行命令等等

```bash
cubecli exec -it <sandbox-id> bash
```

## 提交沙箱

```bash
cubemastercli tpl commit --sandbox-id <sandbox-id>
```

提交成功后，CubeMaster 会生成一个新的 `tpl-...` 模板 ID，并在源沙箱所在的节点上注册初始副本。

## 存储后端行为与跨节点使用

提交后的模板在多节点集群中的可用性以及 `tpl redo` 行为取决于源沙箱所使用的存储后端：

- **共享存储后端（`cubestor`、`jfs`）**：提交后的模板可直接通过共享存储供所有兼容节点使用，无需复制快照数据；即使源节点后续被移除，仍可在其他兼容节点上继续使用。调度会自动限制在兼容节点内（兼容规则见[机型配置](../node-operations.md#机型配置)），且支持通过 `tpl redo` 为对端节点做准备，无需重建快照。
- **本地存储后端（`xfs`）**：提交后的模板保持单节点 `READY` 并固定在源节点，不做跨节点快照分发，且会拒绝跨节点 `tpl redo`。

> **升级说明**：在引入跨节点提交元数据（`origin_sandbox_id` 与冻结的宿主机特征信息）之前创建的旧版 committed template 不支持跨节点 `tpl redo`；如需跨节点复用，请重新提交沙箱。

## 指定模板后续创建沙箱时使用的配置（高级）

执行 `tpl commit` 时，CubeMaster 不仅会保存沙箱当前的文件系统和内存状态，还会为模板保存一份 `CreateCubeSandboxReq`。以后使用这个模板创建沙箱时，这份请求负责恢复容器、启动命令、端口和网络等配置。

默认情况下，不需要提供额外文件。CubeMaster 会自动恢复源沙箱原来的创建请求：

```bash
cubemastercli tpl commit --sandbox-id <sandbox-id>
```

只有在希望新模板使用一套不同的创建配置时，才需要通过 `--file <path>` 提供 JSON 格式的完整 `CreateCubeSandboxReq`：

```bash
cubemastercli tpl commit \
  --sandbox-id <sandbox-id> \
  --file template-request.json
```

这里的 `--file` **不是**把某个文件复制进模板，也不是只修改 JSON 中出现的几个字段。对普通配置来说，文件中的请求会**替换**源沙箱请求。例如，文件中没有包含原请求的容器、启动命令、环境变量或暴露端口时，这些配置不会被自动保留，生成的模板可能无法按预期启动。

`--file` 不能直接使用 `tpl info --include-request` 或 `tpl render` 的输出。这些公开响应会隐藏凭据。使用 `--file` 时，普通配置仍以文件为准，但 CubeMaster 会读取源沙箱请求，并把下面这些值与该沙箱保持一致：

- 从源沙箱复制模板托管的 QoS 注解。如果该记录不可读，commit 会失败。
- 从源沙箱复制 CPU 和内存热插拔上限，使其与已捕获的虚拟机保持一致。
- 如果某个容器仍指向同一个 rootfs 制品 ID，就从源沙箱恢复被省略的下载 URL 和 token。如果制品 ID 还在、下载 URL 仍然缺失，commit 会失败。
- 如果某个容器仍使用同一个镜像，且镜像 token 为空，就恢复源沙箱的镜像 token。
- 如果 `allow` 规则中的任何 L7 inject secret 为空，commit 会失败。请把 secret 写回文件，或省略 `--file` 以保留源沙箱请求。

除非你已经自行补回每一个 inject secret，否则不要把公开的 `create_request` 直接当作 `--file`。

不要在文件中设置内部注解 `cube.master.net`、`cube.master.blk.qos` 或 `cube.master.rootfs.artifact.{url,token,direct_url}`；它们由 CubeMaster 托管，调用方传入会被拒绝。请通过模板的 `qos` 字段配置 QoS。

一个仅用于说明字段结构的 `template-request.json` 示例：

```json
{
  "instance_type": "cubebox",
  "network_type": "tap",
  "cube_network_config": {
    "allowInternetAccess": true,
    "allowOut": ["10.0.0.0/8"],
    "denyOut": []
  }
}
```

> 上述 JSON 只是简化示例，不一定足以替代你的源沙箱创建请求。使用 `--file` 前，应确认文件包含新模板运行所需的全部配置。如果只是希望把当前沙箱中的文件和运行状态保存为模板，请不要传入 `--file`。

使用 `--file` 时，还可以通过以下命令行参数修改文件请求中的 `cube_network_config`：

| 参数 | 作用 |
| --- | --- |
| `--allow-internet-access=false` | 显式设置请求中的联网开关。 |
| `--allow-out-cidr <cidr>` | 追加允许访问的出站 CIDR；该参数可重复传入。 |
| `--deny-out-cidr <cidr>` | 追加禁止访问的出站 CIDR；该参数可重复传入。 |

这些网络参数只修改 `--file` 所提供的请求，因此必须与 `--file` 一同使用。例如：

```bash
cubemastercli tpl commit \
  --sandbox-id <sandbox-id> \
  --file template-request.json \
  --allow-internet-access=false
```
