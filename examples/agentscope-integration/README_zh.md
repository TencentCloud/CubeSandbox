# AgentScope × CubeSandbox

[English](README.md) · [集成指南](../../docs/zh/guide/integrations/agentscope.md)

AgentScope 工具将 `sales.csv` 和 `sales.py` 上传到新建的沙箱。
示例默认使用固定工具请求，无需模型密钥。

## 离线测试

在本目录下使用 Python 3.11 运行，无需集群或模型密钥。

```bash
python3.11 -m venv .venv
source .venv/bin/activate
python -m pip install -r requirements.txt
python -m unittest -v
```

## 真实沙箱

请使用包含 Python 3 和 `envd` 的就绪模板。以下地址适用于本机部署，
远程访问与鉴权配置见上方指南。

```bash
export CUBE_API_URL=http://127.0.0.1:3000
export CUBE_PROXY_NODE_IP=127.0.0.1
export CUBE_TEMPLATE_ID='<ready-template-id>'
python demo.py --region east
python demo.py --region west
```

| 地区 | 件数 | 销售额（分） |
| --- | ---: | ---: |
| east | 5 | 2650 |
| west | 4 | 1400 |

每次调用结束时都会请求删除沙箱，沙箱 ID 输出到标准错误流。

## 可选模型

如需让 DeepSeek Flash 选择工具，在宿主机设置 `DEEPSEEK_API_KEY`。
模型会收到问题、工具描述和地区汇总结果，调用可能产生费用。

```bash
python demo.py --region east --deepseek
```
