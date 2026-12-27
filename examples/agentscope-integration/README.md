# AgentScope × CubeSandbox

[English guide](../../docs/guide/integrations/agentscope.md) · [中文指南](../../docs/zh/guide/integrations/agentscope.md)

An AgentScope tool sends `sales.csv` and `sales.py` to a fresh CubeSandbox.
By default the demo uses a fixed tool request so it needs no model API key.
AgentScope 工具将 CSV 和计算脚本上传到新建的沙箱。示例默认使用固定工具请求，无需模型密钥。

## Offline tests · 离线测试

Run from this directory with Python 3.11. No cluster or model key is needed.
在本目录下使用 Python 3.11 运行，无需集群或模型密钥。

```bash
python3.11 -m venv .venv
source .venv/bin/activate
python -m pip install -r requirements.txt
python -m unittest -v
```

## Live demo · 真实沙箱

Use a ready template with Python 3 and `envd`. These addresses assume a local
CubeAPI and CubeProxy. See the guides above for remote deployments and authentication.
请使用包含 Python 3 和 `envd` 的就绪模板。以下地址适用于本机部署，远程访问与鉴权配置见上方指南。

```bash
export CUBE_API_URL=http://127.0.0.1:3000
export CUBE_PROXY_NODE_IP=127.0.0.1
export CUBE_TEMPLATE_ID='<ready-template-id>'
python demo.py --region east
python demo.py --region west
```

| Region 地区 | Units 件数 | Revenue (cents) 销售额（分） |
| --- | ---: | ---: |
| east | 5 | 2650 |
| west | 4 | 1400 |

Each call requests sandbox deletion on exit. The sandbox ID goes to stderr.
每次调用结束时都会请求删除沙箱，沙箱 ID 输出到标准错误流。

## Optional model · 可选模型

To let DeepSeek Flash select the tool, set `DEEPSEEK_API_KEY` on the host.
The model receives the question, tool description and regional totals. API charges may apply.
如需让 DeepSeek Flash 选择工具，在宿主机设置 `DEEPSEEK_API_KEY`。
模型会收到问题、工具描述和地区汇总结果，调用可能产生费用。

```bash
python demo.py --region east --deepseek
```
