# Sandbox Observability Deployment (CubeObservability)

CubeObservability provides an out-of-the-box **metrics** (host, cluster, node, sandbox, network, and component), optional **logs** (sandbox and component), and optional **traces** (sandbox lifecycle) observability stack for CubeSandbox. The master switch is **opt-in (disabled by default)** in both one-click (CVM / bare-metal) and Kubernetes Helm installations; once enabled, **metrics are on by default** while **logs and traces remain opt-in**. You can use the bundled Prometheus + Grafana (+ optional Loki/Elasticsearch and Tempo) stack, or forward telemetry directly to your existing external observability platform.

::: tip Scope & Related Guides
This guide covers deploying, configuring, and operating the **metrics, logs, and traces** stack:
- Metric definitions and semantics: [Sandbox Resource Metrics](./resource-metrics.md) and [Network Metrics](./network-metrics.md)
- Node-local sandbox log CLI: [Sandbox Logs](./sandbox-logs.md)
- Tracing usage, sampling, dashboard, and TraceQL queries: [Distributed Tracing](./tracing.md)
:::

---

## Overall Architecture

CubeObservability follows a three-layer architecture—**lightweight per-node collection** feeding **centralized storage and visualization**—without modifying Cubelet's core logic and while keeping backends pluggable:

```mermaid
flowchart LR
  subgraph Node["Compute Node (per node)"]
    direction TB
    Cubelet["Cubelet<br/>Pod IP:9998/v1/metrics/{resource,network}"]
    LogsDir["Sandbox Log Directory<br/>/data/cubelet/log/&lt;sandbox-id&gt;/{stdout,stderr}"]
    Components["Components<br/>/metrics, opt-in logs &amp; OTLP traces"]
    OTel["OTel Collector Contrib<br/>prometheus + filelog + opt-in otlp<br/>(disk-backed offsets &amp; send queue)"]
    Cubelet --> OTel
    LogsDir --> OTel
    Components -.->|"one-click: same Collector; Helm: component Collector"| OTel
  end

  subgraph Backend["Storage & Visualization (Bundled or External)"]
    direction TB
    Prom["Prometheus (:9092)<br/>Metrics &amp; span metrics"]
    LogStore["Loki (:3100, default)<br/>or Elasticsearch (:9200)<br/>Log storage (opt-in, choose one)"]
    Tempo["Tempo (:4417 / :3200)<br/>Trace storage (opt-in)"]
    Grafana["Grafana (:3001)<br/>5 metrics + opt-in logs &amp; traces dashboards"]
    Prom --> Grafana
    LogStore -.-> Grafana
    Tempo -.-> Grafana
  end

  OTel -->|"OTLP/HTTP or Remote Write"| Prom
  OTel -.->|"OTLP/HTTP (Loki) or Bulk API (ES)"| LogStore
  OTel -.->|"OTLP/gRPC (opt-in)"| Tempo
```

### Collected Data and Pipelines

| Data Type | Source | Collection Method | Key Characteristics |
| --- | --- | --- | --- |
| **Sandbox resource metrics** | Same-node Cubelet Pod IP at `/v1/metrics/resource` | `prometheus` receiver periodic scrape | Sandbox CPU, memory, and node sandbox counts with `cluster` and `node` labels |
| **Node network metrics** | Same-node Cubelet at `/v1/metrics/network` | Separate `cubesandbox-network` scrape job in the same `prometheus` receiver | SNAT port pressure, per-sandbox traffic and drops, and `cubesandbox_network_exporter_up`; scraped every `30s` (`10s` timeout) because the endpoint is higher-cardinality and serves at most two concurrent scrapes |
| **Sandbox stdio logs** | `/data/cubelet/log/<sandbox-id>/{stdout,stderr}` | `filelog` receiver continuous tail | Parses `sandbox_id` and `stdout`/`stderr` from path; continuous export is required because sandbox removal deletes local log files |
| **Component metrics** | `/metrics` of CubeMaster (`:8089`), CubeTemplateCenter (`:8090`), CubeAPI (`:13000`), CubeOps (`:3010`), CubeProxy (`:18082`), CubeEgress (`:9091`, or `:19091` in Helm Pod-network mode), Cubestor (`:19092`, when enabled), Cubelet (`:9998/v1/metrics`), host metrics (`hostmetrics`), and OTel Collector self-metrics (`:8888/metrics`) | one-click: node Collector; Helm: `component-otelcol` DaemonSet for control-plane Pods and `node-otelcol` for node-side/host/self metrics | On by default; scraped into Prometheus with `component`, `node`, `cluster` labels |
| **Component logs** | one-click: `/data/log/<component>/*.log` (including CubeShim, CubeVmm, CubeEgress, Cubestor, cubecow, rcow, template); Helm: allowlisted containers under `/var/log/pods` and node-side `/data/log/*` files | one-click: node Collector; Helm: `component-otelcol` (control-plane nodes) and `node-otelcol` (compute nodes) | Off by default (requires logs enabled + `observability.logs.components.enabled=true` / `CUBE_LOGS_COMPONENTS_ENABLED=1`); tails from file end without replaying history. In Helm, control-plane components emit business logs to stdout/stderr by default, so `/var/log/pods` carries full business logs. Check that component logs carry no plaintext secrets before enabling |
| **Component traces** | Sandbox-lifecycle spans from CubeAPI, CubeMaster, CubeTemplateCenter, CubeProxy, Cubelet, and CubeShim (plus `cube-agent` when guest tracing is on) | OTLP receiver on node / control-plane Collector (`4317` gRPC, `4318` HTTP for CubeProxy) | Off by default; exported to bundled Tempo or an external OTLP/gRPC receiver, with span metrics in Prometheus. See [Distributed Tracing](./tracing.md) |

Collector-side observability toggles only affect the Collector; component `/metrics` listeners and control-plane console logging (`controlPlane.logs.console.enabled`) are configured separately. Traces are the exception: because processes read the trace endpoint at startup, toggling traces restarts (or rolls in Helm) CubeAPI, CubeMaster, CubeTemplateCenter, CubeProxy, and Cubelet once.

Each node's OTel Collector exports metrics and logs through independent pipelines and persists file offsets and OTLP sending queues to local disk (`/var/lib/cube-sandbox/otelcol/storage` for systemd; `/var/lib/cube-sandbox/otelcol-k8s` for Helm), surviving restarts and transient backend outages.

### Deployment Topologies

| Deployment Mode | Node Collector | Backend (Prometheus + Log Backend + Grafana) | Notes |
| --- | --- | --- | --- |
| **one-click first node** (default all-in-one) | Local systemd service | Installed on the same host (no separate monitoring control plane needed) | Set `ONE_CLICK_ENABLE_OBSERVABILITY=1` to install the full stack |
| **one-click additional compute nodes** | Local systemd service | Pushes automatically to the first node | Provide the first node's private IP; installs Collector only |
| **Kubernetes Helm** | Operator-managed per-node `node-otelcol` StatefulSet, plus the `component-otelcol` DaemonSet on control-plane nodes for component metrics and logs | In-cluster backend on control-plane nodes (default) or external backend | Enable via `--set observability.enabled=true` |
| **Standalone install** (independent of one-click/Helm) | Local systemd service | Supports full stack (`all`), backend-only (`backend`), or Collector-only (`cvm`) | Managed directly via `deploy/one-click/observability/install.sh` |

