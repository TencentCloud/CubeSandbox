# Egress Network Policy

Cube Sandbox egress control is a chain formed by **API validation, template merging, Cubelet embedded network runtime programming, the CubeVS eBPF data plane, and the CubeEgress transparent proxy**. Once you understand this chain, it becomes much easier to predict whether a packet will be forwarded directly, rejected, or steered by port into CubeEgress for HTTP/HTTPS policy enforcement.

This page explains:

- How users configure egress policy from the SDK / API.
- How `allow_out`, `deny_out`, and `rules` are merged and programmed.
- How CubeVS decides, step by step, in the `from_cube` direction.
- How static per-sandbox port steering, original-destination forwarding and HTTPS passthrough work.
- Which traffic reaches CubeEgress and which traffic does not.
- Common configuration examples and troubleshooting steps.

For request-level L7 behavior such as full HTTP/HTTPS rule matching, audit logs, header injection, and TLS CA handling, see [Egress Proxy (Filtering & Secrets)](./security-proxy.md). This page focuses on the network-layer path that makes proxy routing possible.

## Overall architecture

After egress traffic leaves the sandbox, it roughly follows this path:

```mermaid
flowchart LR
    A[Sandbox process] --> B[TAP device]
    B --> C[CubeVS from_cube]
    C -->|static allow_out_v3 L3/L4| D[SNAT + host NIC]
    C -->|allow_out_v3 TCP steering| E[cube-dev]
    E --> F[Host TPROXY :8080/:8443]
    F --> G[CubeEgress]
    G -->|Original IPv4 and port| H[External service]
    D --> H
```

Each component has a distinct responsibility:

| Component | Responsibility |
| --- | --- |
| CubeAPI | Validates syntax, one scheme per sandbox port and the deny-all fallback for `allow_out` domains. |
| CubeMaster | Merges template network configuration with the current create request and schedules the sandbox through Cubelet embedded network runtime. |
| Cubelet embedded network runtime | Checks the merged policy, programs the TAP maps and synchronizes sandbox policy with CubeEgress. |
| CubeVS | Enforces global and sandbox IP policy, steers selected TCP traffic via `allow_out_v3` and handles NAT and sessions. |
| CubeEgress | Uses HTTP Host or HTTPS SNI to select policy, inspects HTTPS only when `rules` govern, and forwards allowed traffic to the original IPv4 address and port. |

A key point: **active outbound policy decisions happen in the `from_cube` direction**, after sandbox traffic enters the TAP device. The host-NIC `from_world` direction handles reverse NAT for existing sessions and port-mapped inbound traffic. It is not the primary allow/deny decision point for outbound policy.

## User-facing configuration fields

At sandbox creation time, these fields jointly control egress behavior:

| Field | Where to set it | Layer | Meaning |
| --- | --- | --- | --- |
| `allow_internet_access` | `Sandbox.create(allow_internet_access=...)` | CubeVS + CubeEgress | Defaults to `true`. Setting it to `false` makes `0.0.0.0/0` the sandbox fallback deny for both direct traffic and proxy IP checks. |
| `allow_out` | `network["allow_out"]` | CubeVS + CubeEgress | Explicitly allowed IPv4 addresses, CIDRs, L4 IP port entries (`<ip>:<port>:tcp\|udp`, `<ip>:icmp`), or DNS domains (`example.com`, `*.example.com`, `<domain>:<port>:http\|https`). IP targets go into CubeVS `allow_out_v3`; domain targets are steered by port to CubeEgress and enforced by SNI/Host. |
| `deny_out` | `network["deny_out"]` | CubeVS + CubeEgress | Sandbox IPv4 addresses or CIDRs to deny on the direct path and during proxy IP fallback. No domains or port-scoped entries. |
| `rules` | `network["rules"]` | CubeVS + CubeEgress | Ordered HTTP/HTTPS rules. Only plain HTTP accepts an IP Host, which steers only that destination on its TCP port. |

CubeVS evaluates the base policy in this order:

1. **Node denylist (`global_deny_out`)**: while `deny_enabled` is true, a match rejects traffic before operator grants, sandbox grants or L7 rules.
2. **TCP port steering first**: a dedicated `(0.0.0.0, port, TCP)/56` sentinel in `allow_out_v3` sends the entire port to CubeEgress, even for an explicitly allowed IP.
3. **Real destination lookup**: on a sentinel miss, or for non-TCP traffic, the longest `allow_out_v3` match selects targeted proxy steering or direct SNAT.
4. **Sandbox `deny_out`**: if it matches, the packet is rejected. TCP is reset when possible; non-TCP is dropped.
5. **Default allow if none matches**: unless `allow_internet_access=false` installed `0.0.0.0/0` in `deny_out`.

A sandbox IP grant can authorize a connection **inside** CubeEgress. It cannot bypass a matching steering row.

::: warning Operator grants also apply to offline sandboxes
Even with `allow_internet_access=false`, Cubelet merges `common.operator_allow_out` into sandbox policy. It adds resolver TCP/UDP 53 grants only for domain rules. Neither overrides global denial or bypasses L7 inspection.
:::

## Entry limits

Before changing a sandbox's eBPF maps, CubeVS counts the final unique map keys produced from `allow_out`, `deny_out`, and the network targets extracted from `rules`. Limit errors propagate back through Cubelet, CubeMaster, and CubeAPI to the sandbox create caller.

| Final map / steering counter | Limit |
| --- | --- |
| `global_deny_out` / `operator_allow_out`: node-local lists | `512` entries each |
| `network.allow_out_v3`: IP/CIDR, protocol and resolver grants, TCP port sentinels and IP-specific steering rows | `8192` shared entries per sandbox |
| `network.deny_out`: unique sandbox deny keys, including built-ins and deny-all when set | `8192` entries |

There is no separate steering-port limit. `198.51.100.1` and `198.51.100.1/32` share a key. Multiple domains on one TCP port share a sentinel. An IP-specific L7 rule adds only `(ip, port, TCP)/56`, not a port-wide sentinel.

Over-limit errors identify the final map counter, actual count, and maximum:

```text
network.allow_out_v3 exceeds maximum entries: got 8193, max 8192
network.deny_out exceeds maximum entries: got 8193, max 8192
```

## Configuration syntax

### `allow_out`

Use `allow_out` for IP or domain grants. It accepts:

- IPv4 addresses, such as `1.1.1.1`, internally treated as `/32`.
- IPv4 CIDRs, such as `203.0.113.0/24`.
- DNS names, such as `api.example.com`.
- Leading `*.` wildcard DNS names, such as `*.example.com`.

The exact address `0.0.0.0` (including `/32` and port-scoped forms) is reserved for the `(0.0.0.0, port, TCP)/56` steering sentinel in `allow_out_v3`. Do not use it in `allow_out`, `match.host` or `match.sni`. This restriction does not apply to the separate `deny_out` map or wider CIDRs such as `0.0.0.0/0`.

Wildcard domains match subdomains only, not the apex domain:

| Config | Matches | Does not match |
| --- | --- | --- |
| `*.example.com` | `api.example.com`, `a.b.example.com` | `example.com` |
| `example.com` | `example.com` | `api.example.com` |

Domains are lowercased and trailing dots are removed. Only valid DNS names are accepted. Dotted-decimal strings that are not valid IPv4 addresses, such as `999.999.999.999`, are rejected or ignored depending on where they appear.

Only domain entries in `allow_out` require a deny-all fallback. This includes custom ports such as `api.example.com:8443:https`, even when the policy also contains `rules`. Do one of the following:

- Set `allow_internet_access=false`; CubeVS will install `0.0.0.0/0` in `deny_out` automatically.
- Or explicitly include `0.0.0.0/0` in `deny_out`.

Domain grants steer only the configured TCP ports. Deny-all prevents default allow both on unsteered ports and during IP fallback inside CubeEgress.

When a sandbox policy includes domain `allow_out` entries or L7 domain rules (`match.sni` / domain `match.host`), Cubelet automatically adds `<resolver>:53:udp` and `<resolver>:53:tcp` for each effective IPv4 DNS resolver on that sandbox (platform default `common.default_dns_servers` or explicitly configured custom resolvers) to the sandbox allow list, and retains them across subsequent domain-policy replacements. Offline or IP-only sandboxes without domain rules do not open port 53 automatically. These entries do not open other ports or override an enabled global deny: when a node enables `common.global_egress_policy.deny_enabled: true`, make sure `common.global_egress_policy.deny_out` does not cover required DNS resolvers. For older sandboxes, see [upgrade compatibility](#upgrade-compatibility).

::: tip Guest `/etc/hosts` and the original destination
Template `--host` and CubeAPI `hosts` affect guest resolution. Whether the application uses DNS, a cached address or `/etc/hosts`, port steering still applies. If allowed, CubeEgress connects to the same IPv4 address and port the application selected.
:::

#### Port- and protocol-scoped entries

An `allow_out` entry can scope a single IPv4 address to an L4 protocol/port, or scope a domain to an HTTP or HTTPS port:

| Entry | Allows |
| --- | --- |
| `203.0.113.10:993:tcp` | Direct L4 TCP 993 to `203.0.113.10` only |
| `8.8.8.8:53:udp` | Direct L4 UDP 53 to `8.8.8.8` only |
| `8.8.8.8:icmp` | Direct ICMP echo to `8.8.8.8` only |
| `api.example.com` (bare domain) | Steered to CubeEgress on `{80/http, 443/https}` |
| `api.example.com:8080:http` | Steered to CubeEgress HTTP listener on port 8080 |
| `api.example.com:8443:https` | Steered to CubeEgress HTTPS listener on port 8443 |

Rules:

- **Port/protocol-scoped IP targets** accept only single IPv4 addresses (optional `/32`) with TCP, UDP or ICMP. Wider CIDRs and `http`/`https` are invalid in this form.
- **Domain targets** with a port only accept `<domain>:<port>:http` or `<domain>:<port>:https`. Raw L4 protocols (`tcp`, `udp`, `icmp`) are rejected for domains.
- The port is a decimal number in 1-65535 without leading zeros. Protocol/scheme names are case-insensitive.
- Domain grants and rules may overlap. All entries steering a given TCP port in a sandbox must use **one scheme** (`http` or `https`), even for different destinations.
- Do not combine a user `allow_out` entry of the form `<ip>:<port>:tcp` with an L7 rule for that same IP and port. The API rejects the conflict. A broader IP/CIDR grant does not bypass steering.
- `deny_out` does not accept port-scoped entries.

**Custom TCP protocols must use a port that is not steered for the destination address**, regardless of which side sends data first. An `<ip>:<port>:tcp` grant does not disable steering. For example, the bare domain `api.example.com` steers TCP ports 80 and 443 for all destinations. Adding `192.0.2.7:443:tcp` does not make port 443 a supported port for arbitrary TCP passthrough.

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

The effective sandbox denylist includes five built-in CIDRs: `10.0.0.0/8`, `127.0.0.0/8`, `169.254.0.0/16`, `172.16.0.0/12` and `192.168.0.0/16`. It applies to direct traffic and to [IP fallback in CubeEgress](#overlapping-domain-grants-and-rules), not to traffic already allowed by a domain or rule. Only CubeVS checks the separate `global_deny_out`, before steering.

In strict mode with `allow_internet_access=false`, `0.0.0.0/0` is already installed as the fallback deny entry in `deny_out`. Additional narrower `deny_out` entries are usually only documentation of intent and do not make the policy stricter than deny-all; the important configuration is the set of `allow_out` holes or L7 `rules` with `host` / `sni` targets.

### `rules`

`rules` alone or combined with IP grants neither require nor automatically enable deny-all, even when `match.host` or `match.sni` names a domain. See [scope of default allow](#default-allow-scope). CubeEgress evaluates these rule fields:

- `name`: human-readable rule name, used for audit and template merging.
- `match.scheme`: `http` or `https`.
- `match.port`: optional destination port (`1-65535`). Requires `match.scheme` when set.
- `match.sni`: accepts only DNS names, leading `*.` wildcard domains and standalone `*`, never IP addresses. Do not set `sni` with `scheme=http`. Omitting both scheme and port still steers 80 and 443, but a rule with `sni` can match only HTTPS. Prefer explicit `scheme=https`.
- `match.host`: accepts domains, leading `*.` wildcard domains and standalone `*`. **A single nonzero IPv4 address (optionally `/32`) requires explicit `scheme=http`**, for example `{"host":"192.0.2.7","scheme":"http"}`. Omitting the scheme would also cover HTTPS, so the API rejects an IP Host in that case.
- `match.host` may include a port. The suffix must equal `match.port` or, if omitted, the default port of an explicit scheme. For example, `api.example.com:8443` requires `port: 8443` and either `scheme: "https"` or `scheme: "http"`. The proxy matches the bare host name.
- `match.method`: list of HTTP methods; methods are ORed.
- `match.path`: exact by default; one trailing `*` means prefix match, such as `/v1/*`.
- `action.allow`: `true` allows, `false` rejects.
- `action.audit`: audit level, such as `metadata`, `full`, or `none`.
- `action.inject`: optional header injection on allowed HTTP or inspected HTTPS requests. HTTPS requires `Host == SNI`. HTTPS passthrough never injects headers.

Different match fields are ANDed together. For example, `scheme=https`, `sni=api.example.com`, `method=["POST"]`, and `path=/v1/*` means all those conditions must match.

To restrict a deny rule to one port, set `match.port` explicitly. For example, `host: "api.example.com:443"` with `scheme: "https"` but no `match.port` also denies matching traffic on 8443 if another entry steers that port for HTTPS. The Host suffix is checked for consistency; it does not narrow a portless deny or steer additional ports.

### Catch-all `*`

`host="*"` or `sni="*"` matches every host/SNI on the rule's steered TCP ports. It is not the same as `*.example.com`, which still matches subdomains only.

A rule that sets `port` + `scheme` steers that TCP port to CubeEgress; omitting `port` steers the default for its scheme (`http` → 80, `https` → 443), and omitting both `port` and `scheme` steers TCP/80 (`http`) and TCP/443 (`https`). To block unsteered traffic unless separately granted (such as automatic DNS grants for `*`), enable deny-all.

`*` can carry credential injection under the same checks as a named host. It may send credentials to every matching host, so prefer explicit HTTPS names.

### Overlapping domain grants and rules

CubeEgress keeps ordered `rules`, domain grants (`allow_out_domains`) and the sandbox IP policy (`allow_out_ips` and `deny_out_ips`) separate. For HTTP it uses Host; for HTTPS it uses ClientHello SNI before deciding whether to decrypt.

1. For the applicable port and scheme, compare the most specific match in `allow_out` domains with the most specific one in `rules`. Exact names and rules pinned to the original destination IP rank first, followed by the longest matching `*.` suffix, then `*` or a hostless rule. Ties go to `rules`. Do not consider HTTP methods or paths at this stage.
2. **An exact domain grant takes precedence over a broader wildcard rule, even a deny rule.** For example, suppose `allow_out` includes `docs.example.com` and the only rule on HTTPS port 443 denies POST to `*.example.com`. TLS for that name passes through without decryption, method checks, or header injection. To restrict that name, specify it explicitly in `rules`.
3. Specificity selects the policy set; **it never sorts or filters the rules within `rules`**. When `rules` governs, the first complete match in configuration order wins. Deny actions have no special priority. For example, append an exact allow rule for `docs.example.com` on the same port after the wildcard deny above. The exact match now ties the domain grant, so `rules` governs and the earlier wildcard still denies POST. If no rule fully matches, deny without falling back to domain or IP grants.
4. With a valid HTTP Host or a valid DNS name in HTTPS SNI, **only if neither set applies** does CubeEgress check the **original destination IPv4 address and TCP port**. A matching `allow_out_ips` grant (including operator grants) allows the connection. Otherwise a matching `deny_out_ips` CIDR denies it. If neither matches, allow by default. For legacy policies missing `deny_out_ips`, this fallback requires an explicit IP grant.

For example, suppose `allow_out=["api.example.com"]` and a single rule denies `host="api.example.com"` with `path="/admin"` and no `match.port`.

Both forms behave identically on HTTP port 80. The exact rule ties the domain grant, so `rules` governs the request. It denies `/admin` explicitly and `/other` because no rule matches. Neither falls back to the domain grant. A portless deny also covers custom ports already steered for the applicable scheme.

The difference is on HTTPS port 443:

- With `match.scheme="http"`, the rule does not apply. HTTPS passes through under the domain grant without path inspection.
- With `match.scheme` omitted, the rule also applies to HTTPS. The proxy decrypts the request before checking its path. The results for `/admin` and `/other` are the same as for HTTP.

To deny only `/admin`, append an allow rule with the same `host` and scheme scope but no path restriction after the deny rule. A portless allow covers only the default ports.

Without valid SNI, HTTPS cannot use a domain grant. If any entry in `rules` covers this HTTPS port, the proxy cannot rule it out and rejects the connection. This includes both allow and deny rules: the method and path are not yet visible. Passthrough requires both an independent IP grant for the original destination address and port and no rules covering that HTTPS port.

## Control-plane merge and programming flow

From a user request to eBPF maps and CubeEgress, the flow looks like this:

```mermaid
flowchart TD
    A[SDK/API request] --> B[CubeAPI validate & map request]
    B --> C[CubeMaster request]
    C --> D[Merge template CubeNetworkConfig]
    D --> E[Cubelet NetworkRuntime EnsureNetwork]
    E --> F[Separate rules, allow_out_domains, allow_out_ips and deny_out_ips]
    F --> G[Sync versioned sandbox policy to CubeEgress]
    E --> H[Build static IP, resolver and steering entries]
    H --> I[CubeVS AddTAPDevice / UpsertTAPDevice]
    I --> J[Validate unique map keys]
    J --> K[allow_out_v3 / deny_out]
```

### 1. CubeAPI mapping and forwarding

`POST /sandboxes` reads `allow_internet_access` at the top level (not `allowInternetAccess`) and `allowOut`, `denyOut` and `rules` under `network`. CubeAPI validates port and scheme syntax and requires one scheme per port. Added `allowOut` domains must satisfy deny-all **in the request itself**, even if the template disables internet access. CubeMaster also checks the merged policy. For example, in Python:

```python
network={
    "allow_out": ["api.example.com"],
    "deny_out": ["0.0.0.0/0"],
    "rules": [...],
}
```

### 2. CubeMaster template merging

If the template also carries a `CubeNetworkConfig`, CubeMaster merges template configuration with the current request:

- `allowInternetAccess`: CubeMaster uses the value sent as `allow_internet_access` on creation, otherwise it inherits the template value. The Python, Node and Go SDKs send this flag only when false. Passing true through these SDKs does not override a template's false.
- `allowOut`: request entries are appended to template entries and deduplicated by string.
- `denyOut`: request entries are appended to template entries and deduplicated by string.
- `rules`: request rules precede template rules. The first matching rule wins. Names must not be empty or whitespace-only and must be unique across the merged list. Repeating a template rule's `name` does not override it. CubeMaster rejects duplicates at merge time and the request returns `400`.

The merged `CubeNetworkConfig` is sent to Cubelet embedded network runtime, which re-validates cross-rule invariants after merging and programs CubeEgress and CubeVS.

### 3. Cubelet policy and map programming

Cubelet sends CubeEgress a versioned policy through the loopback admin API (default `:9091`). HTTP and stream must agree on the policy. Domain grants are **not** appended to `rules`. A bare domain grants `80/http` and `443/https`; a scoped domain grants only its specified pair. Creating or updating a domain or rule policy requires a working CubeEgress.

Cubelet programs static rows per TAP, not DNS-learned addresses:

- `allow_out_v3`: IP/CIDR and L4 grants, on-demand resolver grants, and TCP steering rows. A domain or unrestricted host produces a port sentinel. It takes precedence over IP grants, including `<ip>:<port>:tcp`; CubeEgress still evaluates those grants independently. A single-IP L7 rule instead uses the exact `(IP, port, TCP)/56` key. A caller's TCP grant for that same IP and port conflicts with the rule and is rejected. An IP/CIDR grant without a port or a UDP grant can coexist with it.
- `deny_out`: IP/CIDR denials, including `0.0.0.0/0` when internet access is disabled.

For proxy policies, Cubelet reuses CubeVS's effective sandbox deny CIDRs as `deny_out_ips`. This field travels with the existing `revision`, contributes to the policy `digest` and appears in both the admin `PUT` and the startup `GET /v1/policies/dump`. The node denylist goes only to CubeVS `global_deny_out`, never into the sandbox policy.

## Updating the policy of a running sandbox

`PUT /sandboxes/{sandboxID}/network` is a **full replacement, not a patch**. Send all fields at the top level, including `allowInternetAccess` (alias `allow_internet_access`), without a `network` wrapper. Omitted fields are cleared, not inherited from the template or previous policy.

```bash
curl -X PUT "$CUBE_API/sandboxes/$SANDBOX_ID/network" \
  -H 'Content-Type: application/json' \
  -d '{"allowInternetAccess": false, "allowOut": ["api.example.com"], "denyOut": ["0.0.0.0/0"]}'
```

::: warning Leaving out `allowInternetAccess` can restore internet access
Omitting this flag removes the sandbox's implicit `0.0.0.0/0` deny-all. Unless another deny matches, even an update meant only to change `allowOut` can restore public and private access. This update does not change global policy. Cubelet adds recorded IPv4 resolver grants only if the replacement contains domain rules.

Include `"allowInternetAccess": false` or an explicit `"denyOut": ["0.0.0.0/0"]` on every replacement to retain deny-all. This is required only if the replacement includes an `allowOut` domain, not for `rules` alone.
:::

`allowPublicTraffic` and `maskRequestHost` are CubeSandbox extensions that E2B's update schema does not carry.

`rules` accepts either CubeEgress's ordered rule list or E2B's `{host: [{transform: {headers: {...}}}]}` mapping. Each map entry becomes an allow-and-inject rule named `e2b-transform-<host>`. The mapping cannot specify a `scheme`, so keys must be domains or wildcards, not IP addresses. For an IP Host, use the rule list with explicit `scheme=http`. Deny actions, audit levels and other match conditions also require the list form.

Pass the whole policy as one object to `sandbox.update_network(...)` (Python: `allow_internet_access`), `sandbox.updateNetwork(...)` (Node: `allowInternetAccess`) or `sandbox.UpdateNetwork(...)` (Go: `AllowInternetAccess`).

### What happens to connections that are already open

CubeVS checks `global_deny_out` on **every outbound packet**, including established flows. Changes to `global_deny_out` take effect on the next outgoing packet after the node applies them, even if the sandbox policy generation has not changed. Sandbox updates separately bump `mvm_meta.policy_version` so existing sessions are rechecked against the changed sandbox rules.

- **Still allowed on the same path** — CubeVS retains the session.
- **No longer allowed, or its verdict changed** (including a change of proxy scheme or a switch between SNAT and L7) — on the next outbound packet, CubeVS retires both directions of the session. It attempts a TCP reset and drops UDP and ICMP.

A verdict *change* retires the flow rather than migrating it, because the SNAT and L7 paths disagree about both the reply tuple and which side terminates the TCP connection. The reconnect that follows is evaluated against the new policy like any new flow.

Changing the node denylist alone does not proactively close idle proxy connections. **When a sandbox proxy policy changes or is deleted, CubeEgress rechecks HTTPS passthrough streams without waiting for traffic**, including idle streams. Workers recheck the route and original destination against the new policy. They close streams that are no longer eligible for passthrough, including those that now require MITM, before acknowledging the change. This does not close every HTTP or MITM connection: subsequent requests are checked individually, and upgraded WebSocket frames are not rechecked.

Closing a proxy connection does not itself delete the CubeVS session. While an L7 session remains in `CLOSE` or `TIME_WAIT`, CubeVS rejects a SYN reusing the same source and destination IPs and ports so that delayed packets cannot affect the new connection. Retry with another source port or wait for cleanup. `CLOSE` expires after 10 seconds; `TIME_WAIT` can last up to 120 seconds depending on which side closed first. The reaper runs every 5 seconds. New connections use the current policy.

### Policy versions and reconciliation

Before persisting or delivering a policy, Cubelet compiles the CubeVS plan and checks final map capacity, proxy rules and the serialized admin request size (1 MiB maximum). A failed preflight leaves the old policy unchanged.

For changes involving CubeEgress, Cubelet checks the current proxy state, then saves the last committed policy at a higher recovery revision before writing to the proxy. It verifies the sandbox identity (`policy_id`), `revision` and content `digest` in **both HTTP and stream**, or confirms deletion on both sides, before updating the TAP. Cubelet commits the replacement only after the TAP update succeeds. The revision is independent of the CubeVS session generation and the node denylist.

If the initial proxy read fails, Cubelet keeps the previous policy and revision. If proxy delivery, TAP programming or the final state write fails, Cubelet attempts to restore the previous policy, deleting the new proxy policy if none existed before. This is not atomic: the data planes may temporarily disagree, and restoring grants cannot reopen closed connections. Pending recovery is retried in the background, not the failed replacement. Resubmit the complete policy if still needed. A client timeout or lost response alone does not establish whether the node committed the update.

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
    GP -->|Denied while deny_enabled| J[TCP RST / Drop non-TCP]
    GP -->|No match| A1{TCP steering sentinel?}
    A1 -->|Yes| M[Mark and redirect to cube-dev ingress]
    A1 -->|No| L{Real destination in allow_out_v3?}
    L -->|Targeted steering| M
    L -->|IP grant| Q[TCP/UDP/ICMP NAT]
    L -->|No| D1{deny_out match?}
    D1 -->|Yes, TCP| J
    D1 -->|Yes, non-TCP| K[Drop]
    D1 -->|No| Q
    Q --> R[Redirect host NIC]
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

Normal external traffic is checked against the platform global denylist (`global_deny_out`) first. Traffic denied globally is rejected immediately (TCP is reset and existing sessions are closed; non-TCP is dropped).

Only packets without a global verdict reach `allow_out_v3[ifindex]`:

1. For TCP, probe `(0.0.0.0, port, TCP)/56` **first**. Only a dedicated steering sentinel counts. An ordinary LPM result such as `0.0.0.0/0` is not a sentinel and cannot authorize or steer the probe.
2. On a miss, look up the real `(destination IP, port, protocol)`. Non-TCP starts here. An IP-specific `/56` steering row redirects only that TCP destination. Otherwise an exact L4 or longest IP/CIDR grant permits SNAT.
3. If no row decides, reject matches in `deny_out[ifindex]`; otherwise allow direct SNAT.

For rejected packets:

- TCP: CubeVS tries to synthesize a TCP RST back to the sandbox, so user space usually sees `Connection refused` or an immediate connection failure instead of a long timeout.
- UDP/ICMP: the packet is dropped.

::: tip TCP non-SYN packets without a session
For outbound TCP NAT, only a first packet with `SYN && !ACK && !FIN && !RST` can create a new session. Later TCP packets must find an existing entry in `egress_sessions`. If the sandbox sends a non-SYN TCP packet without a session, CubeVS returns a TCP RST instead of creating a new connection.

This logic happens in the `from_cube` direction. The `from_world` direction only reverse-NATs replies that match `ingress_sessions`; packets without a match are generally passed back to the kernel instead of being evaluated as outbound policy rejects.
:::

### 5. Static L7 proxy steering path

CubeVS marks steered packets and redirects them to `cube-dev` ingress. Host TPROXY maps `0xCE010000` to HTTP `:8080` and `0xCE020000` to HTTPS `:8443`. These are proxy listeners, not the original destination ports.

### 6. Normal NAT/session path

TCP/UDP/ICMP traffic that does not enter L7 steering goes through CubeVS NAT/session tracking:

- TCP: only SYN creates a session; later packets update the TCP conntrack state.
- UDP: the first outbound packet creates an `UNREPLIED` session; the first reply moves it to `REPLIED`.
- ICMP: only Echo Request is handled; the identifier is used as the session-key port equivalent.

SNAT rewrites the sandbox source address `169.254.68.6` to a routable host SNAT IP, allocates a dynamic source port, and redirects the packet to the host NIC.

## Static L7 port steering and CubeEgress domain enforcement

CubeVS does **not** perform DNS interception or IP learning in eBPF. Instead, domain policies (`allow_out` domains and `network.rules`) are enforced end-to-end by **static port steering in CubeVS + protocol-aware enforcement in CubeEgress**:

1. **Guest DNS uses ordinary NAT**: for domain policies, Cubelet grants UDP/TCP 53 to the effective IPv4 resolvers. DNS answers do not create IP grants.
2. **HTTP (`:8080`)**: decide by Host, then evaluate method and path when `rules` governs.
3. **HTTPS (`:8443`)**: the stream listener prereads ClientHello SNI. When a domain grant or the sandbox IP policy allows the connection, the proxy relays TLS unchanged, preserving upstream certificates and mTLS. When `rules` govern, the stream goes to `127.0.0.1:18443` for MITM via conditional PROXY protocol (OpenResty patch `0003`), preserving client and original destination. Only the MITM path can check `Host == SNI`, inspect paths and inject credentials. No PROXY header goes upstream.
4. **Upstream connections**: For HTTP, HTTPS MITM and HTTPS passthrough, including independent IP grants, CubeEgress connects to the original destination IPv4 address and port.

::: warning What a domain match proves
CubeEgress does not resolve names or verify that a name resolves to the destination IP. A client can supply an allowed HTTP `Host` or passthrough TLS SNI even when connecting to an unrelated server. A match alone does not authenticate that server. For HTTPS MITM, CubeEgress still verifies the upstream certificate against the original SNI.
:::

## Which traffic reaches CubeEgress

| Traffic | Goes to CubeEgress? | Reason |
| --- | --- | --- |
| TCP on a port with a sentinel | Yes | Even if a sandbox IP grant also matches. |
| TCP matching an IP-specific steering row | Yes | Other destinations on the same port are unaffected by that row. |
| TCP without a steering match | No | CubeVS applies IP grants, denies and the default action. |
| UDP/53 to a resolver | No | Ordinary NAT if granted by sandbox policy. |
| UDP/ICMP (including QUIC/HTTP3 on UDP/443) | No | L7 steering is TCP-only. CubeVS applies direct IP policy; deny-all blocks traffic without a separate grant. |
| Traffic denied by `global_deny_out` while `deny_enabled=true` | No | Rejected immediately by CubeVS before sandbox rules. |
| `from_world` reply traffic | No | Reply direction uses session reverse NAT. |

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

With `allow_internet_access=False`, the access flow is:

1. Cubelet sends the rule to CubeEgress, installs the HTTPS sentinel `(0.0.0.0, 443, TCP)/56` in `allow_out_v3` and writes `0.0.0.0/0` to `deny_out`.
2. The sandbox resolves `api.example.com` via normal UDP/53 NAT and connects to TCP/443.
3. `from_cube` matches the sentinel, marks the packet `0xCE020000` and redirects it to `cube-dev`.
4. TPROXY delivers it to `:8443`. The matching HTTPS rule selects MITM on `127.0.0.1:18443`.
5. CubeEgress verifies `Host == SNI` and evaluates the rule. It connects to the original destination IPv4 address on port 443 and verifies the upstream certificate for `api.example.com` before forwarding the request.

## Common configuration examples

These examples assume the node denylist does not block the application traffic or its resolvers.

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
- A sandbox without domain rules gets no implicit DNS grants. Check `operator_allow_out` for independent node grants.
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

- The two domain grants share TCP/80 and TCP/443 sentinels in `allow_out_v3`. CubeEgress checks HTTP Host or TLS SNI and forwards allowed traffic to the original IPv4 address and port.
- HTTPS passes through without decryption. Other names are rejected; the deny-all fallback covers unsteered traffic unless separately granted.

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
    sb.commands.run("curl -s -X POST https://api.deepseek.com/v1/chat/completions")
```

Effect:

- The `allow_out_v3` TCP/443 sentinel routes HTTPS through `:8443`; the rule selects internal MITM.
- CubeEgress checks SNI, `Host == SNI`, `method`, and `path`, then connects to the original destination IPv4 address and port and verifies the upstream certificate.

### Example 6: Deny a domain

An HTTP denial returns 403. A stream denial can close the connection before HTTP:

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

- `(443, https)` is steered to CubeEgress even though `action.allow=False`.
- SNI selects HTTPS inspection. After a successful TLS handshake, CubeEgress matches the deny rule, returns HTTP 403 and records audit information.

### Example 7: Mix static IP allow, domain allow, and L7 rules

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
            "1.1.1.1/32",        # static direct-IP service
            "downloads.example.com",
        ],
        "deny_out": ["203.0.113.0/24"],
        "rules": rules,
    },
) as sb:
    sb.commands.run("curl -X POST https://pay.example.com/api/payments/create")
```

Effect:

- `1.1.1.1/32` allows direct SNAT on unsteered ports. On TCP/80 and TCP/443 CubeEgress can use it only if neither domain grants nor `rules` apply.
- `downloads.example.com` uses HTTP Host filtering on 80 and SNI passthrough on 443.
- `pay.example.com` is evaluated by `allow_payment_api` inside CubeEgress on TCP/443 (only `POST /api/payments/*` allowed).
- Deny-all already covers `203.0.113.0/24` on the direct path and during proxy IP fallback, unless an IP grant matches first.

## Behavior cheat sheet

Unless specified, assume no global match or other grants. Domain examples assume deny-all and working DNS. Guest DNS queries are not required for steering.

| Config | Target | Result |
| --- | --- | --- |
| Node `operator_allow_out=["10.20.0.5:443:tcp"]`, sandbox `deny_out=["0.0.0.0/0"]` and an L7 rule for `10.20.0.5:443` | TCP `10.20.0.5:443` | Routed through CubeEgress (L7 retains precedence over `operator_allow_out` in `allow_out_v3`). |
| Node `deny_enabled=true`, global `deny_out=["10.0.0.0/8"]`, node `operator_allow_out=["10.20.0.5:443:tcp"]` or sandbox `allow_out=["10.20.0.5"]` | `10.20.0.5` | Rejected (`global_deny_out` always takes precedence over `allow_out_v3`). |
| `allow_internet_access=False`, no domain rules | Default or custom IPv4 resolver UDP/TCP 53 | No implicit grant. |
| `allow_internet_access=True`, no `allow_out`/`deny_out`/`rules` | Normal public IP | Allowed by default, NATed directly. |
| `allow_internet_access=False`, no allow targets | Any public IP | Rejected by `0.0.0.0/0`. TCP RST, non-TCP drop. |
| `allow_internet_access=False` + `allow_out=["1.1.1.1"]` | `1.1.1.1` | Allowed via static `allow_out_v3`, NATed directly. |
| `allow_internet_access=False` + `allow_out=["api.example.com"]` | `api.example.com` on TCP/80 or TCP/443 | CubeEgress forwards to the original destination after checking Host or SNI. |
| `allow_internet_access=False` + `allow_out=["203.0.113.10:993:tcp"]` | `203.0.113.10` | Only TCP 993 is allowed, NATed directly. Other ports, UDP and ICMP are rejected. |
| `allow_out=["api.example.com"]` + HTTPS rule for `api.example.com` | TCP/443 | Tie: `rules` governs. A nonmatching path is denied, not passed through. |
| `allow_out=["api.example.com"]` + HTTPS rule for `*.example.com` | `api.example.com:443` | Exact grant wins: SNI passthrough on `:8443`. |
| `allow_internet_access=False` + `rules` contains `sni="api.example.com"` | `api.example.com` over UDP/443 (QUIC) or ICMP | Rejected: L7 port steering is TCP-only. |
| `allow_internet_access=True` + `allow_out=["api.example.com"]` with or without `rules` (no deny-all) | - | Rejected with `400 Bad Request` (domain grant requires deny-all). |
| `allow_internet_access=True` + only an HTTPS rule for `api.example.com` (no deny-all) | SNI `other.example.com` on TCP/443 vs. TCP/22, both to a public IP outside the denylist | CubeEgress allows TLS passthrough by default on 443; CubeVS allows direct TCP/22. |
| Same rule + `deny_out=["203.0.113.0/24"]` | SNI `other.example.com` to `203.0.113.10:443` | CubeEgress denies the connection unless a sandbox or operator IP grant covers this destination and TCP port. |
| `deny_out=["203.0.113.0/24"]` | `203.0.113.10` | Rejected unless allow matched first. |
| `allow_out=["203.0.113.10"]` + `deny_out=["203.0.113.0/24"]` | `203.0.113.10` | Allowed because `allow_out_v3` has priority. |
| `allow_out=["*.example.com"]` | `example.com` | Does not match. |
| `allow_out=["*.example.com"]` | `api.example.com` | Matches. |

## Observability and troubleshooting

### Inspect CubeVS maps

`cubevsmapdump` is the host-side tool for inspecting CubeVS business maps. It is installed into the normal command path by the release/install package, so use it directly on a deployed node:

```bash
sudo cubevsmapdump --list-maps
sudo cubevsmapdump --map global_deny_out
sudo cubevsmapdump --map ifindex_to_mvmmeta,allow_out_v3,deny_out
sudo cubevsmapdump --ifindex tapxxx --map ifindex_to_mvmmeta,allow_out_v3,deny_out
```

Useful fields:

| Field | Meaning |
| --- | --- |
| `global_deny_out` | Explicitly listed `common.global_egress_policy.deny_out` CIDRs when `deny_enabled: true`, otherwise empty (omitted, `null`, or `[]` denies nothing). Evaluated before sandbox policy (`allow_out_v3`, `operator_allow_out`, and L7). |
| `ifindex_to_mvmmeta[].policy_version` | Generation for session rechecks, not a steering table. |
| `allow_out_v3` | Check for TCP port sentinels, targeted `/56` steering rows and ordinary IP/CIDR or L4 grants. |
| `deny_out` | Effective sandbox deny CIDRs: the five built-ins plus user entries or `0.0.0.0/0` when internet access is disabled. |

### Check services & CubeEgress health

Use `/admin/v1/health` for liveness. `/admin/v1/ready` returns 503 until both HTTP and stream have initialized. The two subsystems synchronize through a Unix domain socket inside the container by default, leaving host port 9092 free.

```bash
sudo systemctl status cube-sandbox-cubelet.service
sudo systemctl status cube-sandbox-cube-egress.service
sudo systemctl status cube-sandbox-cube-egress-net.service
curl -i http://127.0.0.1:9091/admin/v1/health
curl -i http://127.0.0.1:9091/admin/v1/ready
sudo systemctl restart cube-sandbox-compute.target
```

### Test steering and upgrades locally

On a disposable Linux Docker host with eBPF/TC and TPROXY support, run the following from the repository root:

```bash
make -C CubeEgress test-tproxy IMAGE_TAG=local-test
```

The test uses a privileged container with `--network none`, a private bpffs and veth pairs in place of a microVM. After clearing legacy DNS grants, it keeps the TAP and kernel policy maps in place, stops CubeEgress, requests steering on a ninth port while the proxy is offline, and starts a new proxy process. A local HTTP server serves the Cubelet network controller's policy dump. The test checks that:

- While the dump is pending, `/admin/v1/health` returns 200 and `/admin/v1/ready` returns 503. Already steered HTTP requests receive 403 rather than going direct, even with an independent CIDR grant.
- **A failed offline update never takes effect automatically.** The ninth port still uses SNAT under the old CIDR grant after proxy restart and reconciliation. Only a successful explicit retry steers that port through CubeEgress to the same destination.

The test also covers MITM and selective connection revocation. Set `CUBE_TEST_STREAMS=4096` to hold more idle HTTPS passthrough connections (default 16, range 1–4096). A separate set of 16 connections verifies that identical tuples are refused before cleanup and reconnect under the new policy afterward. The test does not cover a live cluster upgrade.

## Platform global egress policy

Compute nodes enforce two complementary node-local controls configured in `Cubelet/dynamicconf/conf.yaml`:

- **Global denylist (`common.global_egress_policy` → `global_deny_out`):** Evaluated per-packet **before** any sandbox policy (including `operator_allow_out`, sandbox DNS grants, user `allow_out`, and CubeEgress L7). A match immediately rejects the packet and revokes established sessions. Only explicitly listed IPv4 CIDRs in `deny_out` (up to 512 entries) are enforced when `deny_enabled: true`; when `deny_enabled: false`, `deny_out` is inactive, and omitting `deny_out` or setting it to `null` / `[]` denies nothing. The packaged `Cubelet/dynamicconf/conf.yaml` ships with 14 RFC 6890 special-use IPv4 CIDRs pre-populated in `deny_out` and `deny_enabled: false`. Host addresses are not added automatically. Cubelet hot-reloads `common.global_egress_policy` automatically without restarting (invalid YAML edits are rejected while keeping the last valid configuration active).
- **Node-local allowlist (`common.operator_allow_out`):** Layered into every sandbox's `allow_out_v3` map at runtime (never persisted as caller state), up to 512 entries. Accepts IPv4 CIDRs (e.g. `10.200.0.0/24`) and port-scoped IPv4 targets (`<ip>[/32]:<port>:tcp|udp`, `<ip>[/32]:icmp`). These sandbox grants cannot bypass steering or override an enabled `global_deny_out`. Restart Cubelet after editing `common.operator_allow_out`, then replace the policy or recreate the sandbox to apply changes to existing versioned sandboxes.

::: warning Enable global deny protection per node after verification
Global denylist enforcement is controlled by `common.global_egress_policy.deny_enabled` in `Cubelet/dynamicconf/conf.yaml` (default `false`): while `false`, `global_deny_out` is empty. Ensure `deny_out` does **not** cover required DNS resolvers or `operator_allow_out` targets. **We strongly recommend enabling `deny_enabled: true` on a canary node first (hot-reloaded without restarting Cubelet), then rolling it out across all nodes**.
:::

### Configuration in `Cubelet/dynamicconf/conf.yaml`

```yaml
common:
  default_dns_servers:
    - 10.96.0.10
  # Node-local allowlist layered into every sandbox's allow_out_v3 (restart Cubelet after edits).
  # Preserves CubeEgress L7 precedence; does NOT override global_deny_out.
  operator_allow_out:
    - 10.200.0.0/24            # IPv4 CIDR, all ports and protocols
    - 10.0.0.123:123:udp       # port-scoped UDP (<ipv4>[/32]:<port>:udp)
    - 10.0.0.80:443:tcp        # port-scoped TCP (<ipv4>[/32]:<port>:tcp)
    - 10.0.0.80:icmp           # ICMP (<ipv4>[/32]:icmp)
  # Node-local global denylist (hot-reloaded into global_deny_out without restarting Cubelet).
  global_egress_policy:
    deny_enabled: true         # default: false (deny_out is inactive while false)
    # Explicit IPv4 CIDRs to deny (max 512); omitted, null, or [] denies nothing.
    # Packaged conf.yaml ships with 14 RFC 6890 CIDRs pre-populated and deny_enabled: false.
    # Ensure deny_out excludes required DNS resolvers and operator_allow_out targets.
    deny_out:
      - 169.254.0.0/16
      - 172.16.0.0/12
      - 192.168.0.0/16
```

`deny_out` accepts strict IPv4 CIDRs only (not domains or ports). `operator_allow_out` accepts IPv4 CIDRs and single-address protocol/port rules (`<ipv4>[/32]:<port>:tcp|udp`, `<ipv4>[/32]:icmp`). Avoid `0.0.0.0/0` in `deny_out` unless intended, as it blocks all IPv4 egress when `deny_enabled` is `true`.

### Back up, apply and verify

File events trigger a reload of `Cubelet/dynamicconf/conf.yaml`. After validation, Cubelet immediately syncs `common.global_egress_policy` to `global_deny_out`. Two independent checks run every 10 seconds: one catches missed file events, the other retries failed writes and repairs map drift. This interval is not a deadline for changes to take effect. Verify the map after applying or rolling back a change:

```bash
# 1. Back up the current node config before editing
sudo cp /usr/local/services/cubetoolbox/Cubelet/dynamicconf/conf.yaml /tmp/cubelet-conf.yaml.bak

# 2. Edit common.global_egress_policy in Cubelet/dynamicconf/conf.yaml

# 3. Verify the active eBPF map on the node
sudo cubevsmapdump --map global_deny_out

# 4. Roll back by restoring the backup file (hot-reloaded automatically)
sudo cp /tmp/cubelet-conf.yaml.bak /usr/local/services/cubetoolbox/Cubelet/dynamicconf/conf.yaml
```

### Installer and Helm configuration

Manage the global denylist only through `common.global_egress_policy` in each compute node's `Cubelet/dynamicconf/conf.yaml`. One-click (including hybrid compute nodes), Helm and container environment variables do not offer denylist overrides.

- **Upgrade, container recreation, and full reinstall:** One-click `--mode=upgrade`, Kubernetes upgrades, and container recreation preserve the entire existing policy without merging individual fields (one-click `--mode=upgrade` also preserves `common.default_dns_servers` and `common.operator_allow_out`, while `--mode=install` resets `conf.yaml` to packaged defaults). Only a missing file or missing policy block uses the package defaults (off, 14 prefilled IPv4 CIDRs). An omitted, `null` or empty `deny_out` in an existing policy denies nothing. Set `deny_enabled: false` to disable enforcement without losing the list.
- **New and replacement nodes:** Kubernetes relies on the original node's toolbox hostPath. Direct container deployments also need persistent configuration. Policies do not sync between nodes. If enforcement is required from the first workload, configure the node and verify `sudo cubevsmapdump --map global_deny_out` before allowing scheduling. Back up the configuration before rolling back to a release without this feature.
- **Operator grants:** For one-click deployments, edit `common.operator_allow_out` directly in `Cubelet/dynamicconf/conf.yaml` (`--mode=upgrade` preserves `common.global_egress_policy`, `common.default_dns_servers`, and `common.operator_allow_out` automatically). Direct container launches accept `CUBE_SANDBOX_OPERATOR_ALLOW_OUT` (unset preserves `conf.yaml`; `""` or `"[]"` clears the list to `[]`). For Helm, keep `cubeNode.operatorAllowOut` in `runtime-values.yaml` on every upgrade — supply a full replacement list or `[]` to clear it.

### Changing platform DNS

**Rebuild memory snapshot templates that inherited the old platform DNS settings.** Restoring a snapshot preserves its `/etc/resolv.conf`. Even after Cubelet loads the new defaults, new sandboxes created from an old template still use the old resolvers.

1. **Check `deny_out` coverage first.** Ensure `common.global_egress_policy.deny_out` does not cover either the old or new IPv4 resolvers while both are in use (when domain or L7 domain rules are configured, Cubelet automatically grants TCP/UDP 53 for each sandbox's effective IPv4 resolvers in sandbox `allow_out_v3`).
2. **Update the defaults and rebuild templates.** Change `common.default_dns_servers` on each compute node or update `cubeNode.dns.sandbox.nameservers` in Helm. Once the new settings take effect, rebuild affected memory snapshot templates. Omit `--dns` to continue inheriting platform DNS.
3. **Verify and migrate workloads.** Create a sandbox from the new template, inspect `/etc/resolv.conf` and resolve a hostname used by the workload. Once verified, switch workloads to the new template and replace sandboxes still using the old resolvers.
4. **Retire old resolvers last.** Keep the old resolvers reachable until old templates are out of use and no running or paused sandbox needs them. To explicitly block a retired resolver IP across all sandboxes on a node, add its `/32` to `common.global_egress_policy.deny_out`.

## Upgrading from v0.9.0 and earlier (global egress impact and production upgrade plan) {#upgrade-from-v0-9-0}

This release introduces a **node-local global egress denylist (`global_deny_out`)** configured in `Cubelet/dynamicconf/conf.yaml` (`common.global_egress_policy`) and extends node-local `common.operator_allow_out` to support both IPv4 CIDRs and port-scoped IPv4 targets. Review the impacts below and follow the staged production upgrade plan before rolling your cluster.

### Impact of platform global egress policy

| Area | `v0.9.0` and earlier | New release | Production impact |
| --- | --- | --- | --- |
| **Sandbox DNS authorization** | Cubelet added node default DNS servers to a sandbox's `allow_out_v3` when domain or L7 domain rules were configured | Only domain grants or domain rules trigger automatic UDP/TCP 53 grants for effective IPv4 resolvers (default or custom) | Before enabling `deny_enabled: true`, verify `common.global_egress_policy.deny_out` does not cover required DNS resolvers |
| **Node-local `operator_allow_out`** | `common.operator_allow_out` accepted IPv4 CIDRs and merged them into each sandbox's `allow_out_v3` (preserving L7 precedence) | Supported on both fresh installs and upgrades; now also accepts `<ip>[/32]:<port>:tcp\|udp` and `<ip>[/32]:icmp`, still merged into sandbox `allow_out_v3` (preserving L7 precedence) | Before enabling `deny_enabled: true`, ensure `deny_out` excludes required `operator_allow_out` targets |
| **Global denylist enforcement** | Relied on built-in private ranges or per-sandbox policies | `common.global_egress_policy` enforces explicitly configured `deny_out` CIDRs (packaged `conf.yaml` ships with 14 RFC 6890 CIDRs pre-populated; omitted/`null`/`[]` denies nothing) gated per node via `deny_enabled` (default `false`) | Nodes keep denies off by default during rollout, enabling **per-node canary** denylist rollout without a cluster-wide cutover |

### Node-local `operator_allow_out` and sandbox DNS behavior

#### 1. Node-local `operator_allow_out`

- **Supported on fresh installs and upgrades**: Configure `common.operator_allow_out` in `Cubelet/dynamicconf/conf.yaml` (or via Helm `cubeNode.operatorAllowOut`). Accepts up to `512` IPv4 CIDRs or port-scoped targets (`<ip>[/32]:<port>:tcp|udp`, `<ip>[/32]:icmp`).
- **When changes apply**: Cubelet reads the list at startup and applies it on creation, policy replacement or migration of an unversioned policy. The installed grants are saved separately from caller policy as `operatorAllowOut`. Restarts and failed-update recovery replay that snapshot, including grants removed from the node configuration.
- **L7 precedence and global deny interaction**:
  - Because `operator_allow_out` lives in sandbox `allow_out_v3`, CubeEgress L7 rules retain precedence (a conflicting TCP port rule on the same `(ip, port)` as an L7 rule yields to L7).
  - Once `common.global_egress_policy.deny_enabled: true` is enabled on a node, `global_deny_out` overrides sandbox `allow_out_v3` (including `operator_allow_out`). Narrow `deny_out` so it does not cover IPv4 addresses that sandboxes must reach via `operator_allow_out`.

#### 2. Sandbox DNS authorization (platform default and custom DNS)

- Cubelet records the effective IPv4 DNS servers (platform `common.default_dns_servers` or custom resolvers) under `dnsAllowOutCIDRs` at creation time. It adds `<ip>:53:udp` and `<ip>:53:tcp` to sandbox `allow_out_v3` only for domain `allow_out` targets or domain `host` / `sni` rules (including `*`). A rule omitting both fields does not itself grant DNS. Removing the last domain target on replacement removes the implicit grants. IPv6 resolvers are skipped.
- Grants are restricted to **UDP 53 and TCP 53 only**, leaving non-DNS ports on the resolver IP closed. If workloads also access other ports on that same IP (such as `80` or `443`), allow those ports explicitly via `operator_allow_out` or sandbox `allow_out`.
- Because `global_deny_out` takes precedence over sandbox `allow_out_v3`, ensure `common.global_egress_policy.deny_out` does not cover required DNS resolver IPs when `deny_enabled: true`.

### Upgrade compatibility

#### Scope of default allow {#default-allow-scope}

As in `v0.9.0`, you can create or replace a policy containing `rules` without deny-all if `allow_out` has no domains. **The same configuration can now steer more traffic.**

- **Unsteered traffic** still follows CubeVS IP grants and denies, then default allow if nothing matches. An HTTP rule for an IP Host steers only that IP and port; by itself it leaves other destinations on that port unsteered.
- **Steered traffic** with a valid HTTP Host or HTTPS domain SNI falls back to the sandbox IP policy only when neither `rules` nor a domain grant applies. An explicit rule denial or no complete match under `rules` is final. Without valid SNI, HTTPS requires an explicit IP grant and no rule covering the HTTPS port.

For example, enable internet access and configure only an HTTPS rule for `sni="api.example.com"` on TCP/443. In `v0.9.0`, a connection to `other.example.com` at an IP not learned for the rule could go direct by default. Now the rule steers TCP/443 for **all destinations**. With SNI `other.example.com`, a public IP outside the denylist still works, but via TLS passthrough. A private address such as `10.0.0.8` needs an explicit IP grant. The steered port does not support arbitrary TCP.

::: warning One-way migration from DNS learning
Upgrade Cubelet, CubeVS and CubeEgress together. Use the image built from `CubeEgress/Dockerfile`, which includes OpenResty patches `0003` (per-connection PROXY protocol), `0004` (closing revoked passthrough connections) and `0005` (rejecting startup when transparent listeners are unavailable). Replacing Lua files alone is insufficient.

If `nginx -t` reports a `setsockopt(IP_TRANSPARENT)` failure, check kernel support for transparent proxying and verify that the container starts with `CAP_NET_ADMIN` or `CAP_NET_RAW`. Ordinary listening sockets cannot receive TPROXY traffic.

If a policy has no revision or TAP metadata is missing, Cubelet clears old grants before restoring steering. Sandboxes that need the proxy temporarily deny external egress until both HTTP and stream confirm the desired policy. Existing connections may break during this interval. IP-only policies can be restored directly.

Recovery removes legacy `domain:port:tcp`, `domain:port:udp` and `domain:icmp` grants, retaining valid IP grants including `ip:icmp`. Review saved policies and templates before upgrading; raw TCP is not automatically interpreted as HTTP or HTTPS. Choose the actual application scheme or an explicit IP/protocol grant. Rollback to the DNS-learning version is not supported.

Recovery replays otherwise valid legacy `rules` **without adding deny-all**. Its absence alone for `rules` does not block cloning or snapshot restore. Node migration does not rewrite CubeMaster's saved create spec. Legacy domain L4 grants in that spec can still fail validation. In that case, replace the running sandbox's full policy and verify the saved spec before cloning or taking a snapshot.

Also review `rules` before upgrading. An IP Host requires explicit `scheme=http`, SNI cannot be an IP address, and HTTP rules cannot specify SNI. For HTTPS path checks use a DNS name covered by the server certificate. For TCP access alone, an `allow_out` entry such as `192.0.2.7:443:tcp` grants access without inspecting HTTP content.

If the remaining policy cannot be compiled (for example, an incompatible Host/SNI combination or conflicting HTTP and HTTPS schemes on one port), Cubelet does not skip individual rules. It installs `deny_out=["0.0.0.0/0"]` for that sandbox, removes its proxy policy and logs `quarantining incompatible policy`. Other sandboxes continue recovery. The original configuration is retained only in `quarantinedPolicy` in the sandbox state and is never delivered. Use the logged sandbox ID to submit a corrected full replacement. Restarting alone does not clear quarantine.

If CubeEgress logs `rejecting invalid policy for` during bootstrap, it revokes the affected sandbox's previous grants. Replaying the same revision cannot restore a quarantined versioned policy. Submit a corrected full replacement through Cubelet with a higher `revision`. Revision conflicts and policy store failures still prevent CubeEgress from becoming ready.
:::

- **Node-local `operator_allow_out` and L7 rules:** One-click `--mode=upgrade` backs up the old `Cubelet/dynamicconf/conf.yaml` and automatically preserves `common.global_egress_policy`, `common.default_dns_servers`, and `common.operator_allow_out` (`--mode=install` resets `conf.yaml` to packaged defaults). With Helm, keep `cubeNode.operatorAllowOut` in your upgrade values. More specific L7 rules still go through CubeEgress. You can narrow broad CIDRs to `<ip>:<port>:tcp|udp` or `<ip>:icmp`.
- **DNS in existing sandboxes:** Startup replays saved IP grants, so resolver grants can survive removal of the last legacy domain during migration. A full replacement recalculates implicit UDP/TCP 53 grants for domain targets using `dnsAllowOutCIDRs`, falling back to node defaults if the list is empty.
- **Long-lived HostPort connections:** On `v0.9.0` and earlier, later traffic could rebuild a port-mapping session after idle expiry. The client must now open a new TCP connection, even with `global_deny_out` empty. For long idle periods, set the TCP keepalive idle time and probe interval below three hours and make sure the client can reconnect.

### Production upgrade plan (`v0.9.0` and earlier to the new release)

Follow a three-phase rollout in production: **inventory read-only -> roll compute nodes in batches (with `deny_enabled: false`) -> enable global deny protection node by node**. Disabling the node denylist does not prevent connection interruptions during policy migration.

#### Phase 0: Pre-upgrade read-only inventory and policy review

1. **Inspect existing configs across compute nodes**:
   - **Kubernetes (Helm)**: Back up the active release `values.yaml` and check `cubeNode.operatorAllowOut` plus `cubeNode.dns.sandbox.nameservers` (or `followNodeDns` and host `/etc/resolv.conf` when the list is empty).
   - **One-click / hybrid compute hosts**: Review `common.default_dns_servers` and `common.operator_allow_out` in `/usr/local/services/cubetoolbox/Cubelet/dynamicconf/conf.yaml`.
2. **Design `deny_out` carefully**:
   - Ensure `deny_out` covers sandbox hosts, cloud metadata (`169.254.169.254/32`), and control-plane subnets while excluding required DNS resolver IPs and any `operator_allow_out` / shared-service targets.
   - Optionally narrow broad `operator_allow_out` CIDRs to `<ip>:<port>:tcp|udp` or `<ip>:icmp`.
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
   - Local maps: `sudo cubevsmapdump --map global_deny_out` reflects `common.global_egress_policy` in `Cubelet/dynamicconf/conf.yaml`.
   - Functional smoke test: verify that an offline sandbox gets no implicit DNS grants. Add a domain rule to test DNS resolution and CubeEgress L7 proxying / credential injection. Check `operator_allow_out` targets and recovered sandbox connectivity.

#### Phase 2: Enable global deny protection node by node (canary rollout and rollback)

1. **Back up `conf.yaml` and review `deny_out`**: Confirm that `common.global_egress_policy.deny_out` does not block the node's platform DNS or required `operator_allow_out` targets.
2. **Enable denies on one canary node first**:
   - Set `common.global_egress_policy.deny_enabled: true` in the canary node's `Cubelet/dynamicconf/conf.yaml`. For Kubernetes, edit the file under the host's toolbox directory. No Cubelet restart is needed.
   - Verify active eBPF entries with `sudo cubevsmapdump --map global_deny_out`.
3. **Verify canary traffic before expanding**:
   - Verify sandboxes on the canary node are blocked from protected destinations (such as cloud metadata `169.254.169.254`, host IPs, or control-plane private CIDRs).
   - Verify platform DNS, public internet access, and `operator_allow_out` services remain reachable.
   - Roll `deny_enabled: true` out to the remaining compute nodes in batches.
4. **Fast rollback**:
   - Flip `common.global_egress_policy.deny_enabled` back to `false` (or restore the backed-up `Cubelet/dynamicconf/conf.yaml`) on affected nodes. Verify the rollback with `sudo cubevsmapdump --map global_deny_out`. No Cubelet restart is required.
