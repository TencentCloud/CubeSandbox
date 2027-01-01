---
title: Semantic Kernel Integration Guide
author: lybisme123
date: 2026-12-19
tags:
  - integration
  - semantic-kernel
  - agent
lang: en-US
---

# Semantic Kernel Integration Guide

Give a [Semantic Kernel](https://github.com/microsoft/semantic-kernel)
(Python) application a Python code-execution function that runs inside a
[CubeSandbox](https://github.com/TencentCloud/CubeSandbox) MicroVM instead
of on your host. Because Cube exposes an **E2B-compatible API**, the plugin
keeps the familiar `Sandbox.create` / `files.write` / `commands.run`
shape, while every line of model-generated code gets KVM-level isolation.
This guide ships a runnable
[`examples/semantic-kernel-integration`](https://github.com/TencentCloud/CubeSandbox/tree/master/examples/semantic-kernel-integration)
sample project.

```text
User Query
  |
  v
[ChatHistory] -- system + user messages
  |
  v
[Semantic Kernel] <--> [Plugin: CubeSandbox.run_python] <--> [CubeSandbox MicroVM]
  |
  v
Verified answer (numbers printed by sandboxed code)
```

## Integration target and versions

| Component | Version |
|---|---|
| Semantic Kernel (`semantic-kernel`) | `>=1.20,<2` (verified against 1.48.0) |
| cubesandbox SDK | `>=0.6.0` |
| Python | 3.10+ |
| CubeSandbox platform | `>= 0.3.0` (core workflow) |

The sample registers a native plugin class with a `@kernel_function`
(`semantic_kernel.functions.kernel_function`), an OpenAI-compatible
`OpenAIChatCompletion` service, and
`FunctionChoiceBehavior.Auto()` so the model invokes `run_python`
automatically. The same plugin works unchanged in Semantic Kernel agent
frameworks built on `Kernel`.

## Prerequisites

- CubeSandbox is deployed and CubeAPI is reachable at `http://<node>:3000`.
- A Cube template whose image contains Python 3 (plus any data stack your
  agent needs, e.g. pandas); note its `template_id`.
- Python 3.10+ on the host running Semantic Kernel.
- Reachability to the Cube cluster node. The `cubesandbox` SDK reaches
  CubeAPI via `CUBE_API_URL` and the data plane via `CUBE_PROXY_NODE_IP`
  (so `*.cube.app` resolves without DNS); if the proxy does not listen on
  port 80, set `CUBE_PROXY_PORT_HTTP`.
- An OpenAI-compatible LLM endpoint (the sample uses TokenHub; any
  OpenAI-compatible endpoint works via `OPENAI_BASE_URL` / `OPENAI_API_KEY`).

## Why run Semantic Kernel function code in a sandbox

Semantic Kernel plugins frequently expose code execution for data
analysis, document conversion, or calculation. Running that code on the
host mixes the model's blast radius with your application server. Inside
CubeSandbox you get:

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
cd examples/semantic-kernel-integration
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
| `OPENAI_API_KEY` | `OpenAIChatCompletion` | OpenAI-compatible key |
| `OPENAI_BASE_URL` | `AsyncOpenAI` client | e.g. `https://tokenhub.tencentmaas.com/v1` |
| `CHAT_MODEL` | `OpenAIChatCompletion` | e.g. `deepseek-v3` |

### 2. Wrap Cube as a Semantic Kernel plugin

The only Cube-specific code is a small plugin class bound to a created
sandbox. Each call writes the snippet to a unique
`/workspace/_agent_<n>.py` and runs it, so concurrent calls do not
overwrite each other. The `Annotated[str, ...]` parameter description is
what the model sees in the function schema:

```python
# cube_code_plugin.py (abridged)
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

Before wiring Semantic Kernel, verify the SDK routes to your Cube
deployment (not a managed cloud) with a five-line connectivity check:

```python
import os
from cubesandbox import Sandbox

with Sandbox.create(template=os.environ["CUBE_TEMPLATE_ID"], timeout=60) as sb:
    result = sb.commands.run("python3 -c 'print(sum(range(1, 101)))'",
                             timeout=30, cwd="/workspace")
    print(sb.sandbox_id, result.stdout)  # expect 5050
```

### 3. Run the chat

Create one sandbox for the whole chat run; the context manager kills it
on exit, so no MicroVM leaks even if the model call raises. Note that
`OpenAIChatCompletion` takes a preconfigured `AsyncOpenAI` client when
you need a custom `base_url` (any OpenAI-compatible endpoint):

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
# Custom question:
python semantic_kernel_agent_demo.py "Compute the first 20 Fibonacci numbers."
```

### Expected output

The model calls `CubeSandbox.run_python` inside the MicroVM and its final
answer reports the per-month revenue numbers printed by the executed code
(2026-01 -> 2770.0, 2026-02 -> 3368.5, 2026-03 -> 3873.0).

An offline wiring check (no Cube cluster, no LLM key) is included:

```bash
python smoke_test.py
# SEMANTIC_KERNEL_CUBE_SMOKE_OK
```

It uses a fake sandbox with the same `files.write` / `commands.run`
shape to verify plugin registration, function metadata, and output
formatting; it does not replace running the demo against a real cluster.

## Key snippets

### Migrate an E2B-backed Semantic Kernel plugin to Cube

If your plugin already drives an E2B sandbox, the code is almost
identical — swap the import for the `cubesandbox` SDK and point it at
CubeAPI:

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

The `Sandbox` API (`Sandbox.create`, `commands.run`, `files.write`,
`kill`) keeps the same shape, so the plugin class needs no changes.

### Local baseline (the part being replaced)

```python
# Before: model-generated code runs on the application host
@kernel_function(name="run_python")
def run_python(self, code: str) -> str:
    exec(code, {})  # no isolation at all
    return "done"
```

Swap the local `exec` for the Cube-backed plugin above to get isolation
without changing the kernel setup.

## Caveats

- **One sandbox per chat run.** Create the MicroVM once and reuse it
  across function calls; you pay the lifecycle cost only once, and
  `/workspace` files persist between calls within the run.
- **State does not persist across calls.** Each `commands.run` is a fresh
  `python3` process; variables/imports do not survive. Inline everything
  the snippet needs, or pass state through files under `/workspace`.
- **The template must contain the required stack.** Preinstall
  pandas/numpy etc. into the image; under a default-deny egress policy, a
  runtime `pip install` will fail.
- **Timeouts.** Set both the sandbox `timeout` (platform reclaim) and the
  per-command `timeout`; a long auto-invoke loop can exhaust either.
- **Cleanup.** `with Sandbox.create(...) as sandbox:` calls
  `sandbox.kill()` on exit. Teardown is best-effort; call `kill()`
  explicitly if you need to detect failures.

### Safety guardrails

- **Bound auto-invocation**: `FunctionChoiceBehavior.Auto()` lets the
  model call functions repeatedly; cap it with
  `auto_invoke_kernel_functions` limits / maximum auto-invoke attempts in
  your settings so a confused model cannot burn sandbox time
  indefinitely.
- **Timeouts at both layers**: sandbox `timeout` (platform reclaim) plus
  per-command `timeout` in the plugin; either one alone can strand a run.
- **No leaked MicroVMs**: always create the sandbox in a `with` block
  (or call `kill()` in `finally`), including on model-call exceptions.
- **Seed data via files, not prompts**: write retrieved CSV/JSON into
  the sandbox with `sandbox.files.write("/workspace/data.csv", ...)` and
  let the snippet read it, instead of stuffing raw rows into the prompt.
- **Filter functions**: use Semantic Kernel function filters to audit or
  block `run_python` calls (e.g. log every snippet) before execution.

## Going further

### Network isolation + secret injection

On a shared cluster, prefer default-deny egress with network-layer
secret injection, so the LLM secret never enters the VM:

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
    allow_internet_access=False,           # default-deny; rule hosts allowed
    network={"rules": rules},
) as sandbox:
    run_chat(sandbox)
```

### File mounts and pause/resume

- **Volume mounts** use `volume_mounts={mount_path: volume_id}` with the
  `Volume` API (see
  [`examples/volume`](https://github.com/TencentCloud/CubeSandbox/tree/master/examples/volume)),
  handy for sharing a dataset directory with the sandbox without
  round-tripping through `files.write`.
- **Pause/resume** for long analysis jobs: `sandbox.pause()`, then
  `Sandbox.connect(sandbox.sandbox_id)` to resume with `/workspace`
  intact.

## Troubleshooting

| Symptom | Possible cause | Fix |
|---|---|---|
| `command not found: python3` | Template missing Python | Rebuild the image with `python3` |
| `ModuleNotFoundError` in function output | Stack not in image | Add the package to the template image |
| `403 Forbidden - CubeEgress` | Default-deny with no allow rule | Allow the LLM host (and other needed hosts) |
| CubeAPI `Connection refused` | Wrong `CUBE_API_URL` | Set `http://<node>:3000` |
| Model never calls the function | Model without tool-calling support, or behavior not Auto | Use a chat model with function calling and `FunctionChoiceBehavior.Auto()` |
| Function returns empty string | Snippet printed nothing | Have the model `print()` results |
| Requests still hit a managed E2B cloud | Using the official E2B SDK without `E2B_API_URL` | Export `E2B_API_URL=http://<cube-host>:3000` before launching Python (E2B SDK path only; the `cubesandbox` SDK uses `CUBE_API_URL`) |
| `404` on `Sandbox.create` | Wrong/unknown template ID | Verify `CUBE_TEMPLATE_ID` against your deployment's template list |
| `502` / data-plane timeout | Proxy not reachable or template lacks the code-interpreter daemon | Check `CUBE_PROXY_NODE_IP`/`CUBE_PROXY_PORT_HTTP`; use a template with Python 3 |
| LLM calls fail with `CERTIFICATE_VERIFY_FAILED` | `SSL_CERT_FILE` points only at a self-signed Cube CA | It is process-global: use a CA bundle that also preserves model-provider trust, or scope it via `CUBE_SSL_CERT_FILE` handling in your app (see the Google ADK guide) |
| Sandboxes leak on the host | Sandbox created without cleanup | Wrap in `with Sandbox.create(...)` or `kill()` in `finally` |

## References

- Runnable sample: [`examples/semantic-kernel-integration`](https://github.com/TencentCloud/CubeSandbox/tree/master/examples/semantic-kernel-integration)
- Custom template images: [`docs/guide/tutorials/bring-your-own-image.md`](../tutorials/bring-your-own-image.md)
- Create a template from an image: [`docs/guide/tutorials/template-from-image.md`](../tutorials/template-from-image.md)
- Credential safekeeping + egress control: [`docs/guide/security-proxy.md`](../security-proxy.md)
- Semantic Kernel: <https://github.com/microsoft/semantic-kernel>
- E2B SDK: <https://github.com/e2b-dev/e2b>
