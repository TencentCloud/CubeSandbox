---
name: cubesandbox-sdk
description: >
  Create and control CubeSandbox MicroVMs with the official cubesandbox Python
  SDK (run_code, commands, files, pause/resume, volumes, network policy, MCP
  gateway). Use when writing agent code against CubeAPI, migrating from E2B,
  or debugging sandbox lifecycle and connectivity.
---

# CubeSandbox Python SDK

Official package: `cubesandbox` (`sdk/python/`, PyPI `cubesandbox`). Docs:
`sdk/python/README.md` and `docs/guide/tutorials/sdk/python.md`. Node and Go
SDKs live under `sdk/node` and `sdk/go`.

## Install and configure

```bash
pip install cubesandbox

export CUBE_API_URL=http://<cubeapi-host>:3000   # default http://127.0.0.1:3000
export CUBE_TEMPLATE_ID=<template-id-or-alias>
export CUBE_PROXY_NODE_IP=<cubeproxy-node-ip>    # when *.cube.app cannot resolve
# optional: CUBE_API_KEY, CUBE_SANDBOX_DOMAIN (default cube.app),
#           CUBE_PROXY_PORT_HTTP (default 80), CUBE_MCP_TEMPLATE_ID (default mcp-gateway)
```

```python
from cubesandbox import Config, Sandbox

config = Config(
    api_url="http://127.0.0.1:3000",
    template_id="<your-template-id>",
    proxy_node_ip="<your-cubeproxy-node-ip>",
)
with Sandbox.create(config=config) as sandbox:
    print(sandbox.run_code("1 + 1").text)
```

Do **not** invent `E2B_API_URL` for this SDK — that env var is for the
third-party `e2b-code-interpreter` client pointed at CubeAPI. The official
SDK reads `CUBE_*` only (`sdk/python/cubesandbox/_config.py`).

## Code, commands, files

```python
from cubesandbox import Sandbox

with Sandbox.create() as sb:
    result = sb.run_code('print("hello")')
    print(result.logs.stdout)

    print(sb.commands.run("uname -a").stdout)

    sb.files.write("/tmp/hello.txt", "Hello, world!")
    print(sb.files.read("/tmp/hello.txt"))
    png = sb.files.read("/tmp/chart.png", format="bytes")
```

Variables persist across `run_code` calls for the life of the sandbox. Prefer
the `with Sandbox.create(...)` context manager so the sandbox is destroyed on
exit; otherwise call `sandbox.kill()`.

## Pause, resume, fork, snapshots

```python
sb = Sandbox.create()
sb.pause()                              # wait=True, timeout=30 by default
sb2 = Sandbox.connect(sb.sandbox_id)    # resumes a paused sandbox

forks = sb.fork(count=3)                # 1..100; list[Sandbox | Exception]
# sb.create_snapshot(...), rollback, clone — see docs/guide/snapshot-rollback-clone.md
# (Sandbox.create_snapshot / rollback / clone in sdk/python/cubesandbox/sandbox.py)
```

## Network policy

```python
# Block egress
Sandbox.create(allow_internet_access=False)

# L3/L4 allow / deny plus optional L7 rules
from cubesandbox import Sandbox, Rule, Match, Action, Inject

with Sandbox.create(
    network={
        "allow_out": ["172.67.0.0/16"],
        "rules": [
            Rule(
                name="api",
                match=Match(scheme="https", host="api.example.com", method=["POST"]),
                action=Action(allow=True, audit="metadata"),
            ),
        ],
    },
) as sb:
    ...
```

E2B-shaped host transforms are also accepted under `network["rules"]` as a
host-keyed dict; do not mix typed `Rule` lists and the host-keyed dict in one
`create` call. `allow_out` must still grant the host.

## Host mounts and volumes

```python
import json
from cubesandbox import Sandbox, Volume, VolumeMount

mounts = json.dumps([{"hostPath": "/data/shared", "mountPath": "/mnt/data"}])
with Sandbox.create(metadata={"host-mount": mounts}) as sb:
    ...

vol = Volume.create("my-data")
with Sandbox.create(volume_mounts={"/workspace": vol}) as sb:
    sb.files.write("/workspace/note.txt", "persisted!")
with Sandbox.create(volume_mounts={"/dataset": VolumeMount(vol, read_only=True)}) as sb:
    ...
```

`hostPath` is resolved on the scheduled Cubelet. The host path must be
allowlisted in CubeMaster (`extra_conf.allowed_host_mount_prefixes`).

## MCP gateway (preview)

Needs a template that ships `mcp-gateway` (alias `mcp-gateway` by default):

```python
sb = Sandbox.create(mcp={"duckduckgo": {}, "arxiv": {"storagePath": "/tmp/papers"}})
url = sb.get_mcp_url()
token = sb.get_mcp_token()  # Authorization: Bearer <token>
```

See `docs/guide/mcp-gateway.md` and `examples/mcp-gateway/`.

## Connectivity tips

- Control plane: HTTP to `CUBE_API_URL` (CubeAPI, typically `:3000`).
- Data plane: SDK talks to sandbox domains via CubeProxy; set
  `CUBE_PROXY_NODE_IP` when DNS for `*.cube.app` is unavailable.
- Sending `CUBE_API_KEY` over plain HTTP to a non-loopback host triggers a
  warning; prefer HTTPS for remote API keys.
