# CubeVS Network Model

Cube-Sandbox isolates each sandbox with its own virtual network, giving every instance private connectivity to the outside world while enforcing per-sandbox security policies entirely in kernel space. The subsystem that makes this possible is **CubeVS** -- a purpose-built network virtualization layer composed of three eBPF programs, a set of shared BPF maps, and a Go control-plane library.

This document explains the architecture, traffic paths, NAT model, policy engine, and lifecycle management that together form the CubeVS network.

---

## 1. Architecture Overview

### 1.1 Design Goals

Traditional container networking stacks (Linux Bridge, OVS, iptables-based NAT) add per-packet overhead that grows with the number of tenants on a host. CubeVS replaces that stack with three small, cooperating eBPF programs attached at strategic points in the kernel data path:

- **No shared bridge or software switch** -- Each sandbox is directly attached to the kernel data path through its own TAP device, avoiding the broadcast domain and per-hop cost of bridge-based designs.
- **Kernel-space policy enforcement** -- Network policies are evaluated in eBPF before a packet ever reaches userspace, keeping CPU overhead minimal.
- **Scalable NAT** -- SNAT port allocation uses a lock-protected pool with collision-resistant insertion, avoiding the iptables rule explosion that plagues large deployments.

### 1.2 The Three BPF Programs

CubeVS attaches one BPF program to each of the three network boundaries a packet can cross on a host:

| Program | File | Attach Point | Direction | Role |
|---------|------|-------------|-----------|------|
| `from_cube` | `mvmtap.bpf.c` | TC ingress on each TAP device | Sandbox --> Host | Policy check, DNS inspection, SNAT, session creation, ARP proxy |
| `from_world` | `nodenic.bpf.c` | TC ingress on primary host NIC (and TC egress on `cube-router` when enabled) | External --> Host | Reverse NAT, port-mapping inbound DNAT, inbound activity accounting (`mvm_meta.last_active_ns`), tracked DNS response interception for Cubelet learning |
| `from_envoy` | `localgw.bpf.c` | TC egress on cube-dev | Host --> Sandbox | Handle host-side traffic to sandboxes: CubeEgress proxy replies, same-node CubeProxy direct traffic (`SandboxIP:containerPort`), and host readiness/liveness probes; update mapped-port inbound activity (skipping `SO_MARK`-marked internal Cubelet probes) |

### 1.3 The Go Control Plane

The `cubevs/` Go package wraps the BPF lifecycle:

- **`Init()`** loads and pins the three BPF object files, injects host-specific constants (IPs, MACs, interface indices), and attaches the shared TC filters.
- **`AddTAPDevice()` / `DelTAPDevice()`** register and deregister sandbox TAP devices, including their metadata and network policies (both CIDR-based and domain-based).
- **`AttachFilter()`** creates the clsact qdisc on a TAP device and attaches the `from_cube` TC filter.
- **`SetSNATIPs()`** populates the SNAT IP pool.
- **Port-mapping APIs** (`AddPortMapping`, `DelPortMapping`, ...) update the port-mapping tables at runtime.
- **Reapers** run as background goroutines: one sweeps expired NAT sessions, another sweeps expired DNS-learned policy entries.

### 1.4 BPF Maps

The three programs share state through pinned BPF maps under `/sys/fs/bpf/`. These pinned maps fall into nine functional groups:

| Group | Maps | Purpose |
|-------|------|---------|
| Device registry | `mvmip_to_ifindex`, `ifindex_to_mvmmeta` | IP-to-device and device-to-metadata lookups for each sandbox |
| NAT sessions | `egress_sessions`, `ingress_sessions` | Bidirectional 5-tuple session tracking (see §3) |
| SNAT pool | `snat_iplist` | SNAT IPs and per-IP source-port waterlines |
| Direct-egress neighbor cache | `direct_neigh` | On-link neighbor MAC cache and userspace scanner scheduling state for direct egress |
| Port mappings | `remote_port_mapping`, `local_port_mapping` | Static NAT rules for services the sandbox exposes (see §7) |
| Global policy | `global_egress` | Pinned node-wide LPM trie for the denylist and allowlist, checked before sandbox rules (see §5) |
| L3/L4 policy | `allow_out_v3`, `deny_out` | Per-sandbox IP/CIDR, port-scoped, and L7 allow/deny lists (see §5) |
| L7 / domain policy & DNS learning | `dns_allow_v2`, `dns_query_track`, `dns_learn_ipchk`, `dns_track_rl`, `dns_events`, `dns_tail_calls` | Per-sandbox domain rules, pending DNS queries, node-level DNS learning server IP check, per-sandbox DNS tracking rate limit, perf event array handing DNS response frames to Cubelet, and DNS parser tail-call jump table (see §6) |
| Sandbox traffic metrics | `sandbox_metrics` | Per-sandbox ingress/egress packet, byte, drop, and SNAT port-allocation failure counters keyed by sandbox IP |

In addition, the DNS tail-call pipeline uses three unpinned per-CPU scratch maps internally (`dns_query_scratch`, `dns_query_state`, `dns_response_state`).

Entries in `allow_out_v3` carry an optional expiration, which lets DNS-learned rules share the map with statically configured ones.

Maps are pinned so that programs loaded at different times (for example, per-TAP filters loaded after `Init()`) can share state through the filesystem.

---

## 2. Traffic Flows

### 2.1 Egress: Sandbox to External Network

When a sandbox process opens a connection to the outside world, the packet takes the following path:

```mermaid
graph LR
    A["Sandbox<br/>169.254.68.6:src_port"] -->|raw packet| B["TAP Device"]
    B -->|TC ingress| C["from_cube<br/>(mvmtap.bpf.c)"]
    C -->|SNAT + policy + session| D["Host NIC"]
    D --> E["External Network"]
```

**Step by step:**

