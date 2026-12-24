# Quick Start

Get a fully functional Cube Sandbox running in four steps — no source build required.

The steps below guide you through provisioning a cloud server, enabling KVM via PVM, and installing Cube Sandbox on that server.

⚠️ Follow this guide step by step — you can be up and running with Cube Sandbox in just a few minutes!

::: warning Production Use
If you plan to use Cube Sandbox in a production environment, please refer to the [Network Hardening](./network-hardening.md) guide to secure your deployment before exposing services to untrusted networks.
:::

::: tip Already have a server with KVM enabled?
If you already have an x86_64 or aarch64 (ARM64) Linux server with KVM enabled (bare-metal or physical machine), skip to [Bare-Metal Deployment](./bare-metal-deploy.md) to install directly without PVM.
:::

## Prerequisites

- **x86_64** cloud server (any standard cloud VM works — `/dev/kvm` not required)
- **Linux kernel ≥ 5.4** (`uname -r`)
- **Root access**
- Internet access (for downloading release packages and Docker images)
- **One-click lifecycle prerequisites:** select a CubeProxy image matching the release and provision the root-only `cubemaster.env` and `cube-proxy.env` role files in `/etc/cubesandbox/lifecycle` on the control host (on a fresh single-host install, the installer auto-generates them if absent). The route-cache admin credential belongs only to Proxy and Master. Follow the release's [one-click setup](https://github.com/tencentcloud/CubeSandbox/blob/master/deploy/one-click/README.md) for formats and permissions.

::: warning ARM64 (aarch64) hosts
This Quick Start uses **PVM** to enable KVM on standard cloud VMs, and the PVM host kernel is **x86_64-only** (release attachments are `*.x86_64.rpm` / `*_amd64.deb`). PVM does **not** support ARM64.

On **aarch64 (ARM64)**, use a machine that already exposes native KVM (a physical/bare-metal ARM64 server) and follow [Bare-Metal Deployment](./bare-metal-deploy.md) or [Self-Build Deployment](./self-build-deploy.md) instead — both support aarch64.
:::

### 🖥 Supported Systems

CubeSandbox binaries are built on **Ubuntu 20.04 (glibc 2.31)** — your system **must have glibc ≥ 2.31**, or the binaries won't run.

