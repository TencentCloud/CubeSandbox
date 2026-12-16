# Authentication

By default, Cube API Server allows all requests without any authentication. To enable authentication, start the server with an auth callback URL. When configured, every incoming request is validated by forwarding the credential header to your callback service — Cube API Server acts purely as a passthrough proxy for the auth decision.

## Enabling Authentication

Pass `--auth-callback-url` at startup, or set the equivalent environment variable:

```bash
# CLI flag
./cube-api --auth-callback-url https://your-auth-service/verify

# Or via environment variable
export AUTH_CALLBACK_URL=https://your-auth-service/verify
./cube-api
```

When neither `AUTH_CALLBACK_URL` nor `CUBE_API_KEY` is set (the default), all requests are allowed without any credential check.

For lightweight single-key deployments without a callback service, you can set `CUBE_API_KEY` instead — Cube API Server compares the extracted credential (`Authorization: Bearer` or `X-API-Key`) locally against that secret. If both `AUTH_CALLBACK_URL` and `CUBE_API_KEY` are set, callback mode takes priority. Single-key mode cannot distinguish individual callers or enforce per-resource ownership.

## How It Works

When a request arrives, Cube API Server:

1. Extracts the credential from the request header (`Authorization: Bearer` takes priority over `X-API-Key`).
2. Forwards a `POST` request to the callback URL with the credential header, the original request path, **and the HTTP method**.
3. If the callback returns **HTTP 200**, the request is allowed through.
4. Any other status code causes the request to be rejected with **HTTP 401 Unauthorized**.

```
Client ──→ Cube API Server
                │
                ├─ extract credential (Bearer / API Key)
                ├─ capture method (GET / POST / DELETE / PATCH …)
                │
                └─ POST → your auth service
                                │
                       200 ─────┤──→ allow request
                    non-200 ────┘──→ 401 Unauthorized
```

## Sending Credentials from the SDK

The E2B SDK passes the value of `E2B_API_KEY` as `Authorization: Bearer <key>` on every request.

```bash
export E2B_API_KEY=your-actual-api-key
```

You can also send `X-API-Key` directly if your integration does not use the E2B SDK:

```
X-API-Key: your-actual-api-key
```

Both formats are accepted. `Authorization: Bearer` takes priority if both are present.

## Callback Request Format

Cube API Server sends a `POST` to your callback URL with the following headers:

| Header | Value |
|--------|-------|
| `Authorization` | `Bearer <token>` — present when the client used Bearer auth |
| `X-API-Key` | `<key>` — present when the client used API Key auth |
| `X-Request-Path` | The original request path (e.g. `/templates/my-tmpl`) |
| `X-Request-Method` | The HTTP method of the original request (e.g. `GET`, `DELETE`) |

The two credential headers are mutually exclusive. Your callback receives whichever one the client sent.

::: warning Validate both path **and** method
Multiple HTTP methods are mounted on the same path — for example, `/templates/:id` handles `GET` (read), `POST` (rebuild), `DELETE` (delete), and `PATCH` (update). A callback that only whitelists by path cannot distinguish a read from a destructive operation: a caller with read-only access could escalate to delete or overwrite a template.

Always check **both** `X-Request-Path` and `X-Request-Method` in your callback.
:::

### Example callback (Python/FastAPI)

```python
from fastapi import FastAPI, Request
from fastapi.responses import Response

app = FastAPI()

VALID_KEYS = {"secret-key-1", "secret-key-2"}

# Define which methods each key is allowed to use per path prefix.
# Always check BOTH path and method — the same path (e.g. /templates/:id)
# serves GET (read), DELETE, POST (rebuild), and PATCH (update).
READ_METHODS = {"GET", "HEAD"}
WRITE_METHODS = {"POST", "DELETE", "PATCH", "PUT"}

READONLY_KEYS = {"readonly-key-1"}
FULL_ACCESS_KEYS = {"secret-key-1", "secret-key-2"}

@app.post("/verify")
async def verify(request: Request):
    path = request.headers.get("X-Request-Path", "")
    method = request.headers.get("X-Request-Method", "").upper()

    # Extract credential (Bearer takes priority)
    key = None
    auth = request.headers.get("Authorization", "")
    if auth.startswith("Bearer "):
        key = auth.removeprefix("Bearer ").strip()
    else:
        key = request.headers.get("X-API-Key", "")

    if not key:
        return Response(status_code=401)

    if key in FULL_ACCESS_KEYS:
        return {}                           # 200 → allow all

    if key in READONLY_KEYS:
        if method in READ_METHODS:
            return {}                       # 200 → allow reads
        return Response(status_code=403)   # deny writes/deletes

    return Response(status_code=401)
```

