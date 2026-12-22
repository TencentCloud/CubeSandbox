# 入门指南

CubeSandbox 提供了诸多能力，可以充分满足您使用 Agent 沙箱的各种业务需求。

## 执行命令与操作文件

### 执行 Shell 命令

沙箱最基础的功能就是执行各种 shell 命令。

```python
with Sandbox.create() as sb:
    cmd = "python3 --version && pwd"
    result = sb.commands.run(cmd)
    print(result.stdout)
    print(result.exit_code)
```

### 上传和下载文件

除了直接执行命令，Cube 也支持直接和沙箱内部的存储系统进行交互，读写执行的结果。

```python
with Sandbox.create() as sb:
    sb.files.write("/tmp/input.txt", "Hello, World!")
    sb.commands.run(
        "tr '[:lower:]' '[:upper:]' "
        "< /tmp/input.txt > /tmp/result.txt"
    )
    result = sb.files.read("/tmp/result.txt")

print(result)  # HELLO, WORLD!
```

> 详见[文件读写、目录管理和监听示例](https://github.com/TencentCloud/CubeSandbox/blob/master/sdk/python/README.zh.md#文件系统)

### 传递环境变量

业务有时需要根据环境变量做出不同的处理。Cube 支持在不同时刻（沙箱创建，命令执行）传入环境变量。

```python
from cubesandbox import Sandbox

with Sandbox.create(envs={"MODE": "preview"}) as sb:
    cmd = "printenv MODE"
    print(sb.commands.run(cmd).stdout)  # preview

    result = sb.commands.run(
        cmd, envs={"MODE": "release"}
    )
    print(result.stdout)  # release
```

> 详见[环境变量的作用范围](./environment-variables.md)
>
> 如果是敏感 API Key 等信息，建议使用[凭证注入](#安全地使用-api-key)

## 保存和共享数据

沙箱销毁之后，所有沙箱的内部数据都会被删除。对于一些我们希望长期保存的数据，Cube 支持使用 **[Volume](./volume.md)** 将数据持久化。

### 使用 Volume 持久化结果

创建一个 Volume 挂载到沙箱内部，沙箱销毁后数据仍然保留在 Volume 中不会丢失。

```python
from cubesandbox import Volume, VolumeMount

vol = Volume.create()
# 保存 ID，下次用 Volume.connect(volume_id) 取回
print(vol.volume_id)

with Sandbox.create(volume_mounts={"/data": vol}) as sb:
    sb.files.write("/data/result.txt", "Hello, World!")

mount = VolumeMount(vol, read_only=True)
with Sandbox.create(
    volume_mounts={"/data": mount},
) as sb:
    result = sb.files.read("/data/result.txt")
    print(result)  # Hello, World!
```

> 卷独立于沙箱保留，等所有挂载它的沙箱都销毁且确认数据不再需要后，可以使用 `Volume.destroy` 删除。

### 运行时追加 Volume，直接读取 Volume

除了在沙箱启动的时候挂载，也可以在任意时刻给运行中的沙箱追加挂载 Volume

以及在沙箱销毁之后可以直接读取 Volume 中的数据。

```python
with Sandbox.create() as sb:
    sb.attach_volume(vol, "/output")
    sb.files.write("/output/status.txt", "done")

print(vol.read_file("status.txt"))  # done
```

### 接入已有存储服务

如果您的业务已经有了一套成熟完善的持久化存储方案，可以通过 **[Volume 插件](./volume-plugin.md)** 快速接入已有存储服务，目前 Cube 已提供 S3、COS、JuiceFS 和 NFS 插件。

> 其他的自研存储方案也可以通过可执行业务（Binary）或 gRPC 服务（RPC）快速接入。

#### 已有存储服务，希望 Cube 在里面创建和管理卷

例如您的业务内部已经部署了 MinIO，修改配置后可以直接将 Cube 默认的存储后端切换到业务内部的 MinIO。

```python
vol = Volume.create(driver="s3")

with Sandbox.create(volume_mounts={"/data": vol}) as sb:
    sb.files.write("/data/result.txt", "Hello")
```

#### 已有存储卷和业务数据，希望直接挂载给沙箱

例如已有一个 NFS 目录，希望直接挂载给沙箱：

```
/exports/volumes/
└── dataset-01/
    └── data/  # 业务数据
        ├── input.csv
        └── model.bin  # 模型文件
```

配置好 NFS 插件之后，可以直接注册并挂载

```python
vol = Volume.create("dataset-01", driver="nfs")

with Sandbox.create(volume_mounts={"/data": vol}) as sb:
    print(sb.commands.run("ls /data").stdout)
```

> 详见[Volume 部署与配置](./volume.md#三、如何部署-volume)和[Volume 插件开发](./volume-plugin.md)

## 定制运行环境

您可以根据业务需求安装需要的运行时依赖等等，配置对应的服务，创建自己的沙箱模板。

### 创建自己的模板

Cube 支持从一个 OCI 镜像创建模板，可以把业务相关的依赖和运行时保存为 Docker 镜像，Cube 可以从模板创建沙箱以快速启动服务。

```bash
cubemastercli tpl create-from-image \
  --image "<your-image-url>" \
  --writable-layer-size 1G \
  --expose-port 49983 --expose-port 49999 \
  --expose-port 8080 --probe 49999
```

> 详见[从 OCI 镜像制作模板](./tutorials/template-from-image.md)和[为自己的镜像添加 envd](./tutorials/bring-your-own-image.md)

### 预热应用服务

如果您的业务比较复杂，每次创建沙箱后都需要加载依赖、加载模型、初始化工作区等等，耗时较长。

Cube 支持在制作模板时，提前完成这些初始化工作，通过探针等待所有业务都已就绪，再将已经初始化完成的进程及其内存状态保存为模板。后续启动的沙箱即可跳过这些耗时的初始化步骤，直接进入业务流程。

```bash{5}
cubemastercli tpl create-from-image \
  --image registry.example.com/my-service:latest \
  --writable-layer-size 1G \
  --expose-port 49983 --expose-port 8080 \
  --probe 8080 --probe-path /readyz
```

> 详见[预热服务的完整示例](./tutorials/prewarm-template-service.md)

### 动态调整 CPU、内存和磁盘

对于业务来说，不同用户提交的任务可能需要不同的资源规格

| 任务 | CPU | 内存 | 磁盘 |
|---|---:|---:|---:|
| 执行简单 Python 脚本 | 1 核 | 1 GB | 5 GB |
| 编译大型代码仓库 | 4 核 | 8 GB | 20 GB |
| 处理大规模数据 | 8 核 | 16 GB | 100 GB |

这些任务使用的**软件环境完全相同，区别仅在于资源需求**。

如果资源规格只能在制作模板时确定，就需要为不同的规格分别制作模板，或者统一使用大规格模板，造成资源浪费。

Cube 支持在创建沙箱时，基于同一个模板按需扩容。可以指定 CPU、内存和磁盘的规格，Cube 会自动分配对应的资源。

```python
with Sandbox.create(
    cpu_count=4000,
    memory_mb=4096,
    rootfs_size="20Gi",
) as sb:
    print(sb.commands.run("df -h /").stdout)
```

> 详见[模板扩容](./dynamic-cpu-memory-resize.md)


## 与外界交互

沙箱一个非常重要的能力就是与外界交互，Cube 支持多种方式与外界交互。

### 对外提供 Web 服务

如果您的业务最终生成了一个 HTML 页面或图表，或者是对外提供了 HTTP 服务，想让用户直接在浏览器里预览。

Cube 支持通过模板暴露端口的方式，将沙箱内的服务对外暴露。

```python
# 创建模板时暴露对应的端口 --expose-port 8080
with Sandbox.create() as sb:
    sb.commands.run("mkdir -p /tmp/preview")
    sb.files.write(
        "/tmp/preview/index.html",
        "<h1>Hello, World!</h1>",
    )
    sb.run_code("""
from subprocess import DEVNULL, Popen
server = Popen(
    ["python3", "-m", "http.server", "8080",
     "--directory", "/tmp/preview"],
    stdin=DEVNULL, stdout=DEVNULL, stderr=DEVNULL,
)
""")

    # 打印域名和 IP 访问地址，方便用户访问
    proxy = "http://<CubeProxy 服务器 IP>"
    print(f"域名访问：http://{sb.get_host(8080)}/")
    print(f"IP 访问：{proxy}/sandbox/{sb.sandbox_id}/8080/")
    input("预览结束后按回车关闭沙箱。")
```

> 详见[声明服务端口](./sandbox-to-sandbox.md#模板构建-声明服务端口)、[通过路径访问服务](./https-and-domain.md#路径式快速访问-免-dns-免证书)和[为私有内容启用访问令牌](./restrict-public-access.md)

### 控制沙箱的网络访问

业务如果需要从指定网站下载数据时，为了安全起见，可以关闭默认公网访问，再用白名单放行目标域名。

```python
with Sandbox.create(
    allow_internet_access=False,
    network={"allow_out": ["example.com"]},
) as sb:
    result = sb.commands.run("curl -fsS https://example.com/")
    print(result.stdout)
```

> 详见[域名、IP、端口和协议白名单](./network-policy.md#allow-out)

### 在任务运行中收紧权限

假设你要让 AI Agent 执行一段用户提交的 Python 代码。

- 准备阶段：需要联网，使用 pip install 安装依赖。
- 执行阶段：依赖已经准备好了，**希望关闭公网访问，降低用户代码向外部发送数据的风险**

可以使用 `update_network` 方法在沙箱运行中动态调整网络权限。

```python{6-8}
with Sandbox.create() as sb:
    # 第一阶段：允许联网，安装依赖
    sb.commands.run("pip install pandas")

    # 第二阶段：关闭默认公网访问
    sb.update_network({
        "allow_internet_access": False
    })

    # 第三阶段：执行用户代码
    sb.run_code("import pandas as pd")
```

> Cube 支持非常复杂的网络策略，请参考[网络策略](./network-policy.md)

### 安全地使用 API Key

假设你正在开发一个 AI Agent 平台，需要让 Agent 在沙箱内部调用大模型 API。

最简单的方式是通过环境变量传入 API Key。

```python
with Sandbox.create(envs={"API_KEY": "sk-xxxxxxxx"}) as sb:
    ...
```

但是，如果沙箱运行的是用户提交的代码，或者 AI 自己生成的代码，它完全可以执行 `print(os.environ["API_KEY"])` 打印出密钥，这样密钥就泄露了。

对于敏感信息，Cube 建议使用[凭证注入](./security-proxy.md)的方式，**在请求离开沙箱之后，自动帮它添加 API Key**。

```python{16-21}
import os
from cubesandbox import Action, Inject, Match, Rule

host = "api.example.com"
key = os.environ["SERVICE_API_KEY"]
auth = Inject("Authorization", f"Bearer {key}")
rule = Rule(
    name="read_status",
    match=Match(
        host=host, sni=host, scheme="https", port=443,
        method=["GET"], path="/status",
    ),
    action=Action(allow=True, inject=[auth]),
)

with Sandbox.create(
    allow_internet_access=False,
    network={"rules": [rule]},
) as sb:
    cmd = f"curl -fsS https://{host}/status"
    print(sb.commands.run(cmd).stdout)
```

沙箱里的命令无需携带密钥，代理只对匹配这条规则的请求添加 `Authorization` 头。

> 详见[凭证注入和安全限制](./security-proxy.md#凭证注入)和[配置 CA 信任](./security-proxy.md#应用运行时的-ca-信任)

### 让两个沙箱互相通信

沙箱之间可能会需要互相通信，分工协作：

- 沙箱 A 运行 Web 服务，沙箱 B 运行自动化测试。
- 沙箱 A 提供模型推理服务，沙箱 B 运行 Agent 调用模型。
- 沙箱 A 运行后端服务，沙箱 B 运行前端应用。

除了通过共享存储来传递信息的方式，Cube 原生支持沙箱之间互相通信。

> 详见[沙箱间的 HTTP 调用和 TCP 直连](./sandbox-to-sandbox.md)

## 管理沙箱生命周期

### 快照与回滚、暂停与恢复

修改代码或安装依赖前，可以创建**快照**，保存沙箱当前的内存和文件系统状态。

后续沙箱继续运行，如果改动或者沙箱的状态不符合预期，可以通过**回滚**让沙箱回到创建快照时的状态。

等待用户确认时，可以**暂停**沙箱，释放 CPU 和内存。用户确认后，再**恢复**沙箱，从暂停时的进度继续执行。

```python
# 创建快照，保存当前状态
snap = sb.create_snapshot()

# 回滚到指定快照，沙箱 ID 不变
sb.rollback(snap.snapshot_id)

# 暂停沙箱，释放计算资源
sb.pause()

# 用原沙箱 ID 恢复并重新连接
sb = Sandbox.connect(sb.sandbox_id)
```

> 详见[快照、回滚与克隆](./snapshot-rollback-clone.md)和[手动暂停与恢复](./lifecycle.md#_2-手动暂停与恢复)

### 超时时间与自动恢复

默认情况下，Cube 创建的沙箱会一直运行，直到用户主动销毁。

但是对于 AI Agent 的多轮交互场景，业务方无法预测用户的请求什么时候会到来，而一直运行的沙箱又会占用CPU和内存资源。

Cube 支持给沙箱设置一个超时时间，超时后自动暂停沙箱释放资源。当用户的请求到达时自动恢复沙箱，实现无感的资源释放和恢复。

```python
sandbox = Sandbox.create(
    timeout=300,                 # 空闲 5 分钟后触发 on_timeout
    lifecycle={
        "on_timeout": "pause",   # 超时后暂停（默认为 "kill" 销毁）
        "auto_resume": True,     # 暂停后收到新请求时透明恢复
    },
)
```

> 详见[超时取值与活跃判定](./lifecycle.md#_4-超时管理、自动暂停与自动恢复)

### 沙箱异常自动重启

沙箱可能因为某些原因异常退出（比如OOM），沙箱内部的服务也可能因为某些异常原因突然崩溃。

Cube 支持配置沙箱异常自动重启策略以保证业务的稳定性。

- **沙箱异常退出**。如果沙箱崩溃、主进程以非零退出码结束，或内存不足（OOM）导致沙箱退出，Cube 会尝试重启沙箱。
- **业务服务异常**。如果只有沙箱内的 Web 服务崩溃或无响应，主进程仍在运行，单靠重启策略无法发现。可以用探针定期检查业务服务，连续失败达到阈值后触发沙箱重启。

```python
with Sandbox.create(
    restartPolicy="OnFailure",
    restartBackoff={"maxRestarts": 3},
    livenessProbe={
        "httpGet": {"port": 8080, "path": "/health"},
        "periodSecond": 10,
        "failureThreshold": 3,
    },
) as sb:
    ...
```

> 详见[重启策略、退避和存活探针](./lifecycle.md#四、进程退出后的自动重启)

## 更多能力

- [PTY 交互终端](./e2b-compatibility.md)支持实时输入、调整终端窗口大小和断线重连。
- 通过 [MCP Gateway](./mcp-gateway.md) 让 Agent 调用沙箱中的工具。
- 通过[生命周期 Webhook](./webhooks.md) 接收沙箱、模板、快照和卷的状态变更通知。
- 使用 [postStart 和 preStop](./tutorials/template-from-image.md#配置容器生命周期钩子) 在沙箱启动时初始化工作区，在销毁前保存进度。
- 使用[模板别名](./template-aliases.md)切换模板版本，应用无需修改引用的名称。
- 通过[沙箱 QoS](./qos.md) 限制单个沙箱的网络带宽、包速率和磁盘 I/O。
- 使用 [WebUI 控制台](./webui.md)或[命令行工具](./cli-tools.md)批量查看、暂停、恢复或销毁沙箱。
- 结合[沙箱日志](./sandbox-logs.md)和[链路追踪](./tracing.md)排查进程退出、请求失败和启动缓慢等问题。
- 通过[资源指标](./resource-metrics.md)和[网络指标](./network-metrics.md)查看 CPU、内存和网络用量，按[监控部署指南](./observability.md)配置告警。
- 在 [LangChain](./integrations/langchain.md)、[LangGraph](./integrations/langgraph.md)、[OpenAI Agents SDK](./integrations/openai-agents-sdk.md) 或 [Google ADK](./integrations/google-adk.md) 中接入 Cube 沙箱。