::: info Notes
- Repository ownership: Grafana image and dashboards live in `CubeObservability/`; one-click/systemd scripts in `deploy/one-click/observability/`; Helm chart templates and values in `deploy/kubernetes/chart/`.
:::

---

## Dependencies and Prerequisites

Verify the required versions, host/cluster environment, and network rules before enabling observability.

### Component Versions and Backend Choice

#### Bundled Versions & External Compatibility Baselines

The installers pin validated component versions for reproducible deployments. If you connect to self-managed or hosted external backends, meet the compatibility baseline below:

| Component | Bundled Pinned Version | External Compatibility Baseline | Default Port | Role |
| --- | --- | --- | --- | --- |
| **OTel Collector Contrib** | `0.162.0` | Prefer `0.162.x` (rerun `otelcol validate` after any upgrade) | `127.0.0.1:13133` | Per-node collector (health endpoint) |
| **Prometheus** | `3.13.4` | `3.7+` (OTLP receiver, Remote Write, and `created-timestamp-zero-ingestion` for span metrics) | `9092` | Metrics backend (`9090` is reserved by `cube-proxy`) |
| **Loki** (default log backend) | `3.7.9` | `3.x` (with native OTLP `/otlp` and structured metadata enabled) | `3100` | Default log backend, queried via LogQL |
| **Elasticsearch** (optional log backend) | `8.17.3` | `8.x` | `9200` | Optional log backend using `raw` mapping and Bulk API |
| **Tempo** (traces, optional) | `2.10.10` | `2.x` (OTLP/gRPC receiver and TraceQL search) | OTLP/gRPC `4417` (one-click) or `4317` (Helm); query `3200` | Trace backend, deployed only when traces are on without an external receiver |
| **Grafana OSS** | `10.4.18` | `>= 10.4` (supporting dashboard schema `39`) | `3001` | Metrics, logs, and traces UI |

#### Choosing a Log Backend: Loki vs. Elasticsearch

Only **one** log backend is enabled per deployment (logs are not dual-written):

- **Loki (default, recommended):** lightweight with low resource overhead; ideal for fast adoption and filtering by cluster, node, sandbox ID, and regex.
- **Elasticsearch (optional):** best suited for teams with existing ES operations or full-text search needs (Lucene / Query DSL).
- For production, prefer forwarding telemetry to an existing team-managed or hosted observability platform.

### System and Platform Prerequisites

| Dimension | one-click / systemd (CVM / Bare-Metal) | Kubernetes / Helm |
| --- | --- | --- |
| **Host OS** | 64-bit Linux (`amd64` / `arm64`), `systemd` | No extra host binaries required |
| **CLI tools** | `curl`, `tar`, `python3` (used to safely unpack and verify the Loki release archive) | `helm`, `kubectl` |
| **Cubelet requirement** | A ready Cubelet Pod exposes `9998/v1/metrics/resource` | The Collector discovers the Cubelet Pod on its own node |
| **Persistent storage** | Local host disk (`/var/lib/cube-sandbox/*`) | Bundled backends use PVCs by default; requires an available `StorageClass` (set `persistence.enabled=false` only for disposable validation) |
| **Grafana password** | Auto-generated 32-char password when `CUBE_GRAFANA_ADMIN_PASSWORD` is empty; explicit passwords require **at least 16 characters** and no leading/trailing whitespace | Empty generates a release-scoped random Secret; inline `adminPassword` also requires at least 16 characters |

### Network and Port Matrix