## Per-Resource Authorization (Volumes)

Because Cube API Server forwards both the caller's credential and `X-Request-Path`, your callback can enforce **caller-to-resource** ownership even though Cube resources such as Volumes do not yet carry a built-in owner field.

For single-volume routes, `X-Request-Path` includes the target `volumeID`:

| Route | `X-Request-Method` | `X-Request-Path` | Notes |
|---|---|---|---|
| Direct content read (presigned URL) | `POST` | `/volumes/{volumeID}/content-url` | Read-only operation, but uses `POST` |
| Get single volume | `GET` | `/volumes/{volumeID}` | Returns metadata and plugin `token` |
| Delete volume | `DELETE` | `/volumes/{volumeID}` | Destructive |

Cube API Server rejects percent-encoded `volumeID` path segments (for example `/volumes/%76ol-1/content-url`) with `400 Bad Request`, so the raw `volumeID` in `X-Request-Path` always matches the ID forwarded to CubeMaster.

```python
import re
from fastapi import FastAPI, Request
from fastapi.responses import Response

VOLUME_CONTENT_RE = re.compile(r"^/volumes/([a-zA-Z0-9_-]+)/content-url$")
ALLOWED_VOLUMES = {
    "tenant-a-key": {"vol-a1", "vol-a2"},
    "tenant-b-key": {"vol-b1"},
}

# Inside your /verify handler, after extracting `key`, `path`, and `method`:
m = VOLUME_CONTENT_RE.fullmatch(path)
if method == "POST" and m:
    volume_id = m.group(1)
    if volume_id in ALLOWED_VOLUMES.get(key, set()):
        return {}                      # 200 → allow presigned URL issuance
    return Response(status_code=403)   # deny access to another tenant's volume
```

::: warning Callback boundaries (headers only, no request body)
Cube API Server only forwards headers (`Authorization` / `X-API-Key`, `X-Request-Path`, `X-Request-Method`) to the callback — it never forwards the request body and cannot filter response lists:

- **`POST /volumes/{volumeID}/content-url`:** the callback sees `volumeID`, not the JSON body (`op`, `path`), so authorization is **per-volume**, not per sub-path inside the volume. Each presigned URL is scoped to one key or listing prefix and is valid for 15 minutes; once issued, it cannot be revoked early by the callback. Note also that read-only key policies matching only `GET`/`HEAD` must explicitly allow `POST /volumes/{volumeID}/content-url`.
- **`POST /sandboxes` and `POST /v2/sandboxes`:** `volumeMounts` is inside the JSON request body, so the callback **cannot** inspect which volume a sandbox is mounting.
- **`POST /volumes` and `POST /v2/volumes`:** `name` and `private_data` (such as `bucket` or `cred_ref`) are inside the request body and invisible to the callback.
- **`GET /volumes`:** returns all volumes in the deployment; the callback can only allow all or deny, not filter by tenant.

For end-to-end multi-tenant isolation on a shared deployment, gate or proxy `POST /sandboxes`, `POST /volumes`, `POST /v2/volumes`, and `GET /volumes` in your own backend/gateway (or block end-user credentials from calling them directly), and keep CubeMaster network-isolated from untrusted clients.
:::

## Error Responses

| Scenario | HTTP Status |
|----------|-------------|
| No credential provided | `401 Unauthorized` |
| Callback returned non-200 | `401 Unauthorized` |
| Callback unreachable | `500 Internal Server Error` |

---

## Internal Service-to-Service Authentication

Internal authentication protects control-plane and node services from external users and sandbox workloads. Administrator-provisioned components and nodes are mutually trusted. Two shared Bearer tokens (`Authorization: Bearer <token>`) separate the control plane from compute-node links; they do not identify individual nodes or isolate compute nodes from one another, and internal links remain plaintext HTTP/gRPC over the private network.

