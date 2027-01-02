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
    C -->|L7_REQUIRED TCP rule ports| E[cube-dev]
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

1. **Node-wide denylist and allowlist (`global_egress`)**: the longest matching mask wins; the denylist wins an identical key. A winning denylist match rejects the packet before sandbox policy, even if sandbox policy allows it. An allowlist match, no match, or disabled enforcement continues to step 2. Only the global allowlist `operator_allow_out` and explicit node DNS settings (TCP/UDP 53) can override a denylist match. A sandbox request cannot.
2. **Sandbox `allow_out_v3`**: the lookup key is the destination IP, port and protocol, and the longest match wins (the node global allowlist `operator_allow_out` is merged automatically, and effective sandbox IPv4 DNS TCP/UDP 53 is merged when the policy contains domain `allow_out` entries or L7 domain rules including `*`). If it matches, the packet is allowed. If the matched entry carries the `L7_REQUIRED` flag, the TCP connection is redirected to CubeEgress.
3. **Sandbox `deny_out`**: if it matches, the packet is rejected. TCP is reset when possible; non-TCP is dropped.
4. **Default allow if neither matches**: unless `allow_internet_access=false` installed `0.0.0.0/0` in `deny_out`.

::: warning The global allowlist `operator_allow_out` applies even to offline sandboxes; DNS port 53 is opened only for domain rules
Even with `allow_internet_access=false`, Cubelet layers the node-local global allowlist `common.operator_allow_out` into every sandbox's `allow_out_v3` (subject to a winning global denylist match and CubeEgress L7 rules). Effective sandbox IPv4 DNS grants (`<resolver>:53:udp` and `<resolver>:53:tcp`) are added **only** when the policy contains domain `allow_out` entries or L7 domain rules (including `*`); pure offline or IP-only sandboxes do not open port 53 automatically. Review the [platform policy](#platform-global-egress-policy) before relying on strict isolation.
:::

## Entry limits

Before changing a sandbox's eBPF maps, CubeVS counts the final unique map keys produced from `allow_out`, `deny_out`, and the network targets extracted from `rules`. Limit errors propagate back through Cubelet, CubeMaster, and CubeAPI to the sandbox create caller.

| Final map counter | Limit |
| --- | --- |
| Global denylist `global_egress_policy.deny_out` / global allowlist `operator_allow_out`: node-local lists | `512` entries each |
| `network.allow_out_v3`: allow rows from `allow_out`, effective sandbox IPv4 DNS (when domain rules are configured) and `rules[].match.host/sni`: one per IP/CIDR, one per L7 (host, port), one per port-scoped entry | `8192` entries |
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

When a sandbox policy includes domain `allow_out` entries or L7 domain rules (`match.sni` / domain `match.host`, including catch-all `*`), Cubelet automatically adds `<resolver>:53:udp` and `<resolver>:53:tcp` for each effective IPv4 DNS resolver on that sandbox (platform default `common.default_dns_servers` or explicitly configured custom resolvers) to the sandbox allow list, and retains them across subsequent policy replacements that still contain domain rules. Offline or IP-only sandboxes without domain rules do not open port 53 automatically. These grants do not open other ports or override a winning global denylist match. Only IPv4 resolvers explicitly listed in the node's `common.default_dns_servers` get automatic global TCP/UDP 53 exceptions. A blocked custom resolver needs an entry on the global allowlist. For older sandboxes, see [upgrade compatibility](#upgrade-compatibility).

::: warning `/etc/hosts` names are not domain `allow_out` entries
Template `--host` entries and CubeAPI `hosts` are written to `/etc/hosts`. The sandbox resolves those names locally, so they never produce the DNS A query CubeVS uses to learn an address. Listing the hostname in `allow_out`, in a port-scoped domain entry, or as an L7 `host` / `sni` does not allow traffic to it.

Under sandbox deny-all, allow the address itself: an IPv4 address, a CIDR, or a port-scoped IP such as `10.0.0.8:443:tcp`. Sandbox grants cannot override a winning global denylist match. If the destination is inside the global denylist and every sandbox on this node needs it, add the CIDR, single IP as `IP/32`, or `IP+protocol+port` to the global allowlist `operator_allow_out`.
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
- `match.host`: HTTP Host. Supports domains, `host:port`, a single IPv4 address (including `/32`; wider subnet CIDRs are rejected), leading `*.` wildcard domains, and standalone `*`.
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
    F --> DNS{Domain / L7 domain rule with IPv4 DNS?}
    DNS -->|Yes| ADD[Add UDP and TCP 53 to AllowOut]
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
- `AllowOut`: merged `allowOut`; when the policy contains domain `allow_out` entries or L7 domain rules, Cubelet also appends `<ip>:53:udp` and `<ip>:53:tcp` for each effective sandbox IPv4 resolver (platform default or explicitly configured).
- `DenyOut`: copied from merged `denyOut`.
- `L7AllowOut`: extracted from every `rules[].match.sni` and `rules[].match.host`.

L7 target extraction works as follows:

| Source | Handling |
| --- | --- |
| `match.sni` | Accepts only valid domains or leading `*.` wildcard domains; lowercases and removes a trailing dot; IPs are not accepted. |
| `match.host` as `host:port` | Strips the port and keeps the host. |
| `match.host` as single IPv4 (including `/32`) | Keeps it as a single-host `/32` IP target. |
| `match.host` as wider subnet CIDR (such as `/24`, `/8`) | Rejected: subnet CIDRs are not supported for L7 rules; use a single host IP or a domain name. |
| `match.host` as domain or `*.` wildcard domain | Normalizes it into a lowercase domain target. |
| Invalid host/SNI | Not programmed as a CubeVS target. |

For example:

```python
rules = [
    Rule(match=Match(sni="API.Example.COM."), action=Action(allow=True)),
    Rule(match=Match(host="gateway.example.com:8443"), action=Action(allow=True)),
    Rule(match=Match(host="1.2.3.4:443"), action=Action(allow=True)),
    Rule(match=Match(host="198.51.100.10/32"), action=Action(allow=True)),
]
```

extracts targets similar to:

```text
api.example.com
gateway.example.com
1.2.3.4
198.51.100.10/32
```

Wider subnet CIDRs (such as `10.0.0.0/24` or `10.1.2.3/8`) are rejected by CubeVS at policy creation or update time.

The difference from plain `allow_out` is that these targets carry the `L7_REQUIRED` flag.

### 4. CubeVS map programming

Cubelet embedded network runtime finally programs different sources into different maps:

