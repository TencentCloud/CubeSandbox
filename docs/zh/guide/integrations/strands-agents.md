---
title: Strands Agents 集成指南
author: renyanxiao666-sudo
date: 2026-12-27
tags:
  - integration
  - strands-agents
  - agent
lang: zh-CN
---

# 用 Strands Agents 运行 Python 单元测试

[English](../../../guide/integrations/strands-agents.md)

三个人平分 10 分钱，应该分到 `[4, 3, 3]`。如果每份都向下取整，总数就少了 1 分。这个示例给 [Strands Agent](https://github.com/strands-agents/sdk-python) 注册一个测试工具，让它能试运行一份实现、查看失败的断言，再到新的 CubeSandbox MicroVM 中验证修正后的代码。

Strands 和 CubeSandbox Python SDK 在客户端运行。工具只把实现和测试两个文件写入沙箱。默认示例使用固定输入，无需调用大模型或提供模型密钥。

## 准备客户端

1. 按照[快速开始](../quickstart.md)部署 CubeSandbox，或使用现有环境。选择已就绪且包含 Bash、Python 3、GNU `timeout` 和 `tail` 的模板。可以从快速开始中的 `sandbox-code` 镜像入手。
2. 从仓库根目录进入示例目录，安装 Strands Agents 1.71.0 和当前仓库的 Python SDK（0.9.1）。请使用 Python 3.11 或更高版本。

```bash
cd examples/strands-agents-integration
python3 -m venv .venv
source .venv/bin/activate
python -m pip install ../../sdk/python -r requirements.txt
python -m unittest -v
```

离线测试使用真实的 Strands 工具和模拟沙箱。连接实际的 CubeSandbox 时，需要设置控制面地址和部署环境中已有的模板 ID 或别名。

```bash
export CUBE_API_URL=http://127.0.0.1:3000
export CUBE_TEMPLATE_ID=your-template-id
```

远程接入请使用部署环境提供的可信 HTTPS 地址。若启用了鉴权，请通过密钥管理工具提供 `CUBE_API_KEY`。如果客户端无法解析沙箱域名，把 `CUBE_PROXY_NODE_IP` 设为客户端可达的 CubeProxy IP，并将 `CUBE_PROXY_PORT_HTTP` 设为对应的 HTTP 端口（默认 80）。详见 [Python SDK 配置](https://github.com/TencentCloud/CubeSandbox/tree/master/sdk/python)。

## 注册并调用工具

[示例代码](https://github.com/TencentCloud/CubeSandbox/tree/master/examples/strands-agents-integration)使用 Strands 的 `@tool` 装饰器。Agent 提供 Python 实现和测试。文件名与执行命令由工具固定，两段输入都不会拼入 Shell 命令。

```python
from strands import Agent
from demo import TESTS, run_python_tests

agent = Agent(tools=[run_python_tests], callback_handler=None)
response = agent.tool.run_python_tests(
    solution="def split_bill(cents, n): return [cents // n] * n",
    tests=TESTS,
)
print(response["content"][0]["text"])
```

[直接调用工具](https://strandsagents.com/docs/user-guide/sdk/tools/using-tools/)后，Strands 会返回一次调用的结果。即使工具调用成功，单元测试也可能失败。判断实现是否正确时，请检查返回的 JSON 中的 `verdict` 字段。

工具将两个文件写入同一个新沙箱，然后在其中运行 `unittest`。下面摘录了 `run_python_tests` 中的 SDK 调用。

```python
with fresh_sandbox() as sb:
    sb.files.write_files([
        ("/tmp/solution.py", solution),
        ("/tmp/test_solution.py", tests),
    ])
    result = sb.commands.run(TEST_COMMAND, cwd="/tmp", timeout=15)
```

## 验证三种结果

```bash
python demo.py
```

示例依次创建三个沙箱，分别打印判定结果和测试日志末尾的内容。只有三次结果都符合预期，示例才以成功状态退出。

| 输入 | 预期输出 | 检查要点 |
| --- | --- | --- |
| 每份向下取整 | `failed (exit 1)` | 12 分钱的测试通过。10 分钱的测试指出实际结果为 `[3, 3, 3]`，期望为 `[4, 3, 3]`。 |
| 把余下的 1 分钱分给第一人 | `passed (exit 0)` | 两个断言都通过。 |
| 等待 30 秒 | `timed_out (exit 124)` | GNU `timeout` 在 5 秒后终止测试。 |

如需让模型生成这两个文件，请在客户端配置 [Strands 默认模型](https://strandsagents.com/docs/user-guide/sdk/quickstart/python/)，再运行 `python demo.py --agent`。此模式可能产生推理费用。模型自行决定如何调用工具，表中的三种固定结果仅适用于默认示例。

## 运行限制和排查方法

- **生命周期。** 工具将空闲超时设为 120 秒，并在 `finally` 中请求删除沙箱。上传失败也会触发清理。删除遇到意外错误时，工具会报告失败。若客户端意外退出，请检查部署环境是否仍有残留沙箱。
- **执行超时。** 5 秒针对沙箱里的测试进程。SDK 的命令超时设为 15 秒，为返回退出码留出时间。代理或传输失败属于工具错误。如果沙箱创建成功，但写入文件或执行命令失败，请检查数据面连接。
- **输出。** 命令只保留合并测试日志的最后 4 KiB。通过 `pipefail` 保留管道中测试进程的失败状态。空测试集会返回 `no_tests`。若收到 `runner_error`，请检查模板中是否有必需的可执行文件。
- **网络。** `allow_internet_access=False` 禁止访问公网。内网地址仍可能可达，请根据部署环境配置[网络策略](../network-policy.md)。避免将密钥放进沙箱，处理测试输出时应将它视为不可信数据。
