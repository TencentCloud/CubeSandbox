---
title: Strands Agents Integration Guide
author: renyanxiao666-sudo
date: 2026-12-27
tags:
  - integration
  - strands-agents
  - agent
lang: en-US
---

# Run Python unit tests with Strands Agents

[中文](../../zh/guide/integrations/strands-agents.md)

A bill for 10 cents split three ways should come to `[4, 3, 3]`. An agent that rounds down each share loses a cent. This example gives a [Strands agent](https://github.com/strands-agents/sdk-python) a tool that can try a solution, read the failing assertion and test a correction in a fresh CubeSandbox MicroVM.

Strands and the CubeSandbox Python SDK run on the client. Only the solution and test files go into the guest. The default demo uses fixed inputs so you can check the integration without an LLM or a model key.

## Set up the client

1. Start a [CubeSandbox deployment](../quickstart.md) or use an existing one. Choose a ready template with Bash, Python 3, GNU `timeout` and `tail`. The `sandbox-code` image in the quickstart is a starting point.
2. From the repository root, install Strands Agents 1.71.0 and the Python SDK from this checkout (0.9.1). Use Python 3.11 or later.

```bash
cd examples/strands-agents-integration
python3 -m venv .venv
source .venv/bin/activate
python -m pip install ../../sdk/python -r requirements.txt
python -m unittest -v
```

The offline tests exercise the Strands tool with a mock sandbox. To run the demo against Cube, set the control plane URL and the template ID or alias returned by your deployment.

```bash
export CUBE_API_URL=http://127.0.0.1:3000
export CUBE_TEMPLATE_ID=your-template-id
```

Use the deployment's trusted HTTPS endpoint when connecting remotely. If authentication is enabled, supply `CUBE_API_KEY` through your secret manager. If the client cannot resolve sandbox hostnames, set `CUBE_PROXY_NODE_IP` to the reachable CubeProxy IP and `CUBE_PROXY_PORT_HTTP` to its HTTP port (default 80). See the [Python SDK settings](https://github.com/TencentCloud/CubeSandbox/tree/master/sdk/python).

## Register and call the tool

The [example](https://github.com/TencentCloud/CubeSandbox/tree/master/examples/strands-agents-integration) uses the standard Strands `@tool` decorator. The agent chooses the Python source and tests. The tool fixes the filenames and command, keeping both inputs out of the shell command.

```python
from strands import Agent
from demo import TESTS, run_python_tests

agent = Agent(tools=[run_python_tests], callback_handler=None)
response = agent.tool.run_python_tests(
    solution="def split_bill(cents, n): return [cents // n] * n",
    tests=TESTS,
)
print(response["content"][0]["text"])
```

This [direct tool call](https://strandsagents.com/docs/user-guide/sdk/tools/using-tools/) returns a Strands tool result. A successful tool invocation can still report a failing test. Check the JSON field `verdict` before accepting the solution.

The tool writes the two inputs into the same new sandbox, then runs `unittest` there. These are the SDK calls inside `run_python_tests`.

```python
with fresh_sandbox() as sb:
    sb.files.write_files([
        ("/tmp/solution.py", solution),
        ("/tmp/test_solution.py", tests),
    ])
    result = sb.commands.run(TEST_COMMAND, cwd="/tmp", timeout=15)
```

## Verify all three outcomes

```bash
python demo.py
```

The demo creates three sandboxes in sequence. It prints each verdict and the end of the test log, then exits successfully only if all verdicts match.

| Input | Expected output | What to check |
| --- | --- | --- |
| Round every share down | `failed (exit 1)` | The test for 12 cents passes. The 10-cent test reports `[3, 3, 3]` instead of `[4, 3, 3]`. |
| Distribute the remaining cent | `passed (exit 0)` | Both assertions pass. |
| Sleep for 30 seconds | `timed_out (exit 124)` | GNU `timeout` terminates the test after five seconds. |

To let a model generate both files, configure the [Strands default model](https://strandsagents.com/docs/user-guide/sdk/quickstart/python/) on the client and run `python demo.py --agent`. This mode can incur inference charges. The model chooses the tool calls, so the three fixed results above apply only to the default demo.

## Limits and troubleshooting

- **Lifetime.** The tool sets a 120-second idle timeout and requests deletion in a `finally` block, including after upload errors. An unexpected deletion error fails the tool. Check the deployment for a leftover sandbox if the client exits abruptly.
- **Deadlines.** The five-second limit applies to the guest process. The 15-second SDK command timeout leaves time to return the exit code. A proxy or transport failure is a tool error. Check the data plane if creation works but file writes or commands fail.
- **Output.** The command keeps the last 4 KiB of combined test output. `pipefail` preserves the test exit status through `tail`. An empty suite yields `no_tests`. For `runner_error`, check the template's executables.
- **Network.** `allow_internet_access=False` blocks public internet access. Private destinations may still be reachable. Use [network policies](../network-policy.md) appropriate for your deployment. Keep credentials out of the guest and treat test output as untrusted data.