| Source | Map | `L7_REQUIRED`? | Purpose |
| --- | --- | --- | --- |
| `allow_out` IPv4/CIDR | `allow_out_v3[ifindex]` | No | Allow direct L3/L4 egress. |
| `allow_out` port-scoped IP (`ip:port:proto`, `ip:icmp`) | `allow_out_v3[ifindex]` as an exact `(ip, port, proto)/56` row | No | Allow only that port and protocol, as plain NAT. |
| `allow_out` port-scoped domain | `dns_allow[ifindex]` tracking entry; learned IPs as `(ip, port, proto)/56` rows | No | Track matching DNS A queries and allow only that port and protocol on the learned IPs. Needs the same deny-all fallback as any domain. |
| `allow_out` domain | `dns_allow[ifindex]` | No | Track matching DNS A queries and learn response A records into `allow_out_v3`. Requires `allow_internet_access=false` or explicit `deny_out=["0.0.0.0/0"]` so non-learned IPs are not default-allowed. |
| `rules[].match.host` single IPv4 (including `/32`) | `allow_out_v3[ifindex]` as `(ip, port, TCP)/58` rows | Yes | Allow TCP to the rule's ports (80/443 by default) and route it to CubeEgress. |
| `rules[].match.host/sni` domain | `dns_allow[ifindex]` | Yes | Track matching DNS A queries and learn IPs with the L7 flag without changing unrelated DNS names. |
| `deny_out` | `deny_out[ifindex]` | N/A | Reject matching destination IP/CIDR unless allow matched first. |
| Effective sandbox IPv4 DNS (platform default or custom, only when domain rules are configured) | `allow_out_v3[ifindex]` as `(ip, 53, udp/tcp)/56` rows | No | Automatically allow TCP and UDP port 53 only when the policy includes domain `allow_out` entries or L7 domain rules (including `*`); pure offline or IP-only sandboxes do not receive these rows. |
| `allow_internet_access=false` | `deny_out[ifindex]` | N/A | Install `0.0.0.0/0` deny-all. |

If the same single host IP (`/32`) appears in both plain `allow_out` and an L7 rule target, CubeVS keeps both the `L7_REQUIRED` `/58` rows for the rule's ports and the plain `/32` any-port allow row. Static `allow_out` entries do not expire; DNS-learned entries have `expires_at_ns` and expire according to DNS TTL.

## Updating the policy of a running sandbox

`PUT /sandboxes/{sandboxID}/network` replaces the egress policy of a sandbox that is already running. The body is the same `network` object accepted at create time, and it is a **replacement, not a patch** for egress fields: an egress field you leave out is cleared (the inbound-only exception is described below).

```bash
curl -X PUT "$CUBE_API/sandboxes/$SANDBOX_ID/network" \
  -H 'Content-Type: application/json' \
  -d '{"allowInternetAccess": false, "allowOut": ["api.example.com"], "denyOut": ["0.0.0.0/0"]}'
```

::: warning Leaving out `allowInternetAccess` restores internet access
Omitting this flag removes the sandbox's implicit `0.0.0.0/0` deny-all. Unless another deny matches, even an update meant only to change `allowOut` can restore public and private access. This update does not change global policy. When the updated policy still contains domain or L7 domain rules, the sandbox's recorded IPv4 DNS resolvers (platform default or custom) retain their UDP/TCP 53 grants across policy replacements; dropping all domain rules also removes the implicit DNS grants.

There is no shorter way around this: `denyOut` is cleared on omission too, so switching to an explicit `"denyOut": ["0.0.0.0/0"]` still has to be sent every time. Keeping a sandbox isolated means sending the complete desired policy on every update, `"allowInternetAccess": false` included.
:::

The policy fields sit at the top level here, not under `network` as they do when creating a sandbox. That matches E2B's update endpoint, so a client written against either SDK reaches the same wire format; E2B's own create nests them the same way ours does, so the asymmetry is upstream's rather than ours. `allowPublicTraffic` and `maskRequestHost` are CubeSandbox extensions that E2B's update schema does not carry.

Inbound access is the exception to the replacement rule: `allowPublicTraffic` and `maskRequestHost` are **create-only**, and an update does not rewrite the running sandbox's CubeProxy route. The update body still accepts them for compatibility with existing CubeSandbox clients, but ignores their values — sending them explicitly changes nothing, and leaving them out does not clear them. `maskRequestHost` is still validated on update, so an invalid value returns 400. The create-time values stay in the canonical spec, so forks and clones inherit the same inbound access as the running sandbox — a private sandbox does not silently produce a public fork. Resume keeps the live CubeProxy route. Note that a body containing **only** these ignored extensions is an empty egress policy, so it clears the egress rules just like `{}`.

`rules` accepts either shape: CubeEgress's list of rules, or E2B's `{host: [{transform: {headers: {...}}}]}` mapping. The list stays canonical, because E2B's mapping cannot express a deny verdict, an audit level, or any match beyond the host — sending our rules in that shape would silently drop them. An E2B mapping is converted to equivalent allow-and-inject rules named `e2b-transform-<host>`.

The SDKs expose it as `sandbox.update_network(...)` (Python), `sandbox.updateNetwork(...)` (Node) and `sandbox.UpdateNetwork(...)` (Go), each taking the whole policy as one object with `allow_internet_access` inside it — the same shape as E2B's `update_network`.

### What happens to connections that are already open

CubeVS checks `global_egress` on **every outbound packet**, including established flows. Changes to `global_egress` take effect on the next outgoing packet after the node applies them, even if the sandbox policy generation has not changed. Sandbox updates separately bump `mvm_meta.policy_version` so existing sessions are rechecked against the changed sandbox rules.

- **Still allowed on the same path** — the session continues.
- **No longer allowed, or its verdict changed** (for example a host that moved between plain SNAT and L7 interception) — the session is retired immediately: both directions of its conntrack state are deleted, so replies stop being delivered and the 4-tuple is free for a reconnect. TCP is answered with an RST, matching how every other unreachable TCP packet is handled, so the guest fails fast instead of stalling on retransmits; UDP and ICMP have nothing to reset and are dropped.

A verdict *change* retires the flow rather than migrating it, because the SNAT and L7 paths disagree about both the reply tuple and which side terminates the TCP connection. The reconnect that follows is evaluated against the new policy like any new flow.

Re-evaluation is driven by traffic, not pushed: an idle established connection is only judged when the sandbox next sends on it. A connection that is open but silent therefore stays in the session table until it either sends again or times out normally.

Two consequences worth planning for:

- **Removing a domain revokes the addresses that name taught.** Those IPs leave the allow map when the update is applied, unless another live name still holds the same address. The removal blocks traffic only together with a deny-all or another deny; under default-allow, deleting the learned row does not reject the IP.
- **Rows recovered after a lost snapshot are the exception.** They were copied from the live map and have no QName, so a later domain revocation does not drop them. They stay until their expiry. Recovery caps that expiry at 24 hours, because a row written by the previous in-kernel learner can carry a much longer TTL. A leftover learned `/56` or `/48` L7 row is rewritten to `/58` with the same IP, port and TTL on every load and converge, including when the snapshot is still present, so L3 fallback can still see a shorter allow row. Until that rewrite finishes, the `/56` fallback lookup can hit the leftover L7 row and miss a shorter L3 allow. Port-scoped `/56` rows are left unchanged.
- **L3 fallback on an intercepted L7 connection is sticky.** CubeVS stamps the fallback verdict when the session is created and restamps it only when the sandbox `policy_version` changes. DNS learning and DNS TTL expiry do not bump that version, so an established connection keeps the fallback verdict it received at intercept time. Until that version changes, the connection can keep using an L3 allow that DNS TTL expiry would otherwise drop. After Cubelet recover re-attaches the TAP program, it converges leftover `/56` and `/48` L7 rows to `/58` and bumps `policy_version` only when that rewrite happened, so established L7 sessions restamp.
- **The update is not transactional across planes.** CubeEgress is updated before CubeVS, and the durable state is written last, so a failure leaves the sandbox on a state no more permissive than the old and new policies combined. Replaying the same request converges. An ordinary Cubelet restart keeps the live dataplane maps intact and does not replay the persisted state file, so retry the update request to converge after a partial failure.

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
    G -->|No| GP{global_egress LPM}
    GP -->|denylist wins| J[TCP RST / Drop non-TCP]
    GP -->|allowlist or no match| I[Sandbox allow_out_v3 then deny_out]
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

Normal external traffic is checked against the node-wide denylist and allowlist first. The longest matching mask wins. A winning denylist match is rejected immediately (TCP is reset and existing sessions are closed; non-TCP is dropped).

Packets that match the allowlist, or that match neither list, enter sandbox evaluation:

1. Look up `(destination IP, destination port, protocol)` in `allow_out_v3[ifindex]` with LPM. The longest match wins: an exact `(ip, port, TCP)/58` L7 row, then an exact `(ip, port, proto)/56` port-scoped row or a previous-release `/56` L7 row, then a legacy `(ip, port)/48` L7 row written by an older release, then an `ip/32` or subnet row. `/57` is reserved and is not written.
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

- The packet matched the global allowlist, or matched neither global list, and it matched a sandbox `allow_out_v3` row.
- The matched value carries `L7_REQUIRED`.
- The destination port is one of the rule's TCP ports (`80` / `443` by default).

