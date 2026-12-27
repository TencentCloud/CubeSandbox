---
title: AgentScope 集成指南
author: tdog54646
date: 2026-12-27
tags:
  - integration
  - agentscope
  - agent
lang: zh-CN
---

# AgentScope 集成指南

[English](../../../guide/integrations/agentscope.md)

东区卖出了多少件商品，销售额是多少？宿主机上的
[AgentScope](https://github.com/agentscope-ai/agentscope) 智能体调用 `summarize_sales`
工具，把含有三条销售记录的 CSV 和一份固定的 Python 脚本上传到新建的 CubeSandbox
微虚拟机。沙箱计算后只把该地区的汇总结果返回给智能体，模型无需读取销售明细。

## 版本与前置条件

[示例代码](https://github.com/TencentCloud/CubeSandbox/tree/master/examples/agentscope-integration)
在宿主机上使用 Python 3.11、`agentscope==2.0.13` 和 `cubesandbox==0.9.1`。
沙箱内需要 Bash、Python 3 和监听 49983 端口的 `envd`。计算脚本只依赖 Python 标准库。

`FixedCallModel` 发起一次预先指定的工具调用，随后转发工具实际返回的结果。
这个过程无需模型 API 密钥。AgentScope 负责调度工具，运行示例需要可用的 CubeSandbox 服务。

## 1. 准备 CubeSandbox

已有就绪的 Python 模板时，可直接进入第 2 步。新部署可参考
[KVM 部署指南](../bare-metal-deploy.md)或[云服务器快速开始](../quickstart.md)。
验证环境使用 Ubuntu 24.04、KVM 和 CubeSandbox v0.9.1 单机部署包，
在 `/data/cubelet` 挂载 XFS 文件系统。

在控制节点上用官方代码执行镜像创建模板。

```bash
cubemastercli tpl create-from-image \
  --image cube-sandbox-int.tencentcloudcr.com/cube-sandbox/sandbox-code:latest \
  --writable-layer-size 1G \
  --expose-port 49999 --expose-port 49983 --probe 49999
```

等待模板构建完成。如果命令返回任务 ID，使用
`cubemastercli tpl watch --job-id <job_id>` 查看进度。
模板状态变为 `READY` 后，记录输出中的 `template_id`。镜像标签仅用于构建。
其他镜像的用法见[从镜像创建模板](../tutorials/template-from-image.md)。

## 2. 运行智能体

从仓库根目录进入示例目录，安装宿主机依赖。
离线测试使用测试替身，无需连接集群或提供模型密钥。

```bash
cd examples/agentscope-integration
python3.11 -m venv .venv
source .venv/bin/activate
python -m pip install -r requirements.txt
python -m unittest -v
```

以下配置适用于客户端、CubeAPI 和 CubeProxy 在同一台机器上的场景。
替换模板 ID 后，分别查询东区和西区。

```bash
export CUBE_API_URL=http://127.0.0.1:3000
export CUBE_PROXY_NODE_IP=127.0.0.1
export CUBE_TEMPLATE_ID='<ready-template-id>'
python demo.py --region east
python demo.py --region west
```

默认模式下，每次运行都会将沙箱 ID 写到标准错误流，方便排查问题。标准输出每次返回一个 JSON 对象。

```json
{"region": "east", "units": 5, "revenue_cents": 2650}
```

```json
{"region": "west", "units": 4, "revenue_cents": 1400}
```

可以对照 `sales.csv` 核算东区的结果。两条东区记录共售出 5 件商品，
销售额为 `2 × 425 + 3 × 600 = 2650` 分，西区的记录不参与计算。

## 3. 将现有工具迁移到 Cube

保留 AgentScope 工具的函数签名，只调整计算逻辑的执行位置。
本地版本直接调用 `sales.py` 中的 `summarize`，接入 Cube 后将同一份数据和脚本
上传至沙箱，在沙箱内运行脚本。

```diff
 async def summarize_sales(region: Literal["east", "west"]) -> ToolChunk:
-    with (HERE / "sales.csv").open(encoding="utf-8", newline="") as rows:
-        output = json.dumps(summarize(rows, region))
+    output = await asyncio.to_thread(run_in_cube, region)
     return ToolChunk(content=[TextBlock(text=output)], state=ToolResultState.SUCCESS)
```

示例用工作线程运行同步的 [Cube SDK](../tutorials/sdk/python.md)。
执行命令固定，工具只接受 `east` 或 `west`，通过环境变量向脚本传递地区。
以下是 `demo.py` 中的执行步骤，后续代码还会检查退出码并校验 JSON。

```python
with Sandbox.create(timeout=120, allow_internet_access=False) as sandbox:
    for filename in ("sales.csv", "sales.py"):
        sandbox.files.write(f"/tmp/{filename}", (HERE / filename).read_bytes())
    result = sandbox.commands.run(
        "python3 /tmp/sales.py", envs={"REGION": region}, timeout=15
    )
```

`build_agent` 用 AgentScope 的
[`FunctionTool`](https://docs.agentscope.io/en/versions/2.0.13/building-blocks/tool/python-tool)
包装异步函数，再将其注册到 `Toolkit`。这项预授权只适用于执行固定命令、
处理内置数据的工具。允许访问其他文件或添加工具前，请重新评估权限。

```python
tool = FunctionTool(
    summarize_sales,
    permission=PermissionDecision(
        behavior=PermissionBehavior.ALLOW, message="Run only the bundled sales example."
    ),
)
agent = Agent(
    name="Analyst",
    system_prompt="Use summarize_sales once and return its JSON output.",
    model=model,
    toolkit=Toolkit(tools=[tool]),
    react_config=ReActConfig(max_iters=2),
)
```

## 4. 让 DeepSeek Flash 选择工具（可选）

保留第 2 步的 Cube 配置，通过密钥管理工具在宿主机上设置 `DEEPSEEK_API_KEY`。
宿主机需要能访问 [DeepSeek API](https://api-docs.deepseek.com/zh-cn/guides/tool_calls/)，
调用可能产生费用。模型会收到问题、工具描述和汇总结果，密钥不会传入沙箱。

```bash
python demo.py --region east --deepseek
```

上面的命令可运行完整示例。以下片段展示了该参数如何切换传给 `build_agent` 的模型。
工具、执行命令和沙箱网络策略保持不变。

```python
import os

from agentscope.credential import DeepSeekCredential
from agentscope.model import DeepSeekChatModel

from demo import build_agent

key = os.environ["DEEPSEEK_API_KEY"]
model = DeepSeekChatModel(
    credential=DeepSeekCredential(api_key=key),
    model="deepseek-flash",
    parameters=DeepSeekChatModel.Parameters(thinking_enable=False, max_tokens=256),
    stream=False,
)
agent = build_agent(model)
```

示例会检查 AgentScope 的工具调用记录，确认只有一次成功调用且地区与请求一致。
如果模型跳过工具或选错地区，示例会报错退出。模型回复的措辞可能不同，
请对照第 2 步的数字核验。需要固定格式的 JSON 时，使用默认模式。

## 配置与排查

### 连接问题

CubeAPI 负责创建沙箱，CubeProxy 转发文件和命令请求。
如果创建成功但上传失败，请检查模板是否暴露了 49983 端口以及代理路由是否可达。
远程部署时，将 `CUBE_API_URL` 设为实际服务地址。如已启用鉴权，
通过宿主机环境变量提供 `CUBE_API_KEY`。可使用泛域名解析，也可将
`CUBE_PROXY_NODE_IP` 设为可达的代理 IP，将 `CUBE_PROXY_PORT_HTTP`
设为代理的 HTTP 端口（默认 80）。请在可信网络内使用这条 HTTP 数据通道。

### 网络隔离

`allow_internet_access=False` 请求默认禁止访问公网。
示例直接上传两个文件，沙箱无需下载依赖或挂载宿主机目录。
运维侧例外和 DNS 规则见[网络策略](../network-policy.md)。

### 超时与回收

单条命令限时 15 秒，沙箱的[空闲超时](../lifecycle.md)另设为 120 秒。
无论成功还是异常，退出 `with` 块都会请求删除沙箱。
命令结束后可以用输出的沙箱 ID 请求 CubeAPI 的 `GET /sandboxes/{sandboxID}`。
已删除的沙箱会返回 HTTP 404。
