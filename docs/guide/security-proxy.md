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

Use `allow_out` for domain passthrough and `rules` for these controls:

- **Domain filtering** — allow/deny outbound requests by SNI, host,
  HTTP method, scheme, or exact path.
- **Credential injection** — append static headers (typically
  `Authorization: Bearer …`) so the workload never sees the raw
  secret.
- **Access auditing** — record HTTP and inspected HTTPS decisions and
  MITM certificate signing failures in a per-host JSONL audit log.

Upstream `proxy_read_timeout` / `proxy_send_timeout` are 2h (same
order as CubeProxy). `proxy_connect_timeout` stays 10s.

For inspected `ws://` and `wss://` connections the proxy applies L7 rules
to the opening HTTP handshake, then relays WebSocket frames after upgrade.
With HTTPS passthrough, even the opening WSS handshake's HTTP headers stay encrypted.
The two-hour timeouts limit gaps between I/O operations, not total lifetime.

Filtering other upgrade headers relies on upstreams honoring HTTP upgrade
negotiation. If a client sends an `Upgrade` header and an upstream returns
`101 Switching Protocols` without negotiating it, nginx can still switch to
a tunnel. L7 rules do not inspect traffic after that switch.

## How it intercepts

After global policy, CubeVS probes `allow_out_v3` for a dedicated
`(0.0.0.0, port, TCP)/56` steering sentinel **before** looking up the actual
destination. An IP-specific L7 rule creates only a targeted `/56` row.
The mark selects a TPROXY listener on the gateway derived from
`CUBE_SANDBOX_NETWORK_CIDR`:

- **HTTP `0xCE010000` → `:8080`**: inspect the Host header and apply the selected policy.
- **HTTPS `0xCE020000` → `:8443`**: the stream listener prereads ClientHello
  SNI without terminating TLS. When a domain grant or sandbox IP policy allows access,
  the proxy relays encrypted bytes unchanged, preserving the upstream certificate
  and mTLS. When `rules` govern, the stream goes to `127.0.0.1:18443` for MITM. Only
  this internal hop uses PROXY protocol (OpenResty patch `0003`) to preserve
  the sandbox address and original destination. Never expose this listener.
  The client must trust the CubeEgress CA. The proxy checks `Host == SNI`
  before applying HTTP rules or injecting headers.
  The proxy never sends a PROXY header to the upstream.

For HTTP, HTTPS MITM and HTTPS passthrough, including independent IP grants,
CubeEgress connects to the original destination IPv4 address and port. The sandbox
can choose the address using DNS, `/etc/hosts` or a literal IP.

CubeEgress does not resolve names or check whether a name resolves to the
destination IP. HTTP `Host` and passthrough SNI are client claims, not
proof that the destination serves that domain. For HTTPS MITM, CubeEgress
still verifies the upstream certificate against the original SNI.

**Custom TCP protocols must use a port that is not steered for the destination address.**
An IP grant does not bypass the listener. HTTP waits for an HTTP request.
HTTPS prereads client data before connecting upstream. If the server speaks
first or the client sends too little data, the connection may time out.
There is no fallback to raw TCP on timeout. Some non-TLS data may complete
the preread, but the listener does not support general-purpose TCP passthrough.

## Domain filtering

CubeEgress keeps ordered `rules`, `allow_out_domains`, `allow_out_ips` and `deny_out_ips`
separate. For the applicable scheme and port, compare Host or SNI against
both domain sets: exact name, then longest matching wildcard suffix, then
`*` or a hostless rule. **Ties go to `rules`.** This selects the set, not
the rule order. When `rules` wins, the first complete match decides.
An explicit denial or no complete match is final, even if IP policy would allow access.

An HTTP rule pinned to the original destination IP also ranks as an exact match.
With a valid HTTP Host or HTTPS domain SNI, if neither `rules` nor a domain
grant applies, the proxy checks the original IPv4 address and TCP port.
It allows matches in `allow_out_ips` (including operator grants), then denies
matches in `deny_out_ips`, otherwise allowing access by default. Legacy policies
without `deny_out_ips` require an explicit IP grant for this fallback.

