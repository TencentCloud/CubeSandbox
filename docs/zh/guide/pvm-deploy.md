# PVM 部署

> **适用场景：** 无法直接提供 `/dev/kvm` 的 x86_64 云服务器，或需要运行 ARM PVM 的 ARM64 宿主机。如果使用不启用 PVM 的标准 KVM 部署，请参阅[快速开始](./quickstart.md)或[本地构建部署](./self-build-deploy.md)。

::: warning 生产环境注意
如果您计划在生产环境中使用 Cube Sandbox，请参阅[网络加固](./network-hardening.md)指南，在将服务暴露到不可信网络之前完成安全加固。
:::

得益于 PVM，您可以在**普通的云服务器**上部署 Cube Sandbox，所有沙箱实例均运行在 PVM 支持的 Micro-VM 中。

与标准部署相比，PVM 部署只额外增加两个步骤：

1. 安装 PVM 宿主机内核并重启
2. 安装 Cube Sandbox 时传入 `CUBE_PVM_ENABLE=1`

::: tip 生产就绪
腾讯云已在生产环境大规模部署 PVM 实例，可靠性经过充分验证，并将改进成果开源至 [OpenCloudOS 内核](https://gitee.com/OpenCloudOS/OpenCloudOS-Kernel.git)。
:::

::: details 什么是 PVM？（技术原理）
PVM（Pagetable-based Virtual Machine）是一种**基于页表的嵌套虚拟化框架**，构建于 KVM 之上。与传统嵌套虚拟化不同，PVM 不依赖宿主 hypervisor 向 guest 暴露 Intel VT-x / AMD-V 等硬件虚拟化扩展，而是在 guest 内核层通过共享内存区域和影子页表（shadow page table）来完成特权级切换与内存虚拟化，对宿主 hypervisor 完全透明。

PVM 最初由论文 [《PVM: Efficient Shadow Paging for Deploying Secure Containers in Cloud-native Environment》](https://dl.acm.org/doi/10.1145/3600006.3613158) 提出。腾讯云在此基础上进行了大量功能与性能改进、bugfix，并将相关工作开源至 [OpenCloudOS 内核](https://gitee.com/OpenCloudOS/OpenCloudOS-Kernel.git)，供社区使用。数年来，我们已在腾讯云生产环境部署了大量 PVM 实例，其可靠性已经过生产验证。
:::

## 前置条件

- **x86_64 或 aarch64（ARM64）**架构的 Linux 服务器（云服务器或物理机均可）
- 有 **root 权限**
- x86_64 宿主机初始无需提供 `/dev/kvm`，切换 PVM 内核后由 PVM 提供 KVM 能力
- ARM64 CPU 必须具备 `FEAT_E0PD` 架构特性，宿主机必须使用 `kvm-arm.mode=pvm` 启动 PVM host 内核，并且在安装 Cube Sandbox 前确认 `/dev/kvm` 字符设备已正常出现
- 其余要求与[快速开始](./quickstart.md#前置条件)相同（内存 ≥ 8 GB、XFS 或可用于 `/data/cubelet` 的分区等）

::: warning ARM PVM 宿主机要求
ARM PVM 目前要求 ARM CPU 具备 `FEAT_E0PD` 架构特性，不支持缺少该特性的 CPU。仅安装 guest 内核不会自动启用 ARM PVM。必须在 **PVM host 内核命令行**中添加 `kvm-arm.mode=pvm`，重启后检查实际生效的命令行和 KVM 字符设备：

```bash
grep -qw 'kvm-arm.mode=pvm' /proc/cmdline
test -d /sys/module/kvm/pvm
test -c /dev/kvm && ls -l /dev/kvm
```

任一命令失败时，请勿继续安装 Cube Sandbox。若 `/sys/module/kvm/pvm` 或 `/dev/kvm` 不存在，说明 ARM PVM host 尚未就绪，应先检查 bootloader 配置、当前启动的 host 内核以及该内核的 PVM 支持。
:::

::: warning 以 root 身份执行所有操作
本文档中的所有命令均需在 **root** 用户下执行。请先切换到 root：

```bash
sudo su root
```

之后的所有命令直接在 root shell 中运行。
:::

## 第零步：购买云服务器

准备一台符合上述前置条件的 **x86_64 或 ARM64** 服务器。ARM64 平台还必须确认 CPU 具备 `FEAT_E0PD`，并且 host 内核支持 ARM PVM；下文介绍的通用 x86_64 PVM 内核包不提供该能力。

**使用已打包的 x86_64 安装路径时，推荐选择 OpenCloudOS 9**（RPM 系）。Cube Sandbox 的 PVM 宿主机内核基于 OpenCloudOS 内核构建，选用 OpenCloudOS 9 可获得最佳兼容性，且无需处理发行版差异。

> 📌 **OpenCloudOS 9 用户专属快捷路径**
> Cube PVM 宿主机内核包已上架 OpenCloudOS 官方 yum 仓库，无需手动下载 rpm， dnf install 一行命令可实现直装，整体部署只需 5 条命令。
> 👉 [在 OpenCloudOS 9 上一键部署 CubeSandbox 实测](https://mp.weixin.qq.com/s/oGAaUpze_uB_uzyvuYJSIg)

Ubuntu / Debian / CentOS 等其他主流发行版同样支持，按对应章节操作即可。

::: tip 规格建议
- CPU：≥ 4 核
- 内存：≥ 8 GB
- 系统盘：≥ 50 GB（推荐挂载额外数据盘用于 `/data/cubelet`）
:::

## 第一步：安装 PVM 宿主机内核

::: warning ARM64 host 内核准备
以下 RPM/DEB 安装说明目前针对 x86_64 PVM host 内核。ARM PVM 用户需要另行准备支持 ARM64 PVM 的 host 内核，在该内核的命令行中添加 `kvm-arm.mode=pvm`，重启进入该内核，并确认 `test -c /dev/kvm` 成功后再继续第二步。
:::

### 下载内核包

PVM 宿主机内核包发布在专属的 `kernel-release-*` Release 上，请到发布页下载最新的内核主包：

1. 打开 [CubeSandbox Releases 页面](https://cnb.cool/CubeSandbox/CubeSandbox/-/releases)，在过滤框输入 `kernel-release`，打开最新的一个
2. 按你的 Linux 发行版下载**内核主包**：
   - RPM 系（OpenCloudOS、RHEL、CentOS、TencentOS、Fedora）：`kernel-*`、`kernel-core-*`、`kernel-modules-*`、`kernel-devel-*`、`kernel-headers-*` 五个包（均为 `*.cubesandbox.oc9.x86_64.rpm`）
   - DEB 系（Ubuntu、Debian）：`linux-image-*opencloudos9.cubesandbox.pvm.host*_amd64.deb`

<small>其余调试与工具包（如 `-debuginfo`、`-dbg`、`perf` 等）无需下载。</small>

### RPM 系（OpenCloudOS、RHEL、CentOS、TencentOS、Fedora）

安装下载好的内核包：

```bash
# 保留旧内核以便回退，仅替换 kernel-headers；
# 若宿主机已有更高版本内核，--oldpackage 跳过版本号检查。
rpm -ivh --oldpackage kernel-[0-9]*.rpm kernel-core-*.rpm kernel-modules-*.rpm kernel-devel-*.rpm
rpm -Uvh --oldpackage kernel-headers-*.rpm
```

设置 PVM 内核为默认启动项：

```bash
# 查看已安装内核列表，找到 PVM 内核对应的序号
grubby --info=ALL | grep -E "^kernel|^index"

# 将 <index> 替换为上面输出中 PVM 内核对应的数字
grubby --set-default-index=<index>

# 确认设置生效
grubby --default-kernel
```

配置内核启动参数：

```bash
curl -sL https://cnb.cool/CubeSandbox/CubeSandbox/-/git/raw/master/deploy/pvm/grub/host_grub_config.sh | bash
```

### DEB 系（Ubuntu、Debian）

安装下载好的内核包：

```bash
dpkg -i linux-image-*opencloudos9.cubesandbox.pvm.host*.deb
```

设置 PVM 内核为默认启动项：

```bash
# 查看已安装的内核列表，确认 PVM 内核版本字符串
ls /boot/vmlinuz-*

# 将 GRUB 默认启动项指向 PVM 内核（将下面的内核版本替换为上一步看到的实际版本字符串）
KVER="$(ls /boot/vmlinuz-*opencloudos9.cubesandbox.pvm.host* | sed 's|/boot/vmlinuz-||' | tail -1)"
sed -i "s|^GRUB_DEFAULT=.*|GRUB_DEFAULT=\"Advanced options for Ubuntu>Ubuntu, with Linux ${KVER}\"|" \
  /etc/default/grub
```

配置内核启动参数（脚本内部会调用 `update-grub` 使上述设置生效）：

```bash
curl -sL https://cnb.cool/CubeSandbox/CubeSandbox/-/git/raw/master/deploy/pvm/grub/host_grub_config.sh | bash
```

### 重启并验证

```bash
reboot
```

重启后，按宿主机架构验证 PVM host。

对于 **x86_64**，确认已进入打包的 PVM 内核并加载对应 KVM 模块：

```bash
uname -r
# 期望输出包含：cubesandbox
# （RPM 例如 6.6.117-45.20.cubesandbox.oc9.x86_64；DEB 为 *-opencloudos9.cubesandbox.pvm.host*）

modprobe kvm_pvm
lsmod | grep kvm_pvm
test -c /dev/kvm && ls -l /dev/kvm

echo 'kvm_pvm' > /etc/modules-load.d/kvm-pvm.conf
```

对于 **ARM64**，确认必需的 host 模式已生效，并且 `/dev/kvm` 是字符设备：

```bash
uname -r
grep -qw 'kvm-arm.mode=pvm' /proc/cmdline
test -c /dev/kvm && ls -l /dev/kvm
```

ARM64 不应执行 `modprobe kvm_pvm`；该模块加载步骤仅适用于 x86_64 PVM host。

::: tip 已经安装过 Cube Sandbox？
如果你已通过一键部署安装了 Cube Sandbox 普通版，**无需重新安装全套服务**。重启进入 PVM 内核后直接跳到[第二步](#第二步-安装-cube-sandbox-启用-pvm)即可。
:::

## 第二步：安装 Cube Sandbox（启用 PVM）

::: tip 为什么需要 `CUBE_PVM_ENABLE=1`？
发布包中包含两份 guest 内核：普通版（`vmlinux-bm`）和 PVM 版（`vmlinux-pvm`）。`CUBE_PVM_ENABLE=1` 告知安装脚本将活跃软链接 `vmlinux` 指向 `vmlinux-pvm`。不设置此变量则默认指向 `vmlinux-bm`，PVM 不会生效。
:::

### 方式一：在线安装（`x86_64` 推荐）

在线安装脚本将发布包下载到临时目录再执行，安装目录中无 `.env` 文件，因此直接在命令前加 `CUBE_PVM_ENABLE=1` 即可生效。

> **ARM64（`aarch64`）说明：** `online-install.sh` 默认仅自动发现 `x86_64`（`amd64`）发布包。在 ARM64 机器上，请通过 `--url=<arm64-bundle-url>` 显式指定下载地址，或采用下方[方式二](#方式二-手动下载发布包)下载 `arm64` 发布包。

```bash
# 国内访问（推荐，从 CNB 拉取脚本）
curl -sL https://cnb.cool/CubeSandbox/CubeSandbox/-/git/raw/master/deploy/one-click/online-install.sh \
  | CUBE_PVM_ENABLE=1 MIRROR=cn bash
```

```bash
# 境外访问（从 GitHub 拉取脚本）
curl -sL https://github.com/tencentcloud/CubeSandbox/raw/master/deploy/one-click/online-install.sh \
  | CUBE_PVM_ENABLE=1 bash
```

如需手动指定节点 IP（多网卡机器建议显式指定）：

```bash
curl -sL https://cnb.cool/CubeSandbox/CubeSandbox/-/git/raw/master/deploy/one-click/online-install.sh \
  | CUBE_PVM_ENABLE=1 MIRROR=cn bash -s -- --node-ip=<你的服务器 IP>
```

### 方式二：手动下载发布包

从 [CubeSandbox Releases](https://cnb.cool/CubeSandbox/CubeSandbox/-/releases) 下载 `cube-sandbox-one-click-<version>-<arch>.tar.gz`（`amd64` 或 `arm64`），解压后直接传入环境变量安装：

```bash
tar -xzf cube-sandbox-one-click-<version>-<arch>.tar.gz
cd cube-sandbox-one-click-<version>-<arch>

# 解压目录中不含 .env，环境变量可直接生效
CUBE_PVM_ENABLE=1 ./install.sh
```

::: warning env 文件覆盖陷阱
若你按照开发文档执行了 `cp env.example .env`，目录中会存在 `.env` 文件（其中默认 `CUBE_PVM_ENABLE=0`）。安装脚本会 `source` 该文件，**覆盖**父 shell 传入的同名变量，导致 PVM 未被启用。

此时需要在运行安装脚本前修改 `.env`：

```bash
sed -i 's/^CUBE_PVM_ENABLE=0/CUBE_PVM_ENABLE=1/' .env
# 验证
grep CUBE_PVM_ENABLE .env   # 期望：CUBE_PVM_ENABLE=1

./install.sh
```
:::

### 确认安装成功

安装日志中应出现以下行：

```
[one-click] CUBE_PVM_ENABLE=1, selected PVM guest kernel: .../cube-kernel-scf/vmlinux -> vmlinux-pvm
```

## 第三步：验证 PVM 环境

```bash
# 确认运行时配置中 PVM 已启用
grep CUBE_PVM_ENABLE /usr/local/services/cubetoolbox/.one-click.env
# 期望：CUBE_PVM_ENABLE=1

# 确认 /dev/kvm 存在且为字符设备
test -c /dev/kvm && ls -l /dev/kvm

# ARM PVM：确认必需的 host 内核命令行参数与 sysfs 标记已生效
grep -qw 'kvm-arm.mode=pvm' /proc/cmdline
test -d /sys/module/kvm/pvm

# x86_64 PVM：确认 PVM KVM 模块已加载
lsmod | grep kvm_pvm
```

## 第四步：制作模板并开始使用

PVM 环境就绪后，后续流程与标准部署完全一致。请参阅快速开始中的[第三步：制作模板](./quickstart.md#第三步制作模板)，完成模板创建并运行你的第一个沙箱。

## 卸载

one-click 安装提供完整卸载脚本。卸载会停止并删除 CubeSandbox 服务、容器、数据卷、网络配置、运行数据和日志，已有模板、沙箱及快照数据也会被删除。执行前请先备份需要保留的数据。

```bash
sudo /usr/local/services/cubetoolbox/scripts/one-click/uninstall.sh
```

卸载完成后，可以检查是否仍有 CubeSandbox 残留：

```bash
sudo /usr/local/services/cubetoolbox/scripts/one-click/uninstall.sh check
```

确认检查通过且不再需要卸载脚本和安装包后，最后手动删除保留的工具目录：

```bash
sudo rm -rf /usr/local/services/cubetoolbox
```

> 该卸载脚本不会卸载 PVM 宿主机内核，也不会删除 Cube 相关的 Docker 镜像。如果需要删除镜像，可以根据脚本提示手动删除。

## 常见问题

**Q1：安装日志显示 `selected ordinary guest kernel`，而非 PVM guest kernel**

**A：** 大概率是 `.env` 文件中的 `CUBE_PVM_ENABLE=0` 覆盖了环境变量，参见上方[方式二的注意事项](#方式二-手动下载发布包)。

---

**Q2：`/dev/kvm` 不存在或不是字符设备**

**A：** 先执行 `uname -r`，确认当前运行的是预期的 PVM host 内核。

在 **ARM64** 上，检查必需的内核命令行参数与 KVM PVM sysfs 目录。任一检查失败时，应修正 bootloader 配置或换用支持 ARM PVM 的 host 内核，然后重启：

```bash
grep -qw 'kvm-arm.mode=pvm' /proc/cmdline
test -d /sys/module/kvm/pvm
test -c /dev/kvm
```

在 **x86_64** 上，执行 `modprobe kvm_pvm` 并检查已安装的 PVM 内核包：

```bash
modprobe kvm_pvm
lsmod | grep kvm_pvm

# RPM 系（应看到 kernel、kernel-core、kernel-modules、kernel-devel 与 kernel-headers）
rpm -qa | grep cubesandbox

# DEB 系
dpkg -l | grep cubesandbox
```
