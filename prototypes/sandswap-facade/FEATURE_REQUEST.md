# [Feature Request] Add a tinyVM runtime: ~2.3 ms overhead per tool call

## Summary

An AI agent's work between model calls is tiny: in a
[recorded bare-metal Claude Code run](https://github.com/ChaoyiHuang/sandswap/blob/main/examples/claude-code/README.md#step-9--see-where-the-time-went),
reading or writing a Python source file took 1.1–1.3 ms, while the shortest of
its seven LLM calls took 2.03 s. Restoring a microVM to run such a command takes
50–500 ms — tens to hundreds of times the work itself — so both the wait and the
resources held for it are wasted. This proposal adds an opt-in runtime,
**`tinyvm`**, backed by [Sandswap](https://github.com/ChaoyiHuang/sandswap): the
E2B / CubeSandbox SDKs are unchanged (a small facade keeps envd's protocol),
CubeProxy is untouched, and cluster semantics come from CubeMaster's existing
ownership machinery. That makes `tinyvm` a serverless tier beside today's
snapshot runtime: same control plane, same SDK, a different cost and latency
profile, chosen per template.

The step-1 prototype runs that chain end to end on a single node: the
**unchanged** Python SDK → CubeAPI → CubeMaster → Cubelet → Sandswap, with a
node daemon answering envd's protocol. The code is based on current main
(`18740fd2`); it was verified by backporting the same change onto the v0.8.0
release binaries. The formal submission will be split per component.

**No login shell.** A Sandswap sandbox is not a login session: its warden
already provides the agent environment (`PATH` includes
`/home/agent/.local/bin`, `/home/agent/bin`, `/usr/bin`, ...), so the facade
drops envd's @@4@ by default (`-login-shell=true` restores envd parity).

## 1. What Sandswap is

Sandswap is a compute-and-disk decoupled tinyVM architecture built for AI
agents. The tinyVM is pure compute — a custom hardened guest kernel and a PID 1
warden, with zero baked-in rootfs. The disk is the agent's own rootfs directory
(**SandFS**), mounted on demand through virtio-fs allow-dirs (~0.96 ms warm,
~2.3 ms cold), so files and `pip`/`apt` installs persist. Nothing is baked into
the VM, so there is no boot, no image pull and no
snapshot/suspend/resume/restore; once a sandbox is idle past a configurable
threshold (down to @@4@) its SandFS swaps out asynchronously off the response
path (~3 ms), scrubbing state for the next agent. One tinyVM therefore serves
many sandboxes, and an idle sandbox holds no compute.

In a
[recorded bare-metal run](https://github.com/ChaoyiHuang/sandswap/blob/main/examples/claude-code/README.md#step-9--see-where-the-time-went),
Claude Code completed a coding task entirely inside a Sandswap sandbox: with its
local shell and file tools denied, every tool call went Claude Code → MCP →
gateway → a tinyVM mounted with the agent's SandFS → back to the model.
**Sandswap's own overhead averaged 1.37 ms per tool call (8.2 ms across its
@@3andbox tool calls); that is the overhead column only, not the tool-call
latency.** The turn took 54.6 s over seven LLM calls, of which 54.3 s was the
model; the six tool calls that reached the sandbox took 276 ms in total —
217.5 ms was the commands actually executing, 8.2 ms was Sandswap's own
overhead, about 38 ms was the client's per-call MCP connection (a kept-alive
connection cuts this to @@10@), and @@11@ was one call the analyzer does not
split. A sandbox held per agent would have had work to do for **@@12@** of that
turn.

Sharing one tinyVM is safe: the hardened guest kernel, the PID 1 warden, a
purpose-built VMM and host defenses enforce a four-layer isolation that matches
or exceeds traditional VMs
([isolation and swap](https://github.com/ChaoyiHuang/sandswap/blob/main/docs/how-it-works/isolation-and-swap.md)).

## 2. How the tinyVM runtime integrates

Three principles keep the change additive: the **SDK is not touched** (a facade
keeps envd's protocol and translates it to Sandswap's HTTP API), **CubeProxy is
not touched** (each tinyvm sandbox gets its own node-local address and the
facade listens on envd's port for every one of them, so the existing
`SandboxIP:port` path works unchanged), and **no new state store is added**
(Sandswap runs in single-node mode per node; CubeMaster remains the only cluster
authority).

**What changes where.** The control-plane additions live inside existing
binaries (Cubelet, CubeMaster, CubeAPI). The data plane is a node daemon in this
stage — its production home is a `cube-envd` backend — and Sandswap's two
daemons are deployed beside them, unmodified.

| Component | Change |
|---|---|
| **Cubelet** (existing process) | a `runtimes.tinyvm` entry beside `cube` and `runc` (its type deliberately lacks the `io.containerd.cube` prefix) and a `tinyvm` handler on the same non-cube branch as `runc`: create/destroy call the node's Sandswap gateway instead of spawning a containerd container, and the record keeps the `{sandfs_id, agent_id, api_key}` binding. The handler gives each sandbox a unique node-local `/32` on a dummy device and reports it as `sandboxIP`; no port mapping is reported. A small operation-socket endpoint answers `GET /tinyvm/binding/{id}` |
| **sandswap-facade** (node daemon, prototype; production home: a `tinyvm` backend of `cube-envd`) | serves envd's data-plane API and translates it to the Sandswap gateway's agent API; resolves the binding once per sandbox over Cubelet's Unix socket, then caches it |
| **CubeMaster** (existing) | the create path recognises a tinyvm template and skips snapshot-replica locality and binding; a mandatory `runtime_offered` guard keeps tinyvm requests only on nodes labelled `cube.io/runtime=tinyvm`; capability gating turns unsupported create/lifecycle requests into 400s; `POST /cube/template/tinyvm` registers a Sandswap template by reference |
| **CubeAPI** (existing) | unchanged in the prototype except one line of error contract: the new `snapshot_tinyvm_unsupported` stable identifier is classified as a client error, so a snapshot of a tinyvm sandbox answers 400, not 500 |
| **sandswap-gateway**, **sandswap-sandlot** | None: Sandswap's own processes in single-node mode: the gateway holds identity, the SandFS registry and the lease and exposes the human and agent HTTP APIs; the sandlot owns the tinyVM pool and the SandFS swap |
| **storage** | none: Local / shared filesystems |

```
┌───────────────────────────────────── node ───────────────────────────────────┐
│                                                                              │
│  ┌─────────────────────────────────┐   ┌─────────────────────────────────┐   │
│  │ Cubelet (existing process)      │   │ sandswap-facade                 │   │
│  │ + tinyvm handler      (new)     │   │ (node daemon; prototype)        │   │
│  │   control plane: create/destroy │   │   data plane: commands and files│   │
│  │   binding over Unix socket      │   │   production home: cube-envd    │   │
│  └───────────────┬─────────────────┘   └───────────────┬─────────────────┘   │
│                  │                                     │                     │
│                  ▼                                     ▼                     │
│           ┌ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ┐              │
│           ┆                 sandswap-gateway                  ┆              │
│           ┆                         │                         ┆              │
│           ┆                 sandswap-sandlot                  ┆              │
│           └ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ┘              │
│                                     │                                        │
│                                     ▼                                        │
│                      ┌ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ┐                         │
│                      ┆ Local / shared filesystems  ┆                         │
│                      └ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ┘                         │
│                                                                              │
└──────────────────────────────────────────────────────────────────────────────┘
```

**Flows.** Create: CubeMaster → Cubelet `create` (runtime `tinyvm`) → the
handler creates an agent and a SandFS, records the binding, and assigns the
sandbox a unique node-local `/32` (reported as the sandbox address) so CubeProxy
can dial it; the facade listens on 49983 for every such address, and no port
mapping is needed on the sandbox's own node. Run: SDK → CubeProxy →
`SandboxIP:49983` → facade (binding looked up once over Cubelet's Unix socket,
then cached) → `/agent/execute` → a pooled tinyVM. Destroy: the handler deletes
the SandFS and the agent and releases the address. About @@5@ after the last
command (the default; configurable down to @@6@) the gateway unmounts
asynchronously and the VM returns to the pool.

**Multi-node and networking.** Each node runs its own Sandswap instance. A
cross-node move reuses CubeMaster's ownership epochs and `relocate` — old node
unmounts and drops the binding, new node creates it, the first command mounts
the same SandFS on shared storage — so Sandswap's distributed mode (etcd,
sandns) is never needed. A tinyVM's TAP belongs to the VM, not to a sandbox, so
step 1 uses Sandswap's own networking (bridge, NAT, and its nftables baseline)
and CubeAPI **rejects** `network` on tinyvm templates; step 2 wires per-sandbox
policy through Sandswap's
[egress-enabler contract](https://github.com/ChaoyiHuang/sandswap/blob/main/docs/how-it-works/egress-enabler.md),
with CubeVS resolving the sandbox from the per-mount identity binding.

## 3. What the first step delivers

What works in the tinyvm runtime:

| SDK / API | tinyvm runtime |
|---|---|
| `create`, `kill`, `list`, `get_info`, `metadata`, `setTimeout` | unchanged |
| `commands.run` (sync) | ✓ real exit code, separate stdout/stderr, `envs`, `cwd`, timeout |
| `files.*` | ✓ under `/workspace` |
| `pause` / `resume` / `snapshot` / `fork` / `rollback` | not available (400) — no memory state |
| ports, `pty`, `stdin`, streaming, `volumeMounts`, `auto_pause` | not available (400/501); output at completion |
| per-sandbox network policy | not available until step 2 (create with `network` → 400) |

The step-1 prototype in `prototypes/sandswap-facade/` wires the whole chain on
one node: the **unchanged** Python SDK → CubeAPI → CubeMaster → Cubelet →
Sandswap. `e2e_step1.py` asserts create/list/get_info, commands with `envs` and
`cwd`, exit codes, file write/read/list/stat, `setTimeout`, the 400 refusals for
pause and snapshot, survival of a Cubelet + facade restart, and that delete
removes the Sandswap agent, the SandFS and the address. All steps pass on the
v0.8.0 release with the patched Cubelet/CubeMaster, and against Sandswap's
v0.1.3-alpha release artifact. The standalone data-plane measurements and
findings remain in `prototypes/sandswap-facade/DESIGN.md`.

## 4. What it buys

| | snapshot runtime (`cube`) | tinyvm runtime |
|---|---|---|
| create | restore a memory snapshot, < 60 ms | create a directory: **7 ms p50** (prototype, nested KVM) |
| idle sandbox | a running VM, or a paused one with a memory volume on disk | **no VM, no memory, no CPU** |
| first command after idle | memory-snapshot restore (the create path) | **~2.3 ms** mount into an already-running VM |
| density | one VM per running sandbox | ideally up to **~183 reuses per second per tinyVM** |
| template | OCI → rootfs + memory snapshot (boot, probe, freeze) | **OCI → rootfs directory** (`template-tool import`), registered by reference |

**Integration result, measured under nested virtualization.** All figures in
this section are nested-virtualization measurements (GCP, 4 vCPU, nested KVM);
Sandswap's benchmark report puts bare-metal KVM at ~3–4× lower latency, so these
nested times are roughly 3–4× the bare-metal times. CubeSandbox ran the full
chain against Sandswap's v0.1.3-alpha release artifact: both the ubuntu and slim
templates pass `e2e_step1.py`.

From the SDK, end to end, `commands.run("true")` is **17.7 ms p50 on the ubuntu
template and 17.4 ms on the slim busybox+bash template**. Of each, Sandswap
(gateway + warden) accounts for ~16.3–17.1 ms and the CubeProxy + facade + SDK
hop for ~1 ms. Almost all of Sandswap's share is the shell the E2B SDK asks for:
`["/bin/bash","-c","true"]` costs 14.9 ms of warden time on ubuntu and 14.2 ms
on the slim template, plus ~2 ms of gateway/dispatch. The same `true` costs far
less with a lighter shell: `/bin/sh -c true` is 9.0 ms of warden time on ubuntu
(its `/bin/sh` is dash + libc) and 2.7 ms on the slim template (static busybox
@@14); a pure flat busybox template, which has no bash and therefore cannot
serve `commands.run`, spends 4.3 ms on `sh -c true`. E2B's `commands.run`
hardcodes `/bin/bash -l -c` — the slowest shell mode; the facade already drops
@@20, but bash remains. An agent is perfectly capable of writing POSIX @@21/dash
scripts, so a CubeSandbox command path that lets it ask for @@22 (or a bashless
template with explicit POSIX semantics) would remove the ~6–@@23@ bash premium.

## 5. Roadmap

| Step | Scope |
|---|---|
| **1 — prototype, single node (done)** | the standalone data plane (facade, measurement harness, SDK smoke test) and the full chain (SDK → CubeAPI → CubeMaster → Cubelet → Sandswap): `runtimes.tinyvm` + the Cubelet handler (unique sandbox address, binding over the operation socket); facade as a node daemon (the `cube-envd` backend is the follow-up); tinyvm templates registered by reference; `runtime_offered` guard and capability gating; deploy config; end-to-end check `e2e_step1.py`. Based on current main; verified by backporting onto v0.8.0. The formal submission splits it per component |
| **2 — network and egress security** | Sandswap `external` network backend; CubeVS resolves the sandbox from the egress-enabler binding; CubeEgress L7 policy and credential injection |
| **3 — cluster** | cross-node re-pinning through CubeMaster's ownership epochs; SandFS on shared storage; pool-aware scheduling; fencing window aligned with Sandswap's |
| **4 — pinned mode and features** | features like SandFS incremental snapshot, command execution hook, etc. |

**Follow-up — the shell path.** What remains is the SDK: it always asks for
`/bin/bash`, so GNU bash startup (~14 ms on this nested virt host) is the floor;
a CubeSandbox POSIX/direct-@@2@ command path (or a bashless template with
explicit POSIX semantics) is the next lever, rather than standardizing on E2B's
bash.

## Alternatives considered

- **Sandswap's VMM under CubeShim** — pins a tinyVM per sandbox (time-sharing
  lost) or breaks every envd feature that assumes a long-lived VM.
- **Sandswap's distributed mode (etcd + sandns)** — adds a second state store
  and a second ownership truth for no measurable latency gain (Sandswap measures
  distributed within ~0.2 ms of single-node); CubeMaster already owns
  scheduling, relocation and fencing.
- **Status quo: one VM per sandbox** — correct for long-lived, interactive
  sandboxes (PTY, ports, streaming); the tinyvm runtime is an opt-in tier beside
  it, not a replacement.

## Notes

- **Host prerequisites** are Sandswap's: x86_64, KVM, `/dev/vhost-vsock`, kernel
  ≥ 5.10, the `bpf` LSM.
- **Stated limits:** 1 MiB stdout/stderr per exec; sync commands capped at
  180 s. The SDKs expose no `commands.run(background=True)` entry, so longer
  work must be chunked by the caller.
- **Release verification:** the chain was exercised against Sandswap's
  v0.1.3-alpha release artifact (the argv/env/cwd build) and passes on both
  templates; the measurements in this document are nested-virtualization data.
- **More:** <https://github.com/ChaoyiHuang/sandswap> (architecture, isolation,
  benchmarks, egress-enabler contract); prototype and full design in
  `prototypes/sandswap-facade/`.
