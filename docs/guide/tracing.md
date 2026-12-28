---
title: Distributed Tracing
lang: en-US
---

# Distributed Tracing

Logs and metrics tell you *that* a sandbox operation was slow or failed; they rarely tell you *which stage* was responsible. Distributed tracing records one trace per operation, with a span for each instrumented stage across the components it touches.

Creating a sandbox, building a template from an image, or pausing and resuming a sandbox runs through several components in sequence, and tracing shows where the time goes across those stages.

## What is traced

Sandbox lifecycle operations are traced end to end:

| Workflow | Entry | What the trace shows |
|---|---|---|
| Sandbox creation (including creation from a snapshot) | `POST /sandboxes` | Queue and schedule, node selection, container create, and on restore the snapshot prepare and VM restore |
| Image-to-template | `POST /templates` | Image build, rootfs/ext4, artifact publish, distribution |
| Sandbox-to-template (commit) | `POST /cube/sandbox/commit` | Submit, run, snapshot and register on CubeMaster; capture and publish on Cubelet |
| Snapshot creation | `POST /sandboxes/:sandboxID/snapshots` | Prepare, capture, register |
| Rollback | `POST /sandboxes/:sandboxID/rollback` | Prepare, restore, register |
| Pause / resume | `POST /sandboxes/:sandboxID/pause`, `.../resume` | Prepare, capture or runtime, finalize |

These services export spans when tracing is enabled:

| Service | Role in the trace |
|---|---|
| `cube-api` | HTTP entry span for requests through CubeAPI |
| `cubemaster` | Orchestration: schedule, dispatch, async job lifecycle |
| `cubetemplatecenter` | Template image build and artifact handling |
| `cubelet` | Per-node runtime workflow and lifecycle lock |
| `cube-shim` | Per-sandbox VMM launch, boot or restore, container start |
| `cube-proxy` | HTTP and gRPC data-plane requests carrying a sampled W3C `traceparent` |

Containerd instrumentation adds Task, RPC, and transfer spans under the service that performs those calls. CubeOps does not emit spans.

A few boundaries are worth knowing:

- When CubeAPI is bypassed, a trace starts at CubeMaster; the entry span is CubeMaster's HTTP `POST /cube/...` span, which may not carry a named `cubemaster.*` business name.
- Propagation uses W3C Trace Context. Requests from SDKs that do not propagate context are still traced server-side — you get the full server trace, just without the client's own spans.
- Clone and other SDK-composed workflows are not merged into a single trace. When guest tracing is enabled, supported `cube-agent` RPCs appear under their parent `cube-shim` spans.

### Idle timeout

Cubelet starts a new `cubelet.idle.report` trace when it reports an idle candidate. Routine timer checks and policy refreshes do not start traces. Each retry is a separate attempt. With tracing enabled on both services, CubeMaster continues the trace over HTTP under `POST /internal/v1/idle/candidates` and records `cubemaster.idle.evaluate`. Search Tempo by sandbox ID:

```traceql
{ name = "cubemaster.idle.evaluate" && span.cube.sandbox_id = "YOUR_SANDBOX_ID" }
```

The evaluation span records `cube.sandbox_id`, `cube.node_id`, and `cube.idle.outcome`. A stale policy (`policy_changed`) or missing binding (`binding_missing`) skips execution. For `deferred`, inspect `cube.idle.defer_reason`.

`cubelet.idle.report` and `POST /internal/v1/idle/candidates` record `http.response.status_code` when a response is available. Both deferrals and failed actions return HTTP 503. Cubelet keeps a received 503 unset unless reading the response fails. On CubeMaster, expected retries such as `sandbox_exited` leave the span status unset. Dependency and action failures are marked as errors.

The evaluation span records `cube.action` when execution starts. Only attempted actions produce `cubemaster.idle.kill` or `cubemaster.idle.pause`, with `completed` or `failed` on the evaluation span.

## Enabling tracing

Tracing is **off by default**. Turn it on alongside the observability stack — no separate trace receiver is needed unless you want to forward to your own backend.

