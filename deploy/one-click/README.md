# Cube Sandbox One-Click

This directory is used to build and deliver the single-machine one-click release package for `cube-sandbox`.

## Directory Overview

- `build-release-bundle-builder.sh`: Recommended entry point. Compiles the components needed by one-click inside a builder image, then continues the release package assembly on the host machine.
- `build-vm-assets.sh`: Builds `containerd-shim-cube-rs`, `cube-runtime`, guest image (with `cube-init` as `/sbin/init`), and independent `cube-agent.ext4`; collects the guest kernel.
- `build-guest-image.sh`: Builds guest OS image with lightweight `cube-init` only (no baked-in agent).
- `build-agent-ext4.sh`: Builds independent `cube-agent/cube-agent.ext4` (+ `version`) for virtio-pmem1.
- `build-release-bundle.sh`: Low-level packaging entry point. Consumes either the source tree or `ONE_CLICK_*_BIN` pre-built artifacts, assembles `sandbox-package`, and produces the final release package.
- `config-cube.toml`: Default one-click runtime configuration template.
- `support/`: `docker compose` templates for MySQL/Redis/MinIO, installed to `/usr/local/services/cubetoolbox/support/` on the target machine; `support/bin/mkcert` is the bundled mkcert binary.
- `cubeproxy/`: Compose template, `global.conf` template, and CoreDNS template for `cube proxy`.
- `webui/`: Nginx runtime files for the dashboard, installed to `/usr/local/services/cubetoolbox/webui/` on the target machine.
- `install.sh`: Entry point for installing and starting the control node on the target machine (defaults to all-in-one mode).
- `install-compute.sh`: Entry point for installing a compute node on the target machine.
- `down.sh`: Stops the services and dependencies installed by one-click.
- `smoke.sh`: Runs basic health checks.
- `env.example`: Target-machine environment variable template.
- `build.env.example`: Build-machine environment variable template for assembling the release bundle.
- `lib/common.sh`: Common shell utility functions.
- `scripts/one-click/`: Validation and maintenance helpers used by the systemd-managed deployment after installation.
- `terraform/tencentcloud/`: Terraform deployer for a **clustered** CubeSandbox on Tencent Cloud (TKE control plane + CVM compute nodes). `create.sh` is the entry point; `destroy.sh` tears everything down. These files are shipped both at the release-bundle top level and inside `sandbox-package` (see "Tencent Cloud Cluster Deployment").

## Lifecycle prerequisites (control and compute hosts)

CubeMaster handles lifecycle transitions, Cubelet observes node traffic, and Proxy sends wake requests directly to Master. There is no mode switch. Before installing or upgrading, select a Proxy image built for the same release using `CUBE_SANDBOX_CUBE_PROXY_IMAGE` (prefer a digest) on control hosts and provision the files below. Both systemd and pidfile starts require them; the installer does not generate shared fallback tokens. For a TKE control plane with CVM compute hosts, follow the separate Secret and per-node provisioning instructions in [`terraform/tencentcloud/env.example`](terraform/tencentcloud/env.example).

Keep Proxy registration and a reachable `CUBE_PROXY_ADMIN_URL`: Master calls `/admin/backend_cache/delete` after resume. Provision **the same `CUBE_PROXY_ADMIN_TOKEN`** in `cubemaster.env` and `cube-proxy.env`. For upgrades, migrate the previous `CUBE_ADMIN_TOKEN` there (or rotate both ends while drained) and remove it from shared environments. Restrict the admin listener to the trusted control plane.

Provision `/etc/cubesandbox/lifecycle` on control hosts as root, mode `0700`. Role files must be regular root-owned files, mode `0400` or `0600`, containing one literal `KEY=VALUE` per line. Do not shell-quote values or use variable expansion. Generate a high-entropy token (32–256 URL-safe alphanumeric, `_` or `-` characters; 32 random bytes encoded as hex works). Never copy these files into bundles, shared `.env` files or logs. Do not print resolved Compose configuration or container environments. Compute-only hosts do not need lifecycle credential files.

| File | Required settings |
|---|---|
| `cubemaster.env` (control only) | `CUBE_PROXY_ADMIN_TOKEN=<route-cache purge token>`. |
| `cube-proxy.env` (control only) | `CUBE_PROXY_ADMIN_TOKEN=<same purge token>` and `CUBE_IDLE_MASTER_ADDR=<fixed reachable Master host:port>` with a host reachable through `common.http_bind` and the actual `common.http_port` from the installed `CubeMaster/conf.yaml` (e.g. `127.0.0.1:8089` on the same host with the default port; no scheme/path). |

**Cutover requires one executor and a drained cluster.** Back up state and policies; fence new lifecycle writes and ingress wake requests. Stop accepting new work on every legacy CLM, drain accepted pauses, deletes and resumes and verify none can restart. Do not proceed if anything is uncertain. Reconcile imported policies, snapshots and node bindings; keep unknown sandboxes ineligible for automatic reclamation. After draining, stop and disable all old units and remove their containers, including stopped replicas. When replacing an old installation, pass `ONE_CLICK_CONFIRM_LIFECYCLE_DRAINED=1` to the installer for this invocation only, after verifying all replicas are drained. Its checks cover local processes, containers and systemd units only; verify other hosts and orchestrators separately. Verify explicit actions and authorized wake work, unauthorized wake is denied and state agrees before restoring traffic. Isolate Master HTTP from sandbox/public networks and protect bearer credentials in transit.

**Verify mapped ingress before enabling idle reclamation.** On a quiet canary, confirm that same-node and cross-node requests to mapped TCP ports advance the activity timestamp and that unmapped traffic and known egress replies do not. A host probe that hits a mapped TCP port also renews the timer; use a different probe path if it should not keep the sandbox alive. No extra packet mark or firewall rule is required.

Same-node Proxy may still forward to unmapped ports, but only mapped TCP ingress renews the idle timer.

**Rollback:** fence writes and traffic again, disable node candidates, new wake and the paused scan, drain in-flight actions and reconcile snapshots, policies, bindings and routes. Preserve a conservative idle window when last activity is unknown. Rolling back requires restoring a compatible previous release and its configuration on every host, not changing an environment setting. Restore the previous executor only after the new executors are stopped and the state is reconciled.

## Root Makefile Targets (agent-independent pmem)

From the repository root, these targets build via the unified builder image (`make builder-image` first if needed):

```bash
make cube-init          # guest PID1 binary → _output/bin/cube-init (alias: guest-init)
make agent-ext4         # independent plane file → _output/cube-agent/{cube-agent.ext4,version}
                        # (alias: cube-agent-ext4)
make pmem-assets        # cube-init + agent-ext4
make help               # list all root targets
```

For the full runtime layout (shim + guest image + agent.ext4 + kernel), use `./build-vm-assets.sh` or the release-bundle entry points below.

## Supported Operating Systems

- Build / deployment host: Linux is recommended. macOS is supported for the Tencent Cloud Terraform deployer (`terraform/tencentcloud/create.sh` and `destroy.sh`), including the default macOS Bash 3.2 environment.
- Windows: native `cmd.exe` / PowerShell execution is not supported. Use WSL2 (Ubuntu or another Linux distribution) when running the shell scripts from Windows.
- Target machines: the one-click runtime expects Linux with systemd and Docker/containerd support. The Tencent Cloud Terraform deployer creates Linux CVMs/TKE resources and configures them through SSH.

## Build Inputs

The required fixed kernel artifact is the ordinary guest kernel `vmlinux`. A PVM guest kernel can also be packaged as `vmlinux-pvm`:

- `vmlinux`
- `vmlinux-pvm` (optional)

By default they are placed under `assets/kernel-artifacts/`, but can be overridden via environment variables:

```bash
export ONE_CLICK_CUBE_KERNEL_VMLINUX=/abs/path/to/vmlinux
export ONE_CLICK_CUBE_KERNEL_PVM_VMLINUX=/abs/path/to/vmlinux-pvm
```

Kernel multi-version inventory (content-addressed):

- On install, `vmlinux-bm` / `vmlinux-pvm` are each inventoried under `component_versions/cube-kernel-scf/sha256-<12 hex>/`
- Each inventory dir contains: `vmlinux-bm|pvm`, `vmlinux` symlink, `variant` (`bm`/`pvm`), and `version` (`sha256:<64 hex>` for shim)
- `KERNEL_TAG` / `PVM_KERNEL_TAG` are **not** inventory directory names; `release-manifest` `kernel.version` / `pvm_version` also record content short hashes
- Ensure maps the digest from Master identity onto that short key

The installed runtime still uses `cube-kernel-scf/vmlinux` as the active guest kernel path. The package stores `vmlinux-bm` and keeps `vmlinux` as a symlink: by default it points to `vmlinux-bm`; if the target machine sets `CUBE_PVM_ENABLE=1` during installation, the installer points it to `vmlinux-pvm`. `CUBE_PVM_ENABLE` is an installer toggle: on upgrades, `CUBE_PVM_ENABLE=0|1 ./install.sh` or the key appearing in the bundle `.env` always wins (even for `0`, the default), while a full `cp env.example .env` resets it to `0`.

The guest image no longer depends on a local zip file. By default it is generated locally from `deploy/guest-image/Dockerfile` during the one-click release package build. Common override parameters:

```bash
export ONE_CLICK_GUEST_IMAGE_DOCKERFILE=/abs/path/to/cube-sandbox/deploy/guest-image/Dockerfile
# Optional; defaults to the directory containing the Dockerfile
export ONE_CLICK_GUEST_IMAGE_CONTEXT_DIR=/abs/path/to/cube-sandbox/deploy/guest-image
# Optional; defaults to cube-sandbox-guest-image:one-click
export ONE_CLICK_GUEST_IMAGE_REF=cube-sandbox-guest-image:one-click
# Optional; defaults to the current repository revision
export ONE_CLICK_GUEST_IMAGE_VERSION=custom-guest-image-version
# Optional; reuse a prebuilt cube-guest-image-*.tar.gz (same layout as the
# Release / docker asset). When set, local docker/mkfs rebuild is skipped.
export ONE_CLICK_GUEST_IMAGE_TAR=/abs/path/to/cube-guest-image-amd64.tar.gz
```

## Building the Release Package

It is recommended to copy the build environment template first:

```bash
cd deploy/one-click
cp build.env.example build.env
```