| Environment Variable | Role / Scope | Callers | Verified By |
| --- | --- | --- | --- |
| `CUBE_NODE_TOKEN` | Compute-node links (Cubelet TCP gRPC `:9999`, OpsAgent quota push `:8890`, node reports, node details, global egress policy pull and CA downloads) | CubeMaster, CubeOps, Cubelet, OpsAgent, `cubecli` over TCP, integration tests, One-Click quickcheck and CubeEgress initialization | Cubelet TCP gRPC server (local Unix socket `/data/cubelet/cubelet.sock` stays unauthenticated); OpsAgent HTTP server; CubeOps (`/internal/v1/node-agent/*`, `/internal/v1/ops-agent/*`, warehouse reports, `GET /internal/v1/nodes/{node_id}` returning the same node details as for the control plane, `GET /internal/v1/cluster/network/global-egress-policy`); CubeMaster (`/internal/v1/sandbox-status:batch`, `/internal/v1/sandbox-ownership/batch`, `/internal/v1/idle/policies`, `/internal/v1/idle/candidates`); both CubeMaster and CubeTemplateCenter (`GET`/`HEAD /cube/ca/:filename`, certificate and private key) |
| `CUBE_CONTROL_PLANE_TOKEN` | Control-plane management | CubeAPI, CubeProxy, CubeOps, CubeMaster, `cube-node-operator`, `cubemastercli`, `cubeopscli`, Helm tests and manual updates | CubeOps node, machine type and cluster quota management; CubeTemplateCenter template APIs; CubeMaster ordinary `/cube/*` and `/notify/*` routes, `/internal/query`, `/internal/ws`, `/internal/v1/idle/wake`, `/internal/v1/nodes/:node_id/sandboxes/destroy` and `/internal/v1/nodes/:node_id/evacuate` |

**Outside these two checks:** probes (`/health`, `/notify/health`, `/metrics`), signed downloads (`/cube/template/artifact/download?token=...`, `/internal/warehouse/object`) and the template callback (`/internal/template/jobs/:job_id/status`, verified separately with `CUBE_TEMPLATE_CALLBACK_TOKEN`).

### Security Model & Default `warn` Mode

Internal authentication is controlled by `CUBE_INTERNAL_AUTH_MODE`:

- **`warn` (default in this release)**: verifies incoming Bearer tokens and logs `internalauth: [...]` warnings when a token is missing, unset, or invalid, **without rejecting the request**.
- **`enforce` (recommended for production)**: returns HTTP `503` / gRPC `Unavailable` if a server's token is unset, and HTTP `401` / gRPC `Unauthenticated` for missing, invalid, or wrong-role tokens.

::: warning Security implications of `warn` mode
`warn` is the default **only** to prevent service disruption when upgrading existing `v0.9.0` clusters (where old nodes, pods, manual binaries, or operator scripts do not yet send Bearer tokens).

While `CUBE_INTERNAL_AUTH_MODE=warn` is active, **unauthenticated callers on the internal network are logged, not blocked** — internal auth does not provide an enforcement boundary until switched to `enforce`.

**Recommendations:**
1. **Fresh production deployments:** set `CUBE_INTERNAL_AUTH_MODE=enforce` (`internalAuth.mode: "enforce"` in Helm) immediately on initial install.
2. **Upgrades from `v0.9.0`:** keep `warn` only during the rollout window; switch to `enforce` as soon as all control-plane services, compute nodes, and automation scripts are upgraded and logs show zero `internalauth:` warnings.
3. **Defense in depth:** keep CubeMaster (`:8089`), CubeTemplateCenter (`:8090`), CubeOps (`:3010`), OpsAgent (`:8890`), and Cubelet (`:9999`) isolated on a private VPC/cluster network, and keep Cubelet's `[debug]` pprof listener bound to `127.0.0.1:9966`.
4. **Least privilege:** never copy `CUBE_CONTROL_PLANE_TOKEN` to compute nodes; compute nodes only need `CUBE_NODE_TOKEN`.
:::

### Helm configuration

