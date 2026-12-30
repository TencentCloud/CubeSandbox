# Network Hardening

Cube Sandbox's control-plane and management services are optimized for fast
local evaluation, and several of them bind to `0.0.0.0` by default. On a machine
reachable from untrusted networks this exposes an attack surface: most
management endpoints have no authentication or TLS. This guide first explains
sandbox egress matching order, the node-wide denylist and allowlist, and the
DNS learning server check, then the default listening surface and how to lock
it down with **bind-address configuration** and **firewall rules**.

::: warning
The one-click / self-build deployments are designed for development and
evaluation. Before placing a deployment on a public-facing machine, review this
entire page and apply at least one of the hardening strategies below.
:::

## Sandbox egress matching order

Each outbound packet from a sandbox is evaluated in a fixed order. The first match decides the result. Configure the node-wide denylist, allowlist, and DNS learning check with this order in mind.

![Sandbox egress matching order](../assets/network-hardening-egress-match.png)

- The node-wide denylist takes precedence over sandbox `allow_out`. After a denylist match, the node allowlist, template and sandbox policy, and sandbox DNS cannot permit the destination.
- Sandbox `allow_out` takes precedence over sandbox `deny_out`. A destination listed in both is allowed.
- While the node-wide denylist is off, that step is skipped and evaluation continues with sandbox rules.

See [Network Policy](./network-policy.md) for the full `allow_out` and `deny_out` fields.

## Node-wide egress denylist and allowlist

The denylist and allowlist are configured on each compute node and are not copied between nodes. One-click (including hybrid) and Helm do not take a separate denylist switch. Edit the node configuration file. Matching order is described in the previous section.

### Denylist

The denylist is `common.global_egress_policy` in each compute node's `Cubelet/dynamicconf/conf.yaml`. When it is on, every sandbox on that node is checked against the list before its own policy. A match is denied, and existing connections to that destination are closed. A sandbox allow rule or L7 rule cannot reach an address on the denylist.

`deny_enabled` defaults to `false`. While it is off, the list has no effect. `deny_out` accepts IPv4 CIDRs only, up to 512 entries, and does not accept domains or ports. Omitting `deny_out`, or setting it to `null` or `[]`, denies nothing. Host addresses are not added automatically.

The packaged configuration ships 14 special-use IPv4 CIDRs with the denylist off:

```yaml
common:
  global_egress_policy:
    deny_enabled: false
    deny_out:
      - "0.0.0.0/8"
      - "10.0.0.0/8"
      - "100.64.0.0/10"
      - "127.0.0.0/8"
      - "169.254.0.0/16"
      - "172.16.0.0/12"
      - "192.0.0.0/24"
      - "192.0.2.0/24"
      - "192.168.0.0/16"
      - "198.18.0.0/15"
      - "198.51.100.0/24"
      - "203.0.113.0/24"
      - "224.0.0.0/4"
      - "240.0.0.0/4"
```

