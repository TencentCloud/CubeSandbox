# CubeVS Network Model

CubeVS gives each sandbox an isolated virtual network. Three eBPF programs, shared BPF maps and a Go control plane enforce IP policy and steer selected TCP connections to CubeEgress for application-layer decisions.

This document explains the architecture, traffic paths, NAT model, policy engine, and lifecycle management that together form the CubeVS network.

---

## 1. Architecture Overview

### 1.1 Design Goals

Traditional container networking stacks (Linux Bridge, OVS, iptables-based NAT) add per-packet overhead that grows with the number of tenants on a host. CubeVS replaces that stack with three small, cooperating eBPF programs attached at strategic points in the kernel data path:

- **No shared bridge or software switch** -- Each sandbox is directly attached to the kernel data path through its own TAP device, avoiding the broadcast domain and per-hop cost of bridge-based designs.
- **Kernel-space policy enforcement** -- eBPF handles IP policy and steering. Only steered connections need userspace proxy processing.
- **Scalable NAT** -- SNAT port allocation uses a lock-protected pool with collision-resistant insertion, avoiding the iptables rule explosion that plagues large deployments.

### 1.2 The Three BPF Programs

CubeVS attaches one BPF program to each of the three network boundaries a packet can cross on a host:

| Program | File | Attach Point | Direction | Role |
|---------|------|-------------|-----------|------|
| `from_cube` | `mvmtap.bpf.c` | TC ingress on each TAP device | Sandbox --> Host | Policy check, static L7 port steering, SNAT, session creation, ARP proxy |
| `from_world` | `nodenic.bpf.c` | TC ingress on host NIC | External --> Host | Reverse NAT, port-mapping proxy |
| `from_envoy` | `localgw.bpf.c` | TC egress on cube-dev | Host --> Sandbox | Handle host-side traffic to sandboxes: transparent-proxy replies (CubeEgress) and host-originated probes |

### 1.3 The Go Control Plane

The `cubevs/` Go package wraps the BPF lifecycle:

- **`Init()`** loads and pins the three BPF object files, injects host-specific constants (IPs, MACs, interface indices), and attaches the shared TC filters.
- **`AddTAPDevice()` / `DelTAPDevice()`** register and deregister sandbox TAP devices, including their metadata, CIDR policies, and static L7 steering entries.
- **`AttachFilter()`** creates the clsact qdisc on a TAP device and attaches the `from_cube` TC filter.
- **`SetSNATIPs()`** populates the SNAT IP pool.
- **Port-mapping APIs** (`AddPortMapping`, `DelPortMapping`, ...) update the port-mapping tables at runtime.
- **Session reaper** runs as a background goroutine sweeping expired NAT sessions.

### 1.4 BPF Maps

The programs share the following pinned BPF maps under `/sys/fs/bpf/`:

| Group | Maps | Purpose |
|-------|------|---------|
| Device registry | `mvmip_to_ifindex`, `ifindex_to_mvmmeta` | Sandbox IP, TAP and session policy generation |
| NAT sessions | `egress_sessions`, `ingress_sessions` | Bidirectional 5-tuple session tracking (see §3) |
| SNAT pool | `snat_iplist` | SNAT IPs and per-IP source-port waterlines |
| Port mappings | `remote_port_mapping`, `local_port_mapping` | Static NAT rules for services the sandbox exposes (see §7) |
| Global policy | `global_deny_out` | Node-local global denylist, checked before sandbox rules (see §5) |
| Sandbox policy | `allow_out_v3`, `deny_out` | Static IP and protocol grants, TCP steering and CIDR denials (§5–6) |

`allow_out_v3` shares **8192 rows per sandbox** across grants and steering. No separate port table or port-count cap is needed in `mvm_meta`.

Maps are pinned so that programs loaded at different times (for example, per-TAP filters loaded after `Init()`) can share state through the filesystem.

---

## 2. Traffic Flows

### 2.1 Egress: Sandbox to External Network

When a sandbox process opens a connection to the outside world, the packet takes the following path:

```mermaid
graph LR
    A["Sandbox<br/>169.254.68.6:src_port"] -->|raw packet| B["TAP Device"]
    B -->|TC ingress| C["from_cube<br/>(mvmtap.bpf.c)"]
    C -->|Direct SNAT| D["Host NIC"]
    C -->|TCP steering| P["cube-dev / TPROXY / CubeEgress"]
    P -->|Original IPv4 and port| E
    D --> E["External Network"]
```

