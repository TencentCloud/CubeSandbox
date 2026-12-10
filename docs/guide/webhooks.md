# Lifecycle Webhooks

Sandbox lifecycle webhooks let **CubeMaster** proactively POST JSON event notifications to your HTTP(S) endpoint whenever a sandbox goes through key lifecycle transitions (created, resumed, paused, checkpointed, updated, or killed). They are useful for audit logging, state synchronization, and operational alerting.

> **Key characteristics**
>
> - **Cluster-wide static configuration**: Configured by cluster operators in CubeMaster's config file and disabled by default. Per-user dynamic subscriptions via SDK are not supported.
> - **Asynchronous side-channel**: Webhooks only observe sandbox outcomes. Delivery failures never affect or roll back sandbox operations.

---

## 1. Configuration

### Enable in 3 steps

1. **Prepare a receiver**: Expose an endpoint that accepts `POST` JSON requests, handles duplicate deliveries idempotently, and returns a `2xx` status promptly after accepting the work.
2. **Add the `webhooks` block**: Add the top-level `webhooks` section to your CubeMaster configuration file (for example, `CubeMaster/conf.yaml` in one-click deployments, or the Master configuration in Kubernetes deployments).
3. **Restart all Masters**: Apply the same configuration to **every CubeMaster instance** and restart them (hot-reload is not supported). Run a real sandbox operation and verify your receiver logs or Master metrics.

### Configuration examples

**Production (public HTTPS):**

```yaml
webhooks:
  enabled: true
  ingress_capacity: 1024
  workers: 4
  request_timeout: 5s
  max_attempts: 3
  store:
    max_records: 10000
  subscriptions:
    - id: lifecycle-receiver
      enabled: true
      url: https://receiver.example.com/cubesandbox/events
      events:
        - sandbox.lifecycle.created
        - sandbox.lifecycle.resumed
        - sandbox.lifecycle.paused
        - sandbox.lifecycle.checkpointed
        - sandbox.lifecycle.updated
        - sandbox.lifecycle.killed
```

**Private network or local testing (private/loopback HTTP):**

Reaching private or loopback addresses requires an explicit `allowed_cidrs` entry. To use plain `http://`, you must also set `allow_http: true`:

```yaml
webhooks:
  enabled: true
  allow_http: true
  allowed_cidrs:
    - "127.0.0.1/32" # Replace with the exact reachable receiver subnet for remote Masters
  subscriptions:
    - id: local-dev-receiver
      enabled: true
      url: http://127.0.0.1:18096/events
      events:
        - sandbox.lifecycle.created
        - sandbox.lifecycle.killed
```

### Configuration reference

| Setting (under `webhooks`) | Default | Range / constraints | Description |
| --- | --- | --- | --- |
| `enabled` | `false` | boolean | Global master switch. If `true` with no enabled subscriptions, no capture or delivery work runs |
| `subscriptions` | empty | Up to 64 entries | Static subscription list |
| `subscriptions[].id` | required | Non-blank, unique, ≤ 1024 bytes | Custom subscription identifier sent in the `e2b-webhook-id` header (not a sandbox ID) |
| `subscriptions[].enabled` | `false` | boolean | Per-subscription switch. **Both global and subscription `enabled` must be `true`** |
| `subscriptions[].url` | required | ≤ 4096 bytes | Receiver URL. Public HTTPS only by default; credentials and `#fragment` are rejected |
| `subscriptions[].events` | required | 1–6 distinct event names | Exact full event names; wildcards and duplicates are rejected |
| `subscriptions[].secret` | unset | 1–4096 bytes, valid UTF-8, no control characters | Optional inline E2B `v1` signing secret (mutually exclusive with `secret_env`) |
| `subscriptions[].secret_env` | unset | valid env var name (`[A-Za-z_][A-Za-z0-9_]*`) | Optional environment variable supplying the E2B `v1` signing secret (mutually exclusive with `secret`; must resolve to a valid non-empty secret when webhooks and the subscription are enabled) |
| `request_timeout` | `5s` | `1ms`–`1m` | Total timeout per HTTP delivery attempt |
| `max_attempts` | `3` | `1`–`1000` | Maximum attempts per target task (including the initial attempt) |
| `workers` | `4` | `1`–`32` | Concurrent delivery workers per Master |
| `ingress_capacity` | `1024` | `1`–`4096` | Per-Master buffer size for newly captured events |
| `store.max_records` | `10000` | `1`–`1000000` | Per-Master cap on pending + in-flight target tasks (one event matching 3 subscriptions uses 3 records) |
| `allow_http` | `false` | boolean | Allow plain HTTP to private/loopback targets matched by `allowed_cidrs` |
| `allowed_cidrs` | empty | Up to 64 valid CIDRs | Allowed private/loopback subnets (also required for private HTTPS endpoints) |