Without valid SNI, HTTPS passthrough requires an independent IP grant
and no rule covering this HTTPS port. Default allow never suffices. See
[overlapping grants and rules](./network-policy.md#overlapping-domain-grants-and-rules).

CubeEgress reconciles versioned policy across HTTP and stream. Before
acknowledging a change, stream workers recheck affected passthrough
connections, even idle ones, and close those no longer eligible for
passthrough. This does not recheck frames in upgraded WebSocket tunnels.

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

with Sandbox.create(allow_internet_access=False, network={"rules": rules}) as sb:
    sb.commands.run("curl -s https://www.example.com")  # → upstream
    sb.commands.run("curl -s https://example.com")      # denied
```

Match fields (all optional, AND'd together):

| Field | Type | Notes |
| --- | --- | --- |
| `scheme` | `"http"` / `"https"` | Case-insensitive. See [Custom L7 ports](#custom-l7-ports). |
| `port` | int | Destination TCP port to intercept, `1`–`65535`. Must be paired with `scheme`. |
| `sni` | string | TLS ClientHello SNI; supports leading `*.` for "any subdomain" — `*.example.com` matches `www.example.com` and `foo.bar.example.com`, but not the apex |
| `host` | string | Match against the HTTP `Host:` header (port stripped); same wildcard semantics as `sni` |
| `method` | list of methods | OR within the list (`["GET", "POST"]`) |
| `path` | string | Match against `ngx.var.uri`; exact match by default, or a single trailing `*` for prefix match (e.g. `/v1/*`) |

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
| set | `"http"` / `"https"` | only that `(port, scheme)` — e.g. an HTTPS API on `tcp/8443` |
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

with Sandbox.create(allow_internet_access=False, network={"rules": rules}) as sb:
    sb.commands.run("curl -s https://api.internal.example:8443/health")
    sb.commands.run("curl -s http://metrics.internal.example:18080/")
    sb.commands.run("curl -s https://public.example/")  # → proxied
```

SDKs catch some format errors locally. The server enforces the following
constraints, including on the final policy after template merging:

- Rule names must be unique and cannot be empty or whitespace-only. `method`
  entries cannot be empty strings. `audit` must be `metadata`, `full` or `none`.
  Each injection requires a non-empty `header` and `secret`.
- HTTPS compares Host and SNI ignoring case and a single trailing DNS dot.
  The proxy forwards the original Host header unchanged.
- `port` must be in `[1, 65535]`; `scheme` must be `http` or `https` (case-insensitive).
- `host` and `sni` accept DNS names, leading `*.` wildcard domains and `*`.
  Only `host` with explicit `scheme=http` also accepts a single nonzero IPv4
  address (optionally `/32`), never a subnet CIDR.
- `sni` cannot be an IP address or be combined with `scheme=http`. Omitting
  both scheme and port still steers 80 and 443, but a rule with `sni` can
  match only HTTPS.
- **Per-sandbox single scheme per port**: across all `allow_out`
  domain targets and `network.rules` on the same sandbox, every entry
  sharing a port must agree on `scheme` (`http` or `https`);
  conflicting policies are rejected with `400 Bad Request`.
- Steering rows and IP grants share the `8192`-row `allow_out_v3` budget. There is no separate port limit.
- **Deny-all for `allow_out` domains only**: a domain grant, including a
  custom port, requires `allow_internet_access=False` or `0.0.0.0/0` in
  `deny_out`, even alongside `network.rules`. Rules alone or combined with IP
  grants neither require nor automatically add deny-all, even with a domain in
  `host` or `sni`. See [scope of default allow](./network-policy.md#default-allow-scope).

An omitted `port` means different things for allow and deny rules.
An **allow** rule without `port` matches only the default port(s)
for its scheme. A **deny** rule without `port` can match other ports
already steered for that host by a rule or domain grant, subject to any
explicit `scheme`. It does not steer those additional ports itself.
For example, with
`deny host="*.example.com"` and `allow host="api.example.com",
port=8443, scheme="https"`, the deny still matches
`api.example.com:8443`, so the outcome is decided by rule order
(first match wins). List the more specific allow rule first to grant
the exception.

::: tip Single-level vs multi-level subdomain
`*.example.com` matches **all** subdomains regardless of label
depth. To allow only `www.example.com` and `api.example.com`, list
those names explicitly instead of using `*.example.com`.
:::

An HTTP-phase denial returns 403. A stream denial closes the connection
before an HTTP response is possible.

## Credential injection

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

Plain HTTP cannot authenticate the peer. The sandbox chooses the destination
IP independently of `Host`. Even if `Host` exactly matches a trusted domain,
CubeEgress sends the injected credential to the original destination IP
without checking that the domain resolves to it. HTTPS passthrough does
not inject headers.

::: warning Prefer HTTPS
Specify `scheme="https"` and an exact trusted hostname so the proxy verifies
the upstream certificate. Omitting `scheme` can also inject credentials
into plain HTTP requests. Only consider HTTP injection if independent network
controls restrict reachable destinations to trusted services.
:::

## Access auditing

Request auditing covers plain HTTP and HTTPS inspected via MITM. HTTPS
passthrough and stream-level denials do not produce `http_request` records.
For stream denials, check the nginx error log. Rules accept three `action.audit` values:

| Level | What gets logged |
| --- | --- |
| `none` | Accepted, but currently does not suppress request metadata |
| `metadata` (default) | request ID, sandbox ID/IP, destination IP/port, HTTP method/host/path/status and sizes, TLS SNI/version/cipher, matched rule/decision, duration in microseconds, redacted request headers |
| `full` | Reserved — same as `metadata` today; full request/response body capture is planned |

For Cubelet-managed policies, `sandbox.policy_id` in HTTP and security-event
records contains the stable sandbox ID once a policy is found. Policy lookup
and `sandbox.src_ip` still use the sandbox IP. Existing policies take the new
ID on their next push or CubeEgress bootstrap after Cubelet is upgraded.

Logs are JSONL on the host at `/data/log/cube-egress/access.jsonl`,
one line per event:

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
    "duration_us": 384000
  },
  "redacted_request_headers": {
    "Content-Type": "application/json"
  }
}
```

Fields with no value are omitted. `credentials` appears when header injection
is recorded; `security` appears for security events or upstream failures.
`upstream_addr` and `upstream_status` appear under `security` only for
upstream failures.

Two extra event types land in the same file with their own shape:

- **`security_event`** — records a `reason` for events such as Host/SNI
  mismatches, failed header injection or upstream connection failures.
- **`tls_handshake`** — emitted when MITM certificate signing fails.
  Other handshake failures, including client disconnects, are not covered.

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
- **Unsteered traffic** — UDP, ICMP and TCP with no steering match
  are subject to direct CubeVS policy. A domain grant alone does not
  open UDP/443 for QUIC.

Passthrough still goes through CubeEgress, but does not require the
CubeEgress CA. Omitting the CA bake does not bypass MITM; clients that
do not trust the proxy CA will fail the inspected TLS handshake.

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

The data plane is split into modular files under `CubeEgress/lua/`:

| File | Phase | What it does |
| --- | --- | --- |
| `cert_signer.lua` | `ssl_certificate_by_lua` | Mints leaf certs for the SNI seen on the wire |
| `init_worker_phase.lua` / `bootstrap.lua` | `init_worker_by_lua` (worker 0) | Pulls initial sandbox policies from Cubelet embedded network runtime |
| `access_phase.lua` | `access_by_lua` (`:8080` / `:18443`) | HTTP policy, `Host == SNI` for MITM, injection and original-destination forwarding |
| `stream_phase.lua` | `preread_by_lua` / `log_by_lua` (`:8443`) | HTTPS dispatch by SNI, passthrough tracking and local policy sync |
| `ipv4.lua` | (module) | Parses IPv4 addresses and CIDRs for policy validation and routing |
| `policy.lua` / `port_scheme.lua` | (modules) | In-memory policy store (subsystem-isolated `http`/`stream` shared dicts) and `(port, scheme)` matcher |
| `admin.lua` | `content_by_lua` on `:9091` (`CUBE_EGRESS_ADMIN_PORT`) | Sandbox policy CRUD API |
| `audit.lua` | `log_by_lua` / `ssl_certificate_by_lua` | Writes the JSONL audit line per request and TLS handshake event |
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
                                  " sandbox=", ngx.var.cube_client)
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
    listen 127.0.0.1:18443 ssl proxy_protocol;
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

The lua files are baked into the cube-egress container image:

```bash
cd CubeEgress && make build         # rebuilds the image
sudo systemctl restart cube-sandbox-cube-egress
```

Or, for live iteration without a full image rebuild, bind-mount
the local `lua/` dir into the running container and reload:

```bash
sudo docker run -d --name cube-egress \
  --network=host \
  -v $PWD/CubeEgress/lua:/usr/local/openresty/nginx/lua:ro \
  -v $PWD/CubeEgress/nginx.conf:/usr/local/openresty/nginx/conf/nginx.conf:ro \
  ...other flags...
sudo docker exec cube-egress nginx -s reload
```

### What you can reach from a custom phase

When your module runs in `access_by_lua` or later phases, the
following are available because the upstream phases already ran:

| Source | Access | Useful for |
| --- | --- | --- |
| `ngx.ctx.cube_decision` | the decision struct from access_phase: `rule_name`, `allow`, `audit_level`, `inject_count` | branching on the matched rule |
| `ngx.var.ssl_server_name` | the original SNI captured at handshake | identity-locked routing |
| `ngx.var.cube_audit_host` | match host (SNI > Host header > dst IP) | endpoint lookups |
| `ngx.var.cube_client` | Sandbox IP from the transparent socket or internal PROXY header | Per-sandbox state |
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
