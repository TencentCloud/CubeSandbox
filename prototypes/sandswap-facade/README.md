# sandswap-facade — running Sandswap sandboxes from the E2B / CubeSandbox SDK

An opt-in CubeSandbox runtime backed by
[Sandswap](https://github.com/ChaoyiHuang/sandswap): sandboxes that cost a
directory while idle and answer a command in a few milliseconds, driven by the
**unchanged** SDK. This directory contains the envd-compatible data plane
(the *facade*), a measurement harness, the Phase 0 SDK smoke test, the step-1
end-to-end acceptance test (`e2e_step1.py`) and the design document
([DESIGN.md](DESIGN.md)). Nothing here changes a default CubeSandbox path.

Two stages are validated here:

- **Phase 0** — the facade standalone against Sandswap: the unchanged Python
  SDK passes 23/23 steps (`sdk_smoke_test.py`).
- **Step 1** — the whole chain on one node, with the control-plane changes in
  Cubelet / CubeMaster / CubeAPI: SDK → CubeAPI → CubeMaster → Cubelet →
  Sandswap, including restart survival and the expected 400 refusals
  (`e2e_step1.py`). This prototype is based on the v0.8.0 release; the formal
  submission will be split per component.

## The integration in one picture

```
 SDK (unchanged)      CubeProxy (unchanged)        facade (this prototype)          Sandswap (unchanged)
┌──────────────┐  Host: 49983-<id>.<domain>  ┌──────────────────────────┐  HTTP  ┌──────────┐ gRPC ┌─────────┐ vsock ┌──────────────┐
│ commands.run │ ──────────────────────────► │ envd Connect/HTTP surface│ ─────► │ gateway  │ ───► │ sandlot │ ────► │ tinyVM: warden│
│ files.*      │   SandboxIP:49983 (facade)    │ → /agent/execute,/file   │        │ (node)   │       │ VM pool │       │ mount SandFS  │
└──────────────┘                               └──────────────────────────┘        └──────────┘       └─────────┘       │ chroot + exec │
                                                                                                                                        └──────────────┘
                                                   sandbox = a SandFS directory on the node (no VM while idle)
```

The basic scheme, in six statements:

1. **A sandbox is a directory.** `Sandbox.create()` becomes "create a SandFS"
   (an overlay of a template: four directory entries, no bytes copied);
   `kill()` becomes "delete it". No VM is booted, snapshotted or restored.
2. **A command is a request.** The gateway picks a warm tinyVM from the node
   pool, points its virtio-fs `allowed_dirs` filter at the SandFS (~0.2 ms),
   the in-VM warden bind-mounts it and runs the command `chroot`ed; about
   3 ms after the last command the VM is back in the pool.
3. **The SDK keeps talking to envd's protocol.** The facade implements the
   data-plane surface the SDKs use — `process.Process/Start` (Connect
   stream), `filesystem.Filesystem/*` (Connect unary), `GET|POST /files`,
   `/health` — and translates each call into `/agent/execute` or
   `/agent/file`.
4. **CubeProxy needs no change.** Each tinyvm sandbox gets a unique
   node-local `/32` (out of a dedicated CIDR on a dummy device) and the
   facade listens on 49983 for all of them, so CubeProxy's existing
   `SandboxIP:port` route works; no port mapping is needed. The runtime is
   named `tinyvm` in Cubelet's `runtimes` map, beside `cube` and `runc`, and
   takes the same non-cube branch as `runc` in Create/Destroy.
5. **Identity is a binding.** One Sandswap agent (API key) per sandbox; the
   facade maps `sandboxID → {sandfs_id, api_key}` and checks envd's
   `X-Access-Token` exactly like envd would.
6. **Templates are rootfs directories.** An OCI image becomes an overlay
   template with Sandswap's `template-tool import`; each sandbox gets the
   read-only base plus its own persistent `workspace/` and `home/agent/`.

## What it buys you

| | snapshot runtime (`cube`, today) | tinyvm runtime |
|---|---|---|
| create | restore a memory snapshot, < 60 ms | create a SandFS: **7.3 ms p50 / 9 ms p99** (measured here on nested KVM; a metadata operation, not VM work) |
| idle sandbox | a running VM, or paused with a resume cost and a memory volume on disk | **no VM** — the next command is a mount away |
| first command after idle | restore the memory snapshot (< 60 ms, the create path) | **cold attach ≈ 2.3 ms** (Sandswap bare-metal report; 15.5 ms on this nested-KVM host) |
| command when warm | envd in the VM (~1 ms) | **≈ 1 ms** (Sandswap report) + the facade hop (**~1.8 ms** measured) |
| density | one VM per running sandbox | one tinyVM serves 50–100 agents (Sandswap: a tool call is ~2 ms of work against seconds of LLM time; 183 reuses/s) |
| template | OCI → rootfs + memory snapshot (boot, probe, freeze; memory volumes on S3/JuiceFS) | **OCI → rootfs directory**; nothing to snapshot, store or transfer |
| E2B SDK | — | unchanged for `commands.run` and `files.*` |

Not available in this runtime (by design): PTY, stdin, incremental output,
exposed ports, pause/resume/snapshot/fork. Details, caveats and the
measurement method are in [DESIGN.md §5](DESIGN.md#5-performance-where-the-gains-come-from).

## Directory

| Path | What it is |
|---|---|
| `FEATURE_REQUEST.md` | the proposal in issue form: what Sandswap is, how the tinyvm runtime integrates, what the first step delivers, what it buys, roadmap |
| `DESIGN.md` | the full design: integration scheme, performance analysis, Phase 0 results and findings, roadmap |
| `cmd/facade` | the facade server |
| `cmd/bench` | measurement harness: create/delete, cold/warm exec, file ops, direct-vs-facade overhead |
| `sdk_smoke_test.py` | Phase 0: drives a sandbox with the **unchanged** `sdk/python` package through the facade (23 steps) |
| `e2e_step1.py` | step 1: the full chain through CubeAPI/CubeProxy — create/list/info, commands, files, 400 refusals, restart survival, cleanup |
| `internal/connect` | the slice of the Connect protocol envd clients use |
| `internal/sandswap` | gateway agent/human API client |
| `internal/facade` | request translation, binding lookup/cache, error mapping (+ a fake-gateway test suite) |

Scope and deliberate limits: bindings come from Cubelet's operation socket by
default (`-cubelet-socket`, cached; a JSON file remains as the no-Cubelet
fallback via `-bindings`); per-command cmd/args/envs/cwd are sent as Sandswap's
`argv`/`env`/`cwd` extras (direct exec, no shell; `-exec-api=shell` restores
the shell preamble for older gateways); file APIs cover
`/workspace` only (the Sandswap file API is workspace-relative); PTY, stdin,
`WatchDir` and `process.Process/*` other than `Start` are refused with HTTP
501; commands run as `bash -c` — a Sandswap sandbox is not a login session,
and the warden already provides the agent `PATH`. `-login-shell=true`
restores envd's `bash -l -c` (profile sourcing, ~9 ms more per command).

## Prerequisites

- A host with KVM and `/dev/vhost-vsock`, and a **Sandswap single-node
  deployment** (`deploy/baremetal/deploy-single-node.sh --skip-build` in the
  Sandswap repo). After a reboot re-attach vsockguard before (re)starting the
  sandlot: `bash security/vsockguard-attach.sh && systemctl restart
  sandswap-sandlot`.
- Go 1.25+; Python 3.10+ with `httpx` and `requests` for the SDK test.
- An **overlay template** in the node's Sandswap template store, prepared
  with Sandswap's own tooling (below). This prototype ships no image-import
  logic of its own; the tool must include Sandswap's `home/agent`
  template-contract fix (older tools publish a stock image without the entry
  the overlay attach needs).

## Run it

```bash
cd prototypes/sandswap-facade
mkdir -p /tmp/sandswap-facade
go build -o /tmp/sandswap-facade/facade ./cmd/facade && go build -o /tmp/sandswap-facade/bench ./cmd/bench
go test ./...

# 1. an overlay template from any OCI image (one-time, Sandswap's own tool)
docker save ubuntu:24.04 -o /tmp/sandswap-facade/ubuntu.tar
/path/to/sandswap/output/template-tool import /tmp/sandswap-facade/ubuntu.tar --name p0 --version v1 \
    --out /var/lib/sandswap/templates --group sandtmpl

# 2. the facade (the bindings file is created by the bench / the SDK test)
/tmp/sandswap-facade/facade -listen 127.0.0.1:49984 -gateway http://127.0.0.1:3000 \
    -bindings /tmp/sandswap-facade/bindings.json

# 3. measurements (Markdown on stdout)
/tmp/sandswap-facade/bench -agent http://127.0.0.1:3000 -human http://127.0.0.1:3100 \
    -facade http://127.0.0.1:49984 -bindings /tmp/sandswap-facade/bindings.json -template p0:v1

# 4. the unchanged CubeSandbox Python SDK against the facade
python3 -m venv /tmp/sandswap-facade/venv && /tmp/sandswap-facade/venv/bin/pip install httpx requests -e sdk/python
/tmp/sandswap-facade/venv/bin/python sdk_smoke_test.py --template p0:v1
```

The SDK test builds the `Sandbox` object client-side and points the SDK's
`proxy_node_ip`/`proxy_port` at the facade, which keeps the
`Host: 49983-<sandboxID>.<domain>` header — the same request shape CubeProxy
produces. Steps that must fail (timeout, path outside `/workspace`, PTY) are
asserted to fail with the expected error.

Stop the facade by PID (`pgrep -x facade`, check `/proc/<pid>/exe`); do not
`pkill -f` the pattern — it also matches the shell that runs it.

## Run the full chain (step 1)

This is the prototype deployment used for `e2e_step1.py`: a one-node
CubeSandbox **v0.8.0** installation with the patched `cubelet`, `cubemaster`
and `cube-api` binaries, plus Sandswap beside it. The patch changes Cubelet,
CubeMaster, CubeAPI and `pkgs/snapshotmode`; the facade is a node daemon in
this stage (its production home is a `cube-envd` backend).

**Cubelet** (`/usr/local/services/cubetoolbox/Cubelet/config/config.toml`):

```toml
[operation_server]
  address="/data/cubelet/cubelet-operation.sock"
  gid = 0
  uid = 0
  disable = false                      # the binding lookup uses this socket

[plugins."io.cubelet.controller.config.v1.cubelet"]
  node_labels = { "cube.io/runtime" = "tinyvm" }

[plugins."io.cubelet.cubestore.v1.cubebox"]   # keep records across restarts
  root_path = "/data/cubelet/root/cubebox-store"

[plugins."io.cubelet.internal.v1.cubebox".runtimes.tinyvm]
  runtime_type = "io.cubelet.tinyvm.v1"

[plugins."io.cubelet.internal.v1.cubebox".tinyvm]
  enabled = true
  human_url = "http://127.0.0.1:13100"
  sandbox_cidr = "198.18.0.0/16"
  device = "cube-tinyvm0"
```

**Facade** (systemd unit or foreground; its binding source is Cubelet):

```bash
sandswap-facade -listen :49983 -gateway http://127.0.0.1:13000 \
    -cubelet-socket /data/cubelet/cubelet-operation.sock \
    -login-shell=false -exec-api=argv -timing
```

`-login-shell` is off by default: the snapshot runtime is entered through
SSH/`exec` into a VM, so envd sources `/etc/profile`; a Sandswap sandbox is
not a login session and its warden already sets the agent `PATH`.
`-exec-api=argv` (the default) forwards the SDK's cmd/args/envs/cwd as
Sandswap's direct-exec vector and environment, with no shell in between;
`-exec-api=shell` keeps the older shell-string path for gateways that do not
have the exec extras.

**Template**: import once with Sandswap's tool, then register by reference:

```bash
sandswap/output/template-tool import ubuntu.tar --name p0 --version v1 \
    --out /var/lib/sandswap/templates --group sandtmpl
curl -sS -X POST http://127.0.0.1:8089/cube/template/tinyvm \
    -H 'Content-Type: application/json' \
    -d '{"request_id":"reg-1","template_id":"tpl-tinyvm-p0","sandswap_template":"p0:v1",
         "display_name":"tinyvm-p0","cpu":"500m","memory_mb":256}'
```

**End to end** (the SDK reads the usual environment):

```bash
CUBE_API_URL=http://127.0.0.1:3000 CUBE_TEMPLATE_ID=tpl-tinyvm-p0 \
CUBE_PROXY_NODE_IP=<node-ip> CUBE_PROXY_PORT_HTTP=80 \
SANDSWAP_HUMAN_URL=http://127.0.0.1:13100 \
python3 e2e_step1.py
```

The test covers create/list/get_info, commands with `envs`/`cwd` and exit
codes, file write/read/list/stat, `setTimeout`, the 400s for pause and
snapshot, survival of a Cubelet + facade restart, and delete cleanup (record,
route, node address, Sandswap agent and SandFS). The chain was also verified
against Sandswap's **v0.1.3-alpha** release artifact (the argv/env/cwd build),
deployed with `deploy/baremetal/deploy-single-node.sh --skip-build --no-tls
--pool small:2` after moving its HTTP listeners to `13000/13100/13998`. The
release deploy stops `docker.service` unless
`SANDSWAP_KEEP_CONTAINER_RUNTIME=1`; on a co-located node restart Docker and
`cube-sandbox-control.target` afterwards. Measurements for the v0.8.0
test node, the two implementation findings fixed in this change (store
`DeepCopy` and DeadGC) and the deployment-only workarounds are in
[DESIGN.md §6.5](DESIGN.md#65-step-1--the-full-chain-end-to-end).
