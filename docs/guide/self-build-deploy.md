# Self-Build Deployment

> If you prefer to get started without building from source, see [Quick Start](./quickstart.md).

This guide walks you through building a Cube Sandbox release bundle from source and deploying it on a single bare-metal server. Self-build deployment is intended for **evaluation, development, and testing** purposes, and is also the starting point if you need to customize components or add compute nodes.

After deployment, you will have a fully functional Cube Sandbox instance with:

- E2B-compatible REST API on port `3000`
- CubeMaster, Cubelet, and CubeShim running as host processes; the network runtime is embedded in Cubelet
- MySQL and Redis managed via Docker Compose
- CubeProxy with TLS (mkcert) and CoreDNS for `cube.app` domain routing

## Prerequisites

### Hardware

- **Physical machine or bare-metal server** (nested virtualization is not supported)
- **x86_64** or **aarch64** (ARM64) architecture
- **KVM enabled** — verify with `ls /dev/kvm`
- Recommended: 8+ CPU cores, 16+ GB RAM

### Software (Target Machine)

| Requirement | Notes |
|-------------|-------|
| Linux | Kernel ≥ 5.4 (`uname -r`); OpenCloudOS 9 (recommended) or Ubuntu 22.04+ |
| Docker | Must be installed and running |
| root access | `install.sh` requires root privileges |
| DNS routing | `systemd-resolved` (preferred) or `NetworkManager + dnsmasq` |
| `tar`, `ss`, `grep`, `sed`, `awk` | Required by install script |

### Software (Build Machine)

| Requirement | Notes |
|-------------|-------|
| Docker | For running the builder container |
| `make` | For building the builder image |
| `tar`, `python3`, `truncate`, `ldd`, `mkfs.ext4` | For guest image generation and packaging |

::: tip Architecture
The release bundle is built **natively** for the build machine's architecture — components are not cross-compiled. Build on a machine of the **same architecture** as your target host (an `x86_64` build machine produces an `x86_64` bundle; an `aarch64` build machine produces an `aarch64` bundle). The build toolchain auto-detects the host architecture (via `uname -m`); set `TARGET_ARCH` only if you need to override the detected value.
:::

> The build machine and target machine can be the same physical host.

### Network

- Internet access is required to pull `mysql:8.0` and `redis:7-alpine` Docker images.
- `mkcert` binary is bundled inside the release package and installed automatically when not already present on the target machine.
- The S3 volume plugin is a static Go binary with a built-in S3 client, compiled at pack time from `examples/volume/s3`. Control nodes need no S3 command line tool; nodes that mount volumes still need `s3fs`. Ship a prebuilt binary with `ONE_CLICK_VOLUME_S3_BIN`.
- CubeProxy image build uses Alpine and PyPI mirrors (configurable).

## Step 1: Build the Release Bundle

These steps are performed on the **build machine**.

### 1.1 Prepare the Kernel

Get a compiled `vmlinux` kernel file into the designated directory. Two options:

**Option A — download a prebuilt kernel (recommended)**

Guest kernels are published on dedicated `kernel-release-*` Releases, so you don't have to compile one yourself:

```bash
# Standard (bare-metal/KVM) guest kernel — pick the target architecture
wget -O deploy/one-click/assets/kernel-artifacts/vmlinux \
  "https://github.com/TencentCloud/CubeSandbox/releases/download/kernel-release-260812-1/vmlinux-amd64"
# (use vmlinux-arm64 on aarch64)

# If the target host deploys with PVM, also fetch the PVM guest kernel
wget -O deploy/one-click/assets/kernel-artifacts/vmlinux-pvm \
  "https://github.com/TencentCloud/CubeSandbox/releases/download/kernel-release-260812-1/vmlinux-pvm-amd64"
```

The tag above is an example — see [Downloads & Releases](./downloads.md) for the latest tag, the CNB mirror, and the full asset list.

**Option B — compile your own `vmlinux`**

```bash
cp /path/to/vmlinux deploy/one-click/assets/kernel-artifacts/
```

The default expected filename is `vmlinux`. You can override the path via the `ONE_CLICK_CUBE_KERNEL_VMLINUX` environment variable.

