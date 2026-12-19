# Haystack + CubeSandbox 集成示例

本示例把 CubeSandbox 暴露为 Haystack `Tool`。Haystack `Agent` 在宿主机运行，
模型生成的 Python 通过官方 `cubesandbox` SDK（与 E2B 兼容的 API 形态）在
CubeSandbox MicroVM 内执行。

## 文件

```text
haystack-integration/
  haystack_agent_demo.py  可运行 Agent demo（需要 Cube + LLM）
  cube_code_tool.py       基于 CubeSandbox 的 run_python Haystack 工具
  rag_code_demo.py        RAG + 可核验代码执行示例（GPU 账单/SLA 核验）
  smoke_test.py           离线接线检查（假沙箱，无网络）
  .env.example            所需环境变量
  requirements.txt
```

## 安装

```bash
cd examples/haystack-integration
python3 -m venv .venv
source .venv/bin/activate
pip install -r requirements.txt
cp .env.example .env
```

在 `.env` 中填入 CubeAPI 地址、模板 ID（镜像须包含 Python 3）、代理节点 IP，
以及 OpenAI 兼容的 LLM Key。

## 运行离线检查

```bash
python smoke_test.py
# HAYSTACK_CUBE_SMOKE_OK
```

冒烟测试使用与 SDK 相同 `files.write` / `commands.run` 形态的假沙箱，只验证
工具接线；不验证真实 CubeSandbox 部署。

## 运行 Agent

```bash
python haystack_agent_demo.py
python haystack_agent_demo.py "Compute the first 20 Fibonacci numbers."
```

整个 Agent 运行只创建一个 MicroVM，退出时销毁。默认问题让 Agent 在沙箱内计算
逐月收入；最终回答应报告 2026-01 -> 2770.0、2026-02 -> 3368.5、
2026-03 -> 3873.0。

完整指南见 `docs/zh/guide/integrations/haystack.md`。