Instead, CubeVS stamps the L7 `skb->mark` and redirects the original packet to `cube-dev` ingress. Host TPROXY rules then match `-i cube-dev`, TCP, and that mark, and hand the connection to CubeEgress. CubeEgress evaluates the full `rules` grammar: `scheme`, `sni`, `host`, `method`, `path`, `action`, `audit`, and `inject`. CubeEgress requires the compute-node Linux kernel to be **5.4.259 or later**, so the L7 `skb->mark` survives `bpf_redirect(BPF_F_INGRESS)` and TPROXY can match it. See [Egress Proxy · Host kernel](./security-proxy.md#host-kernel).

L7 rows are stored at `/58`, so they do not hide a shorter L3 allow for the same destination. `/57` is reserved and is not written. When CubeVS intercepts an L7 flow it records on the ingress session whether L3 policy would have allowed that destination. If CubeEgress finds no matching L7 rule and the request identity (SNI, Host, or destination IP) is not itself an L7 target, it looks up that ingress session and honours the L3 verdict: allow when L3 would SNAT, otherwise `403`. Fallback only applies that L3 allow or deny. It does not run L7 `inject`, `method`, `path`, or per-rule audit. On a shared IP, L7 rules constrain only the identities they name. A request whose SNI, Host, and destination IP are not L7 targets follows the sandbox L3 verdict. The guest can set SNI and Host, so those L7 actions are not an egress boundary for unnamed identities. That keeps two domains that share an IP independent: allowing `a.vip.com` in `rules` does not block `b.vip.com` when `allow_out` already covers the shared address. A request is an L7 target when its SNI, Host, or destination IP matches any rule `host` or `sni`, including deny rules. CubeEgress ignores one trailing DNS dot on the request Host and SNI, so `a.vip.com.` is the same L7 identity as `a.vip.com`. A rule that omits both `host` and `sni` does not make any request an L7 target; if that traffic still reaches CubeEgress because another name learned the shared IP, an unmatched request follows L3. Connecting to a literal IP such as `https://10.99.1.1` is not an L7 target unless a rule names that IP, so those requests also follow L3. An IP literal in a rule closes fallback for that destination IP. A `*` rule closes fallback for every request, including IP literals. Those requests stay on the L7 path and are not granted by L3 fallback. The fallback bit is cached on the TCP connection: DNS learning or TTL expiry does not change an already established connection until CubeVS restamps the session.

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

**Tracking does not grant resolver access.** `from_cube` first checks sandbox DNS learning flags, that the UDP payload is long enough for a DNS header (`dns_payload_offset`), and `global_egress`. When `common.dns_learn_server_ip_check_enabled` is true, it also requires a static `allow_out_v3` `/56` row (`expires_at_ns == 0`) for `(resolver IP, 53, UDP)` before entering the query pipeline. A `/56` lookup can fall back to a broader `/48` or `/32` row, so the datapath accepts the hit only when the stored `key_prefixlen` is `56`. Sandbox `classify_egress_flow` still decides whether the UDP/53 packet itself may leave. If learning is skipped, the query still follows ordinary UDP NAT and the DNS reply is returned to the guest. Under deny-all, name resolution can succeed and a later connection to the resolved IP then fails because no learned allow row was created.

When learning is allowed, `dns_handle_query` then parses the DNS payload:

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
6. Cubelet parses the reply and inserts the learned IPs into `allow_out_v3[ifindex]` as the rows the matched rules expand to, with `expires_at_ns` taken from the DNS TTL: an `ip/32` row for a plain domain, an `(ip, port, TCP)/58` row carrying `L7_REQUIRED` for each L7 port, and an `(ip, port, proto)/56` row for each port-scoped entry. It then injects the frame onto the sandbox TAP. The sandbox does not see the reply before that inject.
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

Traffic that matches the global denylist after longest-mask comparison is rejected before reaching CubeEgress. The table and examples below describe traffic evaluated by sandbox policy. DNS examples assume the resolver is reachable.

| Traffic | Goes to CubeEgress? | Reason |
| --- | --- | --- |
| TCP destination port `80`, destination IP matches `allow_out_v3` with `L7_REQUIRED` | Yes | HTTP must be evaluated by CubeEgress. |
| TCP destination port `443`, destination IP matches `allow_out_v3` with `L7_REQUIRED` | Yes | HTTPS must be evaluated by CubeEgress using SNI/Host and other rule fields. |
| TCP to a custom port set by `rules[].match.port`, with an L7 row for that `(ip, port)` | Yes | Same as above, on the rule's port and scheme. |
| Any traffic matching a port-scoped `allow_out` entry such as `ip:993:tcp` | No | Plain L3/L4 passthrough with NAT. |
| TCP `80/443`, but destination IP came only from plain `allow_out` without L7 flag | No | It is L3/L4 allowed and NATed directly. |
| TCP ports not covered by any L7 rule (outside default `80/443` and not declared via `rules[].match.port`), even if the IP came from an L7 target | No | CubeEgress only intercepts default `80/443` and TCP ports explicitly declared by `rules[].match.port`; other ports fall back to L3/L4 `allow_out` / `deny_out` policy. |
| UDP/53 DNS queries | No | Handled by CubeVS DNS learning. |
| UDP, ICMP, other TCP ports | No | Handled by CubeVS NAT/session tracking. |
| UDP/ICMP to an IP allowed only by an L7 rule | No | L7 rules authorize TCP only. Such traffic is judged by plain `allow_out`/`deny_out`, so it is rejected under `allow_internet_access=False` unless plain `allow_out` also covers the IP. |
| Traffic matching `deny_out` without a prior allow match | No | Rejected by CubeVS. |
| `from_world` reply traffic | No | Reply direction uses session reverse NAT, not the L7 proxy entry decision. |

::: warning Policy change: L7 rules are TCP-only
CubeEgress is a TCP transparent proxy, so an L7 rule (`rules[].match.host/sni`, including DNS-learned hosts and the `*` catch-all) now authorizes TCP only. Earlier releases also let UDP and ICMP through to the rule's IP and ports without going through CubeEgress, for example QUIC/HTTP3 on UDP/443.

- Under `allow_internet_access=False`, UDP and ICMP to a host that is allowed only by L7 rules are now rejected. HTTP/3 clients fall back to TCP and go through CubeEgress as usual.
- To keep UDP or ICMP to such a host, also list it in plain `allow_out`. The host then keeps L7 interception on the rule's TCP ports, and every other port and protocol is plain SNAT.
- After an upgrade, Cubelet rewrites each running sandbox's existing L7 entries into the TCP-only `/58` form the first time it reconciles that sandbox's policy, usually shortly after Cubelet restarts. Leftover learned `/56` or `/48` L7 rows in `AdoptedDynamic` are rewritten to `/58` on every load and converge, including when the snapshot is still present. UDP and ICMP sessions that the rewritten entries no longer allow are retired at that point.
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
3. The DNS response returns; CubeVS learns an A record, for example `203.0.113.10`, as an `(ip, port, TCP)/58` row with `L7_REQUIRED`.
4. The sandbox connects to `203.0.113.10:443`.
5. `from_cube` matches the L7-marked `allow_out_v3` entry and redirects the packet to `cube-dev`.
6. TPROXY hands the connection to CubeEgress.
7. CubeEgress evaluates the full rule and decides allow/deny/audit/inject.

## Common configuration examples

These examples assume no global rule decides the application traffic. When a policy includes domain `allow_out` entries or L7 domain rules (including `*`), Cubelet automatically grants access to effective IPv4 resolvers on UDP/53 for learning and TCP/53 for fallback; pure offline or IP-only sandboxes do not open port 53 automatically. Check for an enabled global deny if domain resolution fails.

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
- Global allowlist `operator_allow_out` entries are still merged into `allow_out_v3` but cannot bypass a winning global denylist match; because this example has no domain rules, Cubelet does **not** automatically open sandbox IPv4 DNS (UDP/TCP 53). Check the node global allowlist before treating the sandbox as completely offline.
- TCP usually receives a fast RST; UDP/ICMP is usually dropped.

### Example 2: Allow only fixed IP/CIDR targets

Use this when only fixed egress services or internal services should be reachable:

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
- A `/32` grant such as `1.1.1.1/32` can restore UDP/53 to that address. When `common.dns_learn_server_ip_check_enabled` is true, DNS learning still requires a static `(resolver IP, 53, UDP)` `/56` row.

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
- DNS-learned A-record IPs are written as `(ip, port, TCP)/58` rows with `L7_REQUIRED`.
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
            "1.1.1.1/32",        # fixed service; a /32 grant does not authorize DNS learning when the IP check is on
            "downloads.example.com",
        ],
        "deny_out": ["203.0.113.0/24"],
        "rules": rules,
    },
) as sb:
    sb.commands.run("curl https://pay.example.com/api/payments/create")
```

Effect:

- `1.1.1.1/32` is statically allowed and does not enter CubeEgress. When the DNS learning server IP check is on, this `/32` grant does not authorize learning.
- `downloads.example.com` is allowed through DNS learning and does not enter CubeEgress. Learning uses the sandbox resolver's static `/56` UDP/53 grant.
- `pay.example.com` is learned through DNS with `L7_REQUIRED`, so TCP/443 enters CubeEgress.
- `203.0.113.0/24` is rejected unless a more specific destination was allowed first.

## Behavior cheat sheet

Unless specified, assume no global match or other grants. Domain examples assume a reachable resolver and a fresh UDP A query; domain `allow_out` entries also require a deny-all fallback.

| Config | Target | Result |
| --- | --- | --- |
| Global allowlist `operator_allow_out=["10.20.0.5:443:tcp"]`, sandbox `deny_out=["0.0.0.0/0"]` and an L7 rule for `10.20.0.5:443` | TCP `10.20.0.5:443` | Routed through CubeEgress (L7 retains precedence over the global allowlist in `allow_out_v3`). |
| Global `10.0.0.0/8` deny enabled, global allowlist `operator_allow_out=["10.20.0.5:443:tcp"]`, sandbox `allow_out=["10.20.0.5"]` | TCP `10.20.0.5:443` vs. `:80` | `:443` matches the more specific allowlist entry and proceeds to sandbox policy; `:80` is denied globally despite the sandbox grant. |
| `allow_internet_access=False`, platform default or custom IPv4 DNS, no domain rules | Resolver UDP/TCP 53 | **Not** automatically allowed (rejected by `0.0.0.0/0` unless explicitly granted in `allow_out` or the global allowlist). |
| `allow_internet_access=False`, with domain `allow_out` or L7 domain rules (including `*`) | Effective sandbox IPv4 resolver UDP/TCP 53 | `<resolver>:53:udp` and `<resolver>:53:tcp` are automatically allowed with no other ports opened; only explicit node defaults are added to the global allowlist for TCP/UDP 53, not caller-specified DNS. |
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
sudo cubevsmapdump --map global_egress
sudo cubevsmapdump --map dns_learn_ipchk
sudo cubevsmapdump --map dns_allow_v2,dns_query_track,allow_out_v3,deny_out
sudo cubevsmapdump --ifindex tapxxx --map dns_allow_v2,allow_out_v3,deny_out
```