> **Architecture note — `vmlinux` is a generic name.** On **x86_64** the guest
> kernel is indeed a raw ELF `vmlinux`. On **aarch64** the guest kernel is the
> PE/COFF-format boot Image produced by `make arch/arm64/boot/Image` — the
> release asset `vmlinux-arm64` is that Image published under the historical
> `vmlinux` name, and the VMM boots it through its PE loader. A raw ELF
> `vmlinux` (the unstripped linker output of a kernel build tree) cannot boot
> on aarch64 and is rejected at VM start with an error naming the file and
> this requirement. The easiest way to get the right artifact is the in-tree
> helper, which builds the correct image for either architecture and installs
> it under the `vmlinux` name:
>
> ```bash
> # native build for the host arch; cross build with KERNEL_TARGET_ARCH=aarch64
> make guest-kernel KERNEL_SRC=/path/to/linux KERNEL_TARGET_ARCH=aarch64
> ```

### 1.2 Run the Build

Copy the build environment template if you need overrides, then run from the repository root:

```bash
cd CubeSandbox
cp deploy/one-click/build.env.example deploy/one-click/build.env
./deploy/one-click/build-release-bundle-builder.sh
```

This script will:

1. Build or reuse the `cube-sandbox-builder` Docker image
2. Compile all components inside the builder container (CubeMaster, Cubelet, cube-api, cube-agent, CubeShim, cube-runtime)
3. Build the guest VM image on the host
4. Package everything into a release tarball

### 1.3 Locate the Output

On success, the release bundle is created at:

```
deploy/one-click/dist/cube-sandbox-one-click-<version>.tar.gz
```

The `<version>` is derived from the current Git commit ID.

The bundle contains:

- All compiled binaries (cubemaster, cubelet, cube-api, containerd-shim-cube-rs, cube-runtime)
- Guest VM image (`cube-guest-image-cpu.img`)
- Kernel package (`cube-kernel-scf.zip`)
- CubeProxy and CoreDNS Docker Compose templates
- MySQL/Redis Docker Compose templates
- S3 volume plugin binary (`{CubeMaster,Cubelet}/plugin/cube-volume-s3`) for Volume create/destroy and attach/detach
- Installation scripts (`install.sh`, `install-compute.sh`, `down.sh`, `smoke.sh`)
- Environment template (`env.example`)

## Step 2: Deploy to the Target Machine

### 2.1 Upload and Extract

Copy the tarball to the target machine and extract it:

```bash
tar -xzf cube-sandbox-one-click-<version>.tar.gz
cd cube-sandbox-one-click-<version>
```

### 2.2 Configure Environment Variables

```bash
cp env.example .env
```

Most variables have sensible defaults for single-node deployment. The installer auto-detects the node IP from `eth0`. If your primary network interface uses a different name, or you want to pin a specific IP, set it explicitly in `.env`:

```bash
CUBE_SANDBOX_NODE_IP=<your-node-ip>
```

