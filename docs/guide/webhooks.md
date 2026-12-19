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
| `subscriptions[].events` | required | 1–16 distinct event names | Exact full event names; wildcards and duplicates are rejected |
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

CubeSandbox emits **16** lifecycle events: the six `sandbox.lifecycle.*` events that E2B also defines, plus ten Cube extensions for template builds, snapshots and volumes. Subscriptions must list exact full event names:

| Event name | Summary | Specific `event_data` fields |
| --- | --- | --- |
| `sandbox.lifecycle.created` | A new sandbox was created | `sandbox_metadata` (if provided) |
| `sandbox.lifecycle.resumed` | A paused sandbox was resumed, or a sandbox was started from a user snapshot template | `resume_mode`, `sandbox_metadata` (snapshot create only) |
| `sandbox.lifecycle.paused` | A sandbox finished pausing locally | `pause_mode`, `execution` |
| `sandbox.lifecycle.checkpointed` | A sandbox snapshot finished locally and became `READY` | None |
| `sandbox.lifecycle.updated` | Sandbox timeout or egress network policy was updated | `set_timeout` or `network_egress` |
| `sandbox.lifecycle.killed` | Sandbox destruction completed | `kill_reason`, `execution` |
| `template.lifecycle.build.started` | A template build was accepted | `source_image_ref`, `instance_type`, `build_mode` |
| `template.lifecycle.build.completed` | A build registered its artifact and the template reached `READY` | `source_image_ref`, `instance_type`, `build_mode`, `artifact_id`, `ready_node_count` |
| `template.lifecycle.build.failed` | A build persisted `FAILED` on any path, after the row was written | `source_image_ref`, `instance_type`, `build_mode`, `error_message` |
| `template.lifecycle.deleted` | A template and its resources were cleaned up | `instance_type` |
| `template.lifecycle.migrated` | A redo redistributed the template and the job ended `READY` | `instance_type`, `ready_node_count` |
| `template.lifecycle.snapshot.created` | A snapshot job persisted `READY` and registered its replica | `backend` |
| `template.lifecycle.snapshot.deleted` | A snapshot and its files were deleted | None |
| `template.lifecycle.snapshot.rollback.completed` | A sandbox was rolled back to a snapshot generation | `new_gen` |
| `volume.lifecycle.created` | A volume was provisioned | `volume_driver` |
| `volume.lifecycle.deleted` | A volume was destroyed and its row deleted | `volume_driver` |

The ten `template.lifecycle.*` and `volume.lifecycle.*` names are Cube extensions: E2B defines only the sandbox lifecycle, so a stock E2B consumer will not subscribe to them. `template.*` events carry `sandbox_template_id` instead of `sandbox_id`, `volume.*` events carry `volume_id`, and snapshot events carry `snapshot_id` (plus the originating `sandbox_id` when there is one); decoding rejects an event whose identifying id is missing.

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

### 7. Template, snapshot and volume events

These ten events follow the same rule as the sandbox ones: each fires at a
persisted state boundary (completion or terminal failure), published after the
state it announces is persisted, and never retracted.

- **Builds**: `build.started` fires once per job, when it is accepted — forwarded
  to CubeTemplateCenter, or started in-process for a redo that only redistributes
  an existing artifact (`build_mode` is `remote:<instance_type>` or
  `redo:<instance_type>`). `build.completed` and `build.failed` close that pair,
  and all three read their identity from the job row, so one build always reports
  one `build_mode`. `build.failed` covers every image build and redo (`CREATE` /
  `REDO`) path that persists `FAILED`: the builder status callback, a resume
  after a Master restart, the BUILT reconciler, a redo that fails
  mid-redistribution, and a force delete of the template. The announcement is
  recorded on the job row, so a resumed job does not announce the same start
  twice, and a failure is published only after the FAILED row landed; a failure
  that had no start (a pre-existing job, or a failure before the start boundary)
  is still published. Pairing is best-effort at-least-once: a crash between
  claiming the start and publishing it can leave the pair incomplete.
- **Template**: `deleted` fires when cleanup succeeded for every target, right
  before the delete call returns. `migrated` fires only for a redo whose job ended
  `READY` (alongside `build.completed`, whether the redo redistributed in-process
  or rebuilt through CubeTemplateCenter); a redo that fails emits `build.failed`
  instead and does not publish `migrated`, so a subscriber never sees a migration
  that was reverted.
