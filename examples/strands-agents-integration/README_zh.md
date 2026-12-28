# Strands Agents + CubeSandbox

[English](README.md) · [集成指南](../../docs/zh/guide/integrations/strands-agents.md)

给 Strands Agent 注册一个 Python 测试工具。每次调用都会把
`solution.py` 和 `test_solution.py` 写入一个新建的 Cube 沙箱。
宿主机不会导入这两个文件。

## 离线检查

在当前目录使用 Python 3.11 或更高版本执行以下命令。

```bash
python3 -m venv .venv
source .venv/bin/activate
python -m pip install ../../sdk/python -r requirements.txt
python -m unittest -v
```

离线测试使用模拟沙箱，检查 Strands 工具的注册、结果处理和资源清理。
无需服务器或模型凭据。

## 连接真实沙箱

准备[运行中的部署环境](../../docs/zh/guide/quickstart.md)，选择包含 Python 3、Bash、
GNU `timeout` 和 `tail` 的就绪模板。按实际环境设置下列变量。

```bash
export CUBE_API_URL=http://127.0.0.1:3000
export CUBE_TEMPLATE_ID=your-template-id
python demo.py
```

如果没有泛域名解析，请额外设置 `CUBE_PROXY_NODE_IP`，并按需设置
`CUBE_PROXY_PORT_HTTP`。仅在部署环境启用鉴权时设置 `CUBE_API_KEY`。
密钥只留在客户端，沙箱数据面应在可信网络中使用。

示例依次测试三份固定代码，分别包含舍入错误、修正后的实现和执行过慢的实现。
预期输出依次为 `failed (exit 1)`、`passed (exit 0)` 和
`timed_out (exit 124)`。每次调用都会在返回前请求删除沙箱。
三次结果都符合预期时，示例以状态码 0 退出。

如需让模型生成输入，请在客户端配置 Amazon Bedrock，再执行
`python demo.py --agent`。这个可选模式可能产生推理费用。
