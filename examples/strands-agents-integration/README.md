# Strands Agents + CubeSandbox

[中文](README_zh.md) · [Integration guide](../../docs/guide/integrations/strands-agents.md)

Give a Strands agent a tool for testing Python code. A new Cube sandbox receives
`solution.py` and `test_solution.py` for each call. The host never imports those files.

## Offline check

Run the following from this directory with Python 3.11+.

```bash
python3 -m venv .venv
source .venv/bin/activate
python -m pip install ../../sdk/python -r requirements.txt
python -m unittest -v
```

This checks the Strands tool registration, result handling and cleanup using
a mocked Cube sandbox. It needs neither a server nor model credentials.

## Live demo

Use a [running deployment](../../docs/guide/quickstart.md) and a ready template
with Python 3, Bash, GNU `timeout` and `tail`. Set these values for your deployment.

```bash
export CUBE_API_URL=http://127.0.0.1:3000
export CUBE_TEMPLATE_ID=your-template-id
python demo.py
```

If wildcard DNS is unavailable, also set `CUBE_PROXY_NODE_IP` and, if necessary,
`CUBE_PROXY_PORT_HTTP`. Supply `CUBE_API_KEY` only if the deployment requires it.
Keep secrets on the client. Use a trusted network for the sandbox data plane.

The fixed inputs cover a rounding bug, the corrected solution and a slow
implementation. Look for `failed (exit 1)`, `passed (exit 0)` and
`timed_out (exit 124)` in that order. Each call requests sandbox deletion
before returning. The demo exits with zero when all three checks match.

For model-generated inputs, configure Amazon Bedrock on the client and run
`python demo.py --agent`. This optional path can incur inference charges.
