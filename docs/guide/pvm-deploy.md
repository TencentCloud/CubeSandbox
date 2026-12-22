# PVM Deployment

> **When to use this guide:** Use it for an x86_64 cloud server that does not initially expose `/dev/kvm`, or for an ARM64 host configured to run ARM PVM. For a standard KVM deployment that does not use PVM, refer to [Quick Start](./quickstart.md) or [Self-Build Deployment](./self-build-deploy.md) instead.

::: warning Production Use
If you plan to use Cube Sandbox in a production environment, please refer to the [Network Hardening](./network-hardening.md) guide to secure your deployment before exposing services to untrusted networks.
:::

PVM enables you to deploy Cube Sandbox on an **ordinary cloud server**, with all sandbox instances running inside PVM-backed Micro-VMs.

Compared to a standard deployment, PVM adds only two extra steps:

1. Install the PVM host kernel and reboot
2. Pass `CUBE_PVM_ENABLE=1` when running the Cube Sandbox installer

::: tip Production-ready
Tencent Cloud has deployed PVM instances at scale in production environments, with reliability validated in production. The improvements have been open-sourced in the [OpenCloudOS kernel](https://gitee.com/OpenCloudOS/OpenCloudOS-Kernel.git).
:::

::: details What is PVM? (Technical background)
PVM (Pagetable-based Virtual Machine) is a **page-table-based nested virtualization framework** built on top of KVM. Unlike conventional nested virtualization, PVM does not require the host hypervisor to expose hardware virtualization extensions (Intel VT-x / AMD-V) to the guest. Instead, it uses a minimal shared memory region between the guest and the guest hypervisor, combined with an efficient shadow page table design, to handle privilege-level transitions and memory virtualization — all transparently to the host hypervisor.

PVM was originally proposed in the paper [*PVM: Efficient Shadow Paging for Deploying Secure Containers in Cloud-native Environment*](https://dl.acm.org/doi/10.1145/3600006.3613158). Tencent Cloud has since made extensive improvements in features, performance, and bug fixes, and has open-sourced the work in the [OpenCloudOS kernel](https://gitee.com/OpenCloudOS/OpenCloudOS-Kernel.git) for the community. Over the years, we have deployed a large number of PVM instances in Tencent Cloud production environments, and their reliability has been validated in production.
:::

## Prerequisites

- **x86_64 or aarch64 (ARM64)** Linux server (cloud server or physical machine)
- **Root access**
- On x86_64, no initial `/dev/kvm` is required — PVM provides KVM capability after the kernel switch
- On ARM64, the CPU must implement the `FEAT_E0PD` architectural feature, the PVM host kernel must be booted with `kvm-arm.mode=pvm`, and `/dev/kvm` must appear as a character device before Cube Sandbox is installed
- All other requirements are the same as [Quick Start](./quickstart.md#prerequisites) (≥ 8 GB RAM, XFS-capable storage for `/data/cubelet`, etc.)

::: warning ARM PVM host requirement
ARM PVM currently requires an ARM CPU that implements `FEAT_E0PD`; CPUs without this architectural feature are not supported. Installing the guest kernel alone does not enable ARM PVM. Add `kvm-arm.mode=pvm` to the **PVM host kernel command line**, reboot, and verify both the active command line and KVM device:

```bash
grep -qw 'kvm-arm.mode=pvm' /proc/cmdline
test -d /sys/module/kvm/pvm
test -c /dev/kvm && ls -l /dev/kvm
```

Do not continue with Cube Sandbox installation if any command fails. A missing `/sys/module/kvm/pvm` or `/dev/kvm` means the ARM PVM host is not ready; check the bootloader configuration, active host kernel, and host kernel PVM support first.
:::

::: warning Run all commands as root
Every command in this guide must be run as **root**. Switch to the root user first:

```bash
sudo su root
```

Then run all subsequent commands directly in the root shell.
:::

## Step 0: Provision a Cloud Server

Provision an **x86_64 or ARM64** server that meets the prerequisites above. On ARM64, confirm that the CPU provides `FEAT_E0PD` and that the host kernel supports ARM PVM; the generic x86_64 PVM packages described below do not provide that support.

**OpenCloudOS 9 (RPM-based) is the recommended OS for the packaged x86_64 path.** The Cube Sandbox PVM host kernel is built on the OpenCloudOS kernel, so choosing OpenCloudOS 9 gives the best compatibility with the fewest distribution-specific differences to handle. Other mainstream distributions — Ubuntu, Debian, CentOS, etc. — are equally supported; just follow the corresponding section below.

> 📌 **Shortcut for OpenCloudOS 9 users**
> The Cube PVM host kernel package is also available on the official OpenCloudOS yum repository — `dnf install` installs it directly, no manual rpm download needed, and the whole deployment takes about 5 commands.
> 👉 [One-command CubeSandbox deployment on OpenCloudOS 9 — walkthrough (Chinese)](https://mp.weixin.qq.com/s/oGAaUpze_uB_uzyvuYJSIg)

::: tip Recommended specifications
- CPU: ≥ 4 cores
- RAM: ≥ 8 GB
- System disk: ≥ 50 GB (attaching a dedicated data disk for `/data/cubelet` is recommended)
:::

## Step 1: Install the PVM Host Kernel

::: warning ARM64 host kernel provisioning
The RPM/DEB package instructions below currently describe the x86_64 PVM host kernel. ARM PVM users must provision an ARM64 PVM-capable host kernel separately, add `kvm-arm.mode=pvm` to its kernel command line, reboot into that kernel, and confirm `test -c /dev/kvm` succeeds before continuing to Step 2.
:::

### Download the kernel package

The PVM host kernel package is published on dedicated `kernel-release-*` Releases — download the latest main package from the release page:

1. Open the [GitHub Releases page](https://github.com/TencentCloud/CubeSandbox/releases?q=kernel-release-&expanded=true) (or the [CNB mirror](https://cnb.cool/CubeSandbox/CubeSandbox/-/releases) for mainland China — filter by `kernel-release` there), and open the newest `kernel-release-*` release
2. Download the **main packages** for your distribution:
   - RPM-based (OpenCloudOS, RHEL, CentOS, TencentOS, Fedora): `kernel-*`, `kernel-core-*`, `kernel-modules-*`, `kernel-devel-*` and `kernel-headers-*` (all `*.cubesandbox.oc9.x86_64.rpm`)
   - DEB-based (Ubuntu, Debian): `linux-image-*opencloudos9.cubesandbox.pvm.host*_amd64.deb`

<small>Other debug and tool packages (such as `-debuginfo`, `-dbg`, `perf`, etc.) are not needed.</small>

### RPM-based (OpenCloudOS, RHEL, CentOS, TencentOS, Fedora)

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

# Replace <index> with the number shown for the PVM kernel
grubby --set-default-index=<index>

# Verify
grubby --default-kernel
```

Configure the required kernel boot parameters:

```bash
bash <(curl -fsSL \
  https://raw.githubusercontent.com/TencentCloud/CubeSandbox/master/deploy/pvm/grub/host_grub_config.sh)
```

### DEB-based (Ubuntu, Debian)

Install the downloaded package:

```bash
dpkg -i linux-image-*opencloudos9.cubesandbox.pvm.host*.deb
```

Set the PVM kernel as the default boot entry:

```bash
# List installed kernels and note the PVM kernel version string
ls /boot/vmlinuz-*

# Point GRUB to the PVM kernel (the version string is read automatically)
KVER="$(ls /boot/vmlinuz-*opencloudos9.cubesandbox.pvm.host* | sed 's|/boot/vmlinuz-||' | tail -1)"
sed -i "s|^GRUB_DEFAULT=.*|GRUB_DEFAULT=\"Advanced options for Ubuntu>Ubuntu, with Linux ${KVER}\"|" \
  /etc/default/grub
```

Configure the required kernel boot parameters (the script also calls `update-grub`, applying the default-entry change above):

```bash
bash <(curl -fsSL \
  https://raw.githubusercontent.com/TencentCloud/CubeSandbox/master/deploy/pvm/grub/host_grub_config.sh)
```

### Reboot and Verify

```bash
reboot
```

After rebooting, verify the PVM host according to its architecture.

For **x86_64**, confirm the packaged PVM kernel is active and load its KVM module:

```bash
uname -r
# Expected output contains: cubesandbox
# (RPM: e.g. 6.6.117-45.20.cubesandbox.oc9.x86_64; DEB: *-opencloudos9.cubesandbox.pvm.host*)

modprobe kvm_pvm
lsmod | grep kvm_pvm
test -c /dev/kvm && ls -l /dev/kvm

echo 'kvm_pvm' > /etc/modules-load.d/kvm-pvm.conf
```

For **ARM64**, confirm the required host mode is active and `/dev/kvm` is a character device:

```bash
uname -r
grep -qw 'kvm-arm.mode=pvm' /proc/cmdline
test -c /dev/kvm && ls -l /dev/kvm
```

Do not run `modprobe kvm_pvm` on ARM64; that module step belongs to the x86_64 PVM host path.

::: tip Already have Cube Sandbox installed?
If you have a running Cube Sandbox installation using the standard kernel, **you do not need to reinstall it**. Simply reboot into the PVM kernel and proceed to [Step 2](#step-2-install-cube-sandbox-with-pvm-enabled).
:::

## Step 2: Install Cube Sandbox with PVM Enabled

::: tip Why `CUBE_PVM_ENABLE=1`?
The release bundle ships two guest kernels: a standard one (`vmlinux-bm`) and a PVM-optimized one (`vmlinux-pvm`). Setting `CUBE_PVM_ENABLE=1` tells the installer to point the active `vmlinux` symlink at `vmlinux-pvm`. Without this flag, `vmlinux-bm` is selected and PVM has no effect.
:::

### Option A: Online Install (Recommended on `x86_64`)

The online install script downloads the release bundle to a temporary directory before running `install.sh`. Because the temporary directory contains no `.env` file, the `CUBE_PVM_ENABLE=1` environment variable takes effect directly.

> **ARM64 (`aarch64`) note:** `online-install.sh` auto-discovers `x86_64` (`amd64`) release bundles only. On ARM64, either pass `--url=<arm64-bundle-url>` to `online-install.sh` or use [Option B](#option-b-manual-download) with the `arm64` tarball.

```bash
# Using GitHub (default)
curl -sL https://github.com/tencentcloud/CubeSandbox/raw/master/deploy/one-click/online-install.sh \
  | CUBE_PVM_ENABLE=1 bash
```

```bash
# Using the CN mirror for faster downloads in mainland China
curl -sL https://cnb.cool/CubeSandbox/CubeSandbox/-/git/raw/master/deploy/one-click/online-install.sh \
  | CUBE_PVM_ENABLE=1 MIRROR=cn bash
```

To explicitly set the node IP (recommended on machines with multiple network interfaces):

```bash
curl -sL https://github.com/tencentcloud/CubeSandbox/raw/master/deploy/one-click/online-install.sh \
  | CUBE_PVM_ENABLE=1 bash -s -- --node-ip=<your-server-ip>
```

### Option B: Manual Download

Download `cube-sandbox-one-click-<version>-<arch>.tar.gz` (`amd64` or `arm64`) from [GitHub Releases](https://github.com/TencentCloud/CubeSandbox/releases), extract it, and pass the environment variable inline:

```bash
tar -xzf cube-sandbox-one-click-<version>-<arch>.tar.gz
cd cube-sandbox-one-click-<version>-<arch>

# The extracted directory contains no .env file, so the env variable takes effect
CUBE_PVM_ENABLE=1 ./install.sh
```

::: warning env file override pitfall
If you followed the developer guide and ran `cp env.example .env`, a `.env` file now exists in the directory with the default value `CUBE_PVM_ENABLE=0`. The installer `source`s this file, which **overrides** any same-named variable exported from the parent shell, silently disabling PVM.

To fix this, update the `.env` file before running the installer:

```bash
sed -i 's/^CUBE_PVM_ENABLE=0/CUBE_PVM_ENABLE=1/' .env
grep CUBE_PVM_ENABLE .env   # Verify: expected CUBE_PVM_ENABLE=1

./install.sh
```
:::

### Confirm a Successful Install

The install log should contain:

```
[one-click] CUBE_PVM_ENABLE=1, selected PVM guest kernel: .../cube-kernel-scf/vmlinux -> vmlinux-pvm
```

## Step 3: Verify the PVM Environment

```bash
# Confirm PVM is enabled in the runtime configuration
grep CUBE_PVM_ENABLE /usr/local/services/cubetoolbox/.one-click.env
# Expected: CUBE_PVM_ENABLE=1

# Confirm /dev/kvm exists and is a character device
test -c /dev/kvm && ls -l /dev/kvm

# ARM PVM: confirm the required host kernel command-line parameter and sysfs marker are active
grep -qw 'kvm-arm.mode=pvm' /proc/cmdline
test -d /sys/module/kvm/pvm

# x86_64 PVM: confirm the PVM KVM module is loaded
lsmod | grep kvm_pvm
```

## Step 4: Create a Template and Get Started

With PVM up and running, the rest of the process is identical to a standard deployment. Follow [Step 3: Create a Template](./quickstart.md#step-3-create-a-template) in the Quick Start guide to create your first template and run a sandbox.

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

> The uninstall script does not uninstall the PVM host kernel or delete Cube-related Docker images. To remove the images as well, follow the command printed by the script.

## Troubleshooting

**Q1: Install log shows `selected ordinary guest kernel` instead of the PVM guest kernel**

**A:** This is almost always caused by a `.env` file containing `CUBE_PVM_ENABLE=0` overriding the environment variable. See the warning in [Option B](#option-b-manual-download) above.

---

**Q2: `/dev/kvm` does not exist or is not a character device**

**A:** First run `uname -r` to confirm that the intended PVM host kernel is active.

On **ARM64**, verify the required kernel command-line parameter and KVM PVM sysfs directory. If any check fails, fix the bootloader configuration or use an ARM PVM-capable host kernel, then reboot:

```bash
grep -qw 'kvm-arm.mode=pvm' /proc/cmdline
test -d /sys/module/kvm/pvm
test -c /dev/kvm
```

On **x86_64**, run `modprobe kvm_pvm` and verify the installed PVM kernel packages:

```bash
modprobe kvm_pvm
lsmod | grep kvm_pvm

# RPM-based (expect kernel, kernel-core, kernel-modules, kernel-devel and kernel-headers)
rpm -qa | grep cubesandbox

# DEB-based
dpkg -l | grep cubesandbox
```