**Step by step:**

1. The sandbox sends a packet with source IP `169.254.68.6` (the fixed internal address) and a source port chosen by its TCP/UDP stack.
2. The packet enters the TAP device and hits the `from_cube` TC ingress filter.
3. `from_cube` checks the destination. If it is the sandbox gateway (`169.254.68.5`), the filter redirects the packet into `cube-dev` so the host stack can handle it.
4. For all other destinations, `from_cube`:
   - **Checks policy** against global maps, then `allow_out_v3` and `deny_out` (§5–6). Steered TCP goes to `cube-dev` and TPROXY instead of direct NAT.
   - **For direct traffic**, creates or updates a NAT session in `egress_sessions` and `ingress_sessions`.
   - **Performs SNAT**: replaces the sandbox source IP and port with an IP from the SNAT pool and a dynamically allocated port, updating L3 and L4 checksums.
   - **Redirects** the rewritten packet to the host NIC.

### 2.2 Ingress: External Network to Sandbox

Reply packets and port-mapped inbound connections arrive at the host NIC and are routed back to the correct sandbox:

```mermaid
graph LR
    A["External Network"] -->|reply packet| B["Host NIC"]
    B -->|TC ingress| C["from_world<br/>(nodenic.bpf.c)"]
    C -->|session lookup + reverse NAT| D["TAP Device"]
    D --> E["Sandbox<br/>169.254.68.6:dst_port"]
```

`from_world` handles two cases:

- **Session-based reverse NAT** -- The filter looks up the packet's 5-tuple in `ingress_sessions`. If a match is found, it reconstructs the original sandbox-side 5-tuple, performs reverse DNAT, and redirects the packet to the correct TAP device.
- **Port-mapped inbound** -- If no session matches, the filter checks `remote_port_mapping` using the destination port. A match means this is an inbound connection to a service the sandbox is exposing; the filter DNATs the packet to the sandbox's listen port and redirects to the TAP.

### 2.3 Host-to-Sandbox Traffic

Two kinds of host-side traffic reach a sandbox through `cube-dev`, both handled by `from_envoy`:

```mermaid
graph LR
    A["CubeEgress proxy<br/>Host readiness probes"] -->|packet| B["cube-dev"]
    B -->|TC egress| C["from_envoy<br/>(localgw.bpf.c)"]
    C -->|DNAT to sandbox IP<br/>redirect| D["TAP Device"]
    D --> E["Sandbox"]
```

In both cases `from_envoy` rewrites the destination to the sandbox's internal IP (`169.254.68.6`) and redirects the packet to the sandbox's TAP. The two cases differ in how the source address is handled:

- **CubeEgress proxy replies.** When outbound HTTP/HTTPS from the sandbox is redirected to the L7 transparent proxy (CubeEgress) on the host, CubeEgress relays the connection to the real remote server and receives the reply. It then forwards the reply back into the sandbox through `cube-dev`, keeping the real remote IP as the source (via `IP_TRANSPARENT`). `from_envoy` **preserves this source IP**, so the sandbox sees the reply as if it came directly from the remote peer.
- **Host-originated probes.** The host itself sends readiness and liveness probes to sandbox services. These packets originate from the host stack and leave through `cube-dev` with cube-dev's own address as the source. `from_envoy` **rewrites the source to the sandbox gateway** (`169.254.68.5`), so the sandbox sees the probe as coming from its default gateway.

---

## 3. Session Tracking

CubeVS maintains stateful connection tracking so that reply packets can be correctly reverse-NATed and so that stale connections are cleaned up.

### 3.1 Dual-Map Design

Two maps work in tandem:

- **`egress_sessions`** is the primary session table. The key is the original 5-tuple as seen from the sandbox side. The value holds the full NAT state: SNAT IP and port, TAP ifindex, timestamps, TCP state, and a flag for active-close handling.
- **`ingress_sessions`** is the reverse-lookup table. The key is the 5-tuple as seen from the external side. The value stores just enough information to reconstruct the `egress_sessions` key and perform the reverse NAT.

This dual-map approach avoids duplicating the full session state in both directions while still enabling efficient O(1) lookups from either side of the connection.