The packaged list includes `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, and `169.254.0.0/16`. Narrow or remove an entry before enabling the denylist if a DNS server, allowlist target, or required service is inside it. Add the host and control-plane networks yourself when they are not already covered. `0.0.0.0/0` denies all IPv4 egress; use it only when that is the intended result.

Saving the file applies the change. No service restart is required. An invalid edit keeps the previous valid configuration in effect.

::: warning
Before enabling, make sure `deny_out` does not cover required DNS servers or `operator_allow_out` targets. Set `deny_enabled: true` on one canary node first, then roll it out after verification.
:::

#### How to use it

On one-click and hybrid nodes, edit `/usr/local/services/cubetoolbox/Cubelet/dynamicconf/conf.yaml`. On Helm, edit the same file on each node.

1. Back up the current file:

```bash
sudo cp /usr/local/services/cubetoolbox/Cubelet/dynamicconf/conf.yaml /tmp/cubelet-conf.yaml.bak
```

2. Edit `deny_out` for this node: cover the host, cloud metadata address `169.254.169.254`, and the control plane. Exclude DNS servers and required allowlist targets.
3. Leave `deny_enabled: false` until the list is correct.
4. On the canary node, set `deny_enabled: true` and save.
5. Create a sandbox on that node: access to metadata, the host, and the control plane should fail; platform DNS, the public internet, and allowlist targets should still work.
6. Repeat on the remaining compute nodes after the canary passes.
7. To roll back, set `deny_enabled: false` or restore the backup. No restart is required.

If a new node must enforce the denylist from its first sandbox, finish this configuration and run the access check before the node accepts workloads.

### Allowlist (`operator_allow_out`)

The allowlist is the node-local `common.operator_allow_out`. Every sandbox on that node can reach the listed targets without repeating them in each sandbox policy. Use it for shared services such as an internal artifact store or a specific service port.

Targets on the allowlist remain reachable even when the sandbox is not allowed to access the public internet. For strict isolation, confirm that this node's allowlist is empty.

The packaged value is `operator_allow_out: []`. An empty list adds no extra grants. Up to 512 entries are accepted:

| Entry | Meaning |
| --- | --- |
| `10.200.0.0/24` | IPv4 CIDR, all ports and protocols |
| `10.0.0.80:443:tcp` | One address, TCP port |
| `10.0.0.123:123:udp` | One address, UDP port |
| `10.0.0.80:icmp` | One address, ICMP |

Prefer an address and port over opening every port on a private network.

If a sandbox already has an L7 rule for the same address and port, that traffic still goes through the egress proxy, including credential injection and audit. The allowlist cannot override an enabled denylist.

Where to configure it:

- One-click / hybrid: edit `common.operator_allow_out` in each compute node's `Cubelet/dynamicconf/conf.yaml`.
- Helm: set `cubeNode.operatorAllowOut` in `runtime-values.yaml`. Include it on every upgrade. `[]` clears the list.

Restart Cubelet on that node after the change. New sandboxes use the new list. Sandboxes already running keep their previous grants until their network policy is updated or they are recreated.

#### How to use it

1. Back up the node's `conf.yaml`.
2. List the shared services by address and port, for example:

```yaml
common:
  operator_allow_out:
    - 10.0.0.80:443:tcp
    - 10.0.0.53:53:udp
    - 10.0.0.53:53:tcp
```

3. Restart Cubelet on that node.
4. Create a sandbox and confirm the allowlist targets are reachable.
5. If the denylist is already on, confirm those targets are not covered by `deny_out`.
6. To apply a new grant to a running sandbox, update its network policy or recreate it.
7. To roll back, restore the list and restart Cubelet. Running sandboxes still need a policy update or recreate before the previous grant is removed.

### Using the denylist and allowlist together

Recommended order:

1. Configure the allowlist first. Grant only shared services the sandboxes on this node must reach, preferably by address and port.
2. Then edit `deny_out` to cover the host, cloud metadata, and the control plane, while excluding DNS servers and allowlist targets.
3. Set `deny_enabled: true` on a canary node.
4. Check the result: allowlist targets are reachable; denylist targets are denied; private addresses that are not on the allowlist are unreachable from a sandbox that cannot access the public internet.
5. Roll the change out to the remaining nodes after the canary passes.

```yaml
common:
  operator_allow_out:
    - 10.200.0.0/24
    - 10.0.0.123:123:udp
    - 10.0.0.80:443:tcp
    - 10.0.0.80:icmp
  global_egress_policy:
    deny_enabled: true
    deny_out:
      - 169.254.0.0/16
      - 172.16.0.0/12
      - 192.168.0.0/16
