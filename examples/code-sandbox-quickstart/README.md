# Code Sandbox Quickstart

[中文文档](README_zh.md)

The most basic Cube Sandbox usage: create a sandbox, run Python code inside it,
and execute shell commands — all from your local machine using the E2B Python SDK.

## 1. Background

**Cube Sandbox** is a lightweight MicroVM platform fully compatible with the [E2B SDK](https://e2b.dev). Its architecture is split into two planes:

- **Control Plane**: Manages the sandbox lifecycle. Each `Sandbox.create()` call boots a new KVM MicroVM from a template snapshot in under 50ms. In the official `sandbox-code` image used in this example, the create request reaches Cubelet, which uses `cube-agent` (PID 1) inside the VM to start `envd`.
- **Data Plane**: Handles code execution through the sandbox's code interpreter, while requests such as `commands.run` and `files.read/write` are routed via CubeProxy directly to `envd` inside the sandbox. The sandbox is fully isolated with its own kernel, filesystem, and network.

When the `with` block exits, the sandbox is automatically deleted.

```text
                            User Script (E2B SDK)
                                      │
                                      ▼
        ┌─────────────────────────────┴─────────────────────────────┐
        │                                                           │
 [ 1. Control Plane ]                                     [ 2. Data Plane ]
(e.g., Sandbox.create)                       (e.g., run_code, commands.run, files.read/write)
        │                                                           │
        ▼  REST API (Port 3000)                                     ▼  WSS / HTTP
     CubeAPI                                                    CubeProxy
        │                                                           │
        ▼                                                           │
    CubeMaster                                                      │
        │                                                           │
        │                  ┌────────────────────────────────────┐   │
        ▼                  │            KVM MicroVM             │   │
     Cubelet ──────────────┼──► cube-agent ──► envd  ◄──────────┼───┘
                           │     (PID 1)         │              │
                           │                     ▼              │
                           │          Code Interpreter / envd   │
                           └────────────────────────────────────┘
```

## 2. Prerequisites

- A running Cube Sandbox deployment
- Python 3.9+ (`cubesandbox` and `e2b-code-interpreter` dependencies)

```bash
pip install -r requirements.txt
```

The example scripts use `python-dotenv` to best-effort load a `.env` file from
the current directory or the script directory. If no `.env` file exists, they
continue with the current process environment variables.

## 3. Quick Start

### Step 1 — Create the Code Template

```bash
cubemastercli tpl create-from-image \
  --image cube-sandbox-int.tencentcloudcr.com/cube-sandbox/sandbox-code:latest \
  --writable-layer-size 1G \
  --expose-port 49999 \
  --expose-port 49983 \
  --probe 49999
```

> **Image registry:** Use `cube-sandbox-int.tencentcloudcr.com/cube-sandbox/sandbox-code:latest` (recommended for international access). If you are in mainland China, use `cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/sandbox-code:latest` instead.

Note the `template_id` printed on success.

### Step 2 — Configure Environment Variables

```bash
cp .env.example .env
# edit .env and fill in E2B_API_URL and CUBE_TEMPLATE_ID
```

After that, you can run any example script directly without manually exporting
the variables first.

**Local dev outside the cluster:** If `*.cube.app` does not resolve, set
`CUBE_REMOTE_PROXY_BASE=https://<node-ip>:443` in `.env` (CubeProxy commonly
uses 443/8080/9090). `load_local_dotenv()` only loads `.env`; E2B data-plane
scripts call `ensure_dev_sidecar()` to start the sibling
[`examples/e2b-dev-sidecar/`](../e2b-dev-sidecar/) proxy and patch the
**E2B SDK** (`e2b_code_interpreter`) so its traffic is routed through the
sidecar. Requires the full repo clone; if sidecar setup fails, scripts warn
and continue. Control-plane-only scripts (e.g. `create.py`) skip the sidecar.
Scripts using the `cubesandbox` SDK in this directory (e.g. `auto-kill.py`) are
**not** patched and still need `*.cube.app` DNS or other routing outside the
cluster. `apply_create_time_envs()` uses HTTP only when the dev sidecar is
active; otherwise `/init` defaults to HTTPS (override with `CUBE_ENVD_INIT_SCHEME`
only for deployments that intentionally use plaintext HTTP). Tune per-attempt
latency with `CUBE_ENVD_INIT_ATTEMPT_TIMEOUT_S` (default `5` seconds).

Or export directly:

```bash
export E2B_API_KEY=e2b_000000
export E2B_API_URL=http://<your-node-ip>:3000
export CUBE_TEMPLATE_ID=<template-id>

# Only needed when using Cube's built-in mkcert certificate:
# export SSL_CERT_FILE=/root/.local/share/mkcert/rootCA.pem
```

### Step 3 — Run Python Code in a Sandbox

```bash
python exec_code.py
```

Expected output:

```
hello cube

Execution(Results: [], Logs: Logs(stdout: ['hello cube\n'], stderr: []), Error: None)
```

### Step 4 — Execute Shell Commands

```bash
python cmd.py
```

Expected output:

```
hello cube
```

## 4. All Examples

| Script | What it shows |
|--------|---------------|
| `exec_code.py` | `sandbox.run_code()` — execute Python code inside a sandbox |
| `cmd.py` | `sandbox.commands.run()` — execute shell commands |
| `create.py` | `sandbox.get_info()` — retrieve sandbox metadata |
| `create_with_envs.py` | `Sandbox.create(envs=...)` — pass create-time environment variables |
| `read.py` | `sandbox.files.read()` — read a file from the sandbox filesystem |
| `pause.py` | `sandbox.pause()` / `sandbox.connect()` — snapshot and restore |
| `auto-resume.py` | `lifecycle={"on_timeout": "pause", "auto_resume": True}` — let the platform pause idle sandboxes and resume them on the next request |
| `auto-kill.py` | `lifecycle={"on_timeout": "kill"}` — let the platform tear down idle sandboxes (the default — destruction is irreversible, the sandbox cannot be resumed) |
| `network_no_internet.py` | `allow_internet_access=False` — fully air-gapped sandbox |
| `network_allowlist.py` | `allow_out` — whitelist specific CIDRs, block everything else |
| `network_denylist.py` | `deny_out` — block specific CIDRs, allow the rest |
| `restrict_public_access.py` | `network={"allow_public_traffic": False}` — require a per-sandbox token on every public-URL request |
| `sandbox-in-sandbox.py` | Control plane — inside sandbox A, use the `cubesandbox` SDK to `Sandbox.connect()` to sandbox B and run commands |
| `sandbox-curl-sandbox.py` | Data plane — start an HTTP service in sandbox B, then `curl` it from sandbox A via CubeProxy Host routing |
| `sandbox-port-mapping.py` | Host port mapping — `curl` B's service from sandbox A via the node-level `hostIP:hostPort` DNAT (template `--expose-port`) |

### exec_code.py — Run Python Code

```python
with Sandbox.create(template=template_id) as sandbox:
    sandbox.run_code(python_code, on_stdout=lambda line: print(line))
```

### cmd.py — Shell Commands

```python
with Sandbox.create(template=template_id) as sandbox:
    result = sandbox.commands.run("echo hello cube")
    print(result.stdout)
```

### Create-Time Environment Variables

You can pass environment variables when creating a sandbox. They are then
available to subsequent command execution in that sandbox:

```python
python create_with_envs.py
```

Expected output:

```text
session is user-session-test
```

### pause.py — Pause & Resume

Snapshot a running sandbox to free compute resources, then restore it later:

```python
with Sandbox.create(template=template_id) as sandbox:
    sandbox.pause()       # save memory snapshot, release VM
    time.sleep(3)
    sandbox.connect()     # restore snapshot, resume execution
    print(sandbox.get_info())
```

### auto-resume.py — Auto Pause & Auto Resume

Like `pause.py`, but the platform handles the pause/resume cycle on its own.
The `lifecycle` argument mirrors the e2b SDK
([reference](https://e2b.dev/docs/sandbox/auto-resume)) — set
`on_timeout="pause"` to opt into idle-timeout pausing and `auto_resume=True`
so the next request automatically wakes the sandbox up:

```python
sandbox = Sandbox.create(
    template=template_id,
    timeout=30,             # seconds without inbound sandbox traffic
    lifecycle={"on_timeout": "pause", "auto_resume": True},
)
sandbox.run_code("print('first call')")
# Poll only the control plane. The full demo also bounds this wait.
while sandbox.get_info().get("state") != "paused":
    time.sleep(1)
sandbox.run_code("print('back from a transparent resume')")
sandbox.kill()
```

### auto-kill.py — Auto Kill on Idle Timeout

The destructive twin of `auto-resume.py`. Setting `on_timeout="kill"` (also the
default when no `lifecycle` is passed) tells the platform to tear the sandbox
down once it idles past `timeout` — no snapshot is kept, the next request
fails fast with **502 "The sandbox was not found"**:

```python
sandbox = Sandbox.create(
    template=template_id,
    timeout=30,             # seconds without inbound sandbox traffic
    lifecycle={"on_timeout": "kill"},
)
sandbox.run_code("print('first call')")
while any(s.get("sandboxID") == sandbox.sandbox_id for s in Sandbox.list()):
    time.sleep(1)
try:
    sandbox.run_code("print('should never run')")
except Exception as exc:
    print(f"sandbox is gone: {exc!r}")  # destruction is final
```

The TUI version of this demo additionally cross-checks `Sandbox.list()` and
spawns a control sandbox to rule out cluster-wide failures.

### Network Policies

```bash
# Fully air-gapped
python network_no_internet.py

# Whitelist: only allow specific CIDRs
python network_allowlist.py

# Denylist: block specific CIDRs, allow the rest
python network_denylist.py
```

### restrict_public_access.py — Require a Token on Every Public-URL Request

By default a sandbox's public URL is reachable by anyone who knows it. For
sensitive workloads, set `network={"allow_public_traffic": False}` at create
time. CubeMaster issues a per-sandbox `traffic_access_token`; CubeProxy then
rejects every request that doesn't carry it in either of these headers
([reference](https://e2b.dev/docs/network/restrict-public-access)):

- `e2b-traffic-access-token` (E2B-compatible)
- `cube-traffic-access-token` (CubeSandbox-native alias)

```python
sandbox = Sandbox.create(
    template=template_id,
    network={"allow_public_traffic": False},
)
url = f"http://{sandbox.get_host(80)}/"

# Without the token → 403
requests.get(url)

# With the token → 200
requests.get(url, headers={"e2b-traffic-access-token": sandbox.traffic_access_token})
```

### Sandbox-to-Sandbox Access

These scripts demonstrate how one sandbox talks to another. They create
sandboxes A and B, then reach B from inside A — through the **control plane**
(SDK), through **CubeProxy** (Host-header routing), and through the
**node host-port mapping** (eBPF DNAT). For the mechanics of each option,
how to choose, and the prerequisites and limits (egress policy,
`allow_public_traffic` token, endpoint lifecycle), see the
[sandbox-to-sandbox guide](../../docs/guide/sandbox-to-sandbox.md).

```text
sandbox-in-sandbox.py (control plane / SDK)

  local script                sandbox A                    sandbox B
      │                     ┌────────────────┐          ┌──────────────┐
      ├─ Sandbox.create ───►│ pip install    │          │              │
      ├─ Sandbox.create ────┼───────────────►│          │              │
      │                     │ cubesandbox    │ connect  │              │
      │                     │ Sandbox.connect├─────────►│ commands.run │
      │                     └────────────────┘          └──────────────┘
      │                          │ CubeAPI :3000 (create/connect)
      │                          │ CubeProxy :80  (commands.run → envd)

sandbox-curl-sandbox.py (data plane / HTTP)

  sandbox A ── curl ──► CubeProxy :80 ── Host: <port>-<sandboxID-B>.cube.app ──► service in B
```

Script-specific environment variables:

- `CUBE_INNER_API_URL` / `CUBE_PROXY_NODE_IP` — CubeAPI / CubeProxy addresses
  as seen from inside the sandbox. By default a loopback host from `.env` is
  rewritten to the node's egress IP (`127.0.0.1` inside a sandbox points at
  the sandbox itself).
- `CUBE_PIP_INDEX_URL` — pip index used by `sandbox-in-sandbox.py` inside A
  (e.g. an internal mirror). Note pip runs inside the sandbox, so the guest
  DNS must resolve the index host — guest DNS comes from the template's
  `--dns` or the cubelet `default_dns_servers`; rebuild the template with
  `--dns` if the default public resolver is unreachable in your lab.
- `CUBE_SERVICE_PORT` — service port for `sandbox-port-mapping.py`
  (default 8080). The service port of both curl-based scripts must be
  declared in the template's `--expose-port` (`sandbox-curl-sandbox.py`
  always uses 8080).
- `sandbox-port-mapping.py` needs the deployment to set
  `CUBE_API_ALLOW_GET_HOST_PORT=true` (Helm: `controlPlane.api.allowGetHostPort`);
  it is off by default and the endpoint lookup then fails with 403.
- `allow_public_traffic=False` on B works too — the curl example forwards
  B's `traffic_access_token` automatically.

```bash
# A installs the cubesandbox SDK, connects to B, runs a command there
python sandbox-in-sandbox.py

# B serves HTTP on :8080, A curls it through CubeProxy
python sandbox-curl-sandbox.py

# B serves HTTP on an exposed port, A curls the node's hostIP:hostPort mapping
python sandbox-port-mapping.py
```

Expected output of `sandbox-in-sandbox.py`:

```text
[outer] sandbox A: 6d8a025c...  sandbox B: 1b26d1bb...
[inner] connecting to sandbox B: 1b26d1bb...
hello-from-B
```

Expected output of `sandbox-curl-sandbox.py`:

```text
[outer] service host: 8080-23af3202....cube.app
[inner:A] curl -sS --fail --resolve 8080-23af3202....cube.app:80:<node-ip> http://...
hello-from-B-service
[outer] OK: sandbox A reached the service in sandbox B
```

Expected output of `sandbox-port-mapping.py`:

```text
[outer] B exposed endpoint (host port mapping): 9.135.152.214:20006
[inner:A] curl -sS --fail --max-time 10 http://9.135.152.214:20006/
hello-from-B-portmapping
[outer] OK: sandbox A reached B via the node host-port mapping
```

## 5. Troubleshooting

| Symptom | Likely Cause | Fix |
|---------|-------------|-----|
| `SSL: CERTIFICATE_VERIFY_FAILED` | HTTPS without CA cert | Set `SSL_CERT_FILE=/root/.local/share/mkcert/rootCA.pem` |
| `Template not found` | Wrong template ID | Re-run `cubemastercli tpl list` |
| `Connection refused` | CubeAPI not reachable | Check `E2B_API_URL` and port 3000 |
| `Sandbox timeout` | Sandbox exceeded its TTL | Increase `timeout` in `Sandbox.create()` |
| `create_with_envs.py` prints `session is ` with no value | cubebox/VNC templates may drop create-time envs | Example best-effort calls `apply_create_time_envs()` (warn-only on failure); use `commands.run(..., envs={...})` if needed |
| `CUBE_REMOTE_PROXY_BASE` set but sidecar inactive | Partial repo copy or sidecar setup failed | Use full repo; check warnings. Control-plane scripts still run; data-plane needs sidecar or DNS |

## 6. Directory Structure

```
code-sandbox-quickstart/
├── README.md                  # English documentation (this file)
├── README_zh.md               # Chinese documentation
├── exec_code.py               # Run Python code inside a sandbox
├── cmd.py                     # Execute shell commands
├── create.py                  # Create sandbox and inspect metadata
├── create_with_envs.py        # Create sandbox with create-time env vars
├── env_utils.py               # Shared .env loader helper
├── read.py                    # Read files from the sandbox filesystem
├── pause.py                   # Pause and resume a sandbox
├── auto-resume.py             # Auto-pause / auto-resume on idle timeout
├── auto-kill.py               # Auto-kill on idle timeout (destruction is final)
├── network_no_internet.py     # Fully air-gapped sandbox
├── network_allowlist.py       # Outbound CIDR allowlist
├── network_denylist.py        # Outbound CIDR denylist
├── restrict_public_access.py  # Token-gated public URL access
├── sandbox-in-sandbox.py      # Sandbox A uses the SDK to run commands in B
├── sandbox-curl-sandbox.py    # Sandbox A curls an HTTP service in B
├── sandbox-port-mapping.py    # Sandbox A curls B via node hostIP:hostPort DNAT
├── requirements.txt           # Python dependencies
└── .env.example               # Environment variable template
```