Useful fields:

| Field | Meaning |
| --- | --- |
| `global_egress` | Sorted JSON array of `{target, action}` entries, e.g. `[ {"target":"10.0.0.0/8","action":"deny"} ]`. Targets are IPv4 CIDRs, `ip:port:tcp`, `ip:port:udp` or `ip:icmp`. Dump `action` is `deny` for a denylist entry and `skip` for an allowlist entry. Disabled: `[]`. |
| `dns_learn_ipchk.dns_learn_server_ip_check_enabled` | Node-level DNS learning server IP check. `true` requires a static `allow_out_v3` `/56` hit (`expires_at_ns == 0`) for `(resolver, 53, UDP)` before tracking a query. |
| `ifindex_to_mvmmeta[].dns_policy_flags` | Raw sandbox-level DNS policy mode flags. |
| `ifindex_to_mvmmeta[].dns_learning_enabled` | Whether DNS response learning is enabled for this sandbox. |
| `dns_allow_v2[].rules[].domain` | Domain policy rule installed for the sandbox. |
| `dns_allow_v2[].rules[].l7_required` | Whether IPs learned from this domain should later enter CubeEgress. |
| `dns_allow_v2[].rules[].port_rule` | The entry only tracks DNS for a port-scoped domain entry and grants nothing by itself. |
| `dns_allow_v2[].enabled` / `learning_enabled` / `flags` | Compatibility view derived from `ifindex_to_mvmmeta`, not entries stored in `dns_allow`. |
| `dns_query_track` | DNS queries currently waiting for responses; usually short-lived. |
| `allow_out_v3[].entries[].expires_at_ns` / `expires_in` | `0` or empty means static allow; non-zero means DNS-learned temporary entry. |
| `allow_out_v3[].entries[].cidr` | The row key: `ip/58:port:tcp` for an L7 port, `ip/56:port:proto` for a port-scoped entry or a previous-release L7 row, `ip/48:port` for a legacy L7 row, otherwise the IP/CIDR. |
| `allow_out_v3[].entries[].l7_required` | Whether TCP flows matching this row enter CubeEgress. |
| `deny_out` | Current sandbox deny CIDRs, including deny-all if configured. |

### Check services

```bash
sudo systemctl status cube-sandbox-cubelet.service
sudo systemctl status cube-sandbox-cube-egress.service
sudo systemctl restart cube-sandbox-compute.target
```

## Platform global egress policy

New node deployments of this release enable the global denylist by default. The denylist and allowlist are configured on each compute node in `Cubelet/dynamicconf/conf.yaml` and are not copied between nodes.

Configure them with these two rules:

- **To let sandboxes reach a service inside a denied range**, add that service's CIDR, single IP as `IP/32`, or `IP+protocol+port` to the global allowlist `common.operator_allow_out`. A sandbox `allow_out` grant cannot override a winning global denylist match.
- **To block sandboxes from public IP ranges**, for example when compute nodes or control-plane services use public IPs, add those IPs as `IP/32` or CIDRs to the global denylist `deny_out`. The 14 prefilled CIDRs do not include ordinary public addresses, and host addresses are not added automatically.

Configure the following controls on each compute node:

- **Global denylist (`common.global_egress_policy`):** Fresh installs and new nodes without an old config file enable `deny_enabled: true` with 14 special-use IPv4 CIDRs. With enforcement off, `global_egress` is empty. With enforcement on, `deny_out` supplies denylist entries (up to 512 IPv4 CIDRs). An omitted, `null` or empty list supplies none.
- **Global allowlist (`common.operator_allow_out`):** Up to 512 IPv4 CIDRs or single-IP TCP/UDP ports or ICMP targets. When enforcement is on, a winning allowlist match continues to sandbox policy. Independently of that switch, Cubelet merges the list into every sandbox's `allow_out_v3` at policy installation or update, without changing caller state or bypassing CubeEgress L7, credential injection or auditing. The allowlist applies to every sandbox on the node, including sandboxes with `allow_internet_access=false`. Prefer an address and port over opening every port on a private network.
- **Node DNS (`common.default_dns_servers`):** When enforcement is on, each explicitly configured IPv4 resolver is added to the global allowlist for TCP and UDP port 53. Caller DNS and sandbox `allow_out` never create global allowlist entries. This DNS exception does not grant DNS access or authorize learning: automatic sandbox DNS grants require domain or L7 domain rules.
- **DNS learning server IP check (`common.dns_learn_server_ip_check_enabled`):** Fresh installs default to `true`. When enabled, CubeVS learns DNS answers only if the query destination hits a static `allow_out_v3` `/56` row (`expires_at_ns == 0`) for `(resolver IP, 53, UDP)`. Domain-policy sandboxes already receive those rows for effective IPv4 resolvers; a user or global-allowlist grant of `<ip>:53:udp` also authorizes learning. A CIDR allowlist entry can restore UDP/53 reachability without authorizing learning. DNS-learned temporary rows do not authorize learning. A missing key is treated as `false` so upgrades from older releases keep the previous learning path. Cubelet hot-reloads the switch into the node-level `dns_learn_ipchk` map; existing and new sandboxes pick it up on the next query. Turning the switch on does not revoke already learned rows. Queries already tracked can still be learned for up to 10 seconds.

::: warning Review overlapping rules before upgrading
The denylist and allowlist use longest matching mask. A single-IP port/protocol or ICMP allowlist entry is more specific than a `/32` or `0.0.0.0/0` denylist entry. A more specific denylist entry beats a broader CIDR allowlist entry. Identical keys favor the denylist. A winning allowlist match still requires sandbox policy, including L7.

On nodes already enforcing denies, previously blocked global-allowlist targets or node DNS ports may become reachable after upgrade. Test overlaps on a canary. Rolling back to the old deny-only map restores unconditional deny precedence and can break those connections.
:::

### Configuration in `Cubelet/dynamicconf/conf.yaml`

