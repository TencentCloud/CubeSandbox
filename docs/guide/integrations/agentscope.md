---
title: AgentScope Integration Guide
author: tdog54646
date: 2026-12-27
tags:
  - integration
  - agentscope
  - agent
lang: en-US
---

# AgentScope Integration Guide

[中文](../../zh/guide/integrations/agentscope.md)

How many units did the east region sell, and how much revenue did it earn?
An [AgentScope](https://github.com/agentscope-ai/agentscope) agent on the host
calls `summarize_sales`. The tool uploads a three-row CSV and a fixed Python
script to a fresh CubeSandbox MicroVM. Only the regional totals go back to
the agent. The model never needs to see the individual rows.

## Versions and prerequisites

The [sample](https://github.com/TencentCloud/CubeSandbox/tree/master/examples/agentscope-integration)
uses Python 3.11, `agentscope==2.0.13` and `cubesandbox==0.9.1` on the host.
The guest needs Bash, Python 3 and `envd` on port 49983. It uses only the
Python standard library.

`FixedCallModel` makes one predetermined tool request and relays the tool's
response. You can reproduce the result without a model API key. AgentScope
still handles tool dispatch and the demo requires a running CubeSandbox.

## 1. Prepare CubeSandbox

If you have a ready Python template, skip to step 2. For a new deployment,
follow the [KVM installation guide](../bare-metal-deploy.md) or the
[cloud quick start](../quickstart.md). The validation setup uses the
v0.9.1 single-node release on Ubuntu 24.04 with KVM and an XFS mount at
`/data/cubelet`.

On the control host, create a template from the official code image.

```bash
cubemastercli tpl create-from-image \
  --image cube-sandbox-int.tencentcloudcr.com/cube-sandbox/sandbox-code:latest \
  --writable-layer-size 1G \
  --expose-port 49999 --expose-port 49983 --probe 49999
```

Wait for the build to finish. If it returns a job ID, follow it with
`cubemastercli tpl watch --job-id <job_id>`. Use the resulting `template_id`
once the template is `READY`. The image tag is only for the build.
See [creating templates](../tutorials/template-from-image.md) for other images.

## 2. Run the agent

From the repository root, enter the example directory and install the host
dependencies. The unit tests use test doubles and need no cluster or model key.

```bash
cd examples/agentscope-integration
python3.11 -m venv .venv
source .venv/bin/activate
python -m pip install -r requirements.txt
python -m unittest -v
```

For a client on the same machine as CubeAPI and CubeProxy, replace the
template ID and run the live example.

```bash
export CUBE_API_URL=http://127.0.0.1:3000
export CUBE_PROXY_NODE_IP=127.0.0.1
export CUBE_TEMPLATE_ID='<ready-template-id>'
python demo.py --region east
python demo.py --region west
```

By default, the CLI writes the sandbox ID to stderr for troubleshooting and one JSON
object per invocation to stdout.

```json
{"region": "east", "units": 5, "revenue_cents": 2650}
```

```json
{"region": "west", "units": 4, "revenue_cents": 1400}
```

Check the east result against `sales.csv`. The two matching rows contribute
`2 × 425 + 3 × 600 = 2650` cents. The west row is excluded.

## 3. Move an existing tool into Cube

Keep the AgentScope tool signature and change the function that does the work.
The local version calls `summarize` from `sales.py`. The Cube version sends
the same files to the guest and runs the script there.

```diff
 async def summarize_sales(region: Literal["east", "west"]) -> ToolChunk:
-    with (HERE / "sales.csv").open(encoding="utf-8", newline="") as rows:
-        output = json.dumps(summarize(rows, region))
+    output = await asyncio.to_thread(run_in_cube, region)
     return ToolChunk(content=[TextBlock(text=output)], state=ToolResultState.SUCCESS)
```

The synchronous [Cube SDK](../tutorials/sdk/python.md) runs in a worker thread.
The command is constant. The tool accepts only `east` or `west` and passes
the selection in an environment variable. Here is the execution step from
`demo.py`, before it checks the exit code and validates the JSON.

```python
with Sandbox.create(timeout=120, allow_internet_access=False) as sandbox:
    for filename in ("sales.csv", "sales.py"):
        sandbox.files.write(f"/tmp/{filename}", (HERE / filename).read_bytes())
    result = sandbox.commands.run(
        "python3 /tmp/sales.py", envs={"REGION": region}, timeout=15
    )
```

`build_agent` wraps the async function in an AgentScope
[`FunctionTool`](https://docs.agentscope.io/en/versions/2.0.13/building-blocks/tool/python-tool)
and registers it with `Toolkit`. The permission decision applies only to
this tool with its fixed command and bundled data. Revisit permissions
before allowing arbitrary files or additional tools.

```python
tool = FunctionTool(
    summarize_sales,
    permission=PermissionDecision(
        behavior=PermissionBehavior.ALLOW, message="Run only the bundled sales example."
    ),
)
agent = Agent(
    name="Analyst",
    system_prompt="Use summarize_sales once and return its JSON output.",
    model=model,
    toolkit=Toolkit(tools=[tool]),
    react_config=ReActConfig(max_iters=2),
)
```

## 4. Let DeepSeek Flash choose the tool (optional)

Keep the Cube settings from step 2. Set `DEEPSEEK_API_KEY` on the host
using your secret manager. The host needs access to the
[DeepSeek API](https://api-docs.deepseek.com/guides/tool_calls/).
Requests may incur charges. The model receives the question, the tool
description and the resulting totals. The key stays out of the guest.

```bash
python demo.py --region east --deepseek
```

The command above runs the full example. This excerpt shows how the flag
switches the model passed to `build_agent`. The tool, command and sandbox
network policy stay the same.

```python
import os

from agentscope.credential import DeepSeekCredential
from agentscope.model import DeepSeekChatModel

from demo import build_agent

key = os.environ["DEEPSEEK_API_KEY"]
model = DeepSeekChatModel(
    credential=DeepSeekCredential(api_key=key),
    model="deepseek-flash",
    parameters=DeepSeekChatModel.Parameters(thinking_enable=False, max_tokens=256),
    stream=False,
)
agent = build_agent(model)
```

The demo checks AgentScope's tool results for one successful call for
the requested region. If the model skips the tool or chooses the wrong
region, the demo exits with an error. The wording can vary, so compare the
numbers with step 2. Use the default mode for predictable JSON.

## Configuration and troubleshooting

### Connectivity

CubeAPI creates the sandbox. CubeProxy routes file and
command requests. If creation works but upload fails, check port 49983 in the
template and the proxy route. On a remote deployment, set `CUBE_API_URL` to
your endpoint and supply `CUBE_API_KEY` through the host environment if
authentication is enabled. Use wildcard DNS or set `CUBE_PROXY_NODE_IP` to the
reachable proxy IP and `CUBE_PROXY_PORT_HTTP` to its HTTP port (default 80).
Use a trusted network for this HTTP data path.

### Network isolation

`allow_internet_access=False` requests default-deny
public egress. The example uploads both files, so the guest needs no
downloads or host mounts. Check [network policy](../network-policy.md)
for operator exceptions and DNS rules.

### Deadlines and cleanup

The command has a 15-second deadline. The
120-second sandbox [idle timeout](../lifecycle.md) is separate. Leaving
the `with` block requests deletion even on errors. After the command
finishes, look up the printed ID with `GET /sandboxes/{sandboxID}` on
CubeAPI. A deleted sandbox returns HTTP 404.
