# Egress Proxy (Filtering & Secrets)

Cube Sandbox includes a per-host transparent egress proxy — **CubeEgress** —
that applies L7 rules to outbound HTTP/HTTPS requests routed through it,
either allowing, denying, or rewriting them on the fly.

::: warning Global denylist takes precedence
CubeVS checks `global_deny_out` before sandbox rules (including `operator_allow_out`,
sandbox `allow_out`, and CubeEgress L7). When `common.global_egress_policy.deny_enabled`
is `true`, a `global_deny_out` match blocks traffic even if the sandbox or an L7 rule
allows it. Node-local `common.operator_allow_out` entries are merged into sandbox
`allow_out_v3` and preserve CubeEgress L7 precedence.
See [platform global egress policy](./network-policy.md#platform-global-egress-policy).
:::

The examples below assume the destination is not blocked by `global_deny_out` and the
guest can reach its DNS resolver. When a sandbox policy includes domain or L7 domain
rules, Cubelet appends the sandbox's effective IPv4 resolvers (platform defaults or
explicit custom resolvers) to sandbox `allow_out_v3` on TCP/UDP 53; ensure
`global_deny_out` does not cover the node's required DNS resolvers when
`common.global_egress_policy.deny_enabled` is `true`.

The proxy gives you three primary controls, all driven by the same
rule list attached at sandbox-creation time:

- **Domain filtering** — allow/deny outbound requests by SNI, host,
  HTTP method, scheme, or exact path.
- **Credential injection** — append static headers (typically
  `Authorization: Bearer …`) so the workload never sees the raw
  secret.
- **Access auditing** — record proxy decisions and TLS handshake
  failures in a per-host JSONL audit log.

Upstream `proxy_read_timeout` / `proxy_send_timeout` are 2h (same
order as CubeProxy). `proxy_connect_timeout` stays 10s.

Outbound WebSocket connections (`ws://` and `wss://`) use the HTTP and
HTTPS listeners. The proxy applies L7 rules to the opening HTTP handshake,
then forwards WebSocket frames after a successful upgrade. Upgrade headers
for other protocols are not forwarded. The two-hour timeouts limit gaps
between I/O operations, not the total connection lifetime.

Filtering other upgrade headers relies on upstreams honoring HTTP upgrade
negotiation. If a client sends an `Upgrade` header and an upstream returns
`101 Switching Protocols` without negotiating it, nginx can still switch to
a tunnel. L7 rules do not inspect traffic after that switch.

## Host kernel

CubeEgress requires the compute-node Linux kernel to be **5.4.259 or later**.
CubeVS stamps an L7 `skb->mark` on L7 TCP packets, including the SYN, and
redirects the packet to `cube-dev` with `bpf_redirect(BPF_F_INGRESS)`. Host
TPROXY matches that mark and delivers the connection to CubeEgress. Upstream
Linux 5.4.259 keeps `skb->mark` across that redirect. Older 5.4 kernels,
including OpenCloudOS `5.4.241` without the backport, clear the mark in
`skb_scrub_packet`, so TPROXY never fires. Later series such as 5.10 and 6.6
already keep the mark. On a 5.4 host, require either `uname -r` **≥ 5.4.259**
or a vendor kernel that includes the same mark-preservation backport. A
vendor kernel can still report `5.4.241` after that backport, so `uname -r`
alone is not enough.

## How it intercepts