### 3.2 Protocol Tracking

CubeVS mirrors the Linux kernel's `nf_conntrack` for TCP: it tracks the standard states (`SYN_SENT`, `ESTABLISHED`, `FIN_WAIT`, `TIME_WAIT`, ...) so that a session's timeout reflects its protocol state -- `ESTABLISHED` sessions can safely live for hours, while half-open sessions and closed sessions are reaped in seconds to minutes. UDP and ICMP use a simpler two-state model (`UNREPLIED` / `REPLIED`), with the timeout extending when the first reply arrives.

### 3.3 Session Reaper

A Go background goroutine runs every 5 seconds and walks `egress_sessions`. For each session it compares `now - access_time` against a state-specific timeout:

| Protocol | State | Timeout |
|----------|-------|---------|
| TCP | SYN_SENT / SYN_RECV | 1 minute |
| TCP | ESTABLISHED | 3 hours |
| TCP | FIN_WAIT | 2 minutes |
| TCP | CLOSE_WAIT | 1 minute |
| TCP | LAST_ACK | 30 seconds |
| TCP | TIME_WAIT | 2 minutes (10 seconds if the sandbox initiated the close) |
| TCP | CLOSE | 10 seconds |
| UDP | UNREPLIED / REPLIED | 30 s / 180 s |
| ICMP | Any | 30 seconds |

When a session expires, the reaper deletes both the `egress_sessions` and `ingress_sessions` entries. If the session was not in a normal terminal state (for example, `ESTABLISHED` timing out without a FIN), the reaper logs a warning. It also monitors session count and alerts when occupancy exceeds 80% of the map's capacity.

---

## 4. SNAT and DNAT

### 4.1 SNAT: Outbound Address Translation

Every outbound packet from a sandbox must be rewritten with a routable source address before it can leave the host. CubeVS performs this in `from_cube` using a pool of up to four SNAT IPs.

**IP selection** is deterministic per sandbox: `index = jhash(sandbox_ip) % 4`. All connections from the same sandbox therefore use the same SNAT IP, which simplifies external firewall rules and logging.

**Port allocation** uses a separate cursor for each SNAT IP slot, even when slots share an address. The cursor starts at 30000 and supplies the candidate for the first probe. If the reverse-flow key is already in `ingress_sessions`, each retry picks a random port from 30000 through 65535. Each probe advances the cursor under a BPF spin lock to the port after its candidate, wrapping from 65535 to 30000. If all 10 probes fail, the packet is dropped.

After a successful allocation, `from_cube` updates the IP and transport headers in place and redirects the packet to the host NIC.

### 4.2 DNAT: Inbound Address Translation

DNAT occurs in three contexts:

1. **Host-to-sandbox traffic** (`from_envoy` on cube-dev) -- The destination IP is rewritten to the sandbox's internal IP (`169.254.68.6`). The source is either preserved (CubeEgress proxy replies) or rewritten to the sandbox gateway (host-originated probes); see §2.3.
2. **Session reply traffic** (`from_world` on host NIC) -- The destination IP and port are rewritten from the node's SNAT address back to the sandbox's original source address and port, using the reverse-lookup in `ingress_sessions`.
3. **Port-mapped traffic** (`from_world` on host NIC) -- For services exposed via port mapping, the destination is rewritten to the sandbox's listen port using `remote_port_mapping` directly, without touching the session tables.

---

## 5. Network Policy (CIDR-based)

CubeVS uses LPM (longest prefix match) tries for IP policy and static steering.

### 5.1 Architecture

Each sandbox can have two LPM tries associated with its TAP device:

- **`allow_out_v3`** stores IP/CIDR grants (`/32` or shorter), exact L4 grants such as `203.0.113.10:993:tcp` and TCP steering entries. A full `/56` key contains 32 address bits, 16 port bits and 8 protocol bits. The value distinguishes a direct grant from steering.
- **`deny_out`** rejects destination CIDRs that neither a grant nor steering covered.

Both are implemented as hash-of-maps keyed by TAP ifindex, so policy updates for one sandbox never touch the maps belonging to other sandboxes.

### 5.2 Evaluation Order

After handling internal gateway traffic and mapped-port replies, CubeVS checks each outbound packet:

1. `global_deny_out`: reject matching traffic before sandbox rules (including `operator_allow_out`, sandbox `allow_out`, and L7) when the node sets `common.global_egress_policy.deny_enabled: true` (default `false`).
2. For TCP, **first** probe `(0.0.0.0, port, TCP)/56` in `allow_out_v3`. Only a dedicated steering sentinel redirects the entire port. Ignore ordinary LPM matches on this probe, including `/0`.
3. On a miss (or for non-TCP), look up the real `(IP, port, protocol)`. A targeted TCP `/56` redirects only that endpoint. A direct grant permits SNAT.
4. Sandbox `deny_out`: reject matches (TCP RST / non-TCP drop); otherwise allow via SNAT.

Changes to `global_deny_out` apply to established flows on the next outgoing packet. A denial or change between direct NAT and L7 retires the session. Private ranges are not unconditionally blocked; see [Global egress policy](../guide/network-policy.md#platform-global-egress-policy).

### 5.3 Policy Configuration

When a TAP device is registered, the caller provides an `MVMOptions` struct with:

- `AllowInternetAccess` -- if `false`, a blanket `0.0.0.0/0` deny rule is installed.
- `AllowOut` / `DenyOut` -- lists of IPv4 CIDRs and (for `AllowOut`) L4 IP port-scoped entries such as `203.0.113.10:993:tcp` or `8.8.8.8:icmp`.
- Static steering entries derived from domain grants and `network.rules` (§6).

Policies can be updated at runtime by updating the inner LPM tries and `mvm_meta` (and bumping `policy_version`) without detaching or reloading BPF programs.

---

## 6. Network Policy (Domain-based & Static L7 Port Steering)

CIDR rules alone cannot reliably enforce policies for CDN-backed or cloud-hosted domains whose IPs rotate frequently, and DNS-response IP learning creates brittle races with short TTLs, cached replies, and shared anycast IPs. CubeVS therefore does **not** perform DNS interception or IP learning in eBPF. Instead, domain-based `allow_out` entries and `network.rules` are enforced by **static per-sandbox TCP port steering into CubeEgress**.

### 6.1 How It Works

Cubelet programs one TCP sentinel per port shared by domains and unrestricted hosts. An IP-specific HTTP rule creates only `(ip, port, TCP)/56`. Steering wins over a sandbox IP grant for the same tuple. A sandbox must use one scheme per steered port. Only `allow_out` domains (including custom ports) require deny-all. Domain rules alone or combined with IP grants neither require nor automatically add it.

`from_cube` redirects marked traffic to `cube-dev`. TPROXY delivers it to:

- `http` → `0xCE010000` → `:8080`: HTTP Host and request checks.
- `https` → `0xCE020000` → `:8443`: the stream listener prereads ClientHello SNI. The proxy passes TLS through when a domain grant or sandbox IP policy permits it and forwards connections governed by `rules` to `127.0.0.1:18443` for MITM. OpenResty patch `0003` sends a PROXY header only to the internal listener, preserving the sandbox and original destination. MITM checks `Host == SNI`.

CubeEgress compares `rules` with `allow_out_domains`. Exact names and rules pinned to the original destination IP rank first, then the longest wildcard suffix, then catch-all or hostless matches. Ties go to `rules`. Rules stay in order, with no fallback after an explicit denial or no complete match.

For a valid HTTP Host or HTTPS domain SNI, if neither set applies, CubeEgress checks the original IPv4 address and TCP port: `allow_out_ips` (including operator grants) first, then sandbox `deny_out_ips`, then default allow. Legacy policies missing `deny_out_ips` require an explicit IP grant for this fallback. Without valid SNI, HTTPS passthrough requires both an explicit IP grant and no rule covering that HTTPS port. Steered ports do not support arbitrary TCP. See [egress policy](../guide/network-policy.md).

### 6.2 DNS and updates

Guest DNS normally uses NAT under the IP policy. Only domain grants or domain rules (including `*`) trigger automatic TCP and UDP 53 grants for the effective IPv4 resolvers, whether default or custom.

For HTTP, HTTPS MITM and HTTPS passthrough, including independent IP grants, CubeEgress connects to the original destination IPv4 address and port. It neither resolves names nor verifies that they resolve to the destination IP. HTTP Host and passthrough SNI are client claims and do not authenticate the destination. HTTPS MITM still verifies the upstream certificate against the original SNI.

Cubelet reuses CubeVS's effective sandbox deny CIDRs for `deny_out_ips`, including the five built-ins and `0.0.0.0/0` when `allow_internet_access=false`. The field is part of the existing policy revision and digest, both in the live PUT and in the startup dump. `global_deny_out` stays in CubeVS.

Cubelet reconciles the last committed policy after restarts or failed updates. Stream workers proactively recheck HTTPS passthrough, even on idle connections. They close ineligible connections, including those now requiring MITM, before acknowledging the change.

---

## 7. Port Mapping

Sandboxes are not directly reachable from outside the host. When a sandbox needs to expose a service, CubeVS provides port mapping -- a static NAT rule that forwards traffic arriving at a specific host port to a specific sandbox port.

### 7.1 Dual Mappings

Two BPF maps support port mapping:

- **`remote_port_mapping`** maps a host port to a (TAP ifindex, sandbox listen port) pair. Used by `from_world` to route inbound connections to the right sandbox.
- **`local_port_mapping`** maps (TAP ifindex, sandbox listen port) back to the host port. Used by `from_cube` to SNAT replies from a mapped listen port when an active inbound port-mapping session exists; unsolicited non-SYN packets without a session are dropped.

### 7.2 Inbound Flow

1. An external client sends a packet to `node_ip:host_port`.
2. `from_world` looks up `remote_port_mapping[host_port]`.
3. On a match, the filter rewrites the destination to `169.254.68.6:sandbox_listen_port` and redirects to the TAP device.

This path does not create entries in the session tables, which keeps the maps lean for long-lived service connections.

### 7.3 Management

The Go API provides `AddPortMapping()`, `DelPortMapping()`, `ListPortMapping()`, and `GetPortMapping()` for managing mappings at runtime.

### 7.4 Compute-Node Port Allocation

To prevent collisions between subsystems, the host's usable port space is partitioned into three ranges:

| Port range | Purpose |
|------------|---------|
| `10000`--`19999` | Host ephemeral ports (`ip_local_port_range`) |
| `20000`--`29999` | Ports CubeProxy uses to reach sandboxes |
| `30000`--`65535` | Source ports used by SNAT for sandbox-originated traffic |

Cubelet's embedded network runtime allocates host ports for sandbox port mappings only from `20000`--`29999`. The product create path exposes container ports via `exposedPorts` and always requests automatic host-port allocation (`HostPort=0`); users cannot choose a specific host port. The runtime then assigns a free port from this managed range and returns the mapping in the create response.

### 7.5 Same-Host Access (Hairpin)

The port-mapping DNAT lives only on the host's primary NIC ingress (`from_world` consults `remote_port_mapping` only for packets arriving from the primary NIC), so it naturally covers clients outside the host. Sandboxes on the same host have two paths to reach each other:

- **Recommended: direct connection.** A same-host caller uses `peerSandboxIP:containerPort`, delivered straight through `from_envoy` on cube-dev egress. Both CubeProxy and CubeMaster's port-mapping endpoint APIs special-case same-host callers this way.
- **Hairpin: same-host access to `nodeIP:hostPort`.** For clients that cannot (or do not want to) distinguish same-host from cross-host peers, the data plane in `from_cube` recognizes TCP packets destined to `nodenic_ip` whose `remote_port_mapping[dport]` lookup hits, SNATs them through the normal egress flow (source rewritten to `snat_ip:ephemeralPort`). The platform global egress check runs first and can reset the connection before `classify_egress_flow`. Packets that pass are looped back into the primary NIC ingress (`BPF_F_INGRESS`) where `from_world` applies the DNAT. Replies are disambiguated in `from_cube`'s `local_port_mapping` fast path by whether the peer address is one of this node's own SNAT addresses (`nodenic_ip` or an address in `snat_iplist`): same-host replies loop back into the primary NIC ingress for `tcp_nat_session` reverse NAT, while external replies egress the wire as before. The whole path does not rely on switch hairpinning.

Caveats when using hairpin:

- **Egress policies still apply.** If an active `global_deny_out` covers the node IP, hairpin access is blocked regardless of sandbox `allow_out` or `operator_allow_out`; exclude the node IP from `deny_out` if hairpin access is needed. Otherwise, the caller's sandbox policy applies. Node-local addresses are not added automatically.
- **L7 domain rules on the node IP are not supported**: a hairpin packet classified as L7-proxied traffic is reset directly because the host stack cannot reach hostPort.
- The SNAT ephemeral port range (starting at `30000`) does not overlap the hostPort range (`20000`--`29999`), so replies on the primary NIC ingress never false-match `remote_port_mapping`.
- Each hairpin connection creates a regular SNAT session pair (egress + ingress), reclaimed by the existing session reaper on timeout; the generation semantics on sandbox rollback match ordinary egress connections.

For the user-facing access options and operational steps, see the
[sandbox-to-sandbox guide](../guide/sandbox-to-sandbox.md).

---

## 8. TAP Device Lifecycle

Each sandbox gets a dedicated TAP device that serves as its sole network interface on the host side. CubeVS manages the full lifecycle of these devices.

**Registration.** `AddTAPDevice` registers sandbox metadata and initializes per-TAP IP policy and steering maps. Global rules are maintained separately.

**Filter attachment.** Once the TAP device exists at the OS level, `AttachFilter(ifindex)` creates a clsact qdisc on it and attaches the `from_cube` TC filter. From this point on, every packet the sandbox sends is intercepted.

**Teardown.** `DelTAPDevice(ifindex, ip)` removes the per-sandbox policy maps and the device-registry entries. Active sessions referencing this TAP device are left in place -- the session reaper cleans them up when they time out, which avoids an expensive full-map scan at teardown time.

---

## 9. Initialization

`cubevs.Init()` is called once when Cubelet's embedded network runtime starts (during network plugin / `NetworkController` startup). It loads and pins the three BPF programs and their maps under `/sys/fs/bpf/`, injecting host-specific values (sandbox IP and gateway IP, cube-dev interface index/IP/MAC, host NIC interface index/IP/MAC, next-hop gateway MAC) into the BPF bytecode before load. It then attaches the shared TC filters: `from_envoy` to cube-dev's egress, and `from_world` to the host NIC's ingress. Per-TAP `from_cube` filters are attached later, one at a time, as sandboxes are created (§8).

---

## 10. ARP Proxy

Sandboxes are assigned a link-local IP (`169.254.68.6`) with `169.254.68.5` as their default gateway. Since these addresses exist only inside the TAP device's point-to-point link, there is no real host at `169.254.68.5` to answer ARP requests -- and, unlike a bridge-based setup, there is no shared L2 segment on which such a request could be flooded.

`from_cube` acts as the ARP responder: when the sandbox asks *"Who has 169.254.68.5?"*, the filter constructs an ARP reply on the fly, filling in the sender MAC with the cube-dev gateway MAC, and redirects it back out the TAP. The sandbox now has a valid ARP entry for its gateway and can send IP packets normally, all of which are then handled by the egress path in §2.1.

---

## 11. Summary

CubeVS achieves sandbox network isolation through a three-layer eBPF architecture:

```mermaid
graph TB
    subgraph "Host"
        EG["CubeEgress proxy /<br/>Host probes"]
        CD["cube-dev<br/>(from_envoy)"]
        NIC["Host NIC<br/>(from_world)"]
    end

    subgraph "Sandbox TAP Devices"
        T1["TAP 1<br/>(from_cube)"]
        T2["TAP 2<br/>(from_cube)"]
        T3["TAP N<br/>(from_cube)"]
    end

    subgraph "Sandboxes"
        S1["Sandbox 1"]
        S2["Sandbox 2"]
        S3["Sandbox N"]
    end

    EG --> CD
    CD --> T1 & T2 & T3
    T1 --> S1
    T2 --> S2
    T3 --> S3
    S1 --> T1
    S2 --> T2
    S3 --> T3
    T1 & T2 & T3 -->|SNAT| NIC
    NIC -->|Reverse NAT| T1 & T2 & T3
    NIC --> EXT["External Network"]
    EXT --> NIC
```

The design rests on two ideas:

- **The kernel selects the path.** eBPF enforces IP policy, steers TCP and handles NAT, sessions and ARP. CubeEgress enforces domain and application policy without learning addresses from guest DNS.
- **Each sandbox is isolated end-to-end.** Its own TAP device, its own policy maps, its own sessions -- no shared bridge or switch stands between two sandboxes on the same host.
