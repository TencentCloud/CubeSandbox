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
| Sandbox-to-template (commit) | `POST /cube/sandbox/commit` | Across CubeMaster and Cubelet broadly: submit, run, snapshot and register on Master, capture and publish on Cubelet |
| Snapshot creation | `POST /sandboxes/:sandboxID/snapshots` | Prepare, capture, register |
| Rollback | `POST /sandboxes/:sandboxID/rollback` | Prepare, restore, register |
| Pause / resume | `POST /sandboxes/:sandboxID/pause`, `.../resume` | Prepare, capture or runtime, finalize |

These services export spans when their tracing is enabled:

| Service | Role in the trace |
|---|---|
| `cube-api` | HTTP entry span for requests through CubeAPI |
| `cubemaster` | Orchestration: schedule, dispatch, async job lifecycle |
| `cubetemplatecenter` | Template image build and artifact handling |
| `cubelet` | Per-node runtime workflow and lifecycle lock |
| `cube-shim` | Per-sandbox VMM launch, boot or restore, container start |
| `cube-proxy` | HTTP data-plane requests with sampled context |

Containerd instrumentation adds Task, RPC, and transfer spans under the service that performs those calls.

A few boundaries are worth knowing:

- When CubeAPI is bypassed, a trace can start at CubeMaster; the entry span is then CubeMaster's own HTTP `POST /cube/...` span, which may not carry a named `cubemaster.*` business name.
- Propagation is W3C Trace Context. A control-plane API request from an SDK that does not propagate context is still traced server-side — you get the server-side trace, just without the client's own spans.
- Clone and other SDK-composed operations are not merged into a single trace. When guest tracing is enabled, supported guest RPCs appear under their parent `cube-shim` spans.

## Enabling tracing

Tracing is off by default. Turn it on as part of the bundled observability stack, next to metrics and logs:

| Switch | one-click | Helm | Default |
|---|---|---|---|
| Observability | `ONE_CLICK_ENABLE_OBSERVABILITY` | `observability.enabled` | off |
| Traces | `CUBE_TRACES_ENABLED` | `observability.traces.enabled` | off |
| Guest spans | `CUBE_TRACES_GUEST_ENABLED` | `observability.traces.guest.enabled` | off |
| Root sample ratio | `OTEL_TRACES_SAMPLER` + `OTEL_TRACES_SAMPLER_ARG` | `observability.traces.sampleRatio` | empty: `parentbased_always_on` |
| External receiver | `CUBE_TRACES_OTLP_ENDPOINT` | `observability.traces.otlpEndpoint` | empty: bundled Tempo (required when using external metrics/logs backends) |
| External receiver auth | `CUBE_TRACES_AUTHORIZATION` / `CUBE_TRACES_TOKEN` / `CUBE_TRACES_TENANT_ID` | `observability.traces.auth.*` | empty: unauthenticated |

The installer points every component at the local OTel Collector: `127.0.0.1:4317` (OTLP/gRPC) for CubeAPI, CubeMaster, CubeTemplateCenter, Cubelet, and CubeShim — and `127.0.0.1:4318/v1/traces` (OTLP/HTTP) for CubeProxy — in one-click, and for Helm the `component-otelcol` Service (`:4317` gRPC / `:4318/v1/traces` HTTP for control plane & CubeProxy) or `node-otelcol` on the node IP (Cubelet and CubeShim). The Collector adds the `cubesandbox.cluster.id` and `host.name` resource attributes, exports to Tempo or the external OTLP/gRPC receiver, and writes span metrics to Prometheus for the `cubesandbox-traces` Grafana dashboard. A process reads the endpoint only at startup, so turning tracing on or off restarts CubeAPI, CubeMaster, CubeTemplateCenter, CubeProxy, and Cubelet once. See [Observability](./observability.md) for installation.

### Direct export without the Collector

