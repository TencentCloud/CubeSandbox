# Haystack + CubeSandbox Integration Example

This example exposes CubeSandbox as a Haystack `Tool`. The Haystack `Agent`
runs on the host, while model-generated Python executes inside a CubeSandbox
MicroVM through the official `cubesandbox` SDK (E2B-compatible API shape).

## Files

```text
haystack-integration/
  haystack_agent_demo.py  Runnable agent demo (needs Cube + LLM)
  cube_code_tool.py       CubeSandbox-backed run_python Haystack tool
rag_code_demo.py        RAG + verifiable code-execution demo (GPU billing/SLA audit)
  smoke_test.py           Offline wiring checks (fake sandbox, no network)
  .env.example            Required environment variables
  requirements.txt
```

## Setup

```bash
cd examples/haystack-integration
python3 -m venv .venv
source .venv/bin/activate
pip install -r requirements.txt
cp .env.example .env
```

Edit `.env` with your CubeAPI endpoint, template ID (image must contain
Python 3), proxy node IP, and an OpenAI-compatible LLM key.

## Run the offline checks

```bash
python smoke_test.py
# HAYSTACK_CUBE_SMOKE_OK
```

The smoke test uses a fake sandbox with the same `files.write` /
`commands.run` shape as the SDK. It verifies tool wiring only; it does not
verify a live CubeSandbox deployment.

## Run the agent

```bash
python haystack_agent_demo.py
python haystack_agent_demo.py "Compute the first 20 Fibonacci numbers."
```

One MicroVM is created for the whole agent run and killed on exit. The
default question asks the agent to compute monthly revenue inside the
sandbox; the final answer should report 2026-01 -> 2770.0,
2026-02 -> 3368.5, 2026-03 -> 3873.0.

See the full guide: `docs/guide/integrations/haystack.md`.