| OS | Status | Notes |
|---|---|---|
| 🏆 **OpenCloudOS 9** | ✅ Recommended | Best compatibility, XFS by default, production-ready |
| 🏆 **TencentOS 4** | ✅ Recommended | Best compatibility, XFS by default, production-ready |
| Ubuntu (20.04 / 22.04 / 24.04) | ✅ Tested | glibc 2.31+ — works. Requires manual [XFS setup →](https://github.com/TencentCloud/CubeSandbox/issues/311) |
| Other RPM-based (CentOS, RHEL, etc.) | ⚠️ Check glibc | Must have glibc ≥ 2.31 and XFS for `/data/cubelet` |
| Debian / WSL | ⚠️ Check glibc | Same requirements; see [XFS FAQ →](https://github.com/TencentCloud/CubeSandbox/issues/311) |

> ℹ️ **Why XFS?** CubeSandbox relies on XFS reflink for Copy-on-Write snapshots. Ubuntu / Debian / WSL default to ext4 — you must mount an XFS filesystem at `/data/cubelet`. See [FAQ #311](https://github.com/TencentCloud/CubeSandbox/issues/311) for step-by-step instructions.

::: warning 💾 Disk Space
**`/data/cubelet` must have at least 50 GB** of available disk space for the sandbox image and writable layers. If you plan to build multiple templates or custom images, **200 GB or more is recommended**.
:::

## Step 1: Provision a Cloud Server & Install the PVM Kernel

### Provision a Cloud Server

Provision an **x86_64** cloud server — no special requirements.

**Recommended OS: OpenCloudOS 9** (RPM-based). Cube Sandbox's PVM host kernel is built on the OpenCloudOS kernel, so OpenCloudOS 9 offers the best compatibility without distribution-specific adjustments. Ubuntu, Debian, CentOS, and other mainstream distributions are also supported.

| Config | CPU | RAM | Disk |
| --- | --- | --- | --- |
| Functional experience | ≥ 4 cores | ≥ 8 GB | ≥ 50 GB |
| Recommended | 32 cores | 64 GB | ≥ 200 GB |

::: warning Run all commands as root
Every command in this guide must be executed as **root**. Switch to root first:

```bash
sudo su root
```

:::

### Install the PVM Host Kernel

#### Download the kernel package

The PVM host kernel package is published on dedicated `kernel-release-*` Releases — download the latest main package from the release page:

1. Open the [GitHub Releases page](https://github.com/TencentCloud/CubeSandbox/releases?q=kernel-release-&expanded=true) (or the [CNB mirror](https://cnb.cool/CubeSandbox/CubeSandbox/-/releases) for mainland China — filter by `kernel-release` there), and open the newest `kernel-release-*` release
2. Download the **main packages** for your distribution:
   - RPM-based: `kernel-*`, `kernel-core-*`, `kernel-modules-*`, `kernel-devel-*` and `kernel-headers-*` (all `*.cubesandbox.oc9.x86_64.rpm`)
   - DEB-based: `linux-image-*opencloudos9.cubesandbox.pvm.host*_amd64.deb`

<small>Other debug and tool packages (such as `-debuginfo`, `-dbg`, `perf`, etc.) are not needed.</small>

#### RPM-based (OpenCloudOS, RHEL, CentOS, TencentOS, Fedora)

Install the downloaded packages:

```bash
# Keep the previous kernel for rollback, and replace kernel-headers in place.
# --oldpackage allows installation when the host already runs a newer kernel.
rpm -ivh --oldpackage kernel-[0-9]*.rpm kernel-core-*.rpm kernel-modules-*.rpm kernel-devel-*.rpm
rpm -Uvh --oldpackage kernel-headers-*.rpm
```

Set the PVM kernel as the default boot entry:

```bash
# List installed kernels and find the index of the PVM kernel
grubby --info=ALL | grep -E "^kernel|^index"

# Replace <index> with the number from the output above for the PVM kernel
grubby --set-default-index=<index>

# Confirm the change
grubby --default-kernel
```

Configure kernel boot parameters:

```bash
curl -sL https://github.com/tencentcloud/CubeSandbox/raw/master/deploy/pvm/grub/host_grub_config.sh | bash
```

#### DEB-based (Ubuntu, Debian)

Install the downloaded package:

```bash
dpkg -i linux-image-*opencloudos9.cubesandbox.pvm.host*.deb
```

Set the PVM kernel as the default boot entry:

```bash
# List installed kernels to find the PVM kernel version string
ls /boot/vmlinuz-*

# Point GRUB default to the PVM kernel (replace with the actual version string from above)
KVER="$(ls /boot/vmlinuz-*opencloudos9.cubesandbox.pvm.host* | sed 's|/boot/vmlinuz-||' | tail -1)"
sed -i "s|^GRUB_DEFAULT=.*|GRUB_DEFAULT=\"Advanced options for Ubuntu>Ubuntu, with Linux ${KVER}\"|" \
  /etc/default/grub
```

Configure kernel boot parameters (the script internally calls `update-grub` to apply the GRUB changes above):

```bash
curl -sL https://github.com/tencentcloud/CubeSandbox/raw/master/deploy/pvm/grub/host_grub_config.sh | bash
```

### Reboot & Verify

```bash
reboot
```

After rebooting, confirm you're running the PVM kernel and the KVM module is loaded:

```bash
# Verify kernel version
uname -r
# Expected output contains: cubesandbox
# (RPM: e.g. 6.6.117-45.20.cubesandbox.oc9.x86_64; DEB: *-opencloudos9.cubesandbox.pvm.host*)

# Load the PVM KVM module
modprobe kvm_pvm

# Confirm the module is loaded
lsmod | grep kvm
# Expected output includes kvm_pvm
```

Enable `kvm_pvm` to load automatically at boot:

```bash
echo 'kvm_pvm' > /etc/modules-load.d/kvm-pvm.conf
```

::: details What is PVM? (Technical background)
PVM (Pagetable-based Virtual Machine) is a **page-table-based nested virtualization framework** built on top of KVM. Unlike traditional nested virtualization, PVM does not rely on the host hypervisor exposing Intel VT-x / AMD-V hardware virtualization extensions to the guest. Instead, it performs privilege-level switching and memory virtualization within the guest kernel layer through shared memory regions and shadow page tables — completely transparent to the host hypervisor.

Tencent Cloud has deployed PVM instances at scale in production, with reliability validated extensively. Improvements have been upstreamed to the [OpenCloudOS kernel](https://gitee.com/OpenCloudOS/OpenCloudOS-Kernel.git).

For complete PVM deployment details, see [PVM Deployment](./pvm-deploy.md).
:::

## Step 2: Install

Run as root:

```bash
curl -sL https://github.com/tencentcloud/CubeSandbox/raw/master/deploy/one-click/online-install.sh | CUBE_PVM_ENABLE=1 bash
```

::: tip ARM64 (aarch64) hosts
The installer detects the host architecture and downloads the matching bundle (`amd64` on x86_64, `arm64` on aarch64). On ARM64 hosts run the same command **without** `CUBE_PVM_ENABLE` **and without** `MIRROR=cn` (the mirror's `latest.json` does not carry an `arm64` bundle yet, so the installer refuses that entry): PVM is x86_64-only, and ARM64 hosts need bare metal with native KVM (`/dev/kvm`) instead — see [bare-metal deployment](./bare-metal-deploy.md#arm64-aarch64-hosts).
:::

::: tip Skipping Pre-download Preflight Checks
The online installer script performs lightweight pre-download checks for OS, memory, KVM, and `/data/cubelet` filesystem (requires XFS) to save your time.
If you need to bypass these early checks (e.g. in custom test environments), set the `ONE_CLICK_SKIP_PRECHECK=1` environment variable or pass the `--skip-precheck` argument:
```bash
# Option A: via environment variable
curl -sL https://github.com/tencentcloud/CubeSandbox/raw/master/deploy/one-click/online-install.sh | ONE_CLICK_SKIP_PRECHECK=1 CUBE_PVM_ENABLE=1 bash

# Option B: via argument
curl -sL https://github.com/tencentcloud/CubeSandbox/raw/master/deploy/one-click/online-install.sh | CUBE_PVM_ENABLE=1 bash -s -- --skip-precheck
```
⚠️ Note: Skipping the prechecks only affects the download behavior of `online-install.sh`. The authoritative system constraints in `install.sh` are still strictly enforced during actual deployment to ensure stability.
:::

::: details What gets installed
- E2B-compatible REST API listening on port `3000`
- CubeMaster, Cubelet with embedded network runtime, and CubeShim running as host processes
- MySQL and Redis managed via Docker Compose
- CubeProxy providing TLS (mkcert) and CoreDNS domain routing (`cube.app`)
:::

## Step 3: Create a Template

After installation, create a code interpreter template using a pre-built image:

```bash
cubemastercli tpl create-from-image \
  --image cube-sandbox-int.tencentcloudcr.com/cube-sandbox/sandbox-code:latest \
  --writable-layer-size 1G \
  --expose-port 49999 \
  --expose-port 49983 \
  --probe 49999
```

> **Registry note:** Use `cube-sandbox-int.tencentcloudcr.com/cube-sandbox/sandbox-code:latest` (recommended for international access). If you are in mainland China, use `cube-sandbox-cn.tencentcloudcr.com/cube-sandbox/sandbox-code:latest` instead.

::: warning Multi-Arch image availability
Currently only `sandbox-code:latest` is published as a **Multi-Arch** image (supporting both x86_64 and aarch64/ARM64). The other official Cube images hosted on `tencentcloudcr.com` are still being updated for Multi-Arch and may not yet run on your architecture. If you need an image for an architecture that isn't covered yet, build your own custom Multi-Arch image by combining [Creating Templates from OCI Images](./tutorials/template-from-image.md) with Docker's [Multi-platform builds](https://docs.docker.com/build/building/multi-platform/).
:::

Then monitor the build progress:

```bash
cubemastercli tpl watch --job-id <job_id>
```

⚠️ Note: the image is large; downloading, extracting, and building the template may take a while. Please be patient.

Wait for the command above to finish — the template status should become `READY`.

Take note of the **template ID** (`template_id`) from the output; you'll need it in the next step.

For the full template creation workflow and more options, see [Creating Templates from OCI Images](./tutorials/template-from-image.md).

## Step 4: Run Your First Agent Code

Install the Python SDK:

::: code-group
```bash [yum (RPM)]
yum install -y python3 python3-pip
```
```bash [apt (DEB)]
apt update && apt install -y python3 python3-pip
```
:::

```bash
pip install e2b-code-interpreter
```

Set environment variables:

```bash
export E2B_API_URL="http://127.0.0.1:3000"
export E2B_API_KEY="e2b_000000"
export CUBE_TEMPLATE_ID="<your-template-id>"
export SSL_CERT_FILE="/root/.local/share/mkcert/rootCA.pem"
```

| Variable | Description |
|------|------|
| `E2B_API_URL` | Points the E2B SDK to your local Cube Sandbox instead of the E2B cloud service |
| `E2B_API_KEY` | Required by the SDK; use any placeholder string for local deployment |
| `CUBE_TEMPLATE_ID` | The template ID obtained in Step 3 |
| `SSL_CERT_FILE` | Path to the mkcert CA root certificate, required for sandbox HTTPS connections |

Run code in an isolated sandbox:

```python
import os
from e2b_code_interpreter import Sandbox  # Use the E2B SDK directly!

# CubeSandbox seamlessly handles all requests under the hood
with Sandbox.create(template=os.environ["CUBE_TEMPLATE_ID"]) as sandbox:
    result = sandbox.run_code("print('Hello from Cube Sandbox, safely isolated!')")
    print(result)
```

For more end-to-end examples, see [Examples](./tutorials/examples.md).

## Uninstall

The one-click installation includes a complete uninstall script. It stops and removes CubeSandbox services, containers, volumes, network configuration, runtime data, and logs. Existing templates, sandboxes, and snapshots are also deleted, so back up anything you need first.

```bash
sudo /usr/local/services/cubetoolbox/scripts/one-click/uninstall.sh
```

After uninstalling, check the host for remaining CubeSandbox resources:

```bash
sudo /usr/local/services/cubetoolbox/scripts/one-click/uninstall.sh check
```

Once the check passes and you no longer need the uninstall script or installed bundle, remove the preserved toolbox directory manually:

```bash
sudo rm -rf /usr/local/services/cubetoolbox
```

> The uninstall script does not delete Cube-related Docker images. To remove them as well, follow the command printed by the script.

## Next Steps

- [Sandbox Basics](./getting-started.md) — Start by running Python code, then explore persistent storage, networking, snapshots, and recovery
- [Create Templates from OCI Images](./tutorials/template-from-image.md) — Customize sandbox environments
- [Bare-Metal Deployment](./bare-metal-deploy.md) — Already have a KVM-enabled server? Install directly
- [Multi-Node Cluster](./multi-node-deploy.md) — Scale across multiple machines
- [HTTPS & Domain Resolution](./https-and-domain.md) — TLS configuration options
- [Authentication](./authentication.md) — Enable API authentication

## Appendix: Build from Source

The steps above use a prebuilt release bundle. If you need to customize components, use a specific commit, or contribute to development, you can build the bundle yourself. See [Self-Build Deployment](./self-build-deploy.md) for full instructions.