- **Snapshots**: one snapshot success is **two** events — `checkpointed`
  identified by `sandbox_id`, and `snapshot.created` identified by `snapshot_id`
  — so a consumer that treats a snapshot as a resource can correlate it with
  `snapshot.deleted`. `snapshot.deleted` fires only after the files and the record
  are gone, which is why it carries no `error_message`; a delete that fails
  publishes nothing. `snapshot.rollback.completed` fires when the rollback job
  commits the new generation.
- **Volumes**: `created` fires when the plugin created the backend and the row
  committed, `deleted` when the backend is destroyed and the row is hard-deleted.
  A volume still attached on any node is refused before either step, so a failed
  detach does not announce a deletion. Volume events carry `volume_id` only —
  `sandbox_id` is empty.

---

## 4. Request Format and Payload

### HTTP headers

| Header | Description |
| --- | --- |
| `Content-Type` | Always `application/json` |
| `e2b-webhook-id` | Configured subscription `id` |
| `e2b-delivery-id` | Fresh UUID generated for each delivery attempt (**changes on every retry**) |

### Common envelope fields (`v2` format)

Webhooks use an E2B-compatible `v2` JSON envelope (without claiming complete parity with hosted E2B):

| Field | Description |
| --- | --- |
| `id` | Unique event UUID. **Stable across retries and multi-subscription fanout — use this for deduplication** |
| `version` | Always `"v2"` |
| `type` | One of the 16 full event names (see section 2) |
| `timestamp` | Capture time in UTC RFC3339Nano (not the HTTP send time) |
| `sandbox_id` | Sandbox ID; `""` for template and volume events, and for `snapshot.deleted` (`snapshot.created` and `snapshot.rollback.completed` carry the sandbox) |
| `sandbox_template_id` | Template ID on template events; the source template on snapshot events when known; on sandbox events, the template when already known (create, pause, resume, checkpoint) and `""` for timeout/network updates and kill; `""` on volume events |
| `snapshot_id` | Snapshot ID on snapshot events; omitted on other events |
| `volume_id` | Volume ID on volume events; omitted on other events |
| `sandbox_execution_id` | Always `""` (do not enforce strict UUID validation) |
| `sandbox_build_id` | Build (job) ID on `build.*` and `migrated` events; `""` otherwise |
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
  - `allowed_ports` is a CubeSandbox extension to `v2`. It contains normalized, deduplicated IP grants (`<ip>:<port>:tcp|udp`, `<ip>:icmp`) and domain grants with a port (`<domain>:<port>:http|https`, e.g. `api.example.com:8443:https`). It is omitted when none are present. Strict decoders that reject unknown JSON keys should be updated before using port-scoped policies.
- **Template, snapshot and volume `event_data`** (Cube extensions):
  - `instance_type` and `build_mode` come from the job row, so the `started`, `completed` and `failed` events of one build agree. Both are omitted when empty.
  - `error_message` appears only on `build.failed`, carrying the error persisted on the job row; it is absent when the row carried none. `snapshot.deleted` never carries one — it only fires on the committed boundary.
  - `ready_node_count` is `0` only when distribution reached no node; it is not a placeholder for "unknown".
  - `source_image_ref` is the image the build was requested from, and is absent when the request carried none. `artifact_id` is likewise omitted when empty.
  - `backend` on `snapshot.created` is the storage backend the commit actually used, not the request default. `new_gen` on `snapshot.rollback.completed` is omitted when zero. `volume_driver` names the plugin and is omitted when empty.
  - Empty strings and zero values are omitted from `event_data` rather than written as `""` or `0`.
  - `event_data` is omitted entirely for events that carry no fields, for example `snapshot.deleted`.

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

- **No signing or custom auth headers**: There is currently no shared secret, `e2b-signature`, or custom auth header. Request headers and IDs do not authenticate the sender. Receivers that strictly require signature verification are not compatible; protect your receiver via private networking, IP allowlists, or an API gateway.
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

> For local end-to-end verification using the repository's built-in test receiver across all lifecycle events, see the [webhook test runbook](https://github.com/TencentCloud/CubeSandbox/blob/master/tests/e2e/webhook/README.md).