1. The sandbox sends a packet with source IP `169.254.68.6` (the fixed internal address) and a source port chosen by its TCP/UDP stack.
2. The packet enters the TAP device and hits the `from_cube` TC ingress filter.
3. `from_cube` checks the destination. If it is the sandbox gateway (`169.254.68.5`), the filter redirects the packet into `cube-dev` so the host stack can handle it.
4. For all other destinations, `from_cube`:
   - For UDP/53 from a sandbox with DNS learning enabled, **inspects the DNS query** first (see §6), then evaluates sandbox policy while creating the NAT session.
   - For other traffic, **evaluates network policy** against the destination IP (see §5). Traffic that policy has marked for inspection by the L7 transparent proxy (CubeEgress) is redirected into `cube-dev` instead of being NATed directly; the host-side proxy picks it up from there. CubeEgress requires the compute-node Linux kernel to be **5.4.259 or later**. See [Egress Proxy · Host kernel](../guide/security-proxy.md#host-kernel).
   - **Creates or updates a NAT session** in `egress_sessions` and `ingress_sessions`.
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

`from_world` handles three key paths:

- **Port-mapped inbound DNAT** -- On the primary host NIC, TCP traffic first checks `remote_port_mapping` by destination port. On a match, this is an inbound connection to an exposed sandbox service: a client SYN installs a `PORT_MAPPING_PACKET` session in `egress_sessions` (later packets update conntrack state; unsolicited non-SYN packets without an active session are reset or dropped), the filter DNATs the destination to the sandbox's listen port and redirects to the TAP, and updates `mvm_meta.last_active_ns` (throttled to 1s granularity) for inbound activity accounting.
- **Session-based reverse NAT** -- Packets that do not match a port mapping (and replies arriving from `cube-router`) are looked up in `ingress_sessions` and `egress_sessions` by 5-tuple. On a match, the filter updates conntrack state, reconstructs the original sandbox-side 5-tuple, performs reverse DNAT, and redirects the packet to the correct TAP device.
- **Tracked DNS response interception** -- For UDP reverse-NAT replies from source port `53`, `from_world` tail-calls into the DNS response pipeline via `dns_tail_calls` to check `dns_query_track`. For a learnable positive A reply, the datapath finishes reverse NAT, uploads the frame to Cubelet via `dns_events`, and returns `TC_ACT_SHOT` to withhold direct kernel delivery until Cubelet writes `allow_out_v3` and injects the frame onto the sandbox TAP (see §6).

### 2.3 Host-to-Sandbox Traffic

Three kinds of host-side traffic reach a sandbox through `cube-dev`, all handled by `from_envoy`:

```mermaid
graph LR
    A["CubeEgress proxy<br/>Same-node CubeProxy direct<br/>Host readiness/liveness probes"] -->|packet| B["cube-dev"]
    B -->|TC egress| C["from_envoy<br/>(localgw.bpf.c)"]
    C -->|DNAT to sandbox IP<br/>redirect| D["TAP Device"]
    D --> E["Sandbox"]
```

In all three cases `from_envoy` rewrites the destination to the sandbox's internal IP (`169.254.68.6`) and redirects the packet to the sandbox's TAP. They differ in session tracking and source-address handling:

- **CubeEgress proxy replies.** When outbound HTTP/HTTPS from the sandbox is redirected to the L7 transparent proxy (CubeEgress) on the host, CubeEgress relays the connection to the real remote server and receives the reply. It then forwards the reply back into the sandbox through `cube-dev`, keeping the real remote IP as the source (via `IP_TRANSPARENT`). `from_envoy` advances TCP conntrack state for L7 (and node-local identity) sessions (sending RST for stale pre-rollback sessions) and **preserves this source IP**, so the sandbox sees the reply as if it came directly from the remote peer.
- **Same-node CubeProxy / same-host direct traffic (`SandboxIP:containerPort`).** When same-node CubeProxy or a same-host caller connects directly to `SandboxIP:containerPort`, traffic leaves through `cube-dev` into `from_envoy`. `from_envoy` DNATs the destination to `169.254.68.6` (rewriting the source to `169.254.68.5` only when the source is `cube-dev`'s own IP, otherwise preserving the original source) and redirects to the target TAP.
- **Host-originated readiness/liveness probes.** The host itself sends readiness and liveness probes to sandbox services. These packets originate from the host stack and leave through `cube-dev` with `cube-dev`'s own address as the source. `from_envoy` **rewrites the source to the sandbox gateway** (`169.254.68.5`), so the sandbox sees the probe as coming from its default gateway.

In addition, for inbound traffic destined to a mapped sandbox listen port (matching `local_port_mapping`, excluding L7 and node-local reply sessions), `from_envoy` updates `mvm_meta.last_active_ns` (throttled to 1s granularity) to track inbound sandbox activity. Internal Cubelet probe sockets carrying `SO_MARK` (`0xCE030000` by default, mask `0xFFFF0000`) are explicitly skipped so internal health probes do not refresh sandbox idle timers.

---

## 3. Session Tracking

CubeVS maintains stateful connection tracking so that reply packets can be correctly reverse-NATed and so that stale connections are cleaned up.

### 3.1 Dual-Map Design

Two maps work in tandem:

- **`egress_sessions`** is the primary session table. The key is the original 5-tuple as seen from the sandbox side. The value holds the full NAT state: SNAT IP and port, TAP ifindex, timestamps, TCP state, and a flag for active-close handling.
- **`ingress_sessions`** is the reverse-lookup table. The key is the 5-tuple as seen from the external side. The value stores just enough information to reconstruct the `egress_sessions` key and perform the reverse NAT. L7 entries also carry `l3_fallback`, which CubeEgress reads when an intercepted request is not itself an L7 target. Fallback applies only that L3 allow or deny. CubeVS still pins this map at `/sys/fs/bpf/ingress_sessions` and publishes a second pin of the same map at `/sys/fs/bpf/cube-egress/ingress_sessions`. CubeEgress mounts only the `/sys/fs/bpf/cube-egress` subdirectory.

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

When a session expires, the reaper deletes both the `egress_sessions` and `ingress_sessions` entries (port-mapping sessions exist only in `egress_sessions` with no `ingress_sessions` entry, and are removed from `egress_sessions` under the same TCP timeouts). If the session was not in a normal terminal state (for example, `ESTABLISHED` timing out without a FIN), the reaper logs a warning. It also monitors session count and alerts when occupancy exceeds 80% of the map's capacity.

---

## 4. SNAT and DNAT

### 4.1 SNAT: Outbound Address Translation

Every outbound packet from a sandbox must be rewritten with a routable source address before it can leave the host. CubeVS performs this in `from_cube` using a pool of up to four SNAT IPs.

**IP selection** is deterministic per sandbox: `index = jhash(sandbox_ip) % 4`. All connections from the same sandbox therefore use the same SNAT IP, which simplifies external firewall rules and logging.

**Port allocation** uses a separate cursor for each SNAT IP slot, even when slots share an address. The cursor starts at 30000 and supplies the candidate for the first probe. If the reverse-flow key is already in `ingress_sessions`, each retry picks a random port from 30000 through 65535. Each probe advances the cursor under a BPF spin lock to the port after its candidate, wrapping from 65535 to 30000. If all 10 probes fail, the packet is dropped.

After a successful allocation, `from_cube` updates the IP and transport headers in place and redirects the packet to the host NIC.

### 4.2 DNAT: Inbound Address Translation

DNAT occurs in three contexts:

1. **Host-to-sandbox traffic** (`from_envoy` on cube-dev) -- The destination IP is rewritten to the sandbox's internal IP (`169.254.68.6`). The source is either preserved (CubeEgress proxy replies and direct traffic not sourced from `cube-dev`'s IP) or rewritten to the sandbox gateway (host-originated probes and direct traffic sourced from `cube-dev`'s IP); see §2.3.
2. **Session reply traffic** (`from_world` on host NIC) -- The destination IP and port are rewritten from the node's SNAT address back to the sandbox's original source address and port, using the reverse-lookup in `ingress_sessions`.
3. **Port-mapped traffic** (`from_world` on primary host NIC) -- For services exposed via port mapping, `from_world` looks up `remote_port_mapping`, creates or updates a `PORT_MAPPING_PACKET` session in `egress_sessions` (no `ingress_sessions` entry; only a client SYN may open a session, while unsolicited non-SYN packets are reset/dropped), rewrites the destination to `169.254.68.6:sandbox_listen_port`, updates inbound activity, and redirects to the TAP. `from_cube` validates port-mapping replies against that `egress_sessions` entry, and the session reaper cleans up expired entries using the TCP conntrack timeouts in §3.3.

---

## 5. Network Policy (CIDR-based)

CubeVS enforces per-sandbox outbound network policies entirely in kernel space, using LPM (Longest Prefix Match) tries for CIDR-based rules.

### 5.1 Architecture

Each sandbox can have two LPM tries associated with its TAP device:

- **`allow_out_v3`** -- An allow list keyed by `(destination IP, destination port, protocol)` with longest-prefix match. A row is an IP/CIDR (`/32` or shorter, any port and protocol), an exact `(ip, port, TCP)/58` L7 row carrying `L7_REQUIRED`, or an exact `(ip, port, proto)/56` port-scoped `allow_out` entry such as `203.0.113.10:993:tcp`. The previous release wrote L7 rows as `/56`, and older releases wrote `(ip, port)/48`; the datapath still honours those until a sandbox's policy is next converged. If the destination matches, the packet is allowed regardless of the deny list. Entries can carry an expiration, which is how DNS-learned rules (§6) coexist with static ones in the same map.
- **`deny_out`** -- A deny list of destination CIDRs. If the destination matches (and it was not in the allow list), the packet is dropped.

Both are implemented as hash-of-maps keyed by TAP ifindex, so policy updates for one sandbox never touch the maps belonging to other sandboxes.

### 5.2 Evaluation Order

After handling internal gateway traffic and mapped-port replies, CubeVS checks each outbound packet:

1. `global_egress`: longest matching mask wins; identical keys favor the denylist. A winning denylist match rejects before sandbox policy. An allowlist match or no match continues to sandbox evaluation, including L7.
2. Sandbox `allow_out_v3`: allow or redirect to CubeEgress according to the matched flags.
3. Sandbox `deny_out`: reject matches; otherwise allow by default.

Changes to `global_egress` apply to established flows on the next outgoing packet. A denial or change between direct NAT and L7 retires the session. Private ranges are not unconditionally blocked; see [Global egress policy](../guide/network-policy.md#platform-global-egress-policy).

### 5.3 Policy Configuration

When a TAP device is registered or its policy is updated, the caller provides an `MVMOptions` struct with:

- `AllowInternetAccess` -- if `false`, a blanket `0.0.0.0/0` deny rule is installed in `deny_out`.
- `AllowOut` -- IPv4/CIDRs, domain names (see §6), and port-scoped entries such as `host:993:tcp` or `host:icmp`.
- `L7AllowOut` -- a list of `L7Target` entries naming each L7 host (single IPv4 or domain) plus optional `(port, scheme)` tuples; single-IP hosts write `(ip, port, TCP)/58` L7 rows into `allow_out_v3`, while domain hosts write `L7_REQUIRED` rules into `dns_allow_v2`.
- `DNSCatchAll` -- optional `*` catch-all DNS domain rule and its explicit or default `(port, scheme)` port set.
- `DenyOut` -- list of IPv4/CIDR deny rules.

Cubelet syncs the pinned `global_egress` trie before recovery. It unpins the legacy `global_deny_out` map only after successful sync and attachment of all filters. With `common.global_egress_policy.deny_enabled: true` (the default on new node deployments), global `deny_out` CIDRs are denylist entries. The global allowlist `common.operator_allow_out` supplies CIDR or single-IP TCP/UDP port or ICMP allowlist entries. Explicit IPv4 `common.default_dns_servers` are added to the allowlist for TCP/UDP 53. A port-scoped allowlist entry is more specific than an IPv4 `/32`. Disabled enforcement leaves the trie empty. After a new node enables the denylist by default, put a denied-range service's CIDR, single IP as `IP/32`, or `IP+protocol+port` on the global allowlist. If compute nodes or control-plane services use public IPs, add those addresses as `IP/32` or CIDRs to the denylist.

Cubelet reconciles all three inputs from one hot-reloaded snapshot. Map writes are not atomic and do not rewrite installed sandbox policies. At policy installation or update, Cubelet merges the global allowlist into `allow_out_v3` regardless of enforcement, preserving L7. Automatic sandbox DNS grants require domain rules and use the saved resolver on updates. Neither caller DNS nor caller `allow_out` creates a global exception.

Policies can be updated at runtime by updating the inner LPM tries and bumping `mvm_meta.policy_version`, without detaching or reloading BPF programs.

---

## 6. Network Policy (Domain-based)

CIDR rules are not enough when a service's IPs are dynamic (CDNs, cloud APIs). CubeVS therefore also supports **domain-based** allow rules that are learned from the sandbox's own DNS traffic.

### 6.1 How It Works

Domain rules are stored per sandbox in `dns_allow_v2`, an LPM trie keyed by reversed lower-case domain name. Two shapes are supported:

- Exact match, for example `qq.com` -- matches only `qq.com`.
- Wildcard prefix, for example `*.qq.com` -- matches subdomains such as `a.qq.com` but not the apex.

When the sandbox sends a DNS query, `from_cube` first checks sandbox DNS learning flags, that the UDP payload is long enough for a DNS header (`dns_payload_offset`), and `global_egress`. When `dns_learn_ipchk` requires a server IP check, the query enters the learning pipeline only if `allow_out_v3` has a static `/56` row (`key_prefixlen == 56`, `expires_at_ns == 0`) for `(resolver IP, 53, UDP)`. A `/56` LPM lookup can fall back to a broader `/48` or `/32` row; those hits do not authorize learning. If learning is skipped, the query follows ordinary UDP NAT and the DNS reply is returned to the guest; under deny-all, a later connection to the resolved IP then fails. If learning is allowed, `dns_handle_query` extracts the queried name and looks it up in `dns_allow_v2`. If the name is allowed, the query id and source port are recorded in `dns_query_track`. When the response comes back, `from_world` matches it against `dns_query_track`. A learnable positive A reply is not forwarded to the sandbox: the kernel hands the frame to Cubelet, which inserts each resolved IP into the sandbox's `allow_out_v3` with an expiration derived from the DNS TTL and injects the frame onto the TAP. The DNS reaper sweeps expired entries in the same way the NAT session reaper sweeps stale connections.

Cubelet is on this delivery path. While it is stopped, DNS for names that match a domain rule is blocked. Names that match no rule, and negative or truncated replies, are still forwarded by the datapath. Addresses already learned stay in the kernel map until their TTL expires.

Because DNS-learned rules land in the same `allow_out_v3` map as static CIDRs, the fast path in §5 does not need any special case for them.

### 6.2 Zero Cost When Unused

DNS interception is opt-in per sandbox. Both `from_cube` and `from_world` gate the entire DNS pipeline on a single flag in the sandbox's metadata (`dns_policy_flags`), which is set only when the caller configures domain rules. If it is not configured, DNS packets take the ordinary UDP path with no extra parsing, no `dns_query_track` bookkeeping, and no per-packet lookup into `dns_allow_v2`. Sandboxes that only use CIDR policy pay nothing for the domain-policy machinery.

---

## 7. Port Mapping

Sandboxes are not directly reachable from outside the host. When a sandbox needs to expose a service, CubeVS provides port mapping -- a static NAT rule that forwards traffic arriving at a specific host port to a specific sandbox port.

### 7.1 Dual Mappings

Two BPF maps support port mapping:

- **`remote_port_mapping`** maps a host port to a (TAP ifindex, sandbox listen port) pair. Used by `from_world` to route inbound connections to the right sandbox.
- **`local_port_mapping`** maps (TAP ifindex, sandbox listen port) back to the host port. Used by `from_cube` to SNAT replies from a mapped listen port when an active inbound port-mapping session exists; unsolicited non-SYN packets without a session are dropped.

### 7.2 Inbound Flow

1. An external client sends a packet to `node_ip:host_port`.
2. `from_world` looks up `remote_port_mapping[host_port]` and reads the sandbox's `vm_ip` and current rollback generation `version` from `ifindex_to_mvmmeta`.
3. `from_world` looks up or creates a `PORT_MAPPING_PACKET` session in `egress_sessions` (no `ingress_sessions` entry is created; the key's `version` is fixed at `0`, while the rollback generation is stamped in `nat_session.gen`):
   - Only an inbound client `SYN` may open a new session; unsolicited non-`SYN` packets without an active session are reset or dropped to prevent egress policy bypass.
   - Subsequent packets advance the TCP conntrack state (for port mapping, the external client is `IP_CT_DIR_ORIGINAL` and the guest server is `IP_CT_DIR_REPLY`); if `nat_session.gen` no longer matches `mvm_meta.version` (stale after rollback), non-`SYN` packets receive a reset and the stale entry is removed.
4. The filter rewrites the destination to `169.254.68.6:sandbox_listen_port`, redirects to the TAP device, and updates `mvm_meta.last_active_ns`.

On the return path, `from_cube` matches `local_port_mapping` and validates replies against the corresponding active `PORT_MAPPING_PACKET` entry in `egress_sessions`, advancing TCP conntrack state; once the session is missing or expired, non-`SYN` replies are dropped. Port-mapping sessions are reaped by the session reaper (§3.3) using the standard TCP conntrack timeouts (for example, 3 hours for `ESTABLISHED`), so long-lived idle services should configure TCP keepalives shorter than 3 hours.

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

- **Egress policies still apply.** New node deployments deny private node ranges by default. If hairpin access is required, a global-allowlist `operator_allow_out` entry for `<nodeIP>:<hostPort>:tcp` can defer to sandbox policy without excluding the whole node. Sandbox `allow_out` alone cannot override a winning global denylist match.
- **L7 domain rules on the node IP are not supported**: a hairpin packet classified as L7-proxied traffic is reset directly (the L7 proxy resolves external services; the host stack cannot reach hostPort).
- The SNAT ephemeral port range (starting at `30000`) does not overlap the hostPort range (`20000`--`29999`), so replies on the primary NIC ingress never false-match `remote_port_mapping`.
- Each hairpin connection creates a regular SNAT session pair (egress + ingress), reclaimed by the existing session reaper on timeout; the generation semantics on sandbox rollback match ordinary egress connections.

For the user-facing access options and operational steps, see the
[sandbox-to-sandbox guide](../guide/sandbox-to-sandbox.md).

---

## 8. TAP Device Lifecycle

Each sandbox gets a dedicated TAP device that serves as its sole network interface on the host side. CubeVS manages the full lifecycle of these devices.

**Registration.** When the sandbox runtime creates a new sandbox, it calls `AddTAPDevice(ifindex, ip, id, version, options)`, which writes the sandbox's metadata into `ifindex_to_mvmmeta` and `mvmip_to_ifindex`, and initializes the per-sandbox policy maps (CIDR and domain rules) from `options`. Global rules are maintained separately.

**Filter attachment.** Once the TAP device exists at the OS level, `AttachFilter(ifindex)` creates a clsact qdisc on it and attaches the `from_cube` TC filter. From this point on, every packet the sandbox sends is intercepted.

**Teardown.** `DelTAPDevice(ifindex, ip)` removes the per-sandbox policy maps and the device-registry entries. Active sessions referencing this TAP device are left in place -- the session reaper cleans them up when they time out, which avoids an expensive full-map scan at teardown time.

---

## 9. Initialization

`cubevs.Init()` is called once when Cubelet's embedded network runtime starts (during network plugin / `NetworkController` startup). It loads and pins the three BPF programs and their maps under `/sys/fs/bpf/`, injecting host-specific values (sandbox IP and gateway IP, cube-dev interface index/IP/MAC, host NIC interface index/IP/MAC, next-hop gateway MAC) into the BPF bytecode before load. After `ingress_sessions` is pinned, Init also exports a second pin of that map under `/sys/fs/bpf/cube-egress` for CubeEgress. A failure on that export pin fails Init and is reported as a CubeEgress export-pin error. It then attaches the shared TC filters: `from_envoy` to cube-dev's egress, and `from_world` to the host NIC's ingress. Per-TAP `from_cube` filters are attached later, one at a time, as sandboxes are created (§8).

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
        EG["CubeEgress proxy / Same-node CubeProxy /<br/>Host probes"]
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

- **Data-path decisions live in the kernel.** Policy evaluation, NAT, session tracking, and ARP resolution happen in eBPF. DNS for a controlled domain is the exception: the kernel tracks the query and drops the learnable reply, and Cubelet writes the allow entry and injects the frame. While Cubelet is stopped, DNS for those domains is blocked. The Go control plane otherwise manages lifecycle and periodic cleanup.
- **Each sandbox is isolated end-to-end.** Its own TAP device, its own policy maps, its own sessions -- no shared bridge or switch stands between two sandboxes on the same host.