| Traffic Direction | Port (TCP) | Purpose |
| --- | --- | --- |
| Compute nodes → Backend node | `9092` | Collector metrics ingestion to Prometheus |
| Compute nodes → Backend node | `3100` (Loki) or `9200` (Elasticsearch) | Collector logs ingestion to selected log backend |
| Compute nodes → Backend node | `4417` | Collector traces ingestion to bundled Tempo (one-click, when traces are on) |
| Administrators → Backend node | `3001` | Grafana Web UI |
| Node loopback (`127.0.0.1`) | `9998`, `13133`, `8888`, `9091`, `19092`, `4317` / `4318` (one-click), `3200` (one-click) | Collector scraping local Cubelet (`/v1/metrics*`), Collector health check (`13133`), Collector self-metrics (`8888`), CubeEgress (`9091` on one-click and Helm `cubeNode.hostNetwork=true`; under Helm `cubeNode.hostNetwork=false`, `node-otelcol` discovers the same-node `cube-node` Pod's dedicated `egress-metrics` port `19091` bound to `status.podIP` while `:9091` stays loopback-only), Cubestor (`19092`, when enabled), component span export (`4317` OTLP/gRPC and `4318` OTLP/HTTP for CubeProxy, one-click), and Grafana querying Tempo (`3200`, one-click) |
| Compute node IP (Helm `hostNetwork`) | `4317` | Helm `node-otelcol` OTLP/gRPC receiver for Cubelet/CubeShim spans when traces are enabled (unauthenticated; port collision with another Collector also stops metrics and logs on that node) |
| Collector → components on the same node | `8089`, `8090`, `13000`, `3010`, `18082` | Control-plane component metrics: CubeMaster, CubeTemplateCenter, CubeAPI, CubeOps, and CubeProxy when enabled (one-click: `127.0.0.1` on control nodes; Helm: `component-otelcol` to the Pod IP) |

::: warning Security Notice
Bundled Prometheus, Loki, Elasticsearch, and Tempo **do not enable server-side authentication** by default. In one-click, Prometheus disables `--web.enable-lifecycle` and binds `<CUBE_SANDBOX_NODE_IP>:9092` when the control node IP is private IPv4 (falling back to `127.0.0.1:9092` if unset or public; override with `CUBE_PROMETHEUS_LISTEN_ADDRESS`, and local Grafana and OTel Collector follow it automatically). Restrict `9092`, `3100`, `9200`, `4417`, Helm Tempo `3200`, and Helm compute-node `4317` (when traces are enabled) to private cluster/compute-node networks in your firewall or security group, and optionally enable Prometheus Basic Auth via `CUBE_PROMETHEUS_WEB_CONFIG_FILE` + `CUBE_METRICS_AUTHORIZATION`. **Never expose them directly to the public Internet**; for cross-network or public access, place an authentication proxy in front or use a managed backend.
:::

### Preflight Check (Existing Cubelet Nodes)

On nodes where Cubelet is already installed, verify the metrics endpoint and log path before enabling observability (for fresh one-click installs, proceed directly to [Installation and Deployment](#installation-and-deployment)):

```bash
# 1. Check Cubelet version and service status
/usr/local/services/cubetoolbox/Cubelet/bin/cubecli version
sudo systemctl is-active cube-sandbox-cubelet.service

# 2. Check the sandbox resource metrics endpoint
curl -fsS http://127.0.0.1:9998/v1/metrics/resource | \
  grep -E '^cubesandbox_(host_sandbox|guest_workload|node_sandbox_)'

# 3. Check the network metrics endpoint (every source should report 1)
curl -fsS http://127.0.0.1:9998/v1/metrics/network | \
  grep '^cubesandbox_network_exporter_up'

# 4. If a sandbox is running, check its stdout/stderr log path
SANDBOX_ID=<replace-with-active-sandbox-id>
ls -l "/data/cubelet/log/${SANDBOX_ID}"/{stdout,stderr}
```

> When no sandbox is active, per-sandbox series and logs may be empty, while `cubesandbox_node_sandbox_count` and `cubesandbox_node_sandbox_available_count` should still return `0`.

---

## Installation and Deployment

Pick the deployment path matching your environment—no extra installer CLI flags are required:

| Scenario | Entrypoint | How to Enable |
| --- | --- | --- |
| **one-click fresh / existing cluster** | `deploy/one-click/install.sh` / `install-compute.sh` | Set `ONE_CLICK_ENABLE_OBSERVABILITY=1` in `.env` |
| **Kubernetes Helm** | `deploy/kubernetes/chart` | Pass `--set observability.enabled=true` |
| **External monitoring/log platform** | one-click or Helm | Configure external Prometheus / Loki / ES endpoints and credentials |
| **Standalone (without one-click/Helm)** | `deploy/one-click/observability/install.sh` | Run the `all`, `backend`, or `cvm` subcommand |

### one-click Deployment (CVM / Bare-Metal)

one-click reuses its existing `.env` file and installer scripts. The first node defaults to all-in-one (control plane + compute + observability backend + Collector), and additional compute nodes point to the first node's private IP.

#### Step 1: Install the first all-in-one node

1. Enter `deploy/one-click` (or the root of an extracted release bundle) and create `.env` on a fresh install:

```bash
cd deploy/one-click
[[ -f .env ]] || cp env.example .env
chmod 600 .env
```

2. Set a private IP reachable from compute nodes along with the observability variables (change `CUBE_LOGS_BACKEND` to `elasticsearch` if desired):

```dotenv
CUBE_SANDBOX_NODE_IP=10.0.0.10
ONE_CLICK_ENABLE_OBSERVABILITY=1
CUBE_OBSERVABILITY_CLUSTER_ID=cube-prod
CUBE_LOGS_BACKEND=loki
CUBE_GRAFANA_ADMIN_PASSWORD='<random-password-at-least-16-chars>'
```

3. Run the normal installer and confirm the final first-node IP for subsequent compute nodes:

```bash
sudo ./install.sh
grep '^CUBE_SANDBOX_NODE_IP=' /usr/local/services/cubetoolbox/.one-click.env
```

#### Step 2: Install additional compute nodes

Prepare the same release bundle and `.env` on each compute node, set the first node's private IP (keeping the cluster ID and log backend identical), and run `install-compute.sh`:

```dotenv
# .env
ONE_CLICK_CONTROL_PLANE_IP=10.0.0.10
ONE_CLICK_ENABLE_OBSERVABILITY=1
CUBE_OBSERVABILITY_CLUSTER_ID=cube-prod
CUBE_LOGS_BACKEND=loki
```

```bash
sudo ./install-compute.sh
```

`install-compute.sh` automatically sets the compute role, **installs only the local OTel Collector**, and derives the Prometheus (`:9092`) and selected log-backend (`:3100` or `:9200`) endpoints from `ONE_CLICK_CONTROL_PLANE_IP`.

#### Step 3: Enable or disable in an existing one-click deployment

Keep maintaining the original `.env` in your installation directory (**do not** overwrite it with `env.example` or edit `/usr/local/services/cubetoolbox/.one-click.env` directly):

1. Add the observability variables to `.env` on the first node and run upgrade:

```bash
sudo ./install.sh --mode=upgrade --yes
```

2. After verifying the first node, update `.env` on each compute node and run upgrade:

```bash
sudo ./install-compute.sh --mode=upgrade --yes
```

> On upgrade, a default `ONE_CLICK_ENABLE_OBSERVABILITY=0` copied from `env.example` will not turn off an already-enabled stack. To explicitly disable observability, run `sudo env ONE_CLICK_ENABLE_OBSERVABILITY=0 ./install.sh --mode=upgrade --yes` (or `./install-compute.sh` on compute nodes).

#### Optional: Online installation (`online-install.sh`)

You can forward the same environment variables to `online-install.sh` (for external auth tokens or other secrets, prefer downloading the release and storing values in a mode-`0600` `.env` instead of shell history):

```bash
# First all-in-one node
GRAFANA_ADMIN_PASSWORD="$(openssl rand -hex 16)"
echo "Grafana admin password: ${GRAFANA_ADMIN_PASSWORD}"
curl -fsSL https://raw.githubusercontent.com/tencentcloud/CubeSandbox/master/deploy/one-click/online-install.sh \
  | sudo env ONE_CLICK_ENABLE_OBSERVABILITY=1 \
      CUBE_OBSERVABILITY_CLUSTER_ID=cube-prod \
      CUBE_LOGS_BACKEND=loki \
      CUBE_GRAFANA_ADMIN_PASSWORD="${GRAFANA_ADMIN_PASSWORD}" \
      bash

# Additional compute node
curl -fsSL https://raw.githubusercontent.com/tencentcloud/CubeSandbox/master/deploy/one-click/online-install.sh \
  | sudo env ONE_CLICK_DEPLOY_ROLE=compute \
      ONE_CLICK_CONTROL_PLANE_IP=10.0.0.10 \
      ONE_CLICK_ENABLE_OBSERVABILITY=1 \
      CUBE_OBSERVABILITY_CLUSTER_ID=cube-prod \
      CUBE_LOGS_BACKEND=loki \
      bash
```

---

### Kubernetes Helm Deployment

Append `observability.*` values to your normal Helm install command (using your existing `runtime-values.yaml` containing database/Redis credentials and node placement).

#### Bundled in-cluster backend (quick start)

```bash
helm upgrade --install cube ./deploy/kubernetes/chart \
  -n cube-system --create-namespace \
  -f /path/to/runtime-values.yaml \
  --set observability.enabled=true \
  --set observability.clusterId=k8s-prod \
  --set observability.logs.enabled=true \
  --set observability.logs.backend=loki
```

::: warning Upgrading from earlier releases
`observability.logs.enabled` now defaults to `false`. Existing Helm releases that rely on bundled Loki/Elasticsearch or log collection must pass `--set observability.logs.enabled=true` when upgrading: leaving it at `false` removes the Loki/ES Deployment and Collector log pipelines, and PVCs created by earlier chart versions do not yet carry `helm.sh/resource-policy: keep` (only PVCs rendered by this chart do), so upgrade with `logs.enabled=true` first or annotate existing PVCs before disabling logs.
:::

- **Retrieve the Grafana password:** the chart generates a release-scoped random Secret and reuses it across upgrades (in production, prefer `observability.backend.grafana.existingSecret`):

```bash
kubectl get secret -n cube-system \
  -l app.kubernetes.io/component=grafana-admin \
  -o jsonpath='{.items[0].data.admin-password}' | base64 --decode; echo
```

- **Use Elasticsearch instead of Loki:** change `--set observability.logs.backend=loki` to `--set observability.logs.backend=elasticsearch`.
- **Component metrics (on by default):** the control-plane `component-otelcol` DaemonSet (`placement.controlPlane`) scrapes the Pod targets in `observability.metrics.components.targets` (default: `master`, `templatecenter`, `api`, `ops`) on its own node, plus CubeProxy when `cubeProxy.metrics.enabled=true` and `cubeProxy.metrics.listen` is non-loopback (e.g. `0.0.0.0:18082` or `:18082`), while `node-otelcol` scrapes Cubelet `/v1/metrics`, Cubestor (`127.0.0.1:19092`, when enabled), and CubeEgress (`127.0.0.1:9091` when `cubeNode.hostNetwork=true`; the same-node `cube-node` Pod's dedicated `egress-metrics` port `:19091` bound to `status.podIP` via Kubernetes Pod service discovery when `cubeNode.hostNetwork=false`). Turn it off with `--set observability.metrics.components.enabled=false`.
- **Collect component logs (optional):** add `--set observability.logs.enabled=true --set observability.logs.components.enabled=true`. `component-otelcol` (scheduled via `placement.controlPlane`) tails control-plane containers (`cube-master`, `cube-api`, `cube-ops`, `cube-templatecenter`, `cube-proxy`) under `/var/log/pods`, and `node-otelcol` tails the `cubelet` container and node-side component log files (`cubelet`, `cube-egress`, `cubestord`, `CubeShim`, `CubeVmm`, `cubecow`, `rcow`, `template`) on compute nodes, all starting from file end. Verify component logs do not contain plaintext secrets before enabling.
- **Control-plane log output:** control-plane components emit business logs to `stdout`/`stderr` by default (`controlPlane.logs.console.enabled=true`), so they are visible via `kubectl logs` and collected from `/var/log/pods/<namespace>_*_*/<container>/*.log` (bounded by kubelet CRI rotation). External log shippers should keep `controlPlane.logs.console.enabled=true` and collect control-plane logs from `/var/log/pods` while collecting compute-node component log files from `hostPaths.dataLog` (default `/data/log`) plus compute-node container logs (`cubelet`, `cube-egress`, `cubestord`) from `/var/log/pods`, and sandbox stdout/stderr from `<hostPaths.dataCubelet>/log/<sandbox-id>/` (default `/data/cubelet/log/<sandbox-id>/`). Review namespace Pod-log RBAC in shared clusters, or set `controlPlane.logs.console.enabled=false` to disable `stdout`/`kubectl logs` output and write container-local files (`emptyDir` for CubeMaster/CubeTemplateCenter and container filesystem for CubeAPI/CubeOps — **not** host `/data/log`; only `cubeProxy.logs.hostPath` is retained for backward compatibility with legacy external log shippers).
- **Collect traces (optional):** add `--set observability.traces.enabled=true` (deploys in-cluster Tempo unless `observability.traces.otlpEndpoint` is set, and rolls CubeAPI, CubeMaster, CubeTemplateCenter, CubeProxy, and cube-node Pods once). See [Distributed Tracing](./tracing.md) for sampling, guest spans, external receivers, and direct-export overrides.
- All bundled monitoring Pods include readiness and liveness probes. Bundled Prometheus loads the 13 built-in alerting rules (`CubeObservability/prometheus/alerts.yml`) and forwards alerts to the bundled Alertmanager (`:9093`, also wired into Grafana **Alerting**) by default. Set `observability.alerts.webhookUrl` for instant webhook notifications, `observability.alerts.alertmanagerUrl` to use an existing external Alertmanager (which skips the bundled instance), or `observability.alerts.prometheusRule.enabled=true` for Prometheus Operator (`kube-prometheus-stack`).

#### Common Helm Values

| Value | Default | Meaning |
| --- | --- | --- |
| `observability.enabled` | `false` | Observability master switch (opt-in; when `true`, metrics are on by default) |
| `observability.logs.enabled` | `false` | Opt-in log collection and bundled log backend (Loki/ES) |
| `observability.clusterId` | `cubesandbox` | Cluster label written to metrics and logs |
| `observability.backend.enabled` | `true` | Deploy in-cluster Prometheus, Grafana, and (when `logs.enabled=true`) the selected log backend |
| `observability.otelCollector.scrapeInterval` | `15s` | Cubelet resource-metrics and component-metrics scrape interval (must not be shorter than the fixed `10s` timeout; `cubesandbox-network` stays fixed at `30s`) |
| `observability.otelCollector.cubeletMetricsTarget` | `""` | Discovers the local Cubelet Pod by default; a static endpoint can be specified |
| `observability.otelCollector.stateHostPath` | `/var/lib/cube-sandbox/otelcol-k8s` | Per-node persistent directory for offsets, queues, and WAL |
| `observability.metrics.otlpEndpoint` / `remoteWriteUrl` | `""` | External metrics OTLP/HTTP or Remote Write URL (choose one) |
| `observability.logs.backend` | `loki` | Log backend: `loki` or `elasticsearch` |
| `observability.logs.otlpEndpoint` / `esEndpoint` | `""` | External Loki OTLP or Elasticsearch URL (choose one) |
| `observability.metrics.components.enabled` | `true` | Scrape component `/metrics` through the `component-otelcol` DaemonSet (`placement.controlPlane`) |
| `observability.metrics.components.targets` | `master`, `templatecenter`, `api`, `ops` | List of `{component, portName}` control-plane Pod targets scraped by `component-otelcol` (CubeProxy is added automatically when `cubeProxy.metrics.enabled=true` on a non-loopback address) |
| `observability.logs.components.enabled` | `false` | Collect component logs (`component-otelcol` for control-plane containers and `node-otelcol` for compute-node components under `/data/log`; requires `observability.logs.enabled=true`) |
| `controlPlane.logs.console.enabled` | `true` | Emit control-plane business logs to `stdout`/`stderr` for `kubectl logs` and `/var/log/pods` collection; `false` writes container-local files (`emptyDir`/container FS, not host `/data/log`; only `cubeProxy.logs.hostPath` is retained for backward compatibility) |
| `observability.alerts.enabled` | `true` | Load the 13 built-in Prometheus alerting rules into bundled Prometheus |
| `observability.alerts.webhookUrl` | `""` | Optional HTTP(S) webhook URL for bundled Alertmanager notifications (ignored when `alertmanagerUrl` is set) |
| `observability.alerts.alertmanagerConfig` | `""` | Optional full `alertmanager.yml` YAML override for bundled Alertmanager |
| `observability.alerts.alertmanagerUrl` | `""` | Optional external Alertmanager URL (`http://` or `https://`); skips bundled Alertmanager when set |
| `observability.backend.alertmanager.enabled` | `true` | Deploy bundled Alertmanager (`:9093`, wired into Prometheus and Grafana) when `alertmanagerUrl` is empty |
| `observability.alerts.prometheusRule.enabled` | `false` | Render a `monitoring.coreos.com/v1` `PrometheusRule` CRD (with optional `prometheusRule.labels`) for external Prometheus Operator / `kube-prometheus-stack` |
| `observability.alerts.extraRules` | `[]` | Additional Prometheus rule groups appended to bundled Prometheus and `PrometheusRule` |
| `observability.traces.enabled` | `false` | Export component traces through the Collectors (rolls CubeAPI, CubeMaster, CubeTemplateCenter, CubeProxy, and cube-node Pods once) |
| `observability.traces.guest.enabled` | `false` | Also pull `cube-agent` spans from newly started sandboxes; requires `observability.traces.enabled=true` |
| `observability.traces.proxy.enabled` | `true` | Automatically wire CubeProxy data-plane tracing (`:4318/v1/traces`) when `observability.traces.enabled=true`; set to `false` to opt CubeProxy out independently |
| `observability.traces.sampleRatio` | `""` | Optional root sample ratio in `[0, 1]` (e.g. `"0.1"`); empty keeps full sampling (`parentbased_always_on`) |
| `observability.traces.otlpEndpoint` | `""` | External OTLP/gRPC trace receiver; leave empty for in-cluster Tempo (setting it skips bundled Tempo) |
| `observability.{metrics,logs,traces}.auth.existingSecret` | `""` | Secret holding external backend `Authorization` and `X-Scope-OrgID` tenant headers |
| `observability.backend.<component>.persistence.*` | `enabled: true` | PVC settings (`storageClassName`, `existingClaim`, `size`) for bundled backends |
| `observability.backend.grafana.existingSecret` | `""` | Externally managed Grafana admin Secret (`admin-user` / `admin-password`) |

---

### Connecting to External Backends (with Authentication)

If you already operate Prometheus / VictoriaMetrics / Loki / Elasticsearch or a managed observability platform, **deploy only the node Collector** and forward telemetry externally.

::: warning Mutual Exclusivity & Security
- Configure at most one metrics destination (OTLP/HTTP **or** Remote Write) and one log destination (Loki OTLP **or** Elasticsearch).
- Auth variables configure Collector/Grafana client headers only; they do not enable server-side auth on bundled backends.
- HTTPS endpoints validate certificates against the system/container CA. Mount a trusted CA for private CAs rather than disabling TLS verification.
:::

#### Option A: one-click / systemd with external backends

Setting explicit external endpoints causes `ONE_CLICK_OBSERVABILITY_ROLE=auto` to skip local backends and install only the node Collector:

```dotenv
ONE_CLICK_ENABLE_OBSERVABILITY=1
ONE_CLICK_OBSERVABILITY_ROLE=auto
CUBE_OBSERVABILITY_CLUSTER_ID=cube-prod
CUBE_LOGS_BACKEND=loki

# External endpoints (OTLP base URLs without /v1/metrics or /v1/logs)
CUBE_METRICS_OTLP_HTTP_ENDPOINT=https://prometheus.example.com/api/v1/otlp
CUBE_LOGS_OTLP_HTTP_ENDPOINT=https://loki.example.com/otlp

# Optional auth (*_AUTHORIZATION = full header, *_TOKEN = bare token; do not set both)
CUBE_METRICS_AUTHORIZATION='Bearer <metrics-token>'
CUBE_METRICS_TENANT_ID=cube-prod
CUBE_LOGS_AUTHORIZATION='Bearer <logs-token>'
CUBE_LOGS_TENANT_ID=cube-prod
```

- For external **Elasticsearch**, set `CUBE_LOGS_BACKEND=elasticsearch`, `CUBE_LOGS_ES_ENDPOINT=https://es.example.com:9200` (optionally `CUBE_LOGS_ES_INDEX`), and either `CUBE_LOGS_ES_API_KEY` or paired `CUBE_LOGS_ES_USER` / `CUBE_LOGS_ES_PASSWORD`.
- For Prometheus **Remote Write**, replace `CUBE_METRICS_OTLP_HTTP_ENDPOINT` with `CUBE_METRICS_REMOTE_WRITE_URL`.

#### Option B: Kubernetes Helm with external backends

1. Disable the in-cluster backend and pass external endpoints:

```bash
helm upgrade --install cube ./deploy/kubernetes/chart \
  -n cube-system --create-namespace \
  -f /path/to/runtime-values.yaml \
  --set observability.enabled=true \
  --set observability.backend.enabled=false \
  --set observability.clusterId=k8s-prod \
  --set observability.metrics.otlpEndpoint="https://prometheus.example.com/api/v1/otlp" \
  --set observability.logs.enabled=true \
  --set observability.logs.backend=loki \
  --set observability.logs.otlpEndpoint="https://loki.example.com/otlp"
```

2. For authenticated external backends, create a Secret via your cluster's secret-management workflow (storing the complete `Authorization` header such as `Bearer ...` or `ApiKey ...`; avoid passing secrets via `--set`):

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: cube-observability-auth
  namespace: cube-system
type: Opaque
stringData:
  metrics-authorization: "Bearer <metrics-token>"
  metrics-tenant-id: "cube-prod"
  logs-authorization: "Bearer <logs-token>"
  logs-tenant-id: "cube-prod"
```

Reference it in `runtime-values.yaml` (set `tenantIdKey` to `""` or omit it if `X-Scope-OrgID` is not required):

```yaml
observability:
  metrics:
    auth:
      existingSecret: cube-observability-auth
      authorizationKey: metrics-authorization
      tenantIdKey: metrics-tenant-id
  logs:
    auth:
      existingSecret: cube-observability-auth
      authorizationKey: logs-authorization
      tenantIdKey: logs-tenant-id
```

---

### Standalone Installation (Optional)

To install observability without touching CubeMaster or Cubelet services, invoke the standalone script directly:

```bash
# 1. Full-stack node (backend + local Collector); use 'backend' instead of 'all' for a backend-only host.
#    Prometheus binds private CUBE_SANDBOX_NODE_IP:9092 automatically (or 127.0.0.1:9092 if unset/public); override via CUBE_PROMETHEUS_LISTEN_ADDRESS if needed.
sudo env \
  CUBE_OBSERVABILITY_CLUSTER_ID=cube-prod \
  CUBE_LOGS_ENABLED=1 \
  CUBE_LOGS_BACKEND=loki \
  CUBE_GRAFANA_ADMIN_PASSWORD='<random-password-at-least-16-chars>' \
  ./deploy/one-click/observability/install.sh all

# 2. Additional CVM / bare-metal compute nodes (Collector only, Loki example).
#    Set ONE_CLICK_DEPLOY_ROLE=compute when the node has no .one-click.env;
#    otherwise the role defaults to control and CubeMaster/CubeTemplateCenter
#    unit files on the node are scraped as component targets.
sudo env \
  ONE_CLICK_DEPLOY_ROLE=compute \
  CUBE_OBSERVABILITY_CLUSTER_ID=cube-prod \
  CUBE_METRICS_OTLP_HTTP_ENDPOINT=http://10.0.0.10:9092/api/v1/otlp \
  CUBE_LOGS_OTLP_HTTP_ENDPOINT=http://10.0.0.10:3100/otlp \
  ./deploy/one-click/observability/install.sh cvm

#    For Elasticsearch, replace the logs env var above with:
#    CUBE_LOGS_BACKEND=elasticsearch CUBE_LOGS_ES_ENDPOINT=http://10.0.0.10:9200

# 3. Uninstall standalone components (data directories are retained)
sudo ./deploy/one-click/observability/install.sh uninstall all
```

---

## Verification and Grafana Dashboards

### Health Checks

#### one-click / systemd

```bash
# Check full-stack / backend node
sudo /usr/local/services/cubetoolbox/observability/install.sh status

# Check Collector on a compute node
sudo systemctl --no-pager --full status cube-sandbox-otelcol.service
sudo journalctl -u cube-sandbox-otelcol.service -n 100 --no-pager

# Probe backend health endpoints
curl -fsS http://127.0.0.1:9092/-/ready
curl -fsS http://127.0.0.1:3100/ready
# Component scrape status (1 = up) for CubeMaster :8089, CubeTemplateCenter :8090, CubeProxy :18082
curl -fsS -G http://127.0.0.1:9092/api/v1/query --data-urlencode 'query=up{job="cubesandbox-components"}'
# For Elasticsearch:
# curl -fsS 'http://127.0.0.1:9200/cubesandbox-logs*/_count'
```

#### Kubernetes Helm

```bash
kubectl -n cube-system rollout status statefulset -l app.kubernetes.io/instance=cube,app.kubernetes.io/component=node-otelcol
# Present when observability.metrics.components, logs.components, or traces is enabled
kubectl -n cube-system rollout status daemonset/cube-component-otelcol
```

### Pre-Provisioned Grafana Dashboards

Open `http://<backend-node-ip>:3001` (or access Grafana via Kubernetes Service / port-forward). Bundled Grafana automatically loads **five metrics dashboards and one logs dashboard**, plus the traces dashboard when traces are on:

| Dashboard File | Purpose | Primary Scope |
| --- | --- | --- |
| `cubesandbox-cluster.json` | Cluster capacity, sandbox creation QPS/latency, active nodes, quarantined sandboxes, and sandbox CPU/memory totals | `cluster` |
| `cubesandbox-node.json` | Host CPU/load/memory/disk, Cubelet running/quarantined sandboxes, and node sandbox CPU/memory totals | `cluster` → `node` |
| `cubesandbox-sandbox.json` | Single-sandbox Host Sandbox & Guest Workload CPU, throttle, memory, and memory failure metrics | `cluster` → `node` → `sandbox_id` → `container_id` |
| `cubesandbox-components.json` | Component health, CubeMaster scheduling, Cubelet runtime/GC/image pulls, CubeAPI request rate/latency, CubeOps nodes and warehouse jobs, TemplateCenter builds, CubeProxy traffic/latency/route cache, CubeEgress and Cubestor ops, and OTel Collector self-metrics | `cluster` → `node` → `component` |
| `cubesandbox-network.json` | CubeVS traffic, drops, sessions, and SNAT port occupancy | `cluster` → `node` → `sandbox_ip` / `snat_ip` |
| `cubesandbox-logs.json` (Loki) or `cubesandbox-logs-elasticsearch.json` (ES) | Sandbox stdout/stderr volume & log explorer, plus a **Component logs** row (provisioned when logs are enabled) | Unified UID `cubesandbox-logs` |
| `cubesandbox-traces.json` | Span rate, error rate, and P95 server-span duration per service from span metrics; recent traces and traces for a sandbox ID from Tempo | `cluster` → `service`, `sandbox_id` text box |

::: tip Reading the Dashboards
- Metrics selectors cascade from `cluster → node → sandbox_id → container_id` across the streamlined Cluster, Sandbox, Network, and Component dashboards.
- CPU rates are expressed in cores; memory limits are sums of exported finite limits, not physical host capacity.
- Host Sandbox and Guest Workload use different accounting boundaries and **must not be added together**; missing data is not zero.
- Network metrics are on `cubesandbox-network`, keyed by `sandbox_ip` rather than `sandbox_id`. See [Network Metrics](./network-metrics.md).
- Loki indexes only low-cardinality labels (`service_name`, `cubesandbox_cluster_id`, `host_name`) and keeps `cubesandbox_sandbox_id` and `log_iostream` as structured metadata to avoid high-cardinality streams.
:::

### Common Queries and Alert Expressions

#### Log Query Examples

- **Loki (LogQL):**

```text
# All sandbox stderr
{service_name="cubesandbox-sandbox"} | log_iostream="stderr"

# Error-like lines from a specific sandbox
{service_name="cubesandbox-sandbox"}
  | cubesandbox_sandbox_id="<sandbox-id>"
  |~ "(?i)error|fatal|panic"
```

- **Elasticsearch (Lucene):**

```text
# All sandbox stderr
service_name:"cubesandbox-sandbox" AND log_iostream:"stderr"

# Specific sandbox
cubesandbox_sandbox_id:"<sandbox-id>"
```

#### Built-in Alerting Rules & Alertmanager

Bundled Prometheus loads 13 baseline alerting rules (`CubeObservability/prometheus/alerts.yml`) and deploys a lightweight bundled Alertmanager (`:9093`, wired into Grafana as an Alertmanager datasource) by default—covering component/node availability (including missing push telemetry), CubeAPI/scheduler/CubeProxy/TemplateCenter error rates and latency, SNAT port usage/failures, host sandbox memory failures, and OTel Collector export errors:

- **Inspect alerts & create silences:** open Grafana **Alerting** (no separate Alertmanager port exposure needed) or `http://<prometheus-host>:9092/alerts`.
- **one-click — receive webhook notifications or reuse an external Alertmanager:**
  - Set `CUBE_ALERT_WEBHOOK_URL=https://hooks.example.com/cube` in `.env` (or `CUBE_ALERTMANAGER_CONFIG_FILE=/path/to/alertmanager.yml` for full routing) and re-run the installer.
  - Or set `CUBE_ALERTMANAGER_URL=http://<alertmanager-host>:9093` to forward to an existing Alertmanager (the bundled instance is skipped automatically). Set `CUBE_ALERTS_ENABLED=0` to disable built-in rules (custom `*.yml` files in `/etc/cube-sandbox/prometheus/rules/` still load) or `CUBE_ALERTMANAGER_ENABLED=0` to disable bundled Alertmanager.
- **Helm — webhook, external Alertmanager, or `kube-prometheus-stack`:**

```bash
# Send notifications from bundled Alertmanager to a webhook
helm upgrade cube ./deploy/kubernetes/chart --reuse-values \
  --set observability.alerts.webhookUrl=https://hooks.example.com/cube

# Or forward to an existing Alertmanager (skips bundled Alertmanager)
helm upgrade cube ./deploy/kubernetes/chart --reuse-values \
  --set observability.alerts.alertmanagerUrl=http://alertmanager.monitoring:9093

# Or render a PrometheusRule CRD for an external Prometheus Operator
helm upgrade cube ./deploy/kubernetes/chart --reuse-values \
  --set observability.alerts.prometheusRule.enabled=true \
  --set observability.alerts.prometheusRule.labels.release=kube-prometheus-stack
```

#### Suggested Alert Expressions (PromQL)

Bundled Prometheus loads the 13 built-in cluster/component alerting rules (`CubeObservability/prometheus/alerts.yml`) and forwards them to Alertmanager by default; use the PromQL expressions below as additional per-sandbox starting points (use `for: 5m` for CPU, throttling, memory ratio, and missing-sample checks; alert immediately on memory-limit failures; ratio queries apply only to sandboxes with finite limits):

```promql
# Sandbox CPU usage above 80% of a finite limit
100 * rate(cubesandbox_host_sandbox_cpu_usage_seconds_total[5m])
  / clamp_min(cubesandbox_host_sandbox_cpu_limit_cores, 0.001) > 80

# CPU throttled periods above 20%
100 * rate(cubesandbox_host_sandbox_cpu_throttled_periods_total[5m])
  / clamp_min(rate(cubesandbox_host_sandbox_cpu_periods_total[5m]), 0.001) > 20

# Sandbox non-reclaimable memory (anon) above 85% of a finite limit
# (use anon rather than memory_current_bytes to avoid false alerts from reclaimable host page cache)
100 * cubesandbox_host_sandbox_memory_anon_bytes
  / clamp_min(cubesandbox_host_sandbox_memory_limit_bytes, 1) > 85

# Any memory-limit failure in the last 5 minutes
increase(cubesandbox_host_sandbox_memory_failures_total[5m]) > 0

# Active sandbox exists without a fresh resource sample
cubesandbox_node_sandbox_count - cubesandbox_node_sandbox_available_count > 0
```

---

## Advanced Configuration and Operations Reference

### Core Environment Variables (one-click / systemd)

one-click users can uncomment settings in the `Observability` section of `deploy/one-click/env.example` (Helm uses `observability.*` values and does not read these variables):

| Category | Variable | Default | Meaning |
| --- | --- | --- | --- |
| **Core** | `ONE_CLICK_ENABLE_OBSERVABILITY` | `0` | Observability master switch (`1` enables metrics by default; logs remain opt-in) |
| | `CUBE_LOGS_ENABLED` | `0` | Opt-in log collection and bundled log backend (`1` to enable) |
| | `CUBE_PROMETHEUS_LISTEN_ADDRESS` | `<private-node-ip>:9092` (else `127.0.0.1:9092`) | Prometheus listen address (binds private `CUBE_SANDBOX_NODE_IP:9092` by default so compute nodes can push over the VPC, or `127.0.0.1:9092` when unset/public; local Grafana & OTel Collector follow it automatically — restrict `:9092` via security group or `CUBE_PROMETHEUS_WEB_CONFIG_FILE` + `CUBE_METRICS_AUTHORIZATION`) |
| | `ONE_CLICK_OBSERVABILITY_ROLE` | `auto` | Role override: `auto`, `all`, `backend`, or `cvm` |
| | `CUBE_OBSERVABILITY_CLUSTER_ID` | `cubesandbox` | Cluster label written to metrics and logs |
| | `CUBE_SANDBOX_NODE_IP` | auto-detected | Node label and first-node IP |
| | `CUBE_LOGS_BACKEND` | `loki` | Log backend: `loki` or `elasticsearch` |
| **Metrics export** | `CUBE_METRICS_OTLP_HTTP_ENDPOINT` | auto-derived | External Prometheus OTLP/HTTP base URL (omit `/v1/metrics`) |
| | `CUBE_METRICS_REMOTE_WRITE_URL` | empty | External Prometheus Remote Write URL (alternative to OTLP) |
| | `CUBE_METRICS_AUTHORIZATION` / `CUBE_METRICS_REMOTE_WRITE_TOKEN` | empty | Metrics auth (complete header or bare token; choose one) |
| | `CUBE_METRICS_TENANT_ID` | empty | Metrics `X-Scope-OrgID` header |
| **Logs export** | `CUBE_LOGS_OTLP_HTTP_ENDPOINT` | auto-derived | External Loki OTLP/HTTP base URL (omit `/v1/logs`) |
| | `CUBE_LOGS_ES_ENDPOINT` / `CUBE_LOGS_ES_INDEX` | auto-derived / `cubesandbox-logs` | Elasticsearch endpoint and index name (alternative to OTLP) |
| | `CUBE_LOGS_AUTHORIZATION` / `CUBE_LOGS_TOKEN` | empty | Loki auth (complete header or bare token; choose one) |
| | `CUBE_LOGS_TENANT_ID` | empty | Logs `X-Scope-OrgID` header |
| | `CUBE_LOGS_ES_API_KEY` | empty | ES API key (alternative to Basic Auth) |
| | `CUBE_LOGS_ES_USER` / `CUBE_LOGS_ES_PASSWORD` | empty | ES Basic Auth credentials (both required) |
| | `CUBE_LOGS_ES_TLS_INSECURE_SKIP_VERIFY` | `false` | Skip ES TLS verification (temporary diagnostics only) |
| **Collection tuning** | `CUBE_LOGS_SANDBOX_ID` | `*` | systemd only: restrict log collection to a single sandbox ID |
| | `CUBE_LOGS_FILE_START_AT` | `beginning` | systemd only: initial file read position (`beginning` or `end`) |
| **Components** | `CUBE_METRICS_COMPONENTS_ENABLED` | `1` | Scrape `/metrics` of control-plane components on `control` nodes (`ONE_CLICK_DEPLOY_ROLE=control`; skipped on `compute` nodes; `1`/`0`, also accepts `true`/`false`) |
| | `CUBE_LOGS_COMPONENTS_ENABLED` | `0` | Ship new lines of `/data/log/<component>/*.log` (`1`/`0`; also accepts `true`/`false`) |
| **Alerts** | `CUBE_ALERTS_ENABLED` | `1` | Load the built-in Prometheus alerting rules into `/etc/cube-sandbox/prometheus/rules/cubesandbox-alerts.yml` (custom `*.yml` files in the same directory still load when `0`; `1`/`0`, also accepts `true`/`false`) |
| | `CUBE_ALERTMANAGER_ENABLED` | `1` | Deploy bundled Alertmanager (`127.0.0.1:9093`, wired into Prometheus and Grafana) when `CUBE_ALERTMANAGER_URL` is unset |
| | `CUBE_ALERT_WEBHOOK_URL` | empty | Optional HTTP(S) webhook URL for bundled Alertmanager notifications |
| | `CUBE_ALERTMANAGER_CONFIG_FILE` | empty | Optional path to a custom `alertmanager.yml` file for bundled Alertmanager |
| | `CUBE_ALERTMANAGER_URL` | empty | Optional external Alertmanager URL (`http://` or `https://`); skips bundled Alertmanager when set |
| **Traces** | `CUBE_TRACES_ENABLED` | `0` | Export component traces through the local Collector (`1`/`0`); toggling restarts CubeAPI, CubeMaster, CubeTemplateCenter, CubeProxy, and Cubelet once |
| | `CUBE_TRACES_GUEST_ENABLED` | `0` | Also pull `cube-agent` spans from newly started sandboxes; requires `CUBE_TRACES_ENABLED=1` |
| | `CUBE_TRACES_PROXY_ENABLED` | `1` | Automatically wire CubeProxy data-plane tracing (`:4318/v1/traces`) when `CUBE_TRACES_ENABLED=1`; set to `0` to opt CubeProxy out independently |
| | `CUBE_TRACES_OTLP_ENDPOINT` | empty | External OTLP/gRPC receiver; leave empty to use bundled Tempo (setting an address skips deploying bundled Tempo) |
| | `CUBE_TRACES_AUTHORIZATION` / `CUBE_TRACES_TOKEN` | empty | Optional `Authorization` header (full value or Bearer token, choose one) for external trace receivers and `CUBE_GRAFANA_TEMPO_URL` |
| | `CUBE_TRACES_TENANT_ID` | empty | Optional `X-Scope-OrgID` tenant header for external trace receivers and `CUBE_GRAFANA_TEMPO_URL` |
| **Storage & sizing** | `CUBE_PROMETHEUS_RETENTION_TIME` / `CUBE_PROMETHEUS_RETENTION_SIZE` | `15d` / `40GB` | Bundled Prometheus retention duration and size cap |
| | `CUBE_LOKI_RETENTION_PERIOD` | `15d` | Bundled Loki retention duration |
| | `CUBE_TEMPO_RETENTION_PERIOD` | `15d` | Bundled Tempo retention duration |
| | `CUBE_ES_HEAP_SIZE` | `1g` | Bundled Elasticsearch JVM heap size (keep below 50% of available RAM) |
| | `CUBE_GRAFANA_ADMIN_PASSWORD` | auto-generated (32 chars); explicit 16+ chars | Bundled Grafana admin password (persisted in `/etc/cube-sandbox/grafana/admin_password` and reused on upgrades) |

> Bundled Grafana provisioning reuses these metrics/log credentials automatically. Running `grafana/install.sh dashboards` imports or updates datasources and dashboards by UID in an existing Grafana instance.

### Previewing Rendered Collector Configuration

**Never hand-edit** the installed `/etc/cube-sandbox/otelcol/otelcol.yaml` or Kubernetes ConfigMap—reinstalling regenerates them. To inspect the full configuration generated from your current settings without installing:

```bash
# systemd: render Collector YAML using current environment variables
./deploy/one-click/observability/install.sh render cvm

# Kubernetes Helm: preview rendered manifests (render-only placeholders are for local rendering only)
helm template cube ./deploy/kubernetes/chart \
  --set observability.enabled=true \
  --set-string mysql.password=render-only \
  --set-string mysql.rootPassword=render-only \
  --set-string redis.password=render-only \
  -s templates/observability.yaml
```

### Default Runtime Settings and Semantic Fields

| Setting | Built-in Defaults & Guidance |
| --- | --- |
| **Scrape interval / timeout** | Resource, host, and component metrics: `15s / 10s` on both systemd and Helm (`observability.otelCollector.scrapeInterval`, must not be shorter than `10s`). Network metrics: fixed `30s / 10s` on both |
| **Memory limiter & batching** | Collector `memory_limiter` fixed at `256MiB` (Helm Pod request/limit `128Mi / 512Mi`); batch size `1024`, timeout `2s` (systemd) / `5s` (Helm) |
| **Queues & reliability** | OTLP uses a disk-backed queue (`1000`, `file_storage`) with continuous retry; Remote Write uses a WAL; Elasticsearch uses an in-memory queue (`1000`, `10` consumers, up to `5` retries—sustained outages can drop logs) |
| **Retention** | Bundled Prometheus and Loki default to `15d`; configure Elasticsearch ILM separately when using Elasticsearch |
| **Semantic log fields** | Sandbox logs include `service_name=cubesandbox-sandbox`, `cubesandbox_log_source=sandbox-init`, `cubesandbox_cluster_id`, `host_name`, `cubesandbox_sandbox_id`, `log_iostream` (`stdout`/`stderr`), and `log_file_path`; component logs use `service_name=cubesandbox-<component>`, `cubesandbox_log_source=component`, and `cubesandbox_component_name=<component>` |

### Extending Collection to Component Logs and Metrics

Both installers collect the component logs and metrics listed in [Collected Data and Pipelines](#collected-data-and-pipelines).

To add a new component `/metrics` target:
- Helm: add `{component, portName}` to `observability.metrics.components.targets` in `deploy/kubernetes/chart/values.yaml` (no template change needed). `component` is the Pod's `app.kubernetes.io/component` label and `portName` its named container port; the scraped series carry `component="cube-<component>"` (a leading `cube-` is not doubled), which is the value to pick in the dashboard and use in PromQL;
- one-click / systemd: add the target to `component_metrics_targets()` in `deploy/one-click/observability/otelcol/install.sh`;
- Grafana: the `component` dropdown in `cubesandbox-components.json` discovers scraped components dynamically from `up{job="cubesandbox-components"}` (only add custom panels in `CubeObservability/grafana/generate_dashboards.py` if the component exports non-Go domain metrics).

To add new component log sources, update the generators rather than runtime files:
- systemd: `write_otel_config()` in `deploy/one-click/observability/otelcol/install.sh`;
- Helm: Collector ConfigMap and volumes in `deploy/kubernetes/chart/templates/observability.yaml`, gated by an opt-in `values.yaml` flag.

Extension requirements:
- Dedicate one receiver and pipeline per component (e.g., `filelog/component_cubelet`, `logs/component_cubelet`), start at `end`, and preserve the original `Body` on parse errors without blocking other pipelines;
- Populate both OTel resource attributes and flat Elasticsearch fields (`service.name`/`service_name`, `cubesandbox.log.source`/`cubesandbox_log_source=component`, `cubesandbox.component.name`/`cubesandbox_component_name`), indexing only stable low-cardinality labels while keeping IDs in structured metadata;
- Mount only required host directories read-only (never the host root), and apply `redaction`/`transform` processors to strip credentials or sensitive headers;
- Keep generators, bilingual docs, dashboards, and `otelcol validate` tests in sync.

For deep-dive Collector pipeline internals and data contracts, see [CubeObservability and OTel Collector Design](../dev/sandbox-otel-recommendation.md).