```

If `10.200.0.0/24` or a DNS server is inside `172.16.0.0/12` or `192.168.0.0/16`, remove or narrow that denylist entry first. Otherwise those targets are denied once the denylist is on.

### Upgrade notes

- An upgrade keeps the existing denylist and allowlist.
- A fresh install restores the packaged defaults: denylist off, allowlist empty.
- After an upgrade from 0.9.0, the denylist stays off.
- See [Platform global egress policy](./network-policy.md#platform-global-egress-policy) and [Upgrading from v0.9.0](./network-policy.md#upgrade-from-v0-9-0) for the full configuration notes.

## DNS learning server check

When a sandbox has a domain allow rule or an L7 domain rule, DNS answers can temporarily allow the sandbox to reach the resolved IP addresses.

With `common.dns_learn_server_ip_check_enabled` on, only queries sent to an authorized DNS server can add those resolved addresses. A sandbox cannot switch to another DNS server and turn an unauthorized destination into an allowed one.

### Defaults

| Situation | `dns_learn_server_ip_check_enabled` |
| --- | --- |
| Fresh install | `true` |
| Upgrade from 0.9.0 when the old file has no such option | Stays off, same behavior as before the upgrade |
| Option missing from the file | Treated as off |

Saving the file applies the change. No service restart is required. Running and new sandboxes follow the new setting on the next name lookup.

### Which DNS servers can be used for learning

- A sandbox with domain rules can use the DNS servers that sandbox actually uses. Those come from the platform default DNS, or from DNS set on the template or create request. Port 53 on those servers is allowed automatically.
- Writing `<ip>:53:udp` in the sandbox allow list or the node allowlist also authorizes learning from that address.
- Allowing every port on a DNS address, such as `1.1.1.1/32`, lets the sandbox query it, but the answers are not used to allow later connections.
- A sandbox with no domain rules does not get DNS ports opened automatically.
- A DNS server covered by an enabled denylist cannot be reached, even on port 53. Exclude required DNS servers before enabling the denylist.

When a query does not pass the check, the sandbox may still receive a DNS answer, but the resolved IP is not added to the allow list. On a sandbox that cannot access the public internet, the later connection to that IP fails.

### How to use it

1. Confirm each node's default DNS, or the Helm sandbox DNS setting, is the server sandboxes should use.
2. If a workload uses custom DNS, confirm the template or create request lists the server that should be authorized.
3. To learn from an extra DNS server, write `<ip>:53:udp`. Do not only allow every port on that address.
4. After an upgrade from 0.9.0, leave the check off until the workload is verified. Then turn it on and save it on a canary node:

```yaml
common:
  dns_learn_server_ip_check_enabled: true
```

5. Check the result: a domain-rule sandbox that uses the platform or template DNS can still resolve and connect. A sandbox that cannot access the public internet should fail to connect to an address learned from an unauthorized DNS server.
6. Repeat on the remaining compute nodes after the canary passes.
7. To roll back, set the option back to `false` and save. Addresses already allowed stay until they expire. Turning the check on does not immediately remove addresses that were already allowed.

When changing platform DNS, first make sure the denylist does not cover the old or new DNS servers, then update the default DNS and rebuild templates that still use the old DNS. See [Changing platform DNS](./network-policy.md#changing-platform-dns).

## Default listening surface

| Process | Default Bind | Port | Config Method | Notes |
|---------|-------------|------|---------------|-------|
| CubeMaster | `0.0.0.0` | 8089 | `CUBEMASTER_HTTP_BIND` in `.env` | Cluster management HTTP API, **no auth** |
| CubeAPI | `0.0.0.0` | 3000 | `CUBE_API_BIND` in `.env` | Sandbox lifecycle API |
| Cubelet gRPC | `0.0.0.0` | 9999 | `tcp_address` in `Cubelet/config/config.toml` | Node management RPC, **no TLS** |
| Cubelet HTTP | `0.0.0.0` | 9998 | `[http] address` in `Cubelet/config/config.toml` | Debug / metrics |
| cube-proxy | `0.0.0.0` | 80 / 443 / 9090 | `CUBE_PROXY_HTTP_PORT` / `CUBE_PROXY_HTTPS_PORT` / `CUBE_PROXY_GRPC_PORT` | Intentionally public-facing |
| cube-egress admin | `127.0.0.1` | 9091 | `CUBE_EGRESS_ADMIN_PORT` in `.env` (keep Cubelet `cube_egress_admin_url` in sync) | Loopback-only policy API |
| WebUI | `0.0.0.0` | 12088 | `WEB_UI_HOST_PORT` in `.env` (port only) | Dashboard |
| MySQL | `127.0.0.1` | 3306 | Hardcoded in compose template | Already loopback-only |
| Redis | `127.0.0.1` | 6379 | Hardcoded in compose template | Already loopback-only |
| MinIO API | node IP | 9000 | `CUBE_SANDBOX_MINIO_API_BIND` (defaults to `CUBE_SANDBOX_NODE_IP`) | Compute-node Cubelets need s3fs **and** warehouse blob downloads; not loopback-only |
| MinIO console | `127.0.0.1` | 9001 | Hardcoded in compose template | Already loopback-only |

MySQL, Redis, and the MinIO console are already bound to loopback by the bundled
compose template. The MinIO S3 API is published on the node IP so compute nodes
can reach it — restrict that port with a firewall to the private network. The
remaining services listed with a `0.0.0.0` default are the ones you need to
consider.

## Per-service bind address configuration

### CubeMaster

Set in `.env` before running `install.sh`:

```bash
# Bind to the private NIC (multi-node safe):
CUBEMASTER_HTTP_BIND=10.0.0.11

