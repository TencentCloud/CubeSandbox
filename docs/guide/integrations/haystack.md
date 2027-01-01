---
title: Haystack Integration Guide
author: lybisme123
date: 2026-12-19
tags:
  - integration
  - haystack
  - agent
lang: en-US
---

# Haystack Integration Guide

Give a [Haystack](https://github.com/deepset-ai/haystack) agent a Python
code-execution tool that runs inside a
[CubeSandbox](https://github.com/TencentCloud/CubeSandbox) MicroVM instead of
on your host. Because Cube exposes an **E2B-compatible API**, the tool keeps
the familiar `Sandbox.create` / `files.write` / `commands.run` shape, while
every line of agent-generated code gets KVM-level isolation. This guide ships
a runnable
[`examples/haystack-integration`](https://github.com/TencentCloud/CubeSandbox/tree/master/examples/haystack-integration)
sample project.

```text
User Query
  |
  v
[InMemoryBM25Retriever] -- retrieved policy/usage documents
  |
  v
[ChatPromptBuilder] -- grounded messages (with source names)
  |
  v
[Haystack Agent] <--> [Tool: run_python] <--> [CubeSandbox MicroVM]
  |
  v
Verified answer (numbers printed by sandboxed code, sources cited)
```

## Integration target and versions

| Component | Version |
|---|---|
| Haystack (`haystack-ai`) | `>=2.16,<4` (verified against 3.6.0) |
| cubesandbox SDK | `>=0.6.0` |
| Python | 3.10+ |
| CubeSandbox platform | `>= 0.3.0` (core workflow) |

The sample uses the Haystack `Agent` component
(`haystack.components.agents.Agent`), a `haystack.tools.Tool`, and an
OpenAI-compatible `OpenAIChatGenerator`. Haystack pipelines that call the same
tool outside an agent loop can reuse the tool factory unchanged.

## Prerequisites

- CubeSandbox is deployed and CubeAPI is reachable at `http://<node>:3000`.
- A Cube template whose image contains Python 3 (plus any data stack your
  agent needs, e.g. pandas); note its `template_id`.
- Python 3.10+ on the host running Haystack.
- Reachability to the Cube cluster node. The `cubesandbox` SDK reaches
  CubeAPI via `CUBE_API_URL` and the data plane via `CUBE_PROXY_NODE_IP`
  (so `*.cube.app` resolves without DNS); if the proxy does not listen on
  port 80, set `CUBE_PROXY_PORT_HTTP`.
- An OpenAI-compatible LLM endpoint (the sample uses TokenHub; any
  OpenAI-compatible endpoint works via `OPENAI_BASE_URL` / `OPENAI_API_KEY`).

## Why run Haystack tool code in a sandbox

Haystack agents frequently expose code execution for data analysis, document
conversion, or RAG post-processing. Running that code on the host mixes the
agent's blast radius with your application server. Inside CubeSandbox you get:

| Concern | What CubeSandbox provides |
|---|---|
| **Isolation** | One KVM MicroVM per session, with its own guest kernel |
| **Reproducibility** | Every session boots from the same template snapshot |
| **Fast startup** | Cold start under 60ms, so per-request sandboxes are cheap |
| **Long tasks** | `sandbox.pause()` snapshots the VM + root filesystem for later resume |
| **Secret hygiene** | CubeEgress can inject LLM auth headers at the network layer |
| **Egress audit** | Every outbound request is logged to the egress audit log |

## Integration steps

### 1. Install dependencies and configure env vars

```bash
cd examples/haystack-integration
cp .env.example .env
# Fill in CUBE_API_URL, CUBE_TEMPLATE_ID, CUBE_PROXY_NODE_IP, and your LLM key
pip install -r requirements.txt
```

| Variable | Flows to | Notes |
|---|---|---|
| `CUBE_API_URL` | `cubesandbox` SDK | CubeAPI address (`http://<node>:3000`) |
| `CUBE_API_KEY` | `cubesandbox` SDK | (optional) only for auth-enabled CubeAPI backends |
| `CUBE_TEMPLATE_ID` | `Sandbox.create(template=...)` | Template with Python 3 installed |
| `CUBE_PROXY_NODE_IP` | `cubesandbox` SDK | CubeProxy node IP so `*.cube.app` resolves without DNS |
| `CUBE_PROXY_PORT_HTTP` | `cubesandbox` SDK | Proxy HTTP port (default `80`) |
| `OPENAI_API_KEY` / `TOKENHUB_API_KEY` | `OpenAIChatGenerator` | OpenAI-compatible key |
| `OPENAI_BASE_URL` | `OpenAIChatGenerator` | e.g. `https://tokenhub.tencentmaas.com/v1` |
| `CHAT_MODEL` | `OpenAIChatGenerator` | e.g. `deepseek-v3` |

### 2. Wrap Cube as a Haystack tool

The only Cube-specific code is a small factory that binds a created sandbox
to a Haystack `Tool`. Each call writes the snippet to a unique
`/workspace/_agent_<n>.py` and runs it, so concurrent tool calls do not
overwrite each other:

```python
# cube_code_tool.py (abridged)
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

Before wiring Haystack, verify the SDK routes to your Cube deployment
(not a managed cloud) with a five-line connectivity check:

```python
import os
from cubesandbox import Sandbox

with Sandbox.create(template=os.environ["CUBE_TEMPLATE_ID"], timeout=60) as sb:
    result = sb.commands.run("python3 -c 'print(sum(range(1, 101)))'",
                             timeout=30, cwd="/workspace")
    print(sb.sandbox_id, result.stdout)  # expect 5050
```

### 3. Run the agent

Create one sandbox for the whole agent run; the context manager kills it on
exit, so no MicroVM leaks even if the agent raises:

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
# Custom question:
python haystack_agent_demo.py "Compute the first 20 Fibonacci numbers."
```

### Expected output

The agent calls `run_python` inside the MicroVM and its final answer reports
the per-month revenue numbers printed by the executed code
(2026-01 -> 2770.0, 2026-02 -> 3368.5, 2026-03 -> 3873.0).

An offline wiring check (no Cube cluster, no LLM key) is included:

```bash
python smoke_test.py
# HAYSTACK_CUBE_SMOKE_OK
```

It uses a fake sandbox with the same `files.write` / `commands.run` shape to
verify tool construction and output formatting; it does not replace running
the demo against a real cluster.

### RAG + verifiable code execution demo

Pure RAG answers often mis-apply marginal tiered pricing or uptime
thresholds. [`rag_code_demo.py`](https://github.com/TencentCloud/CubeSandbox/tree/master/examples/haystack-integration)
shows the full loop: `InMemoryBM25Retriever` fetches GPU tiered-pricing,
SLA-credit, and tenant-usage documents, `ChatPromptBuilder` grounds the
prompt with source names, and the `Agent` must do all arithmetic through
the CubeSandbox `run_python` tool. Verified reference figures for the
bundled documents: tiered subtotal 3845.00, after the 8% annual discount
3537.40, uptime 99.8495% triggers a 10% SLA credit, final payable
3183.66. The offline smoke test checks retrieval, prompt grounding, and
this arithmetic without a cluster or LLM key.

Note on Chinese retrieval: `InMemoryBM25Retriever` tokenizes on
whitespace by default, so the bundled documents keep space-separated
keywords; for Chinese production corpora, swap in an embedding retriever
(e.g. `SentenceTransformersDocumentEmbedder` + `InMemoryEmbeddingRetriever`,
or a Milvus/Qdrant store) — the sandbox tool wiring is unchanged.

## Key snippets

### Migrate an E2B-backed Haystack tool to Cube

If your Haystack tool already drives an E2B sandbox, the code is almost
identical — swap the import for the `cubesandbox` SDK and point it at CubeAPI:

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

The `Sandbox` API (`Sandbox.create`, `commands.run`, `files.write`, `kill`)
keeps the same shape, so the Haystack `Tool` wrapper needs no changes.

### Local baseline (the part being replaced)

```python
# Before: model-generated code runs on the application host
def run_python(code: str) -> str:
    exec(code, {})  # no isolation at all
    return "done"
```

Swap the local `exec` for the Cube-backed tool above to get isolation without
changing the agent definition.

## Caveats

- **One sandbox per agent run.** Create the MicroVM once and reuse it across
  tool calls; you pay the lifecycle cost only once, and `/workspace` files
  persist between calls within the run.
- **State does not persist across calls.** Each `commands.run` is a fresh
  `python3` process; variables/imports do not survive. Inline everything the
  snippet needs, or pass state through files under `/workspace`.
- **The template must contain the required stack.** Preinstall pandas/numpy
  etc. into the image; under a default-deny egress policy, a runtime
  `pip install` will fail.
- **Timeouts.** Set both the sandbox `timeout` (platform reclaim) and the
  per-command `timeout`; a long agent loop can exhaust either. Also cap
  Haystack's `max_agent_steps`.
- **Cleanup.** `with Sandbox.create(...) as sandbox:` calls `sandbox.kill()`
  on exit. Teardown is best-effort; call `kill()` explicitly if you need to
  detect failures.

### Safety guardrails

- **Bound the agent loop**: set `max_agent_steps` (the demos use 10 and 6)
  so a confused model cannot burn sandbox time indefinitely.
- **Self-correction over crashes**: `raise_on_tool_invocation_failure=False`
  feeds tool errors back to the model instead of failing the pipeline.
- **Timeouts at both layers**: sandbox `timeout` (platform reclaim) plus
  per-command `timeout` in the tool; either one alone can strand a run.
- **No leaked MicroVMs**: always create the sandbox in a `with` block (or
  call `kill()` in `finally`), including on agent exceptions.
- **Seed data via files, not prompts**: write retrieved CSV/JSON into the
  sandbox with `sandbox.files.write("/workspace/data.csv", ...)` and let
  the snippet read it, instead of stuffing raw rows into the prompt.

## Going further

### Network isolation + secret injection

On a shared cluster, prefer default-deny egress with network-layer secret
injection, so the LLM secret never enters the VM:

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
    allow_internet_access=False,           # default-deny; rule hosts allowed
    network={"rules": rules},
) as sandbox:
    run_agent(sandbox)
```

### File mounts and pause/resume

- **Volume mounts** use `volume_mounts={mount_path: volume_id}` with the
  `Volume` API (see
  [`examples/volume`](https://github.com/TencentCloud/CubeSandbox/tree/master/examples/volume)),
  handy for sharing a Haystack document store or dataset directory with the
  sandbox without round-tripping through `files.write`.
- **Pause/resume** for long RAG indexing jobs: `sandbox.pause()`, then
  `Sandbox.connect(sandbox.sandbox_id)` to resume with `/workspace` intact.

## Troubleshooting

| Symptom | Possible cause | Fix |
|---|---|---|
| `command not found: python3` | Template missing Python | Rebuild the image with `python3` |
| `ModuleNotFoundError` in tool output | Stack not in image | Add the package to the template image |
| `403 Forbidden - CubeEgress` | Default-deny with no allow rule | Allow the LLM host (and other needed hosts) |
| CubeAPI `Connection refused` | Wrong `CUBE_API_URL` | Set `http://<node>:3000` |
| Agent never calls the tool | Model without tool-calling support | Use a chat model with function/tool calling |
| Tool returns empty string | Snippet printed nothing | Have the agent `print()` results |
| Requests still hit a managed E2B cloud | Using the official E2B SDK without `E2B_API_URL` | Export `E2B_API_URL=http://<cube-host>:3000` before launching Python (E2B SDK path only; the `cubesandbox` SDK uses `CUBE_API_URL`) |
| `404` on `Sandbox.create` | Wrong/unknown template ID | Verify `CUBE_TEMPLATE_ID` against your deployment's template list |
| `502` / data-plane timeout | Proxy not reachable or template lacks the code-interpreter daemon | Check `CUBE_PROXY_NODE_IP`/`CUBE_PROXY_PORT_HTTP`; use a template with Python 3 |
| LLM calls fail with `CERTIFICATE_VERIFY_FAILED` | `SSL_CERT_FILE` points only at a self-signed Cube CA | It is process-global: use a CA bundle that also preserves model-provider trust, or scope it via `CUBE_SSL_CERT_FILE` handling in your app (see the Google ADK guide) |
| Sandboxes leak on the host | Sandbox created without cleanup | Wrap in `with Sandbox.create(...)` or `kill()` in `finally` |

## References

- Runnable sample: [`examples/haystack-integration`](https://github.com/TencentCloud/CubeSandbox/tree/master/examples/haystack-integration)
- Custom template images: [`docs/guide/tutorials/bring-your-own-image.md`](../tutorials/bring-your-own-image.md)
- Create a template from an image: [`docs/guide/tutorials/template-from-image.md`](../tutorials/template-from-image.md)
- Credential safekeeping + egress control: [`docs/guide/security-proxy.md`](../security-proxy.md)
- Haystack: <https://github.com/deepset-ai/haystack>
- E2B SDK: <https://github.com/e2b-dev/e2b>