> **Invalid config behavior**: Unknown keys, wrong types, or out-of-range values inside `webhooks` **do not stop CubeMaster from starting**. Instead, webhooks are automatically disabled and a redacted warning is logged at startup. API health alone does not confirm webhooks are active.

---

## 2. Supported Events

CubeSandbox emits **6** lifecycle events. Subscriptions must list exact full event names:

| Event name | Summary | Specific `event_data` fields |
| --- | --- | --- |
| `sandbox.lifecycle.created` | A new sandbox was created | `sandbox_metadata` (if provided) |
| `sandbox.lifecycle.resumed` | A paused sandbox was resumed, or a sandbox was started from a user snapshot template | `resume_mode`, `sandbox_metadata` (snapshot create only) |
| `sandbox.lifecycle.paused` | A sandbox finished pausing locally | `pause_mode`, `execution` |
| `sandbox.lifecycle.checkpointed` | A sandbox snapshot finished locally and became `READY` | None |
| `sandbox.lifecycle.updated` | Sandbox timeout or egress network policy was updated | `set_timeout` or `network_egress` |
| `sandbox.lifecycle.killed` | Sandbox destruction completed | `kill_reason`, `execution` |

---

## 3. Event Semantics and Boundaries

### 1. `sandbox.lifecycle.created`

- **When it fires**: Public sandbox creation succeeds (including fast-start from ordinary templates).
- **Event data**: Includes `event_data.sandbox_metadata` if user metadata was supplied on the create request (internal platform keys `host-mount`, `X-Caller`, and `cube.master.*` are automatically stripped).
- **Does not fire when**: Creation fails, or the request is cancelled before succeeding and triggers internal rollback (neither `created` nor `killed` is emitted).

### 2. `sandbox.lifecycle.resumed`

- **When it fires**:
  1. A `paused` sandbox is restored to running and its proxy route refresh succeeds; or
  2. A sandbox is created from a **user snapshot template** (determined by trusted server-side resolution, not caller annotations or ID prefixes).
- **Event data**: `event_data.resume_mode` is currently `"restore"`. Snapshot-template creation also carries `event_data.sandbox_metadata` from the create request if present.
- **Does not fire when**: Resume fails. Internal timeout refreshes performed during resume do not emit an extra `updated` event.

### 3. `sandbox.lifecycle.paused`

- **When it fires**: The compute node finishes pausing the sandbox locally and CubeMaster records the pause state.
- **Event data**:
  - `event_data.pause_mode`: currently `"full"`.
  - `event_data.execution`: includes `vcpu_count` and `memory_mb` when available for single-container `cubebox` sandboxes (see field rules below).
- **Important boundaries**:
  - For both XFS and S3 backends, this event indicates **local pause success** — it does **not** guarantee that S3 upload has completed or that cross-node resume is ready. Later upload outcomes never retract or repeat the event.
  - Internal teardown of the old running instance during pause does not emit `killed`.

### 4. `sandbox.lifecycle.checkpointed`

- **When it fires**: A sandbox snapshot job finishes its local work and persists the `READY` state.
- **Important boundaries**:
  - Like `paused`, this means **local snapshot readiness**, not completed remote S3 upload.
  - Subsequent status queries on a `READY` snapshot do not re-emit the event, and a later query failure does not retract it.

### 5. `sandbox.lifecycle.updated`

- **When it fires**:
  1. **Timeout update**: `SetTimeout` (with timeout ≥ 0 seconds, including `0` for immediate expiration) or `Refresh` (positive seconds) succeeds and returns a finite deadline. **Setting `-1` (never timeout) does not emit an event.**
  2. **Egress network update**: Updating the sandbox's outbound network policy succeeds on the node.