# Or loopback-only (single all-in-one node, no compute nodes):
CUBEMASTER_HTTP_BIND=127.0.0.1
```

::: warning
Do **not** set `CUBEMASTER_HTTP_BIND=127.0.0.1` if you have compute nodes or a
host-network cube-proxy — they reach CubeMaster via the node's external/private
IP, and loopback binding will break them.
:::

### CubeAPI

Set in `.env`. The value is `<address>:<port>`:

```bash
# Bind to the private NIC:
CUBE_API_BIND=10.0.0.11:3000
```

When changing `CUBE_API_BIND`, also update `CUBE_API_HEALTH_ADDR` to match:

```bash
CUBE_API_HEALTH_ADDR=10.0.0.11:3000
```

::: warning
The WebUI container reaches CubeAPI via `host.docker.internal`. Binding CubeAPI
to `127.0.0.1` will break the WebUI in bridge-mode Docker. Use a private-IP bind
or a firewall rule instead.
:::

`CUBE_API_ALLOW_GET_HOST_PORT` (default `false`) controls whether
`GET /sandboxes/{id}/exposed-ports/{port}` (SDK `get_exposed_port_endpoint`)
returns a sandbox's `nodeIP:hostPort`. While it is off the lookup answers 403.
Keep it off unless you use host-port
[sandbox-to-sandbox access](./sandbox-to-sandbox.md). Helm sets it with
`controlPlane.api.allowGetHostPort`. One-click sets
`CUBE_API_ALLOW_GET_HOST_PORT`.

::: warning
This switch only hides the address and is not a security boundary. CubeVS
accepts host-port traffic from any source that can reach the node IP, and host
ports are allocated in order from 20000, so they can be enumerated. Such traffic
skips CubeProxy's routing and traffic-token checks. Restrict who can reach node
IPs with the firewall rules below or `deny_out`.
:::

### Cubelet (gRPC + HTTP)

Cubelet reads its listen addresses from `config/config.toml`. After
installation the file lives at `<PKG_ROOT>/Cubelet/config/config.toml`. Edit:

```toml
[http]
  # Default ":9998" means 0.0.0.0:9998
  address = "10.0.0.11:9998"

[grpc]
  # Default ":9999" means 0.0.0.0:9999
  tcp_address = "10.0.0.11:9999"
