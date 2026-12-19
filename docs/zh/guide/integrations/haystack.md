---
title: Haystack 集成指南
author: lybisme123
date: 2026-12-19
tags:
  - integration
  - haystack
  - agent
lang: zh-CN
---

# Haystack 集成指南

为 [Haystack](https://github.com/deepset-ai/haystack) Agent 提供一个在
[CubeSandbox](https://github.com/TencentCloud/CubeSandbox) MicroVM 中运行的 Python
代码执行工具，而不是在宿主机上直接执行。由于 Cube 暴露了**与 E2B 兼容的 API**，
工具保持熟悉的 `Sandbox.create` / `files.write` / `commands.run` 形态，同时为
Agent 生成的每一行代码获得 KVM 级隔离。本文附带可运行的
[`examples/haystack-integration`](https://github.com/TencentCloud/CubeSandbox/tree/master/examples/haystack-integration)
示例工程。

```text
用户问题
  |
  v
[InMemoryBM25Retriever] -- 检索到的政策/用量文档
  |
  v
[ChatPromptBuilder] -- 带来源名的 grounding 消息
  |
  v
[Haystack Agent] <--> [Tool: run_python] <--> [CubeSandbox MicroVM]
  |
  v
可核验答案（数字来自沙箱代码输出，并引用来源）
```

## 集成对象与版本

| 组件 | 版本 |
|---|---|
| Haystack（`haystack-ai`） | `>=2.16,<4`（已用 3.6.0 验证） |
| cubesandbox SDK | `>=0.6.0` |
| Python | 3.10+ |
| CubeSandbox 平台 | `>= 0.3.0`（核心流程） |

示例使用 Haystack 的 `Agent` 组件（`haystack.components.agents.Agent`）、
`haystack.tools.Tool` 以及 OpenAI 兼容的 `OpenAIChatGenerator`。在 Agent 循环之外
调用同一工具的 Haystack Pipeline 可原样复用该工具工厂。

## 前置条件

- CubeSandbox 已部署，CubeAPI 可通过 `http://<node>:3000` 访问。
- 一个镜像中包含 Python 3（以及 Agent 需要的数据栈，如 pandas）的 Cube 模板，
  并记下其 `template_id`。
- 运行 Haystack 的宿主机 Python 3.10+。
- 能访问 Cube 集群节点。`cubesandbox` SDK 通过 `CUBE_API_URL` 访问 CubeAPI，
  通过 `CUBE_PROXY_NODE_IP` 访问数据面（使 `*.cube.app` 无需 DNS 即可解析）；
  若代理不监听 80 端口，设置 `CUBE_PROXY_PORT_HTTP`。
- 一个 OpenAI 兼容的 LLM 端点（示例使用 TokenHub；任何 OpenAI 兼容端点均可通过
  `OPENAI_BASE_URL` / `OPENAI_API_KEY` 接入）。

## 为什么把 Haystack 工具代码放进沙箱

Haystack Agent 常暴露代码执行能力做数据分析、文档转换或 RAG 后处理。在宿主机上
运行这些代码，会把 Agent 的影响半径与应用服务器混在一起。放进 CubeSandbox 后：

| 关注点 | CubeSandbox 提供的能力 |
|---|---|
| **隔离** | 每会话一个 KVM MicroVM，独立 guest 内核 |
| **可复现** | 每会话从同一模板快照启动 |
| **快速启动** | 冷启动低于 60ms，按请求创建沙箱成本低 |
| **长任务** | `sandbox.pause()` 快照 VM 与根文件系统，稍后恢复 |
| **密钥卫生** | CubeEgress 可在网络层注入 LLM 鉴权头 |
| **出口审计** | 每个出站请求都记录到 egress 审计日志 |

## 集成步骤

### 1. 安装依赖并配置环境变量

```bash
cd examples/haystack-integration
cp .env.example .env
# 填入 CUBE_API_URL、CUBE_TEMPLATE_ID、CUBE_PROXY_NODE_IP 与 LLM Key
pip install -r requirements.txt
```

| 变量 | 流向 | 说明 |
|---|---|---|
| `CUBE_API_URL` | `cubesandbox` SDK | CubeAPI 地址（`http://<node>:3000`） |
| `CUBE_API_KEY` | `cubesandbox` SDK | （可选）仅用于开启鉴权的 CubeAPI 后端 |
| `CUBE_TEMPLATE_ID` | `Sandbox.create(template=...)` | 装有 Python 3 的模板 |
| `CUBE_PROXY_NODE_IP` | `cubesandbox` SDK | CubeProxy 节点 IP，使 `*.cube.app` 无需 DNS 解析 |
| `CUBE_PROXY_PORT_HTTP` | `cubesandbox` SDK | 代理 HTTP 端口（默认 `80`） |
| `OPENAI_API_KEY` / `TOKENHUB_API_KEY` | `OpenAIChatGenerator` | OpenAI 兼容 Key |
| `OPENAI_BASE_URL` | `OpenAIChatGenerator` | 如 `https://tokenhub.tencentmaas.com/v1` |
| `CHAT_MODEL` | `OpenAIChatGenerator` | 如 `deepseek-v3` |

### 2. 把 Cube 包装成 Haystack 工具

唯一与 Cube 相关的代码是一个小工厂：把已创建的沙箱绑定到 Haystack `Tool`。
每次调用把代码片段写到唯一的 `/workspace/_agent_<n>.py` 再执行，并发工具调用
不会互相覆盖：

```python
# cube_code_tool.py（节选）
import itertools
from haystack.tools import Tool

def make_run_python(sandbox):
    counter = itertools.count()
    def run_python(code: str) -> str:
        script = f"/workspace/_agent_{next(counter)}.py"
        sandbox.files.write(script, code)
        result = sandbox.commands.run(
            f"python3 {script}", timeout=120, cwd="/workspace")
        out = result.stdout or ""
        if result.stderr:
            out += "\n--- stderr ---\n" + result.stderr
        if result.exit_code != 0:
            out += f"\n[non-zero exit code: {result.exit_code}]"
        return out
    return run_python

def make_cube_python_tool(sandbox) -> Tool:
    return Tool(
        name="run_python",
        description="Execute Python inside an isolated CubeSandbox MicroVM "
                    "and return stdout. Print every result you need.",
        parameters={
            "type": "object",
            "properties": {"code": {"type": "string"}},
            "required": ["code"],
        },
        function=make_run_python(sandbox),
    )
```

在接 Haystack 之前，先用五行连通性自检确认 SDK 路由到你的 Cube
部署（而不是托管云）：

```python
import os
from cubesandbox import Sandbox

with Sandbox.create(template=os.environ["CUBE_TEMPLATE_ID"], timeout=60) as sb:
    result = sb.commands.run("python3 -c 'print(sum(range(1, 101)))'",
                             timeout=30, cwd="/workspace")
    print(sb.sandbox_id, result.stdout)  # 预期 5050
```

### 3. 运行 Agent

整个 Agent 运行只创建一个沙箱；上下文管理器在退出时将其销毁，即使 Agent 抛错
也不会泄漏 MicroVM：

```python
import os
from cubesandbox import Sandbox
from haystack.components.agents import Agent
from haystack.components.generators.chat import OpenAIChatGenerator
from haystack.dataclasses import ChatMessage
from haystack.utils import Secret

from cube_code_tool import make_cube_python_tool

generator = OpenAIChatGenerator(
    api_key=Secret.from_token(os.environ["OPENAI_API_KEY"]),
    model=os.getenv("CHAT_MODEL") or "deepseek-v3",
    api_base_url=os.getenv("OPENAI_BASE_URL")
    or "https://tokenhub.tencentmaas.com/v1",
    generation_kwargs={"temperature": 0},
)

with Sandbox.create(template=os.environ["CUBE_TEMPLATE_ID"], timeout=600) as sandbox:
    agent = Agent(
        chat_generator=generator,
        tools=[make_cube_python_tool(sandbox)],
        system_prompt=(
            "You are a data analyst. Execute Python only through the "
            "run_python tool (CubeSandbox MicroVM, /workspace). Report only "
            "numbers actually printed by the executed code."
        ),
        max_agent_steps=10,
    )
    result = agent.run(messages=[ChatMessage.from_user(
        "Use run_python to compute monthly total revenue (units * price) "
        "for: 2026-01,A,10,99.0 / 2026-01,B,5,356.0 / 2026-02,A,12,99.0 / "
        "2026-02,B,7,311.5 / 2026-03,A,9,99.0 / 2026-03,B,8,372.75. "
        "Report month -> revenue.")])

for msg in reversed(result["messages"]):
    if msg.text:
        print(msg.text)
        break
```

```bash
python haystack_agent_demo.py
# 自定义问题：
python haystack_agent_demo.py "Compute the first 20 Fibonacci numbers."
```

### 预期输出

Agent 在 MicroVM 内调用 `run_python`，最终回答报告执行代码打印的逐月收入
（2026-01 -> 2770.0，2026-02 -> 3368.5，2026-03 -> 3873.0）。

附带离线接线检查（无需 Cube 集群、无需 LLM Key）：

```bash
python smoke_test.py
# HAYSTACK_CUBE_SMOKE_OK
```

它用与 SDK 相同 `files.write` / `commands.run` 形态的假沙箱验证工具构造与
输出格式；不能替代在真实集群上运行 demo。

### RAG + 可核验代码执行示例

纯 RAG 回答很容易把边际阶梯定价或可用率阈值算错。
[`rag_code_demo.py`](https://github.com/TencentCloud/CubeSandbox/tree/master/examples/haystack-integration)
展示完整闭环：`InMemoryBM25Retriever` 检索 GPU 阶梯定价、SLA 赔
偿与租户用量三份文档，`ChatPromptBuilder` 把带来源名的文档注入
Prompt，`Agent` 的全部算术必须通过 CubeSandbox 的 `run_python`
工具完成。内置文档的核验基准：阶梯小计 3845.00，8% 年签折扣后
3537.40，可用率 99.8495% 触发 10% SLA 赔偿，最终应付 3183.66。
离线 smoke test 会核对检索、Prompt grounding 与这组算术，无需集群
与 LLM Key。

中文检索提示：`InMemoryBM25Retriever` 默认按空白分词，示例文档保留
了空格分隔的关键词；中文生产语料建议换向量检索（如
`SentenceTransformersDocumentEmbedder` + `InMemoryEmbeddingRetriever`，
或 Milvus/Qdrant 文档库），沙箱工具接线不变。

## 关键代码片段

### 把基于 E2B 的 Haystack 工具迁移到 Cube

若你的 Haystack 工具已在驱动 E2B 沙箱，代码几乎不变——把 import 换成
`cubesandbox` SDK 并指向 CubeAPI：

```diff
- from e2b_code_interpreter import Sandbox
- # E2B cloud (managed)
- export E2B_API_KEY="e2b_xxx"
+ from cubesandbox import Sandbox
+ # Cube Sandbox (self-hosted, MicroVM isolation)
+ export CUBE_API_URL="http://<your-cube-host>:3000"
+ export CUBE_TEMPLATE_ID="<your-cube-template-id>"
+ export CUBE_PROXY_NODE_IP="<your-cube-host>"
```

`Sandbox` API（`Sandbox.create`、`commands.run`、`files.write`、`kill`）形态
不变，Haystack `Tool` 包装无需改动。

### 本地基线（被替换的部分）

```python
# 之前：模型生成的代码在应用宿主机上运行
def run_python(code: str) -> str:
    exec(code, {})  # 毫无隔离
    return "done"
```

把本地 `exec` 换成上面的 Cube 工具，即可在不改 Agent 定义的情况下获得隔离。

## 注意事项

- **每次 Agent 运行一个沙箱。** 只创建一次 MicroVM 并在工具调用间复用；
  生命周期成本只付一次，运行内 `/workspace` 文件在调用间保留。
- **状态不跨调用保留。** 每次 `commands.run` 都是新的 `python3` 进程；
  变量/import 不保留。片段需自包含，或通过 `/workspace` 文件传递状态。
- **模板须包含所需栈。** 把 pandas/numpy 等预装进镜像；默认拒绝出口策略下，
  运行时 `pip install` 会失败。
- **超时。** 同时设置沙箱 `timeout`（平台回收）与单命令 `timeout`；长 Agent
  循环可能耗尽任一。同时给 Haystack 的 `max_agent_steps` 设上限。
- **清理。** `with Sandbox.create(...) as sandbox:` 在退出时调用
  `sandbox.kill()`。销毁是尽力而为；如需检测失败，显式调用 `kill()`。

### 安全护栏

- **限制 Agent 循环**：设置 `max_agent_steps`（示例分别为 10 与 6），
  避免模型跑偏时无限消耗沙箱时间。
- **自纠错而非崩溃**：`raise_on_tool_invocation_failure=False` 把工具
  错误回喂模型，而不是让整条 Pipeline 失败。
- **双层超时**：沙箱 `timeout`（平台回收）与工具内单次命令
  `timeout` 都要设，只设一层都可能卡死。
- **不泄漏 MicroVM**：始终用 `with` 创建沙箱（或在 `finally` 里
  `kill()`），Agent 抛异常时也一样。
- **数据走文件不走 Prompt**：把检索到的 CSV/JSON 用
  `sandbox.files.write("/workspace/data.csv", ...)` 写入沙箱让代码
  读取，而不是把原始行塞进 Prompt。

## 进阶用法

### 网络隔离与密钥注入

共享集群上建议默认拒绝出口并在网络层注入密钥，使 LLM 密钥永不进入 VM：

```python
import os
from cubesandbox import Sandbox, Rule, Match, Action, Inject

rules = [
    Rule(
        name="allow_llm",
        match=Match(scheme="https", sni="api.openai.com", host="api.openai.com"),
        action=Action(allow=True, audit="metadata", inject=[
            Inject(header="Authorization",
                   secret=os.environ["OPENAI_API_KEY"],
                   format="Bearer ${SECRET}"),
        ]),
    ),
]
with Sandbox.create(
    template=os.environ["CUBE_TEMPLATE_ID"],
    timeout=600,
    allow_internet_access=False,           # 默认拒绝；规则内主机放行
    network={"rules": rules},
) as sandbox:
    run_agent(sandbox)
```

### 文件挂载与暂停/恢复

- **卷挂载**用 `volume_mounts={mount_path: volume_id}` 与 `Volume` API（见
  [`examples/volume`](https://github.com/TencentCloud/CubeSandbox/tree/master/examples/volume)），
  适合把 Haystack 文档库或数据集目录共享给沙箱，无需经 `files.write` 中转。
- **暂停/恢复**适合长时 RAG 索引任务：`sandbox.pause()` 后用
  `Sandbox.connect(sandbox.sandbox_id)` 恢复，`/workspace` 保持完整。

## 故障排查

| 现象 | 可能原因 | 修复 |
|---|---|---|
| `command not found: python3` | 模板缺 Python | 用 `python3` 重建镜像 |
| 工具输出 `ModuleNotFoundError` | 栈不在镜像中 | 把包加入模板镜像 |
| `403 Forbidden - CubeEgress` | 默认拒绝且无放行规则 | 放行 LLM 主机（及其他所需主机） |
| CubeAPI `Connection refused` | `CUBE_API_URL` 错误 | 设置 `http://<node>:3000` |
| Agent 从不调用工具 | 模型不支持工具调用 | 使用支持 function/tool calling 的聊天模型 |
| 工具返回空字符串 | 片段没有打印 | 让 Agent `print()` 结果 |
| 请求仍打到托管 E2B 云 | 用官方 E2B SDK 但未设 `E2B_API_URL` | 启动 Python 前导出 `E2B_API_URL=http://<cube-host>:3000`（仅 E2B SDK 路径；`cubesandbox` SDK 用 `CUBE_API_URL`） |
| `Sandbox.create` 返回 `404` | 模板 ID 错误/不存在 | 对照部署的模板列表核对 `CUBE_TEMPLATE_ID` |
| `502` / 数据面超时 | 代理不可达或模板缺代码执行环境 | 检查 `CUBE_PROXY_NODE_IP`/`CUBE_PROXY_PORT_HTTP`；使用含 Python 3 的模板 |
| LLM 调用报 `CERTIFICATE_VERIFY_FAILED` | `SSL_CERT_FILE` 只指向自签名 Cube CA | 它是进程级全局变量：使用同时保留模型厂商信任链的 CA 包，或在应用层按 `CUBE_SSL_CERT_FILE` 方式隔离处理（见 Google ADK 指南） |
| 宿主机上沙箱泄漏 | 创建沙箱后未清理 | 用 `with Sandbox.create(...)` 包裹或在 `finally` 里 `kill()` |

## 参考

- 可运行示例：[`examples/haystack-integration`](https://github.com/TencentCloud/CubeSandbox/tree/master/examples/haystack-integration)
- 自定义模板镜像：[`docs/zh/guide/tutorials/bring-your-own-image.md`](../../tutorials/bring-your-own-image.md)
- 从镜像创建模板：[`docs/zh/guide/tutorials/template-from-image.md`](../../tutorials/template-from-image.md)
- 凭据保管与出口控制：[`docs/zh/guide/security-proxy.md`](../../security-proxy.md)
- Haystack：<https://github.com/deepset-ai/haystack>
- E2B SDK：<https://github.com/e2b-dev/e2b>
