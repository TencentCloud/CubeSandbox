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

## Lifecycle prerequisites (control and compute hosts)

CubeMaster handles lifecycle transitions, Cubelet observes node traffic, and Proxy sends wake requests directly to Master. There is no mode switch. On control hosts, `cube-proxy` defaults to the release-matched image selected by `MIRROR`; optionally override it via `CUBE_SANDBOX_CUBE_PROXY_IMAGE` (prefer a digest for strict pinning). Provision the files below before installing or upgrading. Both systemd and pidfile starts require them; the installer does not generate shared fallback tokens.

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

- Build / deployment host: Linux is recommended.
- Windows: native `cmd.exe` / PowerShell execution is not supported. Use WSL2 (Ubuntu or another Linux distribution) when running the shell scripts from Windows.
- Target machines: the one-click runtime expects Linux with systemd and Docker/containerd support.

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
- `cubeproxy/` directory (compose template, global.conf template, nginx template)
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
  - `cubelet_conf.default_restart_policy`: cluster default restart policy when a create request omits `restartPolicy` (`OnFailure` / `Never` / `Always`); defaults to **`OnFailure`** when unset. See [lifecycle — Restart after exit](../../docs/guide/lifecycle.md#_4-restart-after-exit).
- `Cubelet/config/` → `Cubelet/config/`
- `Cubelet/dynamicconf/` → `Cubelet/dynamicconf/`
- `CUBE_L7_MARK_{HTTP,HTTPS,MASK}` (env) → `/etc/cubeegress/l7-marks.conf` — the L7 egress skb->mark values shared by Cubelet's embedded network runtime eBPF dataplane (which stamps `skb->mark`) and the `cube-egress-iptables-init` TPROXY rules (which match it). Both read the same file, and both validate the values (`HTTP != HTTPS`, bits confined to the mask). See `env.example` for the shipped defaults and how to override them.
- `CubeAPI/bin/cube-api` → `/usr/local/services/cubetoolbox/CubeAPI/bin/cube-api`
- `support/` → `/usr/local/services/cubetoolbox/support/`
- `cubeproxy/` → `/usr/local/services/cubetoolbox/cubeproxy/`
- `webui/` → `/usr/local/services/cubetoolbox/webui/`

`Cubelet` reads `dynamicconf/conf.yaml` with the sandbox DNS settings selected at installation. Its embedded network runtime reads the network plugin configuration from `Cubelet/config/config.toml` directly. `cube-api` and `cubeops` read environment variables from `.one-click.env` on startup. CubeOps warehouse knobs are `CUBE_OPS_WAREHOUSE_*` (timeouts, GitHub/CNB allow-lists and tokens) plus `CUBE_OPS_S3_*`; by default the warehouse reuses the volume MinIO/S3 connection with a dedicated `cube-ops` bucket, so no extra S3 setup is needed. `CUBE_OPS_DEFAULT_PAUSED_RELEASE_RATIO` controls the cluster default `paused_resource_release_ratio` seeded on fresh installs (empty = auto: `1` when `ONE_CLICK_ENABLE_CUBESTOR=1` or `ONE_CLICK_ENABLE_JFS=1`, `0` otherwise; upgrades from older releases preserve `0` unless explicitly overridden in `.env` or process environment). There is no CubeOps YAML file in the one-click layout. `cube-api` listens on `0.0.0.0:3000` by default and forwards to the local `cubemaster`. MySQL/Redis are always deployed to `/usr/local/services/cubetoolbox/support` and run in Docker containers managed by dedicated systemd services on the target machine. `cube proxy` is always deployed to `/usr/local/services/cubetoolbox/cubeproxy`, pulls a pre-published cube-proxy image, and is managed by systemd. WebUI is deployed to `/usr/local/services/cubetoolbox/webui`, listens on `12088` by default, serves the packaged `webui/dist` directory through a standard nginx container, and proxies `/cubeapi` to CubeAPI through Docker `host-gateway` under systemd management.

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
plugin. Its connection settings still come from `CUBE_S3_*`.

### OpenTelemetry tracing (optional)

Tracing is off by default. Enable it alongside the observability stack in the
`.env` next to `install.sh`, then (re-)run `sudo ./install.sh`:

```dotenv
ONE_CLICK_ENABLE_OBSERVABILITY=1
CUBE_TRACES_ENABLED=1
# Optional: also pull cube-agent spans from newly started sandboxes
# CUBE_TRACES_GUEST_ENABLED=1
# Optional: sample 10% of new root traces while preserving cross-service parent decisions
# OTEL_TRACES_SAMPLER=parentbased_traceidratio
# OTEL_TRACES_SAMPLER_ARG=0.1
```

- **Out of the box**: deploys the local Collector, bundled Tempo (on the first node), and the `cubesandbox-traces` Grafana dashboard. Set `CUBE_TRACES_OTLP_ENDPOINT` only if you want to forward to an external OTLP/gRPC receiver instead (which skips deploying bundled Tempo).
- **Restart impact**: toggling tracing restarts CubeAPI, CubeMaster, CubeTemplateCenter, CubeProxy, and Cubelet once. Running sandboxes are unaffected (existing `CubeShim` processes keep their previous setting; new sandboxes pick up the change). Explicit `OTEL_EXPORTER_OTLP_*` or `CUBE_PROXY_OTEL_ENDPOINT` direct-export settings are never overwritten.
- **Turn off**: set `CUBE_TRACES_ENABLED=0` in `.env` and re-run `sudo ./install.sh` (do not overwrite `.env` with `cp env.example .env`, which resets all optional switches).

For sampling, external backend auth, direct export, and Grafana/TraceQL queries,
see [Distributed Tracing](../../docs/guide/tracing.md); for ports and all
observability variables, see the [Observability Guide](../../docs/guide/observability.md).

## Target Machine Installation

After copying `cube-sandbox-one-click-<version>.tar.gz` to the target machine:

```bash
tar -xzf cube-sandbox-one-click-<version>.tar.gz
cd cube-sandbox-one-click-<version>
cp env.example .env
sudo ./install.sh
```

### Upgrading and Component Config Files

When upgrading an existing installation (`--mode=upgrade`, or `auto` when an
existing install is detected), the installer handles configuration files in two
ways:

- **Preserved automatically**: `.one-click.env` (merged with any new keys in
  `.env`), `Cubelet/dynamicconf/conf.yaml` (network and host settings), and
  operator volume plugin configs.
- **Replaced from the new release package**: `CubeMaster/conf.yaml`,
  `CubeTemplateCenter/conf.yaml`, `Cubelet/config/config.toml`, and other
  packaged templates such as `coredns/Corefile.template`. Hand edits in these
  files are not merged automatically (except `extra_conf.enable_host_mount` in
  `CubeMaster/conf.yaml`).

Before replacing anything, the installer backs up the previous files to
`/usr/local/services/cubetoolbox/.backup/upgrade-<timestamp>/`.

For the three main component configs (`CubeMaster/conf.yaml`,
`CubeTemplateCenter/conf.yaml`, and `Cubelet/config/config.toml`), the
installer checks whether they changed since the previous install or upgrade:

- **If local changes are detected**, the upgrade stops before modifying
  services so customizations are not silently overwritten. Run the `diff`
  command printed in the error message to review what changed, then re-run with
  `ONE_CLICK_CONFIRM_CONFIG_RESET=1` to proceed:

  ```bash
  sudo env ONE_CLICK_CONFIRM_CONFIG_RESET=1 ./install.sh --mode=upgrade
  ```

  After upgrading, the backup directory includes `config-changes.diff` showing
  your local edits so you can re-apply them (or copy a backed-up file back) and
  restart the corresponding service.

- **First upgrade from an older release**: because no previous snapshot exists
  yet, the installer warns that it cannot detect manual edits, backs up the
  existing files, and continues the upgrade.

Other static templates (such as `coredns/Corefile.template`) are not checked
for changes before replacement; if you customized them, re-apply your edits
after upgrading.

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
installs, pass it through `sudo env` as shown above. Enabling
`ONE_CLICK_ENABLE_OBSERVABILITY=1` turns on metrics by default (sandbox resource
and network metrics, Cubelet `/v1/metrics`, host metrics, component `/metrics`
for CubeMaster `:8089`, CubeTemplateCenter `:8090`, CubeAPI `:13000`, CubeOps
`:3010`, CubeProxy `:18082`, CubeEgress `:9091`, and Cubestor `:19092` when
enabled, Prometheus, and Grafana); Prometheus defaults to
`<CUBE_SANDBOX_NODE_IP>:9092` when the node IP is private IPv4 (so compute nodes
can push metrics over the private network without extra config) and falls back
to `127.0.0.1:9092` otherwise (override with `CUBE_PROMETHEUS_LISTEN_ADDRESS`).

Log collection and the bundled log backend remain opt-in (`CUBE_LOGS_ENABLED=1`
to enable sandbox `stdout`/`stderr` logs and Loki/ES; add
`CUBE_LOGS_COMPONENTS_ENABLED=1` for component logs). Select the log backend
with `CUBE_LOGS_BACKEND=loki|elasticsearch`. Loki is the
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

### Platform global egress denylist and allowlist

New node deployments of this release enable the global denylist by default.
Edit `common.global_egress_policy` only in `Cubelet/dynamicconf/conf.yaml` on
each compute node. Neither `install.sh` nor `install-compute.sh` accepts a
denylist override. `--mode=install` resets `Cubelet/dynamicconf/conf.yaml` to
the packaged defaults (`deny_enabled: true`, 14 IPv4 CIDRs).
With an existing file, `--mode=upgrade` preserves the entire `common.global_egress_policy`
block without filling in missing fields. An absent or `null` block stays disabled
with no list. An omitted, `null` or empty `deny_out` denies nothing. Set
`deny_enabled: false` to disable enforcement without losing the list.
Upgrades also preserve `common.default_dns_servers`, the global allowlist
`common.operator_allow_out`, `common.dns_learn_server_ip_check_enabled` (a
missing DNS-learn key is written as `false`) and node-local `host` settings
(`scheduler_label`, `quota`, and `gc`).

To let sandboxes reach a service inside a denied range, add that service's
CIDR, single IP as `IP/32`, or `IP+protocol+port` to the global allowlist
`common.operator_allow_out`. If compute nodes or control-plane services use
public IPs, add those public IPs as `IP/32` or CIDRs to the denylist. The 14
prefilled CIDRs do not include ordinary public addresses.

Use `--mode=upgrade` on both single-host and compute-only upgrades. Before
replacing `Cubelet/dynamicconf/conf.yaml`, the installer saves it under
`<install-root>/.backup/upgrade-<timestamp>/Cubelet/dynamicconf/conf.yaml`.
Before stopping services, the new bundle's `cubecli` validates the staged
`common.global_egress_policy`, `common.operator_allow_out`, and
`common.dns_learn_server_ip_check_enabled` (including inherited settings);
invalid settings or a missing installed `conf.yaml` stop the upgrade.

Before scheduling workloads, verify `sudo cubevsmapdump --map global_egress`.
Check host, metadata and control-plane protection. If denies were already on,
review overlaps: more specific global-allowlist and explicit node IPv4 DNS
(TCP/UDP 53) exceptions now defer to sandbox policy, including L7. Rolling back
to the deny-only version restores deny precedence and may interrupt access.

Cubelet hot-reloads global policy, the global allowlist and node DNS from one
snapshot. Map changes are not atomic and affect the next outgoing packet
once applied. Existing sandbox grants change only on policy update or
recreation; updates reuse the saved resolver. The DNS learning check also
hot-reloads and defaults to `true` on fresh installs.

See [global egress policy](../../docs/guide/network-policy.md#platform-global-egress-policy) for DNS-learn semantics, a complete `Cubelet/dynamicconf/conf.yaml` example, and rollback instructions. Before upgrading from `v0.9.0` or earlier, review [DNS in existing sandboxes and HostPort reconnection after idle expiry](../../docs/guide/network-policy.md#upgrade-compatibility).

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

<details>
<summary>Upgrading from v0.9.x with the removed CubeS3lvol backend</summary>

`CubeS3lvol` (`ONE_CLICK_ENABLE_S3LVOL=1`, `backend=s3`) was removed in v1.0.0. Existing `s3` templates, snapshots, and paused sandboxes cannot be restored or migrated in place — delete them and recreate on `cubestor` (`ONE_CLICK_ENABLE_CUBESTOR=1`) or `jfs` (`ONE_CLICK_ENABLE_JFS=1`).

The installer never stops or kills a running CubeS3lvol data plane. If it is still present, the installer exits and prints the commands for this host; run them and re-run the installer.

If the unit exists, stop it first. If the old program tree is still installed, the printed `rcow_stop.sh` command is the clean way to shut the target down; after that, disconnect any leftover controllers and stop a surviving process. To confirm no target remains:

```bash
pgrep -af '(^|/)s3lvol_tgt([[:space:]]|$)'   # must print nothing
```

Use `-f`: a plain process-name check can miss a running target.

Once only data remains (database records or old local data files), confirm with `yes` or `ONE_CLICK_CONFIRM_S3LVOL_REMOVAL=1`. Confirmation cannot bypass a running data plane. An enabled but stopped old unit is removed without confirmation.

After the data plane is stopped, the installer removes the old program tree, unit, and logrotate rule. Local data files and the bucket are left for manual cleanup; remove them once they are no longer needed:

```bash
sudo rm -f /data/cubelet/s3.cfg /data/cubelet/rcow/wal_bdev.img
sudo rm -rf /data/cubelet/storage/s3
mc rb --force <ALIAS>/cube-s3lvol     # MinIO client
aws s3 rb s3://cube-s3lvol --force    # or AWS CLI
```

</details>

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

### JuiceFS volume plugin

The JuiceFS plugin (`driver: juicefs`) and its `juicefs` client are bundled and
pre-registered. Before first use, configure your metadata engine in
`volume-juicefs.conf` (see [`examples/volume/juicefs/README.md`](../../examples/volume/juicefs/README.md)
for formatting a file system and config fields). Set `META_URL` and
`META_PASSWORD` in that file; no `.env` change is needed.

On an all-in-one deployment, configure both locations below. On a split
deployment, configure the matching location on each node:

```bash
# Compute node
sudo install -m 600 /usr/local/services/cubetoolbox/Cubelet/plugin/volume-juicefs.conf.example \
  /usr/local/services/cubetoolbox/Cubelet/plugin/volume-juicefs.conf
sudo vi /usr/local/services/cubetoolbox/Cubelet/plugin/volume-juicefs.conf

# Control node
sudo install -m 600 /usr/local/services/cubetoolbox/CubeMaster/plugin/volume-juicefs.conf.example \
  /usr/local/services/cubetoolbox/CubeMaster/plugin/volume-juicefs.conf
sudo vi /usr/local/services/cubetoolbox/CubeMaster/plugin/volume-juicefs.conf
```

- Both control and compute hosts require `/dev/fuse`.
- Upgrade preserves `volume-juicefs.conf`. If you installed the plugin manually before, copy its existing `volume-juicefs.conf` to the matching path above (both on an all-in-one host).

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

- Note (no user action required): CubeTemplateCenter automatically uses the unprivileged layer-stream ext4 build when `mke2fs` supports tar input (`e2fsprogs >= 1.47.1` built with libarchive; set `CUBE_TEMPLATE_CENTER_LAYER_STREAM_EXT4_ENABLED=false` to disable). Older hosts automatically fall back to loop-mount (when enabled) or the rootfs-directory build.
- If `ONE_CLICK_ENABLE_TENCENT_DOCKER_MIRROR=1` is enabled and `/etc/docker/daemon.json` already exists, `python3` is required.
- If the packaged `Cubelet/config/config.toml` enables `storage_backend = "cubecow"`, one-click also checks:
  `mkfs.ext4`, `mount`, `umount`, `losetup`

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
- **Host SELinux enforcing mode blocks installation by default.** `online-install.sh`, `install.sh`, and `install-compute.sh` abort early when host SELinux is in enforcing mode, because enforcing SELinux can block container bind-mounts and services. Switch SELinux to permissive mode (`sudo setenforce 0` and set `SELINUX=permissive` in `/etc/selinux/config`) before deploying, or set `ONE_CLICK_SKIP_SELINUX_CHECK=1` (in `.env` or the process environment) if compatible SELinux policies are already configured.
- **Host AppArmor (Ubuntu / Debian).** You do not need to disable host AppArmor to install with `docker-ce`. When Docker reports `name=apparmor`, the Cubestor / JuiceFS mount scripts automatically pass `--security-opt apparmor=unconfined` to the JuiceFS FUSE mount container only (since Docker's `docker-default` profile denies `mount(2)`), keeping all other containers under their default confinement.

## DNS Troubleshooting

- Inspect the current split-DNS state: `resolvectl status`
- Verify the host stub resolver path: `dig +tcp +timeout=3 docker.cnb.cool @127.0.0.53`
- Verify the local CoreDNS path: on the `systemd-resolved` path and on both `dnsmasq` fallback paths (`NetworkManager`-managed or `standalone`), the client entry point is the same dummy-link IP, so run `dig +tcp +timeout=3 foo.cube.app @169.254.254.53`. CoreDNS itself stays bound to `127.0.0.54` internally; only the `systemd-resolved` path talks to CoreDNS directly, while the fallback paths go through `dnsmasq`.
- Verify the host stub resolver path also routes through the new entry point: `cat /etc/resolv.conf` should show `nameserver 169.254.254.53` on both paths.
- Verify the container view: `docker run --rm alpine cat /etc/resolv.conf` should also show `nameserver 169.254.254.53`. If it shows `nameserver 8.8.8.8` instead, the host's `/etc/resolv.conf` regressed to a loopback nameserver and Docker fell back to its built-in public DNS.
- On the `systemd-resolved` path, the local CoreDNS address should appear only on the dedicated dummy link, not on the default network interface.