```

::: warning
In multi-node deployments the control node connects to each compute node's
Cubelet on `tcp_address`. If you bind to a private IP, ensure the control node
can route to it. Binding to `127.0.0.1` **will break** multi-node communication.
:::

### WebUI

The WebUI docker-compose template publishes the port as `<WEB_UI_HOST_PORT>:80`
and the variable currently accepts a port number only. To restrict access, use a
firewall rule:

```bash
sudo iptables -A INPUT -p tcp --dport 12088 -s 10.0.0.0/24 -j ACCEPT
sudo iptables -A INPUT -p tcp --dport 12088 -j DROP
```

### cube-proxy (HTTP/HTTPS)

cube-proxy uses host networking and is typically the public entry point for
sandbox traffic. Keep it on `0.0.0.0` unless you front it with a dedicated
reverse proxy:

```bash
CUBE_PROXY_HTTP_PORT=80
CUBE_PROXY_HTTPS_PORT=443
```

If you need to restrict source IPs, use firewall rules.

### MySQL / Redis

The bundled containers already bind to `127.0.0.1` via the compose template — no
extra configuration needed. If you use external MySQL/Redis
(`CUBE_EXTERNAL_MYSQL_HOST`), enforce access control at the network level.

### MinIO

The MinIO console binds to `127.0.0.1:9001`. The S3 API is published on
`CUBE_SANDBOX_MINIO_API_BIND` (the detected node IP by default, port 9000)
because compute-node Cubelets mount volumes via s3fs **and** download warehouse
blobs via presigned GET. Binding the API to loopback (`127.0.0.1`) makes S3
volumes **and** component downloads fail, so sandbox create fails. Restrict TCP
9000 to the private network with a firewall. Set `CUBE_SANDBOX_MINIO_ENABLED=0`
when you are not running local MinIO.

## Hardening strategies

Choose one or both of the following, depending on your environment.

### Option A: Bind to the private network interface

If the machine has both a public and a private NIC, bind management services to
the **private (internal) IP** so only the internal network can reach them while
the public interface stays unexposed:

```bash
# .env
CUBEMASTER_HTTP_BIND=10.0.0.11
CUBE_API_BIND=10.0.0.11:3000
CUBE_API_HEALTH_ADDR=10.0.0.11:3000
```

```toml
# Cubelet/config/config.toml
[http]
  address = "10.0.0.11:9998"
[grpc]
  tcp_address = "10.0.0.11:9999"
```

This keeps multi-node communication intact (compute nodes connect via the
private network) while preventing public internet access.

For a **single all-in-one node with no compute nodes**, you can bind to
`127.0.0.1` for maximum restriction (subject to the caveats noted per service
above).

### Option B: Firewall source-IP whitelisting

Keep the default `0.0.0.0` binding but allow connections **only from trusted
source IPs** (your compute nodes and admin machine).

Using `iptables`:

```bash
# Allow CubeMaster only from compute nodes + admin
sudo iptables -A INPUT -p tcp --dport 8089 -s 10.0.0.12 -j ACCEPT       # compute-1
sudo iptables -A INPUT -p tcp --dport 8089 -s 10.0.0.13 -j ACCEPT       # compute-2
sudo iptables -A INPUT -p tcp --dport 8089 -s 192.168.1.100 -j ACCEPT   # admin
sudo iptables -A INPUT -p tcp --dport 8089 -j DROP                      # deny others

# Repeat the same pattern for 9999, 3000, 12088 as needed
```

Using `ufw`:

```bash
sudo ufw default deny incoming
sudo ufw allow from 10.0.0.0/24 to any port 8089 proto tcp   # CubeMaster
sudo ufw allow from 10.0.0.0/24 to any port 9999 proto tcp   # Cubelet
sudo ufw allow from 10.0.0.0/24 to any port 3000 proto tcp   # CubeAPI
sudo ufw allow from 10.0.0.0/24 to any port 12088 proto tcp  # WebUI
sudo ufw allow 22/tcp     # SSH
sudo ufw allow 80/tcp     # cube-proxy (public if needed)
sudo ufw allow 443/tcp    # cube-proxy TLS
sudo ufw allow 9090/tcp   # cube-proxy plaintext gRPC (public if needed — restrict to trusted networks)
sudo ufw enable
```

### Combining both approaches (recommended)

For defense in depth, **bind to a private IP and set firewall rules**. Even if
one layer is misconfigured, the other still protects you.

## Multi-node port reachability requirements

When deploying compute nodes, the following connectivity must remain open.
Ensure your bind addresses and firewall rules do **not** block these paths:

| Direction | Port | Service | Required for |
|-----------|------|---------|-------------|
| Compute → Control | 8089/tcp | CubeMaster | Sandbox metadata, node registration |
| Control → Compute | 9999/tcp | Cubelet gRPC | Sandbox lifecycle operations |

## Default credentials

The following values in `env.example` are **examples only** — change them for
any deployment beyond local evaluation:

| Variable | Risk |
|----------|------|
| `CUBE_SANDBOX_MYSQL_ROOT_PASSWORD` | Full database access |
| `CUBE_SANDBOX_MYSQL_PASSWORD` | Application database access |
| `CUBE_SANDBOX_REDIS_PASSWORD` | Cache / session access |
| `E2B_API_KEY` (defaults to `e2b_000000`) | API authentication |
| `DATABASE_URL` | Embeds the MySQL user / password |

## Custom Authentication (Auth Callback)

By default CubeAPI accepts **every request without any credential check**. For
any deployment beyond local evaluation you should delegate authentication to an
external service via the **auth callback** mechanism. When configured, every API
request (except `GET /health`) must carry a credential, and CubeAPI forwards it
to your callback for a permit/deny decision.

### Enabling

Set the callback URL in `.env`, or pass it as a CLI flag (the flag overrides the
environment variable):

```bash
# .env
AUTH_CALLBACK_URL=https://your-auth-service/verify

