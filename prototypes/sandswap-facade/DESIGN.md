# Sandswap as a CubeSandbox runtime — design, performance and step-1 results

Status: **proposal for discussion**, with a working **step-1 prototype**.
Nothing here changes a default CubeSandbox path. The code in this directory is
the data plane and the acceptance test; the control-plane changes live in
Cubelet / CubeMaster / CubeAPI behind opt-in configuration. Phase 0 validated
the data plane standalone; step 1 runs the full chain — unchanged SDK →
CubeAPI → CubeMaster → Cubelet → Sandswap — on one node and is exercised by
`e2e_step1.py`. The short form, written as a feature request, is
[FEATURE_REQUEST.md](FEATURE_REQUEST.md).

The code is based on current **main** (`18740fd2`); it was verified by
backporting the same change onto the **v0.8.0 release** binaries (the patched
`cubelet`, `cubemaster` and `cube-api` replace the release binaries on the
test node). The formal submission will be split per component. Local workarounds used to
stand up the test node (XFS loopback for `/data`, raised disk guard, a store
root path, an installer bpffs check fix) are listed in §6.5 and are not part
of the proposed change.

## 1. Summary

Sandswap decouples compute from disk: a sandbox is a persistent directory
(**SandFS**) and a pool of warm KVM tinyVMs is time-shared across sandboxes.
CubeSandbox gains a second, opt-in runtime kind for that model — selected per
template, driven by the same E2B-compatible SDK and the same control plane —
in which:

- `Sandbox.create()` is a metadata operation (**7.3 ms p50** measured here)
  instead of a VM restore,