- **Event data**:
  - Timeout update: `event_data.set_timeout` (new deadline in UTC RFC3339, second precision).
  - Network update: `event_data.network_egress` containing `allowed_cidrs`, `denied_cidrs`, `allowed_domains`, and `allowed_ports` (when port/ICMP rules are present).
- **Important boundaries**:
  - Repeated successful updates each emit a new `updated` event.
  - For timeout updates, returning a positive `EndAt` triggers the event even if async persistence fails or a fallback supplies the deadline. For network updates, node enforcement triggers the event even if best-effort spec persistence fails.

### 6. `sandbox.lifecycle.killed`

- **When it fires**: Synchronous destruction succeeds, or the asynchronous destroy worker completes execution. **Merely accepting an async delete request into the queue does not emit `killed`.**
- **Event data**:
  - `event_data.kill_reason`: why the sandbox was destroyed:
    - `"request"`: explicit user delete API call
    - `"timeout"`: reclaimed due to idle timeout
    - `"node_lost"`: cleaned up because the hosting node was lost
    - `"unknown"`: no reason source available
    - Or another explicitly supplied reason string
  - `event_data.execution`: placeholder object `{"started_at": ""}` (destruction paths currently do not provide CPU/memory values).
- **Important boundaries**: Follows the underlying destroy handler's tolerant success rules (for example, missing node or not-found responses treated as success still emit `killed`), and business retries may emit again.

---

## 4. Request Format and Payload

### HTTP headers

| Header | Description |
| --- | --- |
| `Content-Type` | Always `application/json` |
| `e2b-webhook-id` | Configured subscription `id` |
| `e2b-delivery-id` | Fresh UUID generated for each delivery attempt (**changes on every retry**) |
| `e2b-signature-version` | `"v1"` (sent only when `secret` or `secret_env` is configured on the subscription) |
| `e2b-signature` | `base64.RawStdEncoding(SHA-256(secret + rawBody))` with trailing `=` stripped (sent only when `secret` or `secret_env` is configured) |

To verify signed deliveries on the receiver side (E2B `v1` compatible):

```python
import base64, hashlib, hmac

def verify_e2b_signature(secret: str, raw_body: bytes, version: str, signature: str) -> bool:
    if version != "v1" or not signature:
        return False
    expected = base64.b64encode(
        hashlib.sha256(secret.encode("utf-8") + raw_body).digest()
    ).decode("ascii").rstrip("=")
    return hmac.compare_digest(expected, signature)
```

### Common envelope fields (`v2` format)

Webhooks use an E2B-compatible `v2` JSON envelope (without claiming complete parity with hosted E2B):

| Field | Description |
| --- | --- |
| `id` | Unique event UUID. **Stable across retries and multi-subscription fanout — use this for deduplication** |
| `version` | Always `"v2"` |
| `type` | One of the 6 full event names |
| `timestamp` | Capture time in UTC RFC3339Nano (not the HTTP send time) |
| `sandbox_id` | Sandbox ID |
| `sandbox_template_id` | Template ID when already known (create, pause, resume, checkpoint); `""` for timeout/network updates and kill |
| `sandbox_execution_id` | Always `""` (do not enforce strict UUID validation) |
| `sandbox_build_id` | Always `""` |
| `sandbox_team_id` | Always `""` (do not enforce strict validation) |
| `event_category` | Always `""` (key retained) |
| `event_label` | Always `""` (key retained) |
| `event_data` | Event-specific payload; omitted when empty |

### Payload examples

**Created (`sandbox.lifecycle.created`):**

```json
{
  "id": "d12727fc-ab97-43d8-80cf-556cc1215017",
  "version": "v2",
  "type": "sandbox.lifecycle.created",
  "timestamp": "2026-10-14T12:00:00Z",
  "event_category": "",
  "event_label": "",
  "sandbox_id": "sb-1",
  "sandbox_execution_id": "",
  "sandbox_template_id": "tpl-1",
  "sandbox_build_id": "",
  "sandbox_team_id": "",
  "event_data": {
    "sandbox_metadata": {
      "env": "prod"
    }
  }
}
```