Configure internal authentication only through `internalAuth`. The chart automatically sets `CUBE_INTERNAL_AUTH_MODE` and the role tokens each component needs. To avoid conflicting values, Helm rejects setting the same variables in `global.env` or a component's `env` or `extraEnv`.

Separate releases generate unrelated tokens. With `externalControlPlane.enabled=true` and `internalAuth.mode=enforce`, choose one source matching the control plane:

- **Recommended:** set `internalAuth.existingSecret` to a Secret in the release namespace. Verify that it contains `cube-node-token` and `cube-control-plane-token`. Helm does not inspect its contents. The operator, CLI and Helm tests need `cube-control-plane-token`; Cubelet and OpsAgent do not receive it.
- **Inline:** set both `internalAuth` values: `nodeToken` and `controlPlaneToken`.

In both modes, Helm rejects mixing sources and non-empty values containing only commas or whitespace. In `warn`, missing values can still be generated, so a successful probe does not prove the two releases agree.

### Upgrading from `v0.9.0`

Because `v0.9.0` components do not send Bearer tokens, follow this two-stage rollout when upgrading an existing cluster:

1. **Stage 1 — Roll out binaries/images under `warn` mode (default):**
   - **One-Click All-in-One:** re-run the new `install.sh`. It auto-generates the 2 tokens into `.one-click.env` and updates systemd units (including `cube-sandbox-ops-agent.service`).
   - **One-Click Split (control + compute):** upgrade the control node first, copy `CUBE_NODE_TOKEN` (not `CUBE_CONTROL_PLANE_TOKEN`) into each compute node's `.env` / `.one-click.env`, then upgrade compute nodes.
   - **One-Click `deploy-manual.sh`:** this patch package leaves CubeAPI, CubeProxy, OpsAgent, runtime scripts and systemd units unchanged. Adding tokens alone will not upgrade old clients. Complete the `install.sh` upgrade with a matching CubeProxy image before switching to `enforce`.
   - **Kubernetes (Helm):** upgrade control-plane and compute batches with `internalAuth.mode: "warn"`. Prefer `internalAuth.existingSecret` for GitOps: offline rendering cannot use Helm `lookup` and regenerates unspecified tokens on every render.
   - **Terraform (`deploy/one-click/terraform/tencentcloud/`):** current Terraform templates do not yet inject the 2 token env vars; do not switch to `enforce` until tokens are wired into the TKE Deployments, compute nodes, and jumpserver CLIs.
   - **CLIs & custom scripts:** use the caller's role from the table above. Upgrade One-Click compute scripts before enforcing CA download authentication. All-in-one local CA generation and Kubernetes Secret mounts are unchanged.
2. **Stage 2 — Verify & switch to `enforce`:**
   - Each verifier logs `internalauth:` warnings at most once per minute. Exercise all callers and observe CubeMaster, CubeTemplateCenter, CubeOps, OpsAgent and Cubelet for more than a minute and at least one full reporting cycle before switching.
   - Switch to `enforce`: in Helm, set `internalAuth.mode: "enforce"` (updates the ConfigMap and hot-reloads in ~30–120s with **no Pod rebuild**); in One-Click, atomically update `.internal-auth/mode` (hot-reloads within ~30s without restarting services) and keep `.one-click.env` in sync.

### Staged token rotation (hot-reload)

Clients send the first non-empty comma-separated token; servers accept all non-empty entries.

- **Hot-reloaded without restart:** all services (`CubeMaster`, `CubeTemplateCenter`, `CubeOps`, `CubeAPI`, `CubeProxy`, `Cubelet`, `OpsAgent`, `cube-node-operator`, and CLIs) read `*_FILE` paths from mounted volumes (Kubernetes) or `.internal-auth/*` (One-Click) with a 30s cache. Switching `mode` or rotating either token requires **no Pod rebuild or service restart**.
- Because file sync/polling is asynchronous (Kubernetes kubelet ~30–120s; One-Click ~30s), wait for all nodes to pick up each step before moving on:

1. Set `TOKEN=<old>,<new>` and wait for servers to hot-reload so all servers accept both `<old>` and `<new>` while clients still send `<old>`.
2. Set `TOKEN=<new>,<old>` and wait for clients to switch to `<new>` while `<old>` stays accepted during propagation.
3. Set `TOKEN=<new>` to revoke `<old>`.