- an idle sandbox holds **no VM at all** instead of a running or paused one,
- the first command after any idle period is a mount (**~2 ms** on bare metal
  per Sandswap's report) instead of a memory-snapshot restore,
- templates are **plain rootfs directories** instead of rootfs + memory
  snapshots,

while PTY, stdin, streaming output and exposed ports are not available in
this kind (they stay available in the snapshot runtime).

The whole integration is a thin **facade** — about 1,600 lines of Go (the
server and its two support packages) on top of Sandswap's HTTP API — plus
about 2,200 lines of opt-in control-plane changes in Cubelet, CubeMaster,
CubeAPI and the shared constants/error contracts. CubeProxy is unchanged. The
unchanged Python SDK passes 23/23 Phase 0 steps through the standalone facade,
and the step-1 chain (SDK → CubeAPI → CubeMaster → Cubelet → Sandswap) passes
the end-to-end acceptance test in §6.5.

## 2. What Sandswap is, in one paragraph

[Sandswap](https://github.com/ChaoyiHuang/sandswap) gives every agent a
hardware-isolated tinyVM with a persistent per-agent filesystem. Each tinyVM
is a hardened kernel plus `warden` as PID 1 and **no rootfs**; the agent's
files live in a SandFS directory on node storage. Running a command mounts
that directory into an idle pooled tinyVM through a virtio-fs `allowed_dirs`
filter swap (~0.2 ms) plus a guest bind mount, runs the command `chroot`ed,
and returns the VM to the pool ~3 ms after the last command (the sticky
window). Isolation across tenants on one VM is a four-layer design (warden and
kernel, VMM-level `allowed_dirs` filter, sandlot's swap discipline, host
identities) with a complete clearing chain between tenants — see Sandswap's
[Isolation and Swap](https://github.com/ChaoyiHuang/sandswap/blob/main/docs/how-it-works/isolation-and-swap.md).
There is no boot, no memory snapshot, no pause/resume.

## 3. The basic integration scheme

### 3.1 Principles

1. **Do not touch the SDK.** The data plane keeps envd's protocol; a facade
   translates it.
2. **Do not touch CubeProxy.** Its existing per-sandbox port map routes the
   envd port to the facade.
3. **Do not swap the VMM.** Putting `sandvmm` under CubeShim would pin one
   tinyVM per sandbox (losing time-sharing) or break every envd feature.
   Sandswap is a different *kind* of sandbox, selected by the template.
4. **Single-node Sandswap first.** One gateway + one sandlot per compute node,
   no etcd, no sandns: no new state store, the same scheduling model
   (CubeMaster picks the node, Cubelet lands the sandbox there), opt-in per
   template, every default path untouched. Cluster semantics are added
   through CubeMaster itself (§3.7), never through a central gateway.

### 3.2 Components — what is added, what is reused

| Component | Status | Role in the integration |
|---|---|---|
| `sandswap-gateway` (single-node mode) | added, per node, systemd | identity, SandFS registry, sticky lease, picks the tinyVM; human API (`:3100`) for create/delete, agent API (`:3000`) for execute/file (moved to `:13100`/`:13000` on the test node to avoid CubeSandbox's ports) |
| `sandswap-sandlot` (`-roles exec,prov`) | added, per node, dedicated uid | the tinyVM pool, SandFS swap in/out, volume and template storage |
| `sandswap-facade` | **step-1 node daemon** (production home: a `tinyvm` backend in `cube-envd`) | envd-compatible data plane over the gateway's agent API; binding resolved once per sandbox over Cubelet's operation socket, then cached |
| Cubelet | reused: a `runtimes.tinyvm` entry and a `tinyvm` handler on the **non-cube runtime branch** (the same branch `runc` uses, outside the shared workflow); a binding endpoint on the operation socket; a `DeepCopy` fix so the binding is persisted; a DeadGC skip for records with no containerd container | create/destroy call the gateway's human API; keeps the sandbox → SandFS binding; assigns and reports a unique node-local `/32`; releases it on destroy and restores it on restart |
| CubeMaster | reused + small hooks | a tinyvm template branch in the create path (no replica locality/binding), the mandatory `runtime_offered` guard (`cube.io/runtime`), capability gating, and `POST /cube/template/tinyvm`; the proxy map records the sandbox address (no port mapping) |
| CubeAPI | **unchanged code path** | one error-contract line: the `snapshot_tinyvm_unsupported` identifier is a client error, so snapshot of a tinyvm sandbox answers 400 |
| CubeProxy | **unchanged** | same-host: `<port>-<sandboxID>.<domain>` → `SandboxIP:port` (the facade listens on 49983 for every sandbox address) |
| CubeShim / CubeHypervisor | **unchanged** in Phase 1 | not in the path of a tinyvm sandbox |
| CubeVS / CubeEgress | **unchanged in Phase 1** (Phase 2: binding-aware, see §3.8) | a tinyvm sandbox has no TAP of its own in Phase 1; its VM's TAP is Sandswap's |
| SDKs (Python / Go / Node) | **unchanged** | `commands.run`, `files.*`; the SDKs expose no `commands.run(background=True)` entry |

No etcd, no sandns, no Redis schema change beyond the existing proxy map and
sandbox record.

### 3.3 Control plane

```
create:   CubeAPI → CubeMaster (template runtime_handler=tinyvm; runtime_offered guard checks
          the node's cube.io/runtime label) → Cubelet create, runtime_handler=tinyvm
          → the cubebox service dispatches to the tinyvm handler (non-cube branch, like runc)
          → gateway human API: POST /human/agent (api_key), POST /human/sandfs (template, mode)
          → CubeBox record {sandfs_id, agent_id, api_key, template, ip}
          → allocate a node-local /32 on the dummy device and put it there; report it as sandboxIP
run:      SDK → CubeProxy → SandboxIP:49983 (facade) → GET /tinyvm/binding/{id} over Cubelet's
          operation socket (first command only, then cached) → /agent/execute | /agent/file
destroy:  Cubelet destroy → tinyvm handler → DELETE /human/sandfs/{id} → DELETE /human/agent/{id}
          → release the address and remove the record
```

**Naming follows Cubelet's existing convention.** A runtime is a technology
name in the `runtimes` map — today `cube` (snapshot microVM) and `runc`
(container); the new one is `tinyvm` (Sandswap's time-shared tiny VM). Its
`runtime_type` deliberately does not start with `io.containerd.cube`, so
`IsCubeRuntime` is false and Create/Destroy take the **same non-cube branch
as `runc`** — no workflow plugin needs a tinyvm early return. Concretely: a
`runtimes.tinyvm` entry; a `tinyvm` handler
(`Cubelet/services/cubebox/tinyvm_runtime.go`: address pool, gateway human
API client in `Cubelet/pkg/tinyvm/sandswapclient`, create/destroy, binding
API); a `DeepCopy` fix in the store (the store persists a deep copy, so a
field left out never reaches disk); a DeadGC skip (the dead-container scan
would otherwise call `RecoverContainer` on a sandbox that has no containerd
container and mark it exited); and node recovery that restores the addresses.
"Sandswap" names only the provider — its systemd units, its release
artifacts and this document's provenance notes — never a CubeSandbox
identifier.

E2B lifecycle mapping:

| SDK / E2B concept | snapshot runtime (`cube`) | tinyvm runtime |
|---|---|---|
| `Sandbox.create(template, timeout, metadata)` | restore VM | create SandFS (overlay: `rootfs/ workspace/ home/ .template`) |
| `commands.run(cmd)` | envd in VM | `/agent/execute` (sync) |
| background execution | envd | no SDK entry (`commands.run` has no background option); the gateway-side API exists but is not exposed |
| `files.*` | envd filesystem RPC | `/agent/file` (read/write/stat/list_dir/mkdir/remove/rename) |
| `setTimeout` / `get_info` / `list` / `metadata` | CubeMaster | same |
| `kill()` | destroy VM | delete SandFS |
| `pause` / `resume` / `snapshot` / `fork` / `rollback` | CubeCoW | **400** — no memory state exists |
| `expose_port` / inbound services / `/connect` for services | CubeProxy + CubeVS | **400** — no persistent VM (Phase 4 "pinned" mode would add it) |
| `volumeMounts` | virtiofs mount | **400** — one virtio-fs device per tinyVM |
| `pty` / `stdin` / `stream=True` | envd | **501** / **501** / output delivered at completion |

### 3.4 Data plane — the translation the facade performs

| SDK call (envd surface) | Facade | Sandswap |
|---|---|---|
| `POST /process.Process/Start` (Connect stream) | decode the Connect envelope; `cmd`/`args` → Sandswap `argv` (direct exec; `-l` dropped by default: no login session); `envs` → `env`; `cwd` → `cwd`; no shell or preamble (`-exec-api=shell` keeps the old path); `Connect-Timeout-Ms` → timeout | `POST /agent/execute` (`argv` + `env` + `cwd`) |
| `POST /filesystem.Filesystem/{Stat,ListDir,MakeDir,Move,Remove}` (Connect unary) | `/workspace/<rel>` → `<rel>` | `POST /agent/file` (`stat` `list_dir` `mkdir` `rename` `remove`) |
| `GET /files?path=` | paged read | `POST /agent/file` (`read`, offset/length pages of 8 MiB) |
| `POST /files?path=` (octet-stream or multipart) | content extraction | `POST /agent/file` (`write`) |
| `GET /health` | 200 | — |

Response translation: `exit_code` → Connect `end` event; `stdout`/`stderr` →
base64 `data` events; `timed_out` → a `deadline_exceeded` end-of-stream frame
(partial output first); retryable gateway errors (`SANDBOX_CLEANING`,
`NO_AVAILABLE_SANDBOX`) are retried for a bounded budget, then surfaced as
503. PTY (`"pty"` field or `-i`) and `stdin: true` are refused with 501.

### 3.5 Identity and routing

One Sandswap **agent** (API key) per sandbox, created by Cubelet at sandbox
create time; the key never leaves the node (Cubelet's local store / binding
API). The facade resolves `sandboxID → {sandfs_id, api_key}` over Cubelet's
operation socket (`GET /tinyvm/binding/{id}`, a Unix socket) and caches it for
the sandbox's lifetime; the JSON-file binding mode remains as a fallback for
running the facade without Cubelet. A `404` evicts the cache entry. CubeAPI
returns no envd access token, so the token check is a no-op in this
deployment. The sandbox id comes from the `Host:
49983-<sandboxID>.<domain>` header CubeProxy forwards, then
`X-Forwarded-Host` (CubeProxy's `maskRequestHost` mode), then the SDKs'
fixed-address header.

**Addressing.** Every tinyvm sandbox gets a unique address out of a dedicated
CIDR (default `198.18.0.0/16`) as a `/32` on a dummy device
(`cube-tinyvm0`). This is required by CubeProxy's route-owner rule: CubeMaster
keys each route by the sandbox's dial address and evicts a previous owner that
claims the same address, so a shared node address would make each new sandbox
unreachable the previous one. The facade listens on 49983 (envd's port) for
all of them. No port mapping is reported: on the sandbox's own host CubeProxy
dials `SandboxIP:container_port`, and reporting one host port for every
sandbox would collide in the same route-owner table. Cross-host routing (which
needs a per-sandbox host port) is a later step.

### 3.6 Templates

A template is a chroot-able rootfs directory. An OCI image becomes an
**overlay** template with Sandswap's `template-tool import` (layers merged,
whiteouts applied, validated against the template contract). Every sandbox
from it is a read-only overlay of that base plus a private, persistent
`workspace/` and `home/agent/`. The image needs `/bin/sh` and the attach-critical
skeleton (`dev proc workspace home home/agent`); the import creates the
missing ones. Nothing in CubeSandbox needs to build, store or restore a memory
snapshot for this kind; CubeTemplateCenter would gain a `directory` build
target that runs the import and distributes the tree.

For step 1 the template is registered by reference to a Sandswap template
already imported on the nodes:

```
POST /cube/template/tinyvm
{"request_id":"reg-1","template_id":"tpl-tinyvm-p0","sandswap_template":"p0:v1",
 "display_name":"tinyvm-p0","cpu":"500m","memory_mb":256}
```

The row is `kind=template`, `status=READY`, with a stored request that names
`runtime_handler=tinyvm` and carries the Sandswap ref in the
`cube.tinyvm.sandswap-template` annotation; the one metadata container feeds
CubeMaster's resource accounting and is never started. Re-registration is an
upsert. Template list/info expose `runtime_handler`, so clients can tell the
kinds apart.

### 3.7 Multi-node without etcd

Three different things are easy to conflate here; only the first is
node-local.

1. **Deployment shape — node-local by design.** One Sandswap instance
   (gateway + sandlot, single-node mode) per compute node, behind that
   node's Cubelet, the way containerd and CubeShim are node-local today.
   This is not a limitation: Sandswap's distributed mode measures within
   ~0.2 ms of single-node on bare metal, so a central gateway buys no
   latency, only a second state store (etcd, sandns) and a second
   ownership truth next to CubeMaster.
2. **Cluster semantics — CubeMaster's job, and it already has them.** As of
   `7c81e496` CubeMaster tracks sandbox ownership with per-node epochs,
   exposes one `relocate` primitive shared by cross-node resume and
   evacuation, has node disposition (down-node recovery, evacuation,
   batch destroy), and Cubelet reclaims a local copy it no longer owns
   (`reclaimOwnedByAnother`). A tinyvm sandbox rides on exactly that:
   scheduling picks a node that offers the runtime and has pool headroom;
   a re-pin is `relocate` → the old node's Cubelet calls its gateway to
   unmount and drop the binding → the new node's Cubelet creates the
   binding, and the first command mounts the SandFS. With the SandFS on
   shared storage (JuiceFS/NFS through CubeSandbox's existing volume
   backends) any node can serve any sandbox. The never-double-mount
   invariant is kept by CubeMaster's epoch plus the confirmed unmount; a
   node that cannot be reached is fenced by Sandswap itself — the warden's
   countdown powers the VM off within `T_warden` (≤ 300 s) once its sandlot
   stops heartbeating — so CubeMaster's node-lost disposition must wait at
   least that long before re-pinning.
3. **Protocol boundary — HTTP only.** Cubelet and the facade talk to the
   node's gateway through its documented human and agent APIs. They never
   speak Sandswap's internal gRPC node stream, which is versioned and
   carries the resilience protocol (`T_tolerance`, `T_clean`, `T_warden`);
   implementing the gateway role inside Cubelet would couple CubeSandbox to
   that protocol and to BSL-licensed code.

### 3.8 Network model

Cubelet's `network` step returns early for a tinyvm sandbox because there is
no per-sandbox TAP to allocate — not because networking is absent. The two
systems network at different granularities:

| | snapshot runtime (`cube`) | tinyvm runtime, Phase 1 |
|---|---|---|
| TAP | one per sandbox, allocated by Cubelet at create | **one per pool tinyVM**, created by sandlot when the pool is built; shared by every sandbox that rotates through that VM |
| data plane | CubeVS eBPF on a point-to-point TAP (SNAT/DNAT, ARP proxy, DNS learning), no bridge | TAP enslaved to Sandswap's `br-sandswap`; Sandswap's nftables baseline per TAP (source anti-spoof, VM-to-VM deny, guest→host deny); outbound NAT through the bridge |
| guest addressing | `169.254.68.6/32`, gateway `.5` | static `10.188.0.0/16` address from the kernel cmdline |
| identity | the ifindex *is* the sandbox (policy maps keyed by ifindex) | the TAP belongs to the VM; the sandbox identity is published per mount through Sandswap's egress-enabler contract |

**Phase 1 therefore runs Sandswap's networking as is, with no per-sandbox
policy.** `allow_internet_access`, `allow_out`/`deny_out`, L7 egress rules and
credential injection do not apply to a tinyvm sandbox, so CubeAPI must
**reject** a create request that carries a `network` policy for a tinyvm
template (400: not yet available for this runtime) rather than silently
ignore it; the default posture is "internet allowed, Sandswap baseline
isolation".

CubeVS cannot simply be attached to Sandswap's TAPs in this phase: its data
plane assumes the `.6/32` + `.5` addressing and answers ARP itself; the TAP
is owned by the `sandvmm` identity and enslaved to a bridge; and its policy
is keyed by ifindex, which presumes one TAP = one sandbox. Under time-sharing
the same TAP serves a different sandbox at every mount.

**Phase 2 wires per-sandbox policy through the egress-enabler contract**
([Sandswap: egress enabler](https://github.com/ChaoyiHuang/sandswap/blob/main/docs/how-it-works/egress-enabler.md)),
with zero per-mount control-plane work:

1. An `external` network backend in sandlot: it creates only the TAP (no
   bridge, no nftables), the guest is addressed with CubeSandbox's
   `.6/32` + `.5` model and its resolver points at CubeSandbox's DNS, so
   CubeVS attaches to the TAP exactly as it does today.
2. At sandbox create the tinyvm adapter installs `agent_id → policy` in
   CubeVS (the gateway mints `agent_id` at that moment).
3. Before every mount RPC the sandlot publishes
   `(agent_id, sandfs_id, mount_epoch, vm_id)` into the binding region keyed
   by TAP ifindex — the contract guarantees *publish precedes traffic*.
4. `from_cube` resolves the current sandbox from the binding region on the
   first packet and keys policy by sandbox identity instead of ifindex;
   SNAT, DNS learning and L7 classification are unchanged, and CubeEgress
   consumes the same identity for filtering, credential injection and audit.

Reprogramming nftables or policy maps at every mount is deliberately not an
option: Sandswap measured +1.2 ms and a first-packet race for that shape.

## 4. Why a new sandbox *kind*, not a new VMM

CubeSandbox's data plane assumes a long-lived VM with `envd` inside it (PTY,
ports, streaming, stdin). Sandswap's whole value is that **no VM is alive
between commands**. So the integration is a second runtime selected per
template, and the two cover different workloads — "stateful, long-lived"
versus "serverless, tool-call-sized" — under one control plane and one SDK.

| | snapshot runtime (`cube`, today) | tinyvm runtime (proposed) |
|---|---|---|
| `Sandbox.create()` | restore a memory snapshot, < 60 ms | create a SandFS: **7.3 ms p50** (overlay, no bytes copied) |
| idle sandbox | a VM, or paused with a resume cost | **no VM** |
| `commands.run` / `files.*` | envd in the VM | gateway request; E2B SDK unchanged |
| template | OCI → rootfs + memory snapshot | **OCI → rootfs directory** |
| PTY / ports / streaming / stdin / pause / fork | yes | no (Phase 4 would add the first three) |
| network | CubeVS + CubeEgress per sandbox (TAP per sandbox) | Phase 1: Sandswap's per-VM networking, baseline isolation only, `network` requests rejected; Phase 2: CubeVS + CubeEgress through the [egress-enabler contract](https://github.com/ChaoyiHuang/sandswap/blob/main/docs/how-it-works/egress-enabler.md) (§3.8) |

## 5. Performance: where the gains come from

### 5.1 The mechanism behind each gain

| Gain | Why it follows from the model |
|---|---|
| **Fast create** | An overlay SandFS is four directory entries and a marker; no rootfs bytes are copied and no VM is restored. The cost is a filesystem operation plus a gateway round trip, independent of template size. |
| **Zero idle cost** | Nothing exists while idle except the directory. There is no CPU, memory or vsock CID reservation per idle sandbox; node memory goes to the pool, which is sized for *concurrent* commands. |
| **Fast first command** | Attaching a SandFS is a virtio-fs filter update (~0.2 ms) plus a guest bind mount into an already-running VM — no boot, no restore from a memory image. |
| **Cheap templates** | No boot/probe/freeze build step, no memory volumes to store (S3/JuiceFS) or transfer across nodes; a template is a directory on shared storage. |
| **Density** | A pool of N tinyVMs serves as many sandboxes as arrive: one VM is held only for the duration of a command plus a 3 ms sticky window. Concurrency, not the number of online sandboxes, bounds the pool. |

### 5.2 Measured in Phase 0

Host: GCP VM, 4 vCPU Xeon @ 2.0 GHz, 7 GB RAM, **nested KVM** (kernel
7.3.0-1005-gcp), Sandswap pool `small:2` (2 vCPU / 256 MB). Absolute numbers
on nested virtualization are 5–10× bare metal; the *relative* numbers are
what matter here. `cmd/bench`, 30 samples per series, `ubuntu:24.04` imported
as an overlay template:

| Series | p50 | p90 | p99 |
|---|---:|---:|---:|
| SandFS create (overlay) | 7.3 ms | 8.3 ms | 9.0 ms |
| SandFS delete | 13.8 ms | 15.2 ms | 15.7 ms |
| exec cold, direct to gateway (`/bin/sh -c`) | 15.5 ms | 17.0 ms | 18.0 ms |
| exec warm, direct to gateway (`/bin/sh -c`) | 9.6 ms | 10.7 ms | 11.9 ms |
| exec warm, direct to gateway (`bash -l -c`, envd's argv) | 32.2 ms | 33.4 ms | 35.0 ms |
| exec cold, via facade (`bash -l -c`) | 39.7 ms | 44.7 ms | 46.4 ms |
| exec warm, via facade (`bash -l -c`) | 34.0 ms | 37.0 ms | 42.9 ms |
| file write / read / stat / list, via facade | 2.1 / 2.1 / 1.7 / 2.0 ms | ≤ 2.4 ms | ≤ 3.3 ms |
| 20 MiB file read, via SDK (`files.read(format="bytes")`) | 1.05 s (paged through the warden's 16 MiB per-read cap) | | |

Through the SDK itself: warm `commands.run("true")` p50 **32.8 ms** (n = 20),
file ops **3–5 ms**, first command after create 72 ms (cold page cache).

What the numbers say:

1. **The facade is cheap.** Same command, same shell: direct 32.2 ms vs via
   facade 34.0 ms → **~1.8 ms** for the whole hop (JSON decode, binding
   lookup, gateway HTTP, Connect framing) on this host. File ops confirm it:
   ~2 ms total.
2. **The shell dominates per-command cost on Sandswap.** `sh -c` 9.6 ms →
   `bash -c` 23.8 ms → `bash -l -c` 33.9 ms: a dynamically linked bash pays
   its startup over virtio-fs, and `-l` adds profile sourcing (~10 ms more).
   envd's `bash -l -c` convention exists because the snapshot runtime is
   entered through SSH/`exec` into a VM; a Sandswap sandbox is not a login
   session, so the facade now **drops `-l` by default**
   (`-login-shell=true` restores envd parity). See §6.5.
3. **Create is a metadata operation** (7 ms, p99 9 ms) and idle sandboxes hold
   no VM — the density claim does not depend on this host's speed.
4. **Delete is 2× create** (drain + unmount) and still ~14 ms.
5. **Idle → pool** is not directly observable (`active_sandfs` is sampled per
   heartbeat); the resolution-independent evidence is the cold series: after a
   1 s pause the next command pays the mount again (15.5 vs 9.6 ms direct).

### 5.3 Expected on bare metal, and the cost model

Sandswap's [benchmark report](https://github.com/ChaoyiHuang/sandswap/blob/main/docs/benchmark/baremetal.md)
(bare-metal KVM): **warm exec 0.958 ms, cold attach 2.323 ms, async swap-out
3.106 ms, up to 183 reuses of one tinyVM per second**. Adding the facade hop
(a local HTTP call plus Connect framing; ~1.8 ms on the nested host, less on
bare metal) still leaves the first command after idle in the low single-digit
milliseconds, against a memory-snapshot restore (the create path, < 60 ms
in CubeSandbox's benchmark) whenever a paused sandbox is resumed.

The density argument does not depend on this host at all. Sandswap measured a
real Claude Code session at **64.3 s of LLM time against 0.69 s of tool
calls**: a sandbox is needed for milliseconds per turn and idle for seconds.
At that ratio one tinyVM serves 50–100 agents, which is the basis of
Sandswap's 50–100× cost-reduction claim for agent workloads. For CubeSandbox
it means: the pool is sized for peak concurrent commands on a node, while the
number of online sandboxes is bounded only by directories and gateway
bookkeeping.

### 5.4 Caveats

- Measured here on nested KVM; absolute latencies are not representative, the
  ratios are.
- The shell choice dominates per-command cost (§5.2); the integration should
  not inherit `bash -l` blindly.
- One data event per stream: output arrives at completion, not incrementally.
- The warden caps stdout/stderr at 1 MiB per exec and now reports
  `stdout_truncated`/`stderr_truncated` (finding F1; the facade does not
  surface them yet);
  long commands are limited to the gateway's sync maximum (180 s) until the
  background-exec path is exposed.
- Network policy per sandbox (CubeVS/CubeEgress) is a Phase 2 item (§3.8);
  until then a tinyvm sandbox has Sandswap's baseline (anti-spoof, VM-to-VM
  deny, guest→host deny) only, and CubeAPI rejects create requests that carry
  a `network` policy for a tinyvm template.

### 5.5 Compared with other runtimes (indicative)

| Metric | Docker container | Traditional VM | Snapshot-restore microVM (CubeSandbox today / Firecracker-style) | gVisor-style user-space kernel | Sandswap runtime |
|---|---|---|---|---|---|
| Isolation | shared kernel | dedicated kernel | dedicated kernel (KVM) | user-space kernel | dedicated kernel + warden + VMM filter + host identities, with a clearing chain between tenants |
| Create | ~200 ms | seconds | < 60 ms (CubeSandbox) | ~100 ms+ | **~1–3 ms** (overlay SandFS; 7 ms measured on nested KVM) |
| Command when warm | ~1 ms | ~1 ms | ~1 ms (envd in VM) | syscalls 2–10× slower | **~1 ms** (Sandswap report) + facade hop |
| Idle cost | process resident | whole machine | VM resident or paused | process resident | **zero VM** |
| Density per node | high | low | thousands (< 5 MB overhead per sandbox) | medium | pool of N tinyVMs : 50–100× N agents online |
| Memory snapshot / fork | no | slow | yes, 100 ms class | no | no (by design) |
| PTY / ports / streaming | yes | yes | yes | yes | no (Phase 4 pinned mode) |
| Egress security | CNI/iptables | network layer | CubeVS + CubeEgress (L7, credential vault) | same | baseline now; CubeVS + CubeEgress via egress-enabler in Phase 2 |
| Template | OCI | image | OCI → rootfs + memory snapshot | OCI | **OCI / rootfs directory directly** |

## 6. Phase 0 validation

### 6.1 The unchanged SDK works through the facade

`sdk_smoke_test.py` drives a Sandswap-backed sandbox with the stock
`sdk/python` package: `commands.run` (stdout/stderr/exit code, `envs`, `cwd`,
200 KiB output, unicode, timeout → `RuntimeError`), `files.write/read
(text and bytes)/stat/exists/make_dir/rename/remove/list`, a 20 MiB file read
whole, and the expected failures (path outside `/workspace` → `IOError`,
`pty.create` → HTTP 501). **23/23 pass.** CubeProxy is not touched: the test
reproduces its routing by sending the same `Host` header through the SDK's
`proxy_node_ip` transport. The Go and Node SDKs use the same RPC set
(`process.Process/Start`, `filesystem.Filesystem/*`, `/files`, `/health`);
only the Python SDK was executed.

### 6.2 Findings that shape Phase 1

| # | Finding | Consequence |
|---|---|---|
| F1 | The **warden truncates stdout/stderr at 1 MiB per exec silently** (`DEFAULT_MAX_OUTPUT_BYTES`; exit code 0, no flag in the response). envd has no cap. | Fixed in Sandswap: `stdout_truncated`/`stderr_truncated` are always present on `ExecuteResponse`. The facade does not surface them yet. |
| F2 | The **template contract gap**: `template-tool validate` passed a stock image, but the warden's overlay mount needs `home/agent` inside the read-only rootfs and refused the mount otherwise ("home mount target could not be secured"); each failed attach destroys a pool VM. | Fixed in Sandswap main (`ba8ab5a`, unit + e2e coverage): `home/agent` is in both the skeleton the import paths heal and the list `validate` enforces. Verified: a stock `ubuntu:24.04` import publishes `home/agent`, `validate` exits 1 without it, the first exec on a fresh overlay SandFS mounts with no VM destroyed, `e2e/oci-template-import.sh` passes 82/82 with a fixture that genuinely lacks the entry. Template preparation stays on the Sandswap side. |
| F3 | `Pty.create` uses the **same** `process.Process/Start` RPC with a `"pty"` field; a naive facade runs `bash -i -l` without a tty and the SDK "succeeds". | The facade detects and refuses PTY (`pty` present or `-i`) and `stdin: true`. Done. |
| F4 | envd applies the command timeout on **both** sides; the gateway's kill lands after the client's own deadline when a hop is added. | The facade answers `deadline_exceeded` ~250 ms before the deadline (the gateway still kills the process at its own timeout). |
| F5 | The warden's `list_dir depth=0` is the flat listing; `depth=1` already includes one nested level. envd `ListDir` is one level. | `ListDir` → `depth: 0`; the warden's `path` field is used for absolute paths. |
| F6 | Per-command `envs`/`cwd` are not accepted on the warden wire; the shell preamble works but is a workaround (and `bash -l` can reset `PATH` from `/etc/profile`). | Fixed in Sandswap: `argv`/`env`/`cwd` on `/agent/execute` (direct exec, reserved env keys refused, `cwd` resolved inside the chroot). The facade uses them by default; `-exec-api=shell` keeps the preamble for older gateways. |
| F7 | A failed overlay mount **dirties the VM** (destroyed and replaced). Correct by design, but a template that is broken at mount time turns into pool churn. | Strengthens F2: validate at import time. |
| F8 | After a reboot the sandlot refuses to start until vsockguard is re-attached (bpffs pins do not survive). | Deployment note: the unit ordering must attach the guard before `sandswap-sandlot`. |

### 6.3 Code review of the prototype (second pass)

| # | Gap | Fix |
|---|---|---|
| R1 | The SDK's `files.write` retries a failed octet-stream POST as `multipart/form-data`; the facade wrote **the whole MIME envelope** as file content when that retry succeeded | `POST /files` parses the `file` part of a multipart body |
| R2 | A file larger than the warden's single-read cap (16 MiB) was returned **silently truncated**; an upload past the facade's own `LimitReader` was truncated the same way | reads page through `offset`/`length` until a short page; uploads past the limit are refused with 413, never written truncated |
| R3 | No `Connect-Timeout-Ms` means "no client deadline" (envd runs indefinitely), but the facade passed 0 → the gateway's 30 s default killed the command | no header → the gateway's maximum (180 s); anything longer needs the background-exec path |
| R4 | A relative `cwd` was rejected; envd resolves it against `/` | resolved against `/`, then `cd` |
| R5 | On timeout/kill the partial stdout/stderr the command had produced was dropped | delivered as a data event before the terminating error frame, like envd |
| R6 | CubeProxy with a `maskRequestHost` template moves the original Host to `X-Forwarded-Host` (it keeps the Host only for the envd port) | `X-Forwarded-Host` is consulted before the SDK's fixed-address header |

Each has a test in `internal/facade/facade_http_test.go` (the facade driven
against a fake gateway) or `facade_test.go`.

### 6.4 Accepted limits of the prototype

One data event per stream (no incremental output); PTY/stdin refused with 501;
file APIs cover `/workspace` only; background exec not exposed; create-time
`env_vars` not applied (Cubelet would); a directory listing truncated by the
warden's 16,384-entry cap is returned without a marker.

### 6.5 Step 1 — the full chain, end to end

The step-1 prototype runs on one node with the **v0.8.0 release** installed by
its one-click installer, the patched `cubelet` and `cubemaster` binaries, and
the same error-contract line in `cube-api`. The same chain was re-verified
against Sandswap **v0.1.3-alpha**'s published tarball (SHA256 `bd02e7be…`),
not only the local build: the release's `deploy/baremetal/deploy-single-node.sh
--skip-build --no-tls --pool small:2` was used with its HTTP listeners moved
to `13000/13100/13998` (patched in the extracted deploy script) to avoid
CubeSandbox's `3000`/`9998`; the overlay templates were re-imported with the
release's `template-tool`; both `e2e_step1.py` runs pass, and argv/env/cwd
behave identically (`tiny` 17.4 ms, `p0` 17.7 ms p50). One co-location caveat:
the deploy script stops `docker.service` as an e2e prelude unless
`SANDSWAP_KEEP_CONTAINER_RUNTIME=1` is set; without it, restart Docker and
`cube-sandbox-control.target` afterwards. A Sandswap single-node deployment
runs beside it; its ports moved (agent `:3000 → :13000`, human `:3100 →
:13100`, stream `:9998 → :13998`) because CubeSandbox uses `:3000` and
`:9998`. The template above was registered with
`tpl-tinyvm-p0 ← p0:v1`. `e2e_step1.py` (run with the stock `sdk/python`)
asserts, and passes:

| Check | Result |
|---|---|
| `Sandbox.create()` through the API | 20.6 ms p50 warm (6 runs; first create after a service restart 33 ms; direct SandFS create was 7 ms), nested KVM |
| `list` / `get_info` / `setTimeout` | running, listed, timeout applied |
| `commands.run` with `envs` and `cwd`, exit code, stdout | correct (`hello from /workspace`, exit 7, multi-line stdout) |
| `files.write/read/list/stat/exists` under `/workspace` | correct |
| `pause` | 400: `tinyvm sandboxes do not support pause or resume` |
| `create_snapshot` | 400: `snapshot_tinyvm_unsupported: tinyvm sandboxes do not support snapshots` |
| Cubelet + facade restart | sandbox stays running; files intact; the command after restart resolves the binding from the recovered Cubelet store |
| repeated commands through the SDK (sandbox exists; most calls re-attach because the gap exceeds the 3 ms sticky window) | **p50 17.8 ms, p90 19.0 ms, min 17.0 ms** (15 samples) with direct argv, on both the ubuntu and slim templates. Direct-to-gateway argv medians (wall / warden): `bash -c true` 16.4/14.2 ms (slim) and 17.1/14.9 ms (ubuntu); `sh -c true` 5.1/2.7 vs 11.3/9.0; `/bin/true` 4.9/2.6 vs 10.0/7.7. GNU bash is ~14 ms because the SDK asks for `/bin/bash`. Without argv the same SDK loop was 25.2 ms (ubuntu) and 18.8 ms (slim) |
| `kill` | record, route, node address, Sandswap agent and SandFS all removed |

**Direct argv.** Sandswap now accepts `argv`/`env`/`cwd` on `/agent/execute`;
the facade sends the SDK's process vector directly (`["/bin/bash","-c",script]`,
`env`, `cwd`), so the warden no longer starts the template `/bin/sh`. Measured
effect: the Ubuntu template's SDK loop dropped from 25.2 to 17.8 ms; the slim
template only from 18.8 to 17.8 ms, because its outer shell was already ~3 ms
and GNU bash (~14 ms) dominates. The remaining shell cost is the SDK's bash.

**Login shell off by default.** The snapshot runtime is entered through
SSH/`exec` into a VM, so envd runs the SDK's `bash -l -c` argv and sources
`/etc/profile`. A Sandswap sandbox is not a login session: its warden already
provides the agent environment (PATH includes `/home/agent/.local/bin`,
`/home/agent/bin`, `/usr/local/bin`, `/usr/bin`, ...), and the profile only
adds ~9 ms per command. The facade therefore drops `-l` by default;
`-login-shell=true` restores envd parity.

Two implementation findings were fixed during step 1 and are part of the
change, not workarounds:

- **The store persists a deep copy.** `CubeBox.DeepCopy` is hand-written and
  enumerates fields (with a comment saying a field left out never reaches the
  database). `TinyVM` was initially missing, so the binding existed in memory
  but not on disk; a restarted Cubelet found the record but not the binding.
- **DeadGC must skip runtimes without a containerd container.** The periodic
  dead-container scan calls `RecoverContainer` for every record; for a tinyvm
  sandbox it found nothing and stamped the placeholder as exited, so
  CubeMaster saw the sandbox as stopped. The scan now skips tinyvm records.

Deployment-only workarounds on the test node (not part of the proposal):
`/data` is a 4 GB XFS loopback because the installer requires XFS; the
scheduler's disk guard was raised from 80 % to 97 % because the single root
filesystem was already ~90 % full; the Cubebox store was pointed at
`/data/cubelet/root/cubebox-store` because the plugin default lives under the
state tmpfs on this host; and the installer's bpffs preflight was patched to
recognise `stat -f -c %T` (`bpf_fs`) where `df -T` prints nothing.

## 7. Roadmap

**Phase 1 — minimal, single-node (prototype done).** CubeSandbox side, in
place: the `runtimes.tinyvm` entry and the `tinyvm` handler in Cubelet
(gateway client, create/destroy, unique address, binding over the operation
socket), `runtime_offered` as a mandatory scheduler guard, capability gating,
the template registration endpoint, and the `cube-envd`-independent facade as
a node daemon. Remaining for the formal Phase 1: the facade as a `tinyvm`
backend of `cube-envd` (replacing the separate daemon), a `directory` build
target in CubeTemplateCenter (run `template-tool import`, distribute the
tree), deploy units for gateway, sandlot and facade plus the host prep (uids,
devices, vsockguard). The Sandswap-side findings F1 (truncation signal) and F6
(`argv`/`env`/`cwd` on the wire) are implemented; the remaining shell lever is
a CubeSandbox POSIX/direct-`sh` command path or a bashless template.

**Phase 2 — network and egress security (§3.8).** An `external` network
backend in sandlot (TAP only; no bridge, no nftables; guest `169.254.68.6/32`,
gateway `.5`, CubeSandbox resolver) so CubeVS attaches to Sandswap's TAPs;
CubeVS resolves the sandbox from the egress binding region on the first
packet (`from_cube` keyed by identity instead of ifindex, with
`agent_id → policy` installed at create); CubeEgress consumes the same
identity for L7 policy, credential injection and audit; CubeAPI stops
rejecting `network` for tinyvm templates.

**Phase 3 — cluster.** Cross-node re-pinning of a tinyvm sandbox through
CubeMaster's existing ownership epochs and `relocate`/disposition paths
(§3.7): a `reclaimOwnedByAnother` branch that unmounts through the local
gateway and drops the binding, SandFS on CubeSandbox's shared-storage
backends (JuiceFS/NFS), a node-lost fencing window aligned with Sandswap's
`T_warden`, and pool-aware scheduling (a "execution slots" resource
dimension or pool memory treated as reserved). No etcd, no central gateway.

**Phase 4 — pinned mode and features.** A long-lease background exec that
runs envd inside a tinyVM for sandboxes that need PTY, ports or streaming;
`stdin`; incremental output; `save-template` as a template-level snapshot.

## 8. License

Sandswap is BSL 1.1 (Apache-2.0 from 2028-11-30); CubeSandbox is Apache-2.0.
The integration stays "deployed beside, called over HTTP": no Sandswap source
in this repository, a pinned release tarball + `SHA256SUMS` as the
distribution unit, and a note that entities at or above the BSL revenue
threshold need a production grant from the Sandswap author.