```yaml
common:
  default_dns_servers:
    - 10.96.0.10
  # Require DNS learning to hit a static allow_out_v3 /56 row for the resolver.
  # Fresh install default: true. Missing key is treated as false.
  dns_learn_server_ip_check_enabled: true
  # Global allowlist: put services inside denied ranges here. Longest matching mask wins against the denylist; sandbox grants are merged at policy install/update; L7 still applies.
  operator_allow_out:
    - 10.200.0.0/24            # IPv4 CIDR, all ports and protocols
    - 10.0.0.123:123:udp       # port-scoped UDP (<ipv4>[/32]:<port>:udp)
    - 10.0.0.80:443:tcp        # port-scoped TCP (<ipv4>[/32]:<port>:tcp)
    - 10.0.0.80:icmp           # ICMP (<ipv4>[/32]:icmp)
  # Example subset of the 14 packaged CIDRs.
  global_egress_policy:
    deny_enabled: true
    # Explicit IPv4 CIDRs to deny (max 512); omitted, null, or [] denies nothing.
    deny_out:
      - 10.0.0.0/8
      - 169.254.0.0/16
      - 172.16.0.0/12
      - 192.168.0.0/16
```

In this example, TCP `10.0.0.80:443` and ICMP to that address reach sandbox policy. TCP `10.0.0.80:80` is denied by `10.0.0.0/8`. The DNS exception for `10.96.0.10` covers only TCP/UDP 53.

### Back up, apply and verify

Cubelet hot-reloads `Cubelet/dynamicconf/conf.yaml` and reconciles `global_egress` from one validated snapshot of `common.global_egress_policy`, `common.operator_allow_out` and `common.default_dns_servers`. Invalid edits leave the previous valid configuration active. Writes are **not atomic**: intermediate combinations may be visible. Each effective change applies on the next outgoing packet, including established flows. The DNS learning switch is synced separately to `dns_learn_ipchk`. Independent 10-second checks catch missed file events, retry failed writes and repair map drift; this is not a propagation deadline.

Reload does not rewrite running sandboxes. Allowlist changes update `global_egress` immediately. Existing sandbox `allow_out_v3` grants refresh only on policy update or recreation, including grants removed from the configuration. After an allowlist entry is removed, a covering deny applies on the next outgoing packet. Policy updates use the sandbox's saved resolver, not a new node default. Verify both maps and test existing and new sandboxes after changes or rollback:

```bash
# 1. Back up the current node config before editing
sudo cp /usr/local/services/cubetoolbox/Cubelet/dynamicconf/conf.yaml /tmp/cubelet-conf.yaml.bak

# 2. Edit the node settings in Cubelet/dynamicconf/conf.yaml

# 3. Verify the active eBPF maps on the node
sudo cubevsmapdump --map global_egress
sudo cubevsmapdump --map dns_learn_ipchk

# 4. Roll back by restoring the backup file (hot-reloaded automatically)
sudo cp /tmp/cubelet-conf.yaml.bak /usr/local/services/cubetoolbox/Cubelet/dynamicconf/conf.yaml
```

### Installer and Helm configuration

Manage the global denylist only through `common.global_egress_policy` in each compute node's `Cubelet/dynamicconf/conf.yaml`. One-click (including hybrid compute nodes), Helm and container environment variables do not offer denylist overrides.

- **Upgrade vs. install:** One-click `--mode=upgrade`, Kubernetes upgrades and container recreation preserve `common.global_egress_policy` without filling in missing fields. An absent or `null` block stays disabled with no list. An omitted `deny_enabled` means off; an omitted, `null` or empty `deny_out` denies nothing. Set `deny_enabled: false` to retain the list without enforcing it. A missing DNS learning switch upgrades to `false`. If the entire `conf.yaml` is missing, one-click upgrades and Kubernetes staging with an installed Cubelet binary stop. Restore the file before retrying. Fresh nodes and explicit `--mode=install` use packaged defaults: enforcement on, 14 CIDRs and DNS learning checks on.
- **New and replacement nodes:** Kubernetes relies on the original node's toolbox hostPath. Direct container deployments also need persistent configuration. Policies do not sync between nodes. If enforcement is required from the first workload, configure the node and verify `sudo cubevsmapdump --map global_egress` before allowing scheduling. Back up the configuration before rolling back to a release without this feature.
- **Global allowlist:** For one-click deployments, edit `common.operator_allow_out` directly in `Cubelet/dynamicconf/conf.yaml` (`--mode=upgrade` preserves `common.global_egress_policy`, `common.default_dns_servers`, `common.operator_allow_out`, and `common.dns_learn_server_ip_check_enabled` automatically). Direct container launches accept `CUBE_SANDBOX_OPERATOR_ALLOW_OUT` (unset preserves `conf.yaml`; `""` or `"[]"` clears the list to `[]`). For Helm, keep `cubeNode.operatorAllowOut` in `runtime-values.yaml` on every upgrade — supply a full replacement list or `[]` to clear it. After a new node enables the denylist by default, put every denied-range service that sandboxes must reach on this allowlist.

### Changing platform DNS

**Rebuild memory snapshot templates that inherited the old platform DNS settings.** Restoring a snapshot preserves its `/etc/resolv.conf`. Even after Cubelet loads the new defaults, new sandboxes created from an old template still use the old resolvers.

1. **Keep both resolvers reachable.** Removing an old IPv4 resolver from `common.default_dns_servers` removes its automatic global DNS allowlist entry, even for sandboxes still using it. If a denylist covers it, add that resolver's TCP/UDP 53 to the global allowlist before the switch. These are node-wide grants; review their scope.
2. **Update the defaults and rebuild templates.** Change `common.default_dns_servers` on each compute node or update `cubeNode.dns.sandbox.nameservers` in Helm. Once the new settings take effect, rebuild affected memory snapshot templates. Omit `--dns` to continue inheriting platform DNS.
3. **Verify and migrate workloads.** Create a sandbox from the new template, inspect `/etc/resolv.conf` and resolve a hostname used by the workload. Once verified, switch workloads to the new template and replace sandboxes still using the old resolvers.
4. **Retire old resolvers last.** Once no running or paused sandbox or template needs them, remove temporary exceptions and refresh affected sandbox policies. To block a retired resolver globally, also remove any matching `/56` exceptions before relying on a `/32` deny.

## Upgrading from v0.9.0 and earlier (global egress impact and production upgrade plan) {#upgrade-from-v0-9-0}

This release introduces a **node-local global egress denylist (`global_egress`)** configured in `Cubelet/dynamicconf/conf.yaml` (`common.global_egress_policy`), a **DNS learning server IP check** (`common.dns_learn_server_ip_check_enabled`), and positions `common.operator_allow_out` as the **global allowlist**, with both IPv4 CIDRs and port-scoped IPv4 targets. New node deployments enable the global denylist by default. Review the impacts below and follow the staged production upgrade plan before rolling your cluster.