A component can still export straight to an OTLP/**gRPC** receiver by setting `OTEL_EXPORTER_OTLP_ENDPOINT` (or `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`, which takes precedence) to `http://<receiver-host>:<OTLP-gRPC-port>`. An endpoint set this way is never overwritten by the switches above. Spans exported directly do not reach the bundled dashboard; query them in Grafana **Explore** (against your Tempo data source) or your trace backend's UI using the TraceQL examples in [Querying and interpreting durations](#querying-and-interpreting-durations).

With tracing enabled, the default `parentbased_always_on` samples every new root and honors both sampled and unsampled parents. To sample about 10% of new roots, set `observability.traces.sampleRatio="0.1"` in Helm (which injects the variables below unless a component overrides them), or set these in one-click `.env` or per-component Helm `env` arrays:

```dotenv
OTEL_TRACES_SAMPLER=parentbased_traceidratio
OTEL_TRACES_SAMPLER_ARG=0.1
```

Use `parentbased_always_on`, `parentbased_always_off` or `parentbased_traceidratio` to honor upstream decisions. The other options (`always_on`, `always_off`, `traceidratio`) decide independently of the parent. An unknown sampler uses the default. A missing or invalid ratio (not a finite number in `[0, 1]`) becomes `1.0` without changing the selected policy. Use lowercase names and quote values such as `"0.1"` in Helm.

Plan for the resulting span volume: at full sampling, one canary creation emitted 52 spans, or roughly 52,000 for 1,000 similar creations. The Go services honor the SDK's `OTEL_BSP_*` batch settings and OTLP exporter timeout settings.

CubeAPI, CubeMaster, CubeTemplateCenter and Cubelet can include `trace_id` and `span_id` in structured logs carrying a valid span context. Unsampled requests can still have these IDs; an ID does not guarantee a trace was exported.

Each component exports under its own service name (`cube-api`, `cubemaster`, `cubetemplatecenter`, `cubelet`, `cube-shim`), so do not set a shared `OTEL_SERVICE_NAME`.

Per install method:

- **Bare metal / one-click**: set the switches in the `.env` next to `install.sh` and re-run it — see [one-click README · OpenTelemetry tracing](https://github.com/TencentCloud/CubeSandbox/blob/master/deploy/one-click/README.md#opentelemetry-tracing-optional).
- **Kubernetes**: set the `observability.traces.*` values — see [Helm Install · Tracing configuration](./kubernetes/install.md#_8-4-tracing-configuration).

Cubelet launches a fresh CubeShim process per sandbox; the process lives alongside its sandbox and inherits Cubelet's environment at process start, so an already-running shim keeps its previous setting.

Cubelet registers containerd's `task.Wait` before `task.Start`. After the task starts, that wait intentionally outlives the sandbox creation request and is completed by task exit, so cancellation or timeout of the create request does not discard the exit event. The wait retains only the containerd namespace; it does not inherit request cancellation, logging values, or the completed creation span. A startup failure cancels the wait.

### Guest tracing for cube-agent

Guest RPC tracing is off by default. Turn it on with `CUBE_TRACES_GUEST_ENABLED=1` (one-click) or `observability.traces.guest.enabled=true` (Helm) together with the traces switch; this sets `CUBE_GUEST_TRACE=1` in the environment CubeShim inherits from Cubelet. With direct export, set `CUBE_GUEST_TRACE=1` there yourself next to the OTLP endpoint.

CubeShim pulls spans over the existing guest ttrpc connection and exports them over the host's OTLP/gRPC connection. The default poll interval is 15 seconds. Set `CUBE_GUEST_TRACE_POLL_INTERVAL_SECS` in the same worker environment to an integer from 5 to 300. Invalid values fall back to 15 seconds. CubeShim skips the poll when it has no pending guest spans or when the lifecycle client is busy. The guest holds up to 256 spans and returns up to 32 per batch. Sandbox initialization, container creation, and container startup each produce a `cube-agent` span when the Shim parent is sampled. Guest spans contain trace identifiers, the operation name, timing, and the sandbox ID supplied by Shim.

Use a template with the updated Cube Agent. CubeShim stops polling if the guest agent does not support the pull RPC. On destruction, CubeShim allows up to 50 ms for a final guest poll and does not wait for OTLP export. Pause and rollback stop polling immediately. Delivery is best effort: a busy guest, a timeout or process exit can cause spans to be lost.

### CubeProxy data-plane tracing

CubeProxy records spans for requests on its regular HTTP(S) ingress when they
carry a valid, sampled W3C `traceparent`. The caller must supply this header.
CubeProxy forwards its child context to the sandbox. The dedicated gRPC
listener (port `9090` by default) still proxies requests without CubeProxy spans.

Tracing is off by default. When traces are enabled through the bundled
observability stack (`CUBE_TRACES_ENABLED=1` for one-click or
`observability.traces.enabled=true` for Helm), the installer automatically
points CubeProxy at the Collector's OTLP/HTTP endpoint (`127.0.0.1:4318/v1/traces`
for one-click, or the `component-otelcol` Service `:4318/v1/traces` for Helm).

To export CubeProxy spans directly to a separate OTLP/HTTP JSON endpoint
(overriding the Collector default), set `CUBE_PROXY_OTEL_ENDPOINT` in the
`.env` next to `install.sh` for one-click:

```dotenv
CUBE_PROXY_OTEL_ENDPOINT=http://192.0.2.10:4318/v1/traces
```

Replace the example IP with a reachable collector IP or fully qualified DNS
name. To disable direct export on upgrade, explicitly set
`CUBE_PROXY_OTEL_ENDPOINT=`. Omitting the key preserves the installed value.

For Helm, set `cubeProxy.tracing.endpoint`, for example:

```yaml
cubeProxy:
  tracing:
    endpoint: http://otel-collector.monitoring.svc.cluster.local:4318/v1/traces
```

CubeProxy accepts plain `http://` URLs. The collector must accept OTLP/HTTP JSON,
typically on port `4318`. Hostnames require an Nginx resolver. Use the full
Kubernetes service name with its cluster domain. For custom deployments, set
the same environment variable when launching CubeProxy.

Optional settings are `CUBE_PROXY_OTEL_SERVICE_NAME` (default `cube-proxy`),
`CUBE_PROXY_OTEL_FLUSH_INTERVAL_MS`, and `CUBE_PROXY_OTEL_TIMEOUT_MS` (both default
to `2000`). For Helm, use `serviceName`, `flushIntervalMs`, and `timeoutMs`
under `cubeProxy.tracing`.

### Rust envd REST tracing

To enable tracing in Rust envd, set `CUBE_ENVD_OTEL_ENDPOINT` in the guest
environment where envd starts. Use a full OTLP/HTTP protobuf traces URL
reachable from the sandbox, such as `http://<receiver>:4318/v1/traces`. The
control-plane OTLP endpoint variables do not enable envd tracing.

A REST request carrying a sampled W3C `traceparent` produces an `envd` server
span under that parent. CubeProxy can supply the parent context. Configure a
receiver address the guest network can reach. Background export failures
are logged by envd independently of the REST response.

## Querying and interpreting durations

Find a trace by trace ID, or by an ID your API returned. The identifier in a response is not always the same string as the span attribute, and none of them is the trace ID:

| Identifier you have | Span attribute |
|---|---|
| Sandbox creation response `clientID` (the business request ID for that creation) | `cube.request_id` (creation only) |
| Sandbox ID | `cube.sandbox_id` |
| Template ID | `cube.template_id` |
| Snapshot ID | `cube.snapshot_id` |
| Async job ID (`jobID` / `job_id`) | `cube.job_id` |

Only the creation response maps this way: `clientID` in detail or list responses can be a host ID instead, so do not generalize. The HTTP request header `x-request-id` is a separate thing — it maps to `cube.http_request_id` on CubeAPI entry spans.

An attribute needs to be on *some* spans to find the whole trace: the trace is returned as soon as any span in it matches. The examples below use Tempo's TraceQL; other backends have their own query language.

```traceql
{ span.cube.request_id = "<creation-client-id>" }
```

```traceql
{ span.cube.sandbox_id = "<sandbox-id>" }
```

```traceql
{ span.cube.job_id = "<job-id>" }
```

One sandbox ID may match several traced operations within the backend retention period; narrow the time window to the operation you need.

If a lookup returns no results, check that the time window includes the operation. A failed request may not have generated a sandbox or snapshot ID yet; use its `cube.request_id` when available.

### Optional Grafana Tempo dashboard

If you already have a Grafana Tempo data source, download and import the [CubeSandbox Sandbox Traces dashboard JSON](https://github.com/TencentCloud/CubeSandbox/blob/master/docs/grafana/cubesandbox-sandbox-trace.json). Select the **Tempo datasource**, enter a **Sandbox ID**, and choose a time range that includes your operation. Select a Trace ID in the results to open its waterfall on the same dashboard. If you already have a Trace ID, enter it directly.

The search returns traces that have `cube.sandbox_id` on at least one span. Operations on the same sandbox can have separate Trace IDs.

### Reading span durations

Once you have the trace, read durations with these rules in mind:

- A parent span's duration generally includes its nested work, so nested durations are not added on top of it. A detached async child can extend past its parent, and parent–child overlap is normal nesting — only sibling tasks that overlap in time suggest parallel work.
- Child span durations do not necessarily add up to the parent duration; gaps between stages may include waiting or work without a separate span.
- Async template jobs outlive the API span that submitted them. The submit span measures the submission, and the build and run spans record the background execution, but the whole submit-to-ready job is not necessarily a single span — confirm success from the job status, not from the spans alone.
- A business failure can still return HTTP 200. Look at the span status and business attributes (`cube.ret_code`) as well as the HTTP status rather than trusting the latter alone.

Tracing answers "which stage", not "why". Once a slow or failing span points at a component and a stage, that component's logs are usually where the reason is — see [Sandbox Logs](./sandbox-logs.md) and [Service Management & Logs](./service-management.md).
