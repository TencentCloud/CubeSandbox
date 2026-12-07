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