**Timeout updated (`sandbox.lifecycle.updated`):**

```json
{
  "id": "8f2a9c40-6b3e-4e11-a210-1c82b90c3e44",
  "version": "v2",
  "type": "sandbox.lifecycle.updated",
  "timestamp": "2026-10-14T12:05:00Z",
  "event_category": "",
  "event_label": "",
  "sandbox_id": "sb-1",
  "sandbox_execution_id": "",
  "sandbox_template_id": "",
  "sandbox_build_id": "",
  "sandbox_team_id": "",
  "event_data": {
    "set_timeout": "2026-10-14T13:00:00Z"
  }
}
```

**Killed (`sandbox.lifecycle.killed`):**

```json
{
  "id": "3c7b1e90-1a2f-4d55-9b08-7f6e5d4c3b2a",
  "version": "v2",
  "type": "sandbox.lifecycle.killed",
  "timestamp": "2026-10-14T12:10:00Z",
  "event_category": "",
  "event_label": "",
  "sandbox_id": "sb-1",
  "sandbox_execution_id": "",
  "sandbox_template_id": "",
  "sandbox_build_id": "",
  "sandbox_team_id": "",
  "event_data": {
    "kill_reason": "request",
    "execution": {
      "started_at": ""
    }
  }
}
```

### Nested field notes

- **`event_data.execution`** (`paused` and `killed` only):
  - `started_at` is currently `""` (not a valid RFC3339 timestamp), and `execution_time` is omitted — **do not use this for billing**.
  - `vcpu_count`: populated only for single-container `cubebox` sandboxes with an exact positive integer CPU value (e.g., `1000m` → `1`; fractional values like `1500m` are omitted).
  - `memory_mb`: populated only for single-container `cubebox` sandboxes as integer MiB after ceiling bytes (e.g., `1Gi` → `1024`, `512M` → `488`).
- **`event_data.network_egress`** (network `updated` only):
  - Projects only the requested IPv4 CIDRs, domains, and port-scoped allow rules — does not include IPv6, L7 proxy rules, or node-injected DNS entries.
  - Empty lists are serialized as `null` rather than `[]`. When `allow_internet_access=false`, `denied_cidrs` becomes `["0.0.0.0/0"]`.
  - `allowed_ports` is a CubeSandbox extension to `v2` (normalized as `<host>:<port>:tcp|udp` or `<host>:icmp`) and is omitted when the request has no port-scoped entries. Strict decoders that reject unknown JSON keys should be updated before using port-scoped policies.

---

## 5. Receiver Guidelines and Retries

- **Success criteria**: Any **2xx** HTTP response counts as delivered.
- **Retry policy**: Non-2xx responses (including 3xx/4xx/5xx — **redirects are not followed**), network errors, and timeouts trigger retries using **exponential backoff with jitter** (capped at **30 seconds** per interval) up to `max_attempts`.
- **Budget exhaustion**: Once `max_attempts` is exhausted, the task is dropped and will **not** be replayed automatically when the receiver recovers. Note that claiming a task consumes an attempt, so address rejection or cancellation also counts against the budget.
- **Idempotent deduplication**: Deduplicate using the payload `id` (scoped with `e2b-webhook-id` if multiple subscriptions share one URL). **Never use `e2b-delivery-id`** as an idempotency key. A lost HTTP response after you processed the request can still trigger a retry.
- **Best practices**: Persist or enqueue downstream work before returning `2xx`, keep response times well below `request_timeout`, and tolerate **concurrent, out-of-order, and duplicate** deliveries.

---

## 6. Caveats and Limitations

### 1. Best-effort in-memory delivery (no zero-loss guarantee)

- Pending and retrying delivery tasks live purely in **each CubeMaster's local process memory**. There is no disk/Redis persistence, and Masters do not share queues or take over each other's tasks.
- Events can be lost if:
  - A Master crashes, restarts, or receives `SIGKILL`;
  - `ingress_capacity` or `store.max_records` is full (new events/targets are dropped immediately without blocking sandbox operations);
  - All retry attempts are exhausted.
- On graceful shutdown, webhooks stop admitting new events and attempt to drain remaining tasks within a **2-second total budget**, after which remaining work is discarded.
- There is no event history API, replay API, or strict ordering guarantee.