# Or CLI flag
./cube-api --auth-callback-url https://your-auth-service/verify
```

When `AUTH_CALLBACK_URL` is **not set** (the default), all requests are allowed
without any credential check.

### How it works

```
Client ──→ CubeAPI
               │
               ├─ Extract credential (Authorization: Bearer / X-API-Key)
               ├─ Capture path + HTTP method
               │
               └─ POST → AUTH_CALLBACK_URL
                              │
                     200 ─────┤──→ allow request
                  non-200 ────┘──→ 401 Unauthorized
```

CubeAPI forwards these headers to your callback:

| Header | Description |
|--------|-------------|
| `Authorization` | `Bearer <token>` (when client used Bearer auth) |
| `X-API-Key` | `<key>` (when client used API Key auth) |
| `X-Request-Path` | Original request path, e.g. `/templates/my-tmpl` |
| `X-Request-Method` | HTTP method, e.g. `GET`, `DELETE`, `PATCH` |

`Authorization` and `X-API-Key` are mutually exclusive — the callback receives
whichever one the client sent (Bearer takes priority). If the client sends
neither, CubeAPI returns `401` without calling your service.

::: warning Always validate path **and** method
The same path (e.g. `/templates/:id`) serves GET (read), POST (rebuild),
DELETE, and PATCH (update). A callback that only checks the path cannot prevent
a read-only key from escalating to a delete operation. Always check **both**
`X-Request-Path` and `X-Request-Method`.
:::

::: warning Callback availability
If the callback URL is unreachable, CubeAPI fails closed (the request is
rejected). Host your auth service with sufficient availability and keep its
latency low, since every API request waits on it.
:::

### SDK integration

The E2B SDK sends `E2B_API_KEY` as `Authorization: Bearer <key>` automatically:

```bash
export E2B_API_KEY=your-actual-api-key
```

For non-SDK clients, send `X-API-Key: <key>` directly.

::: tip Full guide
For a complete callback implementation example (Python/FastAPI) and error
response reference, see [Authentication](/guide/authentication).
:::

## TLS

- CubeMaster and CubeAPI do not terminate TLS. Place them behind cube-proxy or a
  separate reverse proxy if external TLS is required.
- Cubelet gRPC is plaintext; rely on network-level isolation (bind address or
  firewall) to protect it.
- cube-proxy handles TLS termination via `mkcert`-generated certificates by
  default; replace these with production certificates for public-facing
  deployments.

## Related

- [Network Policy](/guide/network-policy) — full sandbox outbound allow and deny fields.
- [Platform global egress policy](/guide/network-policy#platform-global-egress-policy) — denylist, allowlist, and DNS learning check.
- [Egress Proxy (Filtering & Secrets)](/guide/security-proxy) — L7 rules on sandbox outbound HTTP/HTTPS.
- [Restrict Public Access](/guide/restrict-public-access) — per-sandbox inbound token.
- [Multi-Node Cluster Deployment](/guide/multi-node-deploy) — adding compute nodes.
