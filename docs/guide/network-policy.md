# Egress Network Policy

Cube Sandbox egress control is not a single switch. It is a chain formed by **API validation, template merging, Cubelet embedded network runtime programming, the CubeVS eBPF data plane, and the CubeEgress L7 proxy**. Once you understand this chain, it becomes much easier to predict whether a packet will be forwarded directly, rejected, ignored by DNS learning, or redirected into the HTTP/HTTPS proxy.

This page explains:

- How users configure egress policy from the SDK / API.
- How `allow_out`, `deny_out`, and `rules` are merged and programmed.
- How CubeVS decides, step by step, in the `from_cube` direction.
- How DNS domain allow-listing and A-record learning work.
- Which traffic reaches CubeEgress and which traffic does not.
- Common configuration examples and troubleshooting steps.

For request-level L7 behavior such as full HTTP/HTTPS rule matching, audit logs, header injection, and TLS CA handling, see [Egress Proxy (Filtering & Secrets)](./security-proxy.md). This page focuses on the network-layer path that makes proxy routing possible.

## Overall architecture

After egress traffic leaves the sandbox, it roughly follows this path:

```mermaid
flowchart LR
    A[Sandbox process] --> B[TAP device]
    B --> C[CubeVS from_cube]
    C -->|direct L3/L4 egress| D[SNAT + host NIC]
    C -->|L7_REQUIRED TCP 80/443| E[cube-dev]
    E --> F[Host TPROXY]
    F --> G[CubeEgress]
    G --> H[External service]
    D --> H
```

Each component has a distinct responsibility:

| Component | Responsibility |
| --- | --- |
| CubeAPI | Receives SDK/API requests, maps the network configuration, and forwards a CubeMaster request. |
| CubeMaster | Merges template network configuration with the current create request and schedules the sandbox through Cubelet embedded network runtime. |
| Cubelet embedded network runtime | Converts `CubeNetworkConfig` into CubeVS `MVMOptions`, extracts network reachability targets from L7 `rules`, and registers or updates the TAP eBPF maps. It is also on the DNS delivery path for controlled domains: it learns the A records and injects the reply back onto the TAP. While Cubelet is stopped, DNS for those domains is blocked. |
| CubeVS | Runs in the host eBPF data plane. It enforces per-sandbox L3/L4 allow/deny policy, tracks DNS queries for configured domains, session/NAT, TCP RST rejection, and L7 proxy routing decisions. A learnable reply for a controlled domain is not forwarded here; Cubelet delivers it. |
| CubeEgress | Transparent HTTP/HTTPS proxy. It only receives TCP traffic that CubeVS marked as requiring L7 checks (TCP/80 and TCP/443 by default, or a rule's custom port), then evaluates the complete `rules` list. |

A key point: **active outbound policy decisions happen in the `from_cube` direction**, after sandbox traffic enters the TAP device. The host-NIC `from_world` direction mainly handles reverse NAT for existing sessions, port-mapped inbound traffic, and DNS response learning. It is not the primary allow/deny decision point for outbound policy.

## User-facing configuration fields

At sandbox creation time, these fields jointly control egress behavior:

| Field | Where to set it | Layer | Meaning |
| --- | --- | --- | --- |
| `allow_internet_access` | `Sandbox.create(allow_internet_access=...)` | CubeVS | Whether public internet egress is allowed by default. Defaults to `true`. When set to `false`, CubeVS installs a `0.0.0.0/0` deny-all rule and relies on explicit allow targets to punch holes. |
| `allow_out` | `network["allow_out"]` | CubeVS | Explicitly allowed IPv4 addresses, CIDRs, or DNS names. IP/CIDR targets go into `allow_out_v3`; domain targets go into `dns_allow` and become temporary IP allows through DNS query/response learning. An entry can also be limited to one port and protocol, such as `203.0.113.10:993:tcp` (see [Port- and protocol-scoped entries](#port-and-protocol-scoped-entries)). |
| `deny_out` | `network["deny_out"]` | CubeVS | Explicitly denied IPv4 addresses or CIDRs. Domain names and port-scoped entries are not accepted here. |
| `rules` | `network["rules"]` | CubeVS + CubeEgress | HTTP/HTTPS L7 rules. CubeVS only extracts `match.sni` / `match.host` as network reachability targets and attaches the L7 flag; CubeEgress evaluates the complete match/action rule. |

CubeVS evaluates the base IP policy in this order:

1. **Platform global policy (`global_allow_out` → `global_deny_out`)**: evaluated before any sandbox rule:
   - A `global_allow_out` match permits direct egress, skipping global deny and all sandbox checks, including L7 interception. DNS tracking and learning still run.
   - Otherwise, if `deny_enabled=true`, a `global_deny_out` match rejects the packet. Only undecided traffic reaches the sandbox policy.
2. **Sandbox `allow_out_v3`**: the lookup key is the destination IP, port and protocol, and the longest match wins. If it matches, the packet is allowed. If the matched entry carries the `L7_REQUIRED` flag, the TCP connection is redirected to CubeEgress.
3. **Sandbox `deny_out`**: if it matches, the packet is rejected. TCP is reset when possible; non-TCP is dropped.
4. **Default allow if neither matches**: unless `allow_internet_access=false` installed `0.0.0.0/0` in `deny_out`.

::: warning Global grants apply even to offline sandboxes
The global allowlist is always active. Even with `allow_internet_access=false`, a sandbox can reach globally allowed services, including platform DNS resolvers added at bootstrap. Adding `0.0.0.0/0` to the global allowlist permits **all IPv4 egress**, bypassing global denies, sandbox denials and CubeEgress L7 processing. Review the [platform policy](#platform-global-egress-policy) before relying on isolation.
:::

## Entry limits

Before changing a sandbox's eBPF maps, CubeVS counts the final unique map keys produced from `allow_out`, `deny_out`, and the network targets extracted from `rules`. Limit errors propagate back through Cubelet, CubeMaster, and CubeAPI to the sandbox create caller.

| Final map counter | Limit |
| --- | --- |
| `global_allow_out` / `global_deny_out`: cluster lists, including any seeded DNS grants | `512` entries each |
| `network.allow_out_v3`: allow rows from `allow_out`, explicit custom DNS and `rules[].match.host/sni`: one per IP/CIDR, one per L7 (host, port), one per port-scoped entry | `8192` entries |
| `network.deny_out`: unique sandbox deny keys, including deny-all when set | `8192` entries |
| `network.dns_allow`: unique domain keys from `allow_out` (port-scoped domain entries included) plus `rules[].match.host/sni` | `1024` entries |

The DNS inner trie has `1024` domain-rule entries. DNS policy mode is stored separately in `ifindex_to_mvmmeta`, so `dns_allow` no longer reserves an entry for a mode marker.

Equivalent targets are deduplicated by their final map key. For example, `198.51.100.1` and `198.51.100.1/32` are one IP key, while domain keys are lowercased and ignore a trailing dot.

Over-limit errors identify the final map counter, actual count, and maximum:

```text
network.allow_out_v3 exceeds maximum entries: got 8193, max 8192
network.deny_out exceeds maximum entries: got 8193, max 8192
network.dns_allow exceeds maximum entries: got 1025, max 1024
```

## Configuration syntax

### `allow_out`

Use `allow_out` for L3/L4 reachability. It accepts:

- IPv4 addresses, such as `1.1.1.1`, internally treated as `/32`.
- IPv4 CIDRs, such as `203.0.113.0/24`.
- DNS names, such as `api.example.com`.
- Leading `*.` wildcard DNS names, such as `*.example.com`.

Wildcard domains match subdomains only, not the apex domain:

| Config | Matches | Does not match |
| --- | --- | --- |
| `*.example.com` | `api.example.com`, `a.b.example.com` | `example.com` |
| `example.com` | `example.com` | `api.example.com` |

Domains are lowercased and trailing dots are removed. Only valid DNS names are accepted. Dotted-decimal strings that are not valid IPv4 addresses, such as `999.999.999.999`, are rejected or ignored depending on where they appear.

When `allow_out` contains a DNS name, the request must also establish a deny-all fallback. Do one of the following:

- Set `allow_internet_access=false`; CubeVS will install `0.0.0.0/0` in `deny_out` automatically.
- Or explicitly include `0.0.0.0/0` in `deny_out`.

This is required because domain `allow_out` entries are learned into temporary IP allow entries after DNS A responses. Without a deny-all fallback, unmatched destinations would still be allowed by the default-allow policy, making the domain allow list misleading.

Cubelet never adds platform DNS servers to a sandbox allow list, even for a domain rule. Under deny-all, check that the cluster grants both `<resolver>:53:udp` and `<resolver>:53:tcp`, or explicitly allow them in the sandbox if global policy permits. A **custom IPv4 resolver explicitly configured for the sandbox** (for example, template `dns`) automatically gets both sandbox entries, even without domains. They do not open other ports or override a global deny. Sandboxes created on the new version retain both entries across policy replacements. For older sandboxes, see [upgrade compatibility](#upgrade-compatibility).

::: warning `/etc/hosts` names are not domain `allow_out` entries
Template `--host` entries and CubeAPI `hosts` are written to `/etc/hosts`. The sandbox resolves those names locally, so they never produce the DNS A query CubeVS uses to learn an address. Listing the hostname in `allow_out`, in a port-scoped domain entry, or as an L7 `host` / `sni` does not allow traffic to it.

Allow the address itself: an IPv4 address, a CIDR, or a port-scoped IP such as `10.0.0.8:443:tcp`. The built-in internal CIDR denials above still apply, so a private address needs that explicit IP allow even when `allow_internet_access` is on.
:::

#### Port- and protocol-scoped entries

An `allow_out` entry can limit a single IPv4 address or a domain to one destination port and protocol:

| Entry | Allows |
| --- | --- |
| `203.0.113.10:993:tcp` | TCP 993 to `203.0.113.10` only |
| `imap.example.com:993:tcp` | TCP 993 to every address DNS learns for `imap.example.com` |
| `*.example.com:465:tcp` | TCP 465 to every learned address of a subdomain of `example.com` |
| `8.8.8.8:53:udp` | UDP 53 to `8.8.8.8` only |
| `8.8.8.8:icmp` | ICMP echo to `8.8.8.8` only |

Rules:

- A port must come with a protocol, and `tcp` / `udp` must come with a port. `host:993` and `host:tcp` are rejected.
- `icmp` takes no port. `host:0:icmp` and `host:993:icmp` are rejected.
- The port is a decimal number in 1-65535 without leading zeros. Protocol names are case-insensitive.
- The host must be a single IPv4 address or a domain (a leading `*.` is allowed). A single address may also be written as `/32`, such as `10.0.0.56/32:3000:tcp`. Wider CIDRs are rejected.
- Static IPv4 L4 entries have no eight-port cap; the `8192`-row sandbox allow map still applies. The limit remains 8 port-scoped entries per domain and 8 distinct `(port, scheme)` pairs per L7 host.
- `deny_out` does not accept port-scoped entries.
- A port-scoped domain entry is a domain entry, so it also needs the deny-all fallback above.

Under deny-all, a port-scoped entry opens only that port and protocol: other ports, other protocols and ICMP to the same host stay denied. A plain entry for the same host (`203.0.113.10` or `imap.example.com`) still allows every port and protocol, because both entries apply.

The traffic is plain NAT and never passes CubeEgress, so it works for any TCP or UDP protocol, including IMAPS, SMTPS and DNS. For HTTP/HTTPS policy use `rules` instead. A `tcp` entry on the same host and port as an L7 rule is rejected, because the passthrough would bypass CubeEgress; for example, `api.example.com:443:tcp` together with a rule for `api.example.com` on 443. When the two only meet at run time, for example an L7 domain that resolves to an IP with a port-scoped entry, the L7 rule wins.

Limits:

- Enforcement is per IP. `imap.example.com:993:tcp` allows TCP 993 on the learned addresses, so another name served from the same address is reachable on that port too.
- Domain entries need DNS answers from the tracked resolver. A connection to a hard-coded IP that was never learned is denied.
- Only ICMP echo is supported.
- The syntax is a CubeSandbox extension. The E2B SDKs pass it through unchanged to CubeSandbox, but E2B Cloud does not accept it.
- Rolling back to a release without port-scoped entries drops them. Remove unsupported entries before rollback and verify resolver access afterwards.

### `deny_out`

`deny_out` only accepts IPv4 addresses or IPv4 CIDRs:

```python
network={
    "deny_out": [
        "169.254.169.254/32",
        "10.0.0.0/8",
    ],
}
```

`deny_out` does not accept domain names or port-scoped entries. Domain-based denial would require accounting for DNS resolution, multiple A records, TTLs, CNAMEs, and cache poisoning. The current denial path is a pure IP/CIDR LPM match.

In strict mode with `allow_internet_access=false`, `0.0.0.0/0` is already installed as the fallback deny entry in `deny_out`. Additional narrower `deny_out` entries are usually only documentation of intent and do not make the policy stricter than deny-all; the important configuration is the set of `allow_out` holes or L7 `rules` with `host` / `sni` targets.

### `rules`

`rules` are L7 HTTP/HTTPS rules evaluated by CubeEgress. A rule usually contains:

- `name`: human-readable rule name, used for audit and template merging.
- `match.scheme`: `http` or `https`.
- `match.sni`: TLS SNI. Supports exact domains, leading `*.` wildcard domains, and standalone `*`.
- `match.host`: HTTP Host. Supports domains, `host:port`, IPv4, IPv4 CIDR, leading `*.` wildcard domains, and standalone `*`.
- `match.method`: list of HTTP methods; methods are ORed.
- `match.path`: exact by default; one trailing `*` means prefix match, such as `/v1/*`.
- `action.allow`: `true` allows, `false` rejects.
- `action.audit`: audit level, such as `metadata`, `full`, or `none`.
- `action.inject`: optional header injection, honored only for allowed HTTPS requests when downstream conditions match.

Different match fields are ANDed together. For example, `scheme=https`, `sni=api.example.com`, `method=["POST"]`, and `path=/v1/*` means all those conditions must match.

::: tip Include `host` or `sni` in restricted L7 rules
CubeVS only extracts network reachability from `rules[].match.sni` and `rules[].match.host`. `method`, `path`, and `scheme` are evaluated inside CubeEgress, but they do not tell CubeVS which destination IPs should be allowed or proxy-routed.

Therefore, when `allow_internet_access=false`, each L7 rule that should actually reach an external HTTP/HTTPS service should include `host` or `sni`. A rule with only `method` and `path` may never reach CubeEgress, because the network layer has no destination target to allow.
:::

### Catch-all `*`

`host="*"` or `sni="*"` matches every DNS name. It is not the same as `*.example.com`, which still matches subdomains only.

Use it with `allow_internet_access=false`. Every name the sandbox resolves with a DNS A query is learned, and the ports on those addresses follow the same rules as any other L7 target. A rule that sets `port` opens that port. A rule that omits `port` opens the default for its scheme (`http` → 80, `https` → 443). Omitting both `port` and `scheme` opens TCP/80 and TCP/443. A connection that never sends a DNS query — a cached address or a literal public IP — is not allowed.

`*` can carry credential injection, under the same gates as a named host. Exact names and `*.example.com` rules still take priority over `*`.

## Control-plane merge and programming flow

From a user request to eBPF maps, the flow looks like this:

```mermaid
flowchart TD
    A[SDK/API request] --> B[CubeAPI map request]
    B --> C[CubeMaster request]
    C --> D[Merge template CubeNetworkConfig]
    D --> F[Cubelet translates CubeNetworkConfig]
    F --> DNS{Explicit sandbox IPv4 DNS?}
    DNS -->|Yes, even without domain rules| ADD[Add UDP and TCP 53 to AllowOut]
    DNS -->|No| E[Cubelet NetworkRuntime EnsureNetwork]
    ADD --> E
    E --> G[Cubelet runtime cubeVSTapRegistration]
    G --> H[Extract L7 allow targets from rules]
    H --> I[CubeVS AddTAPDevice / UpsertTAPDevice]
    I --> J[Validate final unique map keys]
    J --> K[allow_out_v3 / deny_out / dns_allow maps]
    E --> L[CubeEgress receives full rules]
```

### 1. CubeAPI mapping and forwarding

CubeAPI receives `SandboxNetworkConfig`. Configure network policy as follows:

```python
network={
    "allow_out": ["api.example.com"],
    "deny_out": ["203.0.113.0/24"],
    "rules": [...],
}
```

CubeAPI maps the request into CubeMaster's `CubeNetworkConfig` and forwards `allow_out`, `deny_out`, and the complete `rules` list.

### 2. CubeMaster template merging

If the template also carries a `CubeNetworkConfig`, CubeMaster merges template configuration with the current request:

- `allowInternetAccess`: request value overrides the template value when explicitly set.
- `allowOut`: request entries are appended to template entries and deduplicated by string.
- `denyOut`: request entries are appended to template entries and deduplicated by string.
- `rules`: request rules are placed before template rules. If both contain the same `name`, CubeEgress matches the request rule first because the rule list uses first-match-wins semantics. The template rule with the same name is not overwritten or removed; it remains later in the merged list.

The merged `CubeNetworkConfig` is sent to Cubelet embedded network runtime. CubeVS validates the final unique eBPF map keys after the embedded network runtime extracts L7 reachability targets.

### 3. Cubelet embedded network runtime extracts CubeVS targets

Cubelet embedded network runtime receives `CubeNetworkConfig` and constructs CubeVS `MVMOptions`:

- `AllowInternetAccess`: defaults to `true` when omitted.
- `AllowOut`: merged `allowOut` plus `<ip>:53:udp` and `<ip>:53:tcp` for each explicitly configured sandbox IPv4 resolver, even without domain rules. Platform DNS defaults add no sandbox entries.
- `DenyOut`: copied from merged `denyOut`.
- `L7AllowOut`: extracted from every `rules[].match.sni` and `rules[].match.host`.

L7 target extraction works as follows:

| Source | Handling |
| --- | --- |
| `match.sni` | Accepts only valid domains or leading `*.` wildcard domains; lowercases and removes a trailing dot; IPs are not accepted. |
| `match.host` as `host:port` | Strips the port and keeps the host. |
| `match.host` as IPv4 | Keeps it as an IP `/32` target. |
| `match.host` as IPv4 CIDR | Keeps the CIDR. |
| `match.host` as domain or `*.` wildcard domain | Normalizes it into a lowercase domain target. |
| Invalid host/SNI | Not programmed as a CubeVS target. |

For example:

```python
rules = [
    Rule(match=Match(sni="API.Example.COM."), action=Action(allow=True)),
    Rule(match=Match(host="gateway.example.com:8443"), action=Action(allow=True)),
    Rule(match=Match(host="1.2.3.4:443"), action=Action(allow=True)),
    Rule(match=Match(host="10.1.2.3/8"), action=Action(allow=True)),
]
```

extracts targets similar to:

```text
api.example.com
gateway.example.com
1.2.3.4
10.0.0.0/8
```

The difference from plain `allow_out` is that these targets carry the `L7_REQUIRED` flag.

### 4. CubeVS map programming

Cubelet embedded network runtime finally programs different sources into different maps:

| Source | Map | `L7_REQUIRED`? | Purpose |
| --- | --- | --- | --- |
| `allow_out` IPv4/CIDR | `allow_out_v3[ifindex]` | No | Allow direct L3/L4 egress. |
| `allow_out` port-scoped IP (`ip:port:proto`, `ip:icmp`) | `allow_out_v3[ifindex]` as an exact `(ip, port, proto)/56` row | No | Allow only that port and protocol, as plain NAT. |
| `allow_out` port-scoped domain | `dns_allow[ifindex]` tracking entry; learned IPs as `(ip, port, proto)/56` rows | No | Track matching DNS A queries and allow only that port and protocol on the learned IPs. Needs the same deny-all fallback as any domain. |
| `allow_out` domain | `dns_allow[ifindex]` | No | Track matching DNS A queries and learn response A records into `allow_out_v3`. Requires `allow_internet_access=false` or explicit `deny_out=["0.0.0.0/0"]` so non-learned IPs are not default-allowed. |
| `rules[].match.host/sni` IPv4/CIDR | `allow_out_v3[ifindex]` as `(ip, port, TCP)/56` rows | Yes | Allow TCP to the rule's ports (80/443 by default) and route it to CubeEgress. |
| `rules[].match.host/sni` domain | `dns_allow[ifindex]` | Yes | Track matching DNS A queries and learn IPs with the L7 flag without changing unrelated DNS names. |
| `deny_out` | `deny_out[ifindex]` | N/A | Reject matching destination IP/CIDR unless allow matched first. |
| Explicit custom DNS | `allow_out_v3[ifindex]` | No | Allow TCP and UDP port 53, independently of domain rules. |
| `allow_internet_access=false` | `deny_out[ifindex]` | N/A | Install `0.0.0.0/0` deny-all. |

If the same IP/CIDR appears in both plain `allow_out` and an L7 rule target, CubeVS preserves the `L7_REQUIRED` flag. Static `allow_out` entries do not expire; DNS-learned entries have `expires_at_ns` and expire according to DNS TTL.

## Updating the policy of a running sandbox

`PUT /sandboxes/{sandboxID}/network` replaces the egress policy of a sandbox that is already running. The body is the same `network` object accepted at create time, and it is a **replacement, not a patch**: a field you leave out is cleared.

```bash
curl -X PUT "$CUBE_API/sandboxes/$SANDBOX_ID/network" \
  -H 'Content-Type: application/json' \
  -d '{"allowInternetAccess": false, "allowOut": ["api.example.com"], "denyOut": ["0.0.0.0/0"]}'
```

::: warning Leaving out `allowInternetAccess` restores internet access
Omitting this flag removes the sandbox's implicit `0.0.0.0/0` deny-all. Unless another deny matches, even an update meant only to change `allowOut` can restore public and private access. This update does not change global policy. Sandboxes created on the new version also retain explicit custom DNS grants.

There is no shorter way around this: `denyOut` is cleared on omission too, so switching to an explicit `"denyOut": ["0.0.0.0/0"]` still has to be sent every time. Keeping a sandbox isolated means sending the complete desired policy on every update, `"allowInternetAccess": false` included.
:::

The policy fields sit at the top level here, not under `network` as they do when creating a sandbox. That matches E2B's update endpoint, so a client written against either SDK reaches the same wire format; E2B's own create nests them the same way ours does, so the asymmetry is upstream's rather than ours. `allowPublicTraffic` and `maskRequestHost` are CubeSandbox extensions that E2B's update schema does not carry.

`rules` accepts either shape: CubeEgress's list of rules, or E2B's `{host: [{transform: {headers: {...}}}]}` mapping. The list stays canonical, because E2B's mapping cannot express a deny verdict, an audit level, or any match beyond the host — sending our rules in that shape would silently drop them. An E2B mapping is converted to equivalent allow-and-inject rules named `e2b-transform-<host>`.

The SDKs expose it as `sandbox.update_network(...)` (Python), `sandbox.updateNetwork(...)` (Node) and `sandbox.UpdateNetwork(...)` (Go), each taking the whole policy as one object with `allow_internet_access` inside it — the same shape as E2B's `update_network`.

### What happens to connections that are already open

CubeVS checks global policy on **every outbound packet**, including established flows. A grant or withdrawal takes effect on the next outgoing packet after the node applies it, even if the sandbox policy generation has not changed. Sandbox updates separately bump `mvm_meta.policy_version` so existing sessions are rechecked against the changed sandbox rules.

- **Still allowed on the same path** — the session continues.
- **No longer allowed, or its verdict changed** (for example a host that moved between plain SNAT and L7 interception) — the session is retired immediately: both directions of its conntrack state are deleted, so replies stop being delivered and the 4-tuple is free for a reconnect. TCP is answered with an RST, matching how every other unreachable TCP packet is handled, so the guest fails fast instead of stalling on retransmits; UDP and ICMP have nothing to reset and are dropped.

A verdict *change* retires the flow rather than migrating it, because the SNAT and L7 paths disagree about both the reply tuple and which side terminates the TCP connection. The reconnect that follows is evaluated against the new policy like any new flow.

Re-evaluation is driven by traffic, not pushed: an idle established connection is only judged when the sandbox next sends on it. A connection that is open but silent therefore stays in the session table until it either sends again or times out normally.

Two consequences worth planning for:

- **Removing a domain revokes the addresses that name taught.** Those IPs leave the allow map when the update is applied, unless another live name still holds the same address. The removal blocks traffic only together with a deny-all or another deny; under default-allow, deleting the learned row does not reject the IP.
- **Rows recovered after a lost snapshot are the exception.** They were copied from the live map and have no QName, so a later domain revocation does not drop them. They stay until their expiry. Recovery caps that expiry at 24 hours, because a row written by the previous in-kernel learner can carry a much longer TTL.
- **The update is not transactional across planes.** CubeEgress is updated before CubeVS, and the durable state is written last, so a failure leaves the sandbox on a state no more permissive than the old and new policies combined. Replaying the same request converges; a Cubelet restart re-applies the last policy that was successfully persisted.

## How `from_cube` decides and forwards

`from_cube` is the TC eBPF program attached to sandbox TAP ingress. Every packet sent by the sandbox enters this program first. You can think of it in these stages:

```mermaid
flowchart TD
    A[Packet from sandbox TAP] --> B{IPv4?}
    B -->|No, ARP| C[ARP proxy reply]
    B -->|No, other| X[Drop]
    B -->|Yes| D[Lookup sandbox metadata]
    D --> E{Destination is sandbox gateway?}
    E -->|Yes| F[Internal cube-dev path]
    E -->|No| G{Local port-mapping reply?}
    G -->|Yes| H[SNAT to host mapped port and redirect]
    G -->|No| GP{Platform global policy}
    GP -->|Denied| J[TCP RST / Drop non-TCP]
    GP -->|Global allow| N
    GP -->|No match| I[Sandbox allow_out_v3 then deny_out]
    I -->|Denied TCP| J
    I -->|Denied non-TCP| K[Drop]
    I -->|Allowed| L{TCP + L7_REQUIRED?}
    L -->|Yes| M[Redirect original packet to cube-dev ingress]
    L -->|No| N{UDP DNS query?}
    N -->|Yes| O[Track matching DNS A queries]
    O --> P[UDP NAT]
    N -->|No| Q[TCP/UDP/ICMP NAT]
    P --> R[Redirect host NIC]
    Q --> R
```

### 1. Non-IPv4 and ARP

CubeVS mainly handles IPv4 egress. ARP requests are answered directly by eBPF so the sandbox can resolve its gateway. Other non-IPv4 packets and fragmented IPv4 packets are dropped.

### 2. Sandbox gateway / cube-dev traffic

If the destination is the sandbox gateway `169.254.68.5`, this is the internal `cube-dev` path and is not treated as normal public egress. The current logic allows only:

- ICMP echo (ping).
- TCP non-SYN packets.

TCP SYN and other protocols are dropped. Allowed internal packets are DNATed to `cubegw0_ip` and redirected to `cube-dev`.

### 3. Local port-mapping replies

For TCP traffic from a mapped sandbox listen port, `from_cube` forwards replies when an active inbound port-mapping session exists, performing port SNAT and redirecting to the host NIC. After that session is gone, including when it times out, further replies are dropped. This applies even when global denies are off. Use TCP keepalives shorter than the three-hour idle timeout for long-lived HostPort connections.

### 4. Egress network policy

Normal external traffic is checked against the platform global policy (`global_allow_out` → `global_deny_out`) first. Traffic denied globally is rejected immediately (TCP is reset and existing sessions are closed; non-TCP is dropped).

Global allows go directly to NAT, retaining DNS tracking. Only packets without a global verdict enter sandbox evaluation:

1. Look up `(destination IP, destination port, protocol)` in `allow_out_v3[ifindex]` with LPM. The longest match wins: an exact `(ip, port, proto)/56` row (an L7 port or a port-scoped entry), then a legacy `(ip, port)/48` L7 row written by an older release, then an `ip/32` or subnet row.
   - If matched and not expired: allow.
   - If the value contains `NET_POLICY_FLAG_L7_REQUIRED`, the TCP connection is routed to the proxy.
   - A port-scoped row allows only its port and protocol; every other port and protocol to the host continues to the checks below.
   - An L7 entry authorizes TCP only. UDP and ICMP to the same IP are allowed only when a plain `allow_out` entry (an IP, a CIDR, or a domain) also covers that IP; otherwise they continue to the `deny_out` check below.
2. If allow did not match, look up the destination IP in `deny_out[ifindex]` with LPM.
   - If matched: reject.
3. If neither allow nor deny matched: default allow.

For rejected packets:

- TCP: CubeVS tries to synthesize a TCP RST back to the sandbox, so user space usually sees `Connection refused` or an immediate connection failure instead of a long timeout.
- UDP/ICMP: the packet is dropped.

::: tip TCP non-SYN packets without a session
For outbound TCP NAT, only a first packet with `SYN && !ACK && !FIN && !RST` can create a new session. Later TCP packets must find an existing entry in `egress_sessions`. If the sandbox sends a non-SYN TCP packet without a session, CubeVS returns a TCP RST instead of creating a new connection.

This logic happens in the `from_cube` direction. The `from_world` direction only reverse-NATs replies that match `ingress_sessions`; packets without a match are generally passed back to the kernel instead of being evaluated as outbound policy rejects.
:::

### 5. L7 proxy path

CubeVS does not use the normal SNAT path when a TCP packet satisfies all of these conditions:

- No global rule decided the packet and it matched a sandbox `allow_out_v3` row.
- The matched value carries `L7_REQUIRED`.
- The destination port is one of the rule's TCP ports (`80` / `443` by default).

Instead, CubeVS redirects the original packet to `cube-dev` ingress. Host TPROXY rules then match `iif cube-dev + dport 80/443` and hand the connection to CubeEgress. CubeEgress evaluates the full `rules` grammar: `scheme`, `sni`, `host`, `method`, `path`, `action`, `audit`, and `inject`.

### 6. Normal NAT/session path

TCP/UDP/ICMP traffic that does not require L7 proxying goes through CubeVS NAT/session tracking:

- TCP: only SYN creates a session; later packets update the TCP conntrack state.
- UDP: the first outbound packet creates an `UNREPLIED` session; the first reply moves it to `REPLIED`.
- ICMP: only Echo Request is handled; the identifier is used as the session-key port equivalent.

SNAT rewrites the sandbox source address `169.254.68.6` to a routable host SNAT IP, allocates a dynamic source port, and redirects the packet to the host NIC.

## DNS domain allow-listing and learning

Domain policy is the easiest part to misunderstand. CubeVS does not directly "allow a domain", because real packets only carry destination IPs. Instead, it **tracks configured DNS A queries and learns matching A-record answers into temporary IP allow entries**. DNS names that are not configured are not blocked at DNS time; they simply do not create learned IP allow entries.

### DNS allow map layout

Each sandbox has a `dns_allow[ifindex]` inner map. It is an LPM trie keyed by reversed domain names:

| Config | Reversed-key idea | Match semantics |
| --- | --- | --- |
| `example.com` | `moc.elpmaxe\0` | Exact match for `example.com`. |
| `*.example.com` | `moc.elpmaxe.` | Matches subdomains such as `api.example.com`, not `example.com`. |

`dns_allow` stores only domain rules and rule-specific flags such as `L7_REQUIRED`, and `NET_POLICY_FLAG_PORT_RULE` for a tracking-only entry of a domain that has only port-scoped `allow_out` entries (the learner reads the domain's ports from its own index, not from this map). The sandbox-level DNS policy mode is stored in `ifindex_to_mvmmeta[].dns_policy_flags`:

| Mode | Domain sources | Query behavior | Learning behavior |
| --- | --- | --- | --- |
| Off | No `allow_out` domains and no L7 rule domains | DNS follows normal UDP egress. | No DNS response learning. |
| Track | At least one `allow_out` domain (port-scoped included) or L7 rule domain | No filtering by query name; only matching A queries are tracked. | Matching A-record responses are learned into `allow_out_v3`; L7 flags are preserved. |

Both `allow_out` domains and L7 rule domains enable DNS learning. Neither source turns DNS itself into an allow-list, and CubeVS no longer returns synthetic NXDOMAIN for unmatched domains.

### DNS query path

**Tracking does not grant resolver access.** `from_cube` checks global and sandbox egress policy for the resolver's IP and UDP/53 first. A global grant skips sandbox checks but not tracking. If the packet is allowed, `from_cube` parses the DNS payload:

1. Only well-formed standard IN A queries are handled.
2. CubeVS parses the QNAME, lowercases it, and reverses it into an LPM-trie key.
3. If the mode is Off, the query follows normal UDP NAT.
4. CubeVS matches the reversed QNAME against the domain rules.
5. If the domain does not match, the query follows normal UDP NAT without creating a pending learning entry.
6. If the domain matches, CubeVS inserts a pending query into `dns_query_track`. The key includes:
   - sandbox ifindex
   - DNS server IP
   - UDP source port
   - DNS ID
   - QNAME hash
7. The pending query lifetime is `10` seconds.
8. The query then continues through UDP NAT to the real DNS server.

As a result, DNS resolution for unrelated domains still succeeds if normal UDP egress is available. In strict domain allow-list configurations, the failure point for unrelated destinations is the later IP connection: because no DNS-learned allow entry is created, the destination IP is rejected by the deny-all fallback.

### DNS response path

DNS responses from the external network enter the host-NIC `from_world` program:

1. `from_world` finds the matching UDP session through `ingress_sessions`.
2. If this is a response from DNS server port `53`, it invokes DNS response learning before reverse NAT.
3. Learning runs only when `ifindex_to_mvmmeta[].dns_policy_flags` has the learning flag and requires the response to match an existing pending query in `dns_query_track`.
4. Only a positive IPv4 A answer is eligible to be learned. AAAA / IPv6 answers are not inserted into `allow_out_v3`.
5. The datapath classifies the reply after reverse NAT:
   - No matching tracked query: forward it to the sandbox.
   - Tracked, but nothing to cache (NXDOMAIN, NODATA, any other non-success rcode, or TC=1): forward it. The guest must see the negative result, and the truncation bit, so its resolver can fall back to TCP.
   - Tracked and learnable: do not forward it. Hand the frame to Cubelet.
6. Cubelet parses the reply and inserts the learned IPs into `allow_out_v3[ifindex]` as the rows the matched rules expand to, with `expires_at_ns` taken from the DNS TTL: an `ip/32` row for a plain domain, an `(ip, port, TCP)/56` row carrying `L7_REQUIRED` for each L7 port, and an `(ip, port, proto)/56` row for each port-scoped entry. It then injects the frame onto the sandbox TAP. The sandbox does not see the reply before that inject.
7. The pending query is deleted when the reply is classified.

If an IP is already a static `allow_out` entry, DNS learning does not turn it into an expiring temporary entry. The static entry remains non-expiring and flags are merged.

::: warning Cubelet is a hard dependency of DNS for controlled domains
A controlled domain is any name that matches a `dns_allow` rule: an `allow_out` domain, an L7 `host` or `sni`, a `*.suffix` wildcard, or the `*` catch-all. The learnable positive reply for that name is removed from the kernel path. Only Cubelet writes the allow entry and injects the frame back onto the TAP.

While Cubelet is stopped, those replies are dropped and DNS for controlled domains fails. A `*` catch-all makes that every name. Names that match no rule are not tracked, and their DNS still follows ordinary UDP forwarding. NXDOMAIN, NODATA, other non-success replies, and truncated replies are still forwarded by the datapath. Static IP/CIDR rules and addresses already learned stay in the kernel maps, so traffic to those addresses continues until the learned TTL expires. New resolutions of controlled domains do not succeed again until Cubelet is running.
:::

### DNS reaping

The Cubelet embedded network runtime / CubeVS user-space side periodically scans:

- `allow_out_v3`: removes expired DNS-learned temporary entries.
- `dns_query_track`: removes pending queries that did not receive a response within `10` seconds.

Therefore, if a domain has a short DNS TTL, the corresponding IP allow entry also expires quickly; a later access must trigger another DNS query and learning cycle.

::: warning IPv4 A records are the learned target today
The dynamic domain authorization path learns IPv4 A-record answers only. IPv6 / AAAA answers are not inserted into `allow_out_v3`, and `deny_out` remains an IPv4/IP-CIDR policy.
:::

## Which traffic reaches CubeEgress

Global allows use direct NAT and global denies reject traffic. The table and examples below describe traffic left to the sandbox policy. DNS examples assume the resolver is reachable.

| Traffic | Goes to CubeEgress? | Reason |
| --- | --- | --- |
| TCP destination port `80`, destination IP matches `allow_out_v3` with `L7_REQUIRED` | Yes | HTTP must be evaluated by CubeEgress. |
| TCP destination port `443`, destination IP matches `allow_out_v3` with `L7_REQUIRED` | Yes | HTTPS must be evaluated by CubeEgress using SNI/Host and other rule fields. |
| TCP to a custom port set by `rules[].match.port`, with an L7 row for that `(ip, port)` | Yes | Same as above, on the rule's port and scheme. |
| Any traffic matching a port-scoped `allow_out` entry such as `ip:993:tcp` | No | Plain L3/L4 passthrough with NAT. |
| TCP `80/443`, but destination IP came only from plain `allow_out` without L7 flag | No | It is L3/L4 allowed and NATed directly. |
| TCP ports other than `80/443`, even if the IP came from an L7 target | No | CubeEgress is an HTTP/HTTPS transparent proxy and only intercepts 80/443. |
| UDP/53 DNS queries | No | Handled by CubeVS DNS learning. |
| UDP, ICMP, other TCP ports | No | Handled by CubeVS NAT/session tracking. |
| UDP/ICMP to an IP allowed only by an L7 rule | No | L7 rules authorize TCP only. Such traffic is judged by plain `allow_out`/`deny_out`, so it is rejected under `allow_internet_access=False` unless plain `allow_out` also covers the IP. |
| Traffic matching `deny_out` without a prior allow match | No | Rejected by CubeVS. |
| `from_world` reply traffic | No | Reply direction uses session reverse NAT, not the L7 proxy entry decision. |

::: warning Policy change: L7 rules are TCP-only
CubeEgress is a TCP transparent proxy, so an L7 rule (`rules[].match.host/sni`, including DNS-learned hosts and the `*` catch-all) now authorizes TCP only. Earlier releases also let UDP and ICMP through to the rule's IP and ports without going through CubeEgress, for example QUIC/HTTP3 on UDP/443.

- Under `allow_internet_access=False`, UDP and ICMP to a host that is allowed only by L7 rules are now rejected. HTTP/3 clients fall back to TCP and go through CubeEgress as usual.
- To keep UDP or ICMP to such a host, also list it in plain `allow_out`. The host then keeps L7 interception on the rule's TCP ports, and every other port and protocol is plain SNAT.
- After an upgrade, Cubelet rewrites each running sandbox's existing L7 entries into the TCP-only form the first time it reconciles that sandbox's policy, usually shortly after Cubelet restarts. UDP and ICMP sessions that the rewritten entries no longer allow are retired at that point.
- Until Cubelet has re-attached the upgraded network filter to a sandbox that was already running, that sandbox's L7 traffic (HTTP/HTTPS through CubeEgress) can be briefly interrupted. It recovers once re-attachment completes. New sandboxes are not affected.
:::

Example:

```python
rules = [
    Rule(
        name="allow_api",
        match=Match(scheme="https", sni="api.example.com", host="api.example.com"),
        action=Action(allow=True),
    )
]
```

This rule inserts `api.example.com` into `dns_allow` with `L7_REQUIRED`. The access flow is:

1. The sandbox queries A records for `api.example.com`.
2. With UDP/53 to the resolver allowed, CubeVS records a pending query.
3. The DNS response returns; CubeVS learns an A record, for example `203.0.113.10/32`, with `L7_REQUIRED`.
4. The sandbox connects to `203.0.113.10:443`.
5. `from_cube` matches the L7-marked `allow_out_v3` entry and redirects the packet to `cube-dev`.
6. TPROXY hands the connection to CubeEgress.
7. CubeEgress evaluates the full rule and decides allow/deny/audit/inject.

## Common configuration examples

These examples assume no global rule decides the application traffic. For domain examples, first allow access to the resolver (UDP/53 for learning, TCP/53 for fallback). A domain rule alone does not open either port.

### Example 1: Deny egress by default in one sandbox

Use this for offline code execution or data processing workloads:

```python
from cubesandbox import Sandbox

with Sandbox.create(
    template="tpl_xxx",
    allow_internet_access=False,
) as sb:
    result = sb.commands.run("curl -m 2 https://example.com")
    print(result.stderr)
```

Effect:

- CubeVS installs `0.0.0.0/0` deny-all.
- Global grants still apply, including any platform DNS grants. Explicit custom DNS is allowed at the sandbox level unless denied globally. Check both before treating the sandbox as offline.
- TCP usually receives a fast RST; UDP/ICMP is usually dropped.

### Example 2: Allow only fixed IP/CIDR targets

Use this when only fixed egress services, internal services, or specific DNS servers should be reachable:

```python
from cubesandbox import Sandbox

with Sandbox.create(
    template="tpl_xxx",
    allow_internet_access=False,
    network={
        "allow_out": [
            "1.1.1.1/32",
            "203.0.113.0/24",
        ],
    },
) as sb:
    sb.commands.run("curl http://1.1.1.1")
```

Effect:

- `1.1.1.1/32` and `203.0.113.0/24` are inserted into `allow_out_v3`.
- `0.0.0.0/0` remains in `deny_out` as the fallback deny.
- Allow takes precedence over deny, so these targets remain reachable.

### Example 3: Allow public egress but block sensitive ranges

Use this when general internet access is needed but metadata endpoints or sensitive internal ranges must be blocked:

```python
from cubesandbox import Sandbox

with Sandbox.create(
    template="tpl_xxx",
    allow_internet_access=True,
    network={
        "deny_out": [
            "169.254.169.254/32",
            "10.0.0.0/8",
        ],
    },
) as sb:
    sb.commands.run("curl https://example.com")
```

Effect:

- Public destinations that do not match deny are allowed by default.
- Targets matching `deny_out` are rejected.
- If a target also matches `allow_out`, allow still takes precedence.

### Example 4: Allow only selected domains

Use this when only a few domains should be reachable and HTTP request-level inspection is not needed:

```python
from cubesandbox import Sandbox

with Sandbox.create(
    template="tpl_xxx",
    allow_internet_access=False,
    network={
        "allow_out": [
            "api.github.com",
            "*.example.com",
        ],
    },
) as sb:
    sb.commands.run("curl https://api.github.com")
```

Effect:

- `api.github.com` and `*.example.com` are inserted into `dns_allow`.
- CubeVS tracks matching DNS A queries to the reachable resolver.
- A records from matching DNS responses are temporarily inserted into `allow_out_v3`.
- Later TCP/443 connections to those IPs are NATed directly and do not enter CubeEgress, because plain `allow_out` does not carry the L7 flag.

If an application bypasses DNS and directly connects to an IP that has not been learned through the sandbox DNS path, it will be rejected by deny-all in a strict allow-list configuration.

### Example 5: Use L7 rules to restrict HTTP method and path

Use this when only a specific API path should be callable:

```python
from cubesandbox import Sandbox, Rule, Match, Action

rules = [
    Rule(
        name="allow_deepseek_chat",
        match=Match(
            scheme="https",
            sni="api.deepseek.com",
            host="api.deepseek.com",
            method=["POST"],
            path="/v1/*",
        ),
        action=Action(allow=True, audit="metadata"),
    ),
]

with Sandbox.create(
    template="tpl_xxx",
    allow_internet_access=False,
    network={"rules": rules},
) as sb:
    sb.commands.run("curl -s https://api.deepseek.com/v1/chat/completions")
```

Effect:

- `api.deepseek.com` is extracted from `sni` / `host` as an L7 allow target.
- DNS-learned A-record IPs carry `L7_REQUIRED`.
- TCP/443 enters CubeEgress.
- CubeEgress evaluates `scheme`, `sni`, `host`, `method`, and `path` completely.

### Example 6: L7 deny returns request-level 403

If you want a clear request-level denial instead of a network drop, use a deny rule:

```python
from cubesandbox import Sandbox, Rule, Match, Action

rules = [
    Rule(
        name="deny_example_subdomains",
        match=Match(scheme="https", sni="*.example.net"),
        action=Action(allow=False, audit="metadata"),
    ),
]

with Sandbox.create(
    template="tpl_xxx",
    allow_internet_access=False,
    network={"rules": rules},
) as sb:
    sb.commands.run("curl -i https://api.example.net")
```

Effect:

- Even though `action.allow=False`, `*.example.net` is still programmed as an L7 target in CubeVS.
- TCP/443 can enter CubeEgress.
- CubeEgress matches the deny rule, returns request-level 403, and records audit information.

Without routing the target into CubeEgress, the lower network layer can only drop or reset the connection; it cannot generate an HTTP 403.

### Example 7: Mix L3 allow and L7 rules

```python
from cubesandbox import Sandbox, Rule, Match, Action

rules = [
    Rule(
        name="allow_payment_api",
        match=Match(
            scheme="https",
            sni="pay.example.com",
            host="pay.example.com",
            method=["POST"],
            path="/api/payments/*",
        ),
        action=Action(allow=True, audit="full"),
    ),
]

with Sandbox.create(
    template="tpl_xxx",
    allow_internet_access=False,
    network={
        "allow_out": [
            "1.1.1.1/32",        # e.g. DNS resolver or fixed service
            "downloads.example.com",
        ],
        "deny_out": ["203.0.113.0/24"],
        "rules": rules,
    },
) as sb:
    sb.commands.run("curl https://pay.example.com/api/payments/create")
```

Effect:

- `1.1.1.1/32` is statically allowed and does not enter CubeEgress.
- `downloads.example.com` is allowed through DNS learning and does not enter CubeEgress.
- `pay.example.com` is learned through DNS with `L7_REQUIRED`, so TCP/443 enters CubeEgress.
- `203.0.113.0/24` is rejected unless a more specific destination was allowed first.

## Behavior cheat sheet

Unless specified, assume no global match or other grants. Domain examples assume a reachable resolver and a fresh UDP A query; domain `allow_out` entries also require a deny-all fallback.

| Config | Target | Result |
| --- | --- | --- |
| `deny_enabled=false`, global `allow_out=["10.20.0.5:443:tcp"]`, sandbox `deny_out=["0.0.0.0/0"]` and an L7 rule for that address | TCP `10.20.0.5:443` | Direct NAT. The grant overrides sandbox deny and skips CubeEgress, including audit and injection. |
| `deny_enabled=true`, global `deny_out=["10.0.0.0/8"]`, sandbox `allow_out=["10.20.0.5"]` | `10.20.0.5` | Rejected unless a global allow matches first. |
| `allow_internet_access=False`, platform DNS, no sandbox DNS grant | Resolver UDP/TCP 53 | Only globally granted traffic passes. Without a grant, even a matching domain cannot be learned. |
| `allow_internet_access=False`, explicit custom IPv4 DNS, no domain rules | Resolver UDP/TCP 53 | Both are allowed by the sandbox, subject to global policy. No other ports are opened. |
| `allow_internet_access=True`, no `allow_out`/`deny_out`/`rules` | Normal public IP | Allowed by default, NATed directly. |
| `allow_internet_access=False`, no allow targets | Any public IP | Rejected by `0.0.0.0/0`. TCP RST, non-TCP drop. |
| `allow_internet_access=False` + `allow_out=["1.1.1.1"]` | `1.1.1.1` | Allowed, NATed directly. |
| `allow_internet_access=False` + `allow_out=["api.example.com"]` | DNS first, then learned IP | Allowed after DNS A response is learned, NATed directly. |
| `allow_internet_access=False` + `allow_out=["203.0.113.10:993:tcp"]` | `203.0.113.10` | Only TCP 993 is allowed, NATed directly. Other ports, UDP and ICMP are rejected. |
| `allow_internet_access=False` + `allow_out=["imap.example.com:993:tcp"]` | DNS first, then learned IP | Only TCP 993 to the learned IP is allowed after the DNS A response is learned. |
| `allow_out=["api.example.com:443:tcp"]` + `rules` for `api.example.com` on 443 | - | Rejected: the passthrough would bypass CubeEgress. |
| `allow_internet_access=False` + `rules` contains `sni="api.example.com"` | `api.example.com:443` | DNS-learned IP carries L7 flag; TCP/443 enters CubeEgress. |
| `allow_internet_access=False` + `rules` contains `sni="api.example.com"` | `api.example.com` over UDP/443 (QUIC) or ICMP | Rejected: L7 rules authorize TCP only. Add `api.example.com` to plain `allow_out` to allow it. |
| `rules` only has `path="/v1/*"`, no `host`/`sni` | Strict allow-list | May never reach CubeEgress because CubeVS has no network target to allow. |
| `deny_out=["203.0.113.0/24"]` | `203.0.113.10` | Rejected unless allow matched first. |
| `allow_out=["203.0.113.10"]` + `deny_out=["203.0.113.0/24"]` | `203.0.113.10` | Allowed because allow has priority. |
| `allow_out=["*.example.com"]` | `example.com` | Does not match. |
| `allow_out=["*.example.com"]` | `api.example.com` | Matches. |

## Observability and troubleshooting

### Inspect CubeVS maps

`cubevsmapdump` is the host-side tool for inspecting CubeVS business maps. It is installed into the normal command path by the release/install package, so use it directly on a deployed node:

```bash
sudo cubevsmapdump --list-maps
sudo cubevsmapdump --map global_allow_out,global_deny_out
sudo cubevsmapdump --map dns_allow_v2,dns_query_track,allow_out_v3,deny_out
sudo cubevsmapdump --ifindex tapxxx --map dns_allow_v2,allow_out_v3,deny_out
```

Useful fields:

| Field | Meaning |
| --- | --- |
| `global_allow_out` | Always-active `spec.allow_out`. Matching traffic skips global denial and sandbox policy. |
| `global_deny_out` | `spec.deny_out` if `deny_enabled=true`, otherwise empty. |
| `ifindex_to_mvmmeta[].dns_policy_flags` | Raw sandbox-level DNS policy mode flags. |
| `ifindex_to_mvmmeta[].dns_learning_enabled` | Whether DNS response learning is enabled for this sandbox. |
| `dns_allow_v2[].rules[].domain` | Domain policy rule installed for the sandbox. |
| `dns_allow_v2[].rules[].l7_required` | Whether IPs learned from this domain should later enter CubeEgress. |
| `dns_allow_v2[].rules[].port_rule` | The entry only tracks DNS for a port-scoped domain entry and grants nothing by itself. |
| `dns_allow_v2[].enabled` / `learning_enabled` / `flags` | Compatibility view derived from `ifindex_to_mvmmeta`, not entries stored in `dns_allow`. |
| `dns_query_track` | DNS queries currently waiting for responses; usually short-lived. |
| `allow_out_v3[].entries[].expires_at_ns` / `expires_in` | `0` or empty means static allow; non-zero means DNS-learned temporary entry. |
| `allow_out_v3[].entries[].cidr` | The row key: `ip/56:port:proto` for an exact row (an L7 port or a port-scoped entry), `ip/48:port` for a legacy L7 row, otherwise the IP/CIDR. |
| `allow_out_v3[].entries[].l7_required` | Whether TCP flows matching this row enter CubeEgress. |
| `deny_out` | Current sandbox deny CIDRs, including deny-all if configured. |

### Check services

```bash
sudo systemctl status cube-sandbox-cubelet.service
sudo systemctl status cube-sandbox-cube-egress.service
sudo systemctl restart cube-sandbox-compute.target
```

## Platform global egress policy

The platform policy applies to every sandbox. **The global allowlist takes precedence over the enabled global denylist, and both take precedence over sandbox network policy.** CubeVS forwards allowlisted traffic directly. Otherwise, it blocks traffic that matches an enabled global deny. A sandbox cannot override either decision. Only traffic that neither list decides reaches sandbox policy.

- **Global denylist (`deny_out`):** Protect platform infrastructure, including sandbox hosts and control plane services, from sandbox access. Check whether the 14 default special-use IPv4 ranges cover your actual infrastructure. Add missing ranges or individual addresses (`/32`). Host addresses are not added automatically.
- **Global allowlist (`allow_out`):** Reserve this for the few shared services that every sandbox may access, such as DNS, NTP and package repositories. Grant only the necessary IP addresses, ports and protocols, such as TCP/UDP 53 for DNS and UDP 123 for NTP, rather than an entire service subnet.

Allowlisted traffic **bypasses CubeEgress**. Even if a sandbox HTTP/HTTPS rule matches, CubeEgress does not filter or audit the request, inject headers or supply credentials. Keep services that depend on these features off the global allowlist. A resolver grant preserves DNS learning but does not itself grant access to the addresses returned by DNS.

When one-click or Helm initializes the global policy for the first time, it automatically adds configured or discovered platform IPv4 DNS resolvers to the allowlist on TCP and UDP port 53 only. If discovery fails, follow the warning and add missing grants manually. Later changes to `common.default_dns_servers` do not update the stored policy, and removed grants are not restored automatically. Before switching resolvers, see [Changing platform DNS](#changing-platform-dns).

::: warning Enable global deny protection after verification
`deny_enabled` defaults to `false`: the denylist is stored but not enforced, while the allowlist remains active. Review both lists, confirm that all nodes report `synced` and test DNS and essential services. **We strongly recommend setting `deny_enabled=true` once these checks pass.** Verify that all nodes have applied the new revision and that sandboxes cannot reach protected destinations.
:::

Platform operators can manage the cluster-wide `global_allow_out` and `global_deny_out` policy live — without restarting Cubelet — using `cubeopscli cluster global-egress` or the CubeOps API (`/api/v1/cluster/network/global-egress-policy`):

```bash
# View current policy, revision, and node convergence status
cubeopscli cluster global-egress get

# Replace the whole allow list, including DNS (example revisions only)
cubeopscli cluster global-egress set --allow 10.96.0.10:53:udp --allow 10.96.0.10:53:tcp --allow 10.20.0.5:443:tcp --revision 1

# Update policy from a JSON or YAML spec file
cubeopscli cluster global-egress set --file policy.yaml --revision 2

# Toggle only global denies, leaving grants active
cubeopscli cluster global-egress set --deny-enabled=false --revision 3
cubeopscli cluster global-egress set --deny-enabled=true --revision 4
```

`GET` returns `revision` and `spec`. `PUT` requires the current `revision` and all three fields at the top level (`409 Conflict` on a stale revision). The CLI reads the current policy, preserves omitted fields and submits a complete replacement.

### Example `policy.yaml`

```yaml
# policy.yaml — complete spec for `cubeopscli cluster global-egress set --file`
deny_enabled: true             # default: false; affects deny_out only
deny_out:                      # default: 14 RFC 6890 non-public IPv4 CIDRs; max 512 operator entries
  - 0.0.0.0/8
  - 10.0.0.0/8
  - 100.64.0.0/10
  - 127.0.0.0/8
  - 169.254.0.0/16
  - 172.16.0.0/12
  - 192.0.0.0/24
  - 192.0.2.0/24
  - 192.168.0.0/16
  - 198.18.0.0/15
  - 198.51.100.0/24
  - 203.0.113.0/24
  - 224.0.0.0/4
  - 240.0.0.0/4
allow_out:                     # always active; max 512 entries including DNS
  - 10.96.0.10:53:udp          # port-scoped UDP (<ipv4>[/32]:<port>:udp)
  - 10.96.0.10:53:tcp          # port-scoped TCP (<ipv4>[/32]:<port>:tcp)
  - 10.20.0.5:443:tcp          # direct TCP, even if sandbox L7 rules match
  - 10.20.0.5:icmp             # ICMP (<ipv4>[/32]:icmp)
  - 10.200.0.0/24              # IPv4 CIDR, all ports and protocols
```

Global rules use IPv4 CIDRs, not domains. Only `allow_out` also supports single-address protocol and port rules. The CLI warns about `0.0.0.0/0` in either list. In `allow_out` this overrides **every** sandbox policy; in `deny_out` it blocks all IPv4 egress except global grants when `deny_enabled=true`.

::: warning `--allow` and `--deny` replace the entire list
Repeat `--allow` or `--deny` for every entry to keep, **including DNS grants**. The CLI warns if you remove port 53 entries. They are not automatically restored. To empty a list:

```bash
cubeopscli cluster global-egress set --clear-allow --revision 2
cubeopscli cluster global-egress set --clear-deny --revision 3
```
:::

### Back up, apply and verify

OpsAgent pulls the policy from `GET /internal/v1/cluster/network/global-egress-policy` every 10 seconds by default and atomically writes `dynamicconf/global-egress.json`. Cubelet checks this file every 5 seconds, updates the maps and reports status via heartbeats. `GET /api/v1/nodes` exposes `globalEgress.appliedRevision` and, on error, `globalEgress.lastError`. The CLI uses `applied_revision` and `last_error` in its JSON output.

A node cannot become Ready until Cubelet has successfully applied a real revision greater than zero, even with denies off. A valid cached file qualifies; Ready does not imply the latest revision is synced.

```bash
# 1. Inspect current policy, revision, and per-node convergence
cubeopscli cluster global-egress get

# 2. Save the current spec locally before making changes
cubeopscli cluster global-egress get --json | jq '.spec' > backup-spec.json

# 3. Apply a new spec with optimistic concurrency (--revision must match current revision)
cubeopscli cluster global-egress set --file policy.yaml --revision 1

# 4. Verify convergence using your configured intervals (defaults: 10s OpsAgent pull + 5s Cubelet check)
cubeopscli cluster global-egress get
```

Node convergence states reported by `cubeopscli cluster global-egress get`:

- **`synced`**: `applied_revision` matches the cluster revision and `last_error` is empty.
- **`drifted`**: the revision differs or `last_error` is non-empty. If the file is lost or corrupted after sync, Cubelet retains the last applied maps and reports the error.
- **`unknown`**: the node has not yet reported a global egress status in its heartbeat (for example, an older Cubelet release or a node that has not completed its first sync).

To roll back, re-apply the saved spec using the **current** cluster revision:

```bash
# Roll back to the previous spec using the current revision (e.g. revision 2 -> 3)
cubeopscli cluster global-egress set --file backup-spec.json --revision 2
```

Rollback uses the same pull-and-reconcile pipeline as forward updates (default `10s` OpsAgent pull + `5s` Cubelet reconcile); verify that all nodes reach `synced` at the new revision.

### Adjusting the OpsAgent polling interval (optional)

The `10s` default works for most deployments. To poll every 15 seconds, set `global_egress_reconcile_interval: 15s` at the top level of the OpsAgent YAML file or set the process environment variable below, then restart OpsAgent. A valid environment value takes precedence over YAML. Use a positive duration with a unit, such as `5s` or `1m`. This does not change Cubelet's 5-second check interval.

**One-click deployments** regenerate `ops-agent/conf/config.yaml`, and the OpsAgent service does not read `.one-click.env`. To persist the setting, run `sudo systemctl edit cube-sandbox-ops-agent.service` on each host running OpsAgent. Add this systemd drop-in at the top of the editor:

```ini
[Service]
Environment="OPS_AGENT_GLOBAL_EGRESS_RECONCILE_INTERVAL=15s"
```

Save the file, restart the service and verify its environment:

```bash
sudo systemctl restart cube-sandbox-ops-agent.service
sudo systemctl show cube-sandbox-ops-agent.service -p Environment
```

### First bootstrap and upgrades

For **one-click installs**, set `CUBE_SANDBOX_DNS_SERVERS` in `.env` or the installer environment (for example, `CUBE_SANDBOX_DNS_SERVERS=183.60.83.19 bash install.sh`). Use comma-separated IP addresses. Omit the variable to preserve the installed Cubelet DNS on upgrade or use the package defaults on a fresh install. The first migration on a single host grants TCP/UDP 53 for both old and new IPv4 resolvers. The control plane does not collect DNS settings from separate compute nodes.

For **the first Helm upgrade from `master`**, keep DNS unchanged during bootstrap if possible, then follow [changing platform DNS](#changing-platform-dns). Helm sees only the final `cubeNode.dns.sandbox.nameservers` list. A later list replaces the previous one. If you must switch at bootstrap, add `<old-ip>:53:udp` and `<old-ip>:53:tcp` for each old IPv4 resolver to `cubeNode.network.globalEgressPolicy.initialAllowOut`, keeping any other grants.

CubeOps uses these inputs to seed revision `1` **only when there is no policy in the database**. Restarts, Helm upgrades and node configuration changes never overwrite the stored policy; use the CLI or API to change it. Basic configuration validation still runs: for example, an invalid boolean can prevent CubeOps from starting even with an existing policy. CubeOps parses the initial CSV lists only when seeding.

- `CUBE_OPS_GLOBAL_EGRESS_DENY_OUT_ENABLED`: boolean, default `false` (Helm `cubeNode.network.globalEgressPolicy.denyEnabled`).
- `CUBE_OPS_GLOBAL_EGRESS_INITIAL_DENY_OUT`: comma-separated IPv4 CIDRs. Empty or unset selects the 14 ranges above; literal `[]` selects none. Helm `cubeNode.network.globalEgressPolicy.initialDenyOut` uses `null` for defaults, `[]` for none or a replacement list.
- `CUBE_OPS_GLOBAL_EGRESS_INITIAL_ALLOW_OUT`: extra grants for all sandboxes, comma-separated in one-click (for example, `10.0.0.123:123:udp,10.0.0.80:443:tcp`). In Helm, use `cubeNode.network.globalEgressPolicy.initialAllowOut` with one grant per list item. Omit the variable or use `[]` in Helm for no extra grants. Bootstrap merges and deduplicates these grants with platform DNS (TCP/UDP 53) and migrated operator CIDRs. The 512-entry limit includes these automatic grants. Review broad CIDRs, especially `/0`, before upgrading.
- `CUBE_OPS_GLOBAL_EGRESS_INITIAL_ALLOW_FOLLOW_DNS`: when true, CubeOps uses its Pod resolver configuration as a fallback for DNS grants. Helm uses `cubeNode.dns.sandbox.nameservers` first, then `followNodeDns` when the list is empty. If discovery fails, check the warning and add the actual sandbox resolvers manually via the CLI, preserving existing grants.

### Changing platform DNS

**Rebuild memory snapshot templates that inherited the old platform DNS settings.** Restoring a snapshot preserves its `/etc/resolv.conf`. Even after Cubelet loads the new defaults, new sandboxes created from an old template still use the old resolvers. The global allowlist controls access; it does not change the guest's DNS configuration.

1. **Allow both old and new resolvers first.** Check `cubeopscli cluster global-egress get`. Include `<ip>:53:udp` and `<ip>:53:tcp` in the global `allow_out` for each old and new IPv4 resolver. `set --allow` replaces the entire list, so include all other grants you want to keep. Wait for all nodes to report `synced` before switching.
2. **Update the defaults and rebuild templates.** Change `common.default_dns_servers` on each compute node or update `cubeNode.dns.sandbox.nameservers` in Helm. Once the new settings take effect, rebuild affected memory snapshot templates. Omit `--dns` to continue inheriting platform DNS.
3. **Verify and migrate workloads.** Create a sandbox from the new template, inspect `/etc/resolv.conf` and resolve a hostname used by the workload. Once verified, switch workloads to the new template and replace sandboxes still using the old resolvers.
4. **Remove old grants last.** Keep both sets of resolvers available and allowlisted throughout the transition. Once the old templates are out of use and no running or paused sandbox needs the old resolvers, remove both grants for each retired address. Verify node convergence and DNS resolution again.

### Rolling upgrade checklist from `master`

1. **Review the initial grants.** Back up the old operator lists and actual sandbox resolvers. For Helm upgrades, reuse the previous release's `cubeNode.operatorAllowOut` and check both old and new resolvers as described in [first bootstrap and upgrades](#first-bootstrap-and-upgrades). On separate control and compute hosts, manually combine each host's `common.operator_allow_out` and `common.default_dns_servers` into the initial grants on the control host. Include both DNS protocols for old and new resolvers. Keep `deny_enabled=false`; grants take effect immediately on upgraded nodes.
2. **Upgrade CubeOps first.** With `CUBE_AUTO_MIGRATION=false`, have a privileged account apply the pending CubeDB migrations **before starting the first upgraded CubeOps replica**, including the `Up` DDL in `pkgs/cubedb/migrate/migrations/{mysql,postgres}/20261212150000_create_global_egress_policy.sql` for your database. CubeOps needs `t_cube_cluster_global_egress_policy` at startup. Finish rolling all replicas, then use `cubeopscli cluster global-egress get` to verify the stored policy and correct missing grants via `set`.
3. **Roll OpsAgent and Cubelet in batches.** Where possible, let the upgraded OpsAgent populate `dynamicconf/global-egress.json` before restarting Cubelet. Old Cubelets still use legacy policy, do not enforce global rules and can appear as `unknown`. Upgraded Cubelets no longer merge operator lists or add node-local ranges. Review residual entries in existing sandboxes separately.
4. **Check recovery and readiness.** On restart, Cubelet can apply a valid cached revision even if stale. Without a usable cache, recovery and heartbeats continue, but Ready and new sandbox networking wait for the first successful apply. If the file is lost or corrupted **after** that, Cubelet keeps the last applied maps and reports an error without clearing readiness. Check that OpsAgent restores the file and Cubelet catches up.
5. **Enable global deny protection after verification.** Check `cubeopscli node list --json` for `ReportedReady=true` and `Healthy=true` and `cubeopscli cluster global-egress get` for `synced` at the current revision on every expected node. Resolve missing, `unknown` or `drifted` nodes and test DNS and required services. Then run `cubeopscli cluster global-egress set --deny-enabled=true --revision <current>` and repeat the checks at the new revision.

### Upgrade compatibility

- **Legacy operator grants and L7 rules:** On `master`, `operator_allow_out` entries were merged into sandbox allowlists, so more specific L7 rules could still route traffic through CubeEgress. After migration to the global allowlist, matching traffic goes directly to its destination even with `deny_enabled=false`. Before upgrading, narrow any legacy grants that cover services relying on CubeEgress to avoid losing credential injection or auditing.
- **Custom DNS in existing sandboxes:** Cubelet restores the saved network policy unchanged. Because `master` did not distinguish custom resolvers from platform defaults, Cubelet does not add the old DNS grants back when you first replace the policy or on subsequent replacements. If a custom resolver lacks a global grant, include `<ip>:53:udp` and `<ip>:53:tcp` in the sandbox `allow_out` on every replacement, or recreate the sandbox with its original custom DNS settings. Global denies still apply to sandbox grants.
- **Long-lived HostPort connections:** On `master`, later traffic could rebuild a port-mapping session after idle expiry. The client must now open a new TCP connection, even with both global lists empty. For long idle periods, set the TCP keepalive idle time and probe interval below three hours and make sure the client can reconnect.