### 2. Security and authentication limits

- **Opt-in E2B `v1` payload signing**: Configure `secret` or `secret_env` per subscription to attach `e2b-signature-version: v1` and `e2b-signature` (`base64.RawStdEncoding(SHA-256(secret + rawBody))`). Subscriptions without a secret omit both headers; headers and IDs alone do not authenticate unsigned deliveries. Secrets remain strictly inside the HTTP `Sender` snapshot (never stored in `DeliveryTask` or `DeliveryStore`) and are redacted from configuration logs and JSON diagnostics.
- **Strict outbound SSRF protections**:
  - Public endpoints must use HTTPS with valid TLS certificates and hostname matching;
  - Private and loopback endpoints (including HTTPS) require a matching `allowed_cidrs` entry;
  - Plain HTTP is allowed only when both `allow_http: true` and a matching private/loopback `allowed_cidrs` are configured — public HTTP is always blocked;
  - Special-use ranges (cloud metadata `169.254.169.254`, link-local, multicast, unspecified, etc.) are always blocked regardless of `allowed_cidrs`;
  - If DNS returns multiple IPs, **every resolved IP** must satisfy the policy;
  - Environment proxies and HTTP redirects are disabled; responses are capped at 16 KiB for headers and 8 KiB for body reads.

### 3. Size limits and sensitive data

- **Oversized events are dropped, not truncated**: Create metadata is limited to 64 user entries, 16 KiB total key/value bytes, 256 bytes per key, and 4096 bytes per value. Encoded event bodies are capped at 256 KiB. Exceeding any limit **drops the entire notification** without affecting the sandbox operation.
- **Sensitive metadata**: All user metadata keys outside `host-mount`, `X-Caller`, and `cube.master.*` (including keys named `token`, `secret`, or `password`) are forwarded as-is. Sanitize receiver logs accordingly.

### 4. Operational changes and revocation

- Subscription changes require restarting **every CubeMaster** instance.
- To revoke a sensitive target URL cleanly, **stop all instances running the old configuration before starting the new configuration**, so old instances cannot continue sending during a rolling restart. In-flight HTTP requests cannot be recalled.

---

## 7. Metrics and Troubleshooting

### Prometheus metrics

| Metric | Description |
| --- | --- |
| `cubemaster_webhook_operations_total{operation,result}` | Operation counters across capture, ingress, mapping/encoding, store, send, and terminal outcomes |
| `cubemaster_webhook_claim_age_seconds` | Histogram of time from task creation to worker claim (including retry backoff) |
| `cubemaster_webhook_ingress_depth` | Current depth of the local ingress buffer |
| `cubemaster_webhook_inflight` | Number of active in-flight delivery tasks |

### Missing notifications checklist

1. **Verify startup config**: Check Master logs for `webhooks disabled: invalid startup configuration`. Confirm both global `enabled` and the subscription's `enabled` are `true`, and that `events` uses exact full event names.
2. **Verify the operation reached a success boundary**: Confirm the sandbox call actually succeeded and is an event-emitting operation (e.g., `SetTimeout(-1)` does not emit `updated`; cancelled/rolled-back creates do not emit `created` or `killed`). See [Sandbox Lifecycle](./lifecycle.md).
3. **Check drop counters** (`cubemaster_webhook_operations_total`):
   - `capture/oversized`: metadata or payload exceeded size limits;
   - `ingress/full` or `put/capacity`: local buffer or `store.max_records` was full;
   - `event/unmatched`: event was captured, but no enabled subscription subscribed to its type.
4. **Check delivery and failure counters**:
   - `send/address_rejected`: blocked by URL/CIDR/TLS/DNS policy (check HTTPS, `allow_http`, `allowed_cidrs`, and DNS answers);
   - `send/timeout` or `send/transport_error`: receiver timed out or was unreachable;
   - `http_status/*` and `terminal/failed`: receiver returned non-2xx and retries were exhausted;
   - `task/shutdown_discarded`: pending tasks were discarded during Master shutdown/restart.

> For local end-to-end verification using the repository's built-in test receiver across all six events, see the [webhook test runbook](https://github.com/TencentCloud/CubeSandbox/blob/master/tests/e2e/webhook/README.md).
