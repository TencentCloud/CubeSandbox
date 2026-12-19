---
title: Semantic Kernel 集成指南
author: lybisme123
date: 2026-12-19
tags:
  - integration
  - semantic-kernel
  - agent
lang: zh-CN
---

# Semantic Kernel 集成指南

为 [Semantic Kernel](https://github.com/microsoft/semantic-kernel)（Python）
应用提供一个在 [CubeSandbox](https://github.com/TencentCloud/CubeSandbox)
MicroVM 中运行的 Python 代码执行函数，而不是在宿主机上直接执行。由于
Cube 暴露了**与 E2B 兼容的 API**，插件保持熟悉的 `Sandbox.create` /
`files.write` / `commands.run` 形态，同时为模型生成的每一行代码获得
KVM 级隔离。本文附带可运行的
[`examples/semantic-kernel-integration`](https://github.com/TencentCloud/CubeSandbox/tree/master/examples/semantic-kernel-integration)
示例工程。

```text
用户问题
  |
  v
[ChatHistory] -- 系统 + 用户消息
  |
  v
[Semantic Kernel] <--> [插件: CubeSandbox.run_python] <--> [CubeSandbox MicroVM]
  |
  v
可核验答案（数字来自沙箱代码输出）
```

## 集成对象与版本

| 组件 | 版本 |
|---|---|
| Semantic Kernel（`semantic-kernel`） | `>=1.20,<2`（已用 1.48.0 验证） |
| cubesandbox SDK | `>=0.6.0` |
| Python | 3.10+ |
| CubeSandbox 平台 | `>= 0.3.0`（核心流程） |

示例注册一个带 `@kernel_function` 的原生插件类
（`semantic_kernel.functions.kernel_function`）、OpenAI 兼容的
`OpenAIChatCompletion` 服务，并用 `FunctionChoiceBehavior.Auto()` 让模型
自动调用 `run_python`。同一插件可原样用于构建在 `Kernel` 之上的
Semantic Kernel Agent 框架。

## 前置条件

- CubeSandbox 已部署，CubeAPI 可通过 `http://<node>:3000` 访问。
- 一个镜像中包含 Python 3（以及 Agent 需要的数据栈，如 pandas）的 Cube
  模板，并记下其 `template_id`。
- 运行 Semantic Kernel 的宿主机 Python 3.10+。
- 能访问 Cube 集群节点。`cubesandbox` SDK 通过 `CUBE_API_URL` 访问
  CubeAPI，通过 `CUBE_PROXY_NODE_IP` 访问数据面（使 `*.cube.app` 无需
  DNS 即可解析）；若代理不监听 80 端口，设置 `CUBE_PROXY_PORT_HTTP`。
- 一个 OpenAI 兼容的 LLM 端点（示例使用 TokenHub；任何 OpenAI 兼容端点
  均可通过 `OPENAI_BASE_URL` / `OPENAI_API_KEY` 使用）。

## 为什么把 Semantic Kernel 函数代码放进沙箱

Semantic Kernel 插件经常暴露代码执行能力，用于数据分析、文档转换或
计算。在宿主机上运行会把模型的影响面与应用服务器混在一起。放进
CubeSandbox 后可获得：

| 关注点 | CubeSandbox 提供的能力 |
|---|---|
| **隔离** | 每会话一个 KVM MicroVM，独立 guest 内核 |
| **可复现** | 每会话从同一模板快照启动 |
| **快速启动** | 冷启动低于 60ms，按请求建沙箱成本低 |
| **长任务** | `sandbox.pause()` 快照 VM + 根文件系统，稍后恢复 |
| **密钥卫生** | CubeEgress 可在网络层注入 LLM 鉴权头 |
| **出口审计** | 每条出站请求记录到 egress 审计日志 |

## 集成步骤

### 1. 安装依赖并配置环境变量

```bash
cd examples/semantic-kernel-integration
cp .env.example .env
# 填入 CUBE_API_URL、CUBE_TEMPLATE_ID、CUBE_PROXY_NODE_IP 与 LLM key
pip install -r requirements.txt
```

| 变量 | 流向 | 说明 |
|---|---|---|
| `CUBE_API_URL` | `cubesandbox` SDK | CubeAPI 地址（`http://<node>:3000`） |
| `CUBE_API_KEY` | `cubesandbox` SDK | （可选）仅用于开启鉴权的 CubeAPI |
| `CUBE_TEMPLATE_ID` | `Sandbox.create(template=...)` | 含 Python 3 的模板 |
| `CUBE_PROXY_NODE_IP` | `cubesandbox` SDK | CubeProxy 节点 IP，使 `*.cube.app` 无需 DNS |
| `CUBE_PROXY_PORT_HTTP` | `cubesandbox` SDK | 代理 HTTP 端口（默认 `80`） |
| `OPENAI_API_KEY` | `OpenAIChatCompletion` | OpenAI 兼容 key |
| `OPENAI_BASE_URL` | `AsyncOpenAI` 客户端 | 如 `https://tokenhub.tencentmaas.com/v1` |
| `CHAT_MODEL` | `OpenAIChatCompletion` | 如 `deepseek-v3` |

### 2. 把 Cube 包装为 Semantic Kernel 插件

唯一与 Cube 相关的代码是一个绑定已创建沙箱的小插件类。每次调用把代码
片段写到唯一的 `/workspace/_agent_<n>.py` 再运行，并发调用互不覆盖。
`Annotated[str, ...]` 参数描述就是模型在函数 schema 中看到的说明：

```python
# cube_code_plugin.py（节选）
import itertools
from typing import Annotated
from semantic_kernel.functions import kernel_function

class CubeSandboxPlugin:
    def __init__(self, sandbox):
        self._sandbox = sandbox
        self._counter = itertools.count()

    @kernel_function(
        name="run_python",
        description="Execute Python inside an isolated CubeSandbox "
                    "MicroVM and return stdout. Print every result.",
    )
    def run_python(
        self,
        code: Annotated[str, "Self-contained Python code to execute."],
    ) -> str:
        script = f"/workspace/_agent_{next(self._counter)}.py"
        self._sandbox.files.write(script, code)
        result = self._sandbox.commands.run(
            f"python3 {script}", timeout=120, cwd="/workspace")
        out = result.stdout or ""
        if result.stderr:
            out += "\n--- stderr ---\n" + result.stderr
        if result.exit_code != 0:
            out += f"\n[non-zero exit code: {result.exit_code}]"
        return out
```

接入 Semantic Kernel 前，先用五行连通性检查确认 SDK 路由到你的 Cube
部署（而非托管云）：

```python
import os
from cubesandbox import Sandbox

with Sandbox.create(template=os.environ["CUBE_TEMPLATE_ID"], timeout=60) as sb:
    result = sb.commands.run("python3 -c 'print(sum(range(1, 101)))'",
                             timeout=30, cwd="/workspace")
    print(sb.sandbox_id, result.stdout)  # expect 5050
```

### 3. 运行对话

整个对话只创建一个沙箱；上下文管理器在退出时将其销毁，即使模型调用
抛错也不会泄漏 MicroVM。注意 `OpenAIChatCompletion` 需要自定义
`base_url` 时传入预配置的 `AsyncOpenAI` 客户端（适用于任何 OpenAI
兼容端点）：

```python
import asyncio, os
from cubesandbox import Sandbox
from openai import AsyncOpenAI
from semantic_kernel import Kernel
from semantic_kernel.connectors.ai import FunctionChoiceBehavior
from semantic_kernel.connectors.ai.open_ai import (
    OpenAIChatCompletion, OpenAIChatPromptExecutionSettings)
from semantic_kernel.contents import ChatHistory
from cube_code_plugin import CubeSandboxPlugin

async def main():
    kernel = Kernel()
    kernel.add_service(OpenAIChatCompletion(
        ai_model_id=os.getenv("CHAT_MODEL") or "deepseek-v3",
        async_client=AsyncOpenAI(
            api_key=os.environ["OPENAI_API_KEY"],
            base_url=os.getenv("OPENAI_BASE_URL")
            or "https://tokenhub.tencentmaas.com/v1"),
    ))
    with Sandbox.create(template=os.environ["CUBE_TEMPLATE_ID"],
                        timeout=600) as sandbox:
        kernel.add_plugin(CubeSandboxPlugin(sandbox),
                          plugin_name="CubeSandbox")
        history = ChatHistory()
        history.add_system_message(
            "Execute Python only through run_python (CubeSandbox "
            "MicroVM, /workspace). Report only printed numbers.")
        history.add_user_message(
            "Use run_python to compute monthly total revenue "
            "(units * price) for: 2026-01,A,10,99.0 / 2026-01,B,5,356.0 "
            "/ 2026-02,A,12,99.0 / 2026-02,B,7,311.5 / 2026-03,A,9,99.0 "
            "/ 2026-03,B,8,372.75. Report month -> revenue.")
        settings = OpenAIChatPromptExecutionSettings(
            temperature=0,
            function_choice_behavior=FunctionChoiceBehavior.Auto())
        service = kernel.get_service(type=OpenAIChatCompletion)
        result = await service.get_chat_message_contents(
            chat_history=history, settings=settings, kernel=kernel)
        for message in result:
            if message.content:
                print(message.content)

asyncio.run(main())
```

```bash
python semantic_kernel_agent_demo.py
# 自定义问题：
python semantic_kernel_agent_demo.py "Compute the first 20 Fibonacci numbers."
```

### 预期输出

模型在 MicroVM 内调用 `CubeSandbox.run_python`，最终答案报告沙箱代码
打印的每月收入数字（2026-01 -> 2770.0，2026-02 -> 3368.5，
2026-03 -> 3873.0）。

附带离线接线检查（无需 Cube 集群、无需 LLM key）：

```bash
python smoke_test.py
# SEMANTIC_KERNEL_CUBE_SMOKE_OK
```

它用同形态 `files.write` / `commands.run` 的 fake 沙箱验证插件注册、
函数元数据与输出格式化；不能替代在真实集群上运行 demo。

## 关键片段

### 把基于 E2B 的 Semantic Kernel 插件迁移到 Cube

若你的插件已在驱动 E2B 沙箱，代码几乎不变——把 import 换成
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

`Sandbox` API（`Sandbox.create`、`commands.run`、`files.write`、`kill`）
形态不变，插件类无需改动。

### 本地基线（被替换的部分）

```python
# 之前：模型生成的代码在应用宿主机上运行
@kernel_function(name="run_python")
def run_python(self, code: str) -> str:
    exec(code, {})  # 毫无隔离
    return "done"
```

把本地 `exec` 换成上面的 Cube 插件，即可在不改 Kernel 配置的情况下
获得隔离。

## 注意事项

- **每对话一个沙箱。** 只创建一次 MicroVM 并跨函数调用复用；生命周期
  成本只付一次，`/workspace` 文件在对话内跨调用保留。
- **状态不跨调用保留。** 每次 `commands.run` 都是新的 `python3` 进程；
  变量/import 不保留。片段需自包含，或通过 `/workspace` 文件传状态。
- **模板必须含所需栈。** 把 pandas/numpy 等预装进镜像；默认拒绝出口
  策略下运行时 `pip install` 会失败。
- **超时。** 同时设置沙箱 `timeout`（平台回收）与单命令 `timeout`；
  长自动调用循环可能耗尽任一。
- **清理。** `with Sandbox.create(...) as sandbox:` 退出时调用
  `sandbox.kill()`。销毁是尽力而为；需感知失败时显式调用 `kill()`。

### 安全护栏

- **限制自动调用**：`FunctionChoiceBehavior.Auto()` 允许模型反复调用
  函数；在设置中限制自动调用次数上限，避免模型失控烧沙箱时间。
- **双层超时**：沙箱 `timeout`（平台回收）加插件内单命令 `timeout`；
  只设一层都可能让运行悬挂。
- **不泄漏 MicroVM**：始终在 `with` 块中创建沙箱（或在 `finally` 中
  `kill()`），包括模型调用异常时。
- **数据走文件不走 Prompt**：用
  `sandbox.files.write("/workspace/data.csv", ...)` 把检索到的
  CSV/JSON 写入沙箱让片段读取，而不是把原始行塞进 Prompt。
- **函数过滤器**：用 Semantic Kernel 函数过滤器在执行前审计或拦截
  `run_python` 调用（如记录每段代码）。

## 进阶

### 网络隔离 + 密钥注入

共享集群上优先默认拒绝出口 + 网络层密钥注入，让 LLM 密钥不进入 VM：

```python
import os
from cubesandbox import Sandbox, Rule, Match, Action, Inject

rules = [
    Rule(
        name="allow_llm",
        match=Match(scheme="https", sni="api.openai.com",
                    host="api.openai.com"),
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
    allow_internet_access=False,           # 默认拒绝；规则主机放行
    network={"rules": rules},
) as sandbox:
    run_chat(sandbox)
```

### 文件挂载与暂停/恢复

- **卷挂载**用 `volume_mounts={mount_path: volume_id}` 配合 `Volume`
  API（见
  [`examples/volume`](https://github.com/TencentCloud/CubeSandbox/tree/master/examples/volume)），
  适合把数据集目录共享给沙箱，无需经 `files.write` 中转。
- **暂停/恢复**用于长分析任务：`sandbox.pause()` 后用
  `Sandbox.connect(sandbox.sandbox_id)` 恢复，`/workspace` 保持完整。

## 故障排查

| 现象 | 可能原因 | 修复 |
|---|---|---|
| `command not found: python3` | 模板缺 Python | 用含 `python3` 的镜像重建 |
| 函数输出 `ModuleNotFoundError` | 栈不在镜像中 | 把包加入模板镜像 |
| `403 Forbidden - CubeEgress` | 默认拒绝且无放行规则 | 放行 LLM 主机（及其他所需主机） |
| CubeAPI `Connection refused` | `CUBE_API_URL` 错误 | 设置 `http://<node>:3000` |
| 模型从不调用函数 | 模型不支持工具调用，或行为非 Auto | 用支持函数调用的聊天模型并设 `FunctionChoiceBehavior.Auto()` |
| 函数返回空字符串 | 片段没有打印 | 让模型 `print()` 结果 |
| 请求仍打托管 E2B 云 | 用官方 E2B SDK 且未设 `E2B_API_URL` | 启动 Python 前 export `E2B_API_URL=http://<cube-host>:3000`（仅 E2B SDK 路径；`cubesandbox` SDK 用 `CUBE_API_URL`） |
| `Sandbox.create` 返回 `404` | 模板 ID 错误/未知 | 对照部署模板列表核实 `CUBE_TEMPLATE_ID` |
| `502` / 数据面超时 | 代理不可达或模板缺代码解释器守护进程 | 检查 `CUBE_PROXY_NODE_IP`/`CUBE_PROXY_PORT_HTTP`；用含 Python 3 的模板 |
| LLM 调用 `CERTIFICATE_VERIFY_FAILED` | `SSL_CERT_FILE` 只指向自签 Cube CA | 它是进程全局的：用同时保留模型厂商信任的 CA 包，或在应用中按 `CUBE_SSL_CERT_FILE` 方式隔离（见 Google ADK 指南） |
| 宿主机上沙箱泄漏 | 创建沙箱未清理 | 用 `with Sandbox.create(...)` 包裹或在 `finally` 中 `kill()` |

## 参考

- 可运行示例：[`examples/semantic-kernel-integration`](https://github.com/TencentCloud/CubeSandbox/tree/master/examples/semantic-kernel-integration)
- 自定义模板镜像：[`docs/zh/guide/tutorials/bring-your-own-image.md`](../../tutorials/bring-your-own-image.md)
- 从镜像创建模板：[`docs/zh/guide/tutorials/template-from-image.md`](../../tutorials/template-from-image.md)
- 凭据保管 + 出口控制：[`docs/zh/guide/security-proxy.md`](../../security-proxy.md)
- Semantic Kernel：<https://github.com/microsoft/semantic-kernel>
- E2B SDK：<https://github.com/e2b-dev/e2b>