Run the following from the repository root on the host machine (recommended):

```bash
./deploy/one-click/build-release-bundle-builder.sh
```

To embed a default `envd` binary into the packaged `cubemastercli`, prepare the binary on the build host and pass `ENVD_LOCAL_PATH` to the recommended builder entry point:

```bash
ENVD_LOCAL_PATH=/abs/path/to/envd \
./deploy/one-click/build-release-bundle-builder.sh
```

When this variable is set, the host wrapper copies the file into `deploy/one-click/.work/envd`; the builder container then builds `cubemastercli` with that file embedded. If `ENVD_LOCAL_PATH` is omitted, the packaged `cubemastercli` does not include a default `envd`, and template builds that opt in to envd injection must pass `--envd-path` at runtime.

This entry point will:

- Compile `cubemaster`, `cubemastercli`, `templatecenter`, `cubelet`, `cubecli`, `cube-api`, `cube-agent`, `containerd-shim-cube-rs`, and `cube-runtime` inside a container using the root-level builder image. The network runtime is embedded in `cubelet` and no standalone network runtime binary is built.
- Run `go mod download` for `CubeMaster`, `CubeTemplateCenter`, and `Cubelet` inside the builder. The first build will fetch Go modules online; subsequent builds reuse the module cache under the builder's HOME directory.
- Place the pre-built artifacts in `deploy/one-click/.work/prebuilt/`.
- Return to the host machine and call `build-release-bundle.sh` to build the WebUI static assets, continue with guest image generation, and finish final packaging.

If the build machine already has a complete toolchain, or you want to specify `ONE_CLICK_*_BIN` manually, you can invoke the low-level entry point directly:

```bash
./deploy/one-click/build-release-bundle.sh
```

Regardless of which entry point is used, `CubeMaster` / `Cubelet` no longer depend on the `vendor/` directory in the repository; dependencies are resolved at build time via Go modules.

The WebUI build runs on the build machine during final packaging and requires `npm`. The target machine does not build a WebUI image; it mounts the packaged `webui/dist` directory into a standard nginx container. To reuse an already built dashboard, set:

```bash
export ONE_CLICK_WEB_DIST_DIR=/abs/path/to/web/dist
```

### Go Modules Dependency Download

- `go mod download` is executed the first time `CubeMaster` and `Cubelet` are built.
- The build machine must be able to reach the relevant module sources. If you are behind a private network, configure `GOPROXY`, `GOPRIVATE`, and private repository credentials in advance.
- The recommended entry point persists the builder HOME to a host-side cache directory, so subsequent builds on the same machine typically do not require a full re-download.
- `cubelog` is still referenced as a local module via `../pkgs/CubeLog` and is not downloaded from a remote source.

On success, the following file will be generated:

```bash
deploy/one-click/dist/cube-sandbox-one-click-<version>.tar.gz
```

The release package contains:

- `sandbox-package.tar.gz`
- `release-manifest.json`
- `CubeAPI/bin/cube-api`
- `containerd-shim-cube-rs`, `cube-runtime`
- Locally built `cube-image/cube-guest-image-cpu.img` (with `cube-init` as `/sbin/init`)
- Independent `cube-agent/cube-agent.ext4` (+ `cube-agent/version`)
- `cubeproxy/` directory and its build context
- `support/` directory and its compose templates
- `webui/` directory, its compose template, nginx configuration, and built `web/dist` assets
- `cube-kernel-scf.zip` packaged on the fly from the ordinary/PVM guest kernel artifacts
- `install.sh` / `install-compute.sh` / `down.sh` / `smoke.sh` ready to run on the target machine

During installation, the top-level `release-manifest.json` is copied to:

```bash
/usr/local/services/cubetoolbox/release-manifest.json
```

When `VERSION.txt` declares `manifest=release-manifest.json`, `install.sh`
validates that the manifest is present and parseable before it starts replacing
the existing installation.

## Configuration Mapping

One-click does not create an extra global `configs/` layer on the target machine; instead, files are placed directly into each component's native configuration paths:

- `configs/single-node/cubemaster.yaml` → `CubeMaster/conf.yaml`
  - `cubelet_conf.default_timeout_insec`: cluster default sandbox idle TTL when the client omits `timeout`; unset or `<= 0` means **no cluster-wide idle timeout** (shipped default `-1`). See [lifecycle — Operational Notes](../../docs/guide/lifecycle.md#cluster-default-idle-timeout-default_timeout_insec).
- `Cubelet/config/` → `Cubelet/config/`
- `Cubelet/dynamicconf/` → `Cubelet/dynamicconf/`
- `CUBE_L7_MARK_{HTTP,HTTPS,MASK}` (env) → `/etc/cubeegress/l7-marks.conf` — the L7 egress skb->mark values shared by Cubelet's embedded network runtime eBPF dataplane (which stamps `skb->mark`) and the `cube-egress-iptables-init` TPROXY rules (which match it). Both read the same file, and both validate the values (`HTTP != HTTPS`, bits confined to the mask). See `env.example` for the shipped defaults and how to override them.
- `CubeAPI/bin/cube-api` → `/usr/local/services/cubetoolbox/CubeAPI/bin/cube-api`
- `support/` → `/usr/local/services/cubetoolbox/support/`
- `cubeproxy/` → `/usr/local/services/cubetoolbox/cubeproxy/`
- `webui/` → `/usr/local/services/cubetoolbox/webui/`

`Cubelet` reads `dynamicconf/conf.yaml` with the sandbox DNS settings selected at installation. Its embedded network runtime reads the network plugin configuration from `Cubelet/config/config.toml` directly. `cube-api` and `cubeops` read environment variables from `.one-click.env` on startup. CubeOps warehouse knobs are `CUBE_OPS_WAREHOUSE_*` (timeouts, GitHub/CNB allow-lists and tokens) plus `CUBE_OPS_S3_*`; by default the warehouse reuses the volume MinIO/S3 connection with a dedicated `cube-ops` bucket, so no extra S3 setup is needed. `CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO` controls the cluster default `paused_resource_release_ratio` seeded on fresh installs (empty = auto: `1` when `ONE_CLICK_ENABLE_CUBESTOR=1` or `ONE_CLICK_ENABLE_JFS=1`, `0` otherwise; upgrades from older releases preserve `0` unless explicitly overridden in `.env` or process environment). There is no CubeOps YAML file in the one-click layout. `cube-api` listens on `0.0.0.0:3000` by default and forwards to the local `cubemaster`. MySQL/Redis are always deployed to `/usr/local/services/cubetoolbox/support` and run in Docker containers managed by dedicated systemd services on the target machine. `cube proxy` is always deployed to `/usr/local/services/cubetoolbox/cubeproxy`, built locally from the bundled build context, and managed by systemd. WebUI is deployed to `/usr/local/services/cubetoolbox/webui`, listens on `12088` by default, serves the packaged `webui/dist` directory through a standard nginx container, and proxies `/cubeapi` to CubeAPI through Docker `host-gateway` under systemd management.

For COS/OBS endpoints that require virtual-hosted addressing, set
`CUBE_S3_ADDRESSING_STYLE=virtual` in `.env`. CubeMaster and CubeTemplateCenter use
the shared setting. CubeOps inherits it unless `CUBE_OPS_S3_ADDRESSING_STYLE`
has a non-empty value after trimming whitespace. `virtual` requires an
external DNS endpoint that supports bucket subdomains; the installer rejects
bundled MinIO and IP endpoints before stopping services.

Both keys accept `auto`, `path`, or `virtual` and default to unset. Assign a
literal mode with one `KEY=VALUE` per line, optionally prefixed by `export`. The installer
saves the keys that are set to `.one-click.env`. On upgrades, `.env` takes
precedence over the installer environment, and an explicit empty value
clears a previous setting. Omitted keys retain their previous runtime value.
An empty `CUBE_OPS_S3_ADDRESSING_STYLE` inherits the shared style.
The existing upgrade merge requires `python3`. The warehouse keeps its separate
`cube-ops` bucket. The addressing style does not configure the S3 volume
plugin or S3lvol. Their connection settings still come from `CUBE_S3_*`.

### OpenTelemetry tracing (optional)

Tracing is off by default. Configure it **before install** by setting
`OTEL_EXPORTER_OTLP_ENDPOINT` in `.env` and (re-)running `install.sh` — it
applies to both a fresh install and an upgrade.

You can instead set `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`. If both are set,
the traces-specific address takes precedence. Both values must be empty to
disable tracing.

The receiver is an externally supplied OTLP/**gRPC** receiver — an OpenTelemetry
Collector or a Tempo OTLP/gRPC receiver. The value is
`http://<receiver-host>:<OTLP-gRPC-port>` for plaintext, where `receiver-host`
and `OTLP-gRPC-port` are the receiver's actual IP or DNS name and gRPC listener
port. Use the receiver's OTLP/gRPC address, not a Grafana/Tempo query URL. For
example:

```bash
OTEL_EXPORTER_OTLP_ENDPOINT=http://10.0.0.5:4317
```

Spans come from the sandbox lifecycle services — CubeAPI, CubeMaster,
CubeTemplateCenter, Cubelet, and the CubeShim that Cubelet launches. Each exports
under its own service name (`cube-api`, `cubemaster`, `cubetemplatecenter`,
`cubelet`, `cube-shim`), so do **not** set a shared `OTEL_SERVICE_NAME`.

The installer persists the endpoint into `.one-click.env`, which every unit loads
via `EnvironmentFile`; re-running install picks up the new value for CubeAPI,
CubeMaster, CubeTemplateCenter, and Cubelet, so their request spans for existing
sandboxes are exported.

The CubeShim is the exception: it is a separate process Cubelet launches per
sandbox and inherits Cubelet's environment only when a new shim process starts,
so an already-running shim keeps its previous setting and only CubeShim spans
wait on a new sandbox being started.

Because both endpoints are toggle-style keys, to turn tracing back off set
`OTEL_EXPORTER_OTLP_ENDPOINT=` and `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=`
(both empty) in `.env` and re-run `install.sh` — avoid overwriting your existing
`.env` with `cp env.example .env`, which resets all optional switches back to
their defaults.

One-click never installs a collector.

To inspect a trace, look it up in your tracing backend by trace ID, or with
TraceQL, e.g.

```traceql
{ resource.service.name = "cubelet" && name = "cubelet.sandbox.pause" }
```

For the traced workflows and how to read a trace, see
[Distributed Tracing](../../docs/guide/tracing.md).

## Target Machine Installation

After copying `cube-sandbox-one-click-<version>.tar.gz` to the target machine:

```bash
tar -xzf cube-sandbox-one-click-<version>.tar.gz
cd cube-sandbox-one-click-<version>
cp env.example .env
sudo ./install.sh
```

### Online Install and Optional Components

`online-install.sh` is only the delivery wrapper for the one-click release. It
downloads and extracts the bundle, then executes the same bundled `install.sh`;
it is not a separate deployment topology. For a piped install, pass optional
component switches through the process environment, matching bundled MinIO:

```bash
# Control node: keep bundled MinIO enabled and enable the full observability stack
curl -fsSL https://raw.githubusercontent.com/tencentcloud/CubeSandbox/master/deploy/one-click/online-install.sh \
  | sudo env \
      CUBE_SANDBOX_MINIO_ENABLED=1 \
      ONE_CLICK_ENABLE_OBSERVABILITY=1 \
      bash

# Compute node: never installs MinIO; installs only OTel Collector
curl -fsSL https://raw.githubusercontent.com/tencentcloud/CubeSandbox/master/deploy/one-click/online-install.sh \
  | sudo env \
      ONE_CLICK_DEPLOY_ROLE=compute \
      ONE_CLICK_CONTROL_PLANE_IP=10.0.0.10 \
      ONE_CLICK_ENABLE_OBSERVABILITY=1 \
      bash
```

`CUBE_SANDBOX_MINIO_ENABLED` and `ONE_CLICK_ENABLE_OBSERVABILITY` are desired
state switches persisted to `.one-click.env`. Prometheus, Loki, and
Elasticsearch endpoint variables configure destinations but do not enable
monitoring on their own. For
extracted local installs, edit the switch directly in `.env`; for piped online
installs, pass it through `sudo env` as shown above. The node Collector only
collects Cubelet sandbox resource metrics, network metrics, and
`stdout`/`stderr` logs from
`/data/cubelet/log/<sandbox-id>/{stdout,stderr}`.

Select the log backend with `CUBE_LOGS_BACKEND=loki|elasticsearch`. Loki is the
current and forward-looking default; choose Elasticsearch for an existing ES
platform or richer full-text search. The installer activates one log backend
at a time and does not duplicate logs by default.
See the [observability guide](../../docs/guide/observability.md) for component
versions, Collector configuration, external backends, and operations.

The one-click installation path is fixed at `/usr/local/services/cubetoolbox`.

New one-click installations are managed by systemd only:

- control node: `cube-sandbox-control.target`
- compute node: `cube-sandbox-compute.target`

The installer copies the unit files into `/etc/systemd/system/` and runs `enable --now` for the selected role automatically. Legacy shell up/down scripts are kept only as a short-term upgrade bridge for older pre-systemd installs and are not part of the runtime interface for new installations.

Common commands:

```bash
sudo ./smoke.sh
sudo ./down.sh
```

After a control-node installation, open the dashboard at:

```bash
http://<target-host>:12088
```

### Platform global egress policy

CubeOps uses these settings to seed a policy **only when the database has none**.
It still validates boolean settings on every startup.
In `.env`, `CUBE_OPS_GLOBAL_EGRESS_DENY_OUT_ENABLED=false` leaves deny rules
off. Leave `CUBE_OPS_GLOBAL_EGRESS_INITIAL_DENY_OUT` unset or empty for the 14
special-use IPv4 CIDRs, set it to `[]` for none, or supply a comma-separated
replacement list.

For example, add these settings to `.env` before the first install. Replace
the sample resolver, services and networks with your own. The custom denylist
**replaces all 14 defaults**. Leave deny rules off until you verify both lists.

```dotenv
CUBE_SANDBOX_DNS_SERVERS=10.0.0.53
CUBE_OPS_GLOBAL_EGRESS_DENY_OUT_ENABLED=false
CUBE_OPS_GLOBAL_EGRESS_INITIAL_DENY_OUT=10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,169.254.0.0/16
CUBE_OPS_GLOBAL_EGRESS_INITIAL_ALLOW_OUT=10.0.0.123:123:udp,10.0.0.80:443:tcp
```

`CUBE_OPS_GLOBAL_EGRESS_INITIAL_ALLOW_OUT` adds comma-separated grants for
**all sandboxes**, even with deny rules off. The installer merges and deduplicates
them with platform DNS grants and migrated operator CIDRs. Leave it unset or
empty for no extra grants. In this example, NTP (UDP 123), HTTPS (TCP 443)
and DNS (TCP/UDP 53) on their respective hosts take precedence over the deny
for `10.0.0.0/8`.

To pass DNS on the command line instead, omit `CUBE_SANDBOX_DNS_SERVERS` from `.env`:

```bash
CUBE_SANDBOX_DNS_SERVERS=183.60.83.19,183.60.82.98 bash install.sh
```

Choose resolvers reachable from your sandboxes. The installer checks `.env`
first, then the process environment, then the installed Cubelet's
`common.default_dns_servers` on upgrade, then the package defaults. It removes
duplicates in order and rejects empty entries, non-IP values and explicit
empty settings before stopping services. It writes the list to the staged
Cubelet YAML and records it in `.one-click.env`. The YAML remains authoritative
at runtime. Only IPv4 resolvers receive automatic global grants.

On a single host, use `--mode=upgrade` to preserve the previous configuration.
Before replacing `Cubelet/dynamicconf/conf.yaml`, the installer saves it under
`<install-root>/.backup/upgrade-<timestamp>/Cubelet/dynamicconf/conf.yaml`.
Before stopping services, the installer uses the bundled `cubeopscli` offline
to validate and copy legacy `common.operator_allow_out` IPv4 CIDRs into
`CUBE_OPS_GLOBAL_EGRESS_INITIAL_ALLOW_OUT` and adds only `:53:udp` and `:53:tcp`
for the selected IPv4 resolvers and any previous ones during migration.
Unused package defaults are not added. Invalid legacy CIDRs stop the upgrade.

On separate control and compute hosts, no rules are collected from compute
hosts. Review each host's backup and actual guest DNS, then merge the required
entries manually on the control host. Each grant now applies to every node,
not just the original host. For an existing policy, use the CLI
or CubeOps API: reinstalling or editing `.env` never changes the stored policy.
`--allow` and `--deny` each replace a whole list; repeat the flag for every
entry to keep, including DNS.

Check that the denylist covers sandbox hosts and control plane services.
Global grants override both global denies and sandbox policy. Matching traffic
bypasses CubeEgress L7 filtering, auditing and credential injection. Review
migrated ranges and keep only the grants needed for shared services such as
DNS, NTP and package repositories that every sandbox may access.
**We strongly recommend setting `deny_enabled=true` after reviewing both lists,
confirming node convergence and testing essential services.**

```bash
cubeopscli cluster global-egress get
cubeopscli cluster global-egress set --deny-enabled=true
cubeopscli cluster global-egress get
```

When [changing platform DNS](../../docs/guide/network-policy.md#changing-platform-dns),
allow TCP/UDP 53 globally for both old and new resolvers before updating
`common.default_dns_servers`. Rebuild memory snapshot templates that inherited
the old settings. Keep both sets of grants until the old templates are out of
use and no existing sandbox needs the old resolvers.

See [global egress policy](../../docs/guide/network-policy.md#platform-global-egress-policy) for a complete `policy.yaml` example, convergence checks and rollback. Before upgrading from `master`, review [custom DNS in existing sandboxes and HostPort reconnection after idle expiry](../../docs/guide/network-policy.md#upgrade-compatibility).

Before installation, you can explicitly set the current node's internal IP in `.env`. If not set, `install.sh` will attempt to auto-detect the IPv4 address of `eth0`:

```bash
# CUBE_SANDBOX_NODE_IP=10.0.0.10
```

If `CUBE_SANDBOX_NODE_IP` is explicitly set, the installation script will use that value directly; otherwise, the auto-detected node IP is persisted in the runtime environment and used to render `cube proxy` / DNS addresses.

### Cubestor

Fresh installs enable Cubestor by default: the installer initializes the shared volume and starts `cube-sandbox-cubestor.service` (set `ONE_CLICK_ENABLE_CUBESTOR=0` in `.env` to disable it).

Upgrades from v0.8 keep Cubestor disabled. To enable it afterward, run on the control node first, then on each compute node:

```bash
sudo /usr/local/services/cubetoolbox/scripts/cubestor/enable.sh
```

### CubeS3lvol stop/upgrade semantics

> **DEPRECATED (since v0.9.0, scheduled for removal in v1.0.0):**
> CubeS3lvol (`ONE_CLICK_ENABLE_S3LVOL=1`, `backend=s3`) is deprecated. Use
> JuiceFS (`ONE_CLICK_ENABLE_JFS=1`, `backend=jfs`) for cross-node snapshots and
> pause/resume. S3 Volume plugins and S3 artifact storage are unaffected.

CubeS3lvol (s3lvol) is a `Wants=` member of the `cube-sandbox-*` role target. It
is deliberately **not** `PartOf=` it (see the unit): stopping a role target does
not stop s3lvol, because a stop here is a full teardown and an upgrade must not
inherit one.

- **Stopping** (`down.sh`): `down.sh` stops the role target and then stops
  s3lvol explicitly. That goes through `cube-s3lvol-stop.sh`'s **conditional
  unload** — when the target process is alive it runs the full `rcow_stop.sh`
  (disconnect initiators -> flush/unload lvstore -> stop the target); when the
  target has already crashed it only clears target-side residue and **never
  disconnects the NVMf initiators**. `down.sh` only stops services, it does
  **not delete any data** (`/data/cubelet/rcow/wal_bdev.img` and the bstore
  metadata are kept); the next start recovers via attach/replay.
- **Upgrading** (`install.sh --mode=upgrade`): nothing to configure and nothing
  to remember between releases. The component is installed into a **versioned
  directory** (`CubeS3lvol-<version>/`) with the bare name `CubeS3lvol` as a
  symlink to it; the version just replaced is kept beside it and older ones are
  pruned.
  - **The first upgrade of an install from before this**, or of a target too old
    to describe its own on-disk formats, or one whose scripts predate the rename
    to `rcow_upgrade.sh`: the target is **stopped and started** — an
    interruption, for that one upgrade only. `install.sh` says why.
  - **Every upgrade after that** is done **in place**: the target is
    checkpointed online, killed outright, and the replacement rebuilds the same
    NQN/(subsys, nsid)/UUID grid, so the host reconnects to the same
    `/dev/nvmeXnY` and a sandbox's I/O only pauses (about 8s). The initiator is
    never disconnected and the lvstore never unloaded. Anything the checkpoint
    could not push is in the shared-memory write-back ring, not the disk WAL,
    and the replacement replays that ring. A node reboot loses records that
    have not reached S3. The pre-kill flush is skipped by default
    (`RCOW_HOT_FLUSH_MS=0`). Once the new process is serving, or has attached
    the lvstore, the script refuses to roll back onto the previous binary.
    This runs
    `cube-s3lvol-hot-upgrade.sh` **before** the rest of the install stops
    anything, because the prepare and the layout snapshot both need the running
    target and the S3 endpoint.
  - A swap that does not come back with the layout intact is **rolled back** to
    the previous version only when the new process never started serving and
    never attached the lvstore. After either of those, the script leaves the
    new build running. `install.sh` still finishes the rest and then exits
    non-zero. When a rollback did run, the node is complete but on the old
    s3lvol.
  - `wal_bdev.img` is **never overwritten** (created only on first install; its
    size fixes the journal/WAL layout), and the `RCOW_*` settings in
    `.one-click.env` are merged and kept across the upgrade.
- **If a stop is refused** — a live target the stop script will not touch — the
  unit ends stopped while the target keeps running and serving. Nothing was
  disconnected and the lvstore is still loaded, and the marker is kept, so the
  next upgrade picks the same target up and stops it in place: with no unit
  running there is none to be asked, and the upgrade drives that stop itself.
  `rcow_stop.sh` by hand is the **planned** stop instead — it disconnects the
  initiator and unloads the lvstore — so it is only for when that outage is what
  is wanted. The one refusal that asks for operator work is a marker naming a
  target this host cannot confirm: the stop script says so, and that marker has
  to be resolved before anything will start.
- **Enable/disable**: preferred `ONE_CLICK_ENABLE_S3LVOL=0|1 ./install.sh`
  (honored on upgrade as well). Or put only that key in the bundle `.env`
  and re-run `install.sh`. Do not `cp env.example .env` as a full copy
  before upgrade — that resets this switch to `0`. Hand-editing
  `.one-click.env` is no longer required. `systemctl enable/disable
  cube-sandbox-s3lvol.service` still works as a direct systemd toggle.
  `CUBE_PVM_ENABLE` follows the same rule: appearing in `.env` or the
  process environment always counts as an explicit choice (so a full
  `cp env.example .env` before an upgrade also resets it to `0`).
- **S3 backend**: when enabled, `install.sh` writes `/data/cubelet/s3.cfg`
  from `CUBE_S3_*` (bundled MinIO fill, or the operator's external store).
  s3lvol uses its own bucket (`CUBE_S3LVOL_BUCKET`, default `cube-s3lvol`)
  so it never shares prefixes with the volume plugin's `cube-volumes`.
  The supervisor idempotently creates that bucket with a stdlib SigV4
  tool — no awscli. A hand-written `s3.cfg` without the one-click sentinel
  is left alone. There is **no fallback** from the old `/data/cubelet/cos.cfg`;
  rename it and switch to the new field names.
- **Shared-memory sizing**: `RCOW_WRITEBACK_MB` controls the payload ring
  reserved in `/dev/shm` for the lvstore (default 4096 MiB, range 64–4096).
  `S3LVOL_WRITEBACK_TOTAL_MB` is the target-wide cap (default 8192 MiB).
  The installer persists both values and startup refuses before launching the
  target when tmpfs cannot reserve the requested ring.

### Digital Assistant Environment Variables

The Digital Assistant (AgentHub) uses MySQL through CubeOps to persist assistant instances, snapshots, templates, and operation history. In one-click deployments, `DATABASE_URL` is derived from `CUBE_SANDBOX_MYSQL_HOST`, `CUBE_SANDBOX_MYSQL_PORT`, `CUBE_SANDBOX_MYSQL_USER`, `CUBE_SANDBOX_MYSQL_PASSWORD`, and `CUBE_SANDBOX_MYSQL_DB` when it is not set explicitly — written urlencoded into `.one-click.env`, with the start scripts' fallback exporting the split fields for CubeOps to map directly:

```bash
# Optional; derived from CUBE_SANDBOX_MYSQL_* when omitted.
DATABASE_URL=mysql://cube:cube_pass@127.0.0.1:3306/cube_mvp
```

Before creating or reconfiguring OpenClaw-based digital assistants, configure the LLM API key (and provider, base URL, model) on the **AgentHub settings** page in the WebUI.

### Compute Node Installation

If the first machine has already been deployed as a combined control + compute node, the same release package can be reused on a second machine as a compute-only node:

```bash
tar -xzf cube-sandbox-one-click-<version>.tar.gz
cd cube-sandbox-one-click-<version>
cp env.example .env
```

Set at minimum the following in `.env`:

```bash
ONE_CLICK_DEPLOY_ROLE=compute
ONE_CLICK_CONTROL_PLANE_IP=10.0.0.10
```

If the control node runs bundled MinIO (or any S3 backend), copy `CUBE_S3_*` from
that node's runtime env file so the volume plugin reaches the same store:

```bash
# Run on the control node; paste the output into the compute node's .env
grep '^CUBE_S3_' /usr/local/services/cubetoolbox/.one-click.env
```

Compute nodes never deploy MinIO; they only consume `CUBE_S3_*`. These values are
optional but strongly recommended: if missing, the installer prints a prominent
warning and continues; the S3 volume plugin stays disabled until configured. Allow
TCP 9000 from compute to the control node when using bundled MinIO.

If you need to explicitly specify the compute node IP, or if the default NIC on the target machine is not `eth0`, also set:

```bash
CUBE_SANDBOX_NODE_IP=10.0.0.12
```

Then run:

```bash
sudo ./install-compute.sh
```

In compute node mode, the installer will:

- Install `Cubelet` with the embedded network runtime, `cube-shim`, `cube-image`, `cube-kernel-scf`, `cube-egress`, the required scripts, and `docker`.
- Start `cubelet`, and bring up `cube-egress` via `cube-sandbox-compute.target` (the transparent egress MITM proxy, run as a docker container, which enforces per-sandbox egress policy).
- Before `cube-egress` starts, pull the MITM root CA (cert + key) from the control node's `/cube/ca/<file>` endpoint so it matches the CA baked into templates — templates then trust the leaf certs the compute-node `cube-egress` signs.
- Point `Cubelet`'s `meta_server_endpoint` to `ONE_CLICK_CONTROL_PLANE_IP:3010` (CubeOps node-agent).
- Automatically register the node via the control node's `/internal/v1/node-agent` API.

Notes:

- All compute nodes must have `Cubelet` listening on the same gRPC port as configured on the control node (default `9999`).
- `CUBE_SANDBOX_NODE_IP` is used both as the one-click configuration value and as the `Cubelet` node registration IP.
- The control node must be able to reach port `9999/tcp` on all compute nodes; compute nodes must be able to reach port `8089/tcp` on the control node (and `9000/tcp` when using bundled MinIO as the S3 volume backend).

MySQL/Redis dependencies are deployed by default to:

```bash
/usr/local/services/cubetoolbox/support
```

During installation, runtime files are prepared in this directory and the following containers are managed individually by systemd:

- `mysql:8.0`
- `redis:7-alpine`
- `minio` (S3-compatible volume backend; explicit via `CUBE_SANDBOX_MINIO_ENABLED`, default on)

### External native Redis Cluster

Set `CUBE_EXTERNAL_REDIS_CLUSTER_NODES` to comma-separated `host:port` seed endpoints, set `CUBE_EXTERNAL_REDIS_DB=0`, and clear fixed standalone Redis and Sentinel settings. The deployment scripts connect to an existing Cluster. See the [configuration and migration guide](../../docs/guide/redis-cluster.md) for component settings, consistency limits, and rollout checks.

### Using an external MySQL / PostgreSQL / Redis

To point CubeSandbox at an existing MySQL, PostgreSQL, or Redis server instead
of the bundled local containers, set the following in `.env` before running
`install.sh` (see `env.example`). `CUBE_DATABASE_DRIVER` mirrors Helm
`database.driver`: `mysql` (default) or `postgres` (always external).

```bash
# External MySQL (default driver; any subset of the credential fields may be overridden)
# CUBE_DATABASE_DRIVER=mysql
CUBE_EXTERNAL_MYSQL_HOST=10.0.0.20
CUBE_EXTERNAL_MYSQL_PORT=3306
CUBE_EXTERNAL_MYSQL_USER=cube
CUBE_EXTERNAL_MYSQL_PASSWORD=cube_pass
CUBE_EXTERNAL_MYSQL_DB=cube_mvp

# External PostgreSQL (one-click never ships a local PostgreSQL)
# CUBE_DATABASE_DRIVER=postgres
# CUBE_EXTERNAL_POSTGRES_HOST=10.0.0.20
# CUBE_EXTERNAL_POSTGRES_PORT=5432
# CUBE_EXTERNAL_POSTGRES_USER=cube
# CUBE_EXTERNAL_POSTGRES_PASSWORD=cube_pass
# CUBE_EXTERNAL_POSTGRES_DB=cube_mvp

# External Redis
CUBE_EXTERNAL_REDIS_HOST=10.0.0.21
CUBE_EXTERNAL_REDIS_PORT=6379
CUBE_EXTERNAL_REDIS_PASSWORD=ceuhvu123
```

When `CUBE_EXTERNAL_MYSQL_HOST`, `CUBE_EXTERNAL_POSTGRES_HOST` (with
`CUBE_DATABASE_DRIVER=postgres`), and/or `CUBE_EXTERNAL_REDIS_HOST` is set,
`install.sh`:

- patches `instance_db_config` (`driver`, address, user, password, database) in
  both `CubeMaster/conf.yaml` and `CubeTemplateCenter/conf.yaml`;
- writes `DATABASE_URL` (`mysql://` or `postgresql://`) and `CUBE_PROXY_REDIS_*`
  to `.one-click.env` so every service consumes the external endpoint;
- masks the corresponding `cube-sandbox-mysql.service` / `cube-sandbox-redis.service`
  so the local container is never started; and
- makes `quickcheck.sh` and `up-support.sh` skip lifecycle management of the
  now-external dependency. (`down-support.sh` has no external-dep awareness and
  still issues a `docker compose down`, but this is a harmless no-op because the
  local containers were never started for the external dependency.)

The external database must already grant the configured user access to the
target database. CubeMaster and CubeTemplateCenter both open that database and
run embedded schema migrations on first start.

### Bundled MinIO vs the S3 volume plugin

`CUBE_SANDBOX_MINIO_*` only deploys the MinIO container. The S3 volume plugin
always reads `CUBE_S3_*` and writes `volume-s3.conf` from those values.

The bundled MinIO occupies two host ports (both overridable via environment
variables):

| Port | In container | Host mapping | Bind address |
| ---- | ------------ | ------------ | ------------ |
| S3 API | `9000` | `CUBE_SANDBOX_MINIO_API_PORT` (default `9000`) | `CUBE_SANDBOX_MINIO_API_BIND`, default `CUBE_SANDBOX_NODE_IP` (falls back to `127.0.0.1` when no node IP is detected) |
| Web console | `9001` | `CUBE_SANDBOX_MINIO_CONSOLE_PORT` (default `9001`) | always `127.0.0.1`, localhost only |

The S3 API is published on the node IP by default so compute-node Cubelets can
reach it directly. To keep S3 local-only, set
`CUBE_SANDBOX_MINIO_API_BIND=127.0.0.1` — at the cost of compute nodes losing
access to the bundled MinIO (use an external S3 store instead). The console
port is always bound to `127.0.0.1` and is never exposed.

On a control node with `CUBE_SANDBOX_MINIO_ENABLED=1` (default), `install.sh`
starts MinIO, generates a 24-character random password if you left it empty,
then **fills `CUBE_S3_*`** from that MinIO (`http://<node-ip>:9000`, the MinIO
user/password, path-style s3fs options) and persists both families in
`.one-click.env`. Do not set `CUBE_S3_ENDPOINT` yourself while MinIO is
enabled. A later upgrade may reload that filled local endpoint from
`.one-click.env`; that is expected and allowed. Only a different,
operator-supplied external store requires `CUBE_SANDBOX_MINIO_ENABLED=0`.

Other MinIO deployment parameters: default user `cubeminio`
(`CUBE_SANDBOX_MINIO_ROOT_USER`; the password must be at least 8 characters or
MinIO refuses to start), bucket `cube-volumes` (`CUBE_SANDBOX_MINIO_BUCKET`),
data volume `cube-sandbox-minio-data` (`CUBE_SANDBOX_MINIO_VOLUME`, mounted at
`/data`), container name `cube-sandbox-minio` (`CUBE_SANDBOX_MINIO_CONTAINER`),
and image `CUBE_SANDBOX_MINIO_IMAGE` (default selected by `MIRROR=cn|int`).
MinIO runs under `cube-sandbox-minio.service`; after startup, readiness is
verified via `curl http://<node-ip>:9000/minio/health/live` (a `200` response
means it is healthy).

Template artifacts and the CubeOps warehouse can use `CUBE_ARTIFACT_STORE_BACKEND=fs`
and `CUBE_OPS_STORE_BACKEND=fs` instead of MinIO (S3 volumes still need MinIO
or external S3).

To use an existing S3-compatible store instead, set
`CUBE_SANDBOX_MINIO_ENABLED=0` and `CUBE_S3_*` before `install.sh`:

```bash
CUBE_SANDBOX_MINIO_ENABLED=0
CUBE_S3_ENDPOINT=https://s3.example.com
CUBE_S3_ACCESS_KEY_ID=...
CUBE_S3_SECRET_ACCESS_KEY=...
CUBE_S3_BUCKET=cube-volumes
# CUBE_S3_REGION=us-east-1
# CUBE_S3_S3FS_EXTRA_OPTS=-ouse_path_request_style
```

Compute nodes never run MinIO. Copy the filled `CUBE_S3_*` values from the
control node's runtime env file into the compute `.env`:

```bash
# Run on the control node; paste the output into the compute node's .env
grep '^CUBE_S3_' /usr/local/services/cubetoolbox/.one-click.env
```

These values are optional but strongly recommended — if missing, the installer
warns and continues; the S3 volume plugin stays disabled until configured. Allow
TCP 9000 from compute to the control node if using bundled MinIO:

```bash
ONE_CLICK_DEPLOY_ROLE=compute
ONE_CLICK_CONTROL_PLANE_IP=10.0.0.10
CUBE_S3_ENDPOINT=http://10.0.0.10:9000
CUBE_S3_ACCESS_KEY_ID=cubeminio
CUBE_S3_SECRET_ACCESS_KEY=<from control .one-click.env>
CUBE_S3_BUCKET=cube-volumes
CUBE_S3_S3FS_EXTRA_OPTS=-ouse_path_request_style
```

The same endpoint is used for template distribution: when template artifacts are
stored in S3, CubeMaster gives Cubelet a presigned URL on the control node's
`CUBE_S3_ENDPOINT`, and Cubelet downloads from it directly. The compute node must
reach that endpoint and, for HTTPS, trust its certificate; proxy settings in
Cubelet's environment apply. Otherwise Cubelet falls back to downloading through
CubeMaster after a short timeout. To always download through CubeMaster, set
`CUBE_MASTER_ARTIFACT_DIRECT_DOWNLOAD_DISABLED=true` in the control node's
`.one-click.env` and restart `cube-sandbox-cubemaster`.

`cube proxy` and its DNS resolution are mandatory capabilities in one-click. The following two values in `.env` must remain `1`:

```bash
CUBE_PROXY_ENABLE=1
CUBE_PROXY_DNS_ENABLE=1
```

Other common parameters:

```bash
CUBE_PROXY_HTTPS_PORT=443
CUBE_PROXY_HTTP_PORT=80
CUBE_PROXY_GRPC_PORT=9090
CUBE_EGRESS_ADMIN_PORT=9091
# Deprecated: CUBE_PROXY_HOST_PORT is ignored; configure CUBE_PROXY_HTTP_PORT instead.
CUBE_PROXY_CERT_DIR=/usr/local/services/cubetoolbox/cubeproxy/certs
CUBE_PROXY_DNS_ANSWER_IP="${CUBE_SANDBOX_NODE_IP}"
WEB_UI_ENABLE=1
WEB_UI_IMAGE=cube-sandbox-image.tencentcloudcr.com/opensource/openresty:1.21.4.1-6-alpine-fat
WEB_UI_HOST_PORT=12088
WEB_UI_UPSTREAM=http://host.docker.internal:3010
CUBE_API_BIND=0.0.0.0:3000
CUBE_API_HEALTH_ADDR=127.0.0.1:3000
CUBE_API_SANDBOX_DOMAIN=cube.app
# CUBE_API_ALLOW_GET_HOST_PORT=false
```

`CUBE_API_ALLOW_GET_HOST_PORT` controls whether CubeAPI returns a sandbox's
`nodeIP:hostPort` (`GET /sandboxes/{id}/exposed-ports/{port}`, SDK
`get_exposed_port_endpoint`), which sandbox-to-sandbox access over host-port
mapping needs. It is off by default, so the lookup answers 403. It only hides the
address and is not a security boundary: the host port stays reachable for
anyone who can reach the node IP. See
[Sandbox-to-Sandbox Access](../../docs/guide/sandbox-to-sandbox.md). The
template line is commented, so copying `env.example` on upgrade keeps an
enabled deployment enabled; an uncommented `=false` in `.env` turns it off.

During installation, the following steps are performed:

- If `mkcert` is not already installed on the system, it is copied from the bundled `support/bin/mkcert` to `/usr/local/bin/mkcert`. Then `mkcert -install` is run on the host under `CUBE_PROXY_CERT_DIR` (default `/usr/local/services/cubetoolbox/cubeproxy/certs/`) to generate `cube.app+3.pem` and `cube.app+3-key.pem`.
- Runtime configuration and rendered files are prepared under `/usr/local/services/cubetoolbox/support/`, `cubeproxy/`, `coredns/`, and `webui/`.
- `cubeproxy/global.conf` is rendered using `CUBE_SANDBOX_NODE_IP`.
- `cube-sandbox-*.service|target|timer` unit files are installed under `/etc/systemd/system/`, and both host processes and Docker containers are managed uniformly by systemd.
- MySQL, Redis, cube proxy, WebUI, and CoreDNS still run in Docker, but their lifecycle is managed directly by dedicated systemd services instead of relying on runtime `docker compose up -d`.
- If `resolvectl` is available, one-click creates a dedicated dummy link (default `cube-dns0`) with a local address, binds CoreDNS to `169.254.254.53` on that link by default, and routes `cube.app` through the link without affecting the host's default public DNS path. If `resolvectl` is unavailable on the target machine, the installer falls back to `NetworkManager + dnsmasq`: it still creates the same dummy link, asks `dnsmasq` to additionally listen on `169.254.254.53`, takes `/etc/resolv.conf` ownership away from NetworkManager (`rc-manager=unmanaged`) and rewrites it to point at the same non-loopback IP. This keeps the host resolver symmetrical with the `systemd-resolved` path and avoids the Docker daemon's silent fallback to public DNS (`8.8.8.8`) that happens when `/etc/resolv.conf` contains only loopback nameservers — without it, every container on the host (including `docker build`'s `apk update` step) ends up using DNS servers that internal machines cannot reach. On hosts where NetworkManager initializes its `dnsmasq` plugin but never spawns the child process (for example bonded interfaces managed via `ifcfg` + `assume`), set `CUBE_PROXY_DNSMASQ_MODE=standalone` so the DNS scripts launch and own `dnsmasq` directly instead of relying on the NetworkManager plugin; the client-facing resolver layout (dummy link, listen addresses, entry IP) is otherwise identical.
- Host processes `cubemaster`, `cube-api`, and `cubelet` are started through systemd, and `quickcheck.sh` verifies both unit state and service health.
- A standard WebUI nginx container is started under `/usr/local/services/cubetoolbox/webui/`. It mounts `webui/dist` as read-only static content, publishes `WEB_UI_HOST_PORT` (`12088` by default), maps `host.docker.internal` to Docker `host-gateway`, and verifies `/health` through the nginx reverse proxy (served by CubeOps).

Stopping one-click will simultaneously stop MySQL/Redis under `/usr/local/services/cubetoolbox/support`, WebUI, `cube proxy` / `CoreDNS`, and the host processes `cubemaster` / `cube-api` / `cubelet`, and will roll back the host DNS routing configuration for `cube.app`.

After deployment, to point the E2B official SDK to the one-click node, set the following on the client side:

```bash
export E2B_API_URL=http://<target-host>:3000
export E2B_API_KEY=e2b_000000
```

## Pre-Installation Preflight Checklist

`install.sh` / `install-compute.sh` performs a one-time preflight check early in the startup process to ensure dependencies fail fast rather than partway through.

### Compute Role (`install-compute.sh`)

Required commands:

- `docker` (cube-egress runs as a docker container; the installer installs it automatically — this is a hard prerequisite, so in offline/air-gapped environments where automatic installation isn't possible, install Docker beforehand). Snap Docker is rejected: it cannot read `/usr/local/services` (`sudo snap remove docker`, then install docker-ce).
- `tar`
- `ss`
- `bash`
- `curl`
- `grep`
- `sed`
- `pgrep`
- `date`
- `openssl` (hard dependency of cube-egress-prepare.sh for generating the CubeEgress root CA; may be absent on minimal/cloud images such as OpenCloudOS 9 minimal — install with `dnf install -y openssl` or `apt-get install -y openssl`)

Conditional commands:

- If `ONE_CLICK_ENABLE_TENCENT_DOCKER_MIRROR=1` is enabled and `/etc/docker/daemon.json` already exists, `python3` is required.
- If the packaged `Cubelet/config/config.toml` enables `storage_backend = "cubecow"`, one-click also checks:
  `mkfs.ext4`, `mount`, `umount`, `losetup`
- If `ONE_CLICK_ENABLE_S3LVOL=1` and the package ships `CubeS3lvol/bin/s3lvol_tgt`, one-click also checks:
  `nvme` (nvme-cli), `python3`, `truncate`, remaining `s3lvol_tgt` shared libraries (`ldd`; OpenSSL is static), and (x86_64) `avx2` in `/proc/cpuinfo`. Release `s3lvol_tgt` is built for Haswell/AVX2, not the packager's native CPU. `install.sh` installs `nvme-cli` via the system package manager when `nvme` is missing. `python3` must be able to run `CubeS3lvol/scripts/rpc.py --help` (Python 3.8 is enough; the packaged launcher supplies the 3.9 `argparse` bits SPDK's client needs).

Recommended packages to satisfy the cubecow command set:

- Debian / Ubuntu: `e2fsprogs`, `util-linux`
- OpenCloudOS / RHEL / CentOS: `e2fsprogs`, `util-linux`

Example install commands:

```bash
# Debian / Ubuntu
sudo apt-get update
sudo apt-get install -y e2fsprogs util-linux

# OpenCloudOS / RHEL / CentOS
sudo dnf install -y e2fsprogs util-linux || \
sudo yum install -y e2fsprogs util-linux
```

Additional packages for `ONE_CLICK_ENABLE_S3LVOL=1` (libraries only; `nvme-cli` is installed by `install.sh`):

```bash
# Debian / Ubuntu
sudo apt-get install -y python3 libaio1 libnuma1 uuid-runtime

# OpenCloudOS / RHEL / CentOS
sudo dnf install -y python3 libaio libnuma libuuid || \
sudo yum install -y python3 libaio libnuma libuuid
```

### Control Role (`install.sh`, default)

Required commands:

- `docker` (snap Docker is rejected; install docker-ce / docker.io)
- `tar`
- `ss`
- `bash`
- `curl`
- `grep`
- `sed`
- `pgrep`
- `date`
- `ip`
- `awk`
- `openssl` (hard dependency of cube-egress-prepare.sh for generating the CubeEgress root CA; may be absent on minimal/cloud images such as OpenCloudOS 9 minimal — install with `dnf install -y openssl` or `apt-get install -y openssl`)

One-of-two commands:

- Certificate preparation: `mkcert` (bundled in the release package; auto-installed from the package if not present on the system).
- DNS split routing: `resolvectl`, or (for the default `networkmanager` dnsmasq fallback) `systemctl + NetworkManager`. The `standalone` dnsmasq mode (`CUBE_PROXY_DNSMASQ_MODE=standalone`) does not require a loaded/restartable `NetworkManager`.
- If `dnsmasq` is missing and either dnsmasq fallback path is taken (`networkmanager` or `standalone`), one of the following package managers is also required: `dnf` / `yum` / `apt-get`.

Conditional commands:

- If `ONE_CLICK_ENABLE_TENCENT_DOCKER_MIRROR=1` is enabled and `/etc/docker/daemon.json` already exists, `python3` is required.
- If the packaged `Cubelet/config/config.toml` enables `storage_backend = "cubecow"`, one-click also checks:
  `mkfs.ext4`, `mount`, `umount`, `losetup`
- If `ONE_CLICK_ENABLE_S3LVOL=1` and the package ships `CubeS3lvol/bin/s3lvol_tgt`, one-click also checks:
  `nvme` (nvme-cli), `python3`, `truncate`, remaining `s3lvol_tgt` shared libraries (`ldd`; OpenSSL is static), and (x86_64) `avx2` in `/proc/cpuinfo`. Release `s3lvol_tgt` is built for Haswell/AVX2, not the packager's native CPU. `install.sh` installs `nvme-cli` via the system package manager when `nvme` is missing. `python3` must be able to run `CubeS3lvol/scripts/rpc.py --help` (Python 3.8 is enough; the packaged launcher supplies the 3.9 `argparse` bits SPDK's client needs).

Recommended packages to satisfy the cubecow command set:

- Debian / Ubuntu: `e2fsprogs`, `util-linux`
- OpenCloudOS / RHEL / CentOS: `e2fsprogs`, `util-linux`

Example install commands:

```bash
# Debian / Ubuntu
sudo apt-get update
sudo apt-get install -y e2fsprogs util-linux

# OpenCloudOS / RHEL / CentOS
sudo dnf install -y e2fsprogs util-linux || \
sudo yum install -y e2fsprogs util-linux
```

Additional packages for `ONE_CLICK_ENABLE_S3LVOL=1` (libraries only; `nvme-cli` is installed by `install.sh`):

```bash
# Debian / Ubuntu
sudo apt-get install -y python3 libaio1 libnuma1 uuid-runtime

# OpenCloudOS / RHEL / CentOS
sudo dnf install -y python3 libaio libnuma libuuid || \
sudo yum install -y python3 libaio libnuma libuuid
```

## Prerequisites

> **Security**: All core services bind `0.0.0.0` by default. Before deploying on
> a machine reachable from untrusted networks, review the
> [Network Hardening Guide](../../docs/guide/network-hardening.md) for bind-address
> configuration, firewall rules, and credential rotation.

- The target machine requires `root` privileges.
- The target machine preferentially uses `systemd-resolved` / `resolvectl` for split DNS of `cube.app`. The current implementation creates a dedicated dummy link (default `cube-dns0`), assigns it a local `/32` address, binds CoreDNS to `169.254.254.53` on that link by default, and attaches that address plus `~cube.app` to the link. If that capability is unavailable, the installation script will fall back to `NetworkManager + dnsmasq`: the same dummy link is created and `dnsmasq` is configured (via `listen-address` / `bind-interfaces`) to listen on both `127.0.0.1` and `169.254.254.53`. `/etc/resolv.conf` is then written by the installer (NetworkManager runs with `rc-manager=unmanaged`) to point at `169.254.254.53`, so host applications and Docker containers see the same non-loopback resolver. When NetworkManager loads its `dnsmasq` plugin but never spawns the child (for example bonded interfaces managed via `ifcfg` + `assume`), set `CUBE_PROXY_DNSMASQ_MODE=standalone` in `.one-click.env` so the DNS scripts start and manage `dnsmasq` directly.
- The target machine pulls `mysql:8.0` and `redis:7-alpine` from the internet by default.
- The `mkcert` binary is bundled in the release package (`support/bin/mkcert`). If `mkcert` is not pre-installed on the system, it is automatically copied from the package to `/usr/local/bin/mkcert` — no internet download required.
- The S3 volume plugin (`{CubeMaster,Cubelet}/plugin/cube-volume-s3`) is a static Go binary with a built-in S3 client, compiled at pack time from `examples/volume/s3`. Control nodes need no S3 command line tool; nodes that mount volumes still need `s3fs`. Ship a prebuilt binary with `ONE_CLICK_VOLUME_S3_BIN`.
- TLS certificates and private keys for `cube proxy` are stored on the host under `CUBE_PROXY_CERT_DIR` and mounted read-only into the container via `docker compose`. After updating certificates, simply restart `cube-proxy` or reload nginx inside the container — no image rebuild required.
- The recommended entry point `build-release-bundle-builder.sh` requires the host machine to have `docker`, `make`, `tar`, `python3`, `truncate`, `ldd`, `mkfs.ext4`, and similar tools.
- The recommended entry point only runs component compilation inside the builder; guest image generation and final packaging are still performed on the host machine.
- If invoking the low-level entry point `build-release-bundle.sh` directly, the build machine must also have local toolchains such as `go`, `cargo`, and `make` installed, depending on the build mode.
- If using the low-level entry point directly or running the recommended entry point for the first time, the build machine must be able to download Go modules from the internet. Configure a usable `GOPROXY` in advance for restricted network environments.
- If the VM path is enabled, the target machine must still satisfy the runtime permission requirements for the Cubelet embedded network runtime, tap interfaces, routing, etc.

## Known Limitations

- If `vmlinux` is missing from `assets/kernel-artifacts/`, `build-vm-assets.sh` and `build-release-bundle.sh` will fail immediately. `vmlinux-pvm` is optional at build time, but installation with `CUBE_PVM_ENABLE=1` requires it to be present in the package. The installed `cube-kernel-scf/vmlinux` path is an active symlink to `vmlinux-bm` or `vmlinux-pvm`. The `cube-kernel-scf.zip` in the release package is generated automatically during the packaging phase.
- If the `deploy/guest-image/Dockerfile` build fails, or the build machine's `mkfs.ext4` does not support the `-d` flag, guest image generation will fail immediately.
- `cube-snapshot/spec.json` is not a mandatory artifact in the current first release of one-click. If absent, the related plugin degrades to a warning rather than blocking the basic startup.
- The default `NetworkManager + dnsmasq` fallback relies on NetworkManager to spawn the `dnsmasq` child. On hosts where NetworkManager initializes the plugin but never spawns it (for example bonded interfaces managed via `ifcfg` + `assume`), set `CUBE_PROXY_DNSMASQ_MODE=standalone` so the DNS scripts launch and manage `dnsmasq` themselves. Standalone mode does not require a restartable `NetworkManager`, but on hosts with no resolver manager at all you must ensure nothing else overwrites `/etc/resolv.conf` afterwards. In this mode `dnsmasq` runs as a bare child that systemd does not supervise, so if it later crashes nothing restarts it automatically; recover with `systemctl restart cube-sandbox-dns`.
- **Snap Docker is not supported.** Ubuntu Server's installer (Subiquity) offers Docker as a "Featured Snap" during OS setup; users who check that option — or later run `snap install docker` — end up with a sandboxed Docker daemon that cannot access paths outside its AppArmor confinement (e.g. `/usr/local/services`). The install scripts detect this automatically and abort with remediation steps. Fix: `sudo snap remove docker`, then install docker-ce per <https://docs.docker.com/engine/install/ubuntu/>.

## DNS Troubleshooting

- Inspect the current split-DNS state: `resolvectl status`
- Verify the host stub resolver path: `dig +tcp +timeout=3 docker.cnb.cool @127.0.0.53`
- Verify the local CoreDNS path: on the `systemd-resolved` path and on both `dnsmasq` fallback paths (`NetworkManager`-managed or `standalone`), the client entry point is the same dummy-link IP, so run `dig +tcp +timeout=3 foo.cube.app @169.254.254.53`. CoreDNS itself stays bound to `127.0.0.54` internally; only the `systemd-resolved` path talks to CoreDNS directly, while the fallback paths go through `dnsmasq`.
- Verify the host stub resolver path also routes through the new entry point: `cat /etc/resolv.conf` should show `nameserver 169.254.254.53` on both paths.
- Verify the container view: `docker run --rm alpine cat /etc/resolv.conf` should also show `nameserver 169.254.254.53`. If it shows `nameserver 8.8.8.8` instead, the host's `/etc/resolv.conf` regressed to a loopback nameserver and Docker fell back to its built-in public DNS.
- On the `systemd-resolved` path, the local CoreDNS address should appear only on the dedicated dummy link, not on the default network interface.

## Tencent Cloud Cluster Deployment (Terraform)

> **DEPRECATED (since v0.9.0, scheduled for removal in v1.0.0):**
> The Tencent Cloud Terraform deployer (`terraform/tencentcloud/`) is deprecated.
> For new clusters, use [Hybrid Deployment (Recommended)](../../docs/guide/hybrid-deploy.md)
> or [Kubernetes (Helm) Deployment](../../docs/guide/kubernetes/index.md). Existing
> clusters can still be torn down with `./terraform/tencentcloud/destroy.sh`.

> Full guide (architecture, resource list, TKE / PrivateDNS / CFS preflight, E2B and `*.cube.app` DNS, capacity planning, hardening, troubleshooting): [Tencent Cloud Cluster Deployment (Terraform)](../../docs/guide/tencentcloud-terraform-deploy.md).

In addition to the single-machine `install.sh`, the release bundle ships a
Terraform-based deployer that stands up a **clustered** CubeSandbox on Tencent
Cloud: a managed TKE control plane running `cubemaster` / `cube-api` /
`cube-proxy` / `cube-webui`, backed by cloud MySQL + Redis, with one or more CVM
PVM compute nodes. A jumpserver (SSH on port `443`) is the build host and bastion
for the otherwise-private VPC.

The default deployment mode (matching `env.example` / `variables.tf`) uses **public pre-built images** (`TENCENTCLOUD_USE_TCR=false`) with no image build on the jumpserver; cubemaster defaults to **single replica** with **no CFS** (`TENCENTCLOUD_USE_CFS=false`, Pod-local storage). Set `TENCENTCLOUD_USE_CFS=true` and raise `TENCENTCLOUD_CUBEMASTER_REPLICAS` to create a CFS share for multi-replica cubemaster at `/data/CubeMaster/storage`.

`cube-proxy` runs a **single replica** by default
(`TENCENTCLOUD_CUBE_PROXY_REPLICAS=1`) and can be scaled horizontally without
session affinity — idle detection runs on compute nodes and cold-route wakes
are coordinated by CubeMaster.

### Pre-deployment setup (summary)

Before the first `create.sh` apply:

1. **TKE service role authorization** (required): log in to the [TKE console](https://console.cloud.tencent.com/tke2) and complete service authorization. Docs: [Service authorization role permissions](https://cloud.tencent.com/document/product/457/43416). Sub-accounts also need [TKE preset policy authorization](https://cloud.tencent.com/document/product/457/46033).
2. **Private DNS** (as needed): required for `USE_TCR=true` or E2B SDK access to `*.cube.app`. Console: [DNSPod Private DNS](https://console.dnspod.cn/privateDNS). Docs: [Private DNS product overview](https://cloud.tencent.com/document/product/1338/50527).
3. **CFS** (as needed): only when `TENCENTCLOUD_USE_CFS=true` and cubemaster runs multiple replicas. Console: [CFS](https://console.cloud.tencent.com/cfs). Docs: [CFS quick start](https://cloud.tencent.com/document/product/582/9132).

> **TKE workers and PVM compute nodes are separate:** `TENCENTCLOUD_TKE_NODE_COUNT` controls TKE workers (control-plane Pods); `TENCENTCLOUD_COMPUTE_NODE_COUNT` controls PVM compute nodes (Cubelet / sandboxes). Both default to `2` but serve different roles.

> **E2B SDK:** the cluster deployment does not include single-machine CoreDNS split DNS. Besides `E2B_API_URL`, you must configure `*.cube.app` resolution (Private DNS or equivalent). See the [full guide — E2B and the cube.app domain](../../docs/guide/tencentcloud-terraform-deploy.md#e2b-and-the-cubeapp-domain).

The deployer is surfaced at the **top level** of the extracted bundle, so right
after extracting the package you can run it directly:

```bash
tar -xzf cube-sandbox-one-click-<version>.tar.gz
cd cube-sandbox-one-click-<version>

export TENCENTCLOUD_SECRET_ID="your-secret-id"
export TENCENTCLOUD_SECRET_KEY="your-secret-key"

./terraform/tencentcloud/create.sh
```

`create.sh` runs entirely from the extracted bundle:

- It auto-detects the local bundle (the outer `cube-sandbox-one-click-<version>.tar.gz`,
  or re-packs the extracted directory if the tarball is gone) and uses it as the
  offline source for component images and compute-node installation. When a local
  bundle is detected or set via `TENCENTCLOUD_LOCAL_BUNDLE=/path/to.tar.gz`, no
  public download is required; otherwise the jumpserver falls back to an **online
  install** (it downloads `online-install.sh` and the package), which needs public
  network access.
- It generates an SSH key pair under `terraform/tencentcloud/.ssh/` if none exists.
- It generates the cube-proxy CLB's TLS certificate (`cube.app` / `*.cube.app`)
  on the jumpserver using the bundled `mkcert` (shipped inside
  `assets/package/sandbox-package.tar.gz`, i.e. `sandbox-package/support/bin/mkcert`
  once that inner package is extracted; the same flow as
  `scripts/one-click/up-cube-proxy.sh`), keeping a copy under
  `/root/cubeproxy-certs` on the jumpserver and downloading it to
  `terraform/tencentcloud/cubeproxy-certs/` for the Secret mount.
- **Default mode** (`TENCENTCLOUD_USE_TCR=false`): pull public pre-built images and deploy TKE addons and CVM compute nodes.
- **TCR mode** (`TENCENTCLOUD_USE_TCR=true`): create TCR, build and push the four component images on the jumpserver, then deploy TKE addons and compute nodes. Default creates 2 compute nodes; use `TENCENTCLOUD_COMPUTE_NODE_COUNT` to adjust.

cube-webui's nginx config (`webui-nginx.conf`) is not maintained separately: it
is derived from the canonical `deploy/one-click/webui/nginx.conf` (placed there
by the bundle build, or copied by `create.sh` when run from the source tree).

Requirements on the machine running `create.sh`: `ssh`, `scp`, `nc`, and network
access to the Tencent Cloud APIs. `terraform` and `jq` are auto-installed if
missing — `terraform` from the HashiCorp release site (needs `curl`/`wget` +
`unzip`), `jq` from the system package manager or, failing that, a static binary
from GitHub. `mkcert`/`openssl` are not required locally — certificates are
produced on the jumpserver.

Common environment overrides (these match the `create.sh` and `variables.tf`
defaults):

```bash
export TENCENTCLOUD_REGION=ap-guangzhou
export TENCENTCLOUD_AVAILABILITY_ZONE=ap-guangzhou-6
export TENCENTCLOUD_COMPUTE_NODE_COUNT=2          # CVM PVM compute nodes (default 2)
export TENCENTCLOUD_TKE_NODE_COUNT=2              # TKE worker nodes (default 2)
export TENCENTCLOUD_COMPUTE_INSTANCE_TYPE=SA9.MEDIUM8
export TENCENTCLOUD_USE_TCR=false                 # default: public pre-built images
export TENCENTCLOUD_USE_CFS=false                 # default: no CFS, cubemaster single replica
export TENCENTCLOUD_CUBE_IMAGE_TAG=v0.9.0
```

For non-interactive / CI runs, also set these (without a TTY the interactive
menus fall back to defaults, so set them explicitly to stay in control). The
password variables are the exception: a non-interactive run refuses to start
with the built-in, publicly-known demo passwords and requires them to be set —
or set `TENCENTCLOUD_ALLOW_INSECURE_DEFAULTS=1` to opt into the insecure
defaults for a throwaway sandbox.

```bash
export TENCENTCLOUD_AVAILABILITY_ZONE=ap-guangzhou-6
export TENCENTCLOUD_COMPUTE_INSTANCE_TYPE=SA9.MEDIUM8
export TENCENTCLOUD_LOCAL_BUNDLE=/path/to/cube-sandbox-one-click-<version>.tar.gz  # auto-detected when run from inside an extracted bundle
export TENCENTCLOUD_PVM_KERNEL_VMLINUX=/path/to/vmlinux-pvm  # only needed if the bundle ships no vmlinux-pvm
export TENCENTCLOUD_MYSQL_PASSWORD=...      # required for non-interactive runs (no insecure fallback)
export TENCENTCLOUD_REDIS_PASSWORD=...      # required for non-interactive runs
export TENCENTCLOUD_CUBE_PASSWORD=...       # required for non-interactive runs
export TENCENTCLOUD_BUILD_IMAGES=0          # TCR mode: reuse already-pushed images
```

Tear everything down with:

```bash
./terraform/tencentcloud/destroy.sh
```

`destroy.sh` also needs `TENCENTCLOUD_SECRET_ID` / `TENCENTCLOUD_SECRET_KEY` and
reuses the selections saved in `terraform/tencentcloud/.env` from `create.sh`. It
runs without prompting — running `destroy.sh` itself confirms the teardown.

> **⚠ Avoid unexpected billing:** if `destroy.sh` cannot remove every resource
> (for example MySQL/Redis stuck in the recycle bin / isolated state, or
> leftovers Terraform can no longer see), log in to the Tencent Cloud console and
> delete the remaining resources by hand so you are not billed for orphans:
> [VPC / network](https://console.cloud.tencent.com/vpc),
> [MySQL recycle bin](https://console.cloud.tencent.com/cdb/recycle),
> [Redis recycle bin](https://console.cloud.tencent.com/redis/recycle),
> [CFS file systems](https://console.cloud.tencent.com/cfs) (if `USE_CFS=true` was enabled).
> `destroy.sh` also prints these same links when a teardown step fails or a
> recycle-bin cleanup is not confirmed.

The same files are also embedded inside `assets/package/sandbox-package.tar.gz`
(consumed by the jumpserver-side `build_images.sh`); the top-level copy simply
makes the deployer reachable without first extracting the inner package.

### Private-CA registry trust (trusted CA certificates)

If the image registries the TemplateCenter pod pulls from sit behind a private
CA, pass the certificates as Terraform variables. They are **not** read from or
written to `.env`, so put them in `terraform/tencentcloud/terraform.tfvars`
(recommended so they persist across reruns) or export `TF_VAR_` before every
`create.sh` run:

```hcl
# deploy/one-click/terraform/tencentcloud/terraform.tfvars
templatecenter_trusted_ca_certs = [
  <<-EOT
  -----BEGIN CERTIFICATE-----
  <replace with your PEM CA certificate>
  -----END CERTIFICATE-----
  EOT
]
```

Or for a single run via environment variable:

```bash
export TF_VAR_templatecenter_trusted_ca_certs='["-----BEGIN CERTIFICATE-----\n<base64 PEM body>\n-----END CERTIFICATE-----"]'
./terraform/tencentcloud/create.sh
```

- **Lifecycle on rerun:** the variable must be supplied on every `create.sh`
  run (using `terraform.tfvars` avoids forgetting it). Rerunning without it
  removes the mount and `SSL_CERT_DIR` from `cube-templatecenter` **and**
  destroys the terraform-managed ConfigMap (`cube-templatecenter-trusted-ca`)
  during the targeted addons apply because the Deployment's `volume` block
  holds a static dependency edge on it. Supplying the variable again recreates
  the ConfigMap.
- **How it works & boundaries:** each entry may hold one or several
  certificates (a chain); entries are rendered as `ca-N.crt` keys mounted
  read-only at `/etc/cube/trusted-ca` and exposed through `SSL_CERT_DIR`, which
  Go reads **in addition to** the system bundle — publicly-trusted registries
  keep working. Note that `SSL_CERT_DIR` applies to all outbound TLS
  connections made by the `cube-templatecenter` pod, not only registry pulls.
- **Validation:** complete, uppercase PEM `CERTIFICATE` blocks with base64
  bodies only; malformed blocks and non-certificate blocks (such as private
  keys) fail the first plan, and lines are whitespace-trimmed on write so
  indented YAML blocks work. Terraform cannot decode DER/X.509 at plan time —
  corrupted DER inside an otherwise valid PEM block is ignored by Go at
  runtime.
- **Operator-managed ConfigMap (alternative):** set
  `templatecenter_trusted_ca_existing_config_map` (mutually exclusive with
  `templatecenter_trusted_ca_certs`) to mount a ConfigMap you manage in the
  `cubesandbox` namespace instead:
  1. On a first deployment, run `./terraform/tencentcloud/create.sh` with
     defaults first so the `cubesandbox` namespace is created cleanly.
  2. SSH to the jumpserver (which holds `/root/.kube/config`) and create the
     ConfigMap (do not use the reserved name `cube-templatecenter-trusted-ca`,
     which plan rejects; keys must hold standard column-0 PEM because this path
     does not trim indentation):
     ```bash
     kubectl -n cubesandbox create configmap my-registry-ca --from-file=ca-0.crt=/path/to/ca.crt
     ```
  3. Re-run `create.sh` with
     `TF_VAR_templatecenter_trusted_ca_existing_config_map=my-registry-ca` (or
     set it in `terraform.tfvars`).
- **Rollout & verification:** inline certificate changes roll the pod via a
  checksum annotation; changes to an operator-managed ConfigMap require a
  manual restart on the jumpserver:
  `kubectl -n cubesandbox rollout restart deploy/cube-templatecenter`. To
  verify the mount from the jumpserver, run
  `kubectl -n cubesandbox exec deploy/cube-templatecenter -- ls -la /etc/cube/trusted-ca`.

### Environment requirements & how Terraform is used

`create.sh` drives Terraform from your local machine; you do not need a
pre-installed Terraform:

- **Credentials:** export `TENCENTCLOUD_SECRET_ID` / `TENCENTCLOUD_SECRET_KEY`
  (create an API key pair at <https://console.cloud.tencent.com/cam/capi>). The
  common `TENCENTCLOUD_*` variables are listed in
  `terraform/tencentcloud/env.example`; advanced toggles are documented in the
  `create.sh` header comments.
- **Local tools:** `ssh`, `scp`, `nc`, plus network access to the Tencent Cloud
  APIs. `terraform` and `jq` are auto-installed when missing — into
  `/usr/local/bin` when it is writable (e.g. running as root), otherwise into a
  local `.bin/`. `terraform` is fetched from the HashiCorp release site (needs
  `curl`/`wget` + `unzip`); `jq` comes from the system package manager, falling
  back to a static binary from GitHub.
  `mkcert` / `openssl` are **not** needed locally — the cube-proxy certificate is
  produced on the jumpserver.
- **Terraform state lives locally** under `terraform/tencentcloud/` (`*.tfstate`,
  gitignored — there is no remote backend). Keep that directory and the generated
  `.env`, so a later `destroy.sh` or re-run can find and manage the same
  resources. Do not run `create.sh` from a throwaway copy and then expect a
  different copy to clean it up.
- **Phased, fail-fast apply:** resources are created in order — network
  (VPC / subnet / NAT) → **(when `USE_TCR=true`)** TCR → CVMs (jump-server + compute) →
  **(TCR mode)** image build/push on the jump-server → MySQL / Redis → **(when `USE_CFS=true`)**
  CFS shared storage → TKE cluster + Kubernetes addons → health checks → compute-node setup.
  The Kubernetes provider is only engaged after the TKE API server exists. On teardown,
  if CFS was created, it is destroyed before its subnet (its NFS mount target is an ENI in that subnet).
- Resolved selections are saved to `terraform/tencentcloud/.env` and auto-loaded
  on the next run; explicit environment variables always win.

### Retrying after a partial failure

If a stage fails part-way (for example an instance type or availability zone that
is sold out in the chosen region/zone, an account quota limit, or a transient API
error), you do **not** have to destroy everything and start over:

- Fix the cause — most often by **changing configuration**: pick a different
  `TENCENTCLOUD_AVAILABILITY_ZONE` / `TENCENTCLOUD_COMPUTE_INSTANCE_TYPE` /
  `TENCENTCLOUD_REGION`, raise the quota, set a password, etc. — then simply
  **re-run `./terraform/tencentcloud/create.sh`**.
- On a re-run, `create.sh` reloads the saved selections from `.env`, reconciles
  state with what already exists in the cloud (refreshing and importing stateful
  resources rather than recreating them), and **continues from where it left
  off**. Existing compute nodes are kept (it never scales down).
- Availability genuinely varies by region **and** availability zone — a type
  offered in one zone may be unavailable in another. The interactive zone /
  instance-type menus are queried live for your region, and the final choice is
  validated at apply time.
- Only run `destroy.sh` when you actually want to tear the deployment down; it is
  not required between ordinary retries.

### Advanced: cube-proxy TLS certificates (bring your own)

`cube-proxy` terminates TLS for `cube.app` / `*.cube.app`, and its bundled nginx
config hard-codes the certificate paths `…/certs/cube.app+3.pem` and
`…/certs/cube.app+3-key.pem`:

- By default, `create.sh` (`prepare_cubeproxy_certs`) generates a **self-signed**
  pair on the jumpserver with the bundled `mkcert` (SANs: `cube.app`,
  `*.cube.app`, `localhost`, `127.0.0.1`), downloads it to
  `terraform/tencentcloud/cubeproxy-certs/`, and Terraform packs every file in
  that directory into the `cubeproxy-certs` Secret (a Secret, not a ConfigMap,
  because it holds the TLS private key), mounted read-only into the cube-proxy
  pod at `/usr/local/openresty/nginx/certs/`.
- **Bring your own certificate:** before running `create.sh`, drop your PEM cert +
  key into `terraform/tencentcloud/cubeproxy-certs/`, named exactly
  `cube.app+3.pem` and `cube.app+3-key.pem` (the names nginx expects) and covering
  the `cube.app` and `*.cube.app` SANs. `create.sh` reuses existing files instead
  of generating new ones, so a CA-signed certificate (for example a real domain
  mapped onto `cube.app`) is used as-is, with no self-signed warning.
- **Rotate a certificate:** replace the two files and re-run `create.sh`; the
  deploy stage refreshes the `cubeproxy-certs` Secret and restarts cube-proxy
  to pick up the new material. The self-signed default trips browsers/clients with
  an "untrusted CA" warning, so replace it for any non-throwaway use.