**one-click** — add to the `.env` next to `install.sh` and re-run `sudo ./install.sh` (see [one-click README · OpenTelemetry tracing](https://github.com/TencentCloud/CubeSandbox/blob/master/deploy/one-click/README.md#opentelemetry-tracing-optional)):

```dotenv
ONE_CLICK_ENABLE_OBSERVABILITY=1
CUBE_TRACES_ENABLED=1
```

**Kubernetes Helm** — add to `runtime-values.yaml` and run `helm upgrade --install` (see [Helm Install · Tracing configuration](./kubernetes/install.md#_8-4-tracing-configuration)):

```yaml
observability:
  enabled: true
  traces:
    enabled: true
```

What to expect when toggling tracing:

- **Ready out of the box**: deploys a bundled Tempo backend (when no external receiver is configured), emits service-level span metrics to Prometheus, and provisions the `cubesandbox-traces` dashboard in Grafana.
- **One-time restart**: processes read the trace endpoint at startup, so turning tracing on or off restarts (or rolls in Helm) CubeAPI, CubeMaster, CubeTemplateCenter, CubeProxy, and Cubelet once. Running sandboxes are unaffected — existing `CubeShim` processes keep their previous setting, and new sandboxes pick up the change.
- **Turning it off**: set `CUBE_TRACES_ENABLED=0` (one-click) or `observability.traces.enabled=false` (Helm) and re-run the installer/upgrade.

For ports, firewall rules, and full observability options, see [Sandbox Observability Deployment](./observability.md).

### Sampling and volume

With tracing enabled, the default `parentbased_always_on` samples every new root request while honoring upstream parent decisions. At full sampling, a typical sandbox creation produces around 50 spans (roughly 50,000 spans per 1,000 creations), so production clusters should usually set a root sample ratio.

To sample 10% of new root requests while keeping cross-service traces intact:

- **Helm**: set `observability.traces.sampleRatio: "0.1"` (quote the value as a string; per-component `env` overrides take precedence).
- **one-click** (or per-component Helm `env`):

```dotenv
OTEL_TRACES_SAMPLER=parentbased_traceidratio
OTEL_TRACES_SAMPLER_ARG=0.1
```

Supported samplers: `parentbased_always_on`, `parentbased_always_off`, and `parentbased_traceidratio` honor upstream decisions; `always_on`, `always_off`, and `traceidratio` decide independently. Unknown sampler names fall back to the default, and missing or invalid ratios (outside `[0, 1]`) fall back to `1.0`. Go services also honor standard SDK `OTEL_BSP_*` batching and exporter timeout variables.

CubeAPI, CubeMaster, CubeTemplateCenter, and Cubelet can emit `trace_id` and `span_id` in structured logs whenever a request carries a valid span context. Unsampled requests still carry IDs, so a `trace_id` in logs does not guarantee that the trace was exported.

### Using an external trace backend (optional)

Leave the trace endpoint empty to use the bundled Tempo. Set an external OTLP/**gRPC** receiver when forwarding to your own tracing platform — **this is required when no bundled backend is deployed** (Helm with `observability.backend.enabled=false`, or one-click collector-only / external-backend topologies):

| Setting | one-click | Helm | Notes |
|---|---|---|---|
| External OTLP/gRPC receiver | `CUBE_TRACES_OTLP_ENDPOINT` | `observability.traces.otlpEndpoint` | Leave empty for bundled Tempo; setting it skips deploying bundled Tempo |
| Receiver authentication | `CUBE_TRACES_AUTHORIZATION` or `CUBE_TRACES_TOKEN`, `CUBE_TRACES_TENANT_ID` | `observability.traces.auth.*` | Optional `Authorization` and `X-Scope-OrgID` headers |
| External Grafana Tempo query URL | `CUBE_GRAFANA_TEMPO_URL` | *(configure in Grafana)* | one-click: set this to still provision the Tempo datasource and `cubesandbox-traces` dashboard against an external Tempo |

See [Connecting to External Backends](./observability.md#connecting-to-external-backends-with-authentication) for full authentication examples.

### Guest tracing for `cube-agent` (optional)

Guest RPC tracing inside sandboxes is off by default. Enable it alongside tracing to capture `cube-agent` spans (sandbox init, container create, container start) for newly started sandboxes:

- **one-click**: `CUBE_TRACES_GUEST_ENABLED=1`
- **Helm**: `observability.traces.guest.enabled: true`

Requirements and limits:

- Requires templates built with an updated `cube-agent` (CubeShim stops polling automatically if the guest agent does not support trace pull).
- Delivery is best effort: CubeShim polls the guest over ttrpc (default every `15s`, tunable via `CUBE_GUEST_TRACE_POLL_INTERVAL_SECS` in `[5, 300]`). A busy guest, pause/rollback, or sandbox destruction can drop unflushed guest spans.

### CubeProxy and Rust `envd` data-plane tracing

- **CubeProxy**: automatically wired to the Collector when tracing is enabled via the observability stack, recording spans for both regular HTTP(S) and dedicated gRPC (port `9090`) requests carrying a sampled W3C `traceparent` and forwarding child context to the sandbox. gRPC spans record the final gRPC status from response trailers or headers, set `cube.grpc.error_source` (`proxy` or `upstream_transport`) on proxy-generated errors, and use route templates as span names (omitting raw RPC paths and messages). To opt CubeProxy out independently while keeping control-plane and Cubelet lifecycle tracing enabled, set `CUBE_TRACES_PROXY_ENABLED=0` (one-click) or `observability.traces.proxy.enabled=false` (Helm). To override the Collector and send CubeProxy spans directly to a separate plain `http://` OTLP/HTTP JSON endpoint, set `CUBE_PROXY_OTEL_ENDPOINT` (one-click; set `CUBE_PROXY_OTEL_ENDPOINT=` on upgrade to revert) or `cubeProxy.tracing.endpoint` (Helm, using a full cluster DNS name). Optional tuning keys: `CUBE_PROXY_OTEL_SERVICE_NAME`, `CUBE_PROXY_OTEL_FLUSH_INTERVAL_MS`, `CUBE_PROXY_OTEL_TIMEOUT_MS` (Helm: `cubeProxy.tracing.{serviceName,flushIntervalMs,timeoutMs}`).
- **Automatic resume**: When a sampled CubeProxy request triggers a wake, CubeMaster records `POST /internal/v1/idle/wake` under the proxy span with `cube.sandbox_id` and `http.response.status_code`. Only requests entering recovery produce `cubemaster.sandbox.resume.*` stages. An already running sandbox can return 200 without those stages. Search by sandbox ID in Tempo and expand the wake span. This uses the existing CubeProxy and CubeMaster tracing endpoints. Without a sampled proxy span, the wake does not start a new trace.
- **Rust `envd`**: not enabled by control-plane switches. Set `CUBE_ENVD_OTEL_ENDPOINT` inside the sandbox environment to a guest-reachable OTLP/HTTP protobuf URL (for example `http://<receiver>:4318/v1/traces`). Sampled `traceparent` headers (such as those forwarded by CubeProxy) attach `envd` server spans under the parent trace.

### Advanced: Direct export without the Collector

If you already operate an OTLP/gRPC collection pipeline and want a component to export directly without the Collector, set `OTEL_EXPORTER_OTLP_ENDPOINT` (or `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`, which takes precedence) to `http://<receiver-host>:<OTLP-gRPC-port>` in one-click `.env` or that component's Helm `env` array.

- The installer never overwrites an explicitly configured direct endpoint.
- For guest spans in direct-export mode, also set `CUBE_GUEST_TRACE=1` in the worker environment.
- Each component exports under its own service name (`cube-api`, `cubemaster`, `cubetemplatecenter`, `cubelet`, `cube-shim`, `cube-proxy`); do **not** set a shared `OTEL_SERVICE_NAME`.
- Directly exported spans bypass the Collector and do not populate the bundled `cubesandbox-traces` dashboard; query them directly in your trace backend or Grafana **Explore**.

## Querying and interpreting durations

### Built-in Grafana dashboard (`cubesandbox-traces`)

When tracing is enabled with the bundled Tempo (or with `CUBE_GRAFANA_TEMPO_URL` in one-click), open Grafana (`:3001`) and select the **CubeSandbox Traces** (`cubesandbox-traces`) dashboard:

- **Service overview**: span rate, error rate, and P95 server-span duration per service (powered by Prometheus span metrics).
- **Trace lookup**: browse recent traces or enter a `sandbox_id` in the search box, then click any Trace ID to open its waterfall in Grafana **Explore**.
- **Cross-signal navigation**: when Loki and Prometheus are enabled, jump directly between traces, correlated logs (via `trace_id`), and service metrics from Grafana **Explore**.

### Searching by business ID

You can also search directly in Grafana **Explore** (Tempo) or any TraceQL-compatible backend using IDs returned by the CubeSandbox API. None of these is the trace ID itself, and the attribute name can differ from the response field:

| Identifier you have | Span attribute |
|---|---|
| Sandbox creation response `clientID` (creation request ID only) | `cube.request_id` |
| Sandbox ID | `cube.sandbox_id` |
| Template ID | `cube.template_id` |
| Snapshot ID | `cube.snapshot_id` |
| Async job ID (`jobID` / `job_id`) | `cube.job_id` |

Only the creation response maps `clientID` to `cube.request_id` (`clientID` in detail or list responses can be a host ID). The HTTP header `x-request-id` maps separately to `cube.http_request_id` on CubeAPI entry spans.

Matching any span returns the entire trace. Example TraceQL queries:

```traceql
{ span.cube.request_id = "<creation-client-id>" }
```

```traceql
{ span.cube.sandbox_id = "<sandbox-id>" }
```

```traceql
{ span.cube.job_id = "<job-id>" }
```

One sandbox ID can match multiple operations within the retention window — narrow the time range to the operation you care about. If a failed request never produced a sandbox or snapshot ID, search by `cube.request_id` instead.

### Reading span durations

Once you open a trace waterfall, keep these rules in mind:

- A parent span's duration generally includes its nested child spans — do not add child durations on top of the parent. Only overlapping sibling spans indicate parallel work; detached async children can extend past their parent.
- Child span durations do not always sum to the parent duration; gaps can represent queueing or uninstrumented work.
- Async template jobs outlive the API submit span. Confirm final success from the job status rather than spans alone.
- A business failure can still return HTTP 200. Check span status and business attributes (`cube.ret_code`) alongside the HTTP status.

Tracing answers **"which stage"**, not **"why"**. Once a slow or failing span points to a component and stage, inspect that component's logs for the root cause — see [Sandbox Logs](./sandbox-logs.md) and [Service Management & Logs](./service-management.md).

### Importing a standalone dashboard (external Grafana)

If you use your own Grafana instance with an external Tempo data source (instead of the bundled `cubesandbox-traces` dashboard), you can optionally download and import [docs/grafana/cubesandbox-sandbox-trace.json](https://github.com/TencentCloud/CubeSandbox/blob/master/docs/grafana/cubesandbox-sandbox-trace.json) to search by Sandbox ID or Trace ID.