See [Configuration Reference](#configuration-reference) below for a full list of configurable parameters.

### 2.3 Install

#### Control Node

```bash
sudo ./install.sh
```

The install script will:

1. Optionally configure a Docker registry mirror (if `ONE_CLICK_ENABLE_TENCENT_DOCKER_MIRROR=1`)
2. Extract the sandbox package to the fixed install root `/usr/local/services/cubetoolbox`
3. Create required log and data directories
4. Symlink CubeShim binaries to `/usr/local/bin/`
5. Install bundled `mkcert` (if not already present), generate TLS certificates for `cube.app`
6. Start MySQL and Redis via Docker Compose
7. Build and start the CubeProxy container
8. Start CoreDNS and configure host DNS routing for `cube.app`
9. Start host processes: cubemaster, cube-api, cubelet
10. Run a health check (if `ONE_CLICK_RUN_QUICKCHECK=1`)

After installation, the installer symlinks `cubemastercli` and `cubecli` into `/usr/local/bin`.

#### Adding Compute Nodes (Multi-Node Cluster)

To scale beyond a single machine, you can add compute-only nodes that register to this control node. See the [Multi-Node Cluster Deployment](./multi-node-deploy.md) guide for full instructions.

## Verifying the Deployment

### Health Check

```bash
sudo ./smoke.sh
```

This runs `quickcheck.sh` and verifies that the `cube-api /health` endpoint is responding.

For compute-node health checks, see [Multi-Node Cluster Deployment — Verifying the Deployment](./multi-node-deploy.md#verifying-the-deployment).

### Test with E2B SDK

Set the following environment variables on your client machine:

```bash
export CUBE_TEMPLATE_ID=<your-template-id>
export E2B_API_URL=http://<target-host>:3000
export E2B_API_KEY=e2b_000000
export SSL_CERT_FILE=/root/.local/share/mkcert/rootCA.pem
```

| Variable | Description |
|----------|-------------|
| `CUBE_TEMPLATE_ID` | Sandbox template ID, required by all examples |
| `E2B_API_URL` | Cube API address; without this the SDK will contact the official E2B cloud |
| `E2B_API_KEY` | The SDK requires a non-empty value; any string works for local deployments |
| `SSL_CERT_FILE` | Path to the mkcert CA root certificate, needed for HTTPS connections |

**Run code**

```python
import os
from e2b_code_interpreter import Sandbox

template_id = os.environ["CUBE_TEMPLATE_ID"]

with Sandbox.create(template=template_id) as sandbox:
    result = sandbox.run_code("print('Hello from Cube Sandbox!')")
    print(result)
```

**Run a shell command**

```python
import os
from e2b_code_interpreter import Sandbox

template_id = os.environ["CUBE_TEMPLATE_ID"]

with Sandbox.create(template=template_id) as sandbox:
    result = sandbox.commands.run("echo hello cube")
    print(result.stdout)
```

**Read a file inside the sandbox**

```python
import os
from e2b_code_interpreter import Sandbox

template_id = os.environ["CUBE_TEMPLATE_ID"]

with Sandbox.create(template=template_id) as sandbox:
    content = sandbox.files.read("/etc/hosts")
    print(content)
```

For more examples, see the example scripts under `CubeAPI/examples/` in the repository.

## Common Operations

### Stop All Services

```bash
sudo ./down.sh
```

This stops all host processes (cubelet, cubemaster, cube-api), Docker containers (CubeProxy, CoreDNS, MySQL, Redis), and rolls back the `cube.app` DNS routing configuration.

### Uninstall

A complete uninstall removes CubeSandbox services, containers, volumes, network configuration, runtime data, and logs. Existing templates, sandboxes, and snapshots are also deleted, so back up anything you need first.

```bash
sudo /usr/local/services/cubetoolbox/scripts/one-click/uninstall.sh
sudo /usr/local/services/cubetoolbox/scripts/one-click/uninstall.sh check
```

Once the check passes and you no longer need the uninstall script or installed bundle, remove the preserved toolbox directory manually:

```bash
sudo rm -rf /usr/local/services/cubetoolbox
```

> The uninstall script does not delete Cube-related Docker images. To remove them as well, follow the command printed by the script.

### Upgrade or reinstall

On a machine that already has CubeSandbox, running `install.sh` again defaults
to a **config-preserving upgrade** (it keeps `/usr/local/services/cubetoolbox/.one-click.env`).
On a TTY the installer asks `[Y/n]`; non-interactive runs upgrade without prompting.
To wipe the existing configuration and fully reinstall, pass `--mode=install`.

### View Logs

| Component | Log Path |
|-----------|----------|
| cube-api | `/data/log/CubeAPI/` |
| CubeMaster | `/data/log/CubeMaster/` |
| Cubelet | `/data/log/Cubelet/` |
| CubeShim | `/data/log/CubeShim/` |
| Hypervisor (VMM) | `/data/log/CubeVmm/` |
| CubeProxy | `/data/log/cube-proxy/` |
| Runtime PID files | `/var/run/cube-sandbox-one-click/` |
| Process stdout/stderr | `/var/log/cube-sandbox-one-click/` |

## Configuration Reference

Install-time configuration is managed through the `.env` file copied from `env.example`. Build-time options live in `build.env` (copied from `build.env.example`) on the build machine.

### Build-time Options

Copy `deploy/one-click/build.env.example` to `deploy/one-click/build.env` and set overrides there (or export them in the shell).

| Variable | Default | Description |
|----------|---------|-------------|
| `BUILDER_IMAGE` | `cube-sandbox-builder:latest` | Docker image used for compilation |
| `ONE_CLICK_CUBEMASTER_BUILD_MODE` | `local` | Build mode for CubeMaster (`local` = compile from source) |
| `ONE_CLICK_CUBELET_BUILD_MODE` | `local` | Build mode for Cubelet |
| `ONE_CLICK_CUBE_API_BUILD_MODE` | `local` | Build mode for cube-api |
| `ONE_CLICK_CUBE_AGENT_BUILD_MODE` | `local` | Build mode for cube-agent |
| `ONE_CLICK_CUBE_INIT_BUILD_MODE` | `local` | Build mode for cube-init |
| `ONE_CLICK_CUBE_SHIM_BUILD_MODE` | `local` | Build mode for CubeShim |
| `ONE_CLICK_CUBE_KERNEL_VMLINUX` | `assets/kernel-artifacts/vmlinux` | Path to the vmlinux kernel file |

You can also point to prebuilt binaries to skip compilation:

| Variable | Description |
|----------|-------------|
| `ONE_CLICK_CUBEMASTER_BIN` | Path to prebuilt cubemaster binary |
| `ONE_CLICK_CUBEMASTERCLI_BIN` | Path to prebuilt cubemastercli binary |
| `ONE_CLICK_TEMPLATECENTER_BIN` | Path to prebuilt templatecenter binary |
| `ONE_CLICK_CUBELET_BIN` | Path to prebuilt cubelet binary |
| `ONE_CLICK_CUBECLI_BIN` | Path to prebuilt cubecli binary |
| `ONE_CLICK_CUBE_API_BIN` | Path to prebuilt cube-api binary |
| `ONE_CLICK_CUBE_AGENT_BIN` | Path to prebuilt cube-agent binary (packaged into cube-agent.ext4) |
| `ONE_CLICK_CUBE_INIT_BIN` | Path to prebuilt cube-init binary (injected as guest `/sbin/init`) |

| `ONE_CLICK_CUBESHIM_BIN` | Path to prebuilt containerd-shim-cube-rs binary |
| `ONE_CLICK_CUBE_RUNTIME_BIN` | Path to prebuilt cube-runtime binary |
| `ONE_CLICK_MKCERT_BIN` | Override path to mkcert binary at build time (default: bundled `assets/bin/mkcert`) |
| `ONE_CLICK_VOLUME_S3_BUILD_MODE` | Build mode for the S3 volume plugin (default `local`) |
| `ONE_CLICK_VOLUME_S3_BIN` | Override path to a prebuilt `cube-volume-s3`; skips the pack-time build |

Build-performance knobs (all optional):

| Variable | Default | Description |
|----------|---------|-------------|
| `ONE_CLICK_BUILD_JOBS` | auto | Max concurrent component build tracks. Auto = min of CPU count and available-memory/3GiB (available memory respects the cgroup limit when building in a container). Set `1` for a fully serial build, or a large value to uncap. |
| `ONE_CLICK_DISABLE_PIGZ` | empty | Set to `1` to force portable single-threaded `gzip` for tarballs instead of `pigz` (parallel gzip), e.g. when a consistent single-tool compressor is preferred over pigz's parallel block framing. |
| `ONE_CLICK_SEQUENTIAL_WEB_BUILD` | empty | Set to `1` to build the WebUI synchronously instead of overlapping it with the guest-image build. |
| `CUBE_BUILD_TIME` | HEAD commit date (UTC) | Build timestamp embedded in binaries and recorded as `built_at` in `release-manifest.json` / `VERSION.txt`. Defaults to the HEAD commit date so repeated builds on the same commit are byte-identical and reuse incremental caches; override with a literal timestamp (e.g. `2026-01-01T00:00:00Z`) for a wall-clock value. |

### Target Machine Options

| Variable | Default | Description |
|----------|---------|-------------|
| `ONE_CLICK_DEPLOY_ROLE` | `control` | Deployment role: `control` for single-node (default). For compute-only nodes, see [Multi-Node Cluster Deployment](./multi-node-deploy.md) |
| `ONE_CLICK_CONTROL_PLANE_IP` | empty | Compute-node mode only. See [Multi-Node Cluster Deployment](./multi-node-deploy.md#step-2-configure-environment-variables) |
| `ONE_CLICK_CONTROL_PLANE_CUBEOPS_ADDR` | empty | Compute-node mode only. Cubelet registers against CubeOps on port 3010. See [Multi-Node Cluster Deployment](./multi-node-deploy.md#step-2-configure-environment-variables) |
| `CUBE_SANDBOX_NODE_IP` | auto-detected from `eth0` | Node's primary network interface IP. Auto-detected if unset; set explicitly if your interface differs. |
| `CUBE_SANDBOX_NETWORK_CIDR` | `192.168.0.0/18` | cubevs local network CIDR for sandbox IP allocation. IPv4 CIDR format (e.g., `10.100.0.0/18`), mask range /16–/24. Conflicts with host interfaces, routes, or resolver nameservers abort installation during preflight. Uses the fixed default when unset. |
| `CUBE_SANDBOX_NETWORK_CIDR_SKIP_CONFLICT_CHECK` | `0` | Set to `1` to skip CIDR conflict detection for the default or custom sandbox CIDR (not recommended). |
| `CUBE_SANDBOX_DNS_SERVERS` | Package defaults on install; existing settings on upgrade | Default sandbox DNS on this node. Separate IPs with commas, for example `10.0.0.53,10.0.0.54`. Omit the variable to use the default; do not set it to an empty string. |
| `CUBELET_GLOBAL_EGRESS_DENY_ENABLED` | `false` | Enable global denylist enforcement on this compute node (writes Cubelet `common.global_egress_deny_enabled`; does not affect the allowlist). Preserves the live `conf.yaml` value on upgrade when unset. |
| `CUBE_OPS_GLOBAL_EGRESS_INITIAL_DENY_OUT` | empty | Empty uses 14 built-in IPv4 ranges. Use `[]` for none or a comma-separated list of IPv4 CIDRs to replace the defaults. |
| `CUBE_OPS_GLOBAL_EGRESS_INITIAL_ALLOW_OUT` | empty | Comma-separated extra grants, for example `10.0.0.123:123:udp,10.0.0.80:443:tcp`. Empty adds no extra grants but still includes platform IPv4 DNS (TCP/UDP 53). |
| `ONE_CLICK_RUN_QUICKCHECK` | `1` | Run health check after installation |
| `ONE_CLICK_RUNTIME_DIR` | `/var/run/cube-sandbox-one-click` | PID and runtime files directory |
| `ONE_CLICK_LOG_DIR` | `/var/log/cube-sandbox-one-click` | Process stdout/stderr log directory |

The control node uses the two `CUBE_OPS_GLOBAL_EGRESS_*` settings only to [initialize the global policy](./network-policy.md#first-bootstrap-and-upgrades). They do not overwrite a stored policy. DNS settings from separate compute nodes are not collected automatically. Update an existing policy through the CLI or API and allow both old and new resolvers before [changing platform DNS](./network-policy.md#changing-platform-dns). Per-node denylist enforcement is controlled via `CUBELET_GLOBAL_EGRESS_DENY_ENABLED` (or by hot-editing `common.global_egress_deny_enabled` in `Cubelet/dynamicconf/conf.yaml`).

### Database and Cache

| Variable | Default | Description |
|----------|---------|-------------|
| `CUBE_SANDBOX_MYSQL_CONTAINER` | `cube-sandbox-mysql` | MySQL container name |
| `CUBE_SANDBOX_REDIS_CONTAINER` | `cube-sandbox-redis` | Redis container name |
| `CUBE_SANDBOX_MYSQL_PORT` | `3306` | MySQL port |
| `CUBE_SANDBOX_REDIS_PORT` | `6379` | Redis port |
| `CUBE_SANDBOX_MYSQL_ROOT_PASSWORD` | `cube_root` | MySQL root password |
| `CUBE_SANDBOX_MYSQL_DB` | `cube_mvp` | MySQL database name |
| `CUBE_SANDBOX_MYSQL_USER` | `cube` | MySQL user |
| `CUBE_SANDBOX_MYSQL_PASSWORD` | `cube_pass` | MySQL user password |
| `CUBE_SANDBOX_REDIS_PASSWORD` | `ceuhvu123` | Redis password |

### CubeProxy and DNS

| Variable | Default | Description |
|----------|---------|-------------|
| `CUBE_PROXY_ENABLE` | `1` | Enable CubeProxy (must be `1` for one-click) |
| `CUBE_PROXY_HTTPS_PORT` | `443` | CubeProxy HTTPS listen port |
| `CUBE_PROXY_HTTP_PORT` | `80` | CubeProxy HTTP listen port; the systemd post-start TCP listener check follows this port |
| `CUBE_PROXY_GRPC_PORT` | `9090` | CubeProxy plaintext gRPC (HTTP/2) listen port |
| `CUBE_EGRESS_ADMIN_PORT` | `9091` | CubeEgress loopback admin API port (policy push); install.sh also patches Cubelet `cube_egress_admin_url` |
| `CUBE_PROXY_DNS_ENABLE` | `1` | Enable CoreDNS (must be `1` for one-click) |
| `CUBE_PROXY_DNS_ANSWER_IP` | `${CUBE_SANDBOX_NODE_IP}` | IP returned by CoreDNS for `cube.app` |
| `CUBE_PROXY_COREDNS_BIND_ADDR` | `127.0.0.54` | CoreDNS bind address |

### Process Addresses

| Variable | Default | Description |
|----------|---------|-------------|
| `CUBEMASTER_ADDR` | `127.0.0.1:8089` | CubeMaster listen address |
| `CUBE_API_BIND` | `0.0.0.0:3000` | cube-api listen address |
| `CUBE_API_HEALTH_ADDR` | `127.0.0.1:3000` | cube-api health check address |
| `CUBE_API_SANDBOX_DOMAIN` | `cube.app` | Sandbox domain for CubeProxy routing |

### Docker Mirror (Optional)

| Variable | Default | Description |
|----------|---------|-------------|
| `ONE_CLICK_ENABLE_TENCENT_DOCKER_MIRROR` | `1` | Enable Tencent Cloud Docker registry mirror |
| `ONE_CLICK_TENCENT_DOCKER_MIRROR_URL` | `https://mirror.ccs.tencentyun.com` | Mirror URL |

## Installed Directory Structure

After installation, the deployment is located at `/usr/local/services/cubetoolbox/`:

```
/usr/local/services/cubetoolbox/
├── CubeAPI/bin/cube-api                  # E2B-compatible API server
├── CubeMaster/
│   ├── bin/cubemaster                # Orchestration service
│   ├── bin/cubemastercli             # CLI tool
│   └── conf.yaml                     # CubeMaster configuration
├── Cubelet/
│   ├── bin/cubelet                   # Node agent
│   ├── bin/cubecli                   # CLI tool
│   ├── config/                       # Cubelet configuration
│   └── dynamicconf/                  # Dynamic configuration
├── cube-shim/bin/
│   ├── containerd-shim-cube-rs       # containerd shim
│   └── cube-runtime                  # Runtime binary
├── cube-image/
│   └── cube-guest-image-cpu.img      # Guest VM image
├── cube-kernel-scf/                  # Kernel artifacts
├── cubeproxy/                        # CubeProxy Docker Compose and configs
├── coredns/                          # CoreDNS Docker Compose
├── support/                          # MySQL/Redis Docker Compose + bundled mkcert
├── sql/                              # Database schema and seed data
├── scripts/one-click/                # Runtime management scripts
└── .one-click.env                    # Active environment configuration
```

## Troubleshooting

### Docker Not Installed or Not Running

```
Error: required command not found: docker
```

Install Docker following the [official documentation](https://docs.docker.com/engine/install/) and ensure the Docker daemon is running:

```bash
sudo systemctl start docker
sudo systemctl enable docker
```

### KVM Not Available

If `/dev/kvm` does not exist, KVM is not enabled. Ensure you are running on a physical machine (not a VM) and that the kernel supports KVM:

```bash
# Check KVM support
lsmod | grep kvm
```

For Intel CPUs, you need `kvm_intel`; for AMD, `kvm_amd`.

### DNS Routing Failure

The install script configures `cube.app` split DNS via `systemd-resolved` or `NetworkManager + dnsmasq`. If neither is available, installation will fail.

**Workaround**: Manually add DNS entries for `*.cube.app` pointing to `CUBE_SANDBOX_NODE_IP` in `/etc/hosts` or your DNS server.

### mkcert Not Working

The `mkcert` binary is bundled inside the release package and automatically installed to `/usr/local/bin/mkcert` during deployment. If you need to use a different version, either pre-install `mkcert` to the system PATH before running `install.sh`, or override the binary at build time via the `ONE_CLICK_MKCERT_BIN` environment variable.

### MySQL/Redis Container Startup Failure

Check Docker logs:

```bash
docker logs cube-sandbox-mysql
docker logs cube-sandbox-redis
```

Common causes:
- Port conflicts (3306 or 6379 already in use)
- Insufficient disk space for Docker volumes
- Docker daemon issues

## Known Limitations

- If `vmlinux` is missing from `assets/kernel-artifacts/`, the build will fail immediately.
- If the build machine's `mkfs.ext4` does not support the `-d` flag, guest image generation will fail.
- `cube-snapshot/spec.json` is not a mandatory artifact in the current one-click release; missing it will cause a warning but not block startup.
- Environments lacking both `systemd-resolved` and `NetworkManager` are not currently supported for automatic DNS configuration.