### Impact of platform global egress policy

| Area | `v0.9.0` and earlier | New release | Production impact |
| --- | --- | --- | --- |
| **Platform default DNS authorization** | Cubelet added node default DNS servers to a sandbox's `allow_out_v3` when domain or L7 domain rules were configured | Same on-demand gating as `v0.9.0`: UDP/TCP 53 is granted for effective IPv4 resolvers only when domain or L7 domain rules are configured (air-gapped and IP-only sandboxes do not open port 53) | Only explicit node defaults get automatic global DNS exceptions |
| **Global allowlist `operator_allow_out`** | `common.operator_allow_out` accepted IPv4 CIDRs and merged them into each sandbox's `allow_out_v3` (preserving L7 precedence) | Positioned as the global allowlist; supported on both fresh installs and upgrades; now also accepts `<ip>[/32]:<port>:tcp\|udp` and `<ip>[/32]:icmp`, still merged into sandbox `allow_out_v3` (preserving L7 precedence) | With enforcement on, allowlist targets compete with the denylist by longest matching mask; check overlapping CIDRs |
| **Global denylist enforcement** | Relied on built-in private ranges or per-sandbox policies | New node deployments enable `deny_enabled: true` with 14 IPv4 CIDRs | An upgraded file with no policy stays disabled with no CIDRs. Configure both fields on a canary. Add public IPs of compute nodes or control-plane services to the denylist yourself |
| **DNS learning server IP check** | Any reachable resolver could teach `allow_out_v3` | Fresh installs default `dns_learn_server_ip_check_enabled` to `true`. Upgrade with a missing key stages `false` | After upgrade the node keeps the previous learning path until an operator sets the key to `true` and verifies `dns_learn_ipchk` |

### Global allowlist `operator_allow_out` and sandbox DNS behavior

#### 1. Global allowlist `operator_allow_out`

- **Role**: This is the global allowlist. After a new node enables the denylist by default, put the CIDR, single IP as `IP/32`, or `IP+protocol+port` of any denied-range service that sandboxes must reach on this list.
- **Supported on fresh installs and upgrades**: Configure `common.operator_allow_out` in `Cubelet/dynamicconf/conf.yaml` (or via Helm `cubeNode.operatorAllowOut`). Accepts up to `512` IPv4 CIDRs or port-scoped targets (`<ip>[/32]:<port>:tcp|udp`, `<ip>[/32]:icmp`).
- **When changes apply**: Cubelet hot-reloads the list. Allowlist changes take effect in `global_egress` immediately. A reload or ordinary restart leaves existing `allow_out_v3` entries intact, including grants removed from the configuration. Cubelet merges the current list when creating a sandbox, updating its policy, or reinstalling it (for example, during legacy network-agent migration). These grants are not persisted as caller policy.
- **L7 precedence and global denylist interaction**:
  - Because the global allowlist lives in sandbox `allow_out_v3`, CubeEgress L7 rules retain precedence (a conflicting TCP port rule on the same `(ip, port)` as an L7 rule yields to L7).
  - With enforcement on, a more specific allowlist match reaches sandbox policy; a denylist match of equal or greater specificity blocks it.

#### 2. Sandbox DNS authorization (platform default and custom DNS)

- Cubelet records each sandbox's effective IPv4 DNS servers (both platform `common.default_dns_servers` and explicitly requested custom resolvers) under `dnsAllowOutCIDRs` at creation time, and appends `<ip>:53:udp` and `<ip>:53:tcp` to sandbox `allow_out_v3` whenever the policy contains domain `allow_out` targets or L7 domain rules (including catch-all `*`). Pure offline (`allow_internet_access=false` with no domain rules) and IP-only sandboxes do not open port 53; IPv6 resolvers are skipped.
- Grants are restricted to **UDP 53 and TCP 53 only**, leaving non-DNS ports on the resolver IP closed. If workloads also access other ports on that same IP (such as `80` or `443`), allow those ports explicitly via the global allowlist or sandbox `allow_out`.
- A custom resolver inside a denied range needs an entry on the global allowlist. A sandbox DNS grant alone cannot override a winning global denylist match.

### Upgrade compatibility

- **Global allowlist and L7 rules:** One-click `--mode=upgrade` backs up the old `Cubelet/dynamicconf/conf.yaml` and automatically preserves `common.global_egress_policy`, `common.default_dns_servers`, `common.operator_allow_out`, and `common.dns_learn_server_ip_check_enabled` (`--mode=install` resets `conf.yaml` to packaged defaults). With Helm, keep `cubeNode.operatorAllowOut` in your upgrade values. More specific L7 rules still go through CubeEgress. You can narrow broad CIDRs to `<ip>:<port>:tcp|udp` or `<ip>:icmp`.
- **Compute-node kernel:** CubeEgress requires Linux kernel **≥ 5.4.259** on compute nodes. See [Egress Proxy · Host kernel](./security-proxy.md#host-kernel).
- **Cubelet and CubeEgress together:** This release stores the L3 fallback verdict on `ingress_sessions` and CubeEgress reads only that map. CubeVS writes that map; CubeEgress only looks it up. Cubelet still pins `ingress_sessions` at `/sys/fs/bpf/ingress_sessions` and publishes a second pin of the same map at `/sys/fs/bpf/cube-egress/ingress_sessions`. CubeEgress mounts only that subdirectory; inside the container the pin is `/sys/fs/bpf/ingress_sessions`. On Kubernetes, apply the new chart and bump `images.nodeInit`, `images.cubelet`, and `images.cubeEgress` in the same compute-node upgrade so the subdirectory mount and node-init directory exist. Upgrade Cubelet and CubeEgress on the same node in the same change. A node that runs only one of the two new versions will not apply shared-IP L3 fallback. CubeEgress waits up to 10 seconds for the host export pin `/sys/fs/bpf/cube-egress/ingress_sessions` to appear. If the pin is still missing after that, named L7 rules keep serving, L3 fallback stays closed, and `/admin/v1/health` reports `fallback_ready: false`. When the pin later appears, worker 0 reloads nginx. After Cubelet recover re-attaches the TAP program, it converges leftover `/56` and `/48` L7 rows to `/58` and bumps `policy_version` only when that rewrite happened, so established L7 sessions restamp. Until that converge finishes, a leftover `/56` or `/48` L7 row can hide a shorter L3 allow during the `/56` fallback lookup. One-click `--mode=upgrade` replaces the CubeEgress start script with the rest of the node package. Operators do not install that file by hand.
- **DNS in existing sandboxes:** An ordinary restart leaves the installed policy intact. Subsequent live policy replacements retain UDP/TCP 53 grants when domain rules are present, using the sandbox's recorded `dnsAllowOutCIDRs` (or falling back to the node's default DNS servers for legacy sandboxes created before `dnsAllowOutCIDRs` was persisted).
- **Long-lived HostPort connections:** On `v0.9.0` and earlier, later traffic could rebuild a port-mapping session after idle expiry. The client must now open a new TCP connection, even with `global_egress` empty. For long idle periods, set the TCP keepalive idle time and probe interval below three hours and make sure the client can reconnect.

