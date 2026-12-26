# Semantic Kernel + CubeSandbox 集成示例

本示例把 CubeSandbox 暴露为 Semantic Kernel 插件。Kernel 在宿主机运行，
模型生成的 Python 通过官方 `cubesandbox` SDK（E2B 兼容 API 形态）在
CubeSandbox MicroVM 内执行。

## 文件

```text
semantic-kernel-integration/
  semantic_kernel_agent_demo.py  可运行对话 demo（需要 Cube + LLM）
  cube_code_plugin.py            CubeSandbox 支撑的 run_python 插件
  smoke_test.py                  离线接线检查（fake 沙箱）
  .env.example                   所需环境变量
  requirements.txt
```

## 安装

```bash
cd examples/semantic-kernel-integration
python3 -m venv .venv
source .venv/bin/activate
pip install -r requirements.txt
cp .env.example .env
```

在 `.env` 中填入 CubeAPI 地址、模板 ID（镜像须含 Python 3）、代理节点
IP 与 OpenAI 兼容 LLM key。

## 运行离线检查

```bash
python smoke_test.py
# SEMANTIC_KERNEL_CUBE_SMOKE_OK
```

smoke test 使用与 SDK 同形态 `files.write` / `commands.run` 的 fake
沙箱，只验证插件接线，不验证真实 CubeSandbox 部署。

## 运行 demo

```bash
python semantic_kernel_agent_demo.py
python semantic_kernel_agent_demo.py "Compute the first 20 Fibonacci numbers."
```

整个对话只创建一个 MicroVM，退出时销毁。默认问题让模型在沙箱内计算
每月收入；最终答案应报告 2026-01 -> 2770.0、2026-02 -> 3368.5、
2026-03 -> 3873.0。

完整指南见 `docs/zh/guide/integrations/semantic-kernel.md`。
