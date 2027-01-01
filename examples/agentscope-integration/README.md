# AgentScope × CubeSandbox

[中文文档](README_zh.md) · [Integration guide](../../docs/guide/integrations/agentscope.md)

An AgentScope tool sends `sales.csv` and `sales.py` to a fresh CubeSandbox.
By default the demo uses a fixed tool request so it needs no model API key.

## Offline tests

Run from this directory with Python 3.11. No cluster or model key is needed.

```bash
python3.11 -m venv .venv
source .venv/bin/activate
python -m pip install -r requirements.txt
python -m unittest -v
```

## Live demo

Use a ready template with Python 3 and `envd`. These addresses assume a local
CubeAPI and CubeProxy. See the guide above for remote deployments and authentication.

```bash
export CUBE_API_URL=http://127.0.0.1:3000
export CUBE_PROXY_NODE_IP=127.0.0.1
export CUBE_TEMPLATE_ID='<ready-template-id>'
python demo.py --region east
python demo.py --region west
```

| Region | Units | Revenue (cents) |
| --- | ---: | ---: |
| east | 5 | 2650 |
| west | 4 | 1400 |

Each call requests sandbox deletion on exit. The sandbox ID goes to stderr.

## Optional model

To let DeepSeek Flash select the tool, set `DEEPSEEK_API_KEY` on the host.
The model receives the question, tool description and regional totals. API charges may apply.

```bash
python demo.py --region east --deepseek
```