CubeEgress runs as a host-network container and binds two TPROXY
listeners on the sandbox-facing IP — an HTTP listener on 8080 and
an HTTPS listener on 8443. Which traffic reaches each listener is
decided per-rule by the port/scheme mapping (see
[Custom L7 ports](#custom-l7-ports)), not by a fixed destination
port:

```
sandbox ──→ cube-dev (host iface)
              │
              ├─ eBPF (mvmtap) resolves the outbound (host, port) to
              │     a scheme via allow_out_v3 and stamps an skb->mark
              │     (HTTP or HTTPS) on the SYN
              │
              ├─ iptables mangle/PREROUTING -m mark -j TPROXY
              │     HTTP mark  → 192.168.0.1:8080  (HTTP listener)
              │     HTTPS mark → 192.168.0.1:8443  (HTTPS listener)
              │
              ▼
       CubeEgress (OpenResty + lua)
              │
              ├─ ssl_certificate_by_lua → mint a leaf cert for the
              │                            requested SNI, signed by
              │                            the CubeEgress root CA
              │                            (baked into the template
              │                            at build time)
              │
              ├─ access_by_lua → match L7 rules; allow / deny / inject
              │
              └─ proxy_pass → original destination IP (preserved via
                              IP_TRANSPARENT)
```

Because the leaf cert's chain validates against the CubeEgress root
CA already trusted by the sandbox's system store, the workload's
TLS client doesn't notice the MITM and the proxy can read and
rewrite request/response data legitimately.

## Domain filtering

Each rule has a `match` object listing the conditions it applies to,
and an `action` saying what to do when the conditions all match.
First-match-wins. A request that matches no L7 rule is denied,
unless the request identity is not an L7 target and CubeVS recorded
an L3 allow on the ingress session.

```python
from cubesandbox import Sandbox, Rule, Match, Action

rules = [
    # Block the apex by exact host match.
    Rule(
        name="deny_example_apex",
        match=Match(scheme="https", host="example.com"),
        action=Action(allow=False),
    ),
    # Allow any subdomain via the *.<domain> SNI form.
    Rule(
        name="allow_example_subdomains",
        match=Match(scheme="https", sni="*.example.com"),
        action=Action(allow=True),
    ),
]

with Sandbox.create(network={"rules": rules}) as sb:
    sb.commands.run("curl -s https://www.example.com")  # → upstream
    sb.commands.run("curl -s https://example.com")      # → 403 from CubeEgress
```

Match fields (all optional, AND'd together):

| Field | Type | Notes |
| --- | --- | --- |
| `scheme` | `"http"` / `"https"` | Case-insensitive. See [Custom L7 ports](#custom-l7-ports) for how `scheme` interacts with `port`. |
| `port` | int | Destination TCP port to intercept, `1`–`65535`. Must be paired with `scheme`; see [Custom L7 ports](#custom-l7-ports). |
| `sni` | string | TLS ClientHello SNI; supports leading `*.` for "any subdomain" — `*.example.com` matches `www.example.com` and `foo.bar.example.com`, but not the apex |
| `host` | string | Match against the HTTP `Host:` header (port stripped); same semantics as `sni` — exact match, or leading `*.` for "any subdomain" (case-insensitive) |
| `method` | list of methods | OR within the list (`["GET", "POST"]`) |
| `path` | string | Match against `ngx.var.uri`; exact match by default, or a single trailing `*` for prefix match (e.g. `/v1/*` matches `/v1/chat` and `/v1/embeddings`) |

A request must match every present field; absent fields are
wildcarded.

### Custom L7 ports

By default a rule intercepts the classic `{80/http, 443/https}`
set. The optional `port` + `scheme` pair narrows or extends which
TCP port gets steered through the proxy:

| `port` | `scheme` | Intercepts |
| --- | --- | --- |
| omitted | omitted | `{80/http, 443/https}` — the default set (backward compatible) |
| omitted | `"http"` / `"https"` | only that scheme on its default port (`http` → 80, `https` → 443) |
| set | set | exactly that `(host, port, scheme)` tuple — e.g. an API on `tcp/8443` |
| set | omitted | invalid — `port` requires `scheme` |

```python
from cubesandbox import Sandbox, Rule, Match, Action

rules = [
    # Intercept an internal API on a non-standard HTTPS port.
    Rule(
        name="internal_api",
        match=Match(host="api.internal.example", port=8443, scheme="https"),
        action=Action(allow=True),
    ),
    # Intercept plain HTTP on a custom port.
    Rule(
        name="custom_http",
        match=Match(host="metrics.internal.example", port=18080, scheme="http"),
        action=Action(allow=True),
    ),
    # scheme alone keeps the classic port but only matches one side.
    Rule(
        name="https_only",
        match=Match(host="public.example", scheme="https"),
        action=Action(allow=True),
    ),
]

with Sandbox.create(network={"rules": rules}) as sb:
    sb.commands.run("curl -s https://api.internal.example:8443/health")
    sb.commands.run("curl -s http://metrics.internal.example:18080/")
    sb.commands.run("curl -s https://public.example/")  # → proxied
```

Constraints (enforced by the SDK client and re-checked server-side):

- `port` must be in `[1, 65535]`; `scheme` must be `http` or
  `https` (case-insensitive).
- An L7 host must be a domain name or a single IP — subnet CIDRs
  are rejected (a subnet can't appear in an HTTP `Host:` header or
  TLS SNI).
- Every rule sharing the same `(host, port)` must agree on
  `scheme`; a conflicting policy is rejected outright.
- At most 8 distinct `(port, scheme)` tuples per host.

Traffic to a port no rule covers still falls back to the L3/L4
`allow_out` / `deny_out` policy and never reaches CubeEgress.

An omitted `port` means different things for allow and deny rules.
An **allow** rule without `port` narrows to the default set
`{80/http, 443/https}` — fail-closed, so a custom-port flow is only
proxied when a rule names that port. A **deny** rule without `port`
is port-agnostic within the host — it matches every intercepted flow
to the host regardless of port. This keeps a broad host deny from
being bypassed by a narrower custom-port allow: with
`deny host="*.example.com"` and `allow host="api.example.com",
port=8443, scheme="https"`, the deny still matches
`api.example.com:8443`, so the outcome is decided by rule order
(first match wins). List the more specific allow rule first to grant
the exception.

The same domain may appear in both the L3/L4 `allow_out` list and an
L7 `rule`. In that case the two coexist: the domain's learned IPs get
a plain `/32` any-port allow entry (so non-rule ports keep ordinary
L3/L4 SNAT access) **and** an L7 `(ip, port)` entry per rule port (so
those ports are steered through CubeEgress). The more specific
`(ip, port)` match wins for the rule's ports; the `/32` covers the
rest. Put another way, adding an L7 rule for a domain already in
`allow_out` does **not** remove its plain L3 access — it only adds L7
interception on the rule's ports.

::: tip Single-level vs multi-level subdomain
`*.example.com` matches **all** subdomains regardless of label
depth. To allow only single-level subdomains (e.g. `www`,
`api`) you have to add explicit `host="…"` deny rules for the
nested cases you don't want.
:::

A deny action returns HTTP 403 from CubeEgress without contacting the
upstream. The sandbox may already have resolved the destination via DNS.

If no L7 rule matches and the request identity is not an L7 target,
CubeEgress falls back to the L3 verdict CubeVS stored on the ingress session.
That verdict is the sandbox L3 result: `allow_out`, then `deny_out`, then
default allow. That is what lets `b.vip.com` keep the sandbox L3 verdict
when another domain such as `a.vip.com` has already made the shared IP an
L7 intercept. Fallback only applies that L3 allow or deny. It does not
run L7 `inject`, `method`, `path`, or per-rule audit. On a shared IP,
L7 rules constrain only the identities they name. A request whose SNI,
Host, and destination IP are not L7 targets follows the sandbox L3
verdict. The guest can set SNI and Host, so those L7 actions are not
an egress boundary for unnamed identities. A request is an
L7 target when its SNI, Host, or destination IP matches any rule `host`
or `sni`, including deny rules. CubeEgress ignores one trailing DNS dot
on the request Host and SNI, so `a.vip.com.` is the same L7 identity as
`a.vip.com`. A rule that omits both `host` and `sni` does not make any
request an L7 target; if that traffic still reaches CubeEgress because
another name learned the shared IP, an unmatched request follows L3.
Connecting to a literal IP such as `https://10.99.1.1` is not an L7
target unless a rule names that IP, so those requests also follow L3.
An IP literal in a rule closes fallback
for that destination IP. `1.2.3.4/32` is the same L7 identity as
`1.2.3.4`. A `*` rule closes fallback for every request,
including IP literals.
The fallback bit is cached on the TCP connection: DNS learning or TTL
expiry does not change an already established connection until CubeVS
restamps the session. Until `policy_version` changes, that connection
keeps the L3 fallback verdict from intercept time, including after a
DNS TTL expiry that would otherwise drop a learned allow. After Cubelet
recover re-attaches the TAP program, it converges leftover `/56` and
`/48` L7 rows to `/58` and bumps `policy_version` only when that
rewrite happened, so established L7 sessions restamp. See [Egress Network Policy](./network-policy.md).

## Credential injection

### Agent credentials: substitute only on use

Keep E2B's `Sandbox.create`, `envs` and host-keyed `network.rules`. Use the
CubeSandbox `transform.credentials` extension for tools that read a token at
startup. Unlike `transform.headers`, it does not attach a credential to every
matching request. Each variable receives a fresh random placeholder on create.

```python
import os
from cubesandbox import Sandbox

def policy(token):
    return {"rules": {"api.github.com": [{"transform": {"credentials": {
        "GH_TOKEN": token
    }}}]}}

sb = Sandbox.create(allow_internet_access=False, envs={"LANG": "C"},
                    network=policy(os.environ["GH_TOKEN"]))
sb.commands.run("gh api user --jq .login")
sb.update_network({**policy(os.environ["NEW_TOKEN"]), "allow_internet_access": False})
```

```ts
import { Sandbox } from "@cubesandbox/sdk";

const sb = await Sandbox.create({
  allowInternetAccess: false, envs: { LANG: "C" },
  network: { rules: { "api.github.com": [{ transform: { credentials: {
    GH_TOKEN: process.env.GH_TOKEN!
  } } }] } }
});
```

The example assumes the guest has the GitHub CLI installed. The CLI reads
`GH_TOKEN` at startup. CubeEgress replaces its placeholder in the outgoing
Authorization header. A public probe to the same host gets no token.
The default leaves request bodies alone, including large JSON uploads.

For an OAuth client that submits a refresh token in a form, opt in on
that variable only. The client sends the placeholder in the form field.
The proxy escapes the replacement and updates the body length.

```python
network = {"rules": {"auth.example.org": [{"transform": {"credentials": {
    "REFRESH_TOKEN": {
        "value": os.environ["REFRESH_TOKEN"],
        "injection_location": {"body": True},
    }
}}}]}}
```

Use `injectionLocation: { body: true }` in TypeScript. Set both `header` and
`body` to true only if the same variable is used in both locations.

- The SDK expands this shortcut into one HTTPS port 443 allow rule and separate
  `network.credentials` bindings. To scope a credential independently, use
  `network={"rules": rules, "credentials": {"TOKEN": {"value": token, "allowed_hosts": ["api.example.org"]}}}`
  with ordered L7 rules (TypeScript: `allowedHosts`). A credential does not
  grant network access. Use exact hosts where possible. `*.example.org` excludes
  the apex; `*` authorizes any allowed HTTPS destination receiving that token.
- Pass several variable names for distinct accounts. Do not repeat a name in
  `envs`. CubeMaster resolves existing bindings by variable name, even after reconnect. Network
  updates replace the full policy: keep the rules and credentials you still
  need; omit a binding to revoke it. New variables require a new sandbox.
  A revoked name cannot be rebound to an old placeholder. Resume a paused
  sandbox before updating its policy. A rejected update preserves its prior
  bindings. After an ambiguous failure, retry the full desired policy.
- Fork copies the source's active bindings with their placeholders. Rotating
  a credential in the child does not change the source. Ordinary creation
  from a template or snapshot does not inherit these bindings. For new
  processes, a memory restore overrides a revoked placeholder with an empty
  value in envd. A filesystem-only restore omits it. Neither operation can
  change environment values already cached by a running process.
- Omitted locations and string values enable headers only. Explicit locations
  enable exactly the selected fields. Basic authorization is decoded and
  re-encoded. A rewritten header value over 8192 bytes, including the Basic
  prefix and encoding, returns HTTP 431. Routing and framing headers are excluded.
- Body injection supports uncompressed JSON and URL-encoded forms. Inputs over
  8 MiB pass through unchanged, including any literal placeholders. Use a
  header for authentication on large uploads. If a replacement expands a
  supported body beyond 8 MiB, the proxy returns HTTP 413. These rules apply
  to fixed-length and chunked uploads. Nginx still buffers requests.
- Unmatched requests retain their normal audit and debugging behavior. A
  placeholder outside its authorized host or location stays literal. Protocols
  that sign requests locally need a different authentication mechanism.
- Upgrade the proxy and all control-plane components before use. As with
  static injection, real values travel in trusted policy storage, not in guest
  environment variables. This is not a vault. Use only trusted destinations:
  an upstream can reflect a credential in a response. At most 32 bindings,
  4096 bytes per secret. Do not combine with static injection in one policy.

### Static headers

Inject rules attach static headers to outbound requests after the
match succeeds. The classic case is auth-token injection:

```python
from cubesandbox import Sandbox, Rule, Match, Action, Inject

rules = [
    Rule(
        name="deepseek_api",
        match=Match(scheme="https", host="api.deepseek.com",
                    method=["POST"], path="/v1/chat",
                    sni="api.deepseek.com"),
        action=Action(
            allow=True,
            audit="metadata",
            inject=[Inject(
                header="Authorization",
                format="Bearer ${SECRET}",
                secret="sk_xxxxxxxx",  # operator-side, never seen by the sandbox
            )],
        ),
    ),
]
```

Behavior:

- The workload calls the API **without** any `Authorization`
  header. CubeEgress sees the bare request, evaluates the
  inject list after the match, and adds `Authorization: Bearer
  sk_xxxxxxxx` before forwarding.
- `format` defaults to `"${SECRET}"` (the raw secret as the
  whole header value); use `"Bearer ${SECRET}"` or any other
  template containing the `${SECRET}` placeholder for non-bearer
  schemes.
- Inject only fires when `action.allow=true`. A deny rule with
  `inject=[…]` is a configuration error — the inject is dropped.
- `host="*"` and `sni="*"` can carry `inject`. The secret is attached to
  every destination the rule matches, under the same gates as a named host.

The point of the inject path is that the secret stays on the
operator side: it lives in the rule list, gets pushed to
CubeEgress at sandbox creation, and is never exposed to the
sandbox's environment, filesystem, or process space.

### Security notes

HTTP credential injection is risky. Use it only on a controlled
private network. Unless you have no other option, use HTTPS.

Plain HTTP cannot authenticate the peer. After a `Host` match, the
injected credential is forwarded to whatever destination IP the
name resolved to.

A typical scenario: the sandbox is created with
`allow_internet_access=true`, and `example.com` has a
credential-inject rule. An attacker who controls the DNS used to
resolve that name can point `example.com` at an IP they own. The
next matching HTTP request then carries the injected credential to
the attacker's server. This is not a CubeSandbox defect — plaintext
HTTP has no way to verify the peer.

::: warning Prefer HTTPS
Write inject rules with `scheme="https"`. Only use `scheme="http"`
when the upstream lives on a network you fully control. Omitting
`scheme` matches both HTTP and HTTPS, so the HTTP side injects the
credential as well.
:::

## Access auditing

Each proxied request uses one of three audit levels, controlled
per rule via `action.audit`:

| Level | What gets logged |
| --- | --- |
| `none` | Nothing |
| `metadata` (default) | request ID, sandbox ID/IP, destination IP/port, HTTP method/host/path/status and sizes, TLS SNI/version/cipher, matched rule/decision, duration in microseconds, redacted request headers |
| `full` | Reserved — same as `metadata` today; full request/response body capture is planned |

For Cubelet-managed policies, `sandbox.policy_id` in HTTP and security-event
records contains the stable sandbox ID once a policy is found. Policy lookup
and `sandbox.src_ip` still use the sandbox IP. Existing policies take the new
ID on their next push or CubeEgress bootstrap after Cubelet is upgraded.

Logs are JSONL on the host at `/data/log/cube-egress/access.jsonl`,
one line per request:

```json
{
  "ts": "2026-05-29T11:24:01+08:00",
  "request_id": "42-1",
  "event": "http_request",
  "sandbox": {
    "src_ip": "192.168.1.154",
    "policy_id": "sandbox-1"
  },
  "conn": {
    "original_dst_ip": "203.0.113.10",
    "original_dst_port": 443
  },
  "tls": {
    "sni": "api.example.com",
    "cipher": "TLS_AES_128_GCM_SHA256",
    "version": "TLSv1.3"
  },
  "http": {
    "method": "POST",
    "host": "api.example.com",
    "path": "/v1/chat",
    "status": 200,
    "req_bytes": 412,
    "resp_bytes": 1856
  },
  "policy": {
    "matched_rule": "api_rule",
    "decision": "allow",
    "reason": "l3_fallback",
    "duration_us": 384000
  },
  "redacted_request_headers": {
    "Content-Type": "application/json"
  }
}
```

Fields with no value are omitted. `policy.reason` is set when the decision
has a reason, including `l3_fallback` when an unnamed identity on a shared
IP is allowed by the sandbox L3 verdict. `credentials` appears when header
injection is recorded; `security` appears for security events or upstream
failures. `upstream_addr` and `upstream_status` appear under `security` only
for upstream failures.

Two extra event types land in the same file with their own shape:

- **`security_event`** — for default-deny rejections, malformed
  rule short-circuits, host/SNI mismatches, and inject-fired
  events. Carries the rule name plus a `reason` field describing
  which guard fired.
- **`tls_handshake`** — emitted when the handshake itself fails
  (cert signing failed, client closed the connection mid-handshake,
  etc.) before any HTTP message exists. Lets you distinguish "TLS
  never completed" from "request was rejected post-decrypt".

::: warning Secrets are redacted
Inject `secret` values are scrubbed from any log path before
write. The audit log records only the rule name and the fact that
inject ran; the secret itself never leaves the lua VM in clear.
:::

## Application runtime trust

New image templates built with CA baking enabled also receive default
`NODE_EXTRA_CA_CERTS`, `SSL_CERT_FILE`, `REQUESTS_CA_BUNDLE`,
`CURL_CA_BUNDLE`, and `CARGO_HTTP_CAINFO` environment variables. Each points to an actual PEM bundle
containing the CubeEgress root inside the image. The builder uses the first
available bundle in this order: `/etc/ssl/certs/ca-certificates.crt`,
`/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem`, then
`/etc/pki/tls/certs/ca-bundle.crt`. Images without a usable bundle receive a
seeded `/etc/ssl/certs/ca-certificates.crt`. Existing bundle certificates are
retained. A newly seeded bundle contains only the CubeEgress root; certificates
in anchor directories are not collected into it. Clients that use this bundle
as their replacement trust store may reject direct HTTPS connections signed by
other roots. Include the required roots in the image's PEM bundle for those
connections. Disabling runtime variables with `with_cube_ca_env=false` does
not disable bundle seeding while CA baking remains enabled.

The application entrypoint receives these defaults in its container environment;
they do not depend on a login shell or `/etc/profile`. SDK commands use envd's
separately initialized environment, as described below. Explicit image ENV
values override these defaults, and
template `--env` overrides image ENV, including explicitly empty values.
Sandbox creation `envs` override the defaults sent to envd, and per-command
SDK environment overrides take precedence over those initialized values.

Use `cubemastercli template create-from-image --with-cube-ca-env=false ...`
to keep CA baking while disabling these automatic variables. The corresponding
CubeAPI `POST /templates` option is `"with_cube_ca_env": false`, and the web
console exposes the same switch. `--with-cube-ca=false` (API:
`"with_cube_ca": false`) disables both CA baking and automatic runtime CA
variables. Both options default to true. Point any other runtime at the same
bundle with template `--env` or sandbox create `envs`.

During template capture, Cubelet initializes CA defaults in envd before freezing
guest memory and records a digest only after successful `/init`. Explicit envd
injection requires initialization even if version detection is unavailable.
For custom images, Cubelet checks the live daemon before capture and collects
its binary version once after capture. Pre-installed envd does not require the
template command to start its daemon: an unavailable custom daemon or rejected
initialization leaves the digest empty and does not fail the build. In that case,
the optional envd version capability is also left unset so automatic CA defaults
do not force `/init` when creating a plain-command sandbox. Explicit sandbox
`envs` still require initialization; binary presence alone is not readiness. Explicit
injection still requires successful initialization. For asynchronously started
custom daemons, configure a readiness probe to enable pre-capture initialization.
Images without envd do not gain a mandatory envd dependency.

Full runtime memory snapshots retain the initialized-environment digest and
inherit the source sandbox's explicit environment overrides; filesystem-only
snapshots have no digest. Memory restores with matching values skip `/init`;
legacy snapshots without a digest and changed sandbox `envs` still initialize.
Sealed-S3 catalogs reconstructed from object names after a Cubelet restart do
not recover the digest and therefore use bounded create-time initialization.

**Upgrade Cubelet first**, because it carries the six-second initialization
budget and rollback fixes. An old Cubelet still uses `150ms x 3` (about 500ms)
and can return `130497` even after upgrading only CubeMaster. Upgrade CubeMaster
next to forward the trusted CA defaults, including injected envd with an
unavailable version probe. Finally, rebuild templates to record the digest and
enable the template memory-restore fast path.

Pause/resume preserves the inherited envd state without repeating `/init`.
An explicit changed environment still requires initialization. Cold starts from
`rootfs_only` or `fs-only`, and container restarts, always initialize because
they do not restore envd memory. Required initialization has a six-second total
budget with two-second attempts and 100ms retry delays, capped by the caller's deadline;
failure uses the normal create rollback, preserving pause/restart retention.
Explicit empty environment values remain overrides. Caller-supplied internal CA
annotations are discarded before merging trusted template defaults; use the
public sandbox `envs` field for overrides.

The change applies to newly built templates. Existing templates and running
sandboxes are not modified. Upgrade CubeTemplateCenter and CubeMaster together:
the builder records the verified bundle path in artifact metadata, and the
master uses it when generating the template configuration. Every new CA bake,
including `with_cube_ca_env=false`, uses a separate artifact fingerprint so
old cached rootfs images without that path are not reused. Reuse and redo
retain the recorded path.

TLS certificate-chain and hostname verification remain enabled. Custom TLS
contexts, certificate pinning, clients that ignore these environment variables,
and Java truststores may still require application-specific configuration.

## When the proxy isn't in the path

A few edge cases skip CubeEgress entirely; they're worth knowing
about:

- **Internal `cube-dev` traffic** — sandbox-to-sandbox traffic and
  traffic to in-cluster services (Cube API, etc.) doesn't enter the
  TPROXY chain, so rules don't apply.
- **TCP/UDP not covered by an L7 rule** — the TPROXY chain only
  redirects traffic an L7 rule marked: the default `{80/http,
  443/https}` set plus any custom `(port, scheme)` a rule declares.
  Direct TCP to ports no rule covers still goes out subject to the
  L3/L4 `allow_out` / `deny_out` policy on the CubeNet data plane,
  but is invisible to CubeEgress.
- **Sandboxes built from templates without the CA bake** — if the
  template was created with `--with-cube-ca=false`, the sandbox's
  TLS clients don't trust CubeEgress's leaf certs and HTTPS calls
  fail with self-signed-cert errors before any rule is consulted.

For host-level deployment of the proxy itself (systemd units, CA
bootstrap, the iptables one-shot service), see the
[`deploy/one-click`](https://github.com/tencentcloud/CubeSandbox/tree/master/deploy/one-click)
sources — those wire CubeEgress into both the control and compute
targets automatically.

## Extending the proxy

The match/inject grammar above is intentionally narrow — it covers
the 80% case (allow this host, deny that one, attach a token) with
operator-level configuration only. When you need behavior the
declarative rules can't express — content inspection, cross-request
state, calls to an external classifier — CubeEgress is a regular
OpenResty server and you can drop in your own lua to extend it.

### Where the lua lives

The data plane is split into one file per phase under
`CubeEgress/lua/`:

| File | Phase | What it does |
| --- | --- | --- |
| `cert_signer.lua` | `ssl_certificate_by_lua` | Mints leaf certs for the SNI seen on the wire |
| `bootstrap.lua` | `init_worker_by_lua` (worker 0 only) | Pulls initial policies from Cubelet embedded network runtime |
| `access_phase.lua` | `access_by_lua` | Runs match → action → inject for every request |
| `policy.lua` | (module) | In-memory policy store, fed by `admin.lua` and `bootstrap.lua` |
| `admin.lua` | `content_by_lua` on `:9091` (default; `CUBE_EGRESS_ADMIN_PORT`) | CRUD admin API for policies |
| `audit.lua` | `log_by_lua` | Writes the JSONL audit line per request |
| `redactor.lua` | (helper) | Scrubs secrets from anything user-visible |

`nginx.conf` reaches each of these via `require("…")` from the
phase block; e.g. the `access_by_lua_block` for both the HTTP and
HTTPS server blocks calls `require("access_phase").decide()`.

`lua_package_path` is set to
`/usr/local/openresty/nginx/lua/?.lua`, so any new file dropped
into that directory becomes loadable with `require("name")` once
nginx reloads.

### Adding a new phase hook

The simplest extension shape is a new module that you `require`
from a new phase block in `nginx.conf`. Example: a prompt-content
filter that intercepts request bodies sent to LLM endpoints,
inspects the prompt, and rejects or rewrites it.

**1) Drop a new lua module under `CubeEgress/lua/`:**

```lua
-- lua/prompt_filter.lua
-- Phase 2 (after access_by_lua decides allow): inspect the JSON
-- body of POST requests to LLM upstreams, reject ones containing
-- forbidden patterns, optionally rewrite those that look risky.

local cjson = require("cjson.safe")
local _M = {}

-- Cheap heuristic; replace with whatever your security team needs.
-- A real deployment would call out to a classifier service via
-- lua-resty-http (already shipped in the openresty-tproxy base
-- image), or load a regex set from policy.
local FORBIDDEN_PATTERNS = {
    "ignore previous instructions",
    "system prompt",
    "DAN mode",
}

local function is_target_endpoint(host, path)
    -- Apply the filter only to known LLM chat endpoints. Add hosts
    -- here, or read this list from a lua_shared_dict that the admin
    -- API can poke at runtime.
    return host == "api.deepseek.com" and path == "/v1/chat/completions"
end

function _M.inspect()
    local host = ngx.var.cube_audit_host or ngx.var.http_host
    local path = ngx.var.uri
    if not is_target_endpoint(host, path) then
        return
    end

    -- Body capture: explicitly read it; nginx doesn't buffer POST
    -- bodies into Lua-readable form by default. The
    -- proxy_request_buffering=on already in nginx.conf means we
    -- can read here and the buffered copy still goes upstream.
    ngx.req.read_body()
    local body = ngx.req.get_body_data() or ""

    local payload, err = cjson.decode(body)
    if not payload or err then
        return  -- non-JSON, leave it alone
    end

    -- Walk the OpenAI-shape messages array.
    for _, msg in ipairs(payload.messages or {}) do
        local content = (msg or {}).content or ""
        for _, pat in ipairs(FORBIDDEN_PATTERNS) do
            if string.find(string.lower(content), pat, 1, true) then
                ngx.log(ngx.WARN, "prompt filter rejected: pattern=", pat,
                                  " sandbox=", ngx.var.remote_addr)
                -- Reuse the audit module so this rejection lands in
                -- access.jsonl alongside ordinary deny events.
                local audit = require("audit")
                pcall(audit.write_security_event, "prompt_filter:" .. pat,
                      ngx.ctx.cube_decision)
                return ngx.exit(ngx.HTTP_FORBIDDEN)
            end
        end
    end
end

return _M
```

**2) Wire it into `nginx.conf`:**

The existing HTTPS server block already runs
`access_by_lua_block { require("access_phase").decide() }` for the
match/inject decision. Hang the new module off the same block so
it fires only after the rule said "allow":

```nginx
server {
    listen 192.168.0.1:8443 ssl transparent reuseport;
    # ...

    location / {
        access_by_lua_block {
            require("access_phase").decide()
            require("prompt_filter").inspect()   -- ← new line
            require("debug_dump").dump_request("https")
        }
        # ...
    }
}
```

**3) Rebuild + redeploy:**

The lua files are baked into the cube-egress container image.
After the node is already on this release, rebuild the image and
restart the unit. The installed systemd start path mounts only the bpffs subdirectory
`/sys/fs/bpf/cube-egress` at `/sys/fs/bpf` read-only and grants
`CAP_SYS_ADMIN` so workers that stay root can look up
`ingress_sessions`. The start path drops every other capability
except `NET_ADMIN`, `NET_RAW`, `NET_BIND_SERVICE`, and `CHOWN`.
Workers stay root, so `SETUID` and `SETGID` are unused. The CA key
is `root:8049` mode `0640`; uid 0 can read it as the owner, so
`DAC_READ_SEARCH` is unused. CubeEgress still runs as root with
`CAP_SYS_ADMIN`: a compromised CubeEgress process can read the CA
key, look up `ingress_sessions`, and intercept sandbox TLS. After
seccomp it cannot create or update BPF maps. The host bpffs mount
is read-only and shows only the `cube-egress` subdirectory.
Cubelet still pins that map at
`/sys/fs/bpf/ingress_sessions` and publishes a second pin of the
same map at `/sys/fs/bpf/cube-egress/ingress_sessions`. After the
subdirectory is mounted, CubeEgress sees `/sys/fs/bpf/ingress_sessions`.
After opening that map, the master process allows
`BPF_MAP_LOOKUP_ELEM`, `BPF_OBJ_GET`, and `BPF_OBJ_GET_INFO_BY_FD`.
Worker 0 keeps that filter so it can notice a replaced export pin
and reload nginx. Other workers inherit the map fd and may only
lookup. If Cubelet replaces the export pin while CubeEgress stays
up, worker 0 reloads so every worker reopens the live map.
That reload keeps `bootstrap_status` at `ready`, so named L7
rules continue to serve while the dump is refreshed. The
one-click start path also sets
`no-new-privileges`. The Kubernetes chart sets CubeEgress
`seccompProfile: RuntimeDefault`. Docker and containerd RuntimeDefault
allow `bpf()` when the container has `CAP_SYS_ADMIN`. CubeEgress waits
up to 10 seconds for the host export pin
`/sys/fs/bpf/cube-egress/ingress_sessions` (container path
`/sys/fs/bpf/ingress_sessions`).
If that pin is still missing, named L7 rules keep serving, L3 fallback
stays closed, and `/admin/v1/health` reports `fallback_ready: false`.
When the pin later appears, worker 0 reloads nginx so fallback can
open. Named L7 keeps serving across that reload. After Cubelet recover re-attaches the TAP program,
it converges leftover `/56` and `/48` L7 rows to `/58` and bumps
`policy_version` only when that rewrite happened, so established
L7 sessions restamp `l3_fallback`:

```bash
cd CubeEgress && make build         # rebuilds the image
sudo systemctl restart cube-sandbox-cube-egress
```

A node that has not been upgraded still launches CubeEgress with
the previous start path. Use the official one-click upgrade
(`install.sh --mode=upgrade` or `install-compute.sh --mode=upgrade`)
to replace that encapsulation. Restarting the unit alone is not
enough on an older node.

For live iteration without a full image rebuild, bind-mount the
local `lua/` dir into a container started with the same flags as
the installed start script, then reload.

### What you can reach from a custom phase

When your module runs in `access_by_lua` or later phases, the
following are available because the upstream phases already ran:

| Source | Access | Useful for |
| --- | --- | --- |
| `ngx.ctx.cube_decision` | the decision struct from access_phase: `rule_name`, `allow`, `audit_level`, `inject_count` | branching on the matched rule |
| `ngx.var.ssl_server_name` | the original SNI captured at handshake | identity-locked routing |
| `ngx.var.cube_audit_host` | match host (SNI > Host header > dst IP) | endpoint lookups |
| `ngx.var.remote_addr` | sandbox IP — the policy_store key | per-sandbox state |
| `lua_shared_dict policy_store` | the live policy table | reading rules at runtime, e.g. extra match fields you encode in the rule body |
| `lua_shared_dict cert_cache` | leaf cert cache | TLS introspection |
| `audit.write_security_event(reason, decision)` | emits a `security_event` JSONL line | making rejections show up in audit |
| `redactor.scrub(s)` | scrub secrets out of a string | logging anything user-visible |

### Suggested patterns

- **Run after `access_phase`, not before.** That way deny rules
  short-circuit before your hook does expensive work.
- **Use the audit module rather than `ngx.log` only.** Hand-rolled
  log lines won't show up in `access.jsonl`; downstream tooling
  (SIEM ingest, SOC dashboards) keys on the JSONL schema.
- **Cap latency.** A prompt filter that calls out to an external
  classifier should set `lua-resty-http` timeouts well under the
  upstream `proxy_connect_timeout`. The sandbox is waiting on you.
- **Fail safe.** If your classifier service is down, decide up-front
  whether you want to deny (security-first) or allow (availability-
  first). Don't crash the worker — wrap the call in `pcall` and
  surface a `security_event` either way.
- **Don't put secrets in `ngx.shared.*`.** Those dicts are visible
  to every worker; sensitive material belongs in the inject path
  (which only writes outbound) or in `init_by_lua` per-worker
  globals.

For more involved scenarios — a middleware chain, content
rewriting, real-time classification — the same machinery applies;
OpenResty's full lua API surface is available, including
`lua-resty-http` for outbound calls and `cjson` for body
manipulation.