### Production upgrade plan (`v0.9.0` and earlier to the new release)

Follow a staged rollout in production: **inventory read-only -> roll compute nodes in batches (with `deny_enabled: false` and the DNS-learn IP check still `false`) -> enable global deny protection node by node -> enable the DNS learning server IP check node by node**. Keeping `common.global_egress_policy.deny_enabled: false` and leaving the upgraded DNS-learn key at `false` until those canary phases ensures workloads transition without disruption.

#### Phase 0: Pre-upgrade read-only inventory and policy review

1. **Inspect existing configs across compute nodes**:
   - **Kubernetes (Helm)**: Back up the active release `values.yaml` and check `cubeNode.operatorAllowOut` plus `cubeNode.dns.sandbox.nameservers` (or `followNodeDns` and host `/etc/resolv.conf` when the list is empty).
   - **One-click / hybrid compute hosts**: Review `common.default_dns_servers` and `common.operator_allow_out` in `/usr/local/services/cubetoolbox/Cubelet/dynamicconf/conf.yaml`.
2. **Design `deny_out` carefully**:
   - Cover sandbox hosts, cloud metadata (`169.254.169.254/32`) and control-plane subnets. If compute nodes or control-plane services use public IPs, add those public IPs as `IP/32` or CIDRs to the denylist. Review overlapping global-allowlist and node DNS exceptions, including private `nodeIP:hostPort` access.
   - Optionally narrow broad global-allowlist CIDRs to `<ip>:<port>:tcp|udp` or `<ip>:icmp`.
3. **Keep transition protection non-blocking**: Keep `common.global_egress_policy.deny_enabled: false` during rollout.

#### Phase 1: Roll compute nodes in canary / blue-green batches

Start with **one or a small canary batch** of compute nodes before advancing remaining batches:

1. **Upgrade one batch at a time**:
   - **Kubernetes**: Target each batch via `nodeRollout.nodeSelector` or `nodeRollout.nodes` (for sensitive workloads, isolate and drain via `cubeopscli node isolate` first; see [Kubernetes Upgrade Guide](./kubernetes/upgrade.md#blue-green-batched-rolling-upgrade-for-compute-nodes-recommended)).
   - **Hybrid / multi-node**: Per batch, run `cubeopscli node isolate`, wait for drain, then run `sudo ./install-compute.sh --mode=upgrade --yes` on each node.
   - **Single-node one-click**: Run `sudo ./install.sh --mode=upgrade --yes` (automatically backs up the old `conf.yaml` under `<install_dir>/.backup/upgrade-<timestamp>/`).
2. **Custom builds**: Run `make -C CubeNet/cubevs gen` before compiling Cubelet to refresh both the embedded eBPF objects and Go bindings.
3. **Batch verification gate**:
   - Node health: `cubeopscli node list --json` reports `ReportedReady=true` and `Healthy=true` for every node in the batch.
   - Local maps: check `sudo cubevsmapdump --map global_egress` against the node deny, global allowlist and DNS settings, and `sudo cubevsmapdump --map dns_learn_ipchk` against `common.dns_learn_server_ip_check_enabled`.
   - Functional smoke test: create a restricted (`allow_internet_access=False`) sandbox with domain rules on the upgraded batch to confirm DNS resolution, reachability of global-allowlist targets, CubeEgress L7 proxying / credential injection, and recovered sandbox connectivity.

#### Phase 2: Enable global deny protection node by node (canary rollout and rollback)

1. **Back up `conf.yaml` and configure `deny_out`**: Add the intended CIDRs explicitly if absent. If compute nodes or control-plane services use public IPs, add those addresses as `IP/32` or CIDRs to the denylist. Review the global allowlist and DNS exceptions before enabling enforcement.
2. **Enable denies on one canary node first**:
   - Set `common.global_egress_policy.deny_enabled: true` in the canary node's `Cubelet/dynamicconf/conf.yaml`. For Kubernetes, edit the file under the host's toolbox directory. No Cubelet restart is needed.
   - Verify active eBPF entries with `sudo cubevsmapdump --map global_egress`.
3. **Verify canary traffic before expanding**:
   - Verify sandboxes on the canary node are blocked from protected destinations (such as cloud metadata `169.254.169.254`, host IPs, or control-plane private CIDRs).
   - Verify platform DNS, public internet access, and global-allowlist services remain reachable.
   - Roll `deny_enabled: true` out to the remaining compute nodes in batches.
4. **Fast rollback**:
   - Flip `common.global_egress_policy.deny_enabled` back to `false` (or restore the backed-up `Cubelet/dynamicconf/conf.yaml`) on affected nodes. Verify the rollback with `sudo cubevsmapdump --map global_egress`. No Cubelet restart is required.

#### Phase 3: Enable the DNS learning server IP check node by node

Upgrade leaves `common.dns_learn_server_ip_check_enabled` at `false` when the old file lacked the key. Domain-policy sandboxes then keep the previous learning path until you turn the check on.

1. **Confirm resolver grants**: Domain-policy sandboxes already receive static `(resolver IP, 53, UDP)` `/56` rows for their effective IPv4 resolvers. A CIDR grant such as `1.1.1.1/32` restores UDP/53 and does not authorize learning.
2. **Enable the check on one canary node first**:
   - Set `common.dns_learn_server_ip_check_enabled: true` in the canary node's `Cubelet/dynamicconf/conf.yaml`. No Cubelet restart is needed.
   - Verify `sudo cubevsmapdump --map dns_learn_ipchk` reports the switch on.
3. **Verify canary DNS learning before expanding**:
   - A sandbox that uses the platform resolver and a domain `allow_out` rule can still resolve and connect.
   - A `/32` grant to a resolver that is not the sandbox resolver restores UDP/53; connecting to the resolved IP then fails under deny-all because learning was skipped.
   - Roll `dns_learn_server_ip_check_enabled: true` out to the remaining compute nodes in batches.
4. **Fast rollback**:
   - Set `common.dns_learn_server_ip_check_enabled` back to `false` on affected nodes. Verify with `sudo cubevsmapdump --map dns_learn_ipchk`. No Cubelet restart is required. Already learned rows stay until their TTL expires.
